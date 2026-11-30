/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/dgraph-io/dgraph/v25/x"
)

const discoverySchema = `
type Workspace @tenant(claim: "ws", name: "name", discovery: ["*"]) {
	name: String! @id
	members: [Member]
}
type Member {
	id: ID!
	userId: String @search(by: [hash]) @foundBy(claim: "sub")
	email: String! @search(by: [hash]) @foundBy(claim: "email")
}
type App @scope(plane: control) { slug: String! @id }
type DiscoveredWorkspace @remote { name: String! members: [DiscoveredMember] }
type DiscoveredMember @remote { id: ID! email: String }
type Query {
	discoverWorkspaces: [DiscoveredWorkspace] @discovery(query: "query ($email: String!) { queryWorkspace @cascade { name members(filter: { email: { eq: $email } }) { id email } } }")
}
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

func TestADeclaredAnswerIsCutToWhatTheCallerSelected(t *testing.T) {
	q := discoveryQueries(t, `{ mine: discoverWorkspaces { __typename who: members { email } name } }`)[0]
	require.Equal(t, schema.DeclaredDiscoveryQuery, q.QueryType())
	require.False(t, discovering(t.Context(), q), "a declared query is not run the open way")
	require.NoError(t, undeclaredDiscovery(t.Context(), q))

	var rows interface{}
	require.NoError(t, json.Unmarshal([]byte(`[
		{"name":"acme","members":[{"id":"0x1","email":"a@x.test"}],"extra":"not declared"},
		{"name":"globex","members":[]}]`), &rows))
	got, err := json.Marshal(takeSelected(rows, q.SelectionSet(), "DiscoveredWorkspace"))
	require.NoError(t, err)
	// the caller's fields, under the caller's names, in the caller's order; nothing else
	require.Equal(t, `[{"__typename":"DiscoveredWorkspace","who":[{"email":"a@x.test"}],"name":"acme"},`+
		`{"__typename":"DiscoveredWorkspace","who":[],"name":"globex"}]`, string(got))
}

func TestADeclaredQuerysErrorsAreThoseOfWhatTheCallerSelected(t *testing.T) {
	q := discoveryQueries(t, `{ mine: discoverWorkspaces { who: members { email } name } }`)[0]
	var rows interface{}
	require.NoError(t, json.Unmarshal([]byte(`[
		{"name":"acme","title":null,"members":[]},
		{"name":"globex","members":[{"id":null,"email":null}]},
		null]`), &rows))

	require.NoError(t, errorsOfSelected(nil, q, rows))
	got := errorsOfSelected(x.GqlErrorList{
		// a field the caller selected, under another name
		{Message: "bad email", Path: []interface{}{"queryWorkspace", 1, "members", 0, "email"},
			Locations: []x.Location{{Line: 4, Column: 9}}},
		// fields the declared query reads and this caller did not select, in records
		// that are in the answer
		{Message: "bad id", Path: []interface{}{"queryWorkspace", 1, "members", 0, "id"}},
		{Message: "bad title", Path: []interface{}{"queryWorkspace", 0, "title"}},
		// the same, where the fault took the record with it: the caller has a hole to explain
		{Message: "title is required", Path: []interface{}{"queryWorkspace", 2, "title"}},
		// not about a field: always the caller's to know
		{Message: "the namespace could not be read"},
	}, q, rows)
	list := schema.AsGQLErrors(got)
	require.Len(t, list, 3)
	require.Equal(t, "bad email", list[0].Message)
	require.Equal(t, []interface{}{"mine", 1, "who", 0, "email"}, list[0].Path)
	require.Empty(t, list[0].Locations)
	require.Equal(t, "title is required", list[1].Message)
	require.Equal(t, []interface{}{"mine", 2}, list[1].Path)
	require.Equal(t, "the namespace could not be read", list[2].Message)

	// nothing left to report is no error at all
	require.NoError(t, errorsOfSelected(x.GqlErrorList{
		{Message: "bad title", Path: []interface{}{"queryWorkspace", 0, "title"}}}, q, rows))
}

func TestAQueryResolvedInSeveralNamespacesIsCopiedForEach(t *testing.T) {
	// The rewriter takes what it uses out of a query's filter, and a query keeps its
	// arguments once it has worked them out. Resolved as it is in a second namespace,
	// a query has lost its IDs; resolved in two at once, the two writers meet in one map
	// (the alpha stopped with "concurrent map writes"). Each namespace gets a copy.
	sch := test.LoadSchemaFromString(t, discoverySchema)
	for name, req := range map[string]*schema.Request{
		"no variables": {Query: `{ queryMember(filter: { id: ["0x1"], email: { eq: "a@x.test" } }) { email } }`},
		"variables": {Query: `query($f: MemberFilter) { queryMember(filter: $f) { email } }`,
			Variables: map[string]interface{}{"f": map[string]interface{}{"id": []interface{}{"0x1"}}}},
	} {
		op, err := sch.Operation(req)
		require.NoError(t, err, name)
		q := op.Queries()[0]

		first := schema.AsUnresolved(q)
		filter := first.ArgValue("filter").(map[string]interface{})
		require.Contains(t, filter, "id", name)
		delete(filter, "id") // what resolving does

		second := schema.AsUnresolved(q)
		again := second.ArgValue("filter").(map[string]interface{})
		require.Contains(t, again, "id", "%s: the next namespace is asked for the same records", name)
		require.NotContains(t, first.ArgValue("filter"), "id", "%s: a copy keeps what was done to it", name)

		done := make(chan struct{})
		for i := 0; i < 8; i++ {
			go func() {
				own := schema.AsUnresolved(q)
				delete(own.ArgValue("filter").(map[string]interface{}), "id")
				done <- struct{}{}
			}()
		}
		for i := 0; i < 8; i++ {
			<-done
		}
	}
}
