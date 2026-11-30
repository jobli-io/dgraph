/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"regexp"
	"sync"
	"time"

	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: forgetting what was remembered about a caller, and only that.
//
// What a partition's rules say about a caller is remembered for a while
// (partition_grants.go), and a write to what a rule reads can change it. The first
// version kept one count for a partition and dropped everything remembered about
// every caller whenever a GraphQL mutation wrote any predicate any rule reads. In a
// schema whose rules read "not deleted", "in this workspace" and "owned by", that is
// every mutation: measured on a copy of dev's data, changing one candidate's summary
// took another person's next read of the workspace record from 3 ms to 270 ms.
//
// Now each remembered answer keeps the names its question read (reads), and each
// partition keeps, by name, the count at which it was last written (writes). An
// answer is dropped when one of its names was written after it was asked, or when
// something was written that could not be named. The names are predicates and types:
// a record made with type T is a write to the name T, which a question that tests
// type(T) reads.
//
// Writes are learned where every write is committed (edgraph/committed_writes.go),
// so one made in DQL counts as one made by a GraphQL mutation does. They are passed
// to the cluster's other alphas on the message the alphas already send one another
// for subscriptions; an alpha that misses one forgets at the ttl, as before.

// partitionWrites is, for one partition, when each name was last written.
type partitionWrites struct {
	mu sync.RWMutex
	// seq counts the committed writes noted.
	seq uint64
	// all is seq as it was at the last write that could not be named.
	all uint64
	// by is seq as it was at the last write of each name.
	by map[string]uint64
}

var partitionWritesByNs sync.Map // uint64 -> *partitionWrites

func writesIn(ns uint64, make_ bool) *partitionWrites {
	if v, ok := partitionWritesByNs.Load(ns); ok {
		return v.(*partitionWrites)
	}
	if !make_ {
		return nil
	}
	v, _ := partitionWritesByNs.LoadOrStore(ns, &partitionWrites{by: make(map[string]uint64)})
	return v.(*partitionWrites)
}

// grantsEpoch returns the count of the writes noted in ns.
func grantsEpoch(ns uint64) uint64 {
	w := writesIn(ns, false)
	if w == nil {
		return 0
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.seq
}

// GrantsEpoch is the count, for a partition, of the committed writes noted. Anything
// remembered about what a caller holds there was true at the count it was learned
// under; whether it is still believed is WrittenSince's to say.
func GrantsEpoch(ns uint64) uint64 { return grantsEpoch(ns) }

// CommittedWrites is what a transaction wrote in a partition: the predicates and the
// types of the records it made, or All when it could not be named.
type CommittedWrites struct {
	Names []string `json:"names,omitempty"`
	All   bool     `json:"all,omitempty"`
	// DQL: some of it was written other than by a GraphQL mutation. A GraphQL mutation
	// tells subscriptions what it wrote record by record; these writes are told to them
	// here, by name, and nowhere else.
	DQL bool `json:"dql,omitempty"`
}

func notePartitionWrites(ns uint64, names []string, all bool) {
	if !all && len(names) == 0 {
		return
	}
	w := writesIn(ns, true)
	w.mu.Lock()
	w.seq++
	if all {
		w.all = w.seq
	}
	for _, n := range names {
		w.by[n] = w.seq
	}
	w.mu.Unlock()
}

// writtenSince reports whether something an answer read has been written since the
// count asOf. reads nil is an answer that could not say what it read: any write counts.
func writtenSince(ns uint64, reads []string, asOf uint64) bool {
	w := writesIn(ns, false)
	if w == nil {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.seq == asOf {
		return false
	}
	if reads == nil || w.all > asOf {
		return true
	}
	for _, r := range reads {
		if w.by[r] > asOf {
			return true
		}
	}
	return false
}

// WrittenSince is writtenSince for the door of a partition (graphql/admin), which
// keeps its own answers. coarse is a door that could not say what it read.
func WrittenSince(ns uint64, reads []string, coarse bool, asOf uint64) bool {
	if coarse {
		reads = nil
	} else if reads == nil {
		reads = []string{}
	}
	return writtenSince(ns, reads, asOf)
}

var nameToken = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.]*`)

// readsOf returns the names a question reads: every word of its text. That is more
// than the predicates and types it names (its variables and the words of DQL are in
// it too), and never less, whatever a predicate is called. A name that is not a
// predicate or a type is never written, so it costs a lookup and nothing else.
func readsOf(question string) []string {
	seen := make(map[string]struct{})
	out := []string{}
	for _, m := range nameToken.FindAllString(question, -1) {
		for len(m) > 0 && m[len(m)-1] == '.' {
			m = m[:len(m)-1]
		}
		if m == "" || m == typeNamePredicate {
			// a record's type is a write to the type's own name, not to this predicate:
			// otherwise every record made would count against every question
			continue
		}
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	return out
}

const typeNamePredicate = "dgraph.type"

// readsCollector gathers what the questions of some requests read, for a caller of
// the resolver that keeps an answer of its own (the door of a partition).
type readsCollector struct {
	mu     sync.Mutex
	names  map[string]struct{}
	coarse bool
}

type readsCollectorKey struct{}

// ReadsCollector gathers the names read while resolving under a context made by
// WithReadsCollector.
type ReadsCollector = readsCollector

// WithReadsCollector returns a context under which the resolver notes, in the
// collector returned, every name its queries and the questions behind them read.
func WithReadsCollector(ctx context.Context) (context.Context, *ReadsCollector) {
	c := &readsCollector{names: make(map[string]struct{})}
	return context.WithValue(ctx, readsCollectorKey{}, c), c
}

func readsCollectorOf(ctx context.Context) *readsCollector {
	c, _ := ctx.Value(readsCollectorKey{}).(*readsCollector)
	return c
}

func (c *readsCollector) add(reads []string, known bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !known {
		c.coarse = true
		return
	}
	for _, r := range reads {
		c.names[r] = struct{}{}
	}
}

// Read returns the names gathered, and coarse when something was read that could not
// say what it read: then any write counts.
func (c *readsCollector) Read() (names []string, coarse bool) {
	if c == nil {
		return nil, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	names = make([]string, 0, len(c.names))
	for n := range c.names {
		names = append(names, n)
	}
	return names, c.coarse
}

// Telling the other alphas. What is noted here within a short while is sent as one
// message for each partition, so a burst of writes is a few messages and not one each.

const peerWritesEvery = 25 * time.Millisecond

var peerWrites = struct {
	sync.Mutex
	pending map[uint64]*CommittedWrites
	armed   bool
}{pending: make(map[uint64]*CommittedWrites)}

func tellPeers(ns uint64, names []string, all, dql bool) {
	if InvalidationFunc == nil {
		return
	}
	peerWrites.Lock()
	p := peerWrites.pending[ns]
	if p == nil {
		p = &CommittedWrites{}
		peerWrites.pending[ns] = p
	}
	p.All = p.All || all
	p.DQL = p.DQL || dql
	if !p.All {
		p.Names = append(p.Names, names...)
	} else {
		p.Names = nil
	}
	arm := !peerWrites.armed
	peerWrites.armed = true
	peerWrites.Unlock()
	if arm {
		time.AfterFunc(peerWritesEvery, flushPeerWrites)
	}
}

func flushPeerWrites() {
	peerWrites.Lock()
	pending := peerWrites.pending
	peerWrites.pending = make(map[uint64]*CommittedWrites)
	peerWrites.armed = false
	peerWrites.Unlock()
	f := InvalidationFunc
	if f == nil {
		return
	}
	for ns, w := range pending {
		f(Invalidation{Namespace: ns, HasNamespace: true, Writes: w})
	}
}

// noteCommittedWrites is what the transaction layer calls when a transaction commits
// on this alpha (x.SetRuleWriteNoter).
func noteCommittedWrites(ns uint64, preds, types []string, all, dql bool) {
	names := append(append(make([]string, 0, len(preds)+len(types)), preds...), types...)
	if ns != x.RootNamespace {
		// nothing is remembered about callers of the root namespace
		notePartitionWrites(ns, names, all)
	} else if !dql {
		// and its subscriptions hear of a GraphQL mutation from the mutation itself
		return
	}
	tellPeers(ns, names, all, dql)
}

// NotePeerWrites is what an alpha does with another alpha's message.
func NotePeerWrites(ns uint64, w *CommittedWrites) {
	if w == nil || ns == x.RootNamespace || (!w.All && len(w.Names) == 0) {
		return
	}
	notePartitionWrites(ns, w.Names, w.All)
}

func init() {
	x.SetRuleWriteNoter(noteCommittedWrites)
}
