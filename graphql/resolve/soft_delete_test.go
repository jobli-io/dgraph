/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/stretchr/testify/require"
)

// The shape the directives are for: an interface that declares the fields, a company
// that owns jobs, a job and a candidate that both own an application, and a contact
// that is tied to a company without being owned by it. The time and the unit are
// written by defaults of the schema's own; the engine copies them to what is owned.
const softDeleteResolveSchema = `
	interface Record @softDelete(flag: "deleted", at: "deletedAt", unit: "inDeletion", picked: "deletedDirectly", limit: 3) {
		id: ID!
		deleted: Boolean @search
		deletedAt: DateTime @default(update: {expr: "input.deleted == true ? '2026-01-02T03:04:05Z' : nil"})
		deletedDirectly: Boolean
		inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted == true && input.inDeletion == nil ? {} : nil"})
	}
	type Deletion {
		id: ID!
		note: String
		hasRecord: [Record]
	}
	type Company implements Record @softDelete(required: true) {
		name: String
		hasJob: [Job] @cascadeDelete(soft: true, authMode: "enforce") @hasInverse(field: forCompany)
		hasContact: [Contact] @hasInverse(field: forCompany)
	}
	type Job implements Record @softDelete(required: true) {
		title: String
		forCompany: Company
		hasApplication: [Application] @cascadeDelete(soft: true) @hasInverse(field: forJob)
	}
	type Candidate implements Record {
		name: String
		hasApplication: [Application] @cascadeDelete(soft: true)
	}
	type Application implements Record {
		note: String
		forJob: Job
		hasCandidate: Candidate! @hasInverse(field: hasApplication)
	}
	type Contact implements Record {
		name: String
		forCompany: [Company]
	}
	type Folder {
		id: ID!
		hasCompany: [Company] @cascadeDelete
	}`

func softDeleteMutation(t *testing.T, sch schema.Schema, gql string) schema.Mutation {
	t.Helper()
	op, err := sch.Operation(&schema.Request{Query: gql})
	require.NoError(t, err)
	return test.GetMutation(t, op)
}

// rewriteSoft rewrites one mutation and returns its rewriter and its one upsert.
func rewriteSoft(t *testing.T, sch schema.Schema, gql string) (MutationRewriter, schema.Mutation, *UpsertMutation) {
	t.Helper()
	mut := softDeleteMutation(t, sch, gql)
	var rw MutationRewriter
	switch mut.MutationType() {
	case schema.DeleteMutation:
		rw = NewDeleteRewriter()
	case schema.UpdateMutation:
		rw = NewUpdateRewriter()
	default:
		rw = NewAddRewriter()
	}
	_, _, err := rw.RewriteQueries(context.Background(), mut)
	require.NoError(t, err)
	upserts, err := rw.Rewrite(context.Background(), mut, map[string]string{})
	require.NoError(t, err)
	require.NotEmpty(t, upserts)
	return rw, mut, upserts[0]
}

func softMutations(t *testing.T, u *UpsertMutation) (sets []string, deletes []string, conds []string) {
	t.Helper()
	for _, m := range u.Mutations {
		sets = append(sets, string(m.SetJson))
		deletes = append(deletes, string(m.DeleteJson))
		conds = append(conds, m.Cond)
	}
	return
}

// softFakeExecutor answers each query it is sent with the next of its answers, and keeps
// what it was asked.
type softFakeExecutor struct {
	answers []string
	asked   []*dgoapi.Request
}

func (f *softFakeExecutor) Execute(ctx context.Context, req *dgoapi.Request, field schema.Field) (*dgoapi.Response, error) {
	f.asked = append(f.asked, req)
	answer := "{}"
	if len(f.answers) > 0 {
		answer, f.answers = f.answers[0], f.answers[1:]
	}
	return &dgoapi.Response{Json: []byte(answer)}, nil
}

func (f *softFakeExecutor) CommitOrAbort(ctx context.Context, tc *dgoapi.TxnContext) (*dgoapi.TxnContext, error) {
	return tc, nil
}

func softResult(t *testing.T, js string) map[string]interface{} {
	t.Helper()
	var result map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(js), &result))
	return result
}

func TestSoftDeleteTakesWhatIsOwned(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	rw, _, upsert := rewriteSoft(t, sch,
		`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {deleted: true}}) { numUids } }`)

	require.Equal(t, `query {
  x as updateCompany(func: uid(0x1)) @filter(type(Company)) {
    uid
    dgraph.type
  }
  softDeleteAlready(func: uid(x)) @filter(eq(Record.deleted, true)) {
    uid
  }
  var(func: uid(x)) {
    softOwned1 as Company.hasJob @filter(NOT (eq(Record.deleted, true))) {
      softOwned2 as Job.hasApplication @filter(NOT (eq(Record.deleted, true)))
    }
  }
  softDeleteOwned_1(func: uid(softOwned1), first: 4) {
    uid
  }
  softDeleteOwned_2(func: uid(softOwned2), first: 4) {
    uid
  }
}`, dgraph.AsString(upsert.Query))

	sets, _, conds := softMutations(t, upsert)
	require.Len(t, sets, 4)
	// each owned edge is written only if it found a record: a set that names an empty
	// variable makes a new node
	// and every mutation, the update's own included, is held to the limit of 3: past it
	// nothing is written
	limit := " AND le(len(softOwned1), 3) AND le(len(softOwned2), 3))"
	require.Equal(t, []string{
		"@if(gt(len(x), 0)" + limit,
		"@if(gt(len(x), 0)" + limit,
		"@if(gt(len(x), 0) AND gt(len(softOwned1), 0)" + limit,
		"@if(gt(len(x), 0) AND gt(len(softOwned2), 0)" + limit,
	}, conds)
	// the update's own record: the flag it was given, and the time and the unit the
	// schema's defaults gave it
	require.JSONEq(t, `{
		"uid": "uid(x)",
		"Record.deleted": true,
		"Record.deletedAt": "2026-01-02T03:04:05Z",
		"Record.inDeletion": {"uid": "_:Deletion_2", "dgraph.type": ["Deletion"], "Deletion.hasRecord": [{"uid": "uid(x)"}]}
	}`, sets[0])
	// the record the delete named is marked as picked
	require.JSONEq(t, `{"uid": "uid(x)", "Record.deletedDirectly": true}`, sets[1])
	// what it owns: the same flag, time and unit, and no mark
	require.JSONEq(t, `[
		{"uid": "uid(softOwned1)", "Record.deleted": true, "Record.deletedAt": "2026-01-02T03:04:05Z",
		 "Record.inDeletion": {"uid": "_:Deletion_2"}},
		{"uid": "_:Deletion_2", "Deletion.hasRecord": [{"uid": "uid(softOwned1)"}]}
	]`, sets[2])
	require.JSONEq(t, `[
		{"uid": "uid(softOwned2)", "Record.deleted": true, "Record.deletedAt": "2026-01-02T03:04:05Z",
		 "Record.inDeletion": {"uid": "_:Deletion_2"}},
		{"uid": "_:Deletion_2", "Deletion.hasRecord": [{"uid": "uid(softOwned2)"}]}
	]`, sets[3])

	plan := rw.(softDeletePlanner).SoftDeletePlan()
	require.NotNil(t, plan)
	require.True(t, plan.setting)

	t.Run("the records that went are told by type", func(t *testing.T) {
		result := softResult(t, `{
			"updateCompany": [{"uid": "0x1"}],
			"softDeleteOwned_1": [{"uid": "0x2"}, {"uid": "0x3"}],
			"softDeleteOwned_2": [{"uid": "0x4"}]}`)
		require.Equal(t, map[string][]string{"Job": {"0x2", "0x3"}, "Application": {"0x4"}},
			softDeletedWith(rw, result))
		require.NoError(t, plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{}, result))
	})

	t.Run("a record already deleted is refused", func(t *testing.T) {
		err := plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
			softResult(t, `{"softDeleteAlready": [{"uid": "0x1"}]}`))
		require.EqualError(t, err, "Company 0x1 is already deleted")
	})

	t.Run("more than the limit is refused", func(t *testing.T) {
		err := plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{}, softResult(t, `{
			"softDeleteOwned_1": [{"uid": "0x2"}, {"uid": "0x3"}],
			"softDeleteOwned_2": [{"uid": "0x4"}, {"uid": "0x5"}]}`))
		require.EqualError(t, err,
			"Company cannot be deleted in one step: 4 records would go with it, and the limit is 3")
	})

	t.Run("far more than the limit is refused from what the capped answer shows", func(t *testing.T) {
		err := plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{}, softResult(t, `{
			"softDeleteOwned_1": [{"uid": "0x2"}, {"uid": "0x3"}, {"uid": "0x4"}, {"uid": "0x5"}]}`))
		require.EqualError(t, err,
			"Company cannot be deleted in one step: more than 3 records would go with it, and the limit is 3")
	})
}

func TestSoftDeleteOfARecordThatOwnsNothing(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	_, _, upsert := rewriteSoft(t, sch,
		`mutation { updateContact(input: {filter: {id: ["0x1"]}, set: {deleted: true}}) { numUids } }`)
	sets, _, _ := softMutations(t, upsert)
	// its own record, and the mark of having been picked
	require.Len(t, sets, 2)
	require.JSONEq(t, `{"uid": "uid(x)", "Record.deletedDirectly": true}`, sets[1])
	require.Contains(t, dgraph.AsString(upsert.Query), "softDeleteAlready(func: uid(x))")
	require.NotContains(t, dgraph.AsString(upsert.Query), "softOwned")
}

func TestAnUpdateThatLeavesTheFlagAloneIsAsItWas(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	rw, _, upsert := rewriteSoft(t, sch,
		`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {name: "Acme"}}) { numUids } }`)
	require.Nil(t, rw.(softDeletePlanner).SoftDeletePlan())
	require.Len(t, upsert.Mutations, 1)
	require.NotContains(t, dgraph.AsString(upsert.Query), "soft")
}

func TestRestoreIsHeldToItsOwners(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	rw, _, upsert := rewriteSoft(t, sch,
		`mutation { updateApplication(input: {filter: {id: ["0x9"]}, set: {deleted: false}}) { numUids } }`)

	require.Equal(t, `query {
  x as updateApplication(func: uid(0x9)) @filter(type(Application)) {
    uid
    dgraph.type
  }
  softDeleteOwner_1(func: uid(x)) @filter(eq(Record.deleted, true)) @cascade {
    uid
    Application.hasCandidate @filter(eq(Record.deleted, true)) {
      uid
    }
  }
  softDeleteOwner_2(func: uid(x)) @filter(eq(Record.deleted, true)) @cascade {
    uid
    Application.forJob @filter(eq(Record.deleted, true)) {
      uid
    }
  }
  var(func: uid(x)) {
    softUnit as Record.inDeletion
  }
  softDeleteUnits(func: uid(softUnit)) {
    uid
  }
}`, dgraph.AsString(upsert.Query))

	sets, deletes, conds := softMutations(t, upsert)
	require.Len(t, sets, 2)
	require.Equal(t, "@if(gt(len(x), 0))", conds[1])
	require.JSONEq(t, `{"uid": "uid(x)", "Record.deleted": false}`, sets[0])
	// the stamps come off with the flag, and the unit lets go of the record
	require.JSONEq(t, `[
		{"uid": "uid(x)", "Record.deletedAt": null, "Record.deletedDirectly": null, "Record.inDeletion": null},
		{"uid": "uid(softUnit)", "Deletion.hasRecord": [{"uid": "uid(x)"}]}
	]`, deletes[1])

	plan := rw.(softDeletePlanner).SoftDeletePlan()
	require.True(t, plan.clearing)
	require.NoError(t, plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
		softResult(t, `{"updateApplication": [{"uid": "0x9"}]}`)))

	err := plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
		softResult(t, `{"softDeleteOwner_1": [{"uid": "0x9", "Application.hasCandidate": {"uid": "0x7"}}]}`))
	require.EqualError(t, err,
		"Application 0x9 cannot be restored while its hasCandidate is deleted: restore the Candidate first")
}

func TestDeleteForGoodNeedsTheFlag(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)

	t.Run("a type marked required", func(t *testing.T) {
		_, mut, upsert := rewriteSoft(t, sch, `mutation { deleteCompany(filter: {id: ["0x1"]}) { numUids } }`)
		query := dgraph.AsString(upsert.Query)
		require.Contains(t, query, "softUnflagged as var(func: uid(x)) @filter(NOT (eq(Record.deleted, true)))")
		require.Contains(t, query, "softDeleteUnflagged(func: uid(softUnflagged))")
		require.Equal(t, "@if(eq(len(softUnflagged), 0))", upsert.Mutations[0].Cond)

		require.NoError(t, checkDeleteOfUnflagged(mut.MutatedType(), softResult(t, `{"deleteCompany": [{"uid": "0x1"}]}`)))
		require.EqualError(t,
			checkDeleteOfUnflagged(mut.MutatedType(), softResult(t, `{"softDeleteUnflagged": [{"uid": "0x1"}]}`)),
			"Company 0x1 cannot be deleted for good while it is not deleted: call trashCompany first")
	})

	t.Run("a type that is not is deleted as before", func(t *testing.T) {
		_, _, upsert := rewriteSoft(t, sch, `mutation { deleteContact(filter: {id: ["0x1"]}) { numUids } }`)
		require.NotContains(t, dgraph.AsString(upsert.Query), "softUnflagged")
		require.Empty(t, upsert.Mutations[0].Cond)
	})
}

// A restore or a delete for good reads the units of the records it names, and once it
// has committed the units that hold nothing are removed with the unit type's own delete.
func TestAUnitLeftEmptyIsRemoved(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)

	_, _, upsert := rewriteSoft(t, sch, `mutation { deleteContact(filter: {id: ["0x1"]}) { numUids } }`)
	require.Contains(t, dgraph.AsString(upsert.Query),
		"  var(func: uid(x)) {\n    softUnit as Record.inDeletion\n  }\n  softDeleteUnits(func: uid(softUnit)) {\n    uid\n  }")
	_, _, upsert = rewriteSoft(t, sch, `mutation { restoreContact(filter: {id: ["0x1"]}) { numUids } }`)
	require.Contains(t, dgraph.AsString(upsert.Query), "softDeleteUnits(func: uid(softUnit)) {\n    uid\n  }")

	mut := softDeleteMutation(t, sch, `mutation { restoreContact(filter: {id: ["0x1"]}) { numUids } }`)

	t.Run("the one that holds nothing is deleted, the one that holds a record is not asked for", func(t *testing.T) {
		// of the two units the records left, 0x21 still holds a record
		ex := &softFakeExecutor{answers: []string{`{"softDeleteUnits": [{"uid": "0x20"}]}`}}
		removeEmptiedUnits(context.Background(), mut, ex,
			softResult(t, `{"softDeleteUnits": [{"uid": "0x20"}, {"uid": "0x21"}]}`))
		require.GreaterOrEqual(t, len(ex.asked), 2)
		require.Equal(t, "query {\n  softDeleteUnits(func: uid(0x20, 0x21)) @filter(NOT has(Deletion.hasRecord)) {\n    uid\n  }\n}",
			ex.asked[0].Query)
		require.True(t, ex.asked[0].ReadOnly)
		require.Contains(t, ex.asked[1].Query, "x as deleteDeletion(func: uid(0x20)) @filter(type(Deletion))")
		require.NotContains(t, ex.asked[1].Query, "0x21")
	})

	t.Run("no unit is left empty: nothing is deleted", func(t *testing.T) {
		ex := &softFakeExecutor{answers: []string{`{"softDeleteUnits": []}`}}
		removeEmptiedUnits(context.Background(), mut, ex, softResult(t, `{"softDeleteUnits": [{"uid": "0x20"}]}`))
		require.Len(t, ex.asked, 1)
	})

	t.Run("the records were in no unit: nothing is asked", func(t *testing.T) {
		ex := &softFakeExecutor{}
		removeEmptiedUnits(context.Background(), mut, ex, softResult(t, `{"restoreContact": [{"uid": "0x1"}]}`))
		require.Empty(t, ex.asked)
	})

	t.Run("an answer that is not an id is not put in a query", func(t *testing.T) {
		ex := &softFakeExecutor{}
		removeEmptiedUnits(context.Background(), mut, ex, softResult(t, `{"softDeleteUnits": [{"uid": "0x1)) { uid } q(func: uid(0x2"}]}`))
		require.Empty(t, ex.asked)
	})
}

func TestARecordIsNotTiedToADeletedOwner(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	txn := &dgoapi.Response{Txn: &dgoapi.TxnContext{StartTs: 42}, Uids: map[string]string{"Application_1": "0x9"}}

	t.Run("a new record under a deleted owner is refused", func(t *testing.T) {
		mut := softDeleteMutation(t, sch,
			`mutation { addApplication(input: [{note: "n", hasCandidate: {id: "0x7"}, forJob: {id: "0x5"}}]) { numUids } }`)
		executor := &softFakeExecutor{answers: []string{
			`{"softOwnerCheck_2": [{"uid": "0x9", "Application.forJob": {"uid": "0x5"}}]}`}}
		err := checkSoftOwners(context.Background(), mut, executor, NewAddRewriter(), txn,
			map[string]schema.Type{"Application_1": mut.MutatedType()}, nil)
		require.EqualError(t, err, "Application 0x9 cannot be tied to a deleted Job (forJob)")

		require.Len(t, executor.asked, 1)
		require.Equal(t, uint64(42), executor.asked[0].StartTs, "read inside the mutation's transaction")
		require.False(t, executor.asked[0].ReadOnly)
		require.Equal(t, `query {
  softOwnerCheck_1(func: uid(0x9)) @filter(NOT (eq(Record.deleted, true))) @cascade {
    uid
    Application.hasCandidate @filter(eq(Record.deleted, true)) {
      uid
    }
  }
  softOwnerCheck_2(func: uid(0x9)) @filter(NOT (eq(Record.deleted, true))) @cascade {
    uid
    Application.forJob @filter(eq(Record.deleted, true)) {
      uid
    }
  }
}`, executor.asked[0].Query)
	})

	t.Run("a new record under live owners passes", func(t *testing.T) {
		mut := softDeleteMutation(t, sch,
			`mutation { addApplication(input: [{note: "n", hasCandidate: {id: "0x7"}}]) { numUids } }`)
		executor := &softFakeExecutor{}
		require.NoError(t, checkSoftOwners(context.Background(), mut, executor, NewAddRewriter(), txn,
			map[string]schema.Type{"Application_1": mut.MutatedType()}, nil))
		require.Len(t, executor.asked, 1)
	})

	t.Run("an update that writes no owner asks nothing", func(t *testing.T) {
		mut := softDeleteMutation(t, sch,
			`mutation { updateApplication(input: {filter: {id: ["0x9"]}, set: {note: "x"}}) { numUids } }`)
		executor := &softFakeExecutor{}
		require.NoError(t, checkSoftOwners(context.Background(), mut, executor, NewUpdateRewriter(),
			&dgoapi.Response{Txn: &dgoapi.TxnContext{StartTs: 42}}, nil,
			softResult(t, `{"updateApplication": [{"uid": "0x9"}]}`)))
		require.Empty(t, executor.asked)
	})

	t.Run("a record of a type no one owns asks nothing", func(t *testing.T) {
		mut := softDeleteMutation(t, sch, `mutation { addContact(input: [{name: "c"}]) { numUids } }`)
		executor := &softFakeExecutor{}
		require.NoError(t, checkSoftOwners(context.Background(), mut, executor, NewAddRewriter(),
			&dgoapi.Response{Txn: &dgoapi.TxnContext{StartTs: 42}, Uids: map[string]string{"Contact_1": "0x3"}},
			map[string]schema.Type{"Contact_1": mut.MutatedType()}, nil))
		require.Empty(t, executor.asked)
	})

	t.Run("a record moved under a deleted owner is refused", func(t *testing.T) {
		mut := softDeleteMutation(t, sch,
			`mutation { updateJob(input: {filter: {id: ["0x5"]}, set: {forCompany: {id: "0x1"}}}) { numUids } }`)
		executor := &softFakeExecutor{answers: []string{
			`{"softOwnerCheck_1": [{"uid": "0x5", "Job.forCompany": {"uid": "0x1"}}]}`}}
		err := checkSoftOwners(context.Background(), mut, executor, NewUpdateRewriter(),
			&dgoapi.Response{Txn: &dgoapi.TxnContext{StartTs: 42}}, nil,
			softResult(t, `{"updateJob": [{"uid": "0x5"}]}`))
		require.EqualError(t, err, "Job 0x5 cannot be tied to a deleted Company (forCompany)")
	})

	t.Run("a record added to a deleted owner from the owner's side is refused", func(t *testing.T) {
		mut := softDeleteMutation(t, sch,
			`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {hasJob: [{id: "0x5"}]}}) { numUids } }`)
		executor := &softFakeExecutor{answers: []string{
			`{"softOwnerCheck_1": [{"uid": "0x1", "Company.hasJob": [{"uid": "0x5"}]}]}`}}
		err := checkSoftOwners(context.Background(), mut, executor, NewUpdateRewriter(),
			&dgoapi.Response{Txn: &dgoapi.TxnContext{StartTs: 42}}, nil,
			softResult(t, `{"updateCompany": [{"uid": "0x1"}]}`))
		require.EqualError(t, err, "Company 0x1 is deleted: a Job cannot be added to it")
		require.Contains(t, executor.asked[0].Query,
			"Company.hasJob @filter(NOT (eq(Record.deleted, true))) (first: 1)")
	})
}

func TestDeleteForGoodTakesOwnedRecordsOnlyOnceDeleted(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	company := softDeleteMutation(t, sch, `mutation { deleteCompany(filter: {id: ["0x1"]}) { numUids } }`).MutatedType()

	t.Run("a live owned record stops the delete", func(t *testing.T) {
		executor := &softFakeExecutor{answers: []string{
			`{"q": [{"uid": "0x1", "Company.hasJob": [{"uid": "0x5", "softDeleteFlag": true}, {"uid": "0x6"}]}]}`}}
		_, err := CascadeDeleteCollector(context.Background(), executor, schema.AuthCtx{}, company, []string{"0x1"}, nil)
		require.EqualError(t, err,
			"Company cannot be deleted for good while a Job it owns, or that something it owns owns, is not deleted")
		require.Contains(t, executor.asked[0].Query, "Company.hasJob { uid softDeleteFlag: Record.deleted }")
	})

	t.Run("owned records go, and what pointed at them is untied", func(t *testing.T) {
		executor := &softFakeExecutor{answers: []string{
			// the company's jobs
			`{"q": [{"uid": "0x1", "Company.hasJob": [{"uid": "0x5", "softDeleteFlag": true}]}]}`,
			// the job's applications
			`{"q": [{"uid": "0x5", "Job.hasApplication": [{"uid": "0x9", "softDeleteFlag": true}]}]}`,
			// what the application is tied to: its unit, its job, its candidate
			`{"q": [{"uid": "0x9", "r0": {"uid": "0x70"}, "r1": {"uid": "0x5"}, "r2": {"uid": "0x7"}}]}`,
			// what the job is tied to: its unit, its company, its applications
			`{"q": [{"uid": "0x5", "r0": {"uid": "0x70"}, "r1": {"uid": "0x1"}, "r2": [{"uid": "0x9"}]}]}`,
		}}
		deletes, err := CascadeDeleteCollector(context.Background(), executor, schema.AuthCtx{}, company, []string{"0x1"}, nil)
		require.NoError(t, err)

		require.Len(t, executor.asked, 4)
		require.Equal(t,
			"{ q(func: uid(0x9)) { uid r0: Record.inDeletion { uid } r1: Application.forJob { uid } r2: Application.hasCandidate { uid } } }",
			executor.asked[2].Query)
		require.Equal(t,
			"{ q(func: uid(0x5)) { uid r0: Record.inDeletion { uid } r1: Job.forCompany { uid } r2: Job.hasApplication { uid } } }",
			executor.asked[3].Query)

		b, err := json.Marshal(deletes)
		require.NoError(t, err)
		// 0x70 is the unit both were deleted in and 0x7 the application's candidate:
		// neither is being removed, so each lets go of the record. The job (0x5) and the
		// company (0x1) are being removed, so nothing is written for the edges to them.
		require.JSONEq(t, `[
			{"uid": "0x5"},
			{"uid": "0x9"},
			{"uid": "0x70", "Deletion.hasRecord": [{"uid": "0x9"}]},
			{"uid": "0x7", "Candidate.hasApplication": [{"uid": "0x9"}]},
			{"uid": "0x70", "Deletion.hasRecord": [{"uid": "0x5"}]}
		]`, string(b))
	})
}

// A container that holds records by a plain @cascadeDelete edge is removed with all of
// them, and with what they own, whether or not any of it is flagged.
func TestDeleteOfAContainerTakesLiveRecords(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	folder := softDeleteMutation(t, sch, `mutation { deleteFolder(filter: {id: ["0x40"]}) { numUids } }`).MutatedType()

	executor := &softFakeExecutor{answers: []string{
		// the folder's companies: live
		`{"q": [{"uid": "0x40", "Folder.hasCompany": [{"uid": "0x1"}]}]}`,
		// the company's jobs: live
		`{"q": [{"uid": "0x1", "Company.hasJob": [{"uid": "0x5"}]}]}`,
		// the job's applications: none
		`{"q": [{"uid": "0x5"}]}`,
		// what the company is tied to: its job, and a contact that stays
		`{"q": [{"uid": "0x1", "r1": [{"uid": "0x5"}], "r2": [{"uid": "0x8"}]}]}`,
		// what the job is tied to: its company
		`{"q": [{"uid": "0x5", "r1": {"uid": "0x1"}}]}`,
	}}
	deletes, err := CascadeDeleteCollector(context.Background(), executor, schema.AuthCtx{}, folder, []string{"0x40"}, nil)
	require.NoError(t, err)
	require.Len(t, executor.asked, 5)
	require.Equal(t,
		"{ q(func: uid(0x1)) { uid r0: Record.inDeletion { uid } r1: Company.hasJob { uid } r2: Company.hasContact { uid } } }",
		executor.asked[3].Query)

	b, err := json.Marshal(deletes)
	require.NoError(t, err)
	// A record reached by a plain cascade is untied too: the contact (0x8) stays, so it
	// lets go of the company. The job and the company go, so nothing is written for the
	// edges between them.
	require.JSONEq(t, `[{"uid": "0x1"}, {"uid": "0x5"}, {"uid": "0x8", "Contact.forCompany": [{"uid": "0x1"}]}]`, string(b))
}

// trash{X} and restore{X} are rewritten exactly as the update of the flag is.
func TestSoftDeleteVerbsAreTheUpdateOfTheFlag(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	// state is what the verb adds to the query that names its records: a trash names the
	// records that are not in the Trash, a restore the ones that are. But for that the two
	// are the same upsert.
	same := func(verb, update, state string) {
		t.Helper()
		_, _, byVerb := rewriteSoft(t, sch, verb)
		_, _, byUpdate := rewriteSoft(t, sch, update)
		name := func(q string) string {
			for _, n := range []string{"trashCompany", "restoreCompany"} {
				q = strings.ReplaceAll(q, n, "updateCompany")
			}
			return q
		}
		root := "x as updateCompany(func: uid(0x1)) @filter(type(Company)) {"
		require.Contains(t, dgraph.AsString(byUpdate.Query), root)
		require.Equal(t,
			strings.Replace(dgraph.AsString(byUpdate.Query), root,
				"x as updateCompany(func: uid(0x1)) @filter((type(Company) AND "+state+")) {", 1),
			name(dgraph.AsString(byVerb.Query)))
		vs, vd, vc := softMutations(t, byVerb)
		us, ud, uc := softMutations(t, byUpdate)
		require.Equal(t, us, vs)
		require.Equal(t, ud, vd)
		require.Equal(t, uc, vc)
	}

	same(`mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`,
		`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {deleted: true}}) { numUids } }`,
		`NOT (eq(Record.deleted, true))`)
	same(`mutation { restoreCompany(filter: {id: ["0x1"]}) { numUids } }`,
		`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {deleted: false}}) { numUids } }`,
		`eq(Record.deleted, true)`)
	// trash{X} into a unit made earlier is covered where the input is made (the schema
	// package): from there on it is the same update.
}

// A slice size has to be more than 0: one that is not is refused, where it was read as
// no slice at all and the whole of what the record owns was taken.
func TestATrashInSlicesOfNoneIsRefused(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	for _, first := range []string{"0", "-1"} {
		mut := softDeleteMutation(t, sch,
			`mutation { trashCompany(filter: {id: ["0x1"]}, first: `+first+`) { numUids } }`)
		rw := NewUpdateRewriter()
		_, _, _ = rw.RewriteQueries(context.Background(), mut)
		_, err := rw.Rewrite(context.Background(), mut, map[string]string{})
		require.Error(t, err, first)
		require.Contains(t, err.Error(), "first must be more than 0")
	}
}

// A delete of a node is conditional on its @restrictDelete edges holding nothing, and
// answers with a node that still holds one.
func TestDeleteIsRefusedWhileRestricted(t *testing.T) {
	sch := test.LoadSchemaFromString(t, `
	type Status {
		id: ID!
		name: String
		usedBy: [Ticket] @restrictDelete @hasInverse(field: status)
	}
	type Ticket {
		id: ID!
		title: String
		status: Status
	}`)

	_, mut, upsert := rewriteSoft(t, sch, `mutation { deleteStatus(filter: {id: ["0x1"]}) { numUids } }`)
	q := dgraph.AsString(upsert.Query)
	require.Contains(t, q, "restrictDelete1 as var(func: uid(x)) @filter(has(Status.usedBy))")
	require.Contains(t, q, "restrictDelete_1(func: uid(restrictDelete1), first: 1) {\n    uid\n  }")
	for _, m := range upsert.Mutations {
		require.Contains(t, m.Cond, "eq(len(restrictDelete1), 0)")
	}

	require.NoError(t, checkRestrictedDelete(mut.MutatedType(), softResult(t, `{"restrictDelete_1": []}`)))
	require.EqualError(t,
		checkRestrictedDelete(mut.MutatedType(), softResult(t, `{"restrictDelete_1": [{"uid": "0x1"}]}`)),
		"Status 0x1 cannot be deleted while a Ticket refers to it (usedBy): move it off first")

	t.Run("a type with no such edge is deleted as before", func(t *testing.T) {
		_, _, upsert := rewriteSoft(t, sch, `mutation { deleteTicket(filter: {id: ["0x2"]}) { numUids } }`)
		require.NotContains(t, dgraph.AsString(upsert.Query), "restrictDelete")
	})
}

// trash{X}(first: N) starts a delete in slices: its own records, and of each kind of
// record they own directly, the first N. No deeper, and with no limit to hold it to.
func TestSoftDeleteInSlicesStartsWithTheFirstOfEachKind(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	rw, _, upsert := rewriteSoft(t, sch, `mutation { trashCompany(filter: {id: ["0x1"]}, first: 2) { numUids } }`)

	q := dgraph.AsString(upsert.Query)
	require.Contains(t, q, `  var(func: uid(x)) {
    softCandidate1 as Company.hasJob @filter(NOT (eq(Record.deleted, true)))
  }
  softOwned1 as var(func: uid(softCandidate1), first: 2)
  softDeleteOwned_1(func: uid(softOwned1)) {
    uid
  }`)
	require.NotContains(t, q, "Job.hasApplication")
	_, _, conds := softMutations(t, upsert)
	require.Equal(t, []string{
		"@if(gt(len(x), 0))",
		"@if(gt(len(x), 0))",
		"@if(gt(len(x), 0) AND gt(len(softOwned1), 0))",
	}, conds)

	plan := rw.(softDeletePlanner).SoftDeletePlan()
	require.Equal(t, 2, plan.first)

	t.Run("a slice of more than the limit is refused", func(t *testing.T) {
		mut := softDeleteMutation(t, sch, `mutation { trashCompany(filter: {id: ["0x1"]}, first: 9) { numUids } }`)
		urw := NewUpdateRewriter()
		_, _, err := urw.RewriteQueries(context.Background(), mut)
		require.NoError(t, err)
		_, err = urw.Rewrite(context.Background(), mut, map[string]string{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "Company cannot be deleted in slices of 9: the limit is 3")
	})
}

func softSliceFns(ex DgraphExecutor) *ResolverFns {
	return &ResolverFns{Ex: ex, Urw: NewUpdateRewriter, Drw: NewDeleteRewriter()}
}

// trash{U} soft-deletes, into the unit, the next live records owned by what it holds.
func TestSoftDeleteIsCarriedOnThroughItsUnit(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	softNow = func() string { return "2026-01-02T03:04:05Z" }
	mut := softDeleteMutation(t, sch, `mutation { trashDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	require.Equal(t, schema.SoftSliceMutation, mut.MutationType())

	ex := &softFakeExecutor{answers: []string{`{
		"trashDeletion": [{"uid": "0x70"}],
		"sliceTaken_2": [{"uid": "0x5"}, {"uid": "0x6"}], "sliceLeft_2": [{"count": 7}],
		"sliceTaken_3": [{"uid": "0x9"}], "sliceLeft_3": [{"count": 1}]}`}}
	res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	require.True(t, ok)
	require.JSONEq(t, `{"trashDeletion": {"numUids": 3, "remaining": 5}}`, string(res.Data))

	require.Len(t, ex.asked, 1)
	q := ex.asked[0].Query
	require.Contains(t, q, "x as trashDeletion(func: uid(0x70)) @filter(type(Deletion))")
	require.Contains(t, q, "sliceMember as Deletion.hasRecord")
	require.Contains(t, q, `  var(func: uid(sliceMember)) {
    softCandidate1 as Candidate.hasApplication @filter(NOT (eq(Record.deleted, true)))
    softCandidate2 as Company.hasJob @filter(NOT (eq(Record.deleted, true)))
    softCandidate3 as Job.hasApplication @filter(NOT (eq(Record.deleted, true)))
  }`)
	require.Contains(t, q, "sliceTake2 as var(func: uid(softCandidate2), first: 2)")
	require.Len(t, ex.asked[0].Mutations, 3)
	require.Equal(t, "@if(eq(len(x), 1) AND gt(len(sliceTake2), 0))", ex.asked[0].Mutations[1].Cond)
	require.JSONEq(t, `[
		{"uid": "uid(sliceTake2)", "Record.deleted": true, "Record.deletedAt": "2026-01-02T03:04:05Z",
		 "Record.inDeletion": {"uid": "uid(x)"}},
		{"uid": "uid(x)", "Deletion.hasRecord": [{"uid": "uid(sliceTake2)"}]}
	]`, string(ex.asked[0].Mutations[1].SetJson))

	t.Run("one unit a call", func(t *testing.T) {
		mut := softDeleteMutation(t, sch, `mutation { trashDeletion(filter: {id: ["0x70", "0x71"]}, first: 2) { numUids } }`)
		ex := &softFakeExecutor{answers: []string{`{"trashDeletion": [{"uid": "0x70"}, {"uid": "0x71"}]}`}}
		res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
		require.False(t, ok)
		require.Contains(t, res.Err.Error(), "trashDeletion works on one Deletion a call: the filter matches 2")
	})
}

// restore{U} takes the records none of whose owners is soft-deleted; delete{U} the ones
// that own nothing.
func TestAUnitIsRestoredOwnersFirstAndDeletedLeavesFirst(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)

	mut := softDeleteMutation(t, sch, `mutation { restoreDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	ex := &softFakeExecutor{answers: []string{`{"restoreDeletion": [{"uid": "0x70"}], "sliceMembers": [{"count": 4}]}`}}
	res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	// Nothing is ready and four are left: it is told. "0 taken, 4 left" with no error
	// would have a caller that repeats the call until nothing is left repeat it for ever.
	require.False(t, ok)
	require.Contains(t, res.Err.Error(), "restoreDeletion took nothing, and 4 records are left in the Deletion")
	q := ex.asked[0].Query
	// a job waits while its company is soft-deleted
	require.Contains(t, q, `  var(func: uid(sliceMember)) @filter(type(Job)) {
    sliceHeldBy3 as Job.forCompany @filter(eq(Record.deleted, true))
  }
  var(func: uid(sliceHeldBy3)) {
    sliceHeld3 as Company.hasJob
  }`)
	require.Contains(t, q, "(func: uid(sliceMember), first: 2) @filter(type(Job) AND NOT uid(sliceHeld3))")
	// a company has no owner to wait for
	require.Contains(t, q, "(func: uid(sliceMember), first: 2) @filter(type(Company))")

	mut = softDeleteMutation(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	require.True(t, isSoftSliceDelete(mut))
	ex = &softFakeExecutor{answers: []string{`{"deleteDeletion": [{"uid": "0x70"}], "sliceMembers": [{"count": 4}]}`}}
	res, ok = NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	require.False(t, ok)
	require.Contains(t, res.Err.Error(), "deleteDeletion took nothing, and 4 records are left in the Deletion")
	require.Contains(t, ex.asked[0].Query,
		"(func: uid(sliceMember), first: 2) @filter(type(Job) AND NOT has(Job.hasApplication))")
	require.Contains(t, ex.asked[0].Query,
		"(func: uid(sliceMember), first: 2) @filter(type(Application))")

	t.Run("a delete with no slice size is the type's own delete", func(t *testing.T) {
		require.False(t, isSoftSliceDelete(
			softDeleteMutation(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}) { numUids } }`)))
	})
}

// Once the unit holds nothing, delete{U} removes the unit with the type's own delete. That
// delete must still name the unit: a rewrite takes the ids out of the filter it is given,
// and a delete with no ids left would take every node of the type.
func TestDeletingAnEmptyUnitRemovesOnlyThatUnit(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	mut := softDeleteMutation(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}, first: 2) { numUids } }`)
	ex := &softFakeExecutor{answers: []string{`{"deleteDeletion": [{"uid": "0x70"}], "sliceMembers": [{"count": 0}]}`}}
	NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)

	require.Greater(t, len(ex.asked), 1)
	wrote := false
	for _, req := range ex.asked[1:] {
		require.NotContains(t, req.Query, "func: type(Deletion)")
		if len(req.Mutations) > 0 {
			wrote = true
			require.Contains(t, req.Query, "x as deleteDeletion(func: uid(0x70))")
		}
	}
	require.True(t, wrote)

	t.Run("a filter that matches no unit deletes nothing", func(t *testing.T) {
		mut := softDeleteMutation(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}, first: 2) { numUids } }`)
		ex := &softFakeExecutor{answers: []string{`{}`}}
		NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
		require.Len(t, ex.asked, 1)
	})
}

// The call that deletes the last of what a unit holds deletes the unit too, so a caller
// that stops when nothing remains leaves no empty unit behind.
func TestDeletingTheLastOfAUnitRemovesTheUnit(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	mut := softDeleteMutation(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	ex := &softFakeExecutor{answers: []string{
		// the unit holds one record, an application, which owns nothing
		`{"deleteDeletion": [{"uid": "0x70"}], "sliceReady_1": [{"uid": "0x9"}], "sliceMembers": [{"count": 1}]}`,
		// the application's own delete
		`{"deleteApplication": [{"uid": "0x9", "dgraph.type": ["Application", "Record"]}]}`,
		// the unit's own delete: what its answer is read from, then the delete
		`{"remaining": []}`,
		`{"deleteDeletion": [{"uid": "0x70", "dgraph.type": ["Deletion"]}]}`,
	}}
	res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	require.True(t, ok)
	require.JSONEq(t, `{"deleteDeletion": {"numUids": 2, "remaining": 0}}`, string(res.Data))

	last := ex.asked[len(ex.asked)-1]
	require.Len(t, last.Mutations, 1)
	require.Contains(t, last.Query, "x as deleteDeletion(func: uid(0x70))")

	t.Run("while records are left the unit stays", func(t *testing.T) {
		mut := softDeleteMutation(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
		ex := &softFakeExecutor{answers: []string{
			`{"deleteDeletion": [{"uid": "0x70"}], "sliceReady_1": [{"uid": "0x9"}], "sliceMembers": [{"count": 3}]}`,
			`{"deleteApplication": [{"uid": "0x9", "dgraph.type": ["Application", "Record"]}]}`,
		}}
		res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
		require.True(t, ok)
		require.JSONEq(t, `{"deleteDeletion": {"numUids": 1, "remaining": 2}}`, string(res.Data))
		for _, req := range ex.asked {
			if len(req.Mutations) > 0 {
				require.NotContains(t, req.Query, "x as deleteDeletion")
			}
		}
	})
}

// A trash{X} or restore{X} is held to the rules declared for its own action, and to no
// rule declared for an update or for no action: those are about what a record holds.
func TestAVerbIsHeldToItsOwnRules(t *testing.T) {
	sch := test.LoadSchemaFromString(t, `
	interface Record @softDelete(flag: "deleted") {
		id: ID!
		deleted: Boolean @search
	}
	type Draft implements Record {
		title: String @validate(update: {expr: "false", reason: "no edits"})
		note: String @validate(expr: "false", reason: "no writes at all")
	}
	type Ad implements Record {
		title: String
		status: String @validate(
			trash: {expr: "false", reason: "close it first"},
			restore: {expr: "false", reason: "it does not come back"})
	}`)
	rewrite := func(gql string) error {
		mut := softDeleteMutation(t, sch, gql)
		rw := NewUpdateRewriter()
		if _, _, err := rw.RewriteQueries(context.Background(), mut); err != nil {
			return err
		}
		// what the record holds: a rule is asked only about a field that has a value
		rw.SetOldValue(UpdateMutationFilterVar, map[string]interface{}{"title": "t", "note": "n", "status": "ACTIVE"})
		_, err := rw.Rewrite(context.Background(), mut, map[string]string{})
		return err
	}

	// the update of the flag is an update: the rules for an update, and the rules for no
	// action, hold
	err := rewrite(`mutation { updateDraft(input: {filter: {id: ["0x1"]}, set: {deleted: true}}) { numUids } }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no edits")
	require.Contains(t, err.Error(), "no writes at all")

	// the verbs are not held to them
	require.NoError(t, rewrite(`mutation { trashDraft(filter: {id: ["0x1"]}) { numUids } }`))
	require.NoError(t, rewrite(`mutation { restoreDraft(filter: {id: ["0x1"]}) { numUids } }`))

	// and each is held to the rule declared for it
	err = rewrite(`mutation { trashAd(filter: {id: ["0x1"]}) { numUids } }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "close it first")
	require.NotContains(t, err.Error(), "it does not come back")
	err = rewrite(`mutation { restoreAd(filter: {id: ["0x1"]}) { numUids } }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "it does not come back")

	// an update of an Ad is held to neither
	require.NoError(t, rewrite(`mutation { updateAd(input: {filter: {id: ["0x1"]}, set: {title: "a"}}) { numUids } }`))
}

const softRefuseSchema = `
	interface Record @softDelete(flag: "deleted", unit: "inDeletion") {
		id: ID!
		deleted: Boolean @search
		inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted == true && input.inDeletion == nil ? {} : nil"})
	}
	type Deletion {
		id: ID!
		hasRecord: [Record]
	}
	enum AdStatus { DRAFT ACTIVE SCHEDULED CLOSED }
	type Company implements Record {
		name: String
		hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
		hasContact: [Contact] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
	}
	type Contact implements Record {
		name: String
		forCompany: Company
	}
	type Job implements Record {
		title: String
		forCompany: Company
		hasAd: [Ad] @cascadeDelete(soft: true, refuseIf: "{ status: { in: [ACTIVE, SCHEDULED] } }",
			refuseReason: "close its ads first") @hasInverse(field: forJob)
	}
	type Ad implements Record {
		status: AdStatus @search
		forJob: Job
	}`

// An owned edge may say which of the records it leads to stop the owner's delete. They
// are looked for through the whole of what the delete would take, in the delete's own
// request, and nothing is written while there is one.
func TestAnOwnedRecordCanStopTheDeleteOfItsOwner(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softRefuseSchema)

	for name, gql := range map[string]string{
		"the owner two levels up":     `mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`,
		"the same, started in slices": `mutation { trashCompany(filter: {id: ["0x1"]}, first: 1) { numUids } }`,
	} {
		t.Run(name, func(t *testing.T) {
			rw, _, upsert := rewriteSoft(t, sch, gql)
			q := dgraph.AsString(upsert.Query)
			// only the edges that lead to a record that can stop it are walked: not the contacts
			require.Contains(t, q, `  var(func: uid(x)) {
    Company.hasJob @filter(NOT (eq(Record.deleted, true))) {
      softAll1 as Job.hasAd @filter(NOT (eq(Record.deleted, true)))
    }
  }
  softRefused1 as var(func: uid(softAll1)) @filter(eq(Ad.status, "ACTIVE", "SCHEDULED"))
  softDeleteRefused_1(func: uid(softRefused1), first: 1) {
    uid
  }`)
			for _, m := range upsert.Mutations {
				require.Contains(t, m.Cond, "eq(len(softRefused1), 0)")
			}
			// every variable the check defines is used: Dgraph refuses a request with one
			// that is not
			require.NotContains(t, q, " as Company.hasJob @filter(NOT (eq(Record.deleted, true))) {\n      softAll")
			plan := rw.(softDeletePlanner).SoftDeletePlan()
			require.NoError(t, plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
				softResult(t, `{"softDeleteRefused_1": []}`)))
			require.EqualError(t,
				plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
					softResult(t, `{"softDeleteRefused_1": [{"uid": "0x9"}]}`)),
				"Company cannot be deleted while a Ad it owns stops it: close its ads first")
		})
	}

	t.Run("a type that owns nothing that can stop it asks nothing", func(t *testing.T) {
		_, _, upsert := rewriteSoft(t, sch, `mutation { trashContact(filter: {id: ["0x1"]}) { numUids } }`)
		require.NotContains(t, dgraph.AsString(upsert.Query), "softRefused")
	})
}

// The flag and the unit are not taken off a record with `remove`: it would come back past
// everything a restore is held to.
func TestRemoveOfTheFlagIsRefused(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	for field, gql := range map[string]string{
		"deleted": `mutation { updateApplication(input: {filter: {id: ["0x9"]}, remove: {deleted: true}}) { numUids } }`,
	} {
		mut := softDeleteMutation(t, sch, gql)
		rw := NewUpdateRewriter()
		_, _, _ = rw.RewriteQueries(context.Background(), mut)
		_, err := rw.Rewrite(context.Background(), mut, map[string]string{})
		require.Error(t, err, field)
		require.Contains(t, err.Error(), "Application."+field+" cannot be removed from a Application: it is taken off by restoreApplication")
	}

	// a remove of anything else is as it was
	mut := softDeleteMutation(t, sch, `mutation { updateApplication(input: {filter: {id: ["0x9"]}, remove: {note: "x"}}) { numUids } }`)
	rw := NewUpdateRewriter()
	_, _, _ = rw.RewriteQueries(context.Background(), mut)
	_, err := rw.Rewrite(context.Background(), mut, map[string]string{})
	require.NoError(t, err)
}

// A dry run of a slice writes nothing: a slice commits as it goes, so it is refused.
func TestADryRunOfASliceIsRefused(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	for _, verb := range []string{"trashDeletion", "restoreDeletion", "deleteDeletion"} {
		mut := softDeleteMutation(t, sch, `mutation @dryRun { `+verb+`(filter: {id: ["0x20"]}, first: 5) { numUids remaining } }`)
		require.True(t, mut.IsDryRun())
		ex := &softFakeExecutor{}
		resolved, ok := NewSoftSliceResolver(&ResolverFns{Ex: ex}).Resolve(context.Background(), mut)
		require.False(t, ok, verb)
		require.Contains(t, resolved.Err.Error(), "cannot be tried out with @dryRun")
		require.Empty(t, ex.asked, verb)
	}
}

// A verb's rule is asked about each record the mutation names. Merged into one, as an
// update's are, a record the rule lets go would carry one it does not.
func TestAVerbsRuleIsAskedOfEachRecord(t *testing.T) {
	sch := test.LoadSchemaFromString(t, `
	interface Record @softDelete(flag: "deleted") {
		id: ID!
		deleted: Boolean @search
	}
	type Ad implements Record {
		title: String
		status: String @oldValue @validate(
			trash: {expr: "(before.status ?? 'DRAFT') != 'ACTIVE'", reason: "close it first"})
	}`)
	rewrite := func(gql string, merged map[string]interface{}, rows ...map[string]interface{}) (string, error) {
		mut := softDeleteMutation(t, sch, gql)
		rw := NewUpdateRewriter().(*UpdateRewriter)
		queries, _, err := rw.RewriteQueries(context.Background(), mut)
		require.NoError(t, err)
		rw.SetOldValue(UpdateMutationFilterVar, merged)
		rw.SetOldRows(rows)
		_, err = rw.Rewrite(context.Background(), mut, map[string]string{})
		return dgraph.AsString(queries), err
	}
	active := map[string]interface{}{"status": "ACTIVE"}
	closed := map[string]interface{}{"status": "CLOSED"}
	two := `mutation { trashAd(filter: {id: ["0x1", "0x2"]}) { numUids } }`

	// the live ad first and the closed one after it: merged, the closed one is what is read
	_, err := rewrite(two, closed, active, closed)
	require.Error(t, err)
	require.Contains(t, err.Error(), "close it first")
	_, err = rewrite(two, closed, closed, closed)
	require.NoError(t, err)

	// many records refused by one rule are told once
	_, err = rewrite(two, active, active, active, active)
	require.Error(t, err)
	require.Equal(t, 1, strings.Count(err.Error(), "close it first"))

	// A filter that names every record still has their values read, and only of the
	// records the verb is about: the ones that are not in the Trash already.
	q, err := rewrite(`mutation { trashAd(filter: {}) { numUids } }`, nil, active)
	require.Error(t, err)
	require.Contains(t, q, UpdateMutationFilterVar+"(func: type(Ad)) @filter(NOT (eq(Record.deleted, true)))")
}

// An update that sets the flag itself is the older spelling of a trash. It is held to
// the rules for an update and to the rules for a trash, of each record, so it is no way
// round them.
func TestAnUpdateOfTheFlagIsHeldToTheVerbsRulesToo(t *testing.T) {
	sch := test.LoadSchemaFromString(t, `
	interface Record @softDelete(flag: "deleted") {
		id: ID!
		deleted: Boolean @search
	}
	type Ad implements Record {
		title: String @validate(update: {expr: "input.title == nil || input.title != 'bad'", reason: "not that title"})
		status: String @oldValue @validate(
			trash: {expr: "(before.status ?? 'DRAFT') != 'ACTIVE'", reason: "close it first"},
			restore: {expr: "(before.status ?? 'DRAFT') != 'GONE'", reason: "it does not come back"})
	}`)
	rewrite := func(gql string, merged map[string]interface{}, rows ...map[string]interface{}) error {
		mut := softDeleteMutation(t, sch, gql)
		rw := NewUpdateRewriter().(*UpdateRewriter)
		_, _, err := rw.RewriteQueries(context.Background(), mut)
		require.NoError(t, err)
		rw.SetOldValue(UpdateMutationFilterVar, merged)
		rw.SetOldRows(rows)
		_, err = rw.Rewrite(context.Background(), mut, map[string]string{})
		return err
	}
	active := map[string]interface{}{"status": "ACTIVE"}
	closed := map[string]interface{}{"status": "CLOSED"}
	gone := map[string]interface{}{"status": "GONE"}

	trash := `mutation { updateAd(input: {filter: {id: ["0x1", "0x2"]}, set: {deleted: true}}) { numUids } }`
	err := rewrite(trash, closed, active, closed)
	require.Error(t, err)
	require.Contains(t, err.Error(), "close it first")
	require.NoError(t, rewrite(trash, closed, closed, closed))

	restore := `mutation { updateAd(input: {filter: {id: ["0x1", "0x2"]}, set: {deleted: false}}) { numUids } }`
	err = rewrite(restore, closed, closed, gone)
	require.Error(t, err)
	require.Contains(t, err.Error(), "it does not come back")
	require.NotContains(t, err.Error(), "close it first")

	// with the flag, the rest of the update is still held to the rules for an update
	err = rewrite(`mutation { updateAd(input: {filter: {id: ["0x1"]}, set: {deleted: true, title: "bad"}}) { numUids } }`, closed, closed)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not that title")

	// an update that leaves the flag alone is held to neither verb
	require.NoError(t, rewrite(`mutation { updateAd(input: {filter: {id: ["0x1"]}, set: {title: "fine"}}) { numUids } }`, active, active))
}

// An interface's own update and delete are no way round the Trash of the types that
// implement it, and a unit is not deleted while it holds records, marked for it or not.
func TestTheTrashIsNotGotRound(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	refused := func(gql, want string) {
		t.Helper()
		mut := softDeleteMutation(t, sch, gql)
		var rw MutationRewriter = NewUpdateRewriter()
		if mut.MutationType() == schema.DeleteMutation {
			rw = NewDeleteRewriter()
		}
		_, _, _ = rw.RewriteQueries(context.Background(), mut)
		_, err := rw.Rewrite(context.Background(), mut, map[string]string{})
		require.Error(t, err, gql)
		require.Contains(t, err.Error(), want, gql)
	}
	refused(`mutation { updateRecord(input: {filter: {id: ["0x1"]}, set: {deleted: true}}) { numUids } }`,
		"updateRecord is refused: the Trash of a ")
	refused(`mutation { updateRecord(input: {filter: {id: ["0x1"]}, set: {deleted: false}}) { numUids } }`,
		"not through Record")
	refused(`mutation { deleteRecord(filter: {id: ["0x1"]}) { numUids } }`,
		"deleteRecord is refused: a Company is deleted for good only from the Trash, by deleteCompany")

	// softDeleteResolveSchema does not mark Deletion.hasRecord @restrictDelete
	_, mut, upsert := rewriteSoft(t, sch, `mutation { deleteDeletion(filter: {id: ["0x70"]}) { numUids } }`)
	q := dgraph.AsString(upsert.Query)
	require.Contains(t, q, "restrictDelete1 as var(func: uid(x)) @filter(has(Deletion.hasRecord))")
	for _, m := range upsert.Mutations {
		require.Contains(t, m.Cond, "eq(len(restrictDelete1), 0)")
	}
	require.Error(t, checkRestrictedDelete(mut.MutatedType(), softResult(t, `{"restrictDelete_1": [{"uid": "0x70"}]}`)))
}

// A slice of a trash is stopped by a record that stops the delete of its owner, as the
// start of the delete would have been: nothing of the slice is written, and the caller is
// told why, without the record being named.
func TestASliceIsStoppedByWhatStopsTheDelete(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softRefuseSchema)
	softNow = func() string { return "2026-01-02T03:04:05Z" }
	mut := softDeleteMutation(t, sch, `mutation { trashDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)

	// an ad of the slice has been made live since the delete was started
	ex := &softFakeExecutor{answers: []string{`{"trashDeletion": [{"uid": "0x70"}], "sliceStopped_3": [{"uid": "0x9"}]}`}}
	// which block is the ad's is read from the query, so the test does not depend on the order of the edges
	res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	q := ex.asked[0].Query
	require.Contains(t, q, `@filter(eq(Ad.status, "ACTIVE", "SCHEDULED"))`)
	stopped := 0
	for _, m := range ex.asked[0].Mutations {
		if strings.Contains(m.Cond, "eq(len(sliceStop") {
			stopped++
		}
	}
	require.Equal(t, len(ex.asked[0].Mutations), stopped, "every write of the slice waits on the records that stop it")
	require.Contains(t, q, "sliceStopped_3(func: uid(sliceStop3), first: 1)")
	require.False(t, ok)
	require.Contains(t, res.Err.Error(), "trashDeletion cannot go on: a Ad stops it: close its ads first")
	require.NotContains(t, res.Err.Error(), "0x9")
}

// Carrying a delete on is for a caller who could have started it: the records the unit
// was started from are read, and the caller is held to their update rule.
func TestCarryingADeleteOnReadsWhatItWasStartedFrom(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softDeleteResolveSchema)
	mut := softDeleteMutation(t, sch, `mutation { trashDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	ex := &softFakeExecutor{answers: []string{`{"trashDeletion": [{"uid": "0x70"}]}`}}
	NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	require.Contains(t, ex.asked[0].Query,
		"(func: uid(sliceMember)) @filter(type(Company) AND eq(Record.deletedDirectly, true))")
}

const softPendingSchema = `
	interface Record @softDelete(flag: "deleted", unit: "inDeletion", picked: "deletedDirectly", limit: 3, pending: "pending") {
		id: ID!
		deleted: Boolean @search
		deletedDirectly: Boolean
		inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted == true && input.inDeletion == nil ? {} : nil"})
	}
	type Deletion {
		id: ID!
		pending: Boolean @search
		hasRecord: [Record]
	}
	type Company implements Record {
		name: String
		hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
	}
	type Job implements Record {
		title: String
		forCompany: Company
		hasApplication: [Application] @cascadeDelete(soft: true) @hasInverse(field: forJob)
	}
	type Application implements Record {
		note: String
		forJob: Job
	}`

// pendingFake answers a trash made whole as one that is past the limit, and anything else
// with what a trash in slices is answered.
type pendingFake struct {
	asked []*dgoapi.Request
}

func (f *pendingFake) Execute(ctx context.Context, req *dgoapi.Request, field schema.Field) (*dgoapi.Response, error) {
	f.asked = append(f.asked, req)
	answer := `{}`
	if len(req.Mutations) > 0 {
		answer = `{"trashCompany": [{"uid": "0x1"}], "softDeleteOwned_1": [{"uid": "0x5"}]}`
		if !strings.Contains(req.Query, "softCandidate") {
			// the whole of what it owns: four jobs, and the limit is three
			answer = `{"trashCompany": [{"uid": "0x1"}],
				"softDeleteOwned_1": [{"uid": "0x5"}, {"uid": "0x6"}, {"uid": "0x7"}, {"uid": "0x8"}]}`
		}
	}
	return &dgoapi.Response{Json: []byte(answer), Txn: &dgoapi.TxnContext{StartTs: 7}}, nil
}

func (f *pendingFake) CommitOrAbort(ctx context.Context, tc *dgoapi.TxnContext) (*dgoapi.TxnContext, error) {
	return tc, nil
}

// A trash past the limit is started in slices, where the schema names the field that
// marks a unit as having records left to take: the caller is answered as for any trash,
// and the unit is marked for whatever carries it on.
func TestATrashPastTheLimitIsStartedInSlices(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softPendingSchema)

	mut := softDeleteMutation(t, sch, `mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`)
	require.NotNil(t, sliceFallbackFor(mut))
	ex := &pendingFake{}
	res, ok := NewDgraphResolver(NewUpdateRewriter(), ex).Resolve(context.Background(), mut)
	require.True(t, ok, "%v", res.Err)
	require.JSONEq(t, `{"trashCompany": {"numUids": 1}}`, string(res.Data))

	var writes []*dgoapi.Request
	for _, req := range ex.asked {
		if len(req.Mutations) > 0 {
			writes = append(writes, req)
		}
	}
	require.Len(t, writes, 2, "made whole, refused for the limit, and made again in slices")
	whole, sliced := writes[0], writes[1]
	require.NotContains(t, whole.Query, "softCandidate")
	// the second names the record the caller named, and takes a slice of the limit
	require.Contains(t, sliced.Query, "x as trashCompany(func: uid(0x1))")
	require.Contains(t, sliced.Query, "(func: uid(softCandidate1), first: 3)")
	marked := false
	for _, m := range sliced.Mutations {
		if strings.Contains(string(m.SetJson), `"Deletion.pending":true`) {
			marked = true
		}
	}
	require.True(t, marked, "the unit is marked as having records left to take")

	t.Run("not for a trash that names its own slice, a dry run, or the update of the flag", func(t *testing.T) {
		for _, gql := range []string{
			`mutation { trashCompany(filter: {id: ["0x1"]}, first: 2) { numUids } }`,
			`mutation @dryRun { trashCompany(filter: {id: ["0x1"]}) { numUids } }`,
			`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {deleted: true}}) { numUids } }`,
			`mutation { restoreCompany(filter: {id: ["0x1"]}) { numUids } }`,
		} {
			require.Nil(t, sliceFallbackFor(softDeleteMutation(t, sch, gql)), gql)
		}
	})

	t.Run("without the field the refusal stands", func(t *testing.T) {
		plain := test.LoadSchemaFromString(t, softDeleteResolveSchema)
		require.Nil(t, sliceFallbackFor(softDeleteMutation(t, plain, `mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`)))
	})
}

// The slice of a trash that finds no live record left under what the unit holds takes
// the mark off the unit.
func TestTheLastSliceTakesTheMarkOff(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softPendingSchema)
	mut := softDeleteMutation(t, sch, `mutation { trashDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	ex := &softFakeExecutor{answers: []string{`{"trashDeletion": [{"uid": "0x70"}]}`}}
	res, ok := NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	require.True(t, ok, "%v", res.Err)
	require.JSONEq(t, `{"trashDeletion": {"numUids": 0, "remaining": 0}}`, string(res.Data))
	last := ex.asked[0].Mutations[len(ex.asked[0].Mutations)-1]
	require.JSONEq(t, `{"uid": "uid(x)", "Deletion.pending": false}`, string(last.SetJson))
	require.Equal(t, "@if(eq(len(x), 1) AND eq(len(softCandidate1), 0) AND eq(len(softCandidate2), 0))", last.Cond)
}

const softItemSchema = `
	interface Record @softDelete(flag: "deleted", unit: "inDeletion") {
		id: ID!
		deleted: Boolean @search
		inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted == true && input.inDeletion == nil ? {} : nil"})
	}
	type Deletion {
		id: ID!
		hasRecord: [Record]
	}
	interface NoteOwner {
		id: ID!
		hasNote: [Note] @cascadeDelete(soft: true, onlyIfOrphan: true) @hasInverse(field: forResource)
	}
	type Company implements Record & NoteOwner {
		name: String
		hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
	}
	type Job implements Record & NoteOwner {
		title: String
		forCompany: Company
	}
	type Note implements Record {
		text: String
		forResource: [NoteOwner]
	}`

// An item, which several records may hold, goes to the Trash with a record only when no
// record holds it that stays: one that is not in the Trash and is not going there in the
// same delete, wherever in the tree it is.
func TestAnItemGoesWhenNothingThatStaysHoldsIt(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softItemSchema)
	rw, _, upsert := rewriteSoft(t, sch, `mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`)
	q := dgraph.AsString(upsert.Query)

	// the notes on the company, and on its jobs, that are not in the Trash
	require.Contains(t, q, `  var(func: uid(x)) {
    softItemCand1 as NoteOwner.hasNote @filter(NOT (eq(Record.deleted, true)))
    softOwned2 as Company.hasJob @filter(NOT (eq(Record.deleted, true))) {
      softItemCand3 as NoteOwner.hasNote @filter(NOT (eq(Record.deleted, true)))
    }
  }`)
	// who holds one of them and stays: not in the Trash, and neither the company nor one of
	// its jobs, which the walk met after the company's own notes
	require.Contains(t, q, `  var(func: uid(softItemCand1)) {
    softItemHolder1 as Note.forResource @filter((NOT (eq(Record.deleted, true)) AND NOT (uid(x, softOwned2))))
  }
  var(func: uid(softItemHolder1)) {
    softItemKept1 as NoteOwner.hasNote @filter(uid(softItemCand1))
  }
  softOwned1 as var(func: uid(softItemCand1)) @filter(NOT (uid(softItemKept1)))`)
	require.Contains(t, q, "softOwned3 as var(func: uid(softItemCand3)) @filter(NOT (uid(softItemKept3)))")

	// what goes is written as any owned record is: flagged, and into the unit
	plan := rw.(softDeletePlanner).SoftDeletePlan()
	require.Len(t, plan.owned, 3)
	sets, _, conds := softMutations(t, upsert)
	found := false
	for i, set := range sets {
		if strings.Contains(set, `"uid":"uid(softOwned1)"`) {
			found = true
			require.Contains(t, set, `"Record.deleted":true`)
			require.Contains(t, conds[i], "gt(len(softOwned1), 0)")
		}
	}
	require.True(t, found)
}

// An item comes back while one of the records that hold it is out of the Trash, and is
// held back only while none is.
func TestAnItemIsRestoredWhileSomethingHoldsItThatIsNotInTheTrash(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softItemSchema)
	rw, _, upsert := rewriteSoft(t, sch, `mutation { restoreNote(filter: {id: ["0x9"]}) { numUids } }`)
	q := dgraph.AsString(upsert.Query)
	require.Contains(t, q, `  var(func: uid(x)) {
    softLiveHolder1 as Note.forResource @filter(NOT (eq(Record.deleted, true)))
  }
  var(func: uid(softLiveHolder1)) {
    softFree1 as NoteOwner.hasNote @filter(uid(x))
  }
  softDeleteOwner_1(func: uid(x)) @filter((eq(Record.deleted, true) AND has(Note.forResource) AND NOT (uid(softFree1)))) {
    uid
  }`)
	plan := rw.(softDeletePlanner).SoftDeletePlan()
	require.NoError(t, plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
		softResult(t, `{"restoreNote": [{"uid": "0x9"}]}`)))
	require.EqualError(t, plan.check(context.Background(), &softFakeExecutor{}, schema.AuthCtx{},
		softResult(t, `{"restoreNote": [{"uid": "0x9"}], "softDeleteOwner_1": [{"uid": "0x9"}]}`)),
		"Note 0x9 cannot be restored while every record it is on (forResource) is deleted: restore one of them first")

	// a job, which has one owner, is held back by that owner as before
	_, _, upsert = rewriteSoft(t, sch, `mutation { restoreJob(filter: {id: ["0x5"]}) { numUids } }`)
	require.Contains(t, dgraph.AsString(upsert.Query), `softDeleteOwner_1(func: uid(x)) @filter(eq(Record.deleted, true)) @cascade {
    uid
    Job.forCompany @filter(eq(Record.deleted, true)) {
      uid
    }
  }`)
}

// A slice of a trash takes the items nothing holds that is out of the Trash, counts only
// those as left, and takes the mark off when none of those is left: an item that another
// record keeps is not something left to take.
func TestASliceTakesTheItemsNothingElseHolds(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softItemSchema)
	softNow = func() string { return "2026-01-02T03:04:05Z" }
	mut := softDeleteMutation(t, sch, `mutation { trashDeletion(filter: {id: ["0x70"]}, first: 2) { numUids remaining } }`)
	ex := &softFakeExecutor{answers: []string{`{"trashDeletion": [{"uid": "0x70"}]}`}}
	NewSoftSliceResolver(softSliceFns(ex)).Resolve(context.Background(), mut)
	q := ex.asked[0].Query
	require.Contains(t, q, "softItemHolder")
	require.Contains(t, q, "Note.forResource @filter(NOT (eq(Record.deleted, true)))")
	// taken from, and counted from, the items that go; the owned records from the edge itself
	require.Regexp(t, `sliceTake\d as var\(func: uid\(softItemCand\d\), first: 2\)`, q)
	require.Regexp(t, `sliceTake\d as var\(func: uid\(softCandidate\d\), first: 2\)`, q)
	require.Regexp(t, `sliceLeft_\d\(func: uid\(softItemCand\d\)\)`, q)
}

// What went to the Trash with a record on the right over that record comes back on it:
// a record whose owner is out of the Trash, and is one the caller may update, is restored
// without its own rule being asked. One with no such owner is held to its own rule.
func TestWhatWentWithARecordComesBackOnTheSameRight(t *testing.T) {
	sch := test.LoadSchemaFromString(t, softItemSchema)
	mut := softDeleteMutation(t, sch, `mutation { restoreNote(filter: {id: ["0x9"]}) { numUids } }`)
	note := mut.MutatedType()
	// 0x9 is on a company that is out of the Trash; 0xa is on nothing that is
	ex := &softFakeExecutor{answers: []string{
		`{"q": [{"uid": "0x9", "o0": [{"uid": "0x1", "dgraph.type": ["Company", "Record", "NoteOwner"]}]}, {"uid": "0xa"}]}`}}
	under, err := restoredUnderOwner(context.Background(), ex, schema.AuthCtx{}, note, []string{"0x9", "0xa"})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"0x9": true}, under)
	require.Contains(t, ex.asked[0].Query, "o0: Note.forResource @filter(NOT (eq(Record.deleted, true))) { uid dgraph.type }")

	// under that authority an update is held to no rule of the type; otherwise to its own
	require.Nil(t, updateSelector(withOwnerAuthority(context.Background()))(note))
	require.NotNil(t, updateSelector(context.Background()))
}
