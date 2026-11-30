/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package subscription

import (
	"fmt"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/resolve"
)

// What one mutation costs the subscriptions of an alpha that it cannot have changed:
// 20,000 open subscriptions over 200 workspaces, a change in one of them that none of
// that workspace's subscriptions mention.
func BenchmarkAChangeAmongManySubscriptions(b *testing.B) {
	for _, n := range []int{2000, 20000} {
		p := &Poller{bucketScope: make(map[uint64]bucketScope), dependencyReg: NewDependencyRegistry(),
			activePollers: make(map[uint64]chan *TriggerPayload)}
		for i := 0; i < n; i++ {
			p.setScope(uint64(i+1), bucketScope{ns: uint64(i%200 + 2), hasNs: true, page: &page{}})
		}
		msg := &InvalidationMessage{Namespace: 7, HasNamespace: true, Types: []string{"Candidate"},
			Change: &resolve.Change{Kind: resolve.ChangeUpdate, Complete: true, Written: []string{"Candidate.summary"}}}
		none := map[uint64]struct{}{}
		b.Run(fmt.Sprintf("%d subscriptions", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				p.narrow(msg, none, none)
			}
		})
	}
}

// Putting a change only to the buckets of its namespace wakes the same buckets as
// putting it to every bucket did.
func TestAChangeIsPutToTheBucketsItCanReach(t *testing.T) {
	was := changeNarrowing.Load()
	changeNarrowing.Store(true)
	defer changeNarrowing.Store(was)

	build := func() *Poller {
		p := &Poller{bucketScope: make(map[uint64]bucketScope), dependencyReg: NewDependencyRegistry(),
			activePollers: make(map[uint64]chan *TriggerPayload)}
		for i := uint64(1); i <= 60; i++ {
			where := bucketScope{ns: i%3 + 7, hasNs: i%10 != 0}
			if i%4 != 0 {
				where.page = &page{}
			}
			p.setScope(i, where)
			p.activePollers[i] = make(chan *TriggerPayload, 4)
		}
		// a bucket filed twice keeps one entry, under where it was filed last
		p.setScope(5, bucketScope{ns: 8, hasNs: true, page: &page{}})
		p.setScope(5, bucketScope{ns: 7, hasNs: true, page: &page{}})
		p.dropScope(6)
		p.dropScope(6)
		return p
	}
	woken := func(p *Poller) map[uint64]int {
		out := map[uint64]int{}
		for id, ch := range p.activePollers {
			if n := len(ch); n > 0 {
				out[id] = n
			}
		}
		return out
	}
	msg := &InvalidationMessage{Namespace: 7, HasNamespace: true, Types: []string{"Candidate"},
		Change: &resolve.Change{Kind: resolve.ChangeUpdate, Complete: true, Written: []string{"Candidate.summary"}}}
	today := map[uint64]struct{}{}
	for i := uint64(1); i <= 60; i += 2 {
		today[i] = struct{}{}
	}
	held := map[uint64]struct{}{3: {}, 9: {}}

	byIndex := build()
	byIndex.narrow(msg, today, held)
	everyBucket := build()
	for id, where := range everyBucket.bucketScope {
		everyBucket.narrowOne(msg, id, where, today, held)
	}
	if got, want := woken(byIndex), woken(everyBucket); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("woken by index %v, by every bucket %v", got, want)
	}
	if len(woken(byIndex)) == 0 {
		t.Fatal("the case wakes nothing, so it shows nothing")
	}
	if _, there := byIndex.bucketsIn[8][5]; there {
		t.Fatal("bucket 5 is still filed under the namespace it left")
	}
	if _, there := byIndex.bucketScope[6]; there {
		t.Fatal("a dropped bucket is still there")
	}
}

// A write made in DQL reports nothing record by record. It wakes, by name, the
// subscriptions of its namespace that read what it wrote, and no others.
func TestAWriteMadeInDQLWakesTheSubscriptionsThatReadIt(t *testing.T) {
	p := &Poller{bucketScope: make(map[uint64]bucketScope), dependencyReg: NewDependencyRegistry(),
		activePollers: make(map[uint64]chan *TriggerPayload)}
	file := func(id, ns uint64, hasNs bool, reads ...string) {
		pg := &page{reads: set(reads...)}
		p.setScope(id, bucketScope{ns: ns, hasNs: hasNs, page: pg})
		p.activePollers[id] = make(chan *TriggerPayload, 4)
	}
	file(1, 7, true, "User.status")       // reads it, same namespace
	file(2, 7, true, "Candidate.summary") // reads something else
	file(3, 8, true, "User.status")       // reads it, another namespace
	file(4, 0, false, "User.status")      // reads it, namespace not known
	// a registered subscriber of bucket 5, filed under a type it mentions
	key := subKey{bucketID: 5, subID: 1}
	p.dependencyReg.subTypes[key] = map[string]struct{}{}
	p.dependencyReg.subUIDs[key] = map[string]struct{}{}
	p.dependencyReg.subPredicates[key] = map[string]struct{}{}
	p.dependencyReg.Mention(5, 1, set("Binding"))
	file(5, 7, true) // mentions a type a record was made of
	woken := func() (ids []uint64) {
		for id := uint64(1); id <= 5; id++ {
			if len(p.activePollers[id]) > 0 {
				<-p.activePollers[id]
				ids = append(ids, id)
			}
		}
		return ids
	}
	at := func(w *resolve.CommittedWrites) *InvalidationMessage {
		return &InvalidationMessage{Namespace: 7, HasNamespace: true, Writes: w}
	}

	p.OnInvalidate(at(&resolve.CommittedWrites{Names: []string{"User.status", "Binding"}, DQL: true}))
	if got := fmt.Sprint(woken()); got != "[1 4 5]" {
		t.Fatalf("woken %s, want [1 4 5]", got)
	}
	// written by a GraphQL mutation: it reported itself record by record already
	p.OnInvalidate(at(&resolve.CommittedWrites{Names: []string{"User.status"}}))
	if got := woken(); len(got) != 0 {
		t.Fatalf("woken %v by a GraphQL mutation's note", got)
	}
	// a write that could not be named wakes every subscription it can reach
	p.OnInvalidate(at(&resolve.CommittedWrites{All: true, DQL: true}))
	if got := fmt.Sprint(woken()); got != "[1 2 4 5]" {
		t.Fatalf("woken %s, want [1 2 4 5]", got)
	}
}
