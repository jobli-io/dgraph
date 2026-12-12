/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"testing"

	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/stretchr/testify/require"
)

// A small copy of the shape the directive is for: an interface that declares the fields,
// owners and the records they own, one record with two owners, and a linked type that
// is not owned by anything.
const softDeleteSchema = `
	interface Record @softDelete(flag: "deleted", at: "deletedAt", unit: "inDeletion", picked: "deletedDirectly", limit: 500) {
		id: ID!
		deleted: Boolean @search
		deletedAt: DateTime
		deletedDirectly: Boolean
		inDeletion: Deletion @hasInverse(field: hasRecord)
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
	type Plain {
		id: ID!
		name: String
	}`

func softDeleteTestSchema(t *testing.T, sch string) Schema {
	t.Helper()
	handler, err := NewHandler(sch, false)
	require.NoError(t, err)
	gql, err := FromString(handler.GQLSchema(), x.RootNamespace)
	require.NoError(t, err)
	return gql
}

func softDeleteTestType(t *testing.T, sch Schema, name string) Type {
	t.Helper()
	for _, typ := range sch.(*schema).mutatedType {
		if typ.Name() == name {
			return typ
		}
	}
	t.Fatalf("type %s has no mutation in the test schema", name)
	return nil
}

func softDeleteFieldNames(fields []FieldDefinition) []string {
	var names []string
	for _, f := range fields {
		names = append(names, f.DgraphPredicate())
	}
	return names
}

func TestSoftDeleteAsDeclared(t *testing.T) {
	sch := softDeleteTestSchema(t, softDeleteSchema)

	t.Run("a type takes the fields from its interface and adds its own arguments", func(t *testing.T) {
		cfg := softDeleteTestType(t, sch, "Company").SoftDelete()
		require.NotNil(t, cfg)
		require.Equal(t, "Record.deleted", cfg.FlagPred)
		require.Equal(t, "Record.deletedAt", cfg.AtPred)
		require.Equal(t, "Record.inDeletion", cfg.UnitPred)
		require.Equal(t, "Record.deletedDirectly", cfg.PickedPred)
		require.Equal(t, "Deletion.hasRecord", cfg.UnitInversePred)
		require.True(t, cfg.UnitInverseList)
		require.True(t, cfg.Required)
		require.Equal(t, 500, cfg.Limit)
	})

	t.Run("required is the type's own, not every implementer's", func(t *testing.T) {
		cfg := softDeleteTestType(t, sch, "Contact").SoftDelete()
		require.NotNil(t, cfg)
		require.False(t, cfg.Required)
	})

	t.Run("a type that declares nothing has none", func(t *testing.T) {
		require.Nil(t, softDeleteTestType(t, sch, "Plain").SoftDelete())
		require.Nil(t, softDeleteTestType(t, sch, "Deletion").SoftDelete())
	})

	t.Run("owned edges", func(t *testing.T) {
		require.Equal(t, []string{"Company.hasJob"},
			softDeleteFieldNames(softDeleteTestType(t, sch, "Company").SoftCascadeFields()))
		require.Equal(t, []string{"Job.hasApplication"},
			softDeleteFieldNames(softDeleteTestType(t, sch, "Job").SoftCascadeFields()))
		require.Empty(t, softDeleteTestType(t, sch, "Contact").SoftCascadeFields())
	})

	t.Run("the fields that point back at an owner", func(t *testing.T) {
		require.Equal(t, []string{"Job.forCompany"},
			softDeleteFieldNames(softDeleteTestType(t, sch, "Job").SoftOwnerFields()))
		require.ElementsMatch(t, []string{"Application.forJob", "Application.hasCandidate"},
			softDeleteFieldNames(softDeleteTestType(t, sch, "Application").SoftOwnerFields()))
		// linked, not owned
		require.Empty(t, softDeleteTestType(t, sch, "Contact").SoftOwnerFields())
		require.Empty(t, softDeleteTestType(t, sch, "Company").SoftOwnerFields())
	})

	t.Run("the edge carries the flag in its config", func(t *testing.T) {
		f := softDeleteTestType(t, sch, "Company").Field("hasJob")
		require.True(t, f.CascadeDeleteConfig().Soft)
		require.Equal(t, "enforce", f.CascadeDeleteConfig().AuthMode)
	})
}

func TestSoftDeleteValidation(t *testing.T) {
	load := func(sch string) error {
		_, err := NewHandler(sch, false)
		return err
	}
	refused := func(t *testing.T, sch, want string) {
		t.Helper()
		err := load(sch)
		require.Error(t, err)
		require.Contains(t, err.Error(), want)
	}

	t.Run("the schema the directive is for loads", func(t *testing.T) {
		require.NoError(t, load(softDeleteSchema))
	})

	t.Run("the flag on one interface and the unit on another", func(t *testing.T) {
		const split = `
			interface Record @softDelete(flag: "deleted", at: "deletedAt") {
				id: ID!
				deleted: Boolean @search
				deletedAt: DateTime
			}
			interface Binned @softDelete(unit: "inDeletion", required: true) {
				id: ID!
				inDeletion: Deletion @hasInverse(field: hasRecord)
			}
			type Deletion { id: ID! hasRecord: [Binned] }
			type Company implements Record & Binned { name: String }
			type Note implements Record { text: String }`
		require.NoError(t, load(split))

		sch := softDeleteTestSchema(t, split)
		company := softDeleteTestType(t, sch, "Company").SoftDelete()
		require.Equal(t, "Record.deleted", company.FlagPred)
		require.Equal(t, "Record.deletedAt", company.AtPred)
		require.Equal(t, "Binned.inDeletion", company.UnitPred)
		require.Equal(t, "Deletion.hasRecord", company.UnitInversePred)
		require.True(t, company.Required)

		note := softDeleteTestType(t, sch, "Note").SoftDelete()
		require.Equal(t, "Record.deleted", note.FlagPred)
		require.Empty(t, note.UnitPred)
		require.False(t, note.Required)
	})

	t.Run("a type that takes a unit from an interface still needs a flag", func(t *testing.T) {
		refused(t, `
			interface Binned @softDelete(unit: "inDeletion") { id: ID! inDeletion: Deletion }
			type Deletion { id: ID! note: String }
			type Company implements Binned { name: String }`,
			"Type Company; @softDelete needs `flag`")
	})

	t.Run("a flag is needed", func(t *testing.T) {
		refused(t, `type T @softDelete(at: "deletedAt") { id: ID! deletedAt: DateTime }`,
			"@softDelete needs `flag`")
	})

	t.Run("the flag is a field of the type", func(t *testing.T) {
		refused(t, `type T @softDelete(flag: "gone") { id: ID! deleted: Boolean }`,
			"the type has no field gone")
	})

	t.Run("the flag is a Boolean", func(t *testing.T) {
		refused(t, `type T @softDelete(flag: "deleted") { id: ID! deleted: String }`,
			"the field must be Boolean, not String")
	})

	t.Run("the time is a DateTime", func(t *testing.T) {
		refused(t, `type T @softDelete(flag: "deleted", at: "when") { id: ID! deleted: Boolean when: String }`,
			"the field must be DateTime, not String")
	})

	t.Run("the unit is one edge", func(t *testing.T) {
		refused(t, `
			type T @softDelete(flag: "deleted", unit: "inDeletion") { id: ID! deleted: Boolean inDeletion: [D] }
			type D { id: ID! note: String }`,
			"the field must hold one value, not a list")
		refused(t, `type T @softDelete(flag: "deleted", unit: "inDeletion") { id: ID! deleted: Boolean inDeletion: String }`,
			"the field must be an edge to a type")
	})

	t.Run("the limit is a positive number", func(t *testing.T) {
		refused(t, `type T @softDelete(flag: "deleted", limit: 0) { id: ID! deleted: Boolean }`,
			"limit must be a positive integer")
	})

	t.Run("the flag is searched by, and the claim is a claim's name", func(t *testing.T) {
		refused(t, `type T @softDelete(flag: "deleted") { id: ID! deleted: Boolean }`,
			"deleted needs @search, so that queries can leave the flagged records out")
		refused(t, `type T @softDelete(flag: "deleted", includeClaim: "$del") { id: ID! deleted: Boolean @search }`,
			"names a claim of the caller's token, without `$`")
		refused(t, `type T @softDelete(flag: "deleted", includeClaim: "dgraph.derived.x") { id: ID! deleted: Boolean @search }`,
			"are the engine's, and no token sets them")
		refused(t, `
			interface R @softDelete(flag: "deleted") { id: ID! deleted: Boolean @search }
			interface U @softDelete(includeClaim: "del") { id: ID! }
			type T implements R & U { name: String }`,
			"needs `flag`: it is the flagged records the claim shows")
		require.NoError(t, load(`type T @softDelete(flag: "deleted", includeClaim: "del") { id: ID! deleted: Boolean @search }`))
	})

	t.Run("an owned edge needs soft delete on the owner", func(t *testing.T) {
		refused(t, `
			type Owner { id: ID! has: [Owned] @cascadeDelete(soft: true) @hasInverse(field: owner) }
			type Owned @softDelete(flag: "deleted") { id: ID! deleted: Boolean owner: Owner }`,
			"needs @softDelete on Owner")
	})

	t.Run("an owned edge needs soft delete on the owned type", func(t *testing.T) {
		refused(t, `
			type Owner @softDelete(flag: "deleted") { id: ID! deleted: Boolean has: [Owned] @cascadeDelete(soft: true) @hasInverse(field: owner) }
			type Owned { id: ID! owner: Owner }`,
			"needs @softDelete on Owned")
	})

	t.Run("an owned edge needs an inverse", func(t *testing.T) {
		refused(t, `
			type Owner @softDelete(flag: "deleted") { id: ID! deleted: Boolean has: [Owned] @cascadeDelete(soft: true) }
			type Owned @softDelete(flag: "deleted") { id: ID! deleted: Boolean }`,
			"needs @hasInverse")
	})

	t.Run("an owned edge takes every record", func(t *testing.T) {
		const owned = `type Owned @softDelete(flag: "deleted") { id: ID! deleted: Boolean owner: Owner }`
		refused(t, `
			type Owner @softDelete(flag: "deleted") { id: ID! deleted: Boolean has: [Owned] @cascadeDelete(soft: true, depth: 2) @hasInverse(field: owner) }`+owned,
			"cannot be used with depth")
		// with onlyIfOrphan the edge is to items, which other records may hold too: allowed
		_, err := NewHandler(`
			type Owner @softDelete(flag: "deleted") { id: ID! deleted: Boolean @search has: [Owned] @cascadeDelete(soft: true, onlyIfOrphan: true) @hasInverse(field: owner) }
			type Owned @softDelete(flag: "deleted") { id: ID! deleted: Boolean @search owner: [Owner] }`, false)
		require.NoError(t, err)
		refused(t, `
			type Owner @softDelete(flag: "deleted") { id: ID! deleted: Boolean has: [Owned] @cascadeDelete(soft: true, authMode: "filter") @hasInverse(field: owner) }`+owned,
			`cannot be used with authMode "filter"`)
	})
}

// A type that declares a soft delete flag is given trash{X} and restore{X}. Each stands
// for the update of the flag: it is an update mutation of that type, with the update's
// input.
func TestSoftDeleteVerbs(t *testing.T) {
	sch := softDeleteTestSchema(t, softDeleteSchema)

	updates := sch.Mutations(UpdateMutation)
	require.Contains(t, updates, "trashCompany")
	require.Contains(t, updates, "restoreCompany")
	// Deletion is the unit: its verbs are not updates of a flag. They work, a slice a
	// call, on the records it holds.
	require.NotContains(t, updates, "trashDeletion")
	require.NotContains(t, updates, "restoreDeletion")
	require.ElementsMatch(t, []string{"trashDeletion", "restoreDeletion"}, sch.Mutations(SoftSliceMutation))
	unit := softDeleteTestType(t, sch, "Deletion")
	var held []string
	for _, m := range unit.SoftUnitMembers() {
		held = append(held, m.Name())
	}
	require.Equal(t, []string{"Application", "Candidate", "Company", "Contact", "Job"}, held)
	require.Equal(t, "deleteDeletion", unit.MutationFor("delete"))
	require.Empty(t, softDeleteTestType(t, sch, "Company").SoftUnitMembers())

	mutationOf := func(gql string, vars map[string]interface{}) Mutation {
		op, err := sch.Operation(&Request{Query: gql, Variables: vars})
		require.NoError(t, err)
		require.Len(t, op.Mutations(), 1)
		return op.Mutations()[0]
	}

	t.Run("trash is an update that sets the flag", func(t *testing.T) {
		m := mutationOf(`mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`, nil)
		require.Equal(t, UpdateMutation, m.MutationType())
		require.Equal(t, "Company", m.MutatedType().Name())
		require.Equal(t, map[string]interface{}{
			"filter": map[string]interface{}{"id": []interface{}{"0x1"}},
			"set":    map[string]interface{}{"deleted": true},
		}, m.ArgValue(InputArgName))
	})

	t.Run("what is written into the input is kept", func(t *testing.T) {
		m := mutationOf(`mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`, nil)
		m.ArgValue(InputArgName).(map[string]interface{})["set"].(map[string]interface{})["name"] = "kept"
		require.Equal(t, "kept",
			m.ArgValue(InputArgName).(map[string]interface{})["set"].(map[string]interface{})["name"])
	})

	t.Run("trash into a unit made earlier", func(t *testing.T) {
		m := mutationOf(`mutation($d: ID) { trashCompany(filter: {id: ["0x1"]}, inDeletion: $d) { numUids } }`,
			map[string]interface{}{"d": "0x70"})
		require.Equal(t, map[string]interface{}{
			"deleted":    true,
			"inDeletion": map[string]interface{}{"id": "0x70"},
		}, m.ArgValue(InputArgName).(map[string]interface{})["set"])
	})

	t.Run("restore is an update that clears the flag", func(t *testing.T) {
		m := mutationOf(`mutation { restoreCompany(filter: {id: ["0x1"]}) { numUids } }`, nil)
		require.Equal(t, UpdateMutation, m.MutationType())
		require.Equal(t, map[string]interface{}{"deleted": false},
			m.ArgValue(InputArgName).(map[string]interface{})["set"])
	})

	t.Run("an update keeps its own input", func(t *testing.T) {
		m := mutationOf(`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {name: "a"}}) { numUids } }`, nil)
		require.Equal(t, map[string]interface{}{"name": "a"},
			m.ArgValue(InputArgName).(map[string]interface{})["set"])
	})
}

const restrictDeleteSchema = `
	type Status {
		id: ID!
		name: String
		usedBy: [Ticket] @restrictDelete @hasInverse(field: status)
	}
	type Ticket {
		id: ID!
		title: String
		status: Status
	}`

func TestRestrictDeleteAsDeclared(t *testing.T) {
	sch := softDeleteTestSchema(t, restrictDeleteSchema)
	require.Equal(t, []string{"Status.usedBy"},
		softDeleteFieldNames(softDeleteTestType(t, sch, "Status").RestrictDeleteFields()))
	require.Empty(t, softDeleteTestType(t, sch, "Ticket").RestrictDeleteFields())
}

func TestRestrictDeleteValidation(t *testing.T) {
	load := func(sch string) error {
		_, err := NewHandler(sch, false)
		return err
	}
	require.NoError(t, load(restrictDeleteSchema))

	for name, tc := range map[string]struct{ schema, want string }{
		"not on a scalar": {
			`type Status { id: ID! name: String @restrictDelete }`,
			"Type Status; Field name: @restrictDelete can only be used on an edge to a type or an interface, not String",
		},
		"not with a cascade": {
			`type Status { id: ID! usedBy: [Ticket] @restrictDelete @cascadeDelete }
			 type Ticket { id: ID! title: String }`,
			"Type Status; Field usedBy: @restrictDelete cannot be used with @cascadeDelete",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := load(tc.schema)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestRefuseIfValidation(t *testing.T) {
	load := func(edge string) error {
		_, err := NewHandler(`
		interface Record @softDelete(flag: "deleted") { id: ID! deleted: Boolean @search }
		enum AdStatus { DRAFT ACTIVE }
		type Job implements Record {
			title: String
			hasAd: [Ad] `+edge+` @hasInverse(field: forJob)
		}
		type Ad implements Record { status: AdStatus @search  body: String  forJob: Job }`, false)
		return err
	}
	require.NoError(t, load(`@cascadeDelete(soft: true, refuseIf: "{ status: { in: [ACTIVE] } }", refuseReason: "close it")`))

	for name, tc := range map[string]struct{ edge, want string }{
		"not a filter":          {`@cascadeDelete(soft: true, refuseIf: "status = ACTIVE")`, "has a refuseIf that is not a filter on Ad"},
		"not a field":           {`@cascadeDelete(soft: true, refuseIf: "{ state: { eq: ACTIVE } }")`, "has a refuseIf on state, which is not a field of Ad"},
		"a field with no index": {`@cascadeDelete(soft: true, refuseIf: "{ body: { anyofterms: x } }")`, "has a refuseIf on Ad.body, which has no @search to filter by"},
	} {
		t.Run(name, func(t *testing.T) {
			err := load(tc.edge)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

// Owned edges that come round to the type they started from are refused when the schema
// is loaded: the walk of what a record owns stops at a type it has been through, so part
// of what is owned would be left out of a delete with nothing said.
func TestOwnedEdgesDoNotComeRound(t *testing.T) {
	for name, types := range map[string]string{
		"a type that owns its own type": `
			type Folder implements Record {
				name: String
				inFolder: Folder
				hasFolder: [Folder] @cascadeDelete(soft: true) @hasInverse(field: inFolder)
			}`,
		"through another type": `
			type Folder implements Record {
				name: String
				inFile: File
				hasFile: [File] @cascadeDelete(soft: true) @hasInverse(field: inFolder)
			}
			type File implements Record {
				name: String
				inFolder: Folder
				hasFolder: [Folder] @cascadeDelete(soft: true) @hasInverse(field: inFile)
			}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewHandler(`
			interface Record @softDelete(flag: "deleted") {
				id: ID!
				deleted: Boolean @search
			}`+types, false)
			require.Error(t, err)
			require.Contains(t, err.Error(), "comes round to Folder again")
		})
	}
}

// `pending` names a Boolean field of the unit's type, with @search: it is how the units
// with records left to take are found.
func TestPendingNamesAFieldOfTheUnit(t *testing.T) {
	load := func(args, unit string) error {
		_, err := NewHandler(`
		interface Record @softDelete(flag: "deleted"`+args+`) {
			id: ID!
			deleted: Boolean @search
			inDeletion: Deletion @hasInverse(field: hasRecord)
		}
		type Deletion {
			id: ID!
			`+unit+`
			hasRecord: [Record]
		}
		type Company implements Record {
			name: String
		}`, false)
		return err
	}
	require.NoError(t, load(`, unit: "inDeletion", pending: "pending"`, `pending: Boolean @search`))
	for want, c := range map[string][2]string{
		"needs `unit`":                     {`, pending: "pending"`, `pending: Boolean @search`},
		"has no field pending":             {`, unit: "inDeletion", pending: "pending"`, `note: String`},
		"Deletion.pending must be Boolean": {`, unit: "inDeletion", pending: "pending"`, `pending: String @search(by: [hash])`},
		"Deletion.pending needs @search":   {`, unit: "inDeletion", pending: "pending"`, `pending: Boolean`},
	} {
		err := load(c[0], c[1])
		require.Error(t, err, want)
		require.Contains(t, err.Error(), want)
	}
}

// A trash{X} or restore{X} is told to the webhook the update of the type is told to, and
// to none where the type asks for none.
func TestAVerbIsToldAsTheUpdateItStandsFor(t *testing.T) {
	handler, err := NewHandler(`
	interface Record @softDelete(flag: "deleted") {
		id: ID!
		deleted: Boolean @search
	}
	type Company implements Record @lambdaOnMutate(add: true, update: true, delete: false) {
		name: String
	}
	type Contact implements Record @lambdaOnMutate(add: true, update: false, delete: false) {
		name: String
	}
	type Note implements Record {
		text: String
	}`, false)
	require.NoError(t, err)
	sch, err := FromString(handler.GQLSchema(), 0)
	require.NoError(t, err)
	told := func(gql string) bool {
		op, err := sch.Operation(&Request{Query: gql})
		require.NoError(t, err)
		return op.Mutations()[0].HasLambdaOnMutate()
	}
	require.True(t, told(`mutation { updateCompany(input: {filter: {id: ["0x1"]}, set: {name: "a"}}) { numUids } }`))
	require.True(t, told(`mutation { trashCompany(filter: {id: ["0x1"]}) { numUids } }`))
	require.True(t, told(`mutation { restoreCompany(filter: {id: ["0x1"]}) { numUids } }`))
	require.False(t, told(`mutation { trashContact(filter: {id: ["0x1"]}) { numUids } }`))
	require.False(t, told(`mutation { trashNote(filter: {id: ["0x1"]}) { numUids } }`))
}
