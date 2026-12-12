/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/stretchr/testify/require"
)

// The deployment's limit on the records one mutation takes: every mutation of the upsert
// is conditional on it, and past it the caller is told how many it named.
func TestAMutationIsHeldToTheRecordLimit(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	SetMutationLimit(2)
	defer SetMutationLimit(0)
	ctx := context.Background()

	for _, gql := range []string{
		`mutation { updateCompany(input: {filter: {deleted: false}, set: {name: "b"}}) { numUids } }`,
		`mutation { trashCompany(filter: {}) { numUids } }`,
		`mutation { restoreContact(filter: {id: ["0x1", "0x2", "0x3"]}) { numUids } }`,
		`mutation { deleteContact(filter: {id: ["0x1", "0x2", "0x3"]}) { numUids } }`,
	} {
		_, mut, upsert := rewriteSoft(t, sch, gql)
		require.NotEmpty(t, upsert.Mutations, gql)
		for _, m := range upsert.Mutations {
			require.Contains(t, m.Cond, "le(len(x), 2)", gql)
		}
		within := softResult(t, `{"`+mut.Name()+`": [{"uid": "0x1"}, {"uid": "0x2"}]}`)
		require.NoError(t, checkRecordLimit(ctx, mut, within), gql)
		past := softResult(t, `{"`+mut.Name()+`": [{"uid": "0x1"}, {"uid": "0x2"}, {"uid": "0x3"}]}`)
		require.EqualError(t, checkRecordLimit(ctx, mut, past),
			mut.Name()+" names 3 records, and one call takes at most 2: narrow the filter, or send it in parts", gql)
	}

	// an add is counted by what it is given
	add := softDeleteMutation(t, sch, `mutation { addContact(input: [{name: "a"}, {name: "b"}, {name: "c"}]) { numUids } }`)
	require.EqualError(t, checkAddLimit(ctx, add),
		"addContact names 3 records, and one call takes at most 2: narrow the filter, or send it in parts")
	require.NoError(t, checkAddLimit(ctx, softDeleteMutation(t, sch,
		`mutation { addContact(input: [{name: "a"}, {name: "b"}]) { numUids } }`)))

	// a slice is no larger than the limit, and what the engine sends for one is cut to it
	slice := softDeleteMutation(t, sch, `mutation { restoreDeletion(filter: {id: ["0x70"]}, first: 3) { numUids remaining } }`)
	ex := &softFakeExecutor{}
	res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(ctx, slice)
	require.False(t, ok)
	require.Contains(t, res.Err.Error(), "restoreDeletion: first is at most 2")
	require.Empty(t, ex.asked)
	require.Equal(t, 2, batchWithin(ctx, softRestoreBatch))

	t.Run("with no limit set nothing is added", func(t *testing.T) {
		SetMutationLimit(0)
		defer SetMutationLimit(2)
		_, mut, upsert := rewriteSoft(t, sch, `mutation { trashCompany(filter: {}) { numUids } }`)
		for _, m := range upsert.Mutations {
			require.NotContains(t, m.Cond, "le(len(x)")
		}
		require.NoError(t, checkRecordLimit(ctx, mut,
			softResult(t, `{"trashCompany": [{"uid": "0x1"}, {"uid": "0x2"}, {"uid": "0x3"}]}`)))
		require.Equal(t, softRestoreBatch, batchWithin(ctx, softRestoreBatch))
	})
}
