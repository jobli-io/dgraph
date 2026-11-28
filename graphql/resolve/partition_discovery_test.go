/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

const discoverySchema = `
type Workspace @tenant(claim: "ws", name: "name", discovery: ["*"]) {
	name: String! @id
	members: [Member]
}
type Member {
	id: ID!
	userId: String @search(by: [hash]) @discovery(claim: "sub")
	email: String! @search(by: [hash]) @discovery(claim: "email")
}
type App @scope(plane: control) { slug: String! @id }
`

func discoveryQueries(t *testing.T, query string) []schema.Query {
	sch := test.LoadSchemaFromString(t, discoverySchema)
	op, err := sch.Operation(&schema.Request{Query: query})
	require.NoError(t, err)
	return op.Queries()
}

func TestACallerIsLookedForByTheClaimsItsTokenCarries(t *testing.T) {
	sch := test.LoadSchemaFromString(t, discoverySchema)

	q, key, ok := discoveryQuestion(sch, map[string]interface{}{"sub": "u1", "email": `a"b@x.test`, "ws": "*"})
	require.True(t, ok)
	require.Equal(t, `{ f0(func: eq(Member.email, "a\"b@x.test"), first: 1) { uid } f1(func: eq(Member.userId, "u1"), first: 1) { uid } }`, q)
	require.Equal(t, q, key, "what is kept is kept for these values and no other")

	q, _, ok = discoveryQuestion(sch, map[string]interface{}{"sub": "u1", "email": ""})
	require.True(t, ok)
	require.Equal(t, `{ f1(func: eq(Member.userId, "u1"), first: 1) { uid } }`, q, "a claim the token lacks is not asked about")

	_, _, ok = discoveryQuestion(sch, map[string]interface{}{"ws": "*", "sub": 7})
	require.False(t, ok, "a caller with none of the claims is in no tenant")
}

func TestAnswersFromSeveralNamespacesAreJoined(t *testing.T) {
	qs := discoveryQueries(t, `{
		queryWorkspace { name }
		one: getWorkspace(name: "b") { name }
		aggregateMember { count emailMin }
	}`)
	list, one, agg := qs[0], qs[1], qs[2]
	data := func(s string) *Resolved { return &Resolved{Data: []byte(s)} }

	got := joinAnswers(list, []*Resolved{data(`{"queryWorkspace":[]}`), data(`{"queryWorkspace":[{"name":"a"}]}`), nil,
		data(`{"queryWorkspace":[{"name":"b"},{"name":"c"}]}`)})
	require.JSONEq(t, `{"queryWorkspace":[{"name":"a"},{"name":"b"},{"name":"c"}]}`, string(got.Data))

	got = joinAnswers(list, []*Resolved{data(`{"queryWorkspace":[]}`)})
	require.JSONEq(t, `{"queryWorkspace":[]}`, string(got.Data), "nothing found is an empty list, not null")

	got = joinAnswers(one, []*Resolved{data(`{"one":null}`), data(`{"one":{"name":"b"}}`), data(`{"one":null}`)})
	require.JSONEq(t, `{"one":{"name":"b"}}`, string(got.Data))
	got = joinAnswers(one, []*Resolved{data(`{"one":null}`)})
	require.JSONEq(t, `{"one":null}`, string(got.Data))

	got = joinAnswers(agg, []*Resolved{data(`{"aggregateMember":{"count":2,"emailMin":"a"}}`),
		data(`{"aggregateMember":{"count":3,"emailMin":"b"}}`), data(`{"aggregateMember":null}`)})
	require.JSONEq(t, `{"aggregateMember":{"count":5,"emailMin":null}}`, string(got.Data),
		"counts are added; an aggregate that cannot be made from its parts is null")
}

func TestOnlyAReadOfATenantsRecordsIsRunAcrossTenants(t *testing.T) {
	// discovery is off in a test process: nothing is run across tenants
	for _, q := range discoveryQueries(t, `{ queryWorkspace { name } queryApp { slug } }`) {
		require.False(t, discovering(t.Context(), q))
	}
}
