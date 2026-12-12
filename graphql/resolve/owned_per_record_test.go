/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"strings"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/stretchr/testify/require"
)

const ownedPerRecordSchema = `
	type Doc {
		id: ID!
		title: String @search(by: [exact])
		history: [Change] @hasInverse(field: of) @default(update: {expr: "[{ \"what\": \"changed\" }]"})
		tags: [Tag] @hasInverse(field: on)
		keyed: [Keyed] @hasInverse(field: of)
	}
	type Change { id: ID! what: String of: Doc }
	type Tag { id: ID! name: String on: [Doc] }
	type Keyed { id: ID! key: String! @id of: Doc }`

// updatesOf rewrites one update as the resolver does: the records it names are read
// first, and their IDs are handed to the rewriter.
func updatesOf(t *testing.T, gql string, matched []string) *UpsertMutation {
	t.Helper()
	sch := test.LoadSchemaFromString(t, ownedPerRecordSchema)
	mut := softDeleteMutation(t, sch, gql)
	rw := NewUpdateRewriter()
	pre, _, err := rw.RewriteQueries(context.Background(), mut)
	require.NoError(t, err)
	require.Contains(t, dgraph.AsString(pre), "xx(func: type(Doc))", "the records named are not read before the update")
	rw.(interface{ SetMatched([]string) }).SetMatched(matched)
	upserts, err := rw.Rewrite(context.Background(), mut, map[string]string{})
	require.NoError(t, err)
	require.Len(t, upserts, 1)
	return upserts[0]
}

// An update of several records writes the record of the change once for each of them:
// each its own node, tied back to its own record, under that record's own condition.
func TestAnUpdateWritesAChangeForEachRecord(t *testing.T) {
	u := updatesOf(t, `mutation { updateDoc(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
		[]string{"0x1", "0x2", "0x3"})
	sets, _, conds := softMutations(t, u)
	require.Len(t, sets, 4, "the update's own set, and one for each record")
	require.NotContains(t, sets[0], "Doc.history", "the change is still written once for them all")
	require.Contains(t, sets[0], `"Doc.title":"b"`)
	require.Equal(t, "@if(gt(len(x), 0))", conds[0])
	q := dgraph.AsString(u.Query)
	for i, uid := range []string{"0x1", "0x2", "0x3"} {
		set := "x_r" + string(rune('0'+i))
		require.Contains(t, q, set+" as var(func: uid(x)) @filter(uid("+uid+"))", q)
		require.Contains(t, sets[i+1], `"uid":"uid(`+set+`)"`)
		require.Contains(t, sets[i+1], `"Change.of":{"uid":"uid(`+set+`)"}`)
		require.Contains(t, sets[i+1], `"Change.what":"changed"`)
		require.Equal(t, 1, strings.Count(sets[i+1], `"uid":"_:`), sets[i+1])
		require.Contains(t, sets[i+1], `_r`+string(rune('0'+i))+`"`)
		require.Equal(t, "@if(gt(len(x), 0) AND eq(len("+set+"), 1))", conds[i+1])
	}
	// the three are three nodes
	require.NotEqual(t, sets[1][strings.Index(sets[1], `"_:`):strings.Index(sets[1], `"_:`)+20],
		sets[2][strings.Index(sets[2], `"_:`):strings.Index(sets[2], `"_:`)+20])
}

// One record: as it always was, one set and no block of its own.
func TestAnUpdateOfOneRecordIsWrittenAsBefore(t *testing.T) {
	u := updatesOf(t, `mutation { updateDoc(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`, []string{"0x1"})
	sets, _, _ := softMutations(t, u)
	require.Len(t, sets, 1)
	require.Contains(t, sets[0], `"Doc.history":[{`)
	require.NotContains(t, dgraph.AsString(u.Query), "x_r")
}

// What is not of one record only stays one: a tag is on several records (its edge back
// is a list), and two records cannot have the same @id.
func TestWhatSeveralRecordsMayShareStaysOne(t *testing.T) {
	u := updatesOf(t, `mutation { updateDoc(input: {filter: {title: {eq: "a"}}, set: {tags: [{name: "t"}], keyed: [{key: "k"}]}}) { numUids } }`,
		[]string{"0x1", "0x2"})
	sets, _, _ := softMutations(t, u)
	require.Len(t, sets, 3, "the update's own set, and the change for each record")
	require.Contains(t, sets[0], `"Doc.tags":[{`)
	require.Contains(t, sets[0], `"Doc.keyed":[{`)
	require.NotContains(t, sets[1], "Doc.tags")
	require.NotContains(t, sets[1], "Doc.keyed")
	require.Contains(t, sets[1], "Doc.history")
}

// More records than are written for apiece: as before, and the update still runs.
func TestPastTheMostWrittenForApiece(t *testing.T) {
	many := make([]string, ownedPerRecordMax+1)
	for i := range many {
		many[i] = "0x" + strings.Repeat("f", 3) + string(rune('0'+i%10))
	}
	u := updatesOf(t, `mutation { updateDoc(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`, many)
	sets, _, _ := softMutations(t, u)
	require.Len(t, sets, 1)
	require.Contains(t, sets[0], `"Doc.history":[{`)
}

// The records of an update with no filter are read too, to be written for.
func TestTheRecordsOfAnUpdateOfEverythingAreRead(t *testing.T) {
	sch := test.LoadSchemaFromString(t, ownedPerRecordSchema)
	mut := softDeleteMutation(t, sch, `mutation { updateDoc(input: {filter: {}, set: {title: "b"}}) { numUids } }`)
	pre, _, err := NewUpdateRewriter().RewriteQueries(context.Background(), mut)
	require.NoError(t, err)
	require.Contains(t, dgraph.AsString(pre), "xx(func: type(Doc), first: 1001)")
}
