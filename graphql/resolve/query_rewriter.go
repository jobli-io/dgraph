/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/golang/glog"
	"github.com/pkg/errors"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/protos/pb"
	"github.com/dgraph-io/dgraph/v25/x"
)

type queryRewriter struct{}

type cascadeCacheKey struct {
	rn            *schema.RuleNode
	typName       string
	parentVarName string
}

type authRewriter struct {
	authVariables map[string]interface{}
	isWritingAuth bool
	// filterSeed, while a query's own filter is built, is where the records it filters come
	// from and about how many there are: type(<queried type>) or the IDs it names at the
	// top, and, inside a filter through an edge looked up seeded, the records that edge
	// reaches from there. A filter through an edge to a type with many more records than
	// that is asked of the records the parents point at, not of every record of the type
	// (seedsTo). Nil everywhere else (rule queries keep their lookups as they are), and
	// where the sizes are not known (no partition grants on the request).
	filterSeed *seed
	// forceForward instructs the compiler to dynamically override CascadeWrapReverse
	// and force the FORWARD strategy (uid_in) for single-resource contexts (e.g. mutations, get).
	forceForward bool
	// `filterByUid` is used to when we have to rewrite top level query with uid function. The
	// variable name is passed in `varName`. If true it will rewrite as following:
	// queryType(uid(varName)) {
	// Once such case is when we perform query in delete mutation.
	filterByUid bool
	selector    func(t schema.Type) *schema.RuleNode
	varGen      *VariableGenerator
	varName     string
	// `parentVarName` is used to link a query with it's previous level.
	parentVarName string
	// `hasAuthRules` indicates if any of fields in the complete query hierarchy has auth rules.
	hasAuthRules bool
	// `hasCascade` indicates if any of fields in the complete query hierarchy has cascade directive.
	hasCascade bool
	// `cascadeVarCache` deduplicates cascade authority vars within a single request.
	// Key: cascadeCacheKey (combining RuleNode pointer and type name to avoid cross-type collisions).
	// Value: DQL var name of the already-generated cascade authority var block.
	// On a cache hit, the cascade edge returns a uid_in filter referencing the existing var.
	// Initialized once at the root Rewrite() call and shared (by reference) across all
	// derived authRewriter instances within the same request.
	cascadeVarCache map[cascadeCacheKey]string
	// `grants` is what this request knows about its caller's workspace-level grants
	// (SPIKE, see partition_grants.go). Nil outside a partition, for mutations, and
	// on every rewriter that compiles an authority's rules for a cascade.
	grants *callerGrants
	// `arrival` is set only while the rules of a nested field are being looked up:
	// it says which edge the query reached those records through.
	arrival *arrival
	// `mutVarCache` caches predicate → DQL variable name mappings used during mutation
	// rewriting to avoid emitting duplicate auth var blocks within a single mutation pass.
	// Distinct from cascadeVarCache: this is mutation-specific and uses a string key.
	mutVarCache *map[string]string
	// `cascadeAuthorityType` is set when rewriteRuleNode is processing the inner OR/AND tree
	// of a CascadeWrap node (Case C). It holds the Dgraph type name of the cascade authority
	// (e.g. "Group" for a CascadeWrap{pred: "Groupable.inGroup", type: "Group"}).
	//
	// Plain Rule-leaf nodes compiled inside this context must use
	//   var(func: type(cascadeAuthorityType))
	// rather than the default
	//   var(func: uid(parentVarName))
	// because the authority type's auth rules (e.g. Group's IAMResource merge) must be
	// evaluated against Group nodes — not against the child type's nodes (JobAd).
	// Group UIDs and JobAd UIDs are disjoint, so using uid(JobAd_1) would always produce
	// zero results when used as a filter inside var(func: type(Group)).
	//
	// This field is reset to the new CascadeWrapType each time a nested CascadeWrap is
	// entered, ensuring each level of the cascade chain uses the correct Dgraph type.
	cascadeAuthorityType string
	// `allowedTypesForEdge` maps a Dgraph predicate to the list of allowed implementing type names
	// defined by query-time memberTypes filters. When set, any CascadeWrap nodes for implementing
	// types that are NOT in this list can be dropped entirely during query rewrite.
	allowedTypesForEdge map[string][]string
	// limitPages: the deployment's page sizes apply to this query (a caller's own).
	limitPages bool
	// parentRelationVar and parentRelationPred are used to limit the root type scan
	// of nested auth queries to only the actual related nodes, eliminating global type scans.
	isSelective        bool
	parentRelationVar  string
	parentRelationPred string
}

// The struct is used as a return type for buildCommonAuthQueries function.
type commonAuthQueryVars struct {
	// Stores queries of the form
	// var(func: uid(Ticket)) {
	//		User as Ticket.assignedTo
	// }
	parentQry *dql.GraphQuery
	// Stores queries which aggregate filters and auth rules. Eg.
	// // User6 as var(func: uid(User2), orderasc: ...) @filter((eq(User.username, "User1") AND (...Auth Filter))))
	selectionQry *dql.GraphQuery
}

// NewQueryRewriter returns a new QueryRewriter.
func NewQueryRewriter() QueryRewriter {
	return &queryRewriter{}
}

func hasAuthRules(field schema.Field, authRw *authRewriter) bool {
	if field == nil {
		return false
	}

	rn := authRw.rules(field.ConstructedFor())
	if rn != nil {
		return true
	}
	// The records a field of an interface type leads to are held to the rules of
	// their own types (nestedInterfaceAuth).
	if typ := field.ConstructedFor(); typ != nil && typ.IsInterface() {
		for _, object := range typ.ImplementingTypes() {
			if authRw.rules(object) != nil {
				return true
			}
		}
	}

	for _, childField := range field.SelectionSet() {
		if authRules := hasAuthRules(childField, authRw); authRules {
			return true
		}
	}
	return false
}

func hasCascadeDirective(field schema.Field) bool {
	if c := field.Cascade(); c != nil {
		return true
	}

	for _, childField := range field.SelectionSet() {
		if res := hasCascadeDirective(childField); res {
			return true
		}
	}
	return false
}

// Returns the auth selector to be used depending on the query type.
func getAuthSelector(queryType schema.QueryType) func(t schema.Type) *schema.RuleNode {
	if queryType == schema.PasswordQuery {
		return passwordAuthSelector
	}
	return queryAuthSelector
}

// Rewrite rewrites a GraphQL query into DQL. It also returns any DQL variable
// bindings (e.g. parameterized password values) that must be passed to the
// executor alongside the query string.
func (qr *queryRewriter) Rewrite(
	ctx context.Context,
	gqlQuery schema.Query) ([]*dql.GraphQuery, map[string]string, error) {

	customClaims, err := gqlQuery.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return nil, nil, err
	}

	isSelective := false
	if qFlt := extractQueryFilter(gqlQuery); qFlt != nil {
		isSelective = !isBroadFilter(qFlt, gqlQuery.ConstructedFor())
	}

	authRw := &authRewriter{
		authVariables:       customClaims.AuthVariables,
		varGen:              NewVariableGenerator(),
		selector:            getAuthSelector(gqlQuery.QueryType()),
		parentVarName:       gqlQuery.ConstructedFor().Name() + "Root",
		cascadeVarCache:     make(map[cascadeCacheKey]string),
		forceForward:        gqlQuery.QueryType() == schema.GetQuery || gqlQuery.QueryType() == schema.SimilarByIdQuery || isSelective,
		isSelective:         isSelective,
		allowedTypesForEdge: make(map[string][]string),
	}
	// the page sizes of the deployment are for a caller's own query (addPagination)
	authRw.limitPages = !declaredRead(ctx) && !madeByAService(ctx)
	if declaredRead(ctx) {
		// SPIKE: a query the schema declares with @discovery is run as a rule is: the
		// types' rules are not applied to it (partition_discovery_query.go).
		authRw.selector = func(schema.Type) *schema.RuleNode { return nil }
	} else if gqlQuery.QueryType() != schema.PasswordQuery {
		authRw.grants = newCallerGrants(ctx, customClaims.AuthVariables)
		authRw.grants.askTogether(gqlQuery, authRw.selector)
	}
	authRw.hasAuthRules = hasAuthRules(gqlQuery, authRw)
	authRw.hasCascade = hasCascadeDirective(gqlQuery)

	var dgQuery []*dql.GraphQuery
	var vars map[string]string
	switch gqlQuery.QueryType() {
	case schema.GetQuery:
		xid, uid, err := gqlQuery.IDArgValue()
		if err != nil {
			return nil, nil, err
		}
		dgQuery = rewriteAsGet(gqlQuery, uid, xid, authRw)
	case schema.SimilarByIdQuery:
		xid, uid, err := gqlQuery.IDArgValue()
		if err != nil {
			return nil, nil, err
		}
		dgQuery = rewriteAsSimilarByIdQuery(gqlQuery, uid, xid, authRw)
	case schema.SimilarByEmbeddingQuery:
		dgQuery = rewriteAsSimilarByEmbeddingQuery(gqlQuery, authRw)
	case schema.FilterQuery:
		dgQuery = rewriteAsQuery(gqlQuery, authRw, gqlQuery.Alias())
	case schema.PasswordQuery:
		dgQuery, vars, err = passwordQuery(gqlQuery, authRw)
		if err != nil {
			return nil, nil, err
		}
	case schema.AggregateQuery:
		dgQuery = aggregateQuery(gqlQuery, authRw)
	case schema.GroupByQuery:
		dgQuery, err = groupByQuery(gqlQuery, authRw)
		if err != nil {
			return nil, nil, err
		}
	case schema.EntitiesQuery:
		dgQuery, err = entitiesQuery(gqlQuery, authRw)
		if err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, errors.Errorf("unimplemented query type %s", gqlQuery.QueryType())
	}

	applyQueryPlanInversion(dgQuery)
	dgQuery = inlineTypedRecordRules(dgQuery)
	if reading := readsCollectorOf(ctx); reading != nil {
		// what the query itself reads, beside what the answers behind it read
		reading.add(readsOf(dgraph.AsString(dgQuery)), true)
	}
	noteRun(ctx, dgQuery, authRw.varGen)
	return dgQuery, vars, nil
}

// entitiesQuery rewrites the Apollo `_entities` Query which is sent from the Apollo gateway to a DQL query.
// This query is sent to the Dgraph service to resolve types `extended` and defined by this service.
func entitiesQuery(field schema.Query, authRw *authRewriter) ([]*dql.GraphQuery, error) {

	// Input Argument to the Query is a List of "__typename" and "keyField" pair.
	// For this type Extension:-
	// 	extend type Product @key(fields: "upc") {
	// 		upc: String @external
	// 		reviews: [Review]
	// 	}
	// Input to the Query will be
	// "_representations": [
	// 		{
	// 		  "__typename": "Product",
	// 	 	 "upc": "B00005N5PF"
	// 		},
	// 		...
	//   ]

	parsedRepr, err := field.RepresentationsArg()
	if err != nil {
		return nil, err
	}

	typeDefn := parsedRepr.TypeDefn
	rbac := authRw.evaluateStaticRules(typeDefn)

	dgQuery := &dql.GraphQuery{
		Attr: field.Name(),
	}

	if rbac == schema.Negative {
		dgQuery.Attr = dgQuery.Attr + "()"
		return []*dql.GraphQuery{dgQuery}, nil
	}

	// Construct Filter at Root Func.
	// if keyFieldsIsID = true and keyFieldValueList = {"0x1", "0x2"}
	// then query will be formed as:-
	// 	_entities(func: uid("0x1", "0x2") {
	//		...
	//	}
	// if keyFieldsIsID = false then query will be like:-
	// 	_entities(func: eq(keyFieldName,"0x1", "0x2") {
	//		...
	//	}

	// If the key field is of ID type and is not an external field
	// then we query it using the `uid` otherwise we treat it as string
	// and query using `eq` function.
	// We also don't need to add Order to the query as the results are
	// automatically returned in the ascending order of the uids.
	if parsedRepr.KeyField.IsID() && !parsedRepr.KeyField.IsExternal() {
		addUIDFunc(dgQuery, convertIDs(parsedRepr.KeyVals))
	} else {
		addEqFunc(dgQuery, typeDefn.DgraphPredicate(parsedRepr.KeyField.Name()), parsedRepr.KeyVals)
		// Add the  ascending Order of the keyField in the query.
		// The result will be converted into the exact in the resultCompletion step.
		dgQuery.Order = append(dgQuery.Order,
			&pb.Order{Attr: typeDefn.DgraphPredicate(parsedRepr.KeyField.Name())})
	}
	// AddTypeFilter in as the Filter to the Root the Query.
	// Query will be like :-
	// 	_entities(func: ...) @filter(type(typeName)) {
	//		...
	// 	}
	addTypeFilter(dgQuery, typeDefn)

	selectionAuth := addSelectionSetFrom(dgQuery, field, authRw)
	addUID(dgQuery)

	dgQueries, authVarSubst := authRw.addAuthQueries(typeDefn, []*dql.GraphQuery{dgQuery}, rbac)
	// Dedup field-level auth var blocks (selectionAuth) and merge any new substitutions
	// into authVarSubst so the combined map covers both root-auth and field-auth dedup.
	selectionAuth, authVarSubst = deduplicateSelectionAuth(selectionAuth, dgQueries, authVarSubst)
	applyAuthVarSubstToQueries(selectionAuth, authVarSubst)
	return append(dgQueries, selectionAuth...), nil

}

func aggregateQuery(query schema.Query, authRw *authRewriter) []*dql.GraphQuery {

	// Get the type which the count query is written for
	mainType := query.ConstructedFor()

	dgQuery, rbac := addCommonRules(query, mainType, authRw)
	if rbac == schema.Negative {
		return dgQuery
	}

	// Add filter
	filter, _ := query.ArgValue("filter").(map[string]interface{})
	authRw.filterSeed = authRw.rootSeed(&dql.Function{Name: "type", Args: []dql.Arg{{Value: mainType.DgraphName()}}})
	_, varQry := addFilter(dgQuery[0], mainType, filter, authRw, query.Alias())
	authRw.filterSeed = nil
	dgQuery = append(dgQuery, varQry...)

	dgQuery, _ = authRw.addAuthQueries(mainType, dgQuery, rbac)
	dgQuery = applySimilarToPreFilter(dgQuery, nil)

	// dgQuery[0] is the main var block (func: uid(XRoot) once auth is injected).
	// dgQuery[1:] contains filter path var blocks, rootQry (defines XRoot),
	// varQry (defines X_N), and fldAuthQueries.
	//
	// DQL requires variable definitions before uses. Since mainQuery uses XRoot
	// (via uid(XRoot)), and rootQry defines XRoot, the mainQuery MUST come
	// after the rest of dgQuery[1:] in the output.
	//
	// Correct output order:
	//   finalMainQuery    ← non-var aggregation result collector
	//   dgQuery[1:]...    ← filterVarQrys + rootQry + varQry + fldAuthQueries (defines XRoot)
	//   dgQuery[0]        ← mainQuery var block (uses XRoot)
	mainQuery := dgQuery[0]

	// Changing mainQuery Attr name to var. This is used in the final aggregate<Type> query.
	mainQuery.Attr = "var"

	finalMainQuery := &dql.GraphQuery{
		Attr: query.DgraphAlias() + "()",
	}
	// Add selection set to mainQuery and finalMainQuery.
	isAggregateVarAdded := make(map[string]bool)
	isCountVarAdded := false

	for _, f := range query.SelectionSet() {
		// fldName stores Name of the field f.
		fldName := f.Name()
		if fldName == "count" {
			if !isCountVarAdded {
				child := &dql.GraphQuery{
					Var:  "countVar",
					Attr: "count(uid)",
				}
				mainQuery.Children = append(mainQuery.Children, child)
				isCountVarAdded = true
			}
			finalQueryChild := &dql.GraphQuery{
				Alias: f.DgraphAlias(),
				Attr:  "max(val(countVar))",
			}
			finalMainQuery.Children = append(finalMainQuery.Children, finalQueryChild)
			continue
		}

		// Handle other aggregate functions than count
		aggregateFunctions := []string{"Max", "Min", "Sum", "Avg"}

		for _, function := range aggregateFunctions {
			// A field can have at maximum one of the aggregation functions as suffix
			if strings.HasSuffix(fldName, function) {
				// constructedForDgraphPredicate stores the Dgraph predicate for which aggregate function has been queried.
				constructedForDgraphPredicate := f.DgraphPredicateForAggregateField()
				// constructedForField contains the field for which aggregate function has been queried.
				// As all aggregate functions have length 3, removing last 3 characters from fldName.
				constructedForField := fldName[:len(fldName)-3]
				// isAggregateVarAdded ensures that a field is added to Var query at maximum once.
				// If a field has already been added to the var query, don't add it again.
				// Eg. Even if scoreMax and scoreMin are queried, the query will contain only one expression
				// of the from, "scoreVar as Tweets.score"
				if !isAggregateVarAdded[constructedForField] {
					child := &dql.GraphQuery{
						Var:  constructedForField + "Var",
						Attr: constructedForDgraphPredicate,
					}
					// The var field is added to mainQuery. This adds the following DQL query.
					// var(func: type(Tweets)) {
					//        scoreVar as Tweets.score
					// }

					mainQuery.Children = append(mainQuery.Children, child)
					isAggregateVarAdded[constructedForField] = true
				}
				finalQueryChild := &dql.GraphQuery{
					Alias: f.DgraphAlias(),
					Attr:  strings.ToLower(function) + "(val(" + constructedForField + "Var))",
				}
				// This adds the following DQL query
				// aggregateTweets() {
				//        TweetsAggregateResult.scoreMin : min(val(scoreVar))
				// }
				finalMainQuery.Children = append(finalMainQuery.Children, finalQueryChild)
				break
			}
		}
	}

	// Emit: [finalMainQuery, dgQuery[1:]...(defines XRoot), dgQuery[0]/mainQuery(uses XRoot)]
	// This ensures XRoot is defined before it is used in the main var block.
	authAndFilterQrys := dgQuery[1:] // rootQry, varQry, fldAuthQueries, filterVarQrys
	result := make([]*dql.GraphQuery, 0, 1+len(authAndFilterQrys)+1)
	result = append(result, finalMainQuery)
	result = append(result, authAndFilterQrys...)
	result = append(result, mainQuery)
	return result
}

// resolveGroupByPath walks a parsed XxxGroupByField object value to find the selected leaf.
// At each level exactly one key should be set (multiple are technically allowed by GraphQL
// but the validator rejects them before execution reaches here).
//
// Returns:
//   - pathSegments: GraphQL field-name segments, e.g. ["hasStatus", "stage", "name"]
//   - dgraphPreds: DQL predicate strings for each segment,
//     e.g. ["Application.hasStatus", "ApplicationStatus.stage", "ApplicationStage.name"]
//   - err: non-nil if the path is invalid (unknown field, empty object)
func resolveGroupByPath(
	fieldObj map[string]interface{},
	typeDef schema.Type,
) (pathSegments []string, dgraphPreds []string, traversedTypes []schema.Type, err error) {
	currentTypeObj := typeDef
	current := fieldObj
	for {
		if len(current) > 1 {
			var keys []string
			for k := range current {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return nil, nil, nil, errors.Errorf("groupBy field object must contain exactly one field, but found %d fields: %s", len(current), strings.Join(keys, ", "))
		}

		var chosenKey string
		var chosenVal interface{}
		for k, v := range current {
			chosenKey = k
			chosenVal = v
			break // take the first (and only valid) key
		}
		if chosenKey == "" {
			return nil, nil, nil, errors.Errorf("groupBy field object is empty")
		}

		pathSegments = append(pathSegments, chosenKey)
		dgPred := currentTypeObj.DgraphPredicate(chosenKey)
		dgraphPreds = append(dgraphPreds, dgPred)

		// Is the value a boolean? → this is the terminal leaf selector.
		switch v := chosenVal.(type) {
		case bool:
			if !v {
				return nil, nil, nil, errors.Errorf("groupBy field %q selector must be true", chosenKey)
			}
			return pathSegments, dgraphPreds, traversedTypes, nil
		case map[string]interface{}:
			// Navigate into the next type via FieldDefinition.Type().
			fldDef := currentTypeObj.Field(chosenKey)
			if fldDef == nil {
				return nil, nil, nil, errors.Errorf("groupBy: unknown field %q on type %s",
					chosenKey, currentTypeObj.Name())
			}
			nextType := fldDef.Type()
			if nextType == nil {
				return nil, nil, nil, errors.Errorf("groupBy: field %q has no resolvable type", chosenKey)
			}
			currentTypeObj = nextType
			current = v
			traversedTypes = append(traversedTypes, currentTypeObj)
		default:
			return nil, nil, nil, errors.Errorf("groupBy: unexpected value type for field %q", chosenKey)
		}
	}
}

// buildLeafUIDVarBlock builds the DQL var() block that collects the leaf-type UIDs
// by traversing the edge path from the root set. The emitted DQL looks like:
//
//	var(func: uid(CompanyRoot)) {
//	  Company.hasStatus {
//	    __gby_0_leafUIDs as uid
//	  }
//	}
//
// The variable __gby_0_leafUIDs then becomes the func: uid() argument of the main query.
func buildLeafUIDVarBlock(rootVar string, edgePath []string, leafUIDVarName string) *dql.GraphQuery {
	// Build from the inside out.
	innermost := &dql.GraphQuery{
		Var:  leafUIDVarName,
		Attr: "uid",
	}

	current := innermost
	for i := len(edgePath) - 1; i >= 0; i-- {
		wrapper := &dql.GraphQuery{
			Attr:     edgePath[i],
			Children: []*dql.GraphQuery{current},
		}
		current = wrapper
	}

	return &dql.GraphQuery{
		Attr:     "var",
		Func:     &dql.Function{Name: "uid", Args: []dql.Arg{{Value: rootVar}}},
		Children: []*dql.GraphQuery{current},
	}
}

// buildValueVarBlock builds the DQL var() block that collects the scalar leaf value
// by traversing the edge path from the root set. In DQL, a value variable defined inside
// a child block is mapped by child UIDs. To group parent nodes by this value, we must
// aggregate it up to the root parent level using an aggregate variable assignment (e.g. max).
//
// The emitted DQL looks like:
//
//	var(func: uid(CompanyRoot)) {
//	  Company.hasStatus {
//	    __gby_0_c as StatusIfc.name
//	  }
//	  __gby_0 as max(val(__gby_0_c))
//	}
//
// The parent-level variable __gby_0 is then used in @groupby(val(__gby_0)) in the main query.
func buildValueVarBlock(
	rootFunc *dql.Function,
	edgePath []string,
	edgeTypes []schema.Type,
	leafPred string,
	varName string,
	auth *authRewriter,
	nestedAuthQrys *[]*dql.GraphQuery,
) *dql.GraphQuery {
	childVar := varName + "_c"

	// Build from the inside out.
	innermost := &dql.GraphQuery{
		Var:  childVar,
		Attr: leafPred,
	}

	current := innermost
	for i := len(edgePath) - 1; i >= 0; i-- {
		var children []*dql.GraphQuery
		children = append(children, current)

		var nextChildVar string
		if i < len(edgePath)-1 {
			nextChildVar = fmt.Sprintf("%s_p%d", varName, i)
			aggregator := &dql.GraphQuery{
				Var:  nextChildVar,
				Attr: fmt.Sprintf("max(val(%s))", childVar),
			}
			children = append(children, aggregator)
		}

		wrapper := &dql.GraphQuery{
			Attr:     edgePath[i],
			Children: children,
		}

		// 🔒 Apply Child Type Auth on this Edge!
		if auth != nil && !auth.isWritingAuth && i < len(edgeTypes) {
			edgeType := edgeTypes[i]
			rbac := auth.evaluateStaticRules(edgeType)
			if rbac == schema.Negative {
				wrapper.Filter = &dql.FilterTree{
					Func: &dql.Function{
						Name: "uid",
						UID:  []uint64{0},
					},
				}
			} else if rbac == schema.Uncertain {
				oldVarName := auth.varName
				allocatedVar := auth.varGen.Next(edgeType, "", "", auth.isWritingAuth)
				auth.varName = allocatedVar

				oldCascadeAuthType := auth.cascadeAuthorityType
				auth.cascadeAuthorityType = edgeType.Name()

				authQrys, authFilter := auth.rewriteAuthQueries(edgeType)
				if authFilter != nil {
					wrapper.Filter = authFilter
				}
				if len(authQrys) > 0 {
					if authQueriesReferenceVar(authQrys, allocatedVar) {
						varQry := &dql.GraphQuery{
							Attr: "var",
							Var:  allocatedVar,
							Func: &dql.Function{
								Name: "type",
								Args: []dql.Arg{{Value: edgeType.DgraphName()}},
							},
						}
						*nestedAuthQrys = append(*nestedAuthQrys, varQry)
					}
					*nestedAuthQrys = append(*nestedAuthQrys, authQrys...)
				}

				auth.cascadeAuthorityType = oldCascadeAuthType
				auth.varName = oldVarName
			}
		}

		current = wrapper
		if i < len(edgePath)-1 {
			childVar = nextChildVar
		}
	}

	finalAggregator := &dql.GraphQuery{
		Var:  varName,
		Attr: fmt.Sprintf("max(val(%s))", childVar),
	}

	return &dql.GraphQuery{
		Attr:     "var",
		Func:     rootFunc,
		Children: []*dql.GraphQuery{current, finalAggregator},
	}
}

// groupByQuery rewrites a groupByXxx GraphQL query into a DQL @groupby query.
//
// For direct-field specs the generated DQL is:
//
//	groupByNote(func: uid(<root>)) @filter(...) @groupby(Note.status, Note.createdAt@month) {
//	    count(uid)
//	    titleMin: min(Note.title)
//	}
//
// For nested-field specs (or a mix of direct + nested) value variables are used to pull
// the leaf value back up to the root level, enabling all aggregates:
//
//	var(func: uid(<root>)) {
//	    Application.hasStatus { __gby_1 as ApplicationStatus.name }
//	}
//	groupByApplication(func: uid(<root>)) @filter(...) @groupby(Application.createdAt@month, val(__gby_1)) {
//	    count(uid)
//	    ratingAvg: avg(Application.rating)
//	}
//
// Key fields (the fields listed in the groupBy argument) are NOT added as DQL children;
// they appear automatically as predicate-keyed entries inside the DQL @groupby JSON array.
// Only aggregate functions (count, Min, Max, Sum, Avg) are added as children.
func groupByQuery(query schema.Query, authRw *authRewriter) ([]*dql.GraphQuery, error) {
	// mainType is the concrete type being grouped (e.g. Note for groupByNote).
	mainType := query.ConstructedFor()

	dgQuery, rbac := addCommonRules(query, mainType, authRw)
	if rbac == schema.Negative {
		return dgQuery, nil
	}

	// Add user filter.
	filter, _ := query.ArgValue("filter").(map[string]interface{})
	authRw.filterSeed = authRw.rootSeed(&dql.Function{Name: "type", Args: []dql.Arg{{Value: mainType.DgraphName()}}})
	_, varQry := addFilter(dgQuery[0], mainType, filter, authRw, query.Alias())
	authRw.filterSeed = nil
	dgQuery = append(dgQuery, varQry...)

	// Apply auth — after this, dgQuery[0] may have its Func replaced with uid(XRoot)
	// where XRoot is a variable defined by the auth var blocks in dgQuery[1:].
	dgQuery, _ = authRw.addAuthQueries(mainType, dgQuery, rbac)
	dgQuery = applySimilarToPreFilter(dgQuery, nil)

	mainQuery := dgQuery[0]
	mainQuery.IsGroupby = true

	// Parse the groupBy argument.
	// pathMap tracks spec index → dot-separated GraphQL path for nested specs,
	// so completeGroupByResult can label groupKeys correctly.
	groupByArg, _ := query.ArgValue("groupBy").([]interface{})
	pathMap := make(map[int]string) // spec index → "hasStatus.name" etc.
	groupedDirectFields := make(map[string]bool)

	// varBlocks accumulates var() queries for nested specs; emitted before mainQuery.
	var varBlocks []*dql.GraphQuery
	var nestedAuthQrys []*dql.GraphQuery

	for i, spec := range groupByArg {
		specMap, _ := spec.(map[string]interface{})
		fieldObj, _ := specMap["field"].(map[string]interface{})
		by, _ := specMap["by"].(string)
		tz, _ := specMap["tz"].(string)

		pathSegments, dgPreds, edgeTypes, err := resolveGroupByPath(fieldObj, mainType)
		if err != nil {
			return nil, err
		}

		if len(dgPreds) == 1 {
			// Direct field — existing behaviour.
			leafPred := dgPreds[0]
			mainQuery.GroupbyAttrs = append(mainQuery.GroupbyAttrs, dql.GroupByAttr{
				Attr:          leafPred,
				TokenizerName: by,
				Timezone:      tz,
			})
			groupedDirectFields[pathSegments[0]] = true
		} else {
			// Nested path — the correct DQL strategy is:
			//   1. Collect the leaf scalar values mapped to root UIDs in a var() block.
			//   2. Group by val(__gby_N) in the main query block (rooted at rootVar).
			//
			// Example (Company → hasStatus → name):
			//   var(func: uid(CompanyRoot)) {
			//     Company.hasStatus {
			//       __gby_0 as StatusIfc.name
			//     }
			//   }
			//   groupByCompany(func: uid(CompanyRoot)) @groupby(val(__gby_0)) {
			//     count(uid)
			//   }
			//
			// Multiple nested specs are fully supported.
			// Each nested spec is translated to its own auxiliary var() block and aggregated.
			edgePath := dgPreds[:len(dgPreds)-1]
			leafPred := dgPreds[len(dgPreds)-1]
			varName := fmt.Sprintf("__gby_%d", i)

			varBlocks = append(varBlocks, buildValueVarBlock(mainQuery.Func, edgePath, edgeTypes, leafPred, varName, authRw, &nestedAuthQrys))

			mainQuery.GroupbyAttrs = append(mainQuery.GroupbyAttrs, dql.GroupByAttr{
				VarName:       varName,
				IsValueVar:    true,
				TokenizerName: by,
				Timezone:      tz,
			})
			pathMap[i] = strings.Join(pathSegments, ".")
		}
	}

	// Build DQL aggregate-function children from the GraphQL selection set.
	// All aggregates are valid for both direct and nested specs because @groupby
	// runs at root level in both cases.
	isCountAdded := false
	isAggAdded := make(map[string]bool)
	for _, f := range query.SelectionSet() {
		fldName := f.Name()
		if f.Skip() || !f.Include() || fldName == schema.Typename {
			continue
		}
		// groupKeys is assembled in completeGroupByResult, not via DQL children.
		if fldName == "groupKeys" {
			continue
		}
		// Direct key fields appear in the DQL @groupby response automatically;
		// they must not be added as DQL aggregate children.
		if groupedDirectFields[fldName] {
			continue
		}
		if fldName == "count" {
			if !isCountAdded {
				mainQuery.Children = append(mainQuery.Children, &dql.GraphQuery{
					// Use bare count(uid) — NOT "count as count(uid)".
					// Dgraph only allows the variable-assignment form when
					// @groupby is on a UID/edge attribute; for scalar predicates
					// (strings, ints, etc.) bare count(uid) is required and still
					// produces {"count": N} entries inside the @groupby envelope.
					Attr: "count(uid)",
				})
				isCountAdded = true
			}
			continue
		}
		for _, fn := range []string{"Max", "Min", "Sum", "Avg"} {
			if strings.HasSuffix(fldName, fn) {
				if !isAggAdded[fldName] {
					baseName := fldName[:len(fldName)-len(fn)]
					dgPred := mainType.DgraphPredicate(baseName)
					mainQuery.Children = append(mainQuery.Children, &dql.GraphQuery{
						Alias: fldName,
						Attr:  strings.ToLower(fn) + "(" + dgPred + ")",
					})
					isAggAdded[fldName] = true
				}
				break
			}
		}
	}

	// Emit in dependency order:
	//   1. auth/filter var blocks (define root variable)
	//   2. nested-type auth queries
	//   3. nested-spec var() blocks (define __gby_N variables)
	//   4. main @groupby query
	authAndFilterQrys := dgQuery[1:]
	result := make([]*dql.GraphQuery, 0, len(authAndFilterQrys)+len(nestedAuthQrys)+len(varBlocks)+1)
	result = append(result, authAndFilterQrys...)
	result = append(result, nestedAuthQrys...)
	result = append(result, varBlocks...)
	result = append(result, mainQuery)
	return result, nil
}

func passwordQuery(m schema.Query, authRw *authRewriter) (
	[]*dql.GraphQuery, map[string]string, error) {
	xid, uid, err := m.IDArgValue()
	if err != nil {
		return nil, nil, err
	}

	dgQuery := rewriteAsGet(m, uid, xid, authRw)

	// Handle empty dgQuery
	if strings.HasSuffix(dgQuery[0].Attr, "()") {
		return dgQuery, nil, nil
	}

	// mainQuery is the query with check<Type>Password as Attr.
	// It is the first in the list of dgQuery.
	mainQuery := dgQuery[0]

	queriedType := m.Type()
	name := queriedType.PasswordField().Name()
	predicate := queriedType.DgraphPredicate(name)
	password := m.ArgValue(name).(string)

	// Parameterize the password as a DQL variable so the value is bound by
	// the executor rather than interpolated into the query string. This
	// prevents DQL injection via passwords containing characters such as
	// a double-quote.
	const pwdVar = "$pwd0"
	if mainQuery.Args == nil {
		mainQuery.Args = make(map[string]string)
	}
	mainQuery.Args[pwdVar] = "string"

	// This adds the checkPwd function
	op := &dql.GraphQuery{
		Attr:   "checkPwd",
		Func:   mainQuery.Func,
		Filter: mainQuery.Filter,
		Children: []*dql.GraphQuery{{
			Var:  "pwd",
			Attr: fmt.Sprintf(`checkpwd(%s, %s)`, predicate, pwdVar),
		}},
	}

	ft := &dql.FilterTree{
		Op: "and",
		Child: []*dql.FilterTree{{
			Func: &dql.Function{
				Name: "eq",
				Args: []dql.Arg{
					{
						Value: "val(pwd)",
					},
					{
						Value: "1",
					},
				},
			},
		}},
	}

	if mainQuery.Filter != nil {
		ft.Child = append(ft.Child, mainQuery.Filter)
	}

	mainQuery.Filter = ft

	return append(dgQuery, op), map[string]string{pwdVar: password}, nil
}

func intersection(a, b []uint64) []uint64 {
	m := make(map[uint64]bool)
	var c []uint64

	for _, item := range a {
		m[item] = true
	}

	for _, item := range b {
		if _, ok := m[item]; ok {
			c = append(c, item)
		}
	}

	return c
}

// addUID adds UID for every node that we query. Otherwise we can't tell the
// difference in a query result between a node that's missing and a node that's
// missing a single value.  E.g. if we are asking for an Author and only the
// 'text' of all their posts e.g. getAuthor(id: 0x123) { posts { text } }
// If the author has 10 posts but three of them have a title, but no text,
// then Dgraph would just return 7 posts.  And we'd have no way of knowing if
// there's only 7 posts, or if there's more that are missing 'text'.
// But, for GraphQL, we want to know about those missing values.
func addUID(dgQuery *dql.GraphQuery) {
	if len(dgQuery.Children) == 0 {
		return
	}
	hasUid := false
	for _, c := range dgQuery.Children {
		if c.Attr == "uid" {
			hasUid = true
		}
		addUID(c)
	}

	// If uid was already requested by the user then we don't need to add it again.
	if hasUid {
		return
	}
	uidChild := &dql.GraphQuery{
		Attr:  "uid",
		Alias: "dgraph.uid",
	}
	dgQuery.Children = append(dgQuery.Children, uidChild)
}

func rewriteAsQueryByIds(
	field schema.Field,
	uids []uint64,
	authRw *authRewriter,
	queryName string) []*dql.GraphQuery {
	if field == nil {
		return nil
	}

	rbac := authRw.evaluateStaticRules(field.Type())
	dgQuery := []*dql.GraphQuery{{
		Attr: field.DgraphAlias(),
	}}

	if rbac == schema.Negative {
		dgQuery[0].Attr = dgQuery[0].Attr + "()"
		return dgQuery
	}

	dgQuery[0].Func = &dql.Function{
		Name: "uid",
		UID:  uids,
	}

	if ids := idFilter(extractQueryFilter(field), field.Type().IDField()); ids != nil {
		addUIDFunc(dgQuery[0], intersection(ids, uids))
	}

	oldVarName := authRw.varName
	authRw.varName = "__ROOT_VAR_PLACEHOLDER__"

	includedQueries := addArgumentsToField(dgQuery[0], field, authRw, queryName)
	dgQuery = append(dgQuery, includedQueries...)

	// The function getQueryByIds is called for passwordQuery or fetching query result types
	// after making a mutation. In both cases, we want the selectionSet to use the `query` auth
	// rule. queryAuthSelector function is used as selector before calling addSelectionSetFrom function.
	// The original selector function of authRw is stored in oldAuthSelector and used after returning
	// from addSelectionSetFrom function.
	oldAuthSelector := authRw.selector
	authRw.selector = queryAuthSelector
	selectionAuth := addSelectionSetFrom(dgQuery[0], field, authRw)
	authRw.selector = oldAuthSelector

	addUID(dgQuery[0])
	addCascadeDirective(dgQuery[0], field)

	dgQuery, authVarSubst := authRw.addAuthQueries(field.Type(), dgQuery, rbac)

	generatedVarName := authRw.varName
	authRw.varName = oldVarName

	// Substitute the generated root variable name in place of the __ROOT_VAR_PLACEHOLDER__ placeholder.
	// Since addAuthQueries has now run, it has generated a real, sequential variable name for the root.
	if generatedVarName != "" && generatedVarName != "__ROOT_VAR_PLACEHOLDER__" {
		placeholderSubst := map[string]string{"__ROOT_VAR_PLACEHOLDER__": generatedVarName}
		applyAuthVarSubstToQueries(selectionAuth, placeholderSubst)
		applyAuthVarSubstToQueries(dgQuery, placeholderSubst)
	}

	if len(selectionAuth) > 0 {
		// Dedup field-level auth var blocks and propagate new substitutions
		// into authVarSubst before applying it to selectionAuth.
		selectionAuth, authVarSubst = deduplicateSelectionAuth(selectionAuth, dgQuery, authVarSubst)
		applyAuthVarSubstToQueries(selectionAuth, authVarSubst)
		dgQuery = append(dgQuery, selectionAuth...)
	}

	return dgQuery
}

// addArgumentsToField adds various different arguments to a field, such as
// filter, order and pagination.
func addArgumentsToField(dgQuery *dql.GraphQuery,
	field schema.Field,
	auth *authRewriter,
	queryName string) []*dql.GraphQuery {
	filter, _ := field.ArgValue("filter").(map[string]interface{})
	_, varQry := addFilter(dgQuery, field.Type(), filter, auth, queryName)
	addOrder(dgQuery, field)
	addPagination(dgQuery, field, auth)
	return varQry
}

func addTopLevelTypeFilter(query *dql.GraphQuery, field schema.Field) {
	addTypeFilter(query, field.Type())
}

func rewriteAsGet(
	query schema.Query,
	uid uint64,
	xidArgToVal map[string]string,
	auth *authRewriter) []*dql.GraphQuery {

	var dgQuery []*dql.GraphQuery
	rbac := auth.evaluateStaticRules(query.Type())

	// If Get query is for Type and none of the authrules are satisfied, then it is
	// caught here but in case of interface, we need to check validity on each
	// implementing type as Rules for the interface are made empty.
	if rbac == schema.Negative {
		return []*dql.GraphQuery{{Attr: query.DgraphAlias() + "()"}}
	}

	// For interface, empty query should be returned if Auth rules are
	// not satisfied even for a single implementing type
	if query.Type().IsInterface() {
		implementingTypesHasFailedRules := false
		implementingTypes := query.Type().ImplementingTypes()
		for _, typ := range implementingTypes {
			if auth.evaluateStaticRules(typ) != schema.Negative {
				implementingTypesHasFailedRules = true
			}
		}

		if !implementingTypesHasFailedRules {
			return []*dql.GraphQuery{{Attr: query.Name() + "()"}}
		}
	}

	if len(xidArgToVal) == 0 {
		dgQuery = rewriteAsQueryByIds(query, []uint64{uid}, auth, query.Alias())

		// Add the type filter to the top level get query. When the auth has been written into the
		// query the top level get query may be present in query's children.
		addTopLevelTypeFilter(dgQuery[0], query)

		return dgQuery
	}
	// iterate over map in sorted order to ensure consistency
	xids := make([]string, len(xidArgToVal))
	i := 0
	for k := range xidArgToVal {
		xids[i] = k
		i++
	}
	sort.Strings(xids)
	xidArgNameToDgPredMap := query.XIDArgs()
	var flt []*dql.FilterTree
	for _, xid := range xids {
		eqXidFuncTemp := &dql.Function{
			Name: "eq",
			Args: []dql.Arg{
				{Value: xidArgNameToDgPredMap[xid]},
				{Value: maybeQuoteArg("eq", xidArgToVal[xid])},
			},
		}
		flt = append(flt, &dql.FilterTree{
			Func: eqXidFuncTemp,
		})
	}
	if uid > 0 {
		dgQuery = []*dql.GraphQuery{{
			Attr: query.DgraphAlias(),
			Func: &dql.Function{
				Name: "uid",
				UID:  []uint64{uid},
			},
		}}
		dgQuery[0].Filter = &dql.FilterTree{
			Op:    "and",
			Child: flt,
		}

	} else {
		dgQuery = []*dql.GraphQuery{{
			Attr: query.DgraphAlias(),
			Func: flt[0].Func,
		}}
		if len(flt) > 1 {
			dgQuery[0].Filter = &dql.FilterTree{
				Op:    "and",
				Child: flt[1:],
			}
		}
	}

	// Apply query auth rules even for password query
	oldAuthSelector := auth.selector
	auth.selector = queryAuthSelector
	selectionAuth := addSelectionSetFrom(dgQuery[0], query, auth)
	auth.selector = oldAuthSelector

	addUID(dgQuery[0])
	addTypeFilter(dgQuery[0], query.Type())
	addCascadeDirective(dgQuery[0], query)

	dgQuery, authVarSubst := auth.addAuthQueries(query.Type(), dgQuery, rbac)

	if len(selectionAuth) > 0 {
		// Dedup field-level auth var blocks and propagate new substitutions
		// into authVarSubst before applying it to selectionAuth.
		selectionAuth, authVarSubst = deduplicateSelectionAuth(selectionAuth, dgQuery, authVarSubst)
		applyAuthVarSubstToQueries(selectionAuth, authVarSubst)
		dgQuery = append(dgQuery, selectionAuth...)
	}

	return dgQuery
}

// rewriteAsSimilarByIdQuery
//
// rewrites SimilarById graphQL query to nested DQL query blocks
// Example rewrittern query:
//
//			query {
//			    var(func: eq(Product.id, "0528012398")) @filter(type(Product)) {
//			        vec as Product.embedding
//			    }
//			    var() {
//			        v1 as max(val(vec))
//			    }
//			    var(func: similar_to(Product.embedding, 8, val(v1))) {
//			        v2 as Product.embedding
//			        distance as math((v2 - v1) dot (v2 - v1))
//			    }
//			    querySimilarProductById(func: uid(distance)
//	             @filter(Product.id != "0528012398"), orderasc: val(distance)) {
//			        Product.id : Product.id
//			        Product.description : Product.description
//			        Product.title : Product.title
//			        Product.imageUrl : Product.imageUrl
//			        Product.vector_distance : val(distance)
//			        dgraph.uid : uid
//			    }
//		 }
func rewriteAsSimilarByIdQuery(
	query schema.Query,
	uid uint64,
	xidArgToVal map[string]string,
	auth *authRewriter) []*dql.GraphQuery {

	// Get graphQL arguments
	typ := query.Type()
	similarBy := query.ArgValue(schema.SimilarByArgName).(string)
	pred := typ.DgraphPredicate(similarBy)
	topK := query.ArgValue(schema.SimilarTopKArgName)
	similarByField := typ.Field(similarBy)
	metric := similarByField.EmbeddingSearchMetric()
	distanceFormula := "math(sqrt((v2 - v1) dot (v2 - v1)))" // default - euclidean

	if metric == schema.SimilarSearchMetricDotProduct {
		distanceFormula = "math(1.0 - (v1 dot v2))"
	} else if metric == schema.SimilarSearchMetricCosine {
		distanceFormula = "math(1.0 - ((v1 dot v2) / sqrt( (v1 dot v1) * (v2 dot v2) )))"
	}

	// First generate the query to fetch the uid
	// for the given id. For Example,
	// var(func: eq(Product.id, "0528012398")) @filter(type(Product)) {
	// 	vec as Product.embedding
	// }
	dgQuery := rewriteAsGet(query, uid, xidArgToVal, auth)
	lastQuery := dgQuery[len(dgQuery)-1]
	// Turn the root query into "var"
	lastQuery.Attr = "var"
	// Save the result to be later used for the last query block, sortQuery
	result := lastQuery.Children

	// define the variable "vec" for the search vector
	lastQuery.Children = []*dql.GraphQuery{{
		Attr: pred,
		Var:  "vec",
	}}

	// Turn the variable into a "const" by
	// remembering the  max of it.
	// The lookup is going to return exactly one uid
	// anyway. For example,
	// var() {
	//	 v1 as max(val(vec))
	// }
	aggQuery := &dql.GraphQuery{
		Attr: "var" + "()",
		Children: []*dql.GraphQuery{
			{
				Var:  "v1",
				Attr: "max(val(vec))",
			},
		},
	}

	// Similar_to query, computes the distance for
	// ordering the result later.
	// Example:
	// var(func: similar_to(Product.embedding, 8, val(v1))) {
	//	  v2 as Product.embedding
	//	  distance as math((v2 - v1) dot (v2 - v1))
	//  }
	similarToArgs := []dql.Arg{
		{
			Value: pred,
		},
		{
			Value: fmt.Sprintf("%v", topK),
		},
		{
			Value: "val(v1)",
		},
	}

	// Add optional ef parameter if provided (using "ef: value" format)
	if ef := query.ArgValue(schema.SimilarEfArgName); ef != nil {
		similarToArgs = append(similarToArgs,
			dql.Arg{Value: fmt.Sprintf("%s: %v", schema.SimilarEfArgName, ef)},
		)
	}

	// Add optional distance_threshold parameter if provided (using "distance_threshold: value" format)
	if dt := query.ArgValue(schema.SimilarDistanceThresholdArgName); dt != nil {
		similarToArgs = append(similarToArgs,
			dql.Arg{Value: fmt.Sprintf("%s: %v", schema.SimilarDistanceThresholdArgName, dt)},
		)
	}

	similarQuery := &dql.GraphQuery{
		Attr: "var",
		Children: []*dql.GraphQuery{
			{
				Var:  "v2",
				Attr: pred,
			},
			{
				Var:  "distance",
				Attr: distanceFormula,
			},
		},
		Func: &dql.Function{
			Name: "similar_to",
			Args: similarToArgs,
		},
	}

	// Rename the distance as <Type>.vector_distance
	distance := &dql.GraphQuery{
		Alias: typ.Name() + "." + schema.SimilarQueryDistanceFieldName,
		Attr:  "val(distance)",
	}

	var found bool = false
	for _, child := range result {
		if child.Alias == typ.Name()+"."+schema.SimilarQueryDistanceFieldName {
			child.Attr = "val(distance)"
			found = true
			break
		}
	}
	if !found {
		result = append(result, distance)
	}

	// order the result by euclidean distance, For example,
	//	 querySimilarProductById(func: uid(distance), orderasc: val(distance)) {
	//	     Product.id : Product.id
	//	     Product.description : Product.description
	//	     Product.title : Product.title
	//	     Product.imageUrl : Product.imageUrl
	//	     Product.vector_distance : val(distance)
	//	     dgraph.uid : uid
	//	  }
	//	 }
	sortQuery := &dql.GraphQuery{
		Attr:     query.DgraphAlias(),
		Children: result,
		Func: &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: "distance"}},
		},
		Order: []*pb.Order{{Attr: "val(distance)", Desc: false}},
	}
	addArgumentsToField(sortQuery, query, auth, query.Alias())

	dgQuery = append(dgQuery, aggQuery, similarQuery, sortQuery)
	return dgQuery
}

// rewriteAsSimilarByEmbeddingQuery
//
// rewrites SimilarByEmbedding graphQL query to nested DQL query blocks
// Example rewrittern query:
//
//		query gQLTodQL($search_vector: float32vector = "<json array of float>") {
//		    var(func: similar_to(Product.embedding, 8, $search_vector)) {
//		        v2 as Product.embedding
//		        distance as math((v2 - $search_vector) dot (v2 - $search_vector))
//		    }
//		    querySimilarProductById(func: uid(distance),
//	             @filter(Product.id != "0528012398"), orderasc: val(distance)) {
//		        Product.id : Product.id
//		        Product.description : Product.description
//		        Product.title : Product.title
//		        Product.imageUrl : Product.imageUrl
//		        Product.vector_distance : val(distance)
//		        dgraph.uid : uid
//		     }
//		 }
func rewriteAsSimilarByEmbeddingQuery(
	query schema.Query, auth *authRewriter) []*dql.GraphQuery {

	dgQuery := rewriteAsQuery(query, auth, query.Alias())

	// Remember dgQuery[0].Children as result type for the last block
	// in the rewritten query
	result := dgQuery[0].Children
	typ := query.Type()

	// Get all the arguments from graphQL query
	similarBy := query.ArgValue(schema.SimilarByArgName).(string)
	pred := typ.DgraphPredicate(similarBy)
	topK := query.ArgValue(schema.SimilarTopKArgName)
	distanceArg := query.ArgValue("distance")
	var distanceThreshold float32
	if distanceArg != nil {
		var err error
		dist, err := strconv.ParseFloat(fmt.Sprintf("%v", distanceArg), 32)
		if err == nil {
			distanceThreshold = float32(dist)
		}
	}

	similarByField := typ.Field(similarBy)
	var vecStr []byte
	if similarByField.HasEmbeddingProvider() {
		// Text input, need to generate embedding
		text, ok := query.ArgValue(schema.SimilarTextArgName).(string)
		if !ok {
			// This should not happen if validation is correct.
			return []*dql.GraphQuery{}
		}
		embedding, err := similarByField.GenerateEmbedding(text)
		if err != nil {
			// How to handle this error?
			// For now, I will just log it and return an empty query.
			glog.Errorf("Failed to generate embedding: %v", err)
			return []*dql.GraphQuery{}
		}
		vecStr, _ = json.Marshal(embedding)
	} else {
		// Vector input
		vecArg := query.ArgValue(schema.SimilarVectorArgName)
		if vecArg != nil {
			vec := vecArg.([]interface{})
			vecStr, _ = json.Marshal(vec)
		}
	}

	metric := similarByField.EmbeddingSearchMetric()
	distanceFormula := "math(sqrt((v2 - $search_vector) dot (v2 - $search_vector)))" // default = euclidean

	if metric == schema.SimilarSearchMetricDotProduct {
		distanceFormula = "math(1.0 - (($search_vector) dot v2))"
	} else if metric == schema.SimilarSearchMetricCosine {
		distanceFormula = "math(1.0 - ((($search_vector) dot v2) / sqrt( (($search_vector) dot ($search_vector))" +
			" * (v2 dot v2) )))"
	}

	// Save vectorString as a query variable, $search_vector
	if dgQuery[0].Args == nil {
		dgQuery[0].Args = make(map[string]string)
	}
	dgQuery[0].Args["$search_vector"] = " float32vector = \"" + string(vecStr) + "\""
	thisFilter := &dql.FilterTree{
		Func: dgQuery[0].Func,
	}

	// create the similar_to function and move existing root function
	// to the filter tree
	addToFilterTree(dgQuery[0], thisFilter)

	// Create similar_to as the root function, passing $search_vector as
	// the search vector
	dgQuery[0].Attr = "var"
	similarToArgs := []dql.Arg{
		{
			Value: pred,
		},
		{
			Value: fmt.Sprintf("%v", topK),
		},
		{
			Value: "$search_vector",
		},
	}

	// Add optional ef parameter if provided (using "ef: value" format)
	if ef := query.ArgValue(schema.SimilarEfArgName); ef != nil {
		similarToArgs = append(similarToArgs,
			dql.Arg{Value: fmt.Sprintf("%s: %v", schema.SimilarEfArgName, ef)},
		)
	}

	// Add optional distance_threshold parameter if provided (using "distance_threshold: value" format)
	if dt := query.ArgValue(schema.SimilarDistanceThresholdArgName); dt != nil {
		similarToArgs = append(similarToArgs,
			dql.Arg{Value: fmt.Sprintf("%s: %v", schema.SimilarDistanceThresholdArgName, dt)},
		)
	} else if distanceThreshold != 0 {
		similarToArgs = append(similarToArgs,
			dql.Arg{Value: fmt.Sprintf("%s: %v", schema.SimilarDistanceThresholdArgName, distanceThreshold)},
		)
	}
	dgQuery[0].Func = &dql.Function{
		Name: "similar_to",
		Args: similarToArgs,
	}

	// Compute the euclidean distance between the neighbor
	// and the search vector
	dgQuery[0].Children = []*dql.GraphQuery{
		{
			Var:  "v2",
			Attr: pred,
		},
		{
			Var:  "distance",
			Attr: distanceFormula,
		},
	}

	// Rename distance as <Type>.vector_distance
	distance := &dql.GraphQuery{
		Alias: typ.Name() + "." + schema.SimilarQueryDistanceFieldName,
		Attr:  "val(distance)",
	}

	var found bool = false
	for _, child := range result {
		if child.Alias == typ.Name()+"."+schema.SimilarQueryDistanceFieldName {
			child.Attr = "val(distance)"
			found = true
			break
		}
	}
	if !found {
		result = append(result, distance)
	}

	// order by distance
	sortQuery := &dql.GraphQuery{
		Attr:     query.DgraphAlias(),
		Children: result,
		Func: &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: "distance"}},
		},
		Order: []*pb.Order{{Attr: "val(distance)", Desc: false}},
	}

	dgQuery = append(dgQuery, sortQuery)
	return dgQuery
}

// Adds common RBAC and UID, Type rules to DQL query.
// This function is used by rewriteAsQuery and aggregateQuery functions
func addCommonRules(
	field schema.Field,
	fieldType schema.Type,
	authRw *authRewriter) ([]*dql.GraphQuery, schema.RuleResult) {
	rbac := authRw.evaluateStaticRules(fieldType)
	dgQuery := &dql.GraphQuery{
		Attr: field.DgraphAlias(),
	}

	if rbac == schema.Negative {
		dgQuery.Attr = dgQuery.Attr + "()"
		return []*dql.GraphQuery{dgQuery}, rbac
	}

	// When rewriting auth rules, they always start like
	// Todo2 as var(func: uid(Todo1)) @cascade {
	// Where Todo1 is the variable generated from the filter of the field
	// we are adding auth to.
	// Except for the case in which filter in auth rules is on field of
	// ID type. In this situation we write it as:
	// Todo2 as var(func: uid(0x5....)) @cascade {
	// We first check ids in the query filter and rewrite accordingly.
	ids := idFilter(extractQueryFilter(field), fieldType.IDField())

	// Todo: Add more comments to this block.
	// OPTIMIZATION: If we are a standard read query with a pre-computed Auth variable (varName != ""),
	// rewrite the root query using the uid() function to completely bypass the O(N) full class scan.
	if authRw != nil && (authRw.isWritingAuth || authRw.filterByUid || authRw.varName != "") &&
		(authRw.varName != "" || authRw.parentVarName != "") && ids == nil {
		authRw.addVariableUIDFunc(dgQuery)
		// This is executed when querying while performing delete mutation request since
		// in case of delete mutation we already have variable `MutationQueryVar` at root level.
		if authRw.filterByUid || (!authRw.isWritingAuth && authRw.varName != "") {
			// Since the variable is only added at the top level we reset the `authRW` variables.
			authRw.varName = ""
			authRw.filterByUid = false
		}
	} else if ids != nil {
		addUIDFunc(dgQuery, ids)
	} else {
		addTypeFunc(dgQuery, fieldType.DgraphName())
	}
	return []*dql.GraphQuery{dgQuery}, rbac
}

func rewriteAsQuery(field schema.Field, authRw *authRewriter, queryName string) []*dql.GraphQuery {
	dgQuery, rbac := addCommonRules(field, field.Type(), authRw)
	if rbac == schema.Negative {
		return dgQuery
	}

	oldVarName := authRw.varName
	authRw.varName = "__ROOT_VAR_PLACEHOLDER__"

	// the records the filter is asked of: the query's own root (its type, or the ids it names)
	authRw.filterSeed = authRw.rootSeed(dgQuery[0].Func)
	varQry := addArgumentsToField(dgQuery[0], field, authRw, queryName)
	authRw.filterSeed = nil
	dgQuery = append(dgQuery, varQry...)

	selectionAuth := addSelectionSetFrom(dgQuery[0], field, authRw)
	// we don't need to query uid for auth queries, as they always have at least one field in their
	// selection set.
	if !authRw.writingAuth() {
		addUID(dgQuery[0])
	}
	addCascadeDirective(dgQuery[0], field)

	dgQuery, authVarSubst := authRw.addAuthQueries(field.Type(), dgQuery, rbac)

	generatedVarName := authRw.varName
	authRw.varName = oldVarName

	// Substitute the generated root variable name in place of the __ROOT_VAR_PLACEHOLDER__ placeholder.
	// Since addAuthQueries has now run, it has generated a real, sequential variable name for the root.
	if generatedVarName != "" && generatedVarName != "__ROOT_VAR_PLACEHOLDER__" {
		placeholderSubst := map[string]string{"__ROOT_VAR_PLACEHOLDER__": generatedVarName}
		applyAuthVarSubstToQueries(selectionAuth, placeholderSubst)
		applyAuthVarSubstToQueries(dgQuery, placeholderSubst)
	}

	dgQuery = applySimilarToPreFilter(dgQuery, nil)

	if len(selectionAuth) > 0 {
		// Dedup field-level auth var blocks (selectionAuth was never included in the
		// addAuthQueries dedup pass). Merge any new substitutions into authVarSubst
		// so the combined map covers both root-auth and field-auth deduplication.
		// This also propagates new substitutions to dgQuery filter-path var blocks
		// so that uid() refs to deduplicated-away vars (e.g. Workspace_Auth16) are
		// resolved before the query is submitted to Dgraph.
		selectionAuth, authVarSubst = deduplicateSelectionAuth(selectionAuth, dgQuery, authVarSubst)
		applyAuthVarSubstToQueries(selectionAuth, authVarSubst)
		return append(dgQuery, selectionAuth...)
	}

	dgQuery = rootQueryOptimization(dgQuery, field.Type())
	return dgQuery
}

func isAuthBlock(q *dql.GraphQuery) bool {
	if q == nil {
		return false
	}
	if strings.Contains(q.Var, "_Auth") {
		return true
	}
	for _, child := range q.Children {
		if strings.Contains(child.Var, "_Auth") {
			return true
		}
		if isAuthBlock(child) {
			return true
		}
	}
	return false
}

func collectSchemaTypes(t schema.Type, visited map[string]schema.Type) {
	if t == nil {
		return
	}
	name := t.Name()
	if name == "" {
		name = t.DgraphName()
	}
	if name == "" {
		return
	}
	if _, ok := visited[name]; ok {
		return
	}
	visited[name] = t

	// Recursively collect Union members
	if t.IsUnion() {
		for _, m := range t.UnionMembers(nil) {
			collectSchemaTypes(m, visited)
		}
	}

	// Recursively collect Implementing Types of Interfaces
	if t.IsInterface() {
		for _, impl := range t.ImplementingTypes() {
			collectSchemaTypes(impl, visited)
		}
	}

	for _, fld := range t.Fields() {
		if fld != nil && fld.Type() != nil {
			collectSchemaTypes(fld.Type(), visited)
		}
	}
}

func hasUidFilter(ft *dql.FilterTree) bool {
	if ft == nil {
		return false
	}
	if ft.Func != nil && ft.Func.Name == "uid" {
		return true
	}
	for _, child := range ft.Child {
		if hasUidFilter(child) {
			return true
		}
	}
	return false
}

func isSelectiveSearchField(fld schema.FieldDefinition) bool {
	if fld == nil {
		return false
	}
	return fld.HasHashFilter()
}

func findAndExtractSelectiveAnchor(ft *dql.FilterTree, currentType schema.Type, typesMap map[string]schema.Type) *dql.Function {
	if ft == nil {
		return nil
	}

	// Case 1: Simple leaf node representing a function
	if ft.Func != nil {
		if ft.Func.Name == "eq" || ft.Func.Name == "in" {
			if len(ft.Func.Args) > 0 {
				attr := ft.Func.Args[0].Value

				// Resolve the field definition from the schema
				var fld schema.FieldDefinition
				parts := strings.Split(attr, ".")
				if len(parts) == 2 {
					typeName := parts[0]
					fieldName := parts[1]
					if t, ok := typesMap[typeName]; ok {
						fld = t.Field(fieldName)
					}
				} else if currentType != nil {
					fld = currentType.Field(attr)
				}

				// Schema-driven selectivity rule: Is the field of ID type, marked with @id, or a selective search anchor?
				if fld != nil && (fld.IsID() || fld.HasIDDirective() || isSelectiveSearchField(fld)) {
					extracted := ft.Func
					ft.Func = nil // Remove from filter tree
					return extracted
				}
			}
		}
	}

	// Case 2: Compound logical tree (AND/OR/NOT)
	for i, child := range ft.Child {
		if anchor := findAndExtractSelectiveAnchor(child, currentType, typesMap); anchor != nil {
			// Clean up any empty/null branches in the child list to keep DQL valid
			if child.Func == nil && len(child.Child) == 0 {
				ft.Child = append(ft.Child[:i], ft.Child[i+1:]...)
			}
			return anchor
		}
	}

	return nil
}

func optimizeQueryBlock(q *dql.GraphQuery, typesMap map[string]schema.Type) {
	if q == nil {
		return
	}

	// Only optimize block if it is an authorization query block (contains _Auth variables)
	if isAuthBlock(q) && q.Func != nil && q.Func.Name == "type" {
		var currentType schema.Type
		if len(q.Func.Args) > 0 {
			currentType = typesMap[q.Func.Args[0].Value]
		}

		// If there is any UID filter in the tree, defer to UID query plan inversion (applyQueryPlanInversion)
		if !hasUidFilter(q.Filter) {
			if anchor := findAndExtractSelectiveAnchor(q.Filter, currentType, typesMap); anchor != nil {
				typeScanFunc := q.Func
				q.Func = anchor
				typeFilter := &dql.FilterTree{Func: typeScanFunc}
				if q.Filter == nil {
					q.Filter = typeFilter
				} else {
					if q.Filter.Func == nil && len(q.Filter.Child) == 0 {
						q.Filter = typeFilter
					} else {
						q.Filter = &dql.FilterTree{
							Op:    "and",
							Child: []*dql.FilterTree{q.Filter, typeFilter},
						}
					}
				}
			}
		}
	}

	for _, child := range q.Children {
		optimizeQueryBlock(child, typesMap)
	}
}

func cloneArg(a dql.Arg) dql.Arg {
	return dql.Arg{
		Value:      a.Value,
		IsValueVar: a.IsValueVar,
		IsDQLVar:   a.IsDQLVar,
	}
}

func cloneFunction(f *dql.Function) *dql.Function {
	if f == nil {
		return nil
	}
	cloned := &dql.Function{
		Name:    f.Name,
		Lang:    f.Lang,
		IsCount: f.IsCount,
	}
	if f.Args != nil {
		cloned.Args = make([]dql.Arg, len(f.Args))
		for i, arg := range f.Args {
			cloned.Args[i] = cloneArg(arg)
		}
	}
	if f.UID != nil {
		cloned.UID = append([]uint64(nil), f.UID...)
	}
	return cloned
}

func cloneFilterTree(ft *dql.FilterTree) *dql.FilterTree {
	if ft == nil {
		return nil
	}
	cloned := &dql.FilterTree{
		Op:   ft.Op,
		Func: cloneFunction(ft.Func),
	}
	if ft.Child != nil {
		cloned.Child = make([]*dql.FilterTree, len(ft.Child))
		for i, child := range ft.Child {
			cloned.Child[i] = cloneFilterTree(child)
		}
	}
	return cloned
}

func cloneGraphQuery(q *dql.GraphQuery) *dql.GraphQuery {
	if q == nil {
		return nil
	}
	cloned := &dql.GraphQuery{
		UID:              append([]uint64(nil), q.UID...),
		Attr:             q.Attr,
		Langs:            append([]string(nil), q.Langs...),
		Alias:            q.Alias,
		IsCount:          q.IsCount,
		IsInternal:       q.IsInternal,
		IsGroupby:        q.IsGroupby,
		Var:              q.Var,
		NeedsVar:         append([]dql.VarContext(nil), q.NeedsVar...),
		Func:             cloneFunction(q.Func),
		Expand:           q.Expand,
		Order:            append([]*pb.Order(nil), q.Order...),
		Filter:           cloneFilterTree(q.Filter),
		MathExp:          q.MathExp,
		Normalize:        q.Normalize,
		Recurse:          q.Recurse,
		RecurseArgs:      q.RecurseArgs,
		ShortestPathArgs: q.ShortestPathArgs,
		Cascade:          append([]string(nil), q.Cascade...),
		IgnoreReflex:     q.IgnoreReflex,
		Template:         q.Template,
		Facets:           q.Facets,
		FacetsFilter:     cloneFilterTree(q.FacetsFilter),
		GroupbyAttrs:     append([]dql.GroupByAttr(nil), q.GroupbyAttrs...),
		AllowedPreds:     append([]string(nil), q.AllowedPreds...),
		IsEmpty:          q.IsEmpty,
	}
	if q.Args != nil {
		cloned.Args = make(map[string]string)
		for k, v := range q.Args {
			cloned.Args[k] = v
		}
	}
	if q.Children != nil {
		cloned.Children = make([]*dql.GraphQuery, len(q.Children))
		for i, child := range q.Children {
			cloned.Children[i] = cloneGraphQuery(child)
		}
	}
	return cloned
}

func rootQueryOptimization(dgQuery []*dql.GraphQuery, rootType schema.Type) []*dql.GraphQuery {
	if len(dgQuery) == 0 || dgQuery[0] == nil {
		return dgQuery
	}

	// Deep-copy all queries to prevent corrupting shared, cached, or global auth query blocks!
	clonedQuery := make([]*dql.GraphQuery, len(dgQuery))
	for i, q := range dgQuery {
		clonedQuery[i] = cloneGraphQuery(q)
	}

	// 1. Maintain 100% backward compatibility for the legacy top-level flat eq promotion
	if clonedQuery[0].Filter != nil && clonedQuery[0].Filter.Func != nil &&
		clonedQuery[0].Filter.Func.Name == "eq" && clonedQuery[0].Func.Name == "type" {
		rootFunc := clonedQuery[0].Func
		clonedQuery[0].Func = clonedQuery[0].Filter.Func
		clonedQuery[0].Filter.Func = rootFunc
		return clonedQuery
	}

	// Crawl from the root schema type to find all reachable types in this request's schema context
	typesMap := make(map[string]schema.Type)
	collectSchemaTypes(rootType, typesMap)

	// 2. Otherwise, run our schema-driven recursive selective filter promotion on all blocks in the slice (including root if it's an auth block)
	for _, q := range clonedQuery {
		optimizeQueryBlock(q, typesMap)
	}
	return clonedQuery
}

func (authRw *authRewriter) writingAuth() bool {
	return authRw != nil && authRw.isWritingAuth

}

// addAuthQueries takes a field and the GraphQuery that has so far been constructed for
// the field and builds any auth queries that are need to restrict the result to only
// the nodes authorized to be queried, returning a new graphQuery that does the
// original query and the auth.
func (authRw *authRewriter) addAuthQueries(
	typ schema.Type,
	dgQuery []*dql.GraphQuery,
	rbacEval schema.RuleResult) ([]*dql.GraphQuery, map[string]string) {

	// There's no need to recursively inject auth queries into other auth queries, so if
	// we are already generating an auth query, there's nothing to add.
	if authRw == nil || authRw.isWritingAuth {
		return dgQuery, nil
	}

	if authRw.varName == "" || authRw.varName == "__ROOT_VAR_PLACEHOLDER__" {
		authRw.varName = authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
	}

	fldAuthQueries, filter := authRw.rewriteAuthQueries(typ)

	// If We are adding AuthRules on an Interfaces's operation,
	// we need to construct auth filters by verifying Auth rules on the
	// implementing types.

	if typ.IsInterface() {
		// First we fetch the list of Implementing types here
		implementingTypes := make([]schema.Type, 0)
		for _, object := range typ.ImplementingTypes() {
			if authRw.allowedTypesForEdge != nil {
				if allowed, exists := authRw.allowedTypesForEdge[typ.Name()]; exists {
					isAllowed := false
					for _, a := range allowed {
						if a == object.Name() {
							isAllowed = true
							break
						}
					}
					if !isAllowed {
						continue
					}
				}
			}
			implementingTypes = append(implementingTypes, object)
		}

		var qrys []*dql.GraphQuery
		var filts []*dql.FilterTree
		implementingTypesHasAuthRules := false
		for _, object := range implementingTypes {

			// It could be the case that None of implementing Types have Auth Rules, which clearly
			// indicates that neither the interface, nor any of the implementing type has its own
			// Auth rules.
			// ImplementingTypeHasAuthRules is set to true even if one of the implemented type have
			// Auth rules or Interface has its own auth rule, in the latter case, all the
			// implemented types must have inherited those auth rules.
			if object.AuthRules().Rules != nil {
				implementingTypesHasAuthRules = true
			}

			// First Check if the Auth Rules of the given type are satisfied or not.
			// It might be possible that auth rule inherited from some other interface
			// is not being satisfied. In that case we have to Drop this type
			rbac := authRw.evaluateStaticRules(object)
			if rbac == schema.Negative {
				continue
			}

			// Form Query Like Todo_1 as var(func: type(Todo)).
			// NOTE: the variable name is allocated now so that rewriteAuthQueries
			// can pass it as varName to auth sub-rules, but the var block itself is
			// NOT emitted yet. We defer the emit until we know whether the resulting
			// auth queries actually consume it (see below).
			//
			// Background: Dgraph rejects queries where a variable is defined but
			// never referenced. For types whose @auth rules traverse from
			// type(Workspace) (e.g. Note, EmailOutbound), none of the generated DQL
			// auth blocks are rooted at uid(queryVar), so emitting the root
			// type-scan var unconditionally would create a phantom variable.
			queryVar := authRw.varGen.Next(object, "", "", authRw.isWritingAuth)
			var varQry *dql.GraphQuery
			if authRw.parentRelationVar != "" && authRw.parentRelationPred != "" {
				varQry = &dql.GraphQuery{
					Attr: "var",
					Func: &dql.Function{
						Name: "uid",
						Args: []dql.Arg{{Value: authRw.parentRelationVar}},
					},
					Children: []*dql.GraphQuery{
						{
							Attr: authRw.parentRelationPred,
							Var:  queryVar,
						},
					},
				}
			} else if authRw.forceForward && authRw.isSelective && authRw.varName != "" {
				// OPTIMIZATION: For selective queries on interfaces (such as single-record or ID-filtered lookups),
				// compiling a generic type scan like type(ConcreteType) results in extremely slow O(N) database-wide scans.
				// By detecting that a selective parent variable context (varName) is available and the query is selective,
				// we root the concrete implementing type's authorization query directly on that selective parent variable
				// and filter by the concrete type. This transitions evaluation complexity from O(N) global table scans
				// to O(1) direct parent-rooted lookups.
				varQry = &dql.GraphQuery{
					Attr: "var",
					Var:  queryVar,
					Func: &dql.Function{
						Name: "uid",
						Args: []dql.Arg{{Value: authRw.varName}},
					},
					Filter: &dql.FilterTree{
						Func: &dql.Function{
							Name: "type",
							Args: []dql.Arg{{Value: object.Name()}},
						},
					},
				}
			} else {
				varQry = &dql.GraphQuery{
					Attr: "var",
					Var:  queryVar,
					Func: &dql.Function{
						Name: "type",
						Args: []dql.Arg{{Value: object.Name()}},
					},
				}
			}

			// Form Auth Queries for the given object
			objAuthQueries, objfilter := (&authRewriter{
				grants:              authRw.grants,
				authVariables:       authRw.authVariables,
				varGen:              authRw.varGen,
				varName:             queryVar,
				selector:            authRw.selector,
				parentVarName:       authRw.parentVarName,
				parentRelationVar:   authRw.parentRelationVar,
				parentRelationPred:  authRw.parentRelationPred,
				hasAuthRules:        authRw.hasAuthRules,
				cascadeVarCache:     authRw.cascadeVarCache,
				forceForward:        authRw.forceForward,
				isSelective:         authRw.isSelective,
				allowedTypesForEdge: authRw.allowedTypesForEdge,
			}).rewriteAuthQueries(object)

			// 1. If there is no Auth Query for the Given type then it means that
			// neither the inherited interface, nor this type has any Auth rules.
			// In this case the query must return all the nodes of this type.
			// Then we put uid(queryVar) with OR in the main query filter, and
			// rootQry will reference it — so the var block must be emitted.
			// 2. If rbac evaluates to `Positive` which means RBAC rule is satisfied.
			// Either it is the only auth rule, or it is present with `OR`, which means
			// query must return all the nodes of this type. rootQry will reference
			// uid(queryVar) directly — so the var block must be emitted.
			if (len(objAuthQueries) == 0 && objfilter == nil) || rbac == schema.Positive {
				// Both paths produce uid(queryVar) in rootQry's OR-filter; emit the block.
				qrys = append(qrys, varQry)
				objfilter = &dql.FilterTree{
					Func: &dql.Function{
						Name: "uid",
						Args: []dql.Arg{{Value: queryVar, IsValueVar: false, IsDQLVar: false}},
					},
				}
				filts = append(filts, objfilter)
			} else {
				// Auth queries exist. Only emit the root type-scan var block when
				// the auth queries are actually rooted at uid(queryVar) — i.e. they
				// use direct entity traversal (Job, Candidate, Company, Contact…).
				// Workspace-traversal auth rules (Note, EmailOutbound…) start from
				// type(Workspace) and never reference the entity root var, so
				// emitting varQry for them would produce a phantom variable that
				// causes Dgraph to reject the query with "defined but not used".
				if authQueriesReferenceVar(objAuthQueries, queryVar) || filterTreeReferencesVar(objfilter, queryVar) {
					qrys = append(qrys, varQry)
				}
				qrys = append(qrys, objAuthQueries...)
				if len(objAuthQueries) == 0 {
					// The rule came back as a filter with no block of its own (the caller's
					// grants compiled it against the records that pass, or against none). It
					// is this type's rule and nothing ties it to the type: without the type
					// it would be read as "no rule" and every record of the type shown.
					objfilter = &dql.FilterTree{
						Op:    "and",
						Child: []*dql.FilterTree{{Func: buildTypeFunc(object.DgraphName())}, objfilter},
					}
				}
				filts = append(filts, objfilter)
			}
		}

		// For an interface having Auth rules in some of the implementing types, no query and
		// no filter indicates that None of the type satisfied the Auth rules, We must return
		// Empty Query here.
		if implementingTypesHasAuthRules && len(qrys) == 0 && len(filts) == 0 {
			return []*dql.GraphQuery{{
				Attr: dgQuery[0].Attr + "()",
			}}, nil
		}

		// Join all the queries in qrys using OR filter and
		// append these queries into fldAuthQueries
		fldAuthQueries = append(fldAuthQueries, qrys...)
		objOrfilter := &dql.FilterTree{
			Op:    "or",
			Child: deduplicateFilters(filts),
		}

		// if filts is non empty, which means it was a query on interface
		// having Either any of the types satisfying auth rules or having
		// some type with no Auth rules, In this case, the query will be different
		// and will look somewhat like this:
		// PostRoot as var(func: uid(Post1)) @filter((uid(QuestionAuth2) OR uid(AnswerAuth4)))
		if len(objOrfilter.Child) > 0 {
			filter = objOrfilter
		}

		// Adding the case of Query on interface in which None of the implementing type have
		// Auth Query Rules, in that case, we also return simple query.
		if typ.IsInterface() && !implementingTypesHasAuthRules {
			return dgQuery, nil
		}

	}

	// A rule can come back as a filter with no block of its own: a cascade compiled
	// against the list of records that pass, or against none. That filter is the
	// rule, so the query is only left as it is when there is no filter either.
	if len(fldAuthQueries) == 0 && filter == nil && !authRw.hasAuthRules {
		return dgQuery, nil
	}

	// If static evaluation already determined the result is Positive,
	// no dynamic auth queries or scaffolding are needed. Return the original query.
	// However, we must NOT skip the scaffolding (e.g. ContactRoot / Contact_N vars)
	// when child fields have their own auth rules (hasAuthRules == true): those
	// nested auth queries reference parentVarName which must be defined even though
	// the top-level RBAC has no restriction.
	// In that case we fall through and build the scaffolding with filter=nil.
	if rbacEval == schema.Positive && !authRw.hasAuthRules {
		return dgQuery, nil
	}

	// The original code handled this partially, but continued execution.
	// We are replacing it with a definitive early exit.
	if rbacEval == schema.Negative {
		// This should theoretically be handled by the caller, but as a safeguard.
		dgQuery[0].Attr = dgQuery[0].Attr + "()"
		// We can return an empty query, but the original dgQuery already has a `()`
		// suffix, so we can return that.
		return dgQuery, nil
	}

	// If we've made it this far, it means rbacEval was Uncertain and we have dynamic auth
	// rules to apply. Now, and only now, do we build the varQry and rootQry DQL variables.

	// build a query like
	//   Todo1 as var(func: ... ) @filter(...)
	// that has the filter from the user query in it.  This is then used as
	// the starting point for other auth queries.
	//
	// We already have the query, so just copy it and modify the original
	varQry := &dql.GraphQuery{
		Var:    authRw.varName,
		Attr:   "var",
		Func:   dgQuery[0].Func,
		Filter: dgQuery[0].Filter,
	}

	// A rule that only tests the record's own values becomes a filter on the root
	// instead of a block over every record (SPIKE, see record_rules.go). The root
	// below draws from uid(authRw.varName), which is what those blocks start from.
	if inlineRecordRulesOn && !typ.IsInterface() && !typ.IsUnion() {
		guard := typ.DgraphName()
		if fn := dgQuery[0].Func; fn != nil && fn.Name == "type" && len(fn.Args) == 1 && fn.Args[0].Value == guard {
			guard = ""
		}
		fldAuthQueries, filter = inlineRecordRules(fldAuthQueries, filter, authRw.varName, guard)
	}

	// build the root auth query like
	//   TodoRoot as var(func: uid(Todo1), orderasc: ..., first: ..., offset: ...) @filter(... type auth queries ...)
	// that has the order and pagination params from user query in it and filter set to auth
	// queries built for this type. This is then used as the starting point for user query and
	// auth queries for children.
	// if @cascade directive is present in the user query then pagination and order are applied only
	// on the user query and not on root query.
	rootQry := &dql.GraphQuery{
		Var:  authRw.parentVarName,
		Attr: "var",
		Func: &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: authRw.varName}},
		},
		Filter: filter,
	}

	// The user query doesn't need the filter parameter anymore,
	// as it has been taken care of by the var and root queries generated above.
	// But, it still needs the order parameter, even though it is also applied in root query.
	// So, not setting order to nil.
	dgQuery[0].Filter = nil

	// if @cascade is not applied on the user query at root then shift pagination arguments
	// from user query to root query for optimization and copy the order arguments for paginated
	// query to work correctly.
	if len(dgQuery[0].Cascade) == 0 {
		rootQry.Args = dgQuery[0].Args
		dgQuery[0].Args = nil
		rootQry.Order = dgQuery[0].Order
	}

	// The user query starts from the root query generated above and so gets filtered
	// input from auth processing, so now we build
	//   queryTodo(func: uid(TodoRoot), ...) { ... }
	dgQuery[0].Func = &dql.Function{
		Name: "uid",
		Args: []dql.Arg{{Value: authRw.parentVarName}},
	}

	// Deduplicate semantically identical auth var blocks (e.g. multiple
	// branches each emitting the same IAMRole / User / Workspace filter).
	// The substitution map returned here is applied to `filter` so that
	// any root auth var names that were deduplicated are also updated in
	// the top-level filter before it is attached to rootQry.
	fldAuthQueries, authVarSubst := deduplicateAuthVarBlocks(fldAuthQueries)
	if len(authVarSubst) > 0 {
		applyAuthVarSubst(filter, authVarSubst)
		// Also apply the substitution to all filter-path var blocks that were
		// added to dgQuery by addArgumentsToField / addFilter BEFORE this
		// function was called (dgQuery[0] is the main selection query — its
		// filter has already been cleared above, so only [1:] need updating).
		// Without this step, a @filter on blocks like
		//   data_and_0_and_2_inGroup_inWorkspaceRoot as var(…) @filter(uid(Workspace_Auth14)…)
		// still references the deduplicated-away var name (e.g. Workspace_Auth14)
		// even after the definition block has been substituted out, causing Dgraph
		// to report "Some variables are used but not defined".
		applyAuthVarSubstToQueries(dgQuery[1:], authVarSubst)
		// Also update cascadeVarCache so future cache hits return the surviving
		// canonical var name, not the deduplicated-away one. Without this, a
		// selectionAuth call that hits a cached entry referencing the removed var
		// (e.g. Workspace_Auth15) emits uid(Workspace_Auth15) in its filter with
		// no corresponding definition block, causing "used but not defined".
		for key, varName := range authRw.cascadeVarCache {
			if canonical, ok := authVarSubst[varName]; ok {
				authRw.cascadeVarCache[key] = canonical
			}
		}
	}

	// The final query that includes the user's filter and auth processing is thus like
	//
	// queryTodo(func: uid(Todo1)) @filter(uid(Todo2) AND uid(Todo3)) { ... }
	// Todo1 as var(func: ... ) @filter(...)
	// Todo2 as var(func: uid(Todo1)) @cascade { ...auth query 1... }
	// Todo3 as var(func: uid(Todo1)) @cascade { ...auth query 2... }
	// Ordering: [dgQuery(main+filterVars), rootQry(defines parentVarName), varQry(defines varName), fldAuthQueries...]
	// DQL requires that rootQry comes BEFORE any block that uses uid(parentVarName).
	// fldAuthQueries are already correct (they reference varName, not parentVarName directly).
	ret := append(dgQuery, rootQry, varQry)
	ret = append(ret, fldAuthQueries...)
	return ret, authVarSubst
}

func (authRw *authRewriter) addVariableUIDFunc(q *dql.GraphQuery) {
	varName := authRw.parentVarName
	if authRw.varName != "" {
		varName = authRw.varName
	}

	q.Func = &dql.Function{
		Name: "uid",
		Args: []dql.Arg{{Value: varName}},
	}
}

func (authRw *authRewriter) getRootFunc(cascadeWrapType string) *dql.Function {
	if authRw != nil && authRw.forceForward && authRw.varName != "" && authRw.cascadeAuthorityType == cascadeWrapType {
		return &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: authRw.varName}},
		}
	}
	return &dql.Function{
		Name: "type",
		Args: []dql.Arg{{Value: cascadeWrapType}},
	}
}

// authQueriesReferenceVar reports whether any of the given DQL auth var blocks
// use uid(varName) as their root traversal function.
//
// Direct entity auth rules (e.g. for Job, Candidate, Company, Contact) anchor
// their auth var at the entity root:
//
//	Job_Auth2 as var(func: uid(Job_1)) @filter(...) @cascade
//
// Workspace-traversal auth rules (e.g. for Note, EmailOutbound) start from a
// workspace or owner type instead:
//
//	Note_Auth18 as var(func: type(Workspace)) @filter(...) @cascade
//
// Only when at least one auth query IS rooted at uid(varName) should the
// corresponding root type-scan block (e.g. "Note_17 as var(func: type(Note))")
// be emitted. If none of the auth queries reference varName, emitting the
// type-scan block would produce a phantom variable that Dgraph rejects with
// "Some variables are defined but not used".
func filterTreeReferencesVar(ft *dql.FilterTree, varName string) bool {
	if ft == nil {
		return false
	}
	if ft.Func != nil {
		for _, arg := range ft.Func.Args {
			if arg.Value == varName || arg.Value == "uid("+varName+")" {
				return true
			}
		}
	}
	for _, child := range ft.Child {
		if filterTreeReferencesVar(child, varName) {
			return true
		}
	}
	return false
}

func queryReferencesVar(q *dql.GraphQuery, varName string) bool {
	if q == nil {
		return false
	}
	if q.Func != nil {
		for _, arg := range q.Func.Args {
			if arg.Value == varName || arg.Value == "uid("+varName+")" {
				return true
			}
		}
	}
	if filterTreeReferencesVar(q.Filter, varName) {
		return true
	}
	for _, child := range q.Children {
		if queryReferencesVar(child, varName) {
			return true
		}
	}
	return false
}

func authQueriesReferenceVar(queries []*dql.GraphQuery, varName string) bool {
	for _, q := range queries {
		if queryReferencesVar(q, varName) {
			return true
		}
	}
	return false
}

// deduplicateSelectionAuth deduplicates auth var blocks within selectionAuth and
// propagates any new substitutions to dgQuery filter-path var blocks (those added by
// addArgumentsToField / addFilter before the auth pass).
//
// Background: addAuthQueries only deduplicates the root type's own auth var blocks
// (fldAuthQueries). Field-level auth blocks (Group, Contact, UpdateRecord …) are
// appended as selectionAuth AFTER that dedup runs, so identical leaf vars such as
//
//	Group_Auth3_hasIAMBinding_forRole  (type(IAMRole) @filter(eq(IAMRole.permission,…)))
//	Group_Auth4_hasIAMBinding_forRole  (identical filter, different var name)
//	Group_Auth8_hasIAMBinding_forRole  (identical, inside workspace cascade)
//
// are never merged. This helper fixes that by running deduplicateAuthVarBlocks over
// selectionAuth, then merging the resulting substitution map (selSubst) into the
// existing rootSubst returned by addAuthQueries so that the combined map can be
// applied to selectionAuth in one final applyAuthVarSubstToQueries call.
//
// Returns the pruned selectionAuth and the merged substitution map.
func deduplicateSelectionAuth(
	selectionAuth []*dql.GraphQuery,
	dgQuery []*dql.GraphQuery,
	rootSubst map[string]string,
) ([]*dql.GraphQuery, map[string]string) {
	if len(selectionAuth) == 0 {
		return selectionAuth, rootSubst
	}
	selectionAuth, selSubst := deduplicateAuthVarBlocks(selectionAuth)
	if len(selSubst) == 0 {
		return selectionAuth, rootSubst
	}
	// Propagate new substitutions to ALL dgQuery blocks, including dgQuery[0]
	// (the main query). Child nodes in dgQuery[0] carry @filter(uid(AuthVar))
	// trees that reference auth vars generated by addSelectionSetFrom. When
	// deduplication drops e.g. Tag_51 and maps it to Tag_44, those child
	// filters must be updated or Dgraph will report "variable used but not
	// defined". Previously only dgQuery[1:] (filter-path var blocks added by
	// addFilter) were updated, leaving dgQuery[0]'s child filters stale.
	if len(dgQuery) > 0 {
		applyAuthVarSubstToQueries(dgQuery, selSubst)
	}
	// Merge selSubst into rootSubst so callers have one unified map.
	if rootSubst == nil {
		return selectionAuth, selSubst
	}
	for k, v := range selSubst {
		rootSubst[k] = v
	}
	return selectionAuth, rootSubst
}

func queryAuthSelector(t schema.Type) *schema.RuleNode {
	auth := t.AuthRules()
	if auth == nil || auth.Rules == nil {
		return nil
	}

	return auth.Rules.Query
}

// passwordAuthSelector is used as auth selector for checkPassword queries
func passwordAuthSelector(t schema.Type) *schema.RuleNode {
	auth := t.AuthRules()
	if auth == nil || auth.Rules == nil {
		return nil
	}

	return auth.Rules.Password
}

func (authRw *authRewriter) rewriteAuthQueries(typ schema.Type) ([]*dql.GraphQuery, *dql.FilterTree) {
	if authRw == nil || authRw.isWritingAuth {
		return nil, nil
	}

	blocks, filter := (&authRewriter{
		authVariables:        authRw.authVariables,
		varGen:               authRw.varGen,
		isWritingAuth:        true,
		varName:              authRw.varName,
		selector:             authRw.selector,
		parentVarName:        authRw.parentVarName,
		parentRelationVar:    authRw.parentRelationVar,
		parentRelationPred:   authRw.parentRelationPred,
		hasAuthRules:         authRw.hasAuthRules,
		cascadeVarCache:      authRw.cascadeVarCache,
		cascadeAuthorityType: authRw.cascadeAuthorityType,
		forceForward:         authRw.forceForward,
		isSelective:          authRw.isSelective,
		allowedTypesForEdge:  authRw.allowedTypesForEdge,
	}).rewriteRuleNode(typ, authRw.rules(typ))
	authRw.varGen.ruleCameTo(blocks, filter)
	return blocks, filter
}

func (authRw *authRewriter) evaluateStaticRules(typ schema.Type) schema.RuleResult {
	if authRw == nil || authRw.isWritingAuth {
		return schema.Uncertain
	}

	rn := authRw.rules(typ)
	if rn == nil && authRw.grants != nil && authRw.selector(typ) != nil {
		// Every rule of the type is settled by the caller's grants.
		return schema.Positive
	}
	return rn.EvaluateStatic(authRw.authVariables)
}

// rewriteCascadeBundle handles a multi-level cascade AND node where
// CascadeBundlePred is set. This node is produced by cascadeAuthRuleForEdge
// when an authority type (e.g. Group) itself has incoming cascade edges
// (e.g. Group→Workspace). The AND children are:
//
//   - The PRIMARY leaf: CascadeEdgePred == CascadeBundlePred (e.g. GroupMember.inGroup).
//     Its Rule is the authority type's own @auth query (e.g. queryGroup {...}).
//   - GRANDPARENT leaves: each has its own CascadeEdgePred (e.g. WorkspaceMember.inWorkspace).
//     These must be applied as uid_in filters ON the primary authority var, NOT on the
//     child type (Company has no WorkspaceMember.inWorkspace edge).
//
// Correct DQL for Company→Group→Workspace:
//
//	CompanyRoot @filter(uid_in(GroupMember.inGroup, uid(Company_Auth2)))
//	Company_Auth2 as var(func: type(Group)) @filter(uid(Group_Auth) AND uid_in(WorkspaceMember.inWorkspace, uid(Workspace_Auth))) @cascade {...}
//
// Instead of the flat (incorrect):
//
//	CompanyRoot @filter(uid_in(GroupMember.inGroup, uid(A)) AND uid_in(WorkspaceMember.inWorkspace, uid(B)))
func (authRw *authRewriter) rewriteCascadeBundle(
	typ schema.Type,
	rn *schema.RuleNode,
) ([]*dql.GraphQuery, *dql.FilterTree) {

	if rn.EvaluateStatic(authRw.authVariables) == schema.Negative {
		return nil, nil
	}

	bundlePred := rn.CascadeBundlePred

	// Use the authority type's @cascadeAuthPolicy(aggregation) stamped on the bundle
	// node at expansion time. When Group declares aggregation:"or", grandparent uid_in
	// filters (e.g. inWorkspace→Workspace) are ORed onto the Group authority var's
	// filter instead of ANDed, correctly mirroring Group's own access policy.
	grandparentOp := "and"
	if rn.CascadeAuthAggregation == "or" {
		grandparentOp = "or"
	}

	// Separate the primary leaf (CascadeEdgePred == bundlePred) from grandparent leaves.
	var primaryLeaf *schema.RuleNode
	var grandparentLeaves []*schema.RuleNode
	for _, child := range rn.And {
		if child.CascadeEdgePred == bundlePred {
			primaryLeaf = child
		} else {
			grandparentLeaves = append(grandparentLeaves, child)
		}
	}

	if primaryLeaf == nil {
		// Fallback: no primary leaf found — process as regular AND.
		var qrys []*dql.GraphQuery
		var filts []*dql.FilterTree
		for _, child := range rn.And {
			q, f := authRw.rewriteRuleNode(typ, child)
			qrys = append(qrys, q...)
			if f != nil {
				filts = append(filts, f)
			}
		}
		if len(filts) == 0 {
			return qrys, nil
		}
		if len(filts) == 1 {
			return qrys, filts[0]
		}
		return qrys, &dql.FilterTree{Op: "and", Child: filts}
	}

	// CascadeThroughType: this is a synthetic pass-all leaf for a through-node
	// (e.g. Company with no own @auth). Emit var(func: type(Company)) with no
	// cascade filter; grandparent uid_in filters will be applied onto it below.
	if primaryLeaf.CascadeThroughType != "" {
		varName := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
		r1 := []*dql.GraphQuery{{
			Var:  varName,
			Attr: "var",
			Func: authRw.getRootFunc(primaryLeaf.CascadeThroughType),
		}}
		// Apply grandparent uid_in filters onto this through-node var.
		for _, gpLeaf := range grandparentLeaves {
			if gpLeaf.EvaluateStatic(authRw.authVariables) == schema.Negative {
				continue
			}
			gpQrys, gpFilter := authRw.rewriteRuleNode(typ, gpLeaf)
			r1 = append(r1, gpQrys...)
			if gpFilter != nil {
				if r1[0].Filter == nil {
					r1[0].Filter = gpFilter
				} else {
					r1[0].Filter = &dql.FilterTree{
						Op:    "and",
						Child: []*dql.FilterTree{r1[0].Filter, gpFilter},
					}
				}
			}
		}
		if authRw.cascadeVarCache != nil {
			authRw.cascadeVarCache[cascadeCacheKey{rn: primaryLeaf, typName: typ.Name(), parentVarName: authRw.parentVarName}] = varName
		}
		return r1, &dql.FilterTree{
			Func: &dql.Function{
				Name: "uid_in",
				Args: []dql.Arg{
					{Value: bundlePred},
					{Value: "uid(" + varName + ")"},
				},
			},
		}
	}

	// Check static evaluation of primary leaf (normal auth rule leaf).
	if primaryLeaf.EvaluateStatic(authRw.authVariables) == schema.Negative {
		return nil, nil
	}

	// Generate the primary authority var from primaryLeaf.Rule.
	qry := primaryLeaf.Rule.AuthFor(authRw.authVariables)
	if qry == nil {
		return nil, nil
	}

	// Cache check — skip if already cached (fall through to generate fresh var).
	if cached, ok := authRw.cascadeVarCache[cascadeCacheKey{rn: primaryLeaf, typName: typ.Name(), parentVarName: authRw.parentVarName}]; ok {
		_ = cached
	}

	varName := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
	r1 := rewriteAsQuery(qry, authRw, varName)
	r1[0].Var = varName
	r1[0].Attr = "var"
	r1[0].Func = authRw.getRootFunc(qry.Type().DgraphName())

	// Apply grandparent uid_in filters ONTO the primary authority var's filter.
	// Each grandparent leaf has CascadeEdgePred for a predicate on the AUTHORITY type
	// (e.g. WorkspaceMember.inWorkspace on Group), not on the child type (Company).
	// The grandparentOp ("and" or "or") is read from the authority type's
	// @cascadeAuthPolicy(aggregation): when Group declares aggregation:"or", the
	// workspace uid_in filter is ORed with Group's own IAMResource filter on the
	// Group var, correctly mirroring Group's own access policy.
	for _, gpLeaf := range grandparentLeaves {
		if gpLeaf.EvaluateStatic(authRw.authVariables) == schema.Negative {
			continue
		}
		gpQrys, gpFilter := authRw.rewriteRuleNode(typ, gpLeaf)
		r1 = append(r1, gpQrys...)
		if gpFilter != nil {
			if r1[0].Filter == nil {
				r1[0].Filter = gpFilter
			} else {
				r1[0].Filter = &dql.FilterTree{
					Op:    grandparentOp,
					Child: []*dql.FilterTree{r1[0].Filter, gpFilter},
				}
			}
		}
	}

	if len(r1[0].Cascade) == 0 {
		r1[0].Cascade = append(r1[0].Cascade, "__all__")
	}

	if authRw.cascadeVarCache != nil {
		authRw.cascadeVarCache[cascadeCacheKey{rn: primaryLeaf, typName: typ.Name(), parentVarName: authRw.parentVarName}] = varName
	}

	return r1, &dql.FilterTree{
		Func: &dql.Function{
			Name: "uid_in",
			Args: []dql.Arg{
				{Value: bundlePred},
				{Value: "uid(" + varName + ")"},
			},
		},
	}
}

func (authRw *authRewriter) rewriteRuleNode(
	typ schema.Type,
	rn *schema.RuleNode) ([]*dql.GraphQuery, *dql.FilterTree) {

	if typ == nil || rn == nil {
		return nil, nil
	}

	nodeList := func(
		typ schema.Type,
		rns []*schema.RuleNode) ([]*dql.GraphQuery, []*dql.FilterTree) {

		var qrys []*dql.GraphQuery
		var filts []*dql.FilterTree
		for _, orRn := range rns {
			q, f := authRw.rewriteRuleNode(typ, orRn)
			qrys = append(qrys, q...)
			if f != nil {
				filts = append(filts, f)
			}
		}
		return qrys, filts
	}

	if rn.Never {
		// known to fail for this caller whatever the record
		return nil, &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: []uint64{0}}}
	}
	if rn.Unflagged != "" {
		// what a soft delete hides: the index test itself, with nothing to work out
		// first, of records of the type the leaf was merged for
		if rn.UnflaggedType == "" {
			return nil, notFlagged(rn.Unflagged)
		}
		return nil, &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{
			{Func: buildTypeFunc(rn.UnflaggedType)}, notFlagged(rn.Unflagged)}}
	}

	switch {
	case rn.CascadeWrapPred != "":
		// CascadeWrap node: uid_in(CascadeWrapPred, uid(authorityVar)).
		//
		// The authority type's full auth is in CascadeWrapInner.
		// Three cases based on the shape of the inner tree:
		//
		//  (A) Leaf inner: CascadeWrapInner has a single Rule leaf with no
		//      CascadeWrapPred / CascadeEdgePred. Build the authority var directly:
		//        authorityVar as var(func: type(CascadeWrapType)) @cascade { <rule body> }
		//
		//  (B) And inner with a Rule leaf + CascadeWrap children: build the
		//      authority var from the Rule leaf (inline @cascade body) and apply
		//      the CascadeWrap uid_in filters as @filter on the authority block:
		//        authorityVar as var(func: type(CascadeWrapType))
		//          @filter(uid_in(cascPred, uid(inner_var)) [AND ...])
		//          @cascade { <rule body> }
		//      This produces the same DQL format as the old rewriteCascadeBundle.
		//
		//  (C) Or/pure-compound inner: rewrite the inner tree to get
		//      (supportVars, innerFilter) then emit:
		//        authorityVar as var(func: type(CascadeWrapType)) @filter(innerFilter) @cascade
		//
		// Each nested CascadeWrap resets cascadeAuthorityType to its own CascadeWrapType so
		// that plain Rule-leaf nodes inside the authority's OR/AND tree produce
		// var(func: type(Group)) rather than the incorrect var(func: uid(JobAd_1)).
		// Interface Member Types Optimization:
		// If we are traversing a cascade authority wrap, check if the parent interface-typed edge
		// was filtered by a memberTypes/type filter. If `allowedTypesForEdge` is specified for this
		// predicate (e.g. "Note.forResource"), and the concrete target type of this wrap (e.g. "Candidate")
		// is NOT in the allowed list, then we discard this entire compiled cascade authority branch.
		// Returning `nil, nil` prevents generating any of this concrete type's nested auth rules, variables,
		// and dependencies, highly optimizing the final DQL statement.
		if authRw.allowedTypesForEdge != nil && rn.CascadeWrapPred != "" {
			if allowed, exists := authRw.allowedTypesForEdge[rn.CascadeWrapPred]; exists {
				isAllowed := false
				for _, a := range allowed {
					if a == rn.CascadeWrapType {
						isAllowed = true
						break
					}
				}
				if !isAllowed {
					return nil, nil
				}
			}
		}

		if rn.EvaluateStatic(authRw.authVariables) == schema.Negative {
			return nil, nil
		}
		if rn.CascadeWrapInner == nil {
			return nil, nil
		}

		if rn.CascadeWrapHeldSet {
			return authRw.rewriteHeldWrap(typ, rn)
		}

		inner := rn.CascadeWrapInner

		// Cache check: reuse authority var if already generated in this request.
		// Note: We use typ.Name() (the concrete parent type being authorized, e.g. User or NoteType)
		// rather than rn.CascadeWrapType (the destination type, e.g. Workspace) to prevent
		// interface cache collisions across sibling types implementing the same interface.
		// Collisions would result in circular variable dependency cycles and runtime DQL execution failures.
		if authRw.cascadeVarCache != nil {
			if cached, ok := authRw.cascadeVarCache[cascadeCacheKey{rn: inner, typName: typ.Name(), parentVarName: authRw.parentVarName}]; ok {
				if rn.CascadeWrapReverse && !authRw.forceForward {
					reverseVar := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
					invPred := rn.CascadeInversePred
					if invPred == "" {
						invPred = "~" + rn.CascadeWrapPred
					}
					revQry := &dql.GraphQuery{
						Var:  "",
						Attr: "var",
						Func: &dql.Function{
							Name: "uid",
							Args: []dql.Arg{{Value: cached}},
						},
						Children: []*dql.GraphQuery{
							{
								Attr: invPred,
								Var:  reverseVar + "_uids",
							},
						},
					}
					return []*dql.GraphQuery{revQry}, &dql.FilterTree{
						Func: &dql.Function{
							Name: "uid",
							Args: []dql.Arg{{Value: reverseVar + "_uids"}},
						},
					}
				}
				return nil, &dql.FilterTree{
					Func: &dql.Function{
						Name: "uid_in",
						Args: []dql.Arg{
							{Value: rn.CascadeWrapPred},
							{Value: "uid(" + cached + ")"},
						},
					},
				}
			}
		}

		varName := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)

		var subsetQrys []*dql.GraphQuery
		innerAuthRw := *authRw
		innerAuthRw.cascadeAuthorityType = rn.CascadeWrapType

		if authRw.forceForward && authRw.varName != "" {
			groupSubsetVar := authRw.varGen.Next(typ, "subset", "", authRw.isWritingAuth)
			subsetQry := &dql.GraphQuery{
				Attr: "var",
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: authRw.varName}},
				},
				Children: []*dql.GraphQuery{{
					Attr: rn.CascadeWrapPred,
					Var:  groupSubsetVar,
				}},
			}
			subsetQrys = append(subsetQrys, subsetQry)
			innerAuthRw.varName = groupSubsetVar
		}

		// ── Case A: simple Rule leaf (no CascadeWrapPred / CascadeEdgePred). ──
		if inner.Rule != nil && inner.CascadeWrapPred == "" && inner.CascadeEdgePred == "" {
			if inner.EvaluateStatic(authRw.authVariables) == schema.Negative {
				return nil, nil
			}
			qry := inner.Rule.AuthFor(authRw.authVariables)
			if qry == nil {
				return nil, nil
			}
			r1 := rewriteAsQuery(qry, &innerAuthRw, varName)
			r1[0].Var = varName
			r1[0].Attr = "var"
			r1[0].Func = innerAuthRw.getRootFunc(rn.CascadeWrapType)
			if len(r1[0].Cascade) == 0 {
				r1[0].Cascade = append(r1[0].Cascade, "__all__")
			}
			if authRw.cascadeVarCache != nil {
				authRw.cascadeVarCache[cascadeCacheKey{rn: inner, typName: typ.Name(), parentVarName: authRw.parentVarName}] = varName
			}
			if rn.CascadeWrapReverse && !authRw.forceForward {
				reverseVar := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
				invPred := rn.CascadeInversePred
				if invPred == "" {
					invPred = "~" + rn.CascadeWrapPred
				}
				revQry := &dql.GraphQuery{
					Var:  "",
					Attr: "var",
					Func: &dql.Function{
						Name: "uid",
						Args: []dql.Arg{{Value: varName}},
					},
					Children: []*dql.GraphQuery{
						{
							Attr: invPred,
							Var:  reverseVar + "_uids",
						},
					},
				}
				r1 = append(r1, revQry)
				if len(subsetQrys) > 0 {
					r1 = append(subsetQrys, r1...)
				}
				return r1, &dql.FilterTree{
					Func: &dql.Function{
						Name: "uid",
						Args: []dql.Arg{{Value: reverseVar + "_uids"}},
					},
				}
			}
			if len(subsetQrys) > 0 {
				r1 = append(subsetQrys, r1...)
			}
			return r1, &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid_in",
					Args: []dql.Arg{
						{Value: rn.CascadeWrapPred},
						{Value: "uid(" + varName + ")"},
					},
				},
			}
		}

		// ── Case B: And inner with a Rule leaf + CascadeWrap children. ──
		// Build the authority var from the primary Rule leaf (inline @cascade body),
		// and apply the CascadeWrap children as uid_in @filter entries.
		// This matches the output format the old rewriteCascadeBundle produced.
		if len(inner.And) > 0 {
			// Split And children into: primary Rule leaf vs. CascadeWrap nodes.
			var ruleLeaf *schema.RuleNode
			var cascadeWrapChildren []*schema.RuleNode
			var otherChildren []*schema.RuleNode
			for _, child := range inner.And {
				if child.Rule != nil && child.CascadeWrapPred == "" && child.CascadeEdgePred == "" {
					if ruleLeaf == nil {
						ruleLeaf = child
					} else {
						otherChildren = append(otherChildren, child)
					}
				} else if child.CascadeWrapPred != "" {
					cascadeWrapChildren = append(cascadeWrapChildren, child)
				} else {
					otherChildren = append(otherChildren, child)
				}
			}

			if ruleLeaf != nil && len(cascadeWrapChildren) > 0 && len(otherChildren) == 0 {
				// Perfect case B: exactly one Rule leaf + CascadeWrap children.
				if inner.EvaluateStatic(authRw.authVariables) == schema.Negative {
					return nil, nil
				}
				if ruleLeaf.EvaluateStatic(authRw.authVariables) == schema.Negative {
					return nil, nil
				}
				qry := ruleLeaf.Rule.AuthFor(authRw.authVariables)
				if qry == nil {
					return nil, nil
				}
				// Build base var from the rule leaf.
				r1 := rewriteAsQuery(qry, &innerAuthRw, varName)
				r1[0].Var = varName
				r1[0].Attr = "var"
				r1[0].Func = innerAuthRw.getRootFunc(rn.CascadeWrapType)

				// Rewrite each CascadeWrap child and apply uid_in as @filter on r1[0].
				for _, cwChild := range cascadeWrapChildren {
					if cwChild.EvaluateStatic(authRw.authVariables) == schema.Negative {
						continue
					}
					cwQrys, cwFilter := innerAuthRw.rewriteRuleNode(typ, cwChild)
					r1 = append(r1, cwQrys...)
					if cwFilter != nil {
						if r1[0].Filter == nil {
							r1[0].Filter = cwFilter
						} else {
							r1[0].Filter = &dql.FilterTree{
								Op:    "and",
								Child: []*dql.FilterTree{r1[0].Filter, cwFilter},
							}
						}
					}
				}

				if len(r1[0].Cascade) == 0 {
					r1[0].Cascade = append(r1[0].Cascade, "__all__")
				}
				if authRw.cascadeVarCache != nil {
					authRw.cascadeVarCache[cascadeCacheKey{rn: inner, typName: typ.Name(), parentVarName: authRw.parentVarName}] = varName
				}
				if rn.CascadeWrapReverse && !authRw.forceForward {
					reverseVar := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
					invPred := rn.CascadeInversePred
					if invPred == "" {
						invPred = "~" + rn.CascadeWrapPred
					}
					revQry := &dql.GraphQuery{
						Var:  "",
						Attr: "var",
						Func: &dql.Function{
							Name: "uid",
							Args: []dql.Arg{{Value: varName}},
						},
						Children: []*dql.GraphQuery{
							{
								Attr: invPred,
								Var:  reverseVar + "_uids",
							},
						},
					}
					r1 = append(r1, revQry)
					if len(subsetQrys) > 0 {
						r1 = append(subsetQrys, r1...)
					}
					return r1, &dql.FilterTree{
						Func: &dql.Function{
							Name: "uid",
							Args: []dql.Arg{{Value: reverseVar + "_uids"}},
						},
					}
				}
				if len(subsetQrys) > 0 {
					r1 = append(subsetQrys, r1...)
				}
				return r1, &dql.FilterTree{
					Func: &dql.Function{
						Name: "uid_in",
						Args: []dql.Arg{
							{Value: rn.CascadeWrapPred},
							{Value: "uid(" + varName + ")"},
						},
					},
				}
			}
		}

		// ── Case C: Or/pure-compound inner. ──
		// Rewrite the inner tree to get support vars and a filter expression.
		//
		// Create a copy of the rewriter with cascadeAuthorityType set to this wrap's type.
		// This propagates to plain Rule-leaf nodes inside the inner OR/AND tree so they
		// produce var(func: type(CascadeWrapType)) — e.g. type(Group) — instead of the
		// default var(func: uid(parentVarName)) = var(func: uid(JobAd_1)).
		// Group UIDs and JobAd UIDs are disjoint, so the old code always produced zero
		// results when the inner filter was used on var(func: type(Group)).
		innerQrys, innerFilter := innerAuthRw.rewriteRuleNode(typ, inner)
		if innerFilter == nil && len(innerQrys) == 0 {
			return nil, nil
		}

		// Build: varName as var(func: type(CascadeWrapType)) @filter(innerFilter) @cascade
		authBlock := &dql.GraphQuery{
			Var:     varName,
			Attr:    "var",
			Func:    innerAuthRw.getRootFunc(rn.CascadeWrapType),
			Filter:  innerFilter,
			Cascade: []string{"__all__"},
		}

		if authRw.cascadeVarCache != nil {
			authRw.cascadeVarCache[cascadeCacheKey{rn: inner, typName: typ.Name(), parentVarName: authRw.parentVarName}] = varName
		}

		// Place authBlock first so it is rendered before its support vars.
		allQrys := append([]*dql.GraphQuery{authBlock}, innerQrys...)
		if len(subsetQrys) > 0 {
			allQrys = append(subsetQrys, allQrys...)
		}
		if rn.CascadeWrapReverse && !authRw.forceForward {
			reverseVar := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
			invPred := rn.CascadeInversePred
			if invPred == "" {
				invPred = "~" + rn.CascadeWrapPred
			}
			revQry := &dql.GraphQuery{
				Var:  "",
				Attr: "var",
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: varName}},
				},
				Children: []*dql.GraphQuery{
					{
						Attr: invPred,
						Var:  reverseVar + "_uids",
					},
				},
			}
			allQrys = append(allQrys, revQry)
			return allQrys, &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: reverseVar + "_uids"}},
				},
			}
		}
		return allQrys, &dql.FilterTree{
			Func: &dql.Function{
				Name: "uid_in",
				Args: []dql.Arg{
					{Value: rn.CascadeWrapPred},
					{Value: "uid(" + varName + ")"},
				},
			},
		}
	case len(rn.And) > 0:
		// if there is atleast one RBAC rule which is false, then this
		// whole And block needs to be ignored.
		andStatic := rn.EvaluateStatic(authRw.authVariables)
		if andStatic == schema.Negative {
			return nil, nil
		}

		// CascadeBundlePred marks a multi-level cascade bundle created by
		// cascadeAuthRuleForEdge when a parent type itself has incoming cascade
		// edges (e.g. Company→Group→Workspace). The primary leaf has
		// CascadeEdgePred == CascadeBundlePred; grandparent leaves have their
		// own CascadeEdgePred values. To produce correct DQL, grandparent
		// uid_in filters must be applied to the PRIMARY authority var (e.g.
		// the Group var), NOT to the child type (Company) directly — Company
		// has no WorkspaceMember.inWorkspace edge.
		if rn.CascadeBundlePred != "" {
			return authRw.rewriteCascadeBundle(typ, rn)
		}

		qrys, filts := nodeList(typ, rn.And)
		if len(filts) == 0 {
			return qrys, nil
		}
		if len(filts) == 1 {
			return qrys, filts[0]
		}
		return qrys, &dql.FilterTree{
			Op:    "and",
			Child: filts,
		}
	case len(rn.Or) > 0:
		// First, check if any of the children are statically Positive.
		// If so, this OR condition is already satisfied and needs no filter.
		orStatic := rn.EvaluateStatic(authRw.authVariables)
		if orStatic == schema.Positive {
			return nil, nil
		}

		var filteredOr []*schema.RuleNode
		for _, child := range rn.Or {
			pred := child.CascadeWrapPred
			if pred == "" {
				pred = child.CascadeEdgePred
			}
			if pred != "" && authRw.allowedTypesForEdge != nil {
				if allowed, exists := authRw.allowedTypesForEdge[pred]; exists {
					concreteType := child.CascadeWrapType
					if concreteType == "" {
						concreteType = child.CascadeEdgePredTypeFilter
					}
					if concreteType != "" {
						isAllowed := false
						for _, a := range allowed {
							if a == concreteType {
								isAllowed = true
								break
							}
						}
						if !isAllowed {
							continue
						}
					}
				}
			}
			filteredOr = append(filteredOr, child)
		}

		qrys, filts := nodeList(typ, filteredOr)
		if len(filts) == 0 {
			if len(rn.Or) > 0 && len(filteredOr) == 0 {
				return qrys, &dql.FilterTree{
					Func: &dql.Function{Name: "uid", UID: []uint64{0}},
				}
			}
			return qrys, nil
		}
		if len(filts) == 1 {
			return qrys, filts[0]
		}
		return qrys, &dql.FilterTree{
			Op:    "or",
			Child: filts,
		}
	case rn.Not != nil:
		qrys, filter := authRw.rewriteRuleNode(typ, rn.Not)
		if filter == nil {
			return qrys, nil
		}
		return qrys, &dql.FilterTree{
			Op:    "not",
			Child: []*dql.FilterTree{filter},
		}
	case rn.Rule != nil && rn.CascadeEdgePred != "":
		// CascadeEdgePred is set by cascade_auth_expand.go withCascadeEdgePred.
		// It means this rule is a cascade scoping rule: the authority type
		// (e.g. Workspace) is queried as a flat var and the child type (e.g.
		// Group) is scoped using uid_in(WorkspaceMember.inWorkspace, uid(AuthVar)).
		//
		// DQL output:
		//   Group_Auth3 as var(func: type(Workspace)) @cascade {
		//     Workspace.inUsers @filter(eq(User.email, "u@example.com"))
		//   }
		//   @filter( uid_in(WorkspaceMember.inWorkspace, uid(Group_Auth3)) )
		// Interface Member Types Optimization:
		// If we are traversing a cascade edge leaf (e.g. "WorkspaceMember.inWorkspace"), and the parent edge
		// was filtered by a memberTypes/type filter, check if the concrete target type being filtered for this
		// edge leaf matches the allowed list. If it is NOT in the allowed list, then we discard this compiled
		// cascade branch. Returning `nil, nil` early completely avoids generating unnecessary sub-auth trees
		// for excluded types.
		if authRw.allowedTypesForEdge != nil && rn.CascadeEdgePred != "" {
			if allowed, exists := authRw.allowedTypesForEdge[rn.CascadeEdgePred]; exists {
				concreteType := rn.CascadeEdgePredTypeFilter
				if concreteType != "" {
					isAllowed := false
					for _, a := range allowed {
						if a == concreteType {
							isAllowed = true
							break
						}
					}
					if !isAllowed {
						return nil, nil
					}
				}
			}
		}

		if rn.EvaluateStatic(authRw.authVariables) == schema.Negative {
			return nil, nil
		}

		qry := rn.Rule.AuthFor(authRw.authVariables)
		if qry == nil {
			// AuthFor returned nil — rule cannot be evaluated (e.g. required JWT
			// variable missing). Skip this cascade arm.
			return nil, nil
		}

		// Cache hit: this exact cascade rule was already processed in this request.
		// Reuse the previously generated cascade authority var — no new DQL blocks needed.
		if cached, ok := authRw.cascadeVarCache[cascadeCacheKey{rn: rn, typName: typ.Name(), parentVarName: authRw.parentVarName}]; ok {
			return nil, &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid_in",
					Args: []dql.Arg{
						{Value: rn.CascadeEdgePred},
						{Value: "uid(" + cached + ")"},
					},
				},
			}
		}

		// Build the authority var query using a nested auth rewriter — the same
		// pattern as addSelectionSetFrom uses for nested field auth (line ~2285).
		// The outer authRw has isWritingAuth=true which causes addAuthQueries inside
		// rewriteAsQuery to skip (early-return at line 1041). That leaves the
		// authority type's own @auth rules unevaluated through the addAuthQueries
		// path, producing disconnected sub-var blocks or missing filters.
		//
		// Using isWritingAuth: false lets rewriteAsQuery → addAuthQueries run fully
		// for the authority type, generating a self-contained var query with correct
		// @filter references (e.g. @filter(uid(User_Auth6_hasIAMBinding))).
		varName := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
		r1 := rewriteAsQuery(qry, authRw, varName)
		r1[0].Var = varName
		r1[0].Attr = "var"
		// Override the func to type(AuthorityType) — a flat type scan independent
		// of the child root.
		if qry != nil {
			r1[0].Func = &dql.Function{
				Name: "type",
				Args: []dql.Arg{{Value: qry.Type().DgraphName()}},
			}
		}

		// Apply the authority type's own @auth rules using the nested filter rewriter
		// pattern (matching addSelectionSetFrom ~line 2285). The outer authRw has
		// isWritingAuth=true which short-circuits addAuthQueries, so we create a fresh
		// rewriter with isWritingAuth=false to evaluate the authority's @auth rules.
		//
		// rewriteAuthQueries returns (authSubVarBlocks, filter):
		//   authSubVarBlocks — extra var blocks like "User_Auth6_hasIAMBinding as IAMBinding.forResource"
		//   filter           — @filter(uid(User_Auth6_hasIAMBinding)) to apply on r1[0]
		//
		// We apply the filter to r1[0].Filter (AND with any inline filter from the
		// cascade rule's own @cascade predicate selection) and append the sub-var blocks.
		if qry != nil {
			authorityType := qry.Type()
			cascadeAuthRw := &authRewriter{
				authVariables:       authRw.authVariables,
				varGen:              authRw.varGen,
				selector:            queryAuthSelector, // always query-auth for cascade authority
				varName:             varName,
				parentVarName:       varName,
				parentRelationVar:   authRw.parentRelationVar,
				parentRelationPred:  authRw.parentRelationPred,
				isWritingAuth:       true, // prevent recursive addAuthQueries wrapping
				hasAuthRules:        authRw.hasAuthRules,
				cascadeVarCache:     authRw.cascadeVarCache, // share the cache
				forceForward:        authRw.forceForward,
				isSelective:         authRw.isSelective,
				allowedTypesForEdge: authRw.allowedTypesForEdge,
			}
			authSubVars, authFilter := cascadeAuthRw.rewriteAuthQueries(authorityType)
			if authFilter != nil {
				if r1[0].Filter == nil {
					r1[0].Filter = authFilter
				} else {
					r1[0].Filter = &dql.FilterTree{
						Op:    "and",
						Child: []*dql.FilterTree{r1[0].Filter, authFilter},
					}
				}
			}
			r1 = append(r1, authSubVars...)
		}

		if len(r1[0].Cascade) == 0 {
			r1[0].Cascade = append(r1[0].Cascade, "__all__")
		}

		// Store in cache so subsequent calls for the same cascade edge rule
		// reuse this var and skip redundant DQL block generation.
		if authRw.cascadeVarCache != nil {
			authRw.cascadeVarCache[cascadeCacheKey{rn: rn, typName: typ.Name(), parentVarName: authRw.parentVarName}] = varName
		}

		// The filter on the child is uid_in(pred, uid(AuthVar)) — not uid(AuthVar).
		// This correctly scopes Group to only those nodes where the cascade edge
		// (WorkspaceMember.inWorkspace) points to an authorized Workspace node.
		return r1, &dql.FilterTree{
			Func: &dql.Function{
				Name: "uid_in",
				Args: []dql.Arg{
					{Value: rn.CascadeEdgePred},
					{Value: "uid(" + varName + ")"},
				},
			},
		}
	case rn.Rule != nil:
		ruleStatic := rn.EvaluateStatic(authRw.authVariables)
		if ruleStatic == schema.Negative {
			return nil, nil
		}

		// create a copy of the auth query that's specialized for the values from the JWT
		qry := rn.Rule.AuthFor(authRw.authVariables)

		varName := authRw.varGen.Next(typ, "", "", authRw.isWritingAuth)
		r1 := rewriteAsQuery(qry, authRw, varName)
		r1[0].Var = varName
		r1[0].Attr = "var"

		if authRw.cascadeAuthorityType != "" {
			// REVERTED: always use cascadeAuthorityType as the var root.
			r1[0].Func = authRw.getRootFunc(authRw.cascadeAuthorityType)
			if len(r1[0].Cascade) == 0 {
				r1[0].Cascade = append(r1[0].Cascade, "__all__")
			}
		} else {
			// Default: the rule belongs to the queried type itself.
			// build
			// Todo2 as var(func: uid(Todo1)) @cascade { ...auth query 1... }
			if len(r1[0].Cascade) == 0 {
				r1[0].Cascade = append(r1[0].Cascade, "__all__")
			}
		}

		// return all queries, including the nested var queries.
		return r1, &dql.FilterTree{
			Func: &dql.Function{
				Name: "uid",
				Args: []dql.Arg{{Value: varName}},
			},
		}
	case rn.DQLRule != nil:
		return []*dql.GraphQuery{rn.DQLRule}, &dql.FilterTree{
			Func: &dql.Function{
				Name: "uid",
				Args: []dql.Arg{{Value: rn.DQLRule.Var}},
			},
		}
	}
	return nil, nil
}

func addTypeFilter(q *dql.GraphQuery, typ schema.Type) {
	thisFilter := &dql.FilterTree{
		Func: buildTypeFunc(typ.DgraphName()),
	}
	addToFilterTree(q, thisFilter)
}

func addToFilterTree(q *dql.GraphQuery, filter *dql.FilterTree) {
	if q.Filter == nil {
		q.Filter = filter
	} else {
		q.Filter = &dql.FilterTree{
			Op:    "and",
			Child: []*dql.FilterTree{q.Filter, filter},
		}
	}
}

func addUIDFunc(q *dql.GraphQuery, uids []uint64) {
	q.Func = &dql.Function{
		Name: "uid",
		UID:  uids,
	}
}

func addEqFunc(q *dql.GraphQuery, dgPred string, values []interface{}) {
	args := []dql.Arg{{Value: dgPred}}
	for _, v := range values {
		args = append(args, dql.Arg{Value: maybeQuoteArg("eq", v)})
	}
	q.Func = &dql.Function{
		Name: "eq",
		Args: args,
	}
}

func addTypeFunc(q *dql.GraphQuery, typ string) {
	q.Func = buildTypeFunc(typ)
}

func buildTypeFunc(typ string) *dql.Function {
	return &dql.Function{
		Name: "type",
		Args: []dql.Arg{{Value: typ}},
	}
}

// Builds parentQry for auth rules and selectionQry to aggregate all filter and
// auth rules. This is used to build common auth rules by addSelectionSetFrom and
// buildAggregateFields function.
func buildCommonAuthQueries(
	f schema.Field,
	auth *authRewriter,
	parentSelectionName string) commonAuthQueryVars {
	// This adds the following query.
	//	var(func: uid(Ticket1)) {
	//		User4 as Ticket.assignedTo
	//	}
	// where `Ticket1` is the nodes selected at parent level after applying auth and `User4` is the
	// nodes we need on the current level.
	parentQry := &dql.GraphQuery{
		Func: &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: parentSelectionName}},
		},
		Attr:     "var",
		Children: []*dql.GraphQuery{{Attr: f.ConstructedForDgraphPredicate(), Var: auth.varName}},
	}

	// This query aggregates all filters and auth rules and is used by root query to filter
	// the final nodes for the current level.
	// User3 as var(func: uid(User4)) @filter((eq(User.username, "User1") AND (...Auth Filter))))
	selectionQry := &dql.GraphQuery{
		Var:  auth.parentVarName,
		Attr: "var",
		Func: &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: auth.varName}},
		},
	}

	return commonAuthQueryVars{
		parentQry:    parentQry,
		selectionQry: selectionQry,
	}
}

// buildAggregateFields builds DQL queries for aggregate fields like count, avg, max etc.
// It returns related DQL fields and Auth Queries which are then added to the final DQL query
// by the caller.
func buildAggregateFields(
	f schema.Field,
	auth *authRewriter) ([]*dql.GraphQuery, []*dql.GraphQuery) {
	constructedForType := f.ConstructedFor()
	constructedForDgraphPredicate := f.ConstructedForDgraphPredicate()

	// aggregateChildren contains the count query field and mainField (described below).
	// otherAggregateChildren contains other min,max,sum,avg fields.
	// These fields are considered separately as filters (auth and other filters) need to
	// be added to count fields and mainFields but not for other aggregate fields.
	var aggregateChildren []*dql.GraphQuery
	var otherAggregateChildren []*dql.GraphQuery
	// mainField contains the queried Aggregate Field and has all var fields inside it.
	// Eg. the mainQuery for
	// postsAggregate {
	//   titleMin
	// }
	// is
	// Author.postsAggregate : Author.posts {
	//   Author.postsAggregate_titleVar as Post.title
	//   ... other queried aggregate fields
	// }
	mainField := &dql.GraphQuery{
		Alias: f.DgraphAlias(),
		Attr:  constructedForDgraphPredicate,
	}

	// Filter for aggregate Fields. This is added to all count aggregate fields
	// and mainField
	fieldFilter, _ := f.ArgValue("filter").(map[string]interface{})
	// the types the field's filter names, read before addFilter takes them out of it
	namedTypes, typesNamed := namedMemberTypes(fieldFilter)
	bypassed := f.EvaluateBypassAuth(auth.authVariables)
	_, varQry := addFilter(mainField, constructedForType, fieldFilter, auth, f.Alias())

	// Automatically restrict the aggregate scope to the parent selection variable
	// if we are in a nested relationship query context (auth != nil && auth.parentVarName != "").
	// This bounds global type scans under security rules to the specific parent resource context.
	var parentFilter *dql.FilterTree
	if auth != nil && auth.hasAuthRules && auth.parentVarName != "" && auth.parentVarName != "__ROOT_VAR_PLACEHOLDER__" {
		inversePredicate := ""
		if strings.HasPrefix(constructedForDgraphPredicate, "~") {
			inversePredicate = strings.TrimPrefix(constructedForDgraphPredicate, "~")
		} else {
			// Clean Schema-Driven Inverse Resolution:
			// If the parent relation has a defined inverse relationship (e.g. @hasInverse),
			// we must use the actual forward predicate of the inverse field, which is 100% correct,
			// more performant, and does not require any reverse index.
			var invField schema.FieldDefinition
			parentFieldName := f.Name()
			if f.IsAggregateField() && strings.HasSuffix(parentFieldName, "Aggregate") {
				parentFieldName = parentFieldName[:len(parentFieldName)-9]
			}
			for _, fd := range f.ConstructedFor().Fields() {
				if inv := fd.Inverse(); inv != nil {
					if inv.Name() == parentFieldName {
						// Ensure that the inverse field's parent type matches or is implemented by the current field's container type.
						isMatch := false
						invParent := inv.ParentType()
						if invParent.Name() == f.GetObjectName() {
							isMatch = true
						} else if invParent.IsInterface() {
							for _, impl := range invParent.ImplementingTypes() {
								if impl.Name() == f.GetObjectName() {
									isMatch = true
									break
								}
							}
						} else if invParent.IsUnion() {
							for _, member := range invParent.UnionMembers(nil) {
								if member.Name() == f.GetObjectName() {
									isMatch = true
									break
								}
							}
						}
						if isMatch {
							invField = fd
							break
						}
					}
				}
			}
			if invField != nil {
				inversePredicate = invField.DgraphPredicate()
			} else {
				inversePredicate = "~" + constructedForDgraphPredicate
			}
		}
		if inversePredicate != "" {
			parentFilter = &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid_in",
					Args: []dql.Arg{
						{Value: inversePredicate},
						{Value: "uid(" + auth.parentVarName + ")"},
					},
				},
			}
			addToFilterTree(mainField, parentFilter)
		}
	}

	// Add type filter in case the Dgraph predicate for which the aggregate
	// field belongs to is a reverse edge
	if strings.HasPrefix(constructedForDgraphPredicate, "~") {
		addTypeFilter(mainField, f.ConstructedFor())
	}

	// isAggregateVarAdded is a map from field name to boolean. It is used to
	// ensure that a field is added to Var query at maximum once.
	// Eg. Even if scoreMax and scoreMin are queried, the corresponding field will
	// contain "scoreVar as Tweets.score" only once.
	isAggregateVarAdded := make(map[string]bool)

	// Iterate over fields queried inside aggregate.
	for _, aggregateField := range f.SelectionSet() {

		// Handle count fields inside aggregate fields.
		if aggregateField.Name() == "count" {
			aggregateChild := &dql.GraphQuery{
				Alias: aggregateField.DgraphAlias() + "_" + f.DgraphAlias(),
				Attr:  "count(" + constructedForDgraphPredicate + ")",
			}
			// Add filter to count aggregation field.
			_, countVarQry := addFilter(aggregateChild, constructedForType, fieldFilter, auth, f.Alias())
			for _, q := range countVarQry {
				exists := false
				for _, existing := range varQry {
					if q == existing {
						exists = true
						break
					}
					qVar := q.Var
					if qVar == "" && len(q.Children) == 1 {
						qVar = q.Children[0].Var
					}
					exVar := existing.Var
					if exVar == "" && len(existing.Children) == 1 {
						exVar = existing.Children[0].Var
					}
					if qVar != "" && qVar == exVar {
						exists = true
						break
					}
				}
				if !exists {
					varQry = append(varQry, q)
				}
			}
			if parentFilter != nil {
				addToFilterTree(aggregateChild, parentFilter)
			}

			// Add type filter in case the Dgraph predicate for which the aggregate
			// field belongs to is a reverse edge
			if strings.HasPrefix(constructedForDgraphPredicate, "~") {
				addTypeFilter(aggregateChild, f.ConstructedFor())
			}

			aggregateChildren = append(aggregateChildren, aggregateChild)
			continue
		}
		// Handle other aggregate functions than count
		aggregateFunctions := []string{"Max", "Min", "Sum", "Avg"}
		for _, function := range aggregateFunctions {
			aggregateFldName := aggregateField.Name()
			// A field can have at maximum one aggregation function as suffix.
			if strings.HasSuffix(aggregateFldName, function) {
				// constructedForField contains the field name for which aggregate function
				// has been queried. Eg. name for nameMax. Removing last 3 characters as all
				// aggregation functions have length 3
				constructedForField := aggregateFldName[:len(aggregateFldName)-3]
				// constructedForDgraphPredicate stores the Dgraph predicate for which aggregate function
				// has been queried. Eg. Post.name for nameMin
				constructedForDgraphPredicateField := aggregateField.DgraphPredicateForAggregateField()
				// Adding the corresponding var field if it has not been added before. isAggregateVarAdded
				// ensures that a var queried is added at maximum once.
				if !isAggregateVarAdded[constructedForField] {
					child := &dql.GraphQuery{
						Var:  f.DgraphAlias() + "_" + constructedForField + "Var",
						Attr: constructedForDgraphPredicateField,
					}
					// The var field is added to mainQuery. This adds the following DQL query.
					// Author.postsAggregate : Author.posts {
					//   Author.postsAggregate_nameVar as Post.name
					// }
					mainField.Children = append(mainField.Children, child)
					isAggregateVarAdded[constructedForField] = true
				}
				aggregateChild := &dql.GraphQuery{
					Alias: aggregateField.DgraphAlias() + "_" + f.DgraphAlias(),
					Attr: strings.ToLower(function) +
						"(val(" + "" + f.DgraphAlias() + "_" + constructedForField + "Var))",
				}
				// This adds the following DQL query
				// PostAggregateResult.nameMin_Author.postsAggregate : min(val(Author.postsAggregate_nameVar))
				otherAggregateChildren = append(otherAggregateChildren, aggregateChild)
				break
			}
		}
	}
	// mainField is only added as an aggregate child if it has any children fields inside it.
	// This ensures that if only count aggregation field is there, the mainField is not added.
	// As mainField contains only var fields. It is not needed in case of count.
	if len(mainField.Children) > 0 {
		aggregateChildren = append([]*dql.GraphQuery{mainField}, aggregateChildren...)
	}
	rbac := auth.evaluateStaticRules(constructedForType)
	if rbac == schema.Negative {
		return nil, nil
	}
	var parentVarName, parentQryName string
	if len(f.SelectionSet()) > 0 && !auth.isWritingAuth && auth.hasAuthRules {
		parentVarName = auth.parentVarName
		parentQryName = auth.varName
		auth.parentVarName = auth.varGen.Next(f.Type(), "", "", auth.isWritingAuth)
		auth.varName = auth.varGen.Next(f.Type(), "", "", auth.isWritingAuth)
	}
	var fieldAuth, retAuthQueries []*dql.GraphQuery
	var authFilter *dql.FilterTree
	if constructedForType.IsInterface() && rbac != schema.Negative && !bypassed &&
		len(f.SelectionSet()) > 0 && !auth.isWritingAuth && auth.hasAuthRules {
		// what is counted under a field of an interface type is held to the rules of
		// the types that implement it, as the records themselves are (nestedInterfaceAuth)
		fieldAuth, authFilter = auth.nestedInterfaceAuth(constructedForType, namedTypes, typesNamed)
	} else if rbac == schema.Uncertain {
		fieldAuth, authFilter = auth.rewriteAuthQueries(constructedForType)
	}
	// At this stage aggregateChildren only contains the count aggregate fields and
	// possibly mainField. Auth filters are added to count aggregation fields and
	// mainField. Adding filters only for mainField is sufficient for other aggregate
	// functions as the aggregation functions use var from mainField.

	// Adds auth queries. The variable authQueriesAppended ensures that auth queries are
	// appended only once. This also merges auth filters and any other filters of count
	// aggregation fields / mainField.
	if len(f.SelectionSet()) > 0 && !auth.isWritingAuth && auth.hasAuthRules {
		commonAuthQueryVars := buildCommonAuthQueries(f, auth, parentVarName)
		// add child filter to parent query, auth filters to selection query and
		// selection query as a filter to child
		commonAuthQueryVars.selectionQry.Filter = authFilter
		var authQueriesAppended = false
		for _, aggregateChild := range aggregateChildren {
			if !authQueriesAppended {
				commonAuthQueryVars.parentQry.Children[0].Filter = aggregateChild.Filter
				// DQL requires definitions before uses. The dependency chain is:
				//   parentQry  → defines auth.varName (aggregate result var)
				//   fieldAuth  → uses auth.varName (auth var blocks for the field type)
				//   selectionQry → uses auth.varName AND authFilter vars from fieldAuth
				// Emit in this order so every var is defined before it is used.
				retAuthQueries = append(retAuthQueries, commonAuthQueryVars.parentQry)
				retAuthQueries = append(retAuthQueries, fieldAuth...)
				retAuthQueries = append(retAuthQueries, commonAuthQueryVars.selectionQry)
				authQueriesAppended = true
			}
			aggregateChild.Filter = &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: commonAuthQueryVars.selectionQry.Var}},
				},
			}
		}
		// Restore the auth state after processing is done.
		auth.parentVarName = parentVarName
		auth.varName = parentQryName
	} else {
		retAuthQueries = append(retAuthQueries, fieldAuth...)
	}
	// otherAggregation Children are appended to aggregationChildren to return them.
	// This step is performed at the end to ensure that auth and other filters are
	// not added to them.
	aggregateChildren = append(aggregateChildren, otherAggregateChildren...)
	retAuthQueries = append(retAuthQueries, varQry...)
	return aggregateChildren, retAuthQueries
}

// nestedInterfaceAuth returns the rules of a field whose type is an interface, read
// under a record: the rules of each type that implements the interface, each asked of
// the records of that type the edge leads to (uid(authRw.varName)). An implementing
// type inherits the interface's own rules, so these stand in for them.
//
// A type whose rules the caller meets whatever the record (or that has none) is shown
// by its type alone; a type the caller can never read is left out. Where every type is
// shown, there is nothing to test and both results are nil.
//
// Without this a field of an interface type was held only to the rules the interface
// declares itself, which for most interfaces is none: a record the caller could not
// query was readable under any record that pointed at it.
//
// named, when given, is the list of types the field's own filter asks for (memberTypes):
// the others are filtered out of this field by that filter and are left out here. It is
// the field's own list and not the rewriter's note of such lists (allowedTypesForEdge),
// which is kept by type name for the whole query: read from there, one field that named
// its types switched the rules off for every later field of the same interface.
func (authRw *authRewriter) nestedInterfaceAuth(typ schema.Type, named []string, isNamed bool) ([]*dql.GraphQuery, *dql.FilterTree) {
	if authRw == nil || authRw.isWritingAuth {
		return nil, nil
	}
	edgeVar := authRw.varName
	defer func() { authRw.varName = edgeVar }()

	var qrys []*dql.GraphQuery
	var tested []*dql.FilterTree
	var shown []interface{}
	open := true
	for _, object := range typ.ImplementingTypes() {
		if isNamed {
			// the field's filter names the types it is about: the others are already
			// filtered out of it
			asked := false
			for _, a := range named {
				asked = asked || a == object.Name()
			}
			if !asked {
				continue
			}
		}
		switch authRw.evaluateStaticRules(object) {
		case schema.Negative:
			open = false
			continue
		case schema.Positive:
			shown = append(shown, object.DgraphName())
			continue
		}
		typeVar := authRw.varGen.Next(object, "", "", authRw.isWritingAuth)
		authRw.varName = typeVar
		blocks, filter := authRw.rewriteAuthQueries(object)
		authRw.varName = edgeVar
		if filter == nil {
			// no rule to test
			shown = append(shown, object.DgraphName())
			continue
		}
		open = false
		if authQueriesReferenceVar(blocks, typeVar) || filterTreeReferencesVar(filter, typeVar) {
			// the records of this type the edge leads to
			qrys = append(qrys, &dql.GraphQuery{
				Attr:   "var",
				Var:    typeVar,
				Func:   &dql.Function{Name: "uid", Args: []dql.Arg{{Value: edgeVar}}},
				Filter: &dql.FilterTree{Func: buildTypeFunc(object.DgraphName())},
			})
		}
		qrys = append(qrys, blocks...)
		tested = append(tested, &dql.FilterTree{
			Op:    "and",
			Child: []*dql.FilterTree{{Func: buildTypeFunc(object.DgraphName())}, filter},
		})
	}
	if open {
		return nil, nil
	}
	if len(shown) > 0 {
		tested = append(tested, memberTypesFilter(shown))
	}
	switch len(tested) {
	case 0:
		// no type of the interface is this caller's to read
		return nil, &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: []uint64{0}}}
	case 1:
		return qrys, tested[0]
	}
	return qrys, &dql.FilterTree{Op: "or", Child: tested}
}

// namedMemberTypes returns the types a filter on an interface asks for (memberTypes), and
// whether it asks for any.
func namedMemberTypes(filter map[string]interface{}) ([]string, bool) {
	mt, ok := filter["memberTypes"]
	if !ok {
		return nil, false
	}
	list, _ := mt.([]interface{})
	names := make([]string, 0, len(list))
	for _, n := range list {
		if s, ok := n.(string); ok && s != "" {
			names = append(names, s)
		}
	}
	return names, true
}

// TODO(GRAPHQL-874), Optimise Query rewriting in case of multiple alias with same filter.
// addSelectionSetFrom adds all the selections from field into q, and returns a list
// of extra queries needed to satisfy auth requirements
func addSelectionSetFrom(
	q *dql.GraphQuery,
	field schema.Field,
	auth *authRewriter) []*dql.GraphQuery {

	var authQueries []*dql.GraphQuery

	selSet := field.SelectionSet()
	if len(selSet) > 0 {
		// Only add dgraph.type as a child if this field is an abstract type and has some children.
		// dgraph.type would later be used in CompleteObject as different objects in the resulting
		// JSON would return different fields based on their concrete type.
		if field.AbstractType() {
			q.Children = append(q.Children, &dql.GraphQuery{
				Attr: "dgraph.type",
			})

		} else if !auth.writingAuth() &&
			len(selSet) == 1 &&
			selSet[0].Name() == schema.Typename {
			q.Children = append(q.Children, &dql.GraphQuery{
				// we don't need this for auth queries because they are added by us used for internal purposes.
				// Querying it for them would just add an overhead which we can avoid.
				Attr:  "uid",
				Alias: "dgraph.uid",
			})
		}
	}

	// These fields might not have been requested by the user directly as part of the query but
	// are required in the body template for other @custom fields requested within the query.
	// We must fetch them from Dgraph.
	requiredFields := make(map[string]schema.FieldDefinition)
	// fieldAdded is a map from field's dgraph alias to bool.
	// It tells whether a field with that dgraph alias has been added to DQL query or not.
	fieldAdded := make(map[string]bool)

	for _, f := range field.SelectionSet() {
		if f.IsCustomHTTP() {
			for dgAlias, fieldDef := range f.CustomRequiredFields() {
				requiredFields[dgAlias] = fieldDef
			}
			// This field is resolved through a custom directive so its selection set doesn't need
			// to be part of query rewriting.
			continue
		}
		// We skip typename because we can generate the information from schema or
		// dgraph.type depending upon if the type is interface or not. For interface type
		// we always query dgraph.type and can pick up the value from there.
		if f.Skip() || !f.Include() || f.Name() == schema.Typename {
			continue
		}

		// Handle aggregation queries
		if f.IsAggregateField() {
			aggregateChildren, aggregateAuthQueries := buildAggregateFields(f, auth)

			authQueries = append(authQueries, aggregateAuthQueries...)
			q.Children = append(q.Children, aggregateChildren...)
			// As all child fields inside aggregate have been looked at. We can continue
			fieldAdded[f.DgraphAlias()] = true
			continue
		}

		child := &dql.GraphQuery{
			Alias: f.DgraphAlias(),
		}
		// An edge from a tenant's record to a record of the control plane: the edge is
		// in the tenant's namespace and what it leads to is in the root's. The block,
		// and every block made for what is under it, is marked so (see planeEdge).
		crossing := planeEdge(field, f)
		child.Template = crossing

		// if field of IDType has @external directive then it means that
		// it stored as String with Hash index internally in the dgraph.
		if f.Type().Name() == schema.IDType && !f.IsExternal() {
			child.Attr = "uid"
		} else {
			child.Attr = f.DgraphPredicate()
		}

		filter, _ := f.ArgValue("filter").(map[string]interface{})
		// the types the field's filter names, read before addFilter takes them out of it
		namedTypes, typesNamed := namedMemberTypes(filter)
		// if this field has been filtered out by the filter, then don't add it in DQL query
		includeField, varQry := addFilter(child, f.Type(), filter, auth, f.Alias())
		if crossing {
			markTemplate(varQry)
		}
		if !includeField {
			continue
		}

		authQueries = append(authQueries, varQry...)

		// Add type filter in case the Dgraph predicate is a reverse edge
		if strings.HasPrefix(f.DgraphPredicate(), "~") {
			addTypeFilter(child, f.Type())
		}

		addOrder(child, f)
		addPagination(child, f, auth)
		addCascadeDirective(child, f)
		oldSelector := auth.selector
		arrived := arrivingBy(field.Type(), f)
		auth.arrival = arrived
		rbac := auth.evaluateStaticRules(f.Type())
		auth.arrival = nil
		exceptRules := f.BypassAuthExcept()
		shouldBypass := f.EvaluateBypassAuth(auth.authVariables)
		if shouldBypass && len(exceptRules) == 0 {
			rbac = schema.Positive
		}
		if shouldBypass && len(exceptRules) > 0 {
			rbac = schema.Uncertain
			auth.selector = func(t schema.Type) *schema.RuleNode {
				return filteredRules(oldSelector(t), exceptRules)
			}
		}

		// Since the recursion processes the query in bottom up way, we store the state of the so
		// that we can restore it later.
		var parentVarName, parentQryName string
		if len(f.SelectionSet()) > 0 && !auth.isWritingAuth && auth.hasAuthRules {
			parentVarName = auth.parentVarName
			parentQryName = auth.varName
			auth.parentVarName = auth.varGen.Next(f.Type(), "", "", auth.isWritingAuth)
			auth.varName = auth.varGen.Next(f.Type(), "", "", auth.isWritingAuth)
		}

		var selectionAuth []*dql.GraphQuery
		if !f.Type().IsGeo() {
			selectionAuth = addSelectionSetFrom(child, f, auth)
		}

		restoreAuthState := func() {
			auth.selector = oldSelector
			if len(f.SelectionSet()) > 0 && !auth.isWritingAuth && auth.hasAuthRules {
				// Restore the auth state after processing is done.
				auth.parentVarName = parentVarName
				auth.varName = parentQryName
			}
		}

		fieldAdded[f.DgraphAlias()] = true

		if rbac == schema.Positive || rbac == schema.Uncertain {
			q.Children = append(q.Children, child)
		}

		var fieldAuth []*dql.GraphQuery
		var authFilter *dql.FilterTree
		if rbac == schema.Negative && auth.hasAuthRules && auth.hasCascade && !auth.isWritingAuth {
			// If RBAC rules are evaluated to Negative but we have cascade directive we continue
			// to write the query and add a dummy filter that doesn't return anything.
			// Example: AdminTask5 as var(func: uid())
			q.Children = append(q.Children, child)
			varName := auth.varGen.Next(f.Type(), "", "", auth.isWritingAuth)
			fieldAuth = append(fieldAuth, &dql.GraphQuery{
				Var:  varName,
				Attr: "var",
				Func: &dql.Function{
					Name: "uid",
				},
			})
			authFilter = &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: varName}},
				},
			}
			rbac = schema.Positive
		} else if rbac == schema.Negative {
			// If RBAC rules are evaluated to Negative, we don't write queries for deeper levels.
			// Hence we don't need to do any further processing for this field.
			// The field is left out, and so is its filter: the blocks that filter was
			// written with go too, or they define variables nothing uses and the whole
			// query is refused ("Some variables are defined but not used").
			authQueries = authQueries[:len(authQueries)-len(varQry)]
			restoreAuthState()
			continue
		}

		// If RBAC rules are evaluated to `Uncertain` then we add the Auth rules.
		if f.Type().IsInterface() && !shouldBypass && len(f.SelectionSet()) > 0 &&
			!auth.isWritingAuth && auth.hasAuthRules {
			// The records the edge leads to are of the types that implement the
			// interface, and each is held to the rules of its own type, as it is when
			// the interface is queried at the top.
			auth.arrival = arrived
			fieldAuth, authFilter = auth.nestedInterfaceAuth(f.Type(), namedTypes, typesNamed)
			auth.arrival = nil
		} else if rbac == schema.Uncertain {
			auth.arrival = arrived
			fieldAuth, authFilter = auth.rewriteAuthQueries(f.Type())
			auth.arrival = nil
		}

		if len(f.SelectionSet()) > 0 && !auth.isWritingAuth && auth.hasAuthRules {
			commonAuthQueryVars := buildCommonAuthQueries(f, auth, parentVarName)
			// The selection query draws from uid(auth.varName), which is what the
			// blocks of a rule about the record itself start from (SPIKE, see
			// record_rules.go).
			if inlineRecordRulesOn && !f.Type().IsInterface() && !f.Type().IsUnion() {
				fieldAuth, authFilter = inlineRecordRules(fieldAuth, authFilter, auth.varName, f.Type().DgraphName())
			}
			// add child filter to parent query, auth filters to selection query and
			// selection query as a filter to child
			commonAuthQueryVars.parentQry.Children[0].Filter = child.Filter
			commonAuthQueryVars.selectionQry.Filter = authFilter
			if crossing {
				// both test the records the edge leads to
				commonAuthQueryVars.parentQry.Children[0].Template = true
				commonAuthQueryVars.selectionQry.Template = true
			}
			child.Filter = &dql.FilterTree{
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: commonAuthQueryVars.selectionQry.Var}},
				},
			}
			// DQL requires definitions before uses. The dependency chain is:
			//   parentQry  → defines auth.varName (e.g. TaskOccurrence_4)
			//   fieldAuth  → uses auth.varName (e.g. TaskOccurrence_Auth5)
			//   selectionQry → uses auth.varName AND authFilter vars from fieldAuth
			// Emit in this order so every var is defined before it is used.
			authQueries = append(authQueries, commonAuthQueryVars.parentQry)
			authQueries = append(authQueries, fieldAuth...)
			authQueries = append(authQueries, commonAuthQueryVars.selectionQry)
		} else {
			authQueries = append(authQueries, fieldAuth...)
		}
		if crossing {
			markTemplate(fieldAuth)
			markTemplate(selectionAuth)
		}
		authQueries = append(authQueries, selectionAuth...)
		restoreAuthState()
	}

	// Sort the required fields before adding them to q.Children so that the query produced after
	// rewriting has a predictable order.
	rfset := make([]string, 0, len(requiredFields))
	for dgAlias := range requiredFields {
		rfset = append(rfset, dgAlias)
	}
	sort.Strings(rfset)

	// Add fields required by other custom fields which haven't already been added as a
	// child to be fetched from Dgraph.
	for _, dgAlias := range rfset {
		if !fieldAdded[dgAlias] {
			f := requiredFields[dgAlias]
			child := &dql.GraphQuery{
				Alias: f.DgraphAlias(),
			}

			if f.Type().Name() == schema.IDType && !f.IsExternal() {
				child.Attr = "uid"
			} else {
				child.Attr = f.DgraphPredicate()
			}
			q.Children = append(q.Children, child)
		}
	}

	return authQueries
}

func addOrder(q *dql.GraphQuery, field schema.Field) {
	orderArg := field.ArgValue("order")
	order, ok := orderArg.(map[string]interface{})
	for ok {
		ascArg := order["asc"]
		descArg := order["desc"]
		thenArg := order["then"]

		if asc, ok := ascArg.(string); ok {
			q.Order = append(q.Order,
				&pb.Order{Attr: field.Type().DgraphPredicate(asc)})
		} else if desc, ok := descArg.(string); ok {
			q.Order = append(q.Order,
				&pb.Order{Attr: field.Type().DgraphPredicate(desc), Desc: true})
		}

		order, ok = thenArg.(map[string]interface{})
	}
}

// pageLimits are the page sizes of a deployment: the one a list is given when a query
// asks for none, and the largest a query may ask for. Zero is no limit. They are the
// same for every caller: who may ask for how much is the gateway's to decide, from the
// query's estimated size and the caller's tier, not this layer's.
var pageLimits struct {
	defaultFirst, maxFirst int64
}

// SetPageLimits sets the page sizes (see pageLimits). They apply to the lists of a
// query a caller sends: at its top and under its records. They do not apply to a rule's
// own query, to the query a mutation reads its result with, to a query the schema
// declares for a caller with no tenant, or to a request one of the deployment's own
// services makes under its own identity (which does not come through the gateway, and
// reads lists to act on all of them).
func SetPageLimits(defaultFirst, maxFirst int) {
	pageLimits.defaultFirst, pageLimits.maxFirst = int64(defaultFirst), int64(maxFirst)
}

// pageSizes returns the page sizes that apply to the query this rewriter is for:
// the default and the largest, each 0 for none.
func (authRw *authRewriter) pageSizes() (def, max int64) {
	if authRw == nil || !authRw.limitPages || authRw.isWritingAuth {
		return 0, 0
	}
	def, max = pageLimits.defaultFirst, pageLimits.maxFirst
	if max > 0 && def > max {
		def = max
	}
	return def, max
}

// madeByAService reports whether the request carries the identity of one of the
// deployment's own services (x.IsService), as lambda's requests do whoever's token
// they also carry.
func madeByAService(ctx context.Context) bool {
	p := x.PrincipalFrom(ctx)
	return p != nil && x.IsService(x.RootNamespace, p.Groups)
}

func addPagination(q *dql.GraphQuery, field schema.Field, authRw *authRewriter) {
	q.Args = make(map[string]string)

	var def, max int64
	if field.Type() != nil && field.Type().ListType() != nil {
		def, max = authRw.pageSizes()
	}
	first := field.ArgValue("first")
	if first != nil {
		text := fmt.Sprintf("%v", first)
		if max > 0 {
			// a page from either end (a negative first counts from the last record). 0 is
			// "no page" to the store, so under a largest page it is the largest page.
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				if n == 0 {
					text = strconv.FormatInt(max, 10)
				} else if n > max {
					text = strconv.FormatInt(max, 10)
				} else if n < -max {
					text = strconv.FormatInt(-max, 10)
				}
			}
		}
		q.Args["first"] = text
	} else if def > 0 {
		q.Args["first"] = strconv.FormatInt(def, 10)
	}

	offset := field.ArgValue("offset")
	if offset != nil {
		q.Args["offset"] = fmt.Sprintf("%v", offset)
	}
}

func addCascadeDirective(q *dql.GraphQuery, field schema.Field) {
	q.Cascade = field.Cascade()
}

func convertIDs(idsSlice []interface{}) []uint64 {
	ids := make([]uint64, 0, len(idsSlice))
	for _, id := range idsSlice {
		uid, err := strconv.ParseUint(id.(string), 0, 64)
		if err != nil {
			// Skip sending the is part of the query to Dgraph.
			continue
		}
		ids = append(ids, uid)
	}
	return ids
}

func extractQueryFilter(f schema.Field) map[string]interface{} {
	filter, _ := f.ArgValue("filter").(map[string]interface{})
	return filter
}

func idFilter(filter map[string]interface{}, idField schema.FieldDefinition) []uint64 {
	if filter == nil || idField == nil {
		return nil
	}

	idsFilter := filter[idField.Name()]
	if idsFilter == nil {
		return nil
	}
	var idsSlice []interface{}
	// idsFilter can be an single string value (most common) or
	// an interface{} slice
	switch f := idsFilter.(type) {
	case string:
		idsSlice = append(idsSlice, f)
	case []interface{}:
		idsSlice = f
	default:
		// if an unexpected type is encountered, fail silently
		return nil
	}
	return convertIDs(idsSlice)
}

// addFilter adds a filter to the input DQL query. It returns false if the field for which the
// filter was specified should not be included in the DQL query.
// Currently, it would only be false for a union field when no memberTypes are queried.
func addFilter(q *dql.GraphQuery,
	typ schema.Type,
	filter map[string]interface{},
	auth *authRewriter,
	queryName string) (bool, []*dql.GraphQuery) {

	varQry := []*dql.GraphQuery{}

	if len(filter) == 0 {
		return true, varQry
	}

	// There are two cases here.
	// 1. It could be the case of a filter at root.  In this case we would have added a uid
	// function at root. Lets delete the ids key so that it isn't added in the filter.
	// Also, we need to add a dgraph.type filter.
	// 2. This could be a deep filter. In that case we don't need to do anything special.
	idField := typ.IDField()
	idName := ""
	if idField != nil {
		idName = idField.Name()
	}

	_, hasIDsFilter := filter[idName]
	filterAtRoot := hasIDsFilter && q.Func != nil && q.Func.Name == "uid"
	if filterAtRoot {
		// If id was present as a filter,
		delete(filter, idName)
	}

	// set when the filter of a field of an interface type names the implementing types it wants
	var memberTypes *dql.FilterTree
	if typ.IsUnion() {
		if filter, varq, includeField := buildUnionFilter(typ, filter, auth, queryName); includeField {
			q.Filter = filter
			varQry = varq
		} else {
			return false, varQry
		}
	} else {
		// For interface types: intercept memberTypes before calling buildFilter.
		// memberTypes scopes the root func: type(...) to only the requested implementors.
		// It is only honoured at the top-level filter (not inside and/or/not) and is
		// consumed here so that buildFilter never sees it as a regular predicate.
		//
		// Empty list (memberTypes: []) → deny-all: replace func: type(...) with
		// uid(0x0) so the query returns no results, consistent with union filter
		// behaviour on an empty memberTypes list.
		if typ.IsInterface() {
			if mt, ok := filter["memberTypes"]; ok {
				delete(filter, "memberTypes")
				if names, ok := mt.([]interface{}); ok {
					var allowed []string
					for _, n := range names {
						if s, ok := n.(string); ok && s != "" {
							allowed = append(allowed, s)
						}
					}
					if len(allowed) > 0 {
						if auth.allowedTypesForEdge == nil {
							auth.allowedTypesForEdge = make(map[string][]string)
						}
						auth.allowedTypesForEdge[typ.Name()] = allowed
					}

					if q.Func != nil && q.Func.Name == "type" {
						if len(names) == 0 {
							// empty list → match nothing
							q.Func = &dql.Function{Name: "uid", UID: []uint64{0}}
						} else {
							args := make([]dql.Arg, 0, len(names))
							for _, n := range names {
								if s, ok := n.(string); ok && s != "" {
									args = append(args, dql.Arg{Value: s})
								}
							}
							if len(args) > 0 {
								q.Func.Args = args
							}
						}
					} else if q.Func == nil {
						// A field, not a root: there is no func: type(...) to scope, so the
						// edge is followed to records of the named types only. Without this
						// the list was taken out of the filter and nothing held the field to
						// it: a rule that names the types it is about selected every type.
						memberTypes = memberTypesFilter(names)
					}
				}
			}
		}
		q.Filter, varQry = buildFilter(typ, filter, auth, queryName)
		if memberTypes != nil {
			if q.Filter == nil {
				q.Filter = memberTypes
			} else {
				q.Filter = &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{memberTypes, q.Filter}}
			}
		}
	}
	if filterAtRoot {
		addTypeFilter(q, typ)
	}
	return true, varQry
}

// buildFilter builds a Dgraph dql.FilterTree from a GraphQL 'filter' arg.
//
// All the 'filter' args built by the GraphQL layer look like
// filter: { title: { anyofterms: "GraphQL" }, ... }
// or
// filter: { title: { anyofterms: "GraphQL" }, isPublished: true, ... }
// or
// filter: { title: { anyofterms: "GraphQL" }, and: { not: { ... } } }
// or
// filter: { <nested-field>: { ... }, ... }
// etc
//
// typ is the GraphQL type we are filtering on, and is needed to turn for example
// title (the GraphQL field) into Post.title (to Dgraph predicate).
//
// buildFilter turns any one filter object into a conjunction
// eg:
// filter: { title: { anyofterms: "GraphQL" }, isPublished: true }
// into:
// @filter(anyofterms(Post.title, "GraphQL") AND eq(Post.isPublished, true))
//
// Filters with `or:` and `not:` get translated to Dgraph OR and NOT.
//
// TODO: There's cases that don't make much sense like
// filter: { or: { title: { anyofterms: "GraphQL" } } }
// bubble back to the user as a GraphQL error when the query fails. Really,
// they should fail query validation and never get here.

func isBroadFilter(v interface{}, typ schema.Type) bool {
	switch val := v.(type) {
	case map[string]interface{}:
		if len(val) == 0 {
			return true
		}
		for k, subVal := range val {
			if k == "_metadata" || k == "not" {
				continue
			}
			if typ != nil {
				if k == "and" || k == "or" {
					if !isBroadFilter(subVal, typ) {
						return false
					}
					continue
				}
				fd := typ.Field(k)
				if fd != nil {
					// Clean Engine Heuristic: Skip any Boolean fields entirely because they
					// are fundamentally low-selectivity (e.g. soft-delete deleted: false flags).
					if fd.Type().IsInbuiltOrEnumType() && fd.Type().Name() == "Boolean" {
						continue
					}
					if !fd.Type().IsInbuiltOrEnumType() {
						if !isBroadFilter(subVal, fd.Type()) {
							return false
						}
						continue
					}
				}
			}
			// Fallback/Leaf/Operator evaluations (e.g. eq, in, range operations)
			if k == "eq" || k == "in" || k == "le" || k == "ge" || k == "gt" || k == "lt" {
				return false
			}
			if !isBroadFilter(subVal, nil) {
				return false
			}
		}
		return true
	case []interface{}:
		for _, item := range val {
			if !isBroadFilter(item, typ) {
				return false
			}
		}
		return true
	default:
		// Primitive types (string, bool, int, float, etc.) signify a direct equality filter,
		// which is a selective/narrow check.
		return false
	}
}

func buildFilter(typ schema.Type,
	filter map[string]interface{},
	auth *authRewriter,
	queryName string) (*dql.FilterTree, []*dql.GraphQuery) {

	var varQry []*dql.GraphQuery
	var ands []*dql.FilterTree
	var or *dql.FilterTree
	// Get a stable ordering so we generate the same thing each time.
	var keys []string
	for key := range filter {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	// Each key in filter is either "and", "or", "not" or the field name it
	// applies to such as "title" in: `title: { anyofterms: "GraphQL" }``
	for _, field := range keys {
		if filter[field] == nil {
			continue
		}

		// derive variable name for nested objects
		qn := queryName + "_" + field

		switch field {

		// In 'and', 'or' and 'not' cases, filter[field] must be a map[string]interface{}
		// or it would have failed GraphQL validation - e.g. 'filter: { and: 10 }'
		// would have failed validation.

		case "and":
			// title: { anyofterms: "GraphQL" }, and: { ... }
			//                       we are here ^^
			// ->
			// @filter(anyofterms(Post.title, "GraphQL") AND ... )

			// The value of the and argument can be either an object or an array, hence we handle
			// both.
			// ... and: {}
			// ... and: [{}]
			switch v := filter[field].(type) {
			case map[string]interface{}:
				ft, qs := buildFilter(typ, v, auth, qn)
				ands = append(ands, ft)
				varQry = append(varQry, qs...)
			case []interface{}:
				for i, obj := range v {
					// For a single-element list (GraphQL coerces bare objects to [obj])
					// keep the parent qn unchanged to preserve stable variable names like
					// queryNested_X_and_y instead of queryNested_X_and_0_y.
					// Multiple elements get a numeric suffix for uniqueness.
					var childQueryName string
					if len(v) == 1 {
						childQueryName = qn
					} else {
						childQueryName = fmt.Sprintf("%s_%d", qn, i)
					}
					ft, qs := buildFilter(typ, obj.(map[string]interface{}), auth, childQueryName)
					ands = append(ands, ft)
					varQry = append(varQry, qs...)
				}
			}
		case "or":
			// title: { anyofterms: "GraphQL" }, or: { ... }
			//                       we are here ^^
			// ->
			// @filter(anyofterms(Post.title, "GraphQL") OR ... )

			// The value of the or argument can be either an object or an array, hence we handle
			// both.
			// ... or: {}
			// ... or: [{}]
			switch v := filter[field].(type) {
			case map[string]interface{}:
				cond, qs := buildFilter(typ, v, auth, qn)
				or = cond
				varQry = append(varQry, qs...)
			case []interface{}:
				ors := make([]*dql.FilterTree, 0, len(v))
				for i, obj := range v {
					// For a single-element list (GraphQL coerces bare objects to [obj])
					// keep the parent qn unchanged to preserve stable variable names like
					// queryNested_X_or_y instead of queryNested_X_or_0_y.
					var childQueryName string
					if len(v) == 1 {
						childQueryName = qn
					} else {
						childQueryName = fmt.Sprintf("%s_%d", qn, i)
					}
					ft, qs := buildFilter(typ, obj.(map[string]interface{}), auth, childQueryName)
					ors = append(ors, ft)
					varQry = append(varQry, qs...)
				}
				or = &dql.FilterTree{
					Child: ors,
					Op:    "or",
				}
			}
		case "not":
			// title: { anyofterms: "GraphQL" }, not: { isPublished: true}
			//                       we are here ^^
			// ->
			// @filter(anyofterms(Post.title, "GraphQL") AND NOT eq(Post.isPublished, true))
			not, qs := buildFilter(typ, filter[field].(map[string]interface{}), auth, qn)
			ands = append(ands,
				&dql.FilterTree{
					Op:    "not",
					Child: []*dql.FilterTree{not},
				})
			varQry = append(varQry, qs...)
		default:
			fd := typ.Field(field)
			// memberTypes and _metadata are consumed at top-levels.
			// Skip them to avoid nil-pointer panics or unrecognized field errors.
			if field == "memberTypes" || field == "_metadata" {
				continue
			}
			if fd != nil && fd.HasEmbeddingDirective() {
				embeddingFilter, ok := filter[field].(map[string]interface{})
				if !ok {
					continue
				}
				fn, val := first(embeddingFilter)

				var similarToFunc *dql.Function
				var qs []*dql.GraphQuery
				var err error

				// qn is queryName + "_" + field, e.g. "queryPost_embedding"
				similarVar := qn + "_similar"

				switch fn {
				case "similarToVector":
					similarToFunc, qs = buildSimilarToVectorFilter(typ, fd, val.(map[string]interface{}))
				case "similarToText":
					similarToFunc, qs, err = buildSimilarToTextFilter(typ, fd, val.(map[string]interface{}))
					if err != nil {
						// Fail closed: without its embedding the search matches nothing. Skipped,
						// the filter was dropped and every record of the type came back (a
						// failed embedding model on dev answered a category search with all of
						// a workspace's categories, 15 Dec 2026).
						glog.Errorf("Error in buildSimilarToTextFilter (the search matches nothing): %v", err)
						ands = append(ands, &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: []uint64{0}}})
						continue
					}
				case "similarToId":
					similarToFunc, qs = buildSimilarToIdFilter(typ, fd, val.(map[string]interface{}), auth, qn)
				}

				if similarToFunc != nil {
					similarQuery := &dql.GraphQuery{
						Attr: "var",
						Func: similarToFunc,
						Children: []*dql.GraphQuery{{
							Attr: "uid",
							Var:  similarVar,
						}},
					}
					qs = append(qs, similarQuery)

					ands = append(ands, &dql.FilterTree{
						Func: &dql.Function{
							Name: "uid",
							Args: []dql.Arg{{Value: similarVar}},
						},
					})
				}

				if len(qs) > 0 {
					varQry = append(varQry, qs...)
				}
				continue
			}
			// Handle nested object filtering
			//
			// filter: { <nested-field>: { ... }, ... }
			//     we are here ^^
			// ->
			// var() @filter(<nested-field-filter>){
			// 		nested_field_name as <inverse field>
			// }
			// root() @filter(var(nested_field_name))
			if fd != nil && fd.HasSearchDirective() && !fd.Type().IsInbuiltOrEnumType() {
				nestedFilter := filter[field].(map[string]interface{})

				// 1. Extract _metadata if present
				var queryStrategy string
				if meta, ok := nestedFilter["_metadata"]; ok {
					delete(nestedFilter, "_metadata")
					if metaMap, ok := meta.(map[string]interface{}); ok {
						if l, ok := metaMap["lookup"].(string); ok {
							queryStrategy = l
						}
					}
				}

				// 2. Resolve final strategy (Dynamic Resolution Heuristics)
				resolvedStrategy := queryStrategy
				if resolvedStrategy == "" {
					resolvedStrategy = fd.LookupStrategy()
				}
				if resolvedStrategy == "" || resolvedStrategy == "DYNAMIC" {
					if fd.Inverse() != nil || (!fd.Type().IsInbuiltOrEnumType() && fd.HasSearchDirective()) {
						// Smarter Dynamic Heuristic:
						// If the nested filter is broad/low-selectivity (e.g., just checking 'deleted: false'),
						// we dynamically select the FORWARD strategy to bypass traversing massive index lists.
						if isBroadFilter(nestedFilter, fd.Type()) {
							resolvedStrategy = "FORWARD"
						} else {
							resolvedStrategy = "REVERSE"
						}
					} else {
						resolvedStrategy = "FORWARD"
					}
				}

				// SPIKE: a filter through an edge from a tenant's record into the control
				// plane. The edge has no inverse to walk back along, and the records it
				// leads to are in the root namespace: they are found there first, and the
				// edge is tested against them where the parent is read.
				crossing := typ.Plane() != schema.PlaneControl && fd.Type().Plane() == schema.PlaneControl
				if crossing {
					resolvedStrategy = "FORWARD"
				}

				// For interface-typed nested fields: extract memberTypes before calling
				// buildFilter so it scopes the nested var query's func: type(...) rather
				// than being silently dropped.
				nestedFuncArgs := []dql.Arg{{Value: fd.Type().DgraphName()}} // default: full interface
				nestedDenyAll := false
				if fd.Type().IsInterface() {
					if mt, ok := nestedFilter["memberTypes"]; ok {
						delete(nestedFilter, "memberTypes")
						if names, ok := mt.([]interface{}); ok {
							var allowed []string
							for _, n := range names {
								if s, ok := n.(string); ok && s != "" {
									allowed = append(allowed, s)
								}
							}
							implTypes := fd.Type().ImplementingTypes()
							if len(allowed) > 0 && len(allowed) < len(implTypes) {
								if auth.allowedTypesForEdge == nil {
									auth.allowedTypesForEdge = make(map[string][]string)
								}
								auth.allowedTypesForEdge[fd.DgraphPredicate()] = allowed
								auth.allowedTypesForEdge[fd.Type().Name()] = allowed
							}

							if len(names) == 0 {
								nestedDenyAll = true
							} else {
								args := make([]dql.Arg, 0, len(names))
								for _, n := range names {
									if s, ok := n.(string); ok && s != "" {
										args = append(args, dql.Arg{Value: s})
									}
								}
								if len(args) > 0 && len(args) < len(implTypes) {
									nestedFuncArgs = args
								}
							}
						}
					}
				}

				// Seeded: where the parents come from and about how many there are is known (a
				// query's own filter), and the edge leads to a type with many more records: the
				// condition is asked of the records the parents' edge reaches, not of every
				// record of the type. On dev's demo workspace a filter through
				// Placement.forApplication.forJob asked the rules of all 40k jobs to keep the
				// few hundred the placements point at (326 -> 69 ms). Not where the lookup is
				// declared REVERSE, by the schema or the request.
				seeded, seededEst := false, 0
				if parent := auth.filterSeed; parent != nil && !crossing && !nestedDenyAll &&
					(resolvedStrategy == "FORWARD" || (queryStrategy == "" &&
						(fd.LookupStrategy() == "" || fd.LookupStrategy() == "DYNAMIC"))) {
					types := make([]string, 0, len(nestedFuncArgs))
					for _, a := range nestedFuncArgs {
						types = append(types, a.Value)
					}
					if est, ok := auth.seedsTo(parent, types, fd.Type().ListType() != nil); ok {
						seeded, seededEst, resolvedStrategy = true, est, "FORWARD"
					}
				}

				var nestedFunc *dql.Function
				if nestedDenyAll {
					nestedFunc = &dql.Function{Name: "uid", UID: []uint64{0}}
				} else {
					nestedFunc = &dql.Function{Name: "type", Args: nestedFuncArgs}
				}

				if resolvedStrategy == "REVERSE" {
					// --- REVERSE LOOKUP ---
					// the related records are found from their own side, not from the parents':
					// a lookup inside is not seeded from them
					parentSeed := auth.filterSeed
					auth.filterSeed = nil
					fil, qs := buildFilter(fd.Type(), nestedFilter, auth, qn)
					auth.filterSeed = parentSeed
					varQry = append(varQry, qs...)

					// Parent matches if uid(qn) is non-empty (walked reverse from matching children)
					ands = append(ands, &dql.FilterTree{
						Op: "and",
						Child: []*dql.FilterTree{{
							Func: &dql.Function{
								Name: "uid",
								Args: []dql.Arg{{Value: qn}},
							},
						}},
					})

					var invPred string
					if inv := fd.Inverse(); inv != nil {
						invPred = inv.DgraphPredicate()
					} else {
						invPred = "~" + fd.DgraphPredicate()
					}

					nestedQry := &dql.GraphQuery{
						Attr:   "var",
						Func:   nestedFunc,
						Filter: fil,
						Children: []*dql.GraphQuery{{
							Attr: invPred,
							Var:  qn,
						}},
					}

					nestedQrys := []*dql.GraphQuery{nestedQry}
					if !auth.isWritingAuth {
						wr := &authRewriter{
							grants:              auth.grants,
							authVariables:       auth.authVariables,
							varGen:              auth.varGen,
							selector:            auth.selector,
							parentVarName:       qn + "Root",
							parentRelationVar:   "",
							parentRelationPred:  "",
							isWritingAuth:       auth.isWritingAuth,
							cascadeVarCache:     auth.cascadeVarCache,
							forceForward:        auth.forceForward,
							isSelective:         auth.isSelective,
							allowedTypesForEdge: auth.allowedTypesForEdge,
						}

						rbac := wr.evaluateStaticRules(fd.Type())
						exceptRules := fd.BypassAuthExcept()
						shouldBypass := fd.EvaluateBypassAuth(wr.authVariables)
						if shouldBypass && len(exceptRules) == 0 {
							rbac = schema.Positive
						}
						if shouldBypass && len(exceptRules) > 0 {
							rbac = schema.Uncertain
							originalSelector := wr.selector
							wr.selector = func(t schema.Type) *schema.RuleNode {
								return filteredRules(originalSelector(t), exceptRules)
							}
						}

						if rbac == schema.Uncertain {
							authQrys, nestedAuthVarSubst := wr.addAuthQueries(fd.Type(), nestedQrys, rbac)
							if len(nestedAuthVarSubst) > 0 {
								applyAuthVarSubst(fil, nestedAuthVarSubst)
							}
							authQrys = applySimilarToPreFilter(authQrys, qs)
							if len(authQrys) >= 3 {
								nestedQrys = make([]*dql.GraphQuery, 0, len(authQrys))
								nestedQrys = append(nestedQrys, authQrys[2])     // varQry first
								nestedQrys = append(nestedQrys, authQrys[1])     // rootQry second
								nestedQrys = append(nestedQrys, authQrys[3:]...) // authVars
								nestedQrys = append(nestedQrys, authQrys[0])     // consumer last
							} else {
								nestedQrys = authQrys
							}
						} else if rbac == schema.Negative {
							nestedQry.Attr = "var()"
							nestedQry.Var = qn
							nestedQry.Func = nil
							nestedQry.Filter = nil
							nestedQry.Children = nil
						} else {
							nestedQrys = applySimilarToPreFilter(nestedQrys, qs)
						}
					} else {
						nestedQrys = applySimilarToPreFilter(nestedQrys, qs)
					}

					varQry = append(varQry, nestedQrys...)
					continue
				} else {
					// --- FORWARD LOOKUP (uid_in) ---
					parentSeed := auth.filterSeed
					var seededTypes *dql.FilterTree
					if seeded {
						seedVar := qn + "Seed"
						varQry = append(varQry, &dql.GraphQuery{
							Attr:     "var",
							Func:     parentSeed.fn,
							Children: []*dql.GraphQuery{{Attr: fd.DgraphPredicate(), Var: seedVar}},
						})
						seededTypes = &dql.FilterTree{Op: "or"}
						for _, a := range nestedFunc.Args {
							seededTypes.Child = append(seededTypes.Child, &dql.FilterTree{
								Func: &dql.Function{Name: "type", Args: []dql.Arg{{Value: a.Value}}}})
						}
						if len(seededTypes.Child) == 1 {
							seededTypes = seededTypes.Child[0]
						}
						nestedFunc = &dql.Function{Name: "uid", Args: []dql.Arg{{Value: seedVar}}}
						auth.filterSeed = &seed{fn: nestedFunc, est: seededEst}
					} else {
						auth.filterSeed = nil
					}
					fil, qs := buildFilter(fd.Type(), nestedFilter, auth, qn)
					auth.filterSeed = parentSeed
					if seededTypes != nil {
						// the type the lookup stood for, now that it starts from the seed
						if fil == nil {
							fil = seededTypes
						} else {
							fil = &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{seededTypes, fil}}
						}
					}
					varQry = append(varQry, qs...)

					// Filter parent: uid_in(fd.DgraphPredicate(), uid(qn))
					ands = append(ands, &dql.FilterTree{
						Op: "and",
						Child: []*dql.FilterTree{{
							Func: &dql.Function{
								Name: "uid_in",
								Args: []dql.Arg{
									{Value: fd.DgraphPredicate()},
									{Value: "uid(" + qn + ")"},
								},
							},
						}},
					})

					nestedQry := &dql.GraphQuery{
						Attr:   "var",
						Var:    qn,
						Func:   nestedFunc,
						Filter: fil,
					}

					nestedQrys := []*dql.GraphQuery{nestedQry}
					if !auth.isWritingAuth {
						wr := &authRewriter{
							grants:              auth.grants,
							authVariables:       auth.authVariables,
							varGen:              auth.varGen,
							selector:            auth.selector,
							parentVarName:       qn + "Root",
							parentRelationVar:   "",
							parentRelationPred:  "",
							isWritingAuth:       auth.isWritingAuth,
							cascadeVarCache:     auth.cascadeVarCache,
							forceForward:        auth.forceForward,
							isSelective:         auth.isSelective,
							allowedTypesForEdge: auth.allowedTypesForEdge,
						}

						rbac := wr.evaluateStaticRules(fd.Type())
						exceptRules := fd.BypassAuthExcept()
						shouldBypass := fd.EvaluateBypassAuth(wr.authVariables)
						if shouldBypass && len(exceptRules) == 0 {
							rbac = schema.Positive
						}
						if shouldBypass && len(exceptRules) > 0 {
							rbac = schema.Uncertain
							originalSelector := wr.selector
							wr.selector = func(t schema.Type) *schema.RuleNode {
								return filteredRules(originalSelector(t), exceptRules)
							}
						}

						if rbac == schema.Uncertain {
							authQrys, nestedAuthVarSubst := wr.addAuthQueries(fd.Type(), nestedQrys, rbac)
							if len(nestedAuthVarSubst) > 0 {
								applyAuthVarSubst(fil, nestedAuthVarSubst)
							}
							authQrys = applySimilarToPreFilter(authQrys, qs)
							if len(authQrys) >= 3 {
								nestedQrys = make([]*dql.GraphQuery, 0, len(authQrys))
								nestedQrys = append(nestedQrys, authQrys[2])     // varQry first
								nestedQrys = append(nestedQrys, authQrys[1])     // rootQry second
								nestedQrys = append(nestedQrys, authQrys[3:]...) // authVars
								nestedQrys = append(nestedQrys, authQrys[0])     // consumer last
							} else {
								nestedQrys = authQrys
							}
						} else if rbac == schema.Negative {
							nestedQry.Attr = "var()"
							nestedQry.Var = qn
							nestedQry.Func = nil
							nestedQry.Filter = nil
							nestedQry.Children = nil
						} else {
							nestedQrys = applySimilarToPreFilter(nestedQrys, qs)
						}
					} else {
						nestedQrys = applySimilarToPreFilter(nestedQrys, qs)
					}

					if crossing {
						markTemplate(qs)
						markTemplate(nestedQrys)
					}
					varQry = append(varQry, nestedQrys...)
					continue
				}
			}

			//// It's a base case like:
			//// title: { anyofterms: "GraphQL" } ->  anyofterms(Post.title: "GraphQL")
			//// numLikes: { between : { min : 10,  max:100 }}
			switch dgFunc := filter[field].(type) {
			case map[string]interface{}:
				// title: { anyofterms: "GraphQL" } ->  anyofterms(Post.title, "GraphQL")
				// OR
				// numLikes: { le: 10 } -> le(Post.numLikes, 10)

				fn, val := first(dgFunc)
				if val == nil {
					// If it is `eq` filter for eg: {filter: { title: {eq: null }}} then
					// it will be interpreted as {filter: {not: {has: title}}}, rest of
					// the filters with null values will be ignored in query rewriting.
					if fn == "eq" {
						hasFilterMap := map[string]interface{}{"not": map[string]interface{}{"has": []interface{}{field}}}
						ft, qs := buildFilter(typ, hasFilterMap, auth, qn)
						ands = append(ands, ft)
						varQry = append(varQry, qs...)
					}
					continue
				}
				args := []dql.Arg{{Value: typ.DgraphPredicate(field)}}
				switch fn {
				// in takes List of Scalars as argument, for eg:
				// code : { in: ["abc", "def", "ghi"] } -> eq(State.code,"abc","def","ghi")
				case "in":
					// in: ["abc", "def"] -> eq(State.code, "abc", "def")
					//
					// DQL's eq() requires at least one value argument (in addition to the
					// predicate). An empty list — in: [] — would produce eq(pred) which Dgraph
					// rejects with "eq expects atleast 1 argument".
					//
					// Semantically, in: [] means "value must be a member of ∅", which is always
					// false.  We short-circuit to uid(0x0): UID 0 never exists in Dgraph, so
					// the filter matches nothing. This correctly produces deny-all behaviour for
					// both hardcoded in: [] and @authVariables substitutions that resolve to an
					// empty permissions array.
					vals := val.([]interface{})
					if len(vals) == 0 {
						ands = append(ands, &dql.FilterTree{
							Func: &dql.Function{
								Name: "uid",
								UID:  []uint64{0},
							},
						})
						continue
					}
					fn = "eq"

					for _, v := range vals {
						args = append(args, dql.Arg{Value: maybeQuoteArg(fn, v)})
					}
				case "between":
					// numLikes: { between : { min : 10,  max:100 }} should be rewritten into
					// 	between(numLikes,10,20). Order of arguments (min,max) is necessary or
					// it will return empty
					vals := val.(map[string]interface{})
					args = append(args, dql.Arg{Value: maybeQuoteArg(fn, vals["min"])},
						dql.Arg{Value: maybeQuoteArg(fn, vals["max"])})
				case "near":
					// For Geo type we have `near` filter which is written as follows:
					// { near: { distance: 33.33, coordinate: { latitude: 11.11, longitude: 22.22 } } }
					near := val.(map[string]interface{})
					coordinate := near["coordinate"].(map[string]interface{})
					var buf bytes.Buffer
					buildPoint(coordinate, &buf)
					args = append(args, dql.Arg{Value: buf.String()},
						dql.Arg{Value: fmt.Sprintf("%v", near["distance"])})
				case "within":
					// For Geo type we have `within` filter which is written as follows:
					// { within: { polygon: { coordinates: [ { points: [
					// { latitude: 11.11, longitude: 22.22}, { latitude: 15.15, longitude: 16.16} ,
					// { latitude: 20.20, longitude: 21.21} ]}] } } }
					within := val.(map[string]interface{})
					polygon := within["polygon"].(map[string]interface{})
					var buf bytes.Buffer
					buildPolygon(polygon, &buf)
					args = append(args, dql.Arg{Value: buf.String()})
				case "contains":
					// For Geo type we have `contains` filter which is either point or polygon and is written
					// as follows:
					// For point: { contains: { point: { latitude: 11.11, longitude: 22.22 }}}
					// For polygon: { contains: { polygon: { coordinates: [ { points: [
					// { latitude: 11.11, longitude: 22.22}, { latitude: 15.15, longitude: 16.16} ,
					// { latitude: 20.20, longitude: 21.21} ]}] } } }
					contains := val.(map[string]interface{})
					var buf bytes.Buffer
					if polygon, ok := contains["polygon"].(map[string]interface{}); ok {
						buildPolygon(polygon, &buf)
					} else if point, ok := contains["point"].(map[string]interface{}); ok {
						buildPoint(point, &buf)
					}
					args = append(args, dql.Arg{Value: buf.String()})
					// TODO: for both contains and intersects, we should use @oneOf in the inbuilt
					// schema. Once we have variable validation hook available in gqlparser, we can
					// do this. So, if either both the children are given or none of them is given,
					// we should get an error at parser level itself. Right now, if both "polygon"
					// and "point" are given, we only use polygon. If none of them are given,
					// an incorrect DQL query will be formed and will error out from Dgraph.
				case "intersects":
					// For Geo type we have `intersects` filter which is either multi-polygon or polygon and is written
					// as follows:
					// For polygon: { intersect: { polygon: { coordinates: [ { points: [
					// { latitude: 11.11, longitude: 22.22}, { latitude: 15.15, longitude: 16.16} ,
					// { latitude: 20.20, longitude: 21.21} ]}] } } }
					// For multi-polygon : { intersect: { multiPolygon: { polygons: [{ coordinates: [ { points: [
					// { latitude: 11.11, longitude: 22.22}, { latitude: 15.15, longitude: 16.16} ,
					// { latitude: 20.20, longitude: 21.21} ]}] }] } } }
					intersects := val.(map[string]interface{})
					var buf bytes.Buffer
					if polygon, ok := intersects["polygon"].(map[string]interface{}); ok {
						buildPolygon(polygon, &buf)
					} else if multiPolygon, ok := intersects["multiPolygon"].(map[string]interface{}); ok {
						buildMultiPolygon(multiPolygon, &buf)
					}
					args = append(args, dql.Arg{Value: buf.String()})
				default:
					args = append(args, dql.Arg{Value: maybeQuoteArg(fn, val)})
				}
				ands = append(ands, &dql.FilterTree{
					Func: &dql.Function{
						Name: fn,
						Args: args,
					},
				})
			case []interface{}:
				// has: [comments, text] -> has(comments) AND has(text)
				// ids: [ 0x123, 0x124]
				switch field {
				case "has":
					ands = append(ands, buildHasFilterList(typ, dgFunc)...)
				default:
					// If ids is an @external field then it gets rewritten just like `in` filter
					//  ids: [0x123, 0x124] -> eq(typeName.ids, "0x123", 0x124)
					if typ.Field(field).IsExternal() {
						fn := "eq"
						args := []dql.Arg{{Value: typ.DgraphPredicate(field)}}
						for _, v := range dgFunc {
							args = append(args, dql.Arg{Value: maybeQuoteArg(fn, v)})
						}
						ands = append(ands, &dql.FilterTree{
							Func: &dql.Function{
								Name: fn,
								Args: args,
							},
						})
					} else {
						// if it is not an @external field then it is rewritten as uid filter.
						// ids: [ 0x123, 0x124 ] -> uid(0x123, 0x124)
						ids := convertIDs(dgFunc)
						ands = append(ands, &dql.FilterTree{
							Func: &dql.Function{
								Name: "uid",
								UID:  ids,
							},
						})
					}
				}
			case interface{}:
				// isPublished: true -> eq(Post.isPublished, true)
				// OR an enum case
				// postType: Question -> eq(Post.postType, "Question")

				fn := "eq"
				ands = append(ands, &dql.FilterTree{
					Func: &dql.Function{
						Name: fn,
						Args: []dql.Arg{
							{Value: typ.DgraphPredicate(field)},
							{Value: fmt.Sprintf("%v", dgFunc)},
						},
					},
				})
			}
		}
	}

	var andFt *dql.FilterTree
	if len(ands) == 0 {
		return or, varQry
	} else if len(ands) == 1 {
		andFt = ands[0]
	} else if len(ands) > 1 {
		andFt = &dql.FilterTree{
			Op:    "and",
			Child: ands,
		}
	}

	if or == nil {
		return andFt, varQry
	}

	return &dql.FilterTree{
		Op:    "or",
		Child: []*dql.FilterTree{andFt, or},
	}, varQry
}

func buildHasFilterList(typ schema.Type, fieldsSlice []interface{}) []*dql.FilterTree {
	var ands []*dql.FilterTree
	fn := "has"
	for _, fieldName := range fieldsSlice {
		ands = append(ands, &dql.FilterTree{
			Func: &dql.Function{
				Name: fn,
				Args: []dql.Arg{
					{Value: typ.DgraphPredicate(fieldName.(string))},
				},
			},
		})
	}
	return ands
}

func buildPoint(point map[string]interface{}, buf *bytes.Buffer) {
	x.Check2(buf.WriteString(fmt.Sprintf("[%v,%v]", point[schema.Longitude],
		point[schema.Latitude])))
}

func buildPolygon(polygon map[string]interface{}, buf *bytes.Buffer) {
	coordinates, _ := polygon[schema.Coordinates].([]interface{})
	comma1 := ""

	x.Check2(buf.WriteString("["))
	for _, r := range coordinates {
		ring, _ := r.(map[string]interface{})
		points, _ := ring[schema.Points].([]interface{})
		comma2 := ""

		x.Check2(buf.WriteString(comma1))
		x.Check2(buf.WriteString("["))
		for _, p := range points {
			x.Check2(buf.WriteString(comma2))
			point, _ := p.(map[string]interface{})
			buildPoint(point, buf)
			comma2 = ","
		}
		x.Check2(buf.WriteString("]"))
		comma1 = ","
	}
	x.Check2(buf.WriteString("]"))
}

func buildMultiPolygon(multipolygon map[string]interface{}, buf *bytes.Buffer) {
	polygons, _ := multipolygon[schema.Polygons].([]interface{})
	comma := ""

	x.Check2(buf.WriteString("["))
	for _, p := range polygons {
		polygon, _ := p.(map[string]interface{})
		x.Check2(buf.WriteString(comma))
		buildPolygon(polygon, buf)
		comma = ","
	}
	x.Check2(buf.WriteString("]"))
}

// memberTypesFilter is the filter that holds a field of an interface type to the
// implementing types a memberTypes list names: type(A) OR type(B) ... An empty list
// matches nothing, as it does at a root.
func memberTypesFilter(names []interface{}) *dql.FilterTree {
	ft := &dql.FilterTree{Op: "or"}
	for _, n := range names {
		if s, ok := n.(string); ok && s != "" {
			ft.Child = append(ft.Child, &dql.FilterTree{Func: buildTypeFunc(s)})
		}
	}
	switch len(ft.Child) {
	case 0:
		return &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: []uint64{0}}}
	case 1:
		return ft.Child[0]
	}
	return ft
}

func buildUnionFilter(typ schema.Type,
	filter map[string]interface{},
	auth *authRewriter,
	queryName string) (*dql.FilterTree, []*dql.GraphQuery, bool) {

	var varQry []*dql.GraphQuery
	memberTypesList, ok := filter["memberTypes"].([]interface{})
	// if memberTypes was specified to be an empty list like: { memberTypes: [], ...},
	// then we don't need to include the field, on which the filter was specified, in the query.
	if ok && len(memberTypesList) == 0 {
		return nil, varQry, false
	}

	ft := &dql.FilterTree{
		Op: "or",
	}

	// now iterate over the filtered member types for this union and build FilterTree for them
	for _, memberType := range typ.UnionMembers(memberTypesList) {
		memberTypeFilter, _ := filter[schema.CamelCase(memberType.Name())+"Filter"].(map[string]interface{})
		var memberTypeFt *dql.FilterTree
		if len(memberTypeFilter) == 0 {
			// if the filter for a member type wasn't specified, was null, or was specified as {};
			// then we need to query all nodes of that member type for the field on which the filter
			// was specified.
			memberTypeFt = &dql.FilterTree{Func: buildTypeFunc(memberType.DgraphName())}
		} else {
			// else we need to query only the nodes which match the filter for that member type
			ft, qs := buildFilter(memberType, memberTypeFilter, auth, queryName)
			varQry = qs
			memberTypeFt = &dql.FilterTree{
				Op: "and",
				Child: []*dql.FilterTree{
					{Func: buildTypeFunc(memberType.DgraphName())},
					ft,
				},
			}
		}
		ft.Child = append(ft.Child, memberTypeFt)
	}

	// return true because we want to include the field with filter in query
	return ft, varQry, true
}

func maybeQuoteArg(fn string, arg interface{}) string {
	switch arg := arg.(type) {
	case string: // dateTime also parsed as string
		// A regexp argument is a /.../ literal, so it can't be %q-quoted like
		// other operators — it's written into the DQL query verbatim. Only pass
		// it through raw when it is a single, self-contained regexp literal;
		// otherwise fall through and quote it, which contains an injection
		// payload as an ordinary string arg. See isValidRegexArg
		// (GHSA-33p8-wc97-5qcj, CWE-943).
		if fn == "regexp" && isValidRegexArg(arg) {
			return arg
		}
		return fmt.Sprintf("%q", arg)
	case float64, float32:
		return fmt.Sprintf("\"%v\"", arg)
	default:
		return fmt.Sprintf("%v", arg)
	}
}

// isValidRegexArg reports whether s is a single, self-contained DQL regexp
// literal — a leading '/', a pattern terminated by the first following
// unescaped '/', and then only regexp flag characters ([a-zA-Z]). This mirrors
// dql.lexRegex, which decides how the value is tokenized once it reaches
// Dgraph: anything after the closing '/' that is not a flag would lex into
// additional DQL tokens.
//
// The GraphQL rewriter writes regexp arguments into the DQL query string
// verbatim. Without this check a crafted value such as `/x/) OR has(pred`
// closes the regexp() call and appends attacker-controlled DQL, letting an
// unauthenticated caller bypass the intended filter and read every node of the
// type (GHSA-33p8-wc97-5qcj, CWE-943). Callers quote the value when this
// returns false, containing it as an ordinary string argument.
func isValidRegexArg(s string) bool {
	if len(s) < 2 || s[0] != '/' {
		return false
	}
	// Find the closing '/', honoring backslash escapes, exactly as dql.lexRegex.
	closed := false
	i := 1
	for i < len(s) {
		switch s[i] {
		case '\\':
			i += 2 // skip the escaped character
			continue
		case '/':
			i++
			closed = true
		}
		if closed {
			break
		}
		i++
	}
	if !closed {
		return false // unclosed regexp
	}
	// Everything after the closing '/' must be a regexp flag; anything else
	// would tokenize into additional DQL.
	for ; i < len(s); i++ {
		if c := s[i]; !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// first returns the first element it finds in a map - we bump into lots of one-element
// maps like { "anyofterms": "GraphQL" }.  fst helps extract that single mapping.
func first(aMap map[string]interface{}) (string, interface{}) {
	for key, val := range aMap {
		return key, val
	}
	return "", nil
}

// appendSimilarToOptionArgs appends optional named parameters (ef, distance_threshold)
// expected by Dgraph's similar_to DQL parser, avoiding bare positional arguments.
func appendSimilarToOptionArgs(args []dql.Arg, filter map[string]interface{}) []dql.Arg {
	if ef, ok := filter["ef"]; ok && ef != nil {
		args = append(args, dql.Arg{Value: fmt.Sprintf("ef: %v", ef)})
	}
	if maxDistance, ok := filter["distance"]; ok && maxDistance != nil {
		args = append(args, dql.Arg{Value: fmt.Sprintf("distance_threshold: %v", maxDistance)})
	}
	return args
}

func buildSimilarToVectorFilter(
	typ schema.Type,
	field schema.FieldDefinition,
	filter map[string]interface{},
) (*dql.Function, []*dql.GraphQuery) {
	topK, ok := filter["topK"]
	if !ok {
		return nil, nil
	}
	vector := filter["vector"]

	vec, err := json.Marshal(vector)
	if err != nil {
		// should not happen with proper validation
		return nil, nil
	}

	args := appendSimilarToOptionArgs([]dql.Arg{
		{Value: field.DgraphPredicate()},
		{Value: fmt.Sprintf("%v", topK)},
		{Value: fmt.Sprintf("%q", string(vec))},
	}, filter)

	return &dql.Function{
		Name: "similar_to",
		Args: args,
	}, nil
}

func buildSimilarToTextFilter(
	typ schema.Type,
	field schema.FieldDefinition,
	filter map[string]interface{},
) (*dql.Function, []*dql.GraphQuery, error) {
	topK, ok := filter["topK"]
	if !ok {
		return nil, nil, errors.Errorf("topK not found in similarToText filter")
	}
	text, ok := filter["text"].(string)
	if !ok {
		return nil, nil, errors.Errorf("text not found in similarToText filter")
	}

	embedding, err := field.GenerateEmbedding(text)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to generate embedding for text filter")
	}

	vec, err := json.Marshal(embedding)
	if err != nil {
		// This is an internal error, should not happen.
		return nil, nil, errors.Wrapf(err, "failed to marshal generated embedding")
	}

	args := appendSimilarToOptionArgs([]dql.Arg{
		{Value: field.DgraphPredicate()},
		{Value: fmt.Sprintf("%v", topK)},
		{Value: fmt.Sprintf("%q", string(vec))},
	}, filter)

	return &dql.Function{
		Name: "similar_to",
		Args: args,
	}, nil, nil
}

func buildSimilarToIdFilter(
	typ schema.Type,
	field schema.FieldDefinition,
	filter map[string]interface{},
	auth *authRewriter,
	queryName string,
) (*dql.Function, []*dql.GraphQuery) {
	topK, ok := filter["topK"]
	if !ok {
		// validation should catch this.
		return nil, nil
	}

	vecVar := queryName + "_vec"

	var idFilters []*dql.FilterTree
	var idFunc *dql.Function

	for key, val := range filter {
		if key == "topK" {
			continue
		}

		idField := typ.Field(key)
		if idField == nil {
			continue
		}

		if idField.IsID() && !idField.IsExternal() {
			uid, err := strconv.ParseUint(val.(string), 0, 64)
			if err == nil {
				idFunc = &dql.Function{Name: "uid", UID: []uint64{uid}}
			}
		} else {
			idFilters = append(idFilters, &dql.FilterTree{
				Func: &dql.Function{
					Name: "eq",
					Args: []dql.Arg{
						{Value: typ.DgraphPredicate(key)},
						{Value: maybeQuoteArg("eq", val)},
					},
				},
			})
		}
	}

	var finalFilter *dql.FilterTree
	if len(idFilters) > 1 {
		finalFilter = &dql.FilterTree{Op: "and", Child: idFilters}
	} else if len(idFilters) == 1 {
		finalFilter = idFilters[0]
	}

	varQry := &dql.GraphQuery{
		Attr:   "var",
		Func:   idFunc,
		Filter: finalFilter,
		Children: []*dql.GraphQuery{{
			Attr: field.DgraphPredicate(),
			Var:  vecVar,
		}},
	}

	if idFunc == nil {
		varQry.Func = buildTypeFunc(typ.DgraphName())
	}

	similarToFunc := &dql.Function{
		Name: "similar_to",
		Args: appendSimilarToOptionArgs([]dql.Arg{
			{Value: field.DgraphPredicate()},
			{Value: fmt.Sprintf("%v", topK)},
			{Value: fmt.Sprintf("val(%s)", vecVar)},
		}, filter),
	}

	return similarToFunc, []*dql.GraphQuery{varQry}
}

// applyQueryPlanInversion traverses and optimizes a list of GraphQuery blocks.
// It executes a depth-first traversal of the DQL GraphQuery tree to find and
// rewrite inefficient root-level scans into highly selective UID lookups.
func applyQueryPlanInversion(queries []*dql.GraphQuery) {
	defines := make(map[string]*dql.GraphQuery)
	parentMap := make(map[*dql.GraphQuery]*dql.GraphQuery)
	buildDefineMap(queries, defines, parentMap, nil)

	for _, q := range queries {
		if q == nil {
			continue
		}
		optimizeBlockWithDefines(q, defines, parentMap)
		if len(q.Children) > 0 {
			applyQueryPlanInversionWithDefines(q.Children, defines, parentMap)
		}
	}
}

func applyQueryPlanInversionWithDefines(queries []*dql.GraphQuery, defines map[string]*dql.GraphQuery, parentMap map[*dql.GraphQuery]*dql.GraphQuery) {
	for _, q := range queries {
		if q == nil {
			continue
		}
		optimizeBlockWithDefines(q, defines, parentMap)
		if len(q.Children) > 0 {
			applyQueryPlanInversionWithDefines(q.Children, defines, parentMap)
		}
	}
}

func buildDefineMap(queries []*dql.GraphQuery, defines map[string]*dql.GraphQuery, parentMap map[*dql.GraphQuery]*dql.GraphQuery, parent *dql.GraphQuery) {
	for _, q := range queries {
		if q == nil {
			continue
		}
		if parent != nil {
			parentMap[q] = parent
		}
		if q.Var != "" {
			defines[q.Var] = q
		}
		for _, child := range q.Children {
			if child.Var != "" {
				defines[child.Var] = child
			}
		}
		buildDefineMap(q.Children, defines, parentMap, q)
	}
}

// getVariableHops recursively traces the dependency lineage of a DQL variable block back to its roots
// (e.g. literal UIDs, ID filters, or database-wide type scans). It computes a "hop-count" representational
// metric of the relationship distance, where smaller hop-counts indicate higher selectivity.
//
// Unselective class-wide scans (func: type(...)) are penalised with a heavy cost (+1000) to guarantee they are
// never chosen over direct relations. Cycles are gracefully detected and capped to avoid infinite recursion.
func getVariableHops(varName string, defines map[string]*dql.GraphQuery, parentMap map[*dql.GraphQuery]*dql.GraphQuery, visited map[string]bool) int {
	// Guard against infinite recursion in cyclic relationship dependencies.
	if visited[varName] {
		return 999
	}
	visited[varName] = true
	defer func() { visited[varName] = false }()

	gq, ok := defines[varName]
	if !ok {
		return 0
	}

	parent := parentMap[gq]
	if parent == nil {
		parent = gq
	}

	hops := 0
	// If this represents a relational hop (an edge predicate), increment the hop-count.
	if gq.Attr != "" && gq.Attr != "var" && gq.Attr != "uid" && !strings.HasPrefix(gq.Attr, "count(") {
		hops = 1
	}

	if parent.Func != nil {
		// Heavily penalise generic type/class scans to deprioritise them as inversion targets.
		if parent.Func.Name == "type" {
			return hops + 1000
		}
		// If the node is rooted on another variable, recursively trace its parent's hops.
		if parent.Func.Name == "uid" {
			if len(parent.Func.Args) == 1 {
				parentVar := parent.Func.Args[0].Value
				if parentVar != "" && !strings.HasPrefix(parentVar, "0x") {
					return hops + getVariableHops(parentVar, defines, parentMap, visited)
				}
			}
		}
	}
	return hops
}

func collectUidVars(filter *dql.FilterTree, vars *[]string) {
	if filter == nil {
		return
	}
	if filter.Func != nil && filter.Func.Name == "uid" && len(filter.Func.Args) == 1 {
		val := filter.Func.Args[0].Value
		if val != "" && !strings.HasPrefix(val, "0x") {
			*vars = append(*vars, val)
		}
	}
	for _, child := range filter.Child {
		collectUidVars(child, vars)
	}
}

func extractSpecificUidArg(filter *dql.FilterTree, targetVar string) (*dql.Arg, *dql.FilterTree) {
	if filter == nil {
		return nil, nil
	}

	if filter.Func != nil {
		if filter.Func.Name == "uid" && len(filter.Func.Args) == 1 {
			if filter.Func.Args[0].Value == targetVar {
				arg := filter.Func.Args[0]
				return &arg, nil
			}
		}
		return nil, filter
	}

	if filter.Op != "" && filter.Op != "and" {
		return nil, filter
	}

	var newChildren []*dql.FilterTree
	var extractedArg *dql.Arg

	for _, child := range filter.Child {
		if child == nil {
			continue
		}
		if extractedArg == nil {
			arg, updatedChild := extractSpecificUidArg(child, targetVar)
			if arg != nil {
				extractedArg = arg
				if updatedChild != nil {
					newChildren = append(newChildren, updatedChild)
				}
				continue
			}
		}
		newChildren = append(newChildren, child)
	}

	if extractedArg != nil {
		if len(newChildren) == 0 {
			return extractedArg, nil
		}
		if len(newChildren) == 1 {
			return extractedArg, newChildren[0]
		}
		filter.Child = newChildren
		return extractedArg, filter
	}

	return nil, filter
}

func optimizeBlock(q *dql.GraphQuery) {
	defines := make(map[string]*dql.GraphQuery)
	parentMap := make(map[*dql.GraphQuery]*dql.GraphQuery)
	optimizeBlockWithDefines(q, defines, parentMap)
}

func optimizeBlockWithDefines(q *dql.GraphQuery, defines map[string]*dql.GraphQuery, parentMap map[*dql.GraphQuery]*dql.GraphQuery) {
	// We optimize blocks that start with a root 'type(T)' function having at least 1 argument.
	if q.Func != nil && q.Func.Name == "type" && len(q.Func.Args) >= 1 {
		var typeNames []string
		for _, arg := range q.Func.Args {
			if arg.Value != "" {
				typeNames = append(typeNames, arg.Value)
			}
		}
		if len(typeNames) == 0 {
			return
		}

		// Collect all candidate variables from the filter tree
		var candidates []string
		collectUidVars(q.Filter, &candidates)

		var extractedArg *dql.Arg
		var extractedUID []uint64
		var updatedFilter *dql.FilterTree

		if len(candidates) > 0 {
			// Find the candidate with the minimum hops (highest selectivity)
			bestCandidate := candidates[0]
			minHops := getVariableHops(bestCandidate, defines, parentMap, make(map[string]bool))
			for _, candidate := range candidates[1:] {
				hops := getVariableHops(candidate, defines, parentMap, make(map[string]bool))
				if hops < minHops {
					minHops = hops
					bestCandidate = candidate
				}
			}

			// Extract the best candidate specifically!
			extractedArg, updatedFilter = extractSpecificUidArg(q.Filter, bestCandidate)
		}

		// Fallback to the original extractUidArg if we didn't find any variable candidate,
		// or if extraction failed, to handle literal hex UID lists.
		if extractedArg == nil && len(extractedUID) == 0 {
			extractedArg, extractedUID, updatedFilter = extractUidArg(q.Filter)
		}

		if extractedArg != nil || len(extractedUID) > 0 {
			// Invert the root function to use the extracted UID source.
			if extractedArg != nil {
				// Case A: The filter was a DQL variable reference, e.g., uid(Group_Auth12).
				q.Func = &dql.Function{
					Name: "uid",
					Args: []dql.Arg{*extractedArg},
				}
			} else {
				// Case B: The filter was a hardcoded list of hex UIDs, e.g., uid(0x26e943).
				q.Func = &dql.Function{
					Name: "uid",
					UID:  extractedUID,
				}
			}

			// Move the type constraint to the filter tree.
			var typeFilter *dql.FilterTree
			if len(typeNames) == 1 {
				typeFilter = &dql.FilterTree{
					Func: &dql.Function{
						Name: "type",
						Args: []dql.Arg{{Value: typeNames[0]}},
					},
				}
			} else {
				// Build an OR of type filters, e.g. type(Company) OR type(Contact)
				var children []*dql.FilterTree
				for _, tName := range typeNames {
					children = append(children, &dql.FilterTree{
						Func: &dql.Function{
							Name: "type",
							Args: []dql.Arg{{Value: tName}},
						},
					})
				}
				typeFilter = &dql.FilterTree{
					Op:    "or",
					Child: children,
				}
			}

			// Merge the updated filter (with the UID constraint removed) with our new type filter.
			if updatedFilter == nil {
				q.Filter = typeFilter
			} else {
				q.Filter = &dql.FilterTree{
					Op:    "and",
					Child: []*dql.FilterTree{updatedFilter, typeFilter},
				}
			}
		}
	}
}

// extractUidArg traverses a filter tree to find and extract a 'uid' constraint.
// It supports finding:
//  1. Variable-based UID constraints (len(Args) == 1), e.g. uid(Group_Auth1)
//  2. Literal-based UID constraints (len(UID) > 0), e.g. uid(0x26e943)
//
// If found, it returns the extracted constraint (arg or uint64 slice) and an
// updated filter tree with the extracted constraint removed.
func extractUidArg(filter *dql.FilterTree) (*dql.Arg, []uint64, *dql.FilterTree) {
	if filter == nil {
		return nil, nil, nil
	}

	// Base case: We encountered a leaf function block.
	if filter.Func != nil {
		if filter.Func.Name == "uid" {
			// Extract DQL variable references
			if len(filter.Func.Args) == 1 {
				arg := filter.Func.Args[0]
				return &arg, nil, nil
			}
			// Extract literal hex UID lists
			if len(filter.Func.UID) > 0 {
				return nil, filter.Func.UID, nil
			}
		}
		return nil, nil, filter
	}

	// We only recurse into 'and' operators (conjunctions).
	// We cannot pull a UID filter out of an 'or' operator, as doing so would
	// semantically restrict the other branches of the disjunction.
	if filter.Op != "" && filter.Op != "and" {
		return nil, nil, filter
	}

	var newChildren []*dql.FilterTree
	var extractedArg *dql.Arg
	var extractedUID []uint64

	for _, child := range filter.Child {
		if child == nil {
			continue
		}
		// Try to extract from the child if we haven't found a UID constraint yet.
		if extractedArg == nil && len(extractedUID) == 0 {
			arg, uid, updatedChild := extractUidArg(child)
			if arg != nil {
				extractedArg = arg
				if updatedChild != nil {
					newChildren = append(newChildren, updatedChild)
				}
				continue
			}
			if len(uid) > 0 {
				extractedUID = uid
				if updatedChild != nil {
					newChildren = append(newChildren, updatedChild)
				}
				continue
			}
		}
		newChildren = append(newChildren, child)
	}

	// Rebuild and return the updated filter tree.
	if extractedArg != nil || len(extractedUID) > 0 {
		if len(newChildren) == 0 {
			return extractedArg, extractedUID, nil
		}
		if len(newChildren) == 1 {
			return extractedArg, extractedUID, newChildren[0]
		}
		filter.Child = newChildren
		return extractedArg, extractedUID, filter
	}

	return nil, nil, filter
}

func isEqualFilterTree(a, b *dql.FilterTree) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Op != b.Op {
		return false
	}
	if (a.Func == nil) != (b.Func == nil) {
		return false
	}
	if a.Func != nil {
		if a.Func.Name != b.Func.Name {
			return false
		}
		if len(a.Func.UID) != len(b.Func.UID) {
			return false
		}
		for i := range a.Func.UID {
			if a.Func.UID[i] != b.Func.UID[i] {
				return false
			}
		}
		if len(a.Func.Args) != len(b.Func.Args) {
			return false
		}
		for i := range a.Func.Args {
			if a.Func.Args[i].Value != b.Func.Args[i].Value ||
				a.Func.Args[i].IsValueVar != b.Func.Args[i].IsValueVar ||
				a.Func.Args[i].IsDQLVar != b.Func.Args[i].IsDQLVar {
				return false
			}
		}
	}
	if len(a.Child) != len(b.Child) {
		return false
	}
	for i := range a.Child {
		if !isEqualFilterTree(a.Child[i], b.Child[i]) {
			return false
		}
	}
	return true
}

func deduplicateFilters(filts []*dql.FilterTree) []*dql.FilterTree {
	var unique []*dql.FilterTree
	for _, f := range filts {
		if f == nil {
			continue
		}
		found := false
		for _, u := range unique {
			if isEqualFilterTree(f, u) {
				found = true
				break
			}
		}
		if !found {
			unique = append(unique, f)
		}
	}
	return unique
}

// applySimilarToPreFilter ensures that @auth rules and hard (non-vector) filters are
// evaluated before vector search (similar_to), passing the resulting allowed UIDs into
// similar_to via `uids: uid(<allowedVar>)`.
func applySimilarToPreFilter(queries []*dql.GraphQuery, extraVarQrys []*dql.GraphQuery) []*dql.GraphQuery {
	if len(queries) == 0 || queries[0] == nil {
		return queries
	}

	similarVars := make(map[string]*dql.GraphQuery)
	var similarVarOrder []string
	collectSimilarToVars := func(qs []*dql.GraphQuery) {
		for _, q := range qs {
			if q == nil || q.Attr != "var" || q.Func == nil || q.Func.Name != "similar_to" {
				continue
			}
			if len(q.Children) != 1 || q.Children[0].Var == "" {
				continue
			}
			hasUidsOpt := false
			for _, arg := range q.Func.Args {
				if strings.HasPrefix(arg.Value, "uids:") {
					hasUidsOpt = true
					break
				}
			}
			if hasUidsOpt {
				continue
			}
			v := q.Children[0].Var
			if _, exists := similarVars[v]; !exists {
				similarVars[v] = q
				similarVarOrder = append(similarVarOrder, v)
			}
		}
	}
	collectSimilarToVars(queries[1:])
	collectSimilarToVars(extraVarQrys)
	if len(similarVars) == 0 {
		return queries
	}

	// Case 1: Dynamic @auth scaffolding is present:
	//   queries[0] has Func: uid(<rootVar>)
	//   rootQry    has Var: <rootVar>, Func: uid(<baseVar>), Filter: <authFilter>
	//   varQry     has Var: <baseVar>, Func: <type/rootFunc>, Filter: <userFilter>
	if queries[0].Func != nil && queries[0].Func.Name == "uid" && len(queries[0].Func.Args) == 1 {
		rootVarName := queries[0].Func.Args[0].Value
		var rootQry *dql.GraphQuery
		for _, q := range queries[1:] {
			if q != nil && q.Attr == "var" && q.Var == rootVarName &&
				q.Func != nil && q.Func.Name == "uid" && len(q.Func.Args) == 1 {
				rootQry = q
				break
			}
		}
		if rootQry != nil {
			baseVarName := rootQry.Func.Args[0].Value
			var varQry *dql.GraphQuery
			for _, q := range queries[1:] {
				if q != nil && q.Attr == "var" && q.Var == baseVarName {
					varQry = q
					break
				}
			}
			if varQry != nil {
				hardFilter, simFilter := splitSimilarToFilter(varQry.Filter, similarVars)
				if simFilter != nil {
					varQry.Filter = hardFilter
					// Split rootQry into:
					//   <rootVar>_PreVec as var(func: uid(<baseVar>)) @filter(<authFilter>)
					//   similar_to(..., uids: uid(<rootVar>_PreVec))
					//   <rootVar> as var(func: uid(<rootVar>_PreVec), first/offset/order...) @filter(<simFilter>)
					// Keeping <rootVar> post-vector ensures downstream consumers (queries[0],
					// selectionAuth child field auth, aggregateQuery, groupByQuery, nested edges)
					// only operate on the narrowed topK results rather than the entire workspace.
					preVecVar := rootQry.Var + "_PreVec"
					preVecQry := &dql.GraphQuery{
						Attr:   "var",
						Var:    preVecVar,
						Func:   rootQry.Func,
						Filter: rootQry.Filter,
					}
					rootQry.Func = &dql.Function{
						Name: "uid",
						Args: []dql.Arg{{Value: preVecVar}},
					}
					rootQry.Filter = simFilter
					for _, simVar := range similarVarOrder {
						if filterTreeReferencesVar(simFilter, simVar) {
							simQry := similarVars[simVar]
							simQry.Func.Args = append(simQry.Func.Args, dql.Arg{
								Value: "uids: uid(" + preVecVar + ")",
							})
						}
					}
					return append(queries, preVecQry)
				}
			}
		}
	}

	// Case 2: No dynamic @auth scaffolding (e.g. RBAC Positive or no @auth rules).
	// Only pre-filter if there is at least one hard filter alongside similar_to.
	hardFilter, simFilter := splitSimilarToFilter(queries[0].Filter, similarVars)
	if simFilter == nil || hardFilter == nil {
		return queries
	}

	var firstSimVar string
	for _, simVar := range similarVarOrder {
		if filterTreeReferencesVar(simFilter, simVar) {
			firstSimVar = simVar
			break
		}
	}
	if firstSimVar == "" {
		return queries
	}

	allowedVar := firstSimVar + "_allowed"
	allowedQry := &dql.GraphQuery{
		Attr:     "var",
		Func:     cloneFunction(queries[0].Func),
		Filter:   hardFilter,
		Children: []*dql.GraphQuery{{Attr: "uid", Var: allowedVar}},
	}
	queries[0].Func = &dql.Function{
		Name: "uid",
		Args: []dql.Arg{{Value: allowedVar}},
	}
	queries[0].Filter = simFilter
	for _, simVar := range similarVarOrder {
		if filterTreeReferencesVar(simFilter, simVar) {
			simQry := similarVars[simVar]
			simQry.Func.Args = append(simQry.Func.Args, dql.Arg{
				Value: "uids: uid(" + allowedVar + ")",
			})
		}
	}
	return append(queries, allowedQry)
}

func splitSimilarToFilter(ft *dql.FilterTree, similarVars map[string]*dql.GraphQuery) (*dql.FilterTree, *dql.FilterTree) {
	if ft == nil {
		return nil, nil
	}
	if ft.Func != nil && ft.Func.Name == "uid" && len(ft.Func.Args) == 1 {
		if _, ok := similarVars[ft.Func.Args[0].Value]; ok {
			return nil, ft
		}
		return ft, nil
	}
	if ft.Op == "and" {
		var hardChildren, simChildren []*dql.FilterTree
		for _, child := range ft.Child {
			h, s := splitSimilarToFilter(child, similarVars)
			if h != nil {
				hardChildren = append(hardChildren, h)
			}
			if s != nil {
				simChildren = append(simChildren, s)
			}
		}
		return joinAndFilterTrees(hardChildren), joinAndFilterTrees(simChildren)
	}
	for simVar := range similarVars {
		if filterTreeReferencesVar(ft, simVar) {
			return nil, ft
		}
	}
	return ft, nil
}

func joinAndFilterTrees(children []*dql.FilterTree) *dql.FilterTree {
	switch len(children) {
	case 0:
		return nil
	case 1:
		return children[0]
	default:
		return &dql.FilterTree{
			Op:    "and",
			Child: children,
		}
	}
}

func combineAndFilterTrees(a, b *dql.FilterTree) *dql.FilterTree {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &dql.FilterTree{
		Op:    "and",
		Child: []*dql.FilterTree{a, b},
	}
}
