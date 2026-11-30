/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/dgraph/v25/protos/pb"
	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: what a transaction wrote, said when it commits.
//
// Two things have to learn of every write: what the GraphQL layer remembers about
// what a partition's rules say of a caller, and the subscriptions. Both used to learn
// of GraphQL mutations only, from the GraphQL layer, so a write made in DQL (how the
// deployment's own service writes statuses and role bindings, often inside a GraphQL
// mutation's transaction) reached neither.
//
// Every write, however it is asked for, comes through doMutate and is committed
// through doMutate (CommitNow) or CommitOrAbort. So this is where it is noted, from
// the edges once their records are resolved: the predicates and types written, for
// the first, and which records were made and written to, for the second. It is told
// when the transaction commits, never before: what is read while the write is still
// uncommitted is the old data.
//
// A GraphQL mutation adds what only it knows (NoteTxnRoots): which records are its
// roots and of what type.
//
// A transaction whose mutations reach one alpha and whose commit reaches another is
// not seen here (the alpha that commits has nothing noted).

// maxNamedRecords is the most records a transaction is described by, record by
// record. Past it, it is described by name only: a subscription is then run again if
// it reads a predicate or type written, as it would be for a record it cannot name.
const maxNamedRecords = 10000

type txnWrites struct {
	ns      uint64
	startTs uint64
	preds   map[string]struct{}
	types   map[string]struct{}
	all     bool
	// dql: some of it was written other than by a GraphQL mutation
	dql bool

	made              map[uint64]struct{}
	subjects, objects map[uint64][]string
	unnamed           string

	roots     []uint64
	rootTypes []string
	isDelete  bool

	at time.Time
}

var openWrites = struct {
	sync.Mutex
	byStart map[uint64]*txnWrites
	swept   time.Time
}{byStart: make(map[uint64]*txnWrites)}

// openWritesKept is how long what an uncommitted transaction wrote is kept. A
// transaction older than this has been aborted by the cluster.
const openWritesKept = 10 * time.Minute

const typePredicate = "dgraph.type"

func newTxnWrites(ns uint64) *txnWrites {
	return &txnWrites{ns: ns, preds: make(map[string]struct{}), types: make(map[string]struct{}),
		made: make(map[uint64]struct{}), subjects: make(map[uint64][]string),
		objects: make(map[uint64][]string), at: time.Now()}
}

func putPred(m map[uint64][]string, uid uint64, pred string) {
	preds := m[uid]
	// a record is written a few predicates at a time: a scan is cheaper than a set
	for _, p := range preds {
		if p == pred {
			return
		}
	}
	m[uid] = append(preds, pred)
}

// add takes in the edges of one mutation, once their records are resolved, and the
// records the store made for it.
func (w *txnWrites) add(edges []*pb.DirectedEdge, newUids map[string]uint64) {
	for _, uid := range newUids {
		w.made[uid] = struct{}{}
	}
	for _, e := range edges {
		if e == nil {
			continue
		}
		pred := e.Attr
		switch {
		case pred == x.Star:
			// everything the record has: what that was is not in the request
			w.all = true
			if w.unnamed == "" {
				w.unnamed = "the whole of " + hexUID(e.Entity) + " deleted"
			}
			continue
		case pred == typePredicate:
			if t := string(e.Value); t != "" && t != x.Star {
				w.types[t] = struct{}{}
			} else {
				w.all = true
			}
		default:
			w.preds[pred] = struct{}{}
		}
		if w.unnamed != "" {
			continue
		}
		if _, isNew := w.made[e.Entity]; !isNew && e.Entity != 0 && pred != typePredicate {
			putPred(w.subjects, e.Entity, pred)
		}
		if e.ValueId != 0 {
			if _, isNew := w.made[e.ValueId]; !isNew {
				putPred(w.objects, e.ValueId, pred)
			}
		}
		if len(w.subjects)+len(w.objects)+len(w.made) > maxNamedRecords {
			w.unnamed = "more than " + strconv.Itoa(maxNamedRecords) + " records written"
			w.subjects, w.objects = nil, nil
		}
	}
}

func hexUID(uid uint64) string { return "0x" + strconv.FormatUint(uid, 16) }

func sortedNames(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (w *txnWrites) tell() {
	if w == nil {
		return
	}
	t := &x.CommittedTxn{Namespace: w.ns, StartTs: w.startTs, Preds: sortedNames(w.preds), Types: sortedNames(w.types),
		All: w.all, DQL: w.dql, Unnamed: w.unnamed, Roots: w.roots, RootTypes: w.rootTypes, Delete: w.isDelete}
	if w.unnamed == "" {
		t.New = make([]uint64, 0, len(w.made))
		for uid := range w.made {
			t.New = append(t.New, uid)
		}
		t.Subjects, t.Objects = w.subjects, w.objects
	}
	x.NoteCommittedTxn(t)
}

// summarize describes one mutation's edges, taken before the store applies them (it
// may rewrite them). Nil when nobody is listening.
func summarize(ns uint64, edges []*pb.DirectedEdge, newUids map[string]uint64) *txnWrites {
	if !x.CommittedWritesNoted() || len(edges) == 0 {
		return nil
	}
	w := newTxnWrites(ns)
	w.add(edges, newUids)
	return w
}

// merge adds what another mutation of the same transaction wrote.
func (w *txnWrites) merge(o *txnWrites) {
	for k := range o.preds {
		w.preds[k] = struct{}{}
	}
	for k := range o.types {
		w.types[k] = struct{}{}
	}
	w.all = w.all || o.all
	w.dql = w.dql || o.dql
	if w.unnamed == "" {
		w.unnamed = o.unnamed
	}
	if w.unnamed != "" {
		w.subjects, w.objects = nil, nil
		return
	}
	for uid := range o.made {
		w.made[uid] = struct{}{}
		// a record made later in the transaction was not there before
		delete(w.subjects, uid)
		delete(w.objects, uid)
	}
	for uid, preds := range o.subjects {
		if _, isNew := w.made[uid]; isNew {
			continue
		}
		for _, p := range preds {
			putPred(w.subjects, uid, p)
		}
	}
	for uid, preds := range o.objects {
		if _, isNew := w.made[uid]; isNew {
			continue
		}
		for _, p := range preds {
			putPred(w.objects, uid, p)
		}
	}
	if len(w.subjects)+len(w.objects)+len(w.made) > maxNamedRecords {
		w.unnamed = "more than " + strconv.Itoa(maxNamedRecords) + " records written"
		w.subjects, w.objects = nil, nil
	}
}

// noteMutation records what a mutation wrote (part, from summarize). committed says
// the same request committed it; otherwise it is kept until the transaction commits
// or is dropped. fromDQL says the mutation did not come from a GraphQL mutation.
func noteMutation(ns, startTs uint64, part *txnWrites, committed, fromDQL bool) {
	if part == nil {
		return
	}
	part.dql = part.dql || fromDQL
	part.startTs = startTs
	if committed {
		w := takeOpenWrites(startTs)
		if w == nil {
			w = part
		} else {
			w.merge(part)
		}
		w.tell()
		return
	}
	if startTs == 0 {
		return
	}
	openWrites.Lock()
	defer openWrites.Unlock()
	if w, ok := openWrites.byStart[startTs]; ok {
		w.merge(part)
	} else {
		openWrites.byStart[startTs] = part
	}
	if now := time.Now(); now.Sub(openWrites.swept) > time.Minute {
		openWrites.swept = now
		for ts, o := range openWrites.byStart {
			if now.Sub(o.at) > openWritesKept {
				delete(openWrites.byStart, ts)
			}
		}
	}
}

// noteTxnRoots is what a GraphQL mutation says of itself before it commits.
func noteTxnRoots(startTs uint64, roots []string, types []string, isDelete bool) {
	openWrites.Lock()
	defer openWrites.Unlock()
	w, ok := openWrites.byStart[startTs]
	if !ok {
		// nothing was written in the transaction: nothing to tell
		return
	}
	for _, r := range roots {
		if uid, err := strconv.ParseUint(strings.TrimPrefix(r, "0x"), 16, 64); err == nil {
			w.roots = append(w.roots, uid)
		}
	}
	w.rootTypes = append(w.rootTypes, types...)
	w.isDelete = w.isDelete || isDelete
}

func takeOpenWrites(startTs uint64) *txnWrites {
	if startTs == 0 {
		return nil
	}
	openWrites.Lock()
	defer openWrites.Unlock()
	w := openWrites.byStart[startTs]
	delete(openWrites.byStart, startTs)
	return w
}

// noteTxnEnd tells what the transaction wrote if it committed, and forgets it either way.
func noteTxnEnd(startTs uint64, committed bool) {
	w := takeOpenWrites(startTs)
	if committed {
		w.tell()
	}
}

// fromGraphQL reports whether the request is a GraphQL one (a GraphQL mutation, or the
// GraphQL admin API).
func fromGraphQL(ctx context.Context) bool {
	is, _ := ctx.Value(IsGraphql).(bool)
	return is
}

func init() {
	x.SetTxnRootsNoter(noteTxnRoots)
}
