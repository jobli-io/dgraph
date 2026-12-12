/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

// A group holds candidates through an edge with an inverse, and files and links through
// edges with none: the three ways @cascadeDelete(onlyIfOrphan: true) finds what still
// holds a record.
const orphanResolveSchema = `
	type Group {
		id: ID!
		name: String
		hasCandidate: [Candidate] @cascadeDelete(onlyIfOrphan: true) @hasInverse(field: inGroup)
		hasFile: [File] @cascadeDelete(onlyIfOrphan: true)
		hasLink: [Link] @cascadeDelete(onlyIfOrphan: true, onlyIfOrphanScope: "all")
	}
	type Candidate {
		id: ID!
		name: String
		inGroup: [Group]
	}
	type File {
		id: ID!
		name: String
	}
	type Link {
		id: ID!
		name: String
	}`

func TestOrphansAreFoundOnceAnEdge(t *testing.T) {
	sch := test.LoadSchemaFromString(t, orphanResolveSchema)
	group := softDeleteMutation(t, sch, `mutation { deleteGroup(filter: {id: ["0x1", "0x2"]}) { numUids } }`).MutatedType()

	executor := &softFakeExecutor{answers: []string{
		// what the two groups hold
		`{"q": [
			{"uid": "0x1",
				"Group.hasCandidate": [{"uid": "0xa"}, {"uid": "0xb"}, {"uid": "0xc"}],
				"Group.hasFile": [{"uid": "0xf1"}, {"uid": "0xf2"}],
				"Group.hasLink": [{"uid": "0xe1"}, {"uid": "0xe2"}]},
			{"uid": "0x2", "Group.hasCandidate": [{"uid": "0xb"}]}]}`,
		// the candidates' groups: 0xa is in the first only, 0xb in the two being deleted,
		// 0xc in the first and in one that stays
		`{"q": [
			{"uid": "0xa", "holder": [{"uid": "0x1"}]},
			{"uid": "0xb", "holder": [{"uid": "0x1"}, {"uid": "0x2"}]},
			{"uid": "0xc", "holder": [{"uid": "0x1"}, {"uid": "0x3"}]}]}`,
		// the files another group still holds
		`{"q": [{"uid": "0xf2"}]}`,
		// the links anything else still holds: none
		`{}`,
		// what the candidates that go are tied to: only groups that go too
		`{"q": [{"uid": "0xa", "r0": [{"uid": "0x1"}]}, {"uid": "0xb", "r0": [{"uid": "0x1"}, {"uid": "0x2"}]}]}`,
	}}
	deletes, err := CascadeDeleteCollector(context.Background(), executor, schema.AuthCtx{}, group,
		[]string{"0x1", "0x2"}, nil)
	require.NoError(t, err)

	// one query for what the groups hold, then one an edge, however many records it
	// holds; and one for what the records that go are tied to, where their type has an
	// inverse to untie (a file and a link have none)
	require.Len(t, executor.asked, 5)
	require.Equal(t, "{ q(func: uid(0xa, 0xb)) { uid r0: Candidate.inGroup { uid } } }", executor.asked[4].Query)
	require.Equal(t,
		"{ q(func: uid(0xa, 0xb, 0xc)) { uid holder: Candidate.inGroup { uid } } }",
		executor.asked[1].Query)
	require.Equal(t,
		"{ var(func: type(Group)) @filter(NOT uid(0x1, 0x2)) { held as Group.hasFile @filter(uid(0xf1, 0xf2)) } "+
			"q(func: uid(held)) { uid } }",
		executor.asked[2].Query)
	require.Equal(t,
		"{ var(func: has(Group.hasLink)) @filter(NOT uid(0x1, 0x2)) { held as Group.hasLink @filter(uid(0xe1, 0xe2)) } "+
			"q(func: uid(held)) { uid } }",
		executor.asked[3].Query)

	b, err := json.Marshal(deletes)
	require.NoError(t, err)
	// 0xb goes: both of its groups are being deleted. 0xc and 0xf2 stay with what holds them.
	require.JSONEq(t, `[{"uid": "0xa"}, {"uid": "0xb"}, {"uid": "0xf1"}, {"uid": "0xe1"}, {"uid": "0xe2"}]`, string(b))
}

func TestOrphansAreAskedForInBatches(t *testing.T) {
	sch := test.LoadSchemaFromString(t, orphanResolveSchema)
	group := softDeleteMutation(t, sch, `mutation { deleteGroup(filter: {id: ["0x1"]}) { numUids } }`).MutatedType()

	held := make([]string, 0, orphanBatch+5)
	for i := 0; i < orphanBatch+5; i++ {
		held = append(held, fmt.Sprintf(`{"uid": "0x%x"}`, 0x1000+i))
	}
	executor := &softFakeExecutor{answers: []string{
		`{"q": [{"uid": "0x1", "Group.hasCandidate": [` + strings.Join(held, ", ") + `]}]}`,
		// the first batch: one candidate is in a group that stays
		`{"q": [{"uid": "0x1000", "holder": [{"uid": "0x1"}, {"uid": "0x9"}]}]}`,
		// the second batch: none is
		`{"q": []}`,
	}}
	deletes, err := CascadeDeleteCollector(context.Background(), executor, schema.AuthCtx{}, group, []string{"0x1"}, nil)
	require.NoError(t, err)

	// the two batches of the orphan check, then the two of what the candidates are tied to
	require.Len(t, executor.asked, 5)
	require.Equal(t, orphanBatch, strings.Count(executor.asked[1].Query, "0x"))
	require.Equal(t, 5, strings.Count(executor.asked[2].Query, "0x"))
	require.Len(t, deletes, orphanBatch+4)
}

// A record reached over an edge to an interface is untied by the fields of its own type.
func TestARecordReachedThroughAnInterfaceIsUntied(t *testing.T) {
	sch := test.LoadSchemaFromString(t, `
	type Step {
		id: ID!
		name: String
		action: Action @cascadeDelete @hasInverse(field: forStep)
	}
	interface Action {
		id: ID!
		forStep: Step
	}
	type Email implements Action {
		subject: String
		template: Template @hasInverse(field: usedBy)
	}
	type Hook implements Action {
		url: String
	}
	type Template {
		id: ID!
		name: String
		usedBy: [Email]
	}`)
	step := softDeleteMutation(t, sch, `mutation { deleteStep(filter: {id: ["0x1"]}) { numUids } }`).MutatedType()

	executor := &softFakeExecutor{answers: []string{
		// the step's action
		`{"q": [{"uid": "0x1", "Step.action": {"uid": "0x5"}}]}`,
		// what the action is tied to: its step, which goes, and a template, which stays
		`{"q": [{"uid": "0x5", "r0": {"uid": "0x1"}, "r1": {"uid": "0x9"}}]}`,
	}}
	deletes, err := CascadeDeleteCollector(context.Background(), executor, schema.AuthCtx{}, step, []string{"0x1"}, nil)
	require.NoError(t, err)
	require.Len(t, executor.asked, 2)
	require.Equal(t, "{ q(func: uid(0x5)) { uid r0: Action.forStep { uid } r1: Email.template { uid } } }",
		executor.asked[1].Query)

	b, err := json.Marshal(deletes)
	require.NoError(t, err)
	require.JSONEq(t, `[{"uid": "0x5"}, {"uid": "0x9", "Template.usedBy": [{"uid": "0x5"}]}]`, string(b))
}
