/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package subscription

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
)

// SPIKE: comparing the two accounts of a mutation (resolve.SubscriptionCompare).
//
// The subscriptions now learn of every write from the commit layer. To try that
// against what the GraphQL layer used to say, the GraphQL layer can still publish its
// own account of each GraphQL mutation, marked Shadow. Both are decided here without
// running anything for the shadow, and what each would run is compared, by the
// transaction that wrote it. A difference is logged and counted:
//
//   - the commit layer runs a subscription the GraphQL layer did not: more work
//   - the GraphQL layer ran one the commit layer does not: a subscription that may miss
//     a change, which is what must not happen

// There is a poller for each namespace, and each is given every message: an account is
// paired with the other account of the same transaction given to the same poller.
type comparedKey struct {
	p  *Poller
	ts uint64
}

var comparison = struct {
	sync.Mutex
	pending map[comparedKey]compared
}{pending: make(map[comparedKey]compared)}

type compared struct {
	shadow  bool
	decided map[uint64]string
	at      time.Time
}

// Counters of the comparison, for a probe to read.
var (
	ComparedSame, ComparedMore, ComparedMissed atomic.Uint64
)

func (p *Poller) compare(msg *InvalidationMessage) {
	if msg.Change == nil || msg.Change.StartTs == 0 {
		return
	}
	decided := p.decisions(msg)
	ts := msg.Change.StartTs
	key := comparedKey{p: p, ts: ts}
	comparison.Lock()
	other, ok := comparison.pending[key]
	if !ok || other.shadow == msg.Shadow {
		comparison.pending[key] = compared{shadow: msg.Shadow, decided: decided, at: time.Now()}
		for k, v := range comparison.pending {
			if time.Since(v.at) > time.Minute {
				delete(comparison.pending, k)
			}
		}
		comparison.Unlock()
		return
	}
	delete(comparison.pending, key)
	comparison.Unlock()
	if len(decided) == 0 && len(other.decided) == 0 {
		// a poller with nothing either account would run: not worth a line
		ComparedSame.Add(1)
		return
	}

	graphql, commit := decided, other.decided
	if !msg.Shadow {
		graphql, commit = other.decided, decided
	}
	var more, missed []string
	for b, v := range commit {
		if _, ok := graphql[b]; !ok {
			more = append(more, bucketName(b)+":"+v)
		}
	}
	for b, v := range graphql {
		if _, ok := commit[b]; !ok {
			missed = append(missed, bucketName(b)+":"+v)
		}
	}
	sort.Strings(more)
	sort.Strings(missed)
	switch {
	case len(missed) > 0:
		ComparedMissed.Add(1)
		glog.Warningf("subscription compare: txn %d: the commit layer does not run %s, which the GraphQL layer did (commit runs %d, GraphQL %d)",
			ts, strings.Join(missed, " "), len(commit), len(graphql))
	case len(more) > 0:
		ComparedMore.Add(1)
		glog.Infof("subscription compare: txn %d: the commit layer also runs %s (commit runs %d, GraphQL %d)",
			ts, strings.Join(more, " "), len(commit), len(graphql))
	default:
		ComparedSame.Add(1)
		glog.V(2).Infof("subscription compare: txn %d: the same %d", ts, len(commit))
	}
}

func bucketName(b uint64) string {
	const digits = "0123456789abcdef"
	if b == 0 {
		return "0"
	}
	var out []byte
	for b > 0 {
		out = append([]byte{digits[b%16]}, out...)
		b /= 16
	}
	return string(out)
}

// decisions is what OnInvalidate would do with msg, for each subscription bucket it
// would not leave alone: "run" or "ask" (put the question to the store). It runs
// nothing. It follows OnInvalidate, narrow and narrowOne.
func (p *Poller) decisions(msg *InvalidationMessage) map[uint64]string {
	out := map[uint64]string{}
	holding, mentioning := p.dependencyReg.AffectedBuckets(msg.UIDs, msg.Types, msg.Predicates)
	if len(holding)+len(mentioning) == 0 {
		return out
	}
	p.RLock()
	defer p.RUnlock()
	affected := append([]uint64(nil), holding...)
	for _, b := range mentioning {
		if scopeRouting.Load() && !p.reaches(b, msg) {
			continue
		}
		affected = append(affected, b)
	}
	if !changeNarrowing.Load() {
		for _, b := range affected {
			if _, active := p.activePollers[b]; active {
				out[b] = "run"
			}
		}
		return out
	}
	today := make(map[uint64]struct{}, len(affected))
	for _, b := range affected {
		today[b] = struct{}{}
	}
	held := make(map[uint64]struct{}, len(holding))
	for _, b := range holding {
		held[b] = struct{}{}
	}
	for b, where := range p.bucketScope {
		_, mentioned := today[b]
		if msg.HasNamespace && where.hasNs && msg.Namespace != where.ns {
			if mentioned {
				out[b] = "run"
			}
			continue
		}
		if _, isHeld := held[b]; !isHeld && scopeRouting.Load() && !p.reaches(b, msg) {
			continue
		}
		bucket := b
		holds := func(uid string) bool { return p.dependencyReg.Holds(bucket, uid) }
		v, why, _, _ := where.page.decide(msg.Change, msg.Types, holds)
		root := ""
		if where.page != nil && where.page.shape != nil && where.page.shape.RootType != nil {
			root = where.page.shape.RootType.Name()
		}
		switch {
		case v == asToday && mentioned && where.page.untouched(msg.Change):
			// mentioned, but nothing it reads was written
		case v == asToday && mentioned:
			out[b] = "run(" + root + ": mentioned by " +
				strings.Join(p.dependencyReg.MentionsOf(b, msg.UIDs, msg.Types, msg.Predicates), ", ") + ")"
		case v == wake:
			out[b] = "run(" + root + ": " + why + ")"
		case v == ask:
			out[b] = "ask(" + root + ")"
		}
	}
	return out
}
