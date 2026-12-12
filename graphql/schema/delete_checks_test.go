/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/x"
)

func requiredReferences(t *testing.T, text string) []string {
	t.Helper()
	lines, err := RequiredReferences(text)
	require.NoError(t, err)
	return lines
}

func TestRequiredReferenceLeftWithNothing(t *testing.T) {
	t.Run("the target has no field back", func(t *testing.T) {
		lines := requiredReferences(t, `
			type Score { id: ID! value: Int forCriterion: Criterion! }
			type Criterion { id: ID! name: String }`)
		require.Len(t, lines, 1)
		require.True(t, strings.HasPrefix(lines[0],
			"Type Score; Field forCriterion: is required, and a Criterion can be deleted while the Score that "+
				"refers to it stays, with nothing in the field: Criterion has no field that is its inverse."), lines[0])
	})

	t.Run("the inverse neither takes the holder nor refuses", func(t *testing.T) {
		lines := requiredReferences(t, `
			type Score { id: ID! value: Int forCriterion: Criterion! }
			type Criterion { id: ID! name: String hasScore: [Score] @hasInverse(field: forCriterion) }`)
		require.Len(t, lines, 1)
		require.Contains(t, lines[0], "its inverse Criterion.hasScore is neither @cascadeDelete nor @restrictDelete")
	})

	t.Run("a cascade, a refusal, an optional field and a target with no delete are all safe", func(t *testing.T) {
		require.Empty(t, requiredReferences(t, `
			type Score { id: ID! value: Int forCriterion: Criterion! @hasInverse(field: hasScore) }
			type Criterion { id: ID! name: String hasScore: [Score] @cascadeDelete }

			type Answer { id: ID! text: String forForm: Form! }
			type Form { id: ID! name: String hasAnswer: [Answer] @hasInverse(field: forForm) @restrictDelete }

			type Step { id: ID! name: String action: Action }
			type Action { id: ID! name: String }

			type Line { id: ID! text: String inLedger: Ledger! }
			type Ledger @generate(mutation: {add: true, update: true, delete: false}) { id: ID! name: String }`))
	})

	t.Run("the root types are not holders", func(t *testing.T) {
		require.Empty(t, requiredReferences(t, `
			type Thing { id: ID! name: String }
			type Query { firstThing: Thing! @custom(http: {url: "http://x/y", method: GET}) }`))
	})

	t.Run("a tenant with a Trash leaves no holder behind where tenants are partitioned", func(t *testing.T) {
		text := `
			type Org @tenant(claim: "ws", name: "name") @softDelete(flag: "deleted") {
				id: ID! name: String! @id deleted: Boolean @search
				hasEntry: [Entry] @hasInverse(field: inOrg)
			}
			type Entry { id: ID! amount: Int inOrg: Org! }`
		was := x.PartitionNamespacesEnabled()
		defer x.SetPartitionNamespaces(was)
		x.SetPartitionNamespaces(false)
		require.Len(t, requiredReferences(t, text), 1)
		x.SetPartitionNamespaces(true)
		require.Empty(t, requiredReferences(t, text))
	})

	t.Run("a field an interface declares is told once, for each type that can go", func(t *testing.T) {
		lines := requiredReferences(t, `
			interface Owned { id: ID! owner: Owner! }
			type Note implements Owned { text: String }
			type Task implements Owned { title: String }
			interface Owner @generate(mutation: {add: false, update: false, delete: false}) { id: ID! name: String }
			type Person implements Owner { age: Int }
			type Robot implements Owner @generate(mutation: {add: true, update: true, delete: false}) { model: String }`)
		require.Len(t, lines, 1)
		require.Contains(t, lines[0], "Type Owned; Field owner: is required, and a Person can be deleted")
	})
}
