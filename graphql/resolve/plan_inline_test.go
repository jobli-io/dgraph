/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"strings"
	"testing"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/dgraph-io/dgraph/v25/testutil"
	"github.com/stretchr/testify/require"
)

func compiledBlocks(t *testing.T, ctx context.Context, sch schema.Schema, gql string) []*dql.GraphQuery {
	t.Helper()
	op, err := sch.Operation(&schema.Request{Query: gql})
	require.NoError(t, err)
	dq, _, err := NewQueryRewriter().Rewrite(withIncludeFlagged(ctx, sch, op), test.GetQuery(t, op))
	require.NoError(t, err)
	return dq
}

// The query the rewriter gives is left as it was: what is sent is a new one, and with
// the folding off the same query is sent as before.
func TestFoldingLeavesTheRewrittenQueryAlone(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	dq := compiledBlocks(t, context.Background(), sch, `query { queryCompany(first: 5, order: {asc: name}) { id hasJob { id hasApplication { id } } } }`)
	before := dgraph.AsString(dq)
	require.Contains(t, before, "CompanyRoot as var")
	require.Contains(t, before, "@filter(uid(Job_1))")

	after := dgraph.AsString(inlinePlainSelections(dq))
	require.NotContains(t, after, " as ")
	require.Equal(t, before, dgraph.AsString(dq), "the rewritten query was changed")
	require.Equal(t, after, dgraph.AsString(inlinePlainSelections(dq)), "folding twice gives another query")

	inlinePlainOn = false
	defer func() { inlinePlainOn = true }()
	require.Equal(t, before, dgraph.AsString(inlinePlainSelections(dq)))
}

// A list whose type has a rule that walks the graph keeps its blocks, and so does the
// set they start from; the lists beside it that test the record alone are still folded.
func TestFoldingKeepsWhatARuleStillReads(t *testing.T) {
	withAuth, err := testutil.AppendAuthInfo([]byte(`
	interface Record @softDelete(flag: "deleted") {
		id: ID!
		deleted: Boolean @search
	}
	type Company implements Record {
		name: String
		hasJob: [Job]
		hasTask: [Task]
	}
	type Job implements Record { title: String }
	type Person { id: ID! userId: String @search(by: [exact]) }
	type Task implements Record @auth(query: { rule: "query($sub: String!) { queryTask { ownedBy(filter: { userId: { eq: $sub } }) { id } } }" }) {
		ownedBy: Person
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

	dq := compiledBlocks(t, ctx, sch, `query { queryCompany(first: 5) { id hasJob { id } hasTask { id } } }`)
	before := dgraph.AsString(dq)
	after := dgraph.AsString(inlinePlainSelections(dq))
	// the jobs are tested on their edge
	require.Contains(t, after, "Company.hasJob : Company.hasJob @filter((type(Job) AND NOT (eq(Record.deleted, true))))", after)
	require.NotContains(t, after, "Job_", after)
	// the tasks, and the set of companies their blocks start from, are as they were
	require.Contains(t, after, "CompanyRoot as var", after)
	require.Contains(t, after, "queryCompany(func: uid(CompanyRoot))", after)
	for _, line := range strings.Split(before, "\n") {
		// every line of the tasks' own blocks; the line that ANDs their rule with the
		// test is the same test, with its ANDs written as one
		if strings.Contains(line, "Task") && !strings.Contains(line, "Task_3 as var") {
			require.Contains(t, after, line)
		}
	}
	require.Contains(t, after, "Task_3 as var(func: uid(Task_4)) @filter((uid(Task_Auth5) AND type(Task) AND NOT (eq(Record.deleted, true))))", after)
}

// A list and its count joined into one query read the same set twice: the set stays,
// and the lists underneath are folded.
func TestFoldingAfterAListAndItsCountAreJoined(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	ctx := context.Background()
	lq := compiledBlocks(t, ctx, sch, `query { queryCompany(first: 5, order: {asc: name}) { id hasJob { id } } }`)
	cq := compiledBlocks(t, ctx, sch, `query { aggregateCompany { count } }`)
	joined, ok := joinListAndCount(lq, cq, false)
	require.True(t, ok, "the two were not joined: %s\n%s", dgraph.AsString(lq), dgraph.AsString(cq))
	after := dgraph.AsString(inlinePlainSelections(joined))
	require.Contains(t, after, "CompanyRootSet as var", after)
	require.Contains(t, after, "countVar as count(uid)", after)
	require.Contains(t, after, "Company.hasJob : Company.hasJob @filter((type(Job) AND NOT (eq(Record.deleted, true))))", after)
	require.NotContains(t, after, "Job_", after)
}

func TestMentionsCountsWholeNames(t *testing.T) {
	require.Equal(t, 2, mentions("Job_1 as var(func: uid(Job_10)) uid(Job_1) Job_12", "Job_1"))
	require.Equal(t, 0, mentions("xJob_1 Job_1x", "Job_1"))
	require.Equal(t, 1, mentions("Job_1", "Job_1"))
}

// What a test must not be for it to be asked on the edge: one that reads a variable or
// walks an edge is of a set worked out elsewhere.
func TestReadsOnlyTheRecord(t *testing.T) {
	fn := func(name string, args ...string) *dql.FilterTree {
		f := &dql.Function{Name: name}
		for _, a := range args {
			f.Args = append(f.Args, dql.Arg{Value: a})
		}
		return &dql.FilterTree{Func: f}
	}
	require.True(t, readsOnlyTheRecord(nil))
	require.True(t, readsOnlyTheRecord(notFlagged("T.deleted")))
	require.True(t, readsOnlyTheRecord(&dql.FilterTree{Op: "and", Child: []*dql.FilterTree{fn("type", "T"), notFlagged("T.deleted")}}))
	require.False(t, readsOnlyTheRecord(fn("uid", "T_1")))
	require.False(t, readsOnlyTheRecord(fn("uid_in", "T.owner", "uid(T_1)")))
	require.False(t, readsOnlyTheRecord(&dql.FilterTree{Op: "or", Child: []*dql.FilterTree{fn("type", "T"), fn("uid", "T_1")}}))
	require.False(t, readsOnlyTheRecord(fn("eq", "T.n", "val(x)")))
}
