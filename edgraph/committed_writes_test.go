/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"sort"
	"testing"

	"github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/x"
)

type told struct {
	ns           uint64
	preds, types []string
	all          bool
}

func listenForWrites(t *testing.T) *[]told {
	var got []told
	x.SetRuleWriteNoter(func(ns uint64, preds, types []string, all bool) {
		sort.Strings(preds)
		sort.Strings(types)
		got = append(got, told{ns, preds, types, all})
	})
	t.Cleanup(func() { x.SetRuleWriteNoter(nil) })
	return &got
}

func str(v string) *api.Value { return &api.Value{Val: &api.Value_StrVal{StrVal: v}} }

// What a transaction wrote is told when it commits, by predicate and by the type of a
// record it made, however many triples there were.
func TestCommittedWritesAreNotedByPredicate(t *testing.T) {
	got := listenForWrites(t)
	set := []*api.NQuad{
		{Subject: "_:a", Predicate: "dgraph.type", ObjectValue: str("Binding")},
		{Subject: "_:a", Predicate: "Binding.userId", ObjectValue: str("u1")},
		{Subject: "_:b", Predicate: "Binding.userId", ObjectValue: str("u2")},
		{Subject: "0x1", Predicate: "Group.hasBinding", ObjectId: "_:a"},
	}

	t.Run("committed by the same request", func(t *testing.T) {
		*got = nil
		noteMutation(7, 100, []*dql.Mutation{{Set: set}}, true)
		require.Equal(t, []told{{7, []string{"Binding.userId", "Group.hasBinding"}, []string{"Binding"}, false}}, *got)
	})

	t.Run("an open transaction says nothing until it commits, and then everything it wrote", func(t *testing.T) {
		*got = nil
		noteMutation(7, 200, []*dql.Mutation{{Set: set[:2]}}, false)
		noteMutation(7, 200, []*dql.Mutation{{Set: set[3:]}}, false)
		require.Empty(t, *got)
		noteTxnEnd(200, true)
		require.Equal(t, []told{{7, []string{"Binding.userId", "Group.hasBinding"}, []string{"Binding"}, false}}, *got)
		noteTxnEnd(200, true)
		require.Len(t, *got, 1, "told once")
	})

	t.Run("a transaction that is dropped says nothing", func(t *testing.T) {
		*got = nil
		noteMutation(7, 300, []*dql.Mutation{{Set: set}}, false)
		noteTxnEnd(300, false)
		noteTxnEnd(300, true)
		require.Empty(t, *got)
	})

	t.Run("a delete of everything a record has cannot be named", func(t *testing.T) {
		*got = nil
		noteMutation(7, 400, []*dql.Mutation{{Del: []*api.NQuad{{Subject: "0x1", Predicate: x.Star, ObjectValue: str(x.Star)}}}}, true)
		require.Len(t, *got, 1)
		require.True(t, (*got)[0].all)
	})

	t.Run("a delete of one edge names it", func(t *testing.T) {
		*got = nil
		noteMutation(7, 500, []*dql.Mutation{{Del: []*api.NQuad{{Subject: "0x1", Predicate: "Group.hasBinding", ObjectId: "0x2"}}}}, true)
		require.Equal(t, []told{{7, []string{"Group.hasBinding"}, []string{}, false}}, *got)
	})
}
