/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

func TestCommittedWritesAreToldToPeersTogether(t *testing.T) {
	const ns = 910002
	was := InvalidationFunc
	var mu sync.Mutex
	var got []Invalidation
	InvalidationFunc = func(inv Invalidation) {
		mu.Lock()
		got = append(got, inv)
		mu.Unlock()
	}
	t.Cleanup(func() { InvalidationFunc = was })

	before := grantsEpoch(ns)
	noteCommittedWrites(ns, []string{"Group.hasBinding"}, []string{"Group"}, false, false)
	noteCommittedWrites(ns, []string{"Candidate.summary"}, nil, false, true)
	noteCommittedWrites(0, []string{"Catalogue.name"}, nil, false, false) // the root namespace, by GraphQL: nothing to tell
	require.Equal(t, before+2, grantsEpoch(ns), "noted here at once")

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	}, 2*time.Second, 5*time.Millisecond)
	mu.Lock()
	inv := got[0]
	mu.Unlock()
	require.True(t, inv.HasNamespace)
	require.EqualValues(t, ns, inv.Namespace)
	require.ElementsMatch(t, []string{"Group.hasBinding", "Group", "Candidate.summary"}, inv.Writes.Names)
	require.Empty(t, inv.UIDs)
	require.True(t, inv.Writes.DQL, "one of the two was written in DQL")

	// what a peer does with it
	const peer = 910003
	asked := grantsEpoch(peer)
	NotePeerWrites(peer, inv.Writes)
	require.True(t, writtenSince(peer, []string{"Group"}, asked))
	require.False(t, writtenSince(peer, []string{"Job.title"}, asked))
}
