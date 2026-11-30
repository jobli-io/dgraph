/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/x"
)

const groupsQuestion = `query {
  A as var(func: type(Group)) @filter(uid_in(Group.hasBinding, uid(B))) @cascade { dgraph.type }
  B as var(func: eq(Binding.userId, "u.1@example.com")) @filter(eq(status, "ACTIVE"))
  held(func: uid(A), first: 257) { uid }
}`

func TestWhatAQuestionReads(t *testing.T) {
	reads := readsOf(groupsQuestion)
	for _, name := range []string{"Group", "Group.hasBinding", "Binding.userId", "status"} {
		require.Contains(t, reads, name)
	}
	// a record's type is a write to the type's name, so that making any record does
	// not count against every question
	require.NotContains(t, reads, "dgraph.type")
	require.NotNil(t, readsOf(""), "a question that names nothing read nothing, which is not the same as not knowing")
}

func TestAnAnswerIsForgottenWhenWhatItReadIsWritten(t *testing.T) {
	const ns = 910001
	reads := readsOf(groupsQuestion)
	asked := grantsEpoch(ns)
	require.False(t, writtenSince(ns, reads, asked))

	t.Run("a write to something else leaves it", func(t *testing.T) {
		notePartitionWrites(ns, []string{"Candidate.summary", "Recordable.updatedAt", "Candidate"}, false)
		require.Greater(t, grantsEpoch(ns), asked)
		require.False(t, writtenSince(ns, reads, asked))
	})
	t.Run("an answer that cannot say what it read is ended by any write", func(t *testing.T) {
		require.True(t, writtenSince(ns, nil, asked))
		require.False(t, writtenSince(ns, nil, grantsEpoch(ns)))
	})
	t.Run("a write to a predicate it read ends it, and an answer asked afterwards stands", func(t *testing.T) {
		notePartitionWrites(ns, []string{"Group.hasBinding"}, false)
		require.True(t, writtenSince(ns, reads, asked))
		require.False(t, writtenSince(ns, reads, grantsEpoch(ns)))
	})
	t.Run("a record made of a type it tests ends it", func(t *testing.T) {
		now := grantsEpoch(ns)
		notePartitionWrites(ns, []string{"Group"}, false)
		require.True(t, writtenSince(ns, reads, now))
	})
	t.Run("a write that could not be named ends every answer", func(t *testing.T) {
		now := grantsEpoch(ns)
		notePartitionWrites(ns, nil, true)
		require.True(t, writtenSince(ns, reads, now))
		require.True(t, writtenSince(ns, []string{}, now))
	})
	t.Run("another partition's writes are its own", func(t *testing.T) {
		require.False(t, writtenSince(ns+1, reads, 0))
	})

	g := &callerGrants{ns: ns, epoch: grantsEpoch(ns)}
	require.True(t, g.believes(answer{epoch: g.epoch, reads: reads}))
	notePartitionWrites(ns, []string{"Binding.userId"}, false)
	require.False(t, g.believes(answer{epoch: g.epoch, reads: reads}))
	require.True(t, g.believes(answer{epoch: g.epoch, reads: []string{}}), "an answer that read nothing is not ended by a write")
}

// One committed transaction is one message: what the subscriptions need, record by
// record, and the names other alphas forget by. Remembered answers are forgotten here
// at once.
func TestACommittedTransactionIsOneMessage(t *testing.T) {
	const ns = 910002
	was := InvalidationFunc
	var got []Invalidation
	InvalidationFunc = func(inv Invalidation) { got = append(got, inv) }
	t.Cleanup(func() { InvalidationFunc = was })

	t.Run("a write made in DQL", func(t *testing.T) {
		got = nil
		before := grantsEpoch(ns)
		noteCommittedTxn(&x.CommittedTxn{Namespace: ns, StartTs: 41, DQL: true,
			Preds: []string{"Binding.userId", "Group.hasBinding"}, Types: []string{"Binding"},
			New: []uint64{0x20}, Subjects: map[uint64][]string{0x1: {"Group.hasBinding"}}})
		require.Equal(t, before+1, grantsEpoch(ns), "remembered answers are forgotten here at once")
		require.Len(t, got, 1)
		inv := got[0]
		require.True(t, inv.HasNamespace)
		require.EqualValues(t, ns, inv.Namespace)
		require.ElementsMatch(t, []string{"Binding.userId", "Group.hasBinding", "Binding"}, inv.Writes.Names)
		require.Equal(t, []string{"0x1", "0x20"}, inv.UIDs)
		require.Equal(t, []string{"Binding", "Group"}, inv.Types,
			"no GraphQL mutation said its type: the types whose predicates it wrote, and the type it made")
		c := inv.Change
		require.Equal(t, ChangeUpdate, c.Kind)
		require.True(t, c.Complete)
		require.EqualValues(t, 41, c.StartTs)
		require.Equal(t, []string{"0x20"}, c.New)
		require.Equal(t, map[string][]string{"0x1": {"Group.hasBinding"}}, c.Subjects)
	})

	t.Run("a GraphQL mutation names its roots and type", func(t *testing.T) {
		got = nil
		noteCommittedTxn(&x.CommittedTxn{Namespace: ns, StartTs: 42, Preds: []string{"Note.text", "Recordable.createdAt"},
			Types: []string{"Note"}, New: []uint64{0x30}, Roots: []uint64{0x30}, RootTypes: []string{"Note", "Note"}})
		c := got[0].Change
		require.Equal(t, ChangeAdd, c.Kind, "every root is new")
		require.Equal(t, []string{"0x30"}, c.Roots)
		require.Equal(t, []string{"Note"}, got[0].Types, "the type it said, not every type whose predicate it wrote")
	})

	t.Run("a delete", func(t *testing.T) {
		got = nil
		noteCommittedTxn(&x.CommittedTxn{Namespace: ns, StartTs: 43, All: true, Unnamed: "the whole of 0x30 deleted",
			Roots: []uint64{0x30}, RootTypes: []string{"Note"}, Delete: true})
		c := got[0].Change
		require.Equal(t, ChangeDelete, c.Kind)
		require.False(t, c.Complete)
		require.True(t, got[0].Writes.All)
	})

	t.Run("the root namespace: nothing is remembered there, but its subscriptions hear of it", func(t *testing.T) {
		got = nil
		noteCommittedTxn(&x.CommittedTxn{Namespace: 0, StartTs: 44, Preds: []string{"Catalogue.name"}})
		require.Len(t, got, 1)
	})

	// what another alpha does with it
	const peer = 910003
	asked := grantsEpoch(peer)
	NotePeerWrites(peer, &CommittedWrites{Names: []string{"Group.hasBinding", "Group"}})
	require.True(t, writtenSince(peer, []string{"Group"}, asked))
	require.False(t, writtenSince(peer, []string{"Job.title"}, asked))
}
