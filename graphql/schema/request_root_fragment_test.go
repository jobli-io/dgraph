/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A fragment at the root of an operation is refused with an error. It was a panic, and
// on the websocket path, where nothing recovers one, a message a caller with no token
// can send.
func TestAFragmentAtTheRootIsRefused(t *testing.T) {
	handler, err := NewHandler(`
	type Author @withSubscription {
		id: ID!
		name: String
	}`, false)
	require.NoError(t, err)
	sch, err := FromString(handler.GQLSchema(), 0)
	require.NoError(t, err)

	for name, query := range map[string]string{
		"a spread in a subscription":       `subscription { ...F } fragment F on Subscription { queryAuthor { id } }`,
		"a spread in a query":              `query { ...F } fragment F on Query { queryAuthor { id } }`,
		"an inline fragment in a query":    `query { ... on Query { queryAuthor { id } } }`,
		"an inline fragment in a mutation": `mutation { ... on Mutation { deleteAuthor(filter: {id: ["0x1"]}) { numUids } } }`,
	} {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := sch.Operation(&Request{Query: query})
				require.Error(t, err)
				require.Contains(t, err.Error(), "a fragment at the root of an operation is not supported")
			})
		})
	}

	t.Run("a fragment under a field is resolved as before", func(t *testing.T) {
		op, err := sch.Operation(&Request{Query: `query { queryAuthor { ...A } } fragment A on Author { id name }`})
		require.NoError(t, err)
		require.Len(t, op.Queries()[0].SelectionSet(), 2)
	})
}
