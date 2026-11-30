/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"context"
	"sync"
	"time"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: what a transaction wrote, said when it commits.
//
// The GraphQL layer remembers what a partition's rules say about a caller, and has to
// forget it when something those rules read is written. It used to learn of writes
// from GraphQL mutations only, so a write made in DQL (which is how the deployment's
// own service writes role bindings, often inside a GraphQL mutation's transaction)
// counted only when the remembered answer lapsed.
//
// Every write, however it is asked for, comes through doMutate and is committed
// through doMutate (CommitNow) or CommitOrAbort. So this is where it is noted: by
// predicate, and by the type of a record that is given one. Not by triple: a mutation
// of a hundred thousand triples on three predicates notes three names. What is noted
// is told when the transaction commits, never before: a question asked while the
// write is still uncommitted reads the old data, and must not outlive the commit.
//
// A transaction whose mutations reach one alpha and whose commit reaches another is
// not seen here (the alpha that commits has nothing noted). Such a write counts when
// the remembered answers lapse, as every DQL write did before.

type txnWrites struct {
	ns    uint64
	preds map[string]struct{}
	types map[string]struct{}
	all   bool
	// dql: some of it was written other than by a GraphQL mutation
	dql bool
	at  time.Time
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

// writesOf adds to w what the mutations write.
func (w *txnWrites) add(gmuList []*dql.Mutation) {
	for _, gmu := range gmuList {
		if gmu == nil {
			continue
		}
		for _, nq := range gmu.Set {
			if nq.Predicate == typePredicate {
				if t := nq.GetObjectValue().GetStrVal(); t != "" {
					w.types[t] = struct{}{}
				}
				continue
			}
			w.preds[nq.Predicate] = struct{}{}
		}
		for _, nq := range gmu.Del {
			switch {
			case nq.Predicate == x.Star:
				// everything the record has: what that was is not in the request
				w.all = true
			case nq.Predicate == typePredicate:
				if t := nq.GetObjectValue().GetStrVal(); t != "" && t != x.Star {
					w.types[t] = struct{}{}
				} else {
					w.all = true
				}
			default:
				w.preds[nq.Predicate] = struct{}{}
			}
		}
	}
}

func newTxnWrites(ns uint64) *txnWrites {
	return &txnWrites{ns: ns, preds: make(map[string]struct{}), types: make(map[string]struct{}), at: time.Now()}
}

func (w *txnWrites) tell() {
	if w == nil {
		return
	}
	preds := make([]string, 0, len(w.preds))
	for p := range w.preds {
		preds = append(preds, p)
	}
	types := make([]string, 0, len(w.types))
	for t := range w.types {
		types = append(types, t)
	}
	x.NoteCommittedWrites(w.ns, preds, types, w.all, w.dql)
}

// noteMutation records what a mutation wrote. committed says the same request
// committed it; otherwise it is kept until the transaction commits or is dropped.
// fromDQL says the mutation did not come from a GraphQL mutation.
func noteMutation(ns, startTs uint64, gmuList []*dql.Mutation, committed, fromDQL bool) {
	if !x.CommittedWritesNoted() || len(gmuList) == 0 {
		return
	}
	if committed {
		w := takeOpenWrites(startTs)
		if w == nil {
			w = newTxnWrites(ns)
		}
		w.add(gmuList)
		w.dql = w.dql || fromDQL
		w.tell()
		return
	}
	if startTs == 0 {
		return
	}
	openWrites.Lock()
	defer openWrites.Unlock()
	w := openWrites.byStart[startTs]
	if w == nil {
		w = newTxnWrites(ns)
		openWrites.byStart[startTs] = w
	}
	w.add(gmuList)
	w.dql = w.dql || fromDQL
	if now := time.Now(); now.Sub(openWrites.swept) > time.Minute {
		openWrites.swept = now
		for ts, o := range openWrites.byStart {
			if now.Sub(o.at) > openWritesKept {
				delete(openWrites.byStart, ts)
			}
		}
	}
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
