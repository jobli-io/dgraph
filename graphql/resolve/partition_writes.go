/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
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

// noteCommittedTxn is what the transaction layer calls when a transaction commits on
// this alpha (x.SetCommittedTxnNoter). What is remembered about callers is forgotten
// by name, here and now; and one message tells the subscriptions, here and on the
// other alphas, what was written, record by record where it can be said. That
// message also carries the names, so the other alphas forget by them too.
func noteCommittedTxn(t *x.CommittedTxn) {
	names := append(append(make([]string, 0, len(t.Preds)+len(t.Types)), t.Preds...), t.Types...)
	if t.Namespace != x.RootNamespace {
		// nothing is remembered about callers of the root namespace
		notePartitionWrites(t.Namespace, names, t.All)
	}
	forgetPlacesAfter(t.Preds, t.All)
	if f := InvalidationFunc; f != nil {
		f(invalidationOf(t, names))
	}
}

// invalidationOf is the message that tells the subscriptions what a transaction wrote.
func invalidationOf(t *x.CommittedTxn, names []string) Invalidation {
	hex := func(uid uint64) string { return "0x" + strconv.FormatUint(uid, 16) }
	inv := Invalidation{Namespace: t.Namespace, HasNamespace: true, CommitTs: uint64(time.Now().UnixNano()),
		Predicates: t.Preds, Writes: &CommittedWrites{Names: names, All: t.All}}

	// The types it mentions: those of the records it made, those a GraphQL mutation
	// said it changed, and, for a write that said neither, the types whose predicates
	// it wrote (a predicate of a GraphQL type is named Type.field).
	types := map[string]struct{}{}
	for _, n := range append(append([]string{}, t.Types...), t.RootTypes...) {
		if n != "" {
			types[n] = struct{}{}
		}
	}
	if len(t.RootTypes) == 0 {
		for _, p := range t.Preds {
			if dot := strings.IndexByte(p, '.'); dot > 0 {
				types[p[:dot]] = struct{}{}
			}
		}
	}
	for n := range types {
		inv.Types = append(inv.Types, n)
	}
	sort.Strings(inv.Types)

	c := &Change{Kind: ChangeUpdate, Complete: t.Unnamed == "", Unnamed: t.Unnamed, Written: t.Preds,
		NewTypes: t.Types, StartTs: t.StartTs, Subjects: map[string][]string{}, Objects: map[string][]string{}}
	made := make(map[uint64]struct{}, len(t.New))
	for _, uid := range t.New {
		made[uid] = struct{}{}
		c.New = append(c.New, hex(uid))
	}
	sort.Strings(c.New)
	for uid, preds := range t.Subjects {
		c.Subjects[hex(uid)] = preds
	}
	for uid, preds := range t.Objects {
		c.Objects[hex(uid)] = preds
	}
	allNew := len(t.Roots) > 0
	for _, r := range t.Roots {
		c.Roots = append(c.Roots, hex(r))
		if _, isNew := made[r]; !isNew {
			allNew = false
		}
	}
	switch {
	case t.Delete || (t.All && t.Unnamed != ""):
		c.Kind = ChangeDelete
	case allNew:
		c.Kind = ChangeAdd
	}
	inv.Change = c

	// The records it wrote, for the subscriptions that hold one of them.
	seen := map[string]struct{}{}
	for _, set := range []map[string][]string{c.Subjects, c.Objects} {
		for uid := range set {
			seen[uid] = struct{}{}
		}
	}
	for _, uid := range c.New {
		seen[uid] = struct{}{}
	}
	for _, uid := range c.Roots {
		seen[uid] = struct{}{}
	}
	for uid := range seen {
		inv.UIDs = append(inv.UIDs, uid)
	}
	sort.Strings(inv.UIDs)
	return inv
}

// NotePeerWrites is what an alpha does with another alpha's message.
func NotePeerWrites(ns uint64, w *CommittedWrites) {
	if w == nil || ns == x.RootNamespace || (!w.All && len(w.Names) == 0) {
		return
	}
	notePartitionWrites(ns, w.Names, w.All)
	// and where callers are found, which this alpha remembers too
	forgetPlacesAfter(w.Names, w.All)
}

func init() {
	x.SetCommittedTxnNoter(noteCommittedTxn)
}
