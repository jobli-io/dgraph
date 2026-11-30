/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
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

	SetPageLimits(50, 300, "azp", []string{"system", ""})
	defer SetPageLimits(0, 0, "", nil)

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

	// a caller the deployment exempts is left alone
	exempt := rewrittenAsACaller(t, sch, `query { queryShelf { id more(first: 1000) { title } } }`, map[string]interface{}{"USER": "u1", "azp": "system"})
	require.NotContains(t, exempt, "first: 50", exempt)
	require.Contains(t, exempt, "first: 1000", exempt)
	// a caller with no such claim is not exempt, though "" is listed
	bare := rewrittenAsACaller(t, sch, `query { queryShelf { id } }`, map[string]interface{}{"USER": "u1"})
	require.Contains(t, bare, "first: 50", bare)
}
