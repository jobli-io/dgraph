/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/dgraph-io/dgraph/v25/x"
)

// A partition is built around one Org, which has a Trash; a Doc is one of the records
// it holds.
const tenantTrashSchema = `
	type Org @tenant(claim: "ws", name: "name") @softDelete(flag: "deleted") {
		id: ID!
		name: String! @id
		deleted: Boolean @search
		hasDoc: [Doc] @cascadeDelete
	}
	type Doc {
		id: ID!
		title: String
	}`

func tenantTrashOp(t *testing.T, sch schema.Schema, gql string) schema.Operation {
	t.Helper()
	op, err := sch.Operation(&schema.Request{Query: gql})
	require.NoError(t, err)
	return op
}

// A request let into a partition whose tenant is in the Trash reads the tenant and
// restores or removes it, and does nothing else.
func TestATenantInTheTrashIsClosed(t *testing.T) {
	sch := test.LoadSchemaFromString(t, tenantTrashSchema)
	closed := x.AttachTenantInTrash(context.Background(), true)

	for _, allowed := range []string{
		`query { queryOrg { id name } }`,
		`query { getOrg(name: "acme") { id } }`,
		`query { aggregateOrg { count } }`,
		`mutation { restoreOrg(filter: {name: {eq: "acme"}}) { numUids } }`,
		`mutation { deleteOrg(filter: {name: {eq: "acme"}}) { numUids } }`,
	} {
		require.NoError(t, checkTenantInTrash(closed, sch, tenantTrashOp(t, sch, allowed)), allowed)
	}
	for gql, named := range map[string]string{
		`query { queryDoc { id } }`:                                                                        "queryDoc",
		`query { queryOrg { id } queryDoc { id } }`:                                                        "queryDoc",
		`mutation { addDoc(input: [{title: "a"}]) { numUids } }`:                                           "addDoc",
		`mutation { updateOrg(input: {filter: {name: {eq: "acme"}}, set: {deleted: false}}) { numUids } }`: "updateOrg",
		`mutation { trashOrg(filter: {name: {eq: "acme"}}) { numUids } }`:                                  "trashOrg",
		`mutation { deleteDoc(filter: {id: ["0x1"]}) { numUids } }`:                                        "deleteDoc",
	} {
		err := checkTenantInTrash(closed, sch, tenantTrashOp(t, sch, gql))
		require.EqualError(t, err, named+" is refused: this Org is in the Trash. It can be read, restored with "+
			"restoreOrg, or removed for good with deleteOrg", gql)
	}

	// Only the tenant record's own values are read: a selection that goes on to what the
	// tenant holds would read the rest of the partition through it.
	for gql, at := range map[string]string{
		`query { queryOrg { id hasDoc { id title } } }`:                                           "queryOrg is refused at hasDoc",
		`query { getOrg(name: "acme") { ...O } } fragment O on Org { name hasDoc { title } }`:     "getOrg is refused at hasDoc",
		`query { queryOrg { id ... on Org { hasDoc { id } } } }`:                                  "queryOrg is refused at hasDoc",
		`mutation { restoreOrg(filter: {name: {eq: "acme"}}) { numUids org { hasDoc { id } } } }`: "restoreOrg is refused at org.hasDoc",
	} {
		err := checkTenantInTrash(closed, sch, tenantTrashOp(t, sch, gql))
		require.Error(t, err, gql)
		require.Contains(t, err.Error(), at+": this Org is in the Trash, and only its own values are read", gql)
	}
	// the record itself, in the answer of its restore, is read
	require.NoError(t, checkTenantInTrash(closed, sch, tenantTrashOp(t, sch,
		`mutation { restoreOrg(filter: {name: {eq: "acme"}}) { numUids org { id name deleted } } }`)))

	// a request in an open partition is held to none of it
	require.NoError(t, checkTenantInTrash(context.Background(), sch, tenantTrashOp(t, sch, `query { queryDoc { id } }`)))
	require.NoError(t, checkTenantInTrash(context.Background(), sch, tenantTrashOp(t, sch, `query { queryOrg { hasDoc { id } } }`)))
}

// In a partition, the delete of the tenant removes nothing: it is held to the delete
// rule and to the Trash, and then asks for the partition's removal. Outside a
// partition it is the type's own delete.
func TestTheDeleteOfATenantIsTheRemovalOfItsPartition(t *testing.T) {
	sch := test.LoadSchemaFromString(t, tenantTrashSchema)
	was := x.PartitionNamespacesEnabled()
	x.SetPartitionNamespaces(true)
	defer x.SetPartitionNamespaces(was)

	inPartition := x.AttachNamespace(context.Background(), 7)
	inRoot := x.AttachNamespace(context.Background(), x.RootNamespace)
	del := `mutation { deleteOrg(filter: {name: {eq: "acme"}}) { numUids msg } }`

	require.True(t, isTenantRemoval(inPartition, softDeleteMutation(t, sch, del)))
	require.False(t, isTenantRemoval(inRoot, softDeleteMutation(t, sch, del)))
	require.False(t, isTenantRemoval(inPartition,
		softDeleteMutation(t, sch, `mutation { deleteDoc(filter: {id: ["0x1"]}) { numUids } }`)))
	require.True(t, isTenantTrashVerb(inPartition,
		softDeleteMutation(t, sch, `mutation { trashOrg(filter: {name: {eq: "acme"}}) { numUids } }`)))
	require.True(t, isTenantTrashVerb(inPartition,
		softDeleteMutation(t, sch, `mutation { restoreOrg(filter: {name: {eq: "acme"}}) { numUids } }`)))
	// any update of the tenant record is watched: the flag is a field of it, and an update
	// that sets it closes the partition as the verb does
	require.True(t, isTenantTrashVerb(inPartition, softDeleteMutation(t, sch,
		`mutation { updateOrg(input: {filter: {name: {eq: "acme"}}, set: {deleted: true}}) { numUids } }`)))
	require.False(t, isTenantTrashVerb(inRoot, softDeleteMutation(t, sch,
		`mutation { updateOrg(input: {filter: {name: {eq: "acme"}}, set: {deleted: true}}) { numUids } }`)))
	require.False(t, isTenantTrashVerb(inPartition, softDeleteMutation(t, sch,
		`mutation { updateDoc(input: {filter: {id: ["0x1"]}, set: {title: "a"}}) { numUids } }`)))

	t.Run("a dry run records nothing", func(t *testing.T) {
		// the record is found and is in the Trash: all that is left is the write
		ex := &softFakeExecutor{answers: []string{`{"found": [{"uid": "0x1"}], "live": []}`}}
		mut := softDeleteMutation(t, sch, `mutation @dryRun { deleteOrg(filter: {name: {eq: "acme"}}) { numUids msg } }`)
		require.True(t, mut.IsDryRun())
		res, ok := (&tenantRemovalResolver{ex: ex}).Resolve(inPartition, mut)
		require.True(t, ok)
		require.Contains(t, string(res.Data), "Dry run: the removal of the Org would be requested")
		require.Len(t, ex.asked, 1)
		require.True(t, ex.asked[0].ReadOnly)
	})

	t.Run("a record the caller may not delete, or none: nothing is asked for", func(t *testing.T) {
		ex := &softFakeExecutor{answers: []string{`{}`}}
		res, ok := (&tenantRemovalResolver{ex: ex}).Resolve(inPartition, softDeleteMutation(t, sch, del))
		require.True(t, ok)
		require.JSONEq(t, `{"deleteOrg": {"numUids": 0, "msg": "No nodes were deleted"}}`, string(res.Data))
		require.Len(t, ex.asked, 1)
		require.Empty(t, ex.asked[0].Mutations)
		require.Contains(t, ex.asked[0].Query, "x as deleteOrg(func: type(Org)) @filter(eq(Org.name, \"acme\"))")
		require.Contains(t, ex.asked[0].Query, "live(func: uid(x)) @filter(NOT eq(Org.deleted, true))")
	})

	t.Run("a tenant that is not in the Trash is refused, and nothing is written", func(t *testing.T) {
		ex := &softFakeExecutor{answers: []string{`{"found": [{"uid": "0x9"}], "live": [{"uid": "0x9"}]}`}}
		res, ok := (&tenantRemovalResolver{ex: ex}).Resolve(inPartition, softDeleteMutation(t, sch, del))
		require.False(t, ok)
		require.Contains(t, schema.AsGQLErrors(res.Err)[0].Message,
			"Org 0x9 is not in the Trash, and can only be deleted for good from there: call trashOrg first")
		require.Len(t, ex.asked, 1)
	})
}
