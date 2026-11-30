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

// A message from the commit layer, for a write made in DQL, decides as a GraphQL
// mutation's did: a subscription is run if it holds a record written on a predicate it
// reads, and left alone otherwise.
func TestACommitLayerMessageIsNarrowed(t *testing.T) {
	was, wasRouting := changeNarrowing.Load(), scopeRouting.Load()
	changeNarrowing.Store(true)
	scopeRouting.Store(true) // as a deployment runs
	defer func() { changeNarrowing.Store(was); scopeRouting.Store(wasRouting) }()

	p := &Poller{bucketScope: make(map[uint64]bucketScope), dependencyReg: NewDependencyRegistry(),
		activePollers: make(map[uint64]chan *TriggerPayload)}
	notes := pageOf(t, notesOfOwner)
	other := pageOf(t, notesOfOwner)
	file := func(id, ns uint64, pg *page, holds string) {
		key := subKey{bucketID: id, subID: 1}
		p.dependencyReg.subTypes[key] = map[string]struct{}{}
		p.dependencyReg.subUIDs[key] = map[string]struct{}{}
		p.dependencyReg.subPredicates[key] = map[string]struct{}{}
		p.dependencyReg.Mention(id, 1, set("Note"))
		if holds != "" {
			p.dependencyReg.addUIDDep(key, holds)
		}
		p.setScope(id, bucketScope{ns: ns, hasNs: true, page: pg})
		p.activePollers[id] = make(chan *TriggerPayload, 4)
	}
	file(1, 7, notes, "0x51")                   // holds the note written
	file(2, 7, other, "0x99")                   // holds another note
	file(3, 8, pageOf(t, notesOfOwner), "0x77") // another workspace's notes panel
	woken := func() (ids []uint64) {
		for id := uint64(1); id <= 3; id++ {
			if len(p.activePollers[id]) > 0 {
				<-p.activePollers[id]
				ids = append(ids, id)
			}
		}
		return ids
	}
	msg := &InvalidationMessage{Namespace: 7, HasNamespace: true, UIDs: []string{"0x51"},
		Types: []string{"Note"}, Predicates: []string{"Note.text"},
		Change: &resolve.Change{Kind: resolve.ChangeUpdate, Complete: true, Written: []string{"Note.text"},
			Subjects: map[string][]string{"0x51": {"Note.text"}}}}
	p.OnInvalidate(msg)
	if got := fmt.Sprint(woken()); got != "[1]" {
		t.Fatalf("woken %s, want [1]", got)
	}
}

// The comparison of the two accounts of one transaction: the same, or the commit
// layer runs more, or it misses one the GraphQL layer ran.
func TestTheTwoAccountsAreCompared(t *testing.T) {
	p := &Poller{bucketScope: make(map[uint64]bucketScope), dependencyReg: NewDependencyRegistry(),
		activePollers: make(map[uint64]chan *TriggerPayload)}
	for id := uint64(1); id <= 2; id++ {
		key := subKey{bucketID: id, subID: 1}
		p.dependencyReg.subTypes[key] = map[string]struct{}{}
		p.dependencyReg.subUIDs[key] = map[string]struct{}{}
		p.dependencyReg.subPredicates[key] = map[string]struct{}{}
		p.setScope(id, bucketScope{ns: 7, hasNs: true})
		p.activePollers[id] = make(chan *TriggerPayload, 4)
	}
	p.dependencyReg.Mention(1, 1, set("Note"))
	p.dependencyReg.Mention(2, 1, set("Job"))
	account := func(ts uint64, shadow bool, types ...string) *InvalidationMessage {
		return &InvalidationMessage{Namespace: 7, HasNamespace: true, Types: types, Shadow: shadow,
			Change: &resolve.Change{StartTs: ts}}
	}
	same, more, missed := ComparedSame.Load(), ComparedMore.Load(), ComparedMissed.Load()

	p.compare(account(1, true, "Note"))
	p.compare(account(1, false, "Note"))
	p.compare(account(2, false, "Note", "Job"))
	p.compare(account(2, true, "Note"))
	p.compare(account(3, true, "Note", "Job"))
	p.compare(account(3, false, "Job"))

	if ComparedSame.Load()-same != 1 || ComparedMore.Load()-more != 1 || ComparedMissed.Load()-missed != 1 {
		t.Fatalf("same %d, more %d, missed %d; want 1 each",
			ComparedSame.Load()-same, ComparedMore.Load()-more, ComparedMissed.Load()-missed)
	}
	for _, ch := range p.activePollers {
		if len(ch) != 0 {
			t.Fatal("comparing ran a subscription")
		}
	}
}

// A page the store has to work out the rules of is left alone when nothing it reads was
// written, and run when something it reads was, or a record of a type it shows was made.
func TestAPageThatCannotBeNarrowedIsLeftAloneWhenNothingItReadsWasWritten(t *testing.T) {
	pg := pageOf(t, notesOfOwner, "Conversation.participants")
	pg.ruled = true
	update := func(written ...string) *resolve.Change {
		// written on a record that was there
		return &resolve.Change{Kind: resolve.ChangeUpdate, Complete: true, Written: written,
			Subjects: map[string][]string{"0x99": written}}
	}
	if !pg.untouched(update("Recordable.createdBy", "Task.title")) {
		t.Fatal("nothing it reads was written: it can be left alone")
	}
	if pg.untouched(update("Note.text")) {
		t.Fatal("its GraphQL reads Note.text")
	}
	if pg.untouched(update("Conversation.participants")) {
		t.Fatal("a rule of it read Conversation.participants")
	}
	made := update("Task.title")
	made.NewTypes = []string{"Note"}
	if pg.untouched(made) {
		t.Fatal("a note was made: a list of notes can gain it")
	}
	if pg.untouched(&resolve.Change{Kind: resolve.ChangeDelete, Complete: false}) {
		t.Fatal("whole records deleted: what was deleted cannot be named")
	}
	custom := pageOf(t, notesOfOwner)
	custom.shape.Plain = false
	if custom.untouched(update("Task.title")) {
		t.Fatal("a page not understood field by field is never left alone")
	}
	// a task made with the shared predicates a note page also reads: not a note
	task := &resolve.Change{Kind: resolve.ChangeAdd, Complete: true, Written: []string{"Note.text", "Task.title"},
		New: []string{"0x50"}, NewTypes: []string{"Task"}}
	if !pg.untouched(task) {
		t.Fatal("what was written on a new task cannot change a page of notes")
	}
	unnamed := update("Note.text")
	unnamed.Complete, unnamed.Subjects = false, nil
	if pg.untouched(unnamed) {
		t.Fatal("records not named: every predicate written counts")
	}
	fresh := pageOf(t, notesOfOwner)
	fresh.ran = false
	if fresh.untouched(update("Task.title")) {
		t.Fatal("a page that has not run has read nothing yet")
	}
}
