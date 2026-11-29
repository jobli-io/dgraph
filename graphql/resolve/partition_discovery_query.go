/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/pkg/errors"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: answering a query the schema declares with @discovery
// (schema/discovery_query.go).
//
// The declared query is run with the caller's claims and the field's arguments as
// its variables, in each namespace the caller is found in, and the lists it returns
// are joined. It is run as a rule is run: the rules of the types it reads are not
// applied, because the query is itself what the schema's author allows, and the
// schema load has checked that it returns nothing of a tenant the caller is not in.
// What comes back is cut to the fields the caller selected of the declared answer.
//
// Where the caller is found does not depend on the tenant the request names: the
// answer is the same from inside a tenant as from outside any. Where every tenant
// shares one namespace, that namespace is the one place.

type declaredReadKey struct{}

// declaredRead reports whether the query being rewritten is one the schema declares
// with @discovery.
func declaredRead(ctx context.Context) bool {
	on, _ := ctx.Value(declaredReadKey{}).(bool)
	return on
}

type declaredDiscoveryResolver struct {
	inner QueryResolver
}

func (dr *declaredDiscoveryResolver) Resolve(ctx context.Context, q schema.Query) *Resolved {
	sch := q.Operation().Schema()
	dq := sch.DiscoveryQuery(q.Name())
	if dq == nil {
		return EmptyResult(q, errors.Errorf("%s is not a discovery query of the loaded schema", q.Name()))
	}
	claims, err := q.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return EmptyResult(q, err)
	}
	empty := func() *Resolved {
		name, _ := json.Marshal(q.ResponseName())
		return &Resolved{Field: q, Data: append(append(append([]byte("{"), name...), ':'), []byte("[]}")...)}
	}

	vars := make(map[string]interface{}, len(dq.Args)+len(dq.Claims))
	for _, name := range dq.Args {
		vars[name] = q.ArgValue(name)
	}
	for _, name := range dq.Claims {
		v, ok := claims.AuthVariables[name]
		if !ok || v == nil || v == "" {
			// a caller without the claim the query is about is nobody to it
			return empty()
		}
		vars[name] = v
	}
	op, err := sch.Operation(&schema.Request{Query: dq.Text, Variables: vars})
	if err != nil {
		return EmptyResult(q, schema.GQLWrapf(err, "the query declared for %s could not be prepared", q.Name()))
	}
	declared := op.Queries()[0]

	ns, err := x.ExtractNamespace(ctx)
	if err != nil {
		return EmptyResult(q, err)
	}
	places := []uint64{ns}
	if x.PartitionNamespacesEnabled() {
		found, err := discoveryPlaces(ctx, sch, claims.AuthVariables)
		if err != nil {
			return EmptyResult(q, schema.GQLWrapf(err, "could not find the tenants the caller is in"))
		}
		places = append([]uint64{x.RootNamespace}, found...)
	}
	answers := make([]*Resolved, len(places))
	var wg sync.WaitGroup
	for i, at := range places {
		wg.Add(1)
		go func(i int, at uint64) {
			defer wg.Done()
			in := context.WithValue(x.AttachNamespace(x.AttachDiscovery(ctx, false), at), declaredReadKey{}, true)
			answers[i] = dr.inner.Resolve(in, declared)
		}(i, at)
	}
	wg.Wait()

	joined := joinAnswers(declared, answers)
	out := &Resolved{Field: q, Err: joined.Err, Extensions: joined.Extensions}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(joined.Data, &got); err != nil {
		out.Err = schema.AppendGQLErrs(out.Err, schema.GQLWrapf(err, "could not read the answer of %s", q.Name()))
		return out
	}
	var rows interface{}
	if err := json.Unmarshal(got[declared.ResponseName()], &rows); err != nil {
		out.Err = schema.AppendGQLErrs(out.Err, schema.GQLWrapf(err, "could not read the answer of %s", q.Name()))
		return out
	}
	shaped, err := json.Marshal(selectedFields{{q.ResponseName(), takeSelected(rows, q.SelectionSet(), dq.Returns)}})
	if err != nil {
		out.Err = schema.AppendGQLErrs(out.Err, err)
		return out
	}
	out.Data = shaped
	return out
}

// takeSelected cuts a value the declared query produced to the fields the caller
// selected of the declared answer, under the names the caller gave them.
func takeSelected(v interface{}, selected []schema.Field, typeName string) interface{} {
	switch val := v.(type) {
	case []interface{}:
		out := make([]interface{}, len(val))
		for i, item := range val {
			out[i] = takeSelected(item, selected, typeName)
		}
		return out
	case map[string]interface{}:
		out := make(selectedFields, 0, len(selected))
		for _, f := range selected {
			if f.Name() == schema.Typename {
				out = append(out, selectedField{f.ResponseName(), typeName})
				continue
			}
			under := ""
			if t := f.Type(); t != nil {
				under = t.Name()
			}
			out = append(out, selectedField{f.ResponseName(), takeSelected(val[f.Name()], f.SelectionSet(), under)})
		}
		return out
	default:
		return v
	}
}

// selectedFields is an object written with its fields in the order they were selected.
type selectedFields []selectedField

type selectedField struct {
	name  string
	value interface{}
}

func (s selectedFields) MarshalJSON() ([]byte, error) {
	out := []byte{'{'}
	for i, f := range s {
		name, err := json.Marshal(f.name)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(f.value)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = append(append(append(out, name...), ':'), value...)
	}
	return append(out, '}'), nil
}

// undeclaredDiscovery refuses a read of a tenant's records by a request that names
// no tenant, where only the declared queries may reach the tenants.
func undeclaredDiscovery(ctx context.Context, q schema.Query) error {
	if !discoveryConf.declaredOnly || !x.PartitionNamespacesEnabled() || !x.InDiscovery(ctx) {
		return nil
	}
	switch q.QueryType() {
	case schema.GetQuery, schema.FilterQuery, schema.AggregateQuery, schema.GroupByQuery,
		schema.SimilarByIdQuery, schema.SimilarByEmbeddingQuery:
	default:
		return nil
	}
	typ := q.ConstructedFor()
	if typ == nil || typ.Plane() == schema.PlaneControl {
		return nil
	}
	return errors.Errorf("%s reads the records of a workspace, and this request names none: name a workspace, "+
		"or use one of the queries declared for a caller with none", q.Name())
}
