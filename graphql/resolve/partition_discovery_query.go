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

	"github.com/dgraph-io/dgraph/v25/edgraph"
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
// A query declared with `everywhere` is not run where its caller is found but in every
// tenant, and only for a caller whose token carries the claim its declaration names
// with one of the values it lists: a job of the deployment's own that goes over all of
// them. Anyone else is answered with nothing.
//
// A query declared with `only` is run where its caller is found, and only for a caller
// whose token carries the claim its declaration names with one of the values it lists
// (an application asking as itself, say, and not a person signed in through it).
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

	if dq.RunsEverywhere() && !dq.Admits(claims.AuthVariables) {
		// a query for the deployment's own clients, and this caller is not one of them
		return empty()
	}
	if dq.Refuses(claims.AuthVariables) {
		// a query for some of the callers found in a tenant, and this one is another
		return empty()
	}

	ns, err := x.ExtractNamespace(ctx)
	if err != nil {
		return EmptyResult(q, err)
	}
	places := []uint64{ns}
	switch {
	case !x.PartitionNamespacesEnabled():
		// every tenant shares the one namespace
	case dq.RunsEverywhere():
		entries, err := edgraph.RegisteredNamespaces(ctx)
		if err != nil {
			return EmptyResult(q, schema.GQLWrapf(err, "could not list the tenants"))
		}
		places = []uint64{x.RootNamespace}
		for _, e := range entries {
			// not one whose removal was asked for: it is closed to every tenant's token
			if e.Removal != nil {
				continue
			}
			places = append(places, e.Id)
		}
	default:
		found, err := discoveryPlaces(ctx, sch, claims.AuthVariables)
		if err != nil {
			return EmptyResult(q, schema.GQLWrapf(err, "could not find the tenants the caller is in"))
		}
		places = append([]uint64{x.RootNamespace}, found...)
	}
	answers := make([]*Resolved, len(places))
	var wg sync.WaitGroup
	// a query run in every tenant has as many places as there are tenants: a few at a time
	slots := make(chan struct{}, 32)
	for i, at := range places {
		wg.Add(1)
		slots <- struct{}{}
		go func(i int, at uint64) {
			defer func() { <-slots; wg.Done() }()
			// a panic here is outside the request's own handler: it is this place's
			// error, not the process's
			defer func() {
				if r := recover(); r != nil {
					answers[i] = EmptyResult(declared, errors.Errorf("resolving %s in namespace %d: %v", q.Name(), at, r))
				}
			}()
			in := context.WithValue(x.AttachNamespace(x.AttachDiscovery(ctx, false), at), declaredReadKey{}, true)
			// each place its own copy: resolving writes into the query's arguments
			answers[i] = dr.inner.Resolve(in, schema.AsUnresolved(declared))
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
	out.Err = errorsOfSelected(joined.Err, q, rows)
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

// errorsOfSelected keeps, of the errors the declared query met, those about what the
// caller selected, and says where they are in the caller's own terms. rows is what the
// declared query answered.
//
// The declared query reads every field of the declared answer, whatever the caller
// selected of it. A value it could not read in a field the caller did not ask for
// (one record's status that the schema's enum no longer has, say) is nothing to this
// caller: reported, it would fail a request whose own answer is whole. It is dropped
// only where the record that holds the field is in the answer: if the fault took the
// record with it, the caller is told, at the place the record would have been. An
// error with no path is always kept.
func errorsOfSelected(err error, q schema.Query, rows interface{}) error {
	if err == nil {
		return nil
	}
	var kept x.GqlErrorList
	for _, e := range schema.AsGQLErrors(err) {
		if e == nil {
			continue
		}
		if len(e.Path) == 0 {
			kept = append(kept, e)
			continue
		}
		// the first step is the declared query's own name: the caller's field stands for it
		path, selected, at, drop := []interface{}{q.ResponseName()}, q.SelectionSet(), rows, false
		for _, step := range e.Path[1:] {
			name, isField := step.(string)
			if !isField {
				path = append(path, step) // a place in a list
				at = elementAt(at, step)
				continue
			}
			var field schema.Field
			for _, f := range selected {
				if f.Name() == name {
					field = f
					break
				}
			}
			if field == nil {
				// not selected: nothing to the caller, unless the record went with it
				drop = at != nil
				break
			}
			path, selected = append(path, field.ResponseName()), field.SelectionSet()
			if obj, ok := at.(map[string]interface{}); ok {
				at = obj[name]
			} else {
				at = nil
			}
		}
		if drop {
			continue
		}
		mine := *e
		mine.Path = path
		// a place in the declared query's text is no place in the caller's request
		mine.Locations = nil
		kept = append(kept, &mine)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// elementAt returns the element of a list at the place an error's path names, or nil.
func elementAt(v interface{}, step interface{}) interface{} {
	list, ok := v.([]interface{})
	if !ok {
		return nil
	}
	i := -1
	switch n := step.(type) {
	case int:
		i = n
	case int64:
		i = int(n)
	case float64:
		i = int(n)
	}
	if i < 0 || i >= len(list) {
		return nil
	}
	return list[i]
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
