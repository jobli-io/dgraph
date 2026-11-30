/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/protos/pb"
	"github.com/dgraph-io/dgraph/v25/x"
)

func listenForTxns(t *testing.T) *[]*x.CommittedTxn {
	var got []*x.CommittedTxn
	x.SetCommittedTxnNoter(func(c *x.CommittedTxn) { got = append(got, c) })
	t.Cleanup(func() { x.SetCommittedTxnNoter(nil) })
	return &got
}

func set(subject uint64, pred string, value string) *pb.DirectedEdge {
	return &pb.DirectedEdge{Entity: subject, Attr: pred, Value: []byte(value), Op: pb.DirectedEdge_SET}
}

func link(subject uint64, pred string, object uint64) *pb.DirectedEdge {
	return &pb.DirectedEdge{Entity: subject, Attr: pred, ValueId: object, Op: pb.DirectedEdge_SET}
}

// What a transaction wrote is told when it commits: by name, and record by record.
func TestCommittedTxnSaysWhatItWrote(t *testing.T) {
	got := listenForTxns(t)
	// a binding made (0x20) and pointed at from a group that was there (0x1); a user
	// that was there (0x5) gets a new status
	made := map[string]uint64{"b": 0x20}
	edges := []*pb.DirectedEdge{
		set(0x20, "dgraph.type", "Binding"),
		set(0x20, "Binding.userId", "u1"),
		link(0x1, "Group.hasBinding", 0x20),
		link(0x20, "Binding.forUser", 0x5),
		set(0x5, "User.status", "ACTIVE"),
	}

	t.Run("committed by the same request", func(t *testing.T) {
		*got = nil
		noteMutation(7, 100, summarize(7, edges, made), true, true)
		require.Len(t, *got, 1)
		c := (*got)[0]
		require.EqualValues(t, 7, c.Namespace)
		require.EqualValues(t, 100, c.StartTs)
		require.Equal(t, []string{"Binding.forUser", "Binding.userId", "Group.hasBinding", "User.status"}, c.Preds)
		require.Equal(t, []string{"Binding"}, c.Types)
		require.True(t, c.DQL)
		require.Empty(t, c.Unnamed)
		require.Equal(t, []uint64{0x20}, c.New)
		require.Equal(t, map[uint64][]string{0x1: {"Group.hasBinding"}, 0x5: {"User.status"}}, c.Subjects,
			"the records that were there and were written to; not the one made")
		require.Equal(t, map[uint64][]string{0x5: {"Binding.forUser"}}, c.Objects, "a record that was there and is pointed at")
	})

	t.Run("an open transaction says nothing until it commits, then all of it, with what the GraphQL layer told it", func(t *testing.T) {
		*got = nil
		noteMutation(7, 200, summarize(7, edges[:2], made), false, false)
		noteMutation(7, 200, summarize(7, edges[2:], nil), false, false)
		noteTxnRoots(200, []string{"0x20"}, []string{"Binding", "Binding"}, false)
		require.Empty(t, *got)
		noteTxnEnd(200, true)
		require.Len(t, *got, 1)
		c := (*got)[0]
		require.False(t, c.DQL, "every part came from a GraphQL mutation")
		require.Equal(t, []uint64{0x20}, c.Roots)
		require.Contains(t, c.Types, "Binding")
		require.NotContains(t, c.Subjects, uint64(0x20), "made earlier in the same transaction")
		noteTxnEnd(200, true)
		require.Len(t, *got, 1, "told once")
	})

	t.Run("a transaction that is dropped says nothing", func(t *testing.T) {
		*got = nil
		noteMutation(7, 300, summarize(7, edges, made), false, true)
		noteTxnEnd(300, false)
		noteTxnEnd(300, true)
		require.Empty(t, *got)
	})

	t.Run("a delete of everything a record has cannot be named", func(t *testing.T) {
		*got = nil
		del := []*pb.DirectedEdge{{Entity: 0x5, Attr: x.Star, Value: []byte(x.Star), Op: pb.DirectedEdge_DEL}}
		noteMutation(7, 400, summarize(7, del, nil), true, true)
		require.Len(t, *got, 1)
		require.True(t, (*got)[0].All)
		require.Contains(t, (*got)[0].Unnamed, "0x5")
		require.Nil(t, (*got)[0].Subjects)
	})

	t.Run("past the most records, by name only", func(t *testing.T) {
		*got = nil
		var many []*pb.DirectedEdge
		for i := 0; i <= maxNamedRecords; i++ {
			many = append(many, set(uint64(0x1000+i), "Candidate.summary", "x"))
		}
		noteMutation(7, 500, summarize(7, many, nil), true, true)
		c := (*got)[0]
		require.Equal(t, []string{"Candidate.summary"}, c.Preds)
		require.Contains(t, c.Unnamed, fmt.Sprint(maxNamedRecords))
		require.Nil(t, c.Subjects)
	})

	t.Run("nobody listening: nothing is built", func(t *testing.T) {
		x.SetCommittedTxnNoter(nil)
		require.Nil(t, summarize(7, edges, made))
	})
}
