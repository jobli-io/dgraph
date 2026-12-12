/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/golang/glog"
	"go.opentelemetry.io/otel/trace"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

var errNotScalar = errors.New("provided value is not a scalar, can't convert it to string")

// A QueryResolver can resolve a single query.
type QueryResolver interface {
	Resolve(ctx context.Context, query schema.Query) *Resolved
}

// A QueryRewriter can build a Dgraph dql.GraphQuery from a GraphQL query,
// along with any DQL variable bindings (e.g. for parameterized password
// queries) that must be supplied to the executor.
type QueryRewriter interface {
	Rewrite(ctx context.Context, q schema.Query) ([]*dql.GraphQuery, map[string]string, error)
}

// QueryResolverFunc is an adapter that allows to build a QueryResolver from
// a function.  Based on the http.HandlerFunc pattern.
type QueryResolverFunc func(ctx context.Context, query schema.Query) *Resolved

// Resolve calls qr(ctx, query)
func (qr QueryResolverFunc) Resolve(ctx context.Context, query schema.Query) *Resolved {
	return qr(ctx, query)
}

// NewQueryResolver creates a new query resolver.  The resolver runs the pipeline:
// 1) rewrite the query using qr (return error if failed)
// 2) execute the rewritten query with ex (return error if failed)
// 3) process the result with rc
func NewQueryResolver(qr QueryRewriter, ex DgraphExecutor) QueryResolver {
	return &queryResolver{queryRewriter: qr, executor: ex, resultCompleter: CompletionFunc(noopCompletion)}
}

// NewEntitiesQueryResolver creates a new query resolver for `_entities` query.
// It is introduced because result completion works little different for `_entities` query.
func NewEntitiesQueryResolver(qr QueryRewriter, ex DgraphExecutor) QueryResolver {
	return &queryResolver{queryRewriter: qr, executor: ex, resultCompleter: CompletionFunc(entitiesQueryCompletion)}
}

// a queryResolver can resolve a single GraphQL query field.
type queryResolver struct {
	queryRewriter   QueryRewriter
	executor        DgraphExecutor
	resultCompleter ResultCompleter
}

func (qr *queryResolver) Resolve(ctx context.Context, query schema.Query) *Resolved {
	span := trace.SpanFromContext(ctx)
	stop := x.SpanTimer(span, "resolveQuery")
	defer stop()

	resolverTrace := &schema.ResolverTrace{
		Path:       []interface{}{query.ResponseName()},
		ParentType: "Query",
		FieldName:  query.ResponseName(),
		ReturnType: query.Type().String(),
	}
	timer := newtimer(ctx, &resolverTrace.OffsetDuration)
	timer.Start()
	defer timer.Stop()

	resolved := qr.rewriteAndExecute(ctx, query)
	qr.resultCompleter.Complete(ctx, resolved)
	resolverTrace.Dgraph = resolved.Extensions.Tracing.Execution.Resolvers[0].Dgraph
	resolved.Extensions.Tracing.Execution.Resolvers[0] = resolverTrace
	return resolved
}

func (qr *queryResolver) rewriteAndExecute(ctx context.Context, query schema.Query) *Resolved {
	dgraphQueryDuration := &schema.LabeledOffsetDuration{Label: "query"}
	ext := &schema.Extensions{
		Tracing: &schema.Trace{
			Execution: &schema.ExecutionTrace{
				Resolvers: []*schema.ResolverTrace{
					{Dgraph: []*schema.LabeledOffsetDuration{dgraphQueryDuration}},
				},
			},
		},
	}

	emptyResult := func(err error) *Resolved {
		return &Resolved{
			// all the auto-generated queries are nullable, but users may define queries with
			// @custom(dql: ...) which may be non-nullable. So, we need to set the Data field
			// only if the query was nullable and keep it nil if it was non-nullable.
			// query.NullResponse() method handles that.
			Data:       query.NullResponse(),
			Field:      query,
			Err:        schema.SetPathIfEmpty(err, query.ResponseName()),
			Extensions: ext,
		}
	}

	if query.QueryType() == schema.GetQuery {
		xid, uid, err := query.IDArgValue()
		if err == nil && len(xid) == 0 && uid == 0 {
			return &Resolved{
				Data:       query.NullResponse(),
				Field:      query,
				Extensions: ext,
			}
		}
	}

	dgQuery, vars, err := qr.queryRewriter.Rewrite(ctx, query)
	if err != nil {
		return emptyResult(schema.GQLWrapf(err, "couldn't rewrite query %s",
			query.ResponseName()))
	}
	// a test of the record alone is asked where the record is read (plan_inline.go)
	qry := dgraph.AsString(inlinePlainSelections(dgQuery))
	queryTimer := newtimer(ctx, &dgraphQueryDuration.OffsetDuration)
	queryTimer.Start()
	// For groupBy queries we need the raw DQL-form JSON (containing the
	// {"@groupby":[...]} envelope) so that completeGroupByResult can transform
	// it.  Passing a non-nil field triggers Dgraph's GraphQL result processor
	// which strips the @groupby envelope into an unrecognisable shape.
	execField := query
	if query.QueryType() == schema.GroupByQuery {
		execField = nil
	}
	resp, err := qr.executor.Execute(ctx,
		&dgoapi.Request{Query: qry, Vars: vars, ReadOnly: true}, execField)
	queryTimer.Stop()

	if err != nil && !x.IsGqlErrorList(err) {
		err = schema.GQLWrapf(err, "Dgraph query failed")
		glog.Infof("Dgraph query execution failed : %s", err)
	}

	ext.TouchedUids = resp.GetMetrics().GetNumUids()[touchedUidsKey]
	if x.Config.GraphQL.GetBool("debug") {
		ext.DQLQuery = qry
	}
	resolved := &Resolved{
		Data:       resp.GetJson(),
		Field:      query,
		Err:        schema.SetPathIfEmpty(err, query.ResponseName()),
		Extensions: ext,
	}

	// For groupBy queries, transform the raw DQL @groupby response envelope into the
	// flat list shape that GraphQL clients expect for XxxGroupByResult.
	if query.QueryType() == schema.GroupByQuery && resolved.Data != nil && err == nil {
		// Build pathMap: for each nested spec (field is an object, not a string),
		// record spec-index → dot-separated GraphQL path so that completeGroupByResult
		// can label val(__gby_N) keys in the DQL response.
		pathMap := buildGroupByPathMap(query)

		aliasMap := make(map[string]string)
		for _, f := range query.SelectionSet() {
			if f.Skip() || !f.Include() {
				continue
			}
			aliasMap[f.Name()] = f.ResponseName()
		}

		if transformed, transformErr := completeGroupByResult(query.Name(), query.ResponseName(), resolved.Data, pathMap, aliasMap); transformErr == nil {
			resolved.Data = transformed
		}
	}

	return resolved
}

func NewCustomDQLQueryResolver(ex DgraphExecutor) QueryResolver {
	return &customDQLQueryResolver{executor: ex}
}

type customDQLQueryResolver struct {
	executor DgraphExecutor
}

func (qr *customDQLQueryResolver) Resolve(ctx context.Context, query schema.Query) *Resolved {
	span := trace.SpanFromContext(ctx)
	stop := x.SpanTimer(span, "resolveCustomDQLQuery")
	defer stop()

	resolverTrace := &schema.ResolverTrace{
		Path:       []interface{}{query.ResponseName()},
		ParentType: "Query",
		FieldName:  query.ResponseName(),
		ReturnType: query.Type().String(),
	}
	timer := newtimer(ctx, &resolverTrace.OffsetDuration)
	timer.Start()
	defer timer.Stop()

	resolved := qr.rewriteAndExecute(ctx, query)
	resolverTrace.Dgraph = resolved.Extensions.Tracing.Execution.Resolvers[0].Dgraph
	resolved.Extensions.Tracing.Execution.Resolvers[0] = resolverTrace
	return resolved
}

func (qr *customDQLQueryResolver) rewriteAndExecute(ctx context.Context,
	query schema.Query) *Resolved {
	dgraphQueryDuration := &schema.LabeledOffsetDuration{Label: "query"}
	ext := &schema.Extensions{
		Tracing: &schema.Trace{
			Execution: &schema.ExecutionTrace{
				Resolvers: []*schema.ResolverTrace{
					{Dgraph: []*schema.LabeledOffsetDuration{dgraphQueryDuration}},
				},
			},
		},
	}

	emptyResult := func(err error) *Resolved {
		resolved := EmptyResult(query, err)
		resolved.Extensions = ext
		return resolved
	}

	dgQuery := query.DQLQuery()
	args := query.Arguments()
	vars := make(map[string]string)
	for k, v := range args {
		// dgoapi.Request{}.Vars accepts only string values for variables,
		// so need to convert all variable values to string
		vStr, err := convertScalarToString(v)
		if err != nil {
			return emptyResult(schema.GQLWrapf(err, "couldn't convert argument %s to string", k))
		}
		// the keys in dgoapi.Request{}.Vars are assumed to be prefixed with $
		vars["$"+k] = vStr
	}

	queryTimer := newtimer(ctx, &dgraphQueryDuration.OffsetDuration)
	queryTimer.Start()
	resp, err := qr.executor.Execute(ctx, &dgoapi.Request{Query: dgQuery, Vars: vars,
		ReadOnly: true}, nil)
	queryTimer.Stop()

	if err != nil {
		return emptyResult(schema.GQLWrapf(err, "Dgraph query failed"))
	}
	ext.TouchedUids = resp.GetMetrics().GetNumUids()[touchedUidsKey]

	var respJson map[string]interface{}
	if err = schema.Unmarshal(resp.Json, &respJson); err != nil {
		return emptyResult(schema.GQLWrapf(err, "couldn't unmarshal Dgraph result"))
	}

	resolved := DataResult(query, respJson, nil)
	resolved.Extensions = ext
	return resolved
}

func resolveIntrospection(ctx context.Context, q schema.Query) *Resolved {
	data, err := schema.Introspect(q)
	return &Resolved{
		Data:  data,
		Field: q,
		Err:   err,
	}
}

// converts scalar values received from GraphQL arguments to go string
// If it is a scalar only possible cases are: string, bool, int64, float64 and nil.
func convertScalarToString(val interface{}) (string, error) {
	var str string
	switch v := val.(type) {
	case string:
		str = v
	case bool:
		str = strconv.FormatBool(v)
	case int64:
		str = strconv.FormatInt(v, 10)
	case float64:
		str = strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		str = v.String()
	case nil:
		str = ""
	default:
		return "", errNotScalar
	}
	return str, nil
}

// buildGroupByPathMap re-reads the groupBy argument from a GroupByQuery and returns
// a map of leaf-field-name → full dot-separated GraphQL field path with the original index prefixed.
//
// Example: {field: {hasStatus: {name: true}}} → {"name": "0000:hasStatus.name"}
func buildGroupByPathMap(query schema.Query) map[string]string {
	pathMap := make(map[string]string)
	groupByArg, _ := query.ArgValue("groupBy").([]interface{})
	for i, spec := range groupByArg {
		specMap, _ := spec.(map[string]interface{})
		fieldObj, _ := specMap["field"].(map[string]interface{})
		path := walkGroupByFieldPath(fieldObj)
		if len(path) > 0 {
			fullPath := strings.Join(path, ".")
			valWithIndex := fmt.Sprintf("%04d:%s", i, fullPath)
			if len(path) > 1 {
				// Map val(__gby_i) directly to full path with index
				pathMap[fmt.Sprintf("val(__gby_%d)", i)] = valWithIndex
				// Also map the leaf name and raw variable name as fallback
				pathMap[path[len(path)-1]] = valWithIndex
				pathMap[fmt.Sprintf("__gby_%d", i)] = valWithIndex
			} else {
				// For direct fields, map the predicate name to full path with index
				pathMap[path[0]] = valWithIndex
			}
		}
	}
	return pathMap
}

// walkGroupByFieldPath recursively walks the XxxGroupByField object value and returns
// the list of field-name segments from root to leaf.
func walkGroupByFieldPath(obj map[string]interface{}) []string {
	if len(obj) == 0 {
		return nil
	}
	for k, v := range obj {
		switch val := v.(type) {
		case bool:
			return []string{k}
		case map[string]interface{}:
			return append([]string{k}, walkGroupByFieldPath(val)...)
		}
	}
	return nil
}

// completeGroupByResult transforms the raw DQL @groupby response into the flat list
// shape that GraphQL clients expect for XxxGroupByResult queries.
//
// DQL emits (direct field):
//
//	{ "groupByNote": [ { "@groupby": [ {"Note.status":"ACTIVE","count":1,"titleMin":"X"} ] } ] }
//
// DQL emits (nested field — main query runs on leaf UIDs):
//
//	{ "groupByCompany": [ { "@groupby": [ {"StatusIfc.name":"Open","count":5} ] } ] }
//
// GraphQL output (both cases):
//
//	{ "groupByXxx": [ {"groupKeys":[{"path":"...","value":"..."}], "count":N} ] }
//
// The transformation:
//  1. Unwraps the outer [{ "@groupby": [...] }] envelope → flat [...].
//  2. For each key in a group row:
//     - "TypeName.fieldName" → strip type prefix to get leafName.
//     If pathMap[leafName] exists, use the full path; else use leafName.
//     Adds to groupKeys as {path: ..., value: v}.
//     - Anything else (count, ratingAvg, …) → pass through as a top-level field.
func completeGroupByResult(
	dqlKey string,
	gqlKey string,
	rawData []byte,
	pathMap map[string]string,
	aliasMap map[string]string,
) ([]byte, error) {

	// Unmarshal the top-level map, preserving numeric types as json.RawMessage.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawData, &top); err != nil {
		return rawData, err
	}

	rawField, ok := top[dqlKey]
	if !ok {
		top[gqlKey] = json.RawMessage("[]")
		if dqlKey != gqlKey {
			delete(top, dqlKey)
		}
		return json.Marshal(top)
	}

	// Determine if groupKeys is selected in the GraphQL query.
	gkAlias, groupKeysSelected := aliasMap["groupKeys"]

	// The DQL groupby result is wrapped in an extra array+object layer:
	// [ { "@groupby": [...] } ]
	var outerList []map[string]json.RawMessage
	if err := json.Unmarshal(rawField, &outerList); err != nil {
		return rawData, err
	}

	if len(outerList) == 0 {
		top[gqlKey] = json.RawMessage("[]")
		if dqlKey != gqlKey {
			delete(top, dqlKey)
		}
		return json.Marshal(top)
	}

	// Extract the "@groupby" inner array from the first (and only) wrapper object.
	rawGroupBy, ok := outerList[0]["@groupby"]
	if !ok {
		// No @groupby key — return an empty list to avoid confusing the client.
		top[gqlKey] = json.RawMessage("[]")
		if dqlKey != gqlKey {
			delete(top, dqlKey)
		}
		return json.Marshal(top)
	}

	var groups []map[string]json.RawMessage
	if err := json.Unmarshal(rawGroupBy, &groups); err != nil {
		return rawData, err
	}

	// For each group row, build the output object:
	//   - Collect all group-key fields into a groupKeys JSON array.
	//   - Pass aggregate fields (count, ratingAvg, …) through unchanged or renamed via aliasMap.
	result := make([]map[string]json.RawMessage, 0, len(groups))
	for _, grp := range groups {
		type groupKeyWithIndex struct {
			index int
			entry map[string]json.RawMessage
		}
		var groupKeyEntries []groupKeyWithIndex
		transformed := make(map[string]json.RawMessage, len(grp))

		for k, v := range grp {
			isGroupKey := false
			var path string
			index := 9999 // Fallback to end if not specified

			if strings.HasPrefix(k, "val(") && strings.HasSuffix(k, ")") {
				isGroupKey = true
				path = k
				if fullPath, ok := pathMap[k]; ok {
					path = fullPath
				}
			} else if idx := strings.LastIndexByte(k, '.'); idx >= 0 {
				isGroupKey = true
				leafName := k[idx+1:]
				path = leafName
				if fullPath, ok := pathMap[leafName]; ok {
					path = fullPath
				}
			} else if fullPath, ok := pathMap[k]; ok {
				isGroupKey = true
				path = fullPath
			}

			if isGroupKey {
				if strings.Contains(path, ":") {
					parts := strings.SplitN(path, ":", 2)
					if idx, err := strconv.Atoi(parts[0]); err == nil {
						index = idx
						path = parts[1]
					}
				}
				valStr, _ := json.Marshal(strings.Trim(string(v), "\""))
				groupKeyEntries = append(groupKeyEntries, groupKeyWithIndex{
					index: index,
					entry: map[string]json.RawMessage{
						"path":  json.RawMessage(`"` + path + `"`),
						"value": valStr,
					},
				})
				continue
			}

			// Pass-through and rename based on alias mapping: count, ratingAvg, etc.
			outKey := k
			if alias, ok := aliasMap[k]; ok {
				outKey = alias
			}
			transformed[outKey] = v
		}

		if groupKeysSelected {
			var flatEntries []map[string]json.RawMessage
			if len(groupKeyEntries) > 0 {
				sort.Slice(groupKeyEntries, func(i, j int) bool {
					if groupKeyEntries[i].index != groupKeyEntries[j].index {
						return groupKeyEntries[i].index < groupKeyEntries[j].index
					}
					return string(groupKeyEntries[i].entry["path"]) < string(groupKeyEntries[j].entry["path"])
				})

				flatEntries = make([]map[string]json.RawMessage, 0, len(groupKeyEntries))
				for _, item := range groupKeyEntries {
					flatEntries = append(flatEntries, item.entry)
				}
			} else {
				flatEntries = make([]map[string]json.RawMessage, 0)
			}

			gkJSON, err := json.Marshal(flatEntries)
			if err != nil {
				return rawData, err
			}
			transformed[gkAlias] = gkJSON
		}
		result = append(result, transformed)
	}

	transformedJSON, err := json.Marshal(result)
	if err != nil {
		return rawData, err
	}
	top[gqlKey] = transformedJSON
	if dqlKey != gqlKey {
		delete(top, dqlKey)
	}
	return json.Marshal(top)
}
