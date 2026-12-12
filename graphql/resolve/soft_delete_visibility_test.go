/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"strings"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/dgraph-io/dgraph/v25/testutil"
	"github.com/stretchr/testify/require"
)

// asSent compiles one query as a request would send it: the request's own word on
// flagged records is read first, the query is rewritten, and a test of the record alone
// is asked where the record is read.
func asSent(t *testing.T, ctx context.Context, sch schema.Schema, gql string, vars map[string]interface{}) string {
	t.Helper()
	op, err := sch.Operation(&schema.Request{Query: gql, Variables: vars})
	require.NoError(t, err)
	ctx = withIncludeFlagged(ctx, sch, op)
	dq, _, err := NewQueryRewriter().Rewrite(ctx, test.GetQuery(t, op))
	require.NoError(t, err)
	return dgraph.AsString(inlinePlainSelections(dq))
}

const hidden = `NOT (eq(Record.deleted, true))`

// hiddenOf is the test on a list of one type: of records of that type, and not flagged.
// A node left of a removed record has no type, and does not pass.
func hiddenOf(typ string) string { return "(type(" + typ + ") AND " + hidden + ")" }

// A type that declares a flag leaves its flagged records out of a query, with no rule
// written in the schema: at the top, on every list underneath, and in a count.
func TestFlaggedRecordsAreLeftOutOfAQuery(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	ctx := context.Background()

	got := asSent(t, ctx, sch, `query { queryCompany(first: 5, order: {asc: name}) { id hasJob { id hasApplication { id } } hasContact { id } } }`, nil)
	require.Equal(t, `query {
  queryCompany(func: type(Company), orderasc: Company.name, first: 5) @filter(`+hidden+`) {
    Company.id : uid
    Company.hasJob : Company.hasJob @filter(`+hiddenOf("Job")+`) {
      Job.id : uid
      Job.hasApplication : Job.hasApplication @filter(`+hiddenOf("Application")+`) {
        Application.id : uid
      }
    }
    Company.hasContact : Company.hasContact @filter(`+hiddenOf("Contact")+`) {
      Contact.id : uid
    }
  }
}`, got)

	// under a type that flags nothing, and through the interface
	got = asSent(t, ctx, sch, `query { queryFolder { hasCompany(first: 2) { id } } }`, nil)
	require.Contains(t, got, `Folder.hasCompany : Folder.hasCompany @filter(`+hiddenOf("Company")+`) (first: 2)`)
	got = asSent(t, ctx, sch, `query { queryDeletion { hasRecord { id } } }`, nil)
	require.Equal(t, 5, strings.Count(got, hidden), got)
	got = asSent(t, ctx, sch, `query { queryRecord { id } }`, nil)
	require.Equal(t, 5, strings.Count(got, hidden), got)

	// one record, a count, a count under a record
	for _, q := range []string{
		`query { getCompany(id: "0x1") { id } }`,
		`query { aggregateJob { count } }`,
		`query { queryCompany { hasJobAggregate { count } } }`,
	} {
		require.Contains(t, asSent(t, ctx, sch, q, nil), hidden, q)
	}

	// asking for the flagged ones by a filter finds none: the filter is ANDed with the test
	got = asSent(t, ctx, sch, `query { queryCompany(filter: {deleted: true}) { id } }`, nil)
	require.Contains(t, got, hidden)
	require.Contains(t, got, `eq(Record.deleted, true)`)
}

// The operation's own @includeDeleted shows them, and written with `enabled: false`
// leaves them out; a variable may carry it.
func TestIncludeDeletedOnTheOperation(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	ctx := context.Background()
	const q = `{ queryCompany(first: 5, order: {asc: name}) { id hasJob { id } } }`

	got := asSent(t, ctx, sch, `query @includeDeleted `+q, nil)
	require.NotContains(t, got, "deleted")
	require.Equal(t, `query {
  queryCompany(func: type(Company), orderasc: Company.name, first: 5) {
    Company.id : uid
    Company.hasJob : Company.hasJob {
      Job.id : uid
    }
  }
}`, got)

	require.NotContains(t, asSent(t, ctx, sch, `query @includeDeleted(enabled: true) `+q, nil), "deleted")
	require.Contains(t, asSent(t, ctx, sch, `query @includeDeleted(enabled: false) `+q, nil), hidden)
	require.NotContains(t, asSent(t, ctx, sch, `query($d: Boolean) @includeDeleted(enabled: $d) `+q,
		map[string]interface{}{"d": true}), "deleted")
	require.Contains(t, asSent(t, ctx, sch, `query($d: Boolean) @includeDeleted(enabled: $d) `+q,
		map[string]interface{}{"d": false}), hidden)
	// a variable left out, or null, says nothing: the choice is the token's
	for _, vars := range []map[string]interface{}{nil, {"d": nil}} {
		op, err := sch.Operation(&schema.Request{Query: `query($d: Boolean) @includeDeleted(enabled: $d) ` + q, Variables: vars})
		require.NoError(t, err)
		_, said := op.IncludeDeleted()
		require.False(t, said)
	}

	// a mutation carries it for what it answers with
	op, err := sch.Operation(&schema.Request{Query: `mutation @includeDeleted { trashCompany(filter: {id: ["0x1"]}) { numUids } }`})
	require.NoError(t, err)
	include, said := op.IncludeDeleted()
	require.True(t, include)
	require.True(t, said)
	op, err = sch.Operation(&schema.Request{Query: `mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`})
	require.NoError(t, err)
	_, said = op.IncludeDeleted()
	require.False(t, said)
}

// The order of the three: the flagged records are left out; a claim the schema names
// shows them; the operation's directive decides over the claim, either way. No token
// can say it under the engine's own name.
func TestIncludeDeletedByClaimThenByDirective(t *testing.T) {
	const withClaim = `
	interface Record @softDelete(flag: "deleted", includeClaim: "del") {
		id: ID!
		deleted: Boolean @search
	}
	type Company implements Record {
		name: String @search(by: [exact])
		hasJob: [Job]
	}
	type Job implements Record {
		title: String
	}
`
	withAuth, err := testutil.AppendAuthInfo([]byte(withClaim), "HS256", "", false)
	require.NoError(t, err)
	sch := test.LoadSchemaFromString(t, string(withAuth))
	parsed, err := authorization.Parse(string(withAuth))
	require.NoError(t, err)
	caller := func(vars map[string]interface{}) context.Context {
		meta := &testutil.AuthMeta{PublicKey: parsed.VerificationKey, Namespace: parsed.Namespace,
			Algo: parsed.Algo, ClosedByDefault: parsed.ClosedByDefault, AuthVars: vars}
		ctx, err := meta.AddClaimsToContext(context.Background())
		require.NoError(t, err)
		return ctx
	}
	const q = `{ queryCompany { id hasJob { id } } }`

	claims, hides := sch.SoftDeleteIncludeClaims()
	require.Equal(t, []string{"del"}, claims)
	require.True(t, hides)

	// no claim: left out
	require.Equal(t, 2, strings.Count(asSent(t, caller(map[string]interface{}{"sub": "a"}), sch, `query `+q, nil), hidden))
	// the claim, as a Boolean and as the word: shown
	require.NotContains(t, asSent(t, caller(map[string]interface{}{"del": true}), sch, `query `+q, nil), "deleted")
	require.NotContains(t, asSent(t, caller(map[string]interface{}{"del": "true"}), sch, `query `+q, nil), "deleted")
	require.Contains(t, asSent(t, caller(map[string]interface{}{"del": false}), sch, `query `+q, nil), hidden)
	// the directive over the claim, both ways
	require.Contains(t, asSent(t, caller(map[string]interface{}{"del": true}), sch, `query @includeDeleted(enabled: false) `+q, nil), hidden)
	require.NotContains(t, asSent(t, caller(map[string]interface{}{"del": false}), sch, `query @includeDeleted `+q, nil), "deleted")
	// a rule that reads the claim itself is given the directive's word
	op, err := sch.Operation(&schema.Request{Query: `query @includeDeleted(enabled: false) ` + q})
	require.NoError(t, err)
	cc, err := sch.Meta().AuthMeta().ExtractCustomClaims(withIncludeFlagged(caller(map[string]interface{}{"del": true}), sch, op))
	require.NoError(t, err)
	require.Equal(t, false, cc.AuthVariables["del"])
	op, err = sch.Operation(&schema.Request{Query: `query @includeDeleted ` + q})
	require.NoError(t, err)
	cc, err = sch.Meta().AuthMeta().ExtractCustomClaims(withIncludeFlagged(caller(map[string]interface{}{"sub": "a"}), sch, op))
	require.NoError(t, err)
	require.Equal(t, true, cc.AuthVariables["del"])
	// the engine's own name in a token says nothing
	require.Contains(t, asSent(t, caller(map[string]interface{}{schema.IncludeFlaggedVar: true}), sch, `query `+q, nil), hidden)
}

// An edge that bypasses the rules of the type it leads to shows its flagged records
// too, unless it excepts the type that declares the flag: what a rule written on that
// type gave before.
func TestBypassAuthAndFlaggedRecords(t *testing.T) {
	sch := test.LoadSchemaFromString(t, `
	interface Record @softDelete(flag: "deleted") {
		id: ID!
		deleted: Boolean @search
	}
	type Company implements Record {
		name: String
		madeBy: Person @bypassAuth
		hasJob: [Job] @bypassAuth(except: ["Record"])
		hasNote: [Note]
	}
	type Person implements Record { name: String }
	type Job implements Record { title: String }
	type Note implements Record { text: String }`)
	got := asSent(t, context.Background(), sch, `query { queryCompany { madeBy { id } hasJob { id } hasNote { id } } }`, nil)
	require.Contains(t, got, "Company.madeBy : Company.madeBy {", got)
	require.Contains(t, got, `Company.hasJob : Company.hasJob @filter(`+hiddenOf("Job")+`)`, got)
	require.Contains(t, got, `Company.hasNote : Company.hasNote @filter(`+hiddenOf("Note")+`)`, got)
}

// A type that declares the flag itself, with rules of its own: the test is ANDed with
// them, and a schema that flags nothing is left alone.
func TestFlagOnATypeWithItsOwnRules(t *testing.T) {
	withAuth, err := testutil.AppendAuthInfo([]byte(`
	type Doc @softDelete(flag: "gone") @auth(query: { rule: "query($sub: String!) { queryDoc(filter: { owner: { eq: $sub } }) { id } }" }) {
		id: ID!
		gone: Boolean @search
		owner: String @search(by: [exact])
	}
`), "HS256", "", false)
	require.NoError(t, err)
	sch := test.LoadSchemaFromString(t, string(withAuth))
	parsed, err := authorization.Parse(string(withAuth))
	require.NoError(t, err)
	meta := &testutil.AuthMeta{PublicKey: parsed.VerificationKey, Namespace: parsed.Namespace, Algo: parsed.Algo,
		AuthVars: map[string]interface{}{"sub": "a"}}
	ctx, err := meta.AddClaimsToContext(context.Background())
	require.NoError(t, err)
	got := asSent(t, ctx, sch, `query { queryDoc { id } }`, nil)
	require.Contains(t, got, `NOT (eq(Doc.gone, true))`, got)
	require.Contains(t, got, `eq(Doc.owner, "a")`, got)
	got = asSent(t, ctx, sch, `query @includeDeleted { queryDoc { id } }`, nil)
	require.NotContains(t, got, "Doc.gone", got)
	require.Contains(t, got, `eq(Doc.owner, "a")`, got)

	plain := test.LoadSchemaFromString(t, `type T { id: ID! deleted: Boolean @search }`)
	_, hides := plain.SoftDeleteIncludeClaims()
	require.False(t, hides)
	op, err := plain.Operation(&schema.Request{Query: `query @includeDeleted { queryT { id } }`})
	require.NoError(t, err)
	require.Equal(t, context.Background(), withIncludeFlagged(context.Background(), plain, op))
}
