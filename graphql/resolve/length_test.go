/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"strings"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/stretchr/testify/require"
)

func TestLengthRefusesLongValues(t *testing.T) {
	const sch = `
		extend schema @length(max: 30)

		interface Named {
			id: ID!
			name: String! @length(max: 10)
		}

		type Ad implements Named {
			id: ID!
			title: String
			bullets: [String] @length(max: 5)
			views: Int
		}
	`
	gqlSchema := test.LoadSchemaFromString(t, sch)

	rewrite := func(t *testing.T, mutQuery string) error {
		op, err := gqlSchema.Operation(&schema.Request{Query: mutQuery})
		require.NoError(t, err)
		mut := test.GetMutation(t, op)
		var rw MutationRewriter = NewAddRewriter()
		if strings.Contains(mutQuery, "updateAd") {
			rw = NewUpdateRewriter()
		}
		_, _, _ = rw.RewriteQueries(context.Background(), mut)
		_, err = rw.Rewrite(context.Background(), mut, map[string]string{})
		return err
	}

	t.Run("within every limit, counted in characters", func(t *testing.T) {
		// "éééééééééé" is 10 characters and 20 bytes
		require.NoError(t, rewrite(t, `mutation { addAd(input: [{
			name: "éééééééééé", title: "a title", bullets: ["one", "two"] }]) { numUids } }`))
	})

	t.Run("a field's own limit, from its interface", func(t *testing.T) {
		err := rewrite(t, `mutation { addAd(input: [{ name: "eleven char" }]) { numUids } }`)
		require.Error(t, err)
		require.Contains(t, err.Error(),
			"Type Ad; Field name is 11 characters long, more than the 10 allowed")
	})

	t.Run("the schema's default", func(t *testing.T) {
		err := rewrite(t, `mutation { addAd(input: [{ name: "n",
			title: "this title is thirty-one chars." }]) { numUids } }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "Field title is 31 characters long, more than the 30 allowed")
	})

	t.Run("each item of a list", func(t *testing.T) {
		err := rewrite(t, `mutation { addAd(input: [{ name: "n", bullets: ["ok", "too long"] }]) { numUids } }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "Field bullets: item 2 is 8 characters long, more than the 5 allowed")
	})

	t.Run("an update's set", func(t *testing.T) {
		err := rewrite(t, `mutation { updateAd(input: { filter: { id: ["0x1"] },
			set: { name: "eleven char" } }) { numUids } }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "Field name is 11 characters long, more than the 10 allowed")
	})

	t.Run("an update's remove is not a write", func(t *testing.T) {
		require.NoError(t, rewrite(t, `mutation { updateAd(input: { filter: { id: ["0x1"] },
			remove: { name: "eleven char" } }) { numUids } }`))
	})
}
