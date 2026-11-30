/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/dgraph-io/dgraph/v25/x"
)

// A caller's own query, as Rewrite compiles it: the deployment's page sizes apply.
func rewrittenAsACaller(t *testing.T, sch schema.Schema, query string, claims map[string]interface{}) string {
	op, err := sch.Operation(&schema.Request{Query: query})
	require.NoError(t, err)
	q := op.Queries()[0]
	authRw := &authRewriter{
		authVariables:       claims,
		varGen:              NewVariableGenerator(),
		selector:            queryAuthSelector,
		parentVarName:       q.ConstructedFor().Name() + "Root",
		cascadeVarCache:     make(map[cascadeCacheKey]string),
		allowedTypesForEdge: make(map[string][]string),
		limitPages:          true,
	}
	authRw.hasAuthRules = hasAuthRules(q, authRw)
	return dgraph.AsString(rewriteAsQuery(q, authRw, q.Alias()))
}

func TestPageSizesOfADeployment(t *testing.T) {
	sch := test.LoadSchemaFromString(t, itemShelfSchema)
	caller := map[string]interface{}{"USER": "u1", "azp": "web"}

	// none set: a list that asks for no page is left whole
	whole := rewrittenAsACaller(t, sch, `query { queryShelf { id more { title } } }`, caller)
	require.NotContains(t, whole, "first:", whole)

	SetPageLimits(50, 300, "pdef", "pmax")
	defer SetPageLimits(0, 0, "", "")

	paged := rewrittenAsACaller(t, sch, `query { queryShelf { id more { title } } }`, caller)
	require.Contains(t, paged, "ShelfRoot as var(func: uid(Shelf_", paged)
	require.Regexp(t, `ShelfRoot as var\(func: uid\(Shelf_\d+\), first: 50\)`, paged, "the list at the top takes the default page")
	require.Regexp(t, `Shelf\.more : Shelf\.more[^\n]*\(first: 50\)`, paged, "and so does the list under a record")

	asked := rewrittenAsACaller(t, sch, `query { queryShelf(first: 10) { id more(first: 1000) { title } } }`, caller)
	require.Regexp(t, `ShelfRoot as var\(func: uid\(Shelf_\d+\), first: 10\)`, asked, "a page within the limit is as asked")
	require.Regexp(t, `Shelf\.more : Shelf\.more[^\n]*\(first: 300\)`, asked, "a page over the limit is cut to it")
	fromTheEnd := rewrittenAsACaller(t, sch, `query { queryShelf(first: -1000) { id } }`, caller)
	require.Regexp(t, `first: -300\)`, fromTheEnd, "from either end")

	// one record is not a list
	one := rewrittenAsACaller(t, sch, `query { getShelf(id: "0x1") { id } }`, caller)
	require.NotContains(t, one, "first:", one)

	// A caller's token can carry its own page sizes: the gateway sets them from the
	// caller's tier. They are used in place of the deployment's.
	tier := func(def, max interface{}) map[string]interface{} {
		c := map[string]interface{}{"USER": "u1", "azp": "web"}
		if def != nil {
			c["pdef"] = def
		}
		if max != nil {
			c["pmax"] = max
		}
		return c
	}
	larger := rewrittenAsACaller(t, sch, `query { queryShelf { id more(first: 5000) { title } } }`, tier(float64(100), float64(1000)))
	require.Regexp(t, `ShelfRoot as var\(func: uid\(Shelf_\d+\), first: 100\)`, larger)
	require.Regexp(t, `Shelf\.more : Shelf\.more[^\n]*\(first: 1000\)`, larger)

	// 0 is no limit: how a tier that is not to be limited (the deployment's own
	// services) is said, with no list of names in the engine
	unlimited := rewrittenAsACaller(t, sch, `query { queryShelf { id more(first: 5000) { title } } }`, tier(float64(0), float64(0)))
	require.NotRegexp(t, `first: 50\)`, unlimited)
	require.NotRegexp(t, `ShelfRoot as var\(func: uid\(Shelf_\d+\), first`, unlimited, "the list at the top is left whole")
	require.Contains(t, unlimited, "first: 5000", unlimited)

	// one of the two: the other is the deployment's
	onlyMax := rewrittenAsACaller(t, sch, `query { queryShelf { id more(first: 5000) { title } } }`, tier(nil, float64(0)))
	require.Regexp(t, `ShelfRoot as var\(func: uid\(Shelf_\d+\), first: 50\)`, onlyMax)
	require.Contains(t, onlyMax, "first: 5000", onlyMax)

	// a default above the largest is the largest
	capped := rewrittenAsACaller(t, sch, `query { queryShelf { id } }`, tier(float64(500), float64(20)))
	require.Regexp(t, `first: 20\)`, capped)

	// a claim that is not a whole number of 0 or more is not a page size
	for _, bad := range []interface{}{"1000", float64(-1), 2.5, true} {
		got := rewrittenAsACaller(t, sch, `query { queryShelf { id more(first: 5000) { title } } }`, tier(bad, bad))
		require.Regexp(t, `ShelfRoot as var\(func: uid\(Shelf_\d+\), first: 50\)`, got, "%v", bad)
		require.Regexp(t, `\(first: 300\)`, got, "%v", bad)
	}
}

// A request one of the deployment's services makes under its own identity is not
// paged, whoever's token it also carries: lambda reads lists to act on all of them.
func TestAServicesOwnRequestIsNotPaged(t *testing.T) {
	was := x.ServiceGroup()
	x.SetServiceGroup("services")
	defer x.SetServiceGroup(was)

	require.False(t, madeByAService(context.Background()))
	require.False(t, madeByAService(x.WithPrincipal(context.Background(), &x.Principal{Subject: "someone", Groups: []string{"recruiters"}})))
	require.True(t, madeByAService(x.WithPrincipal(context.Background(), &x.Principal{Subject: "svc-lambda", Groups: []string{"services"}})))
}
