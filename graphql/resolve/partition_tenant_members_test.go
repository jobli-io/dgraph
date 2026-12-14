/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

const narrowSchema = `
type Space @tenant(claim: "ws", name: "name") {
	id: ID!
	name: String! @id
	hasBoard: [Board] @hasInverse(field: inSpace)
	hasNote: [Note]
}
type Board {
	id: ID!
	title: String
	inSpace: Space
}
type Note {
	id: ID!
	text: String
	about: Board
}
`

func spaceType(t *testing.T) schema.Type {
	sch := test.LoadSchemaFromString(t, narrowSchema)
	op, err := sch.Operation(&schema.Request{Query: `query { querySpace { id } }`})
	require.NoError(t, err)
	return op.Queries()[0].Type()
}

// memberScan is the block tenantRecordQuestion makes for a member cascade: every
// record of typ whose edge leads to a tenant that meets a condition.
func memberScan(name, typ, edge string) *dql.GraphQuery {
	return &dql.GraphQuery{
		Attr:    "var",
		Var:     name,
		Func:    &dql.Function{Name: "type", Args: []dql.Arg{{Value: typ}}},
		Cascade: []string{"__all__"},
		Children: []*dql.GraphQuery{
			{Attr: "dgraph.type"},
			{
				Attr:     edge,
				Filter:   &dql.FilterTree{Func: &dql.Function{Name: "eq", Args: []dql.Arg{{Value: "Space.name"}, {Value: `"s1"`}}}},
				Children: []*dql.GraphQuery{{Attr: "Space.name"}},
			},
		},
	}
}

func uidIn(pred, v string) *dql.FilterTree {
	return &dql.FilterTree{Func: &dql.Function{Name: "uid_in", Args: []dql.Arg{{Value: pred}, {Value: "uid(" + v + ")"}}}}
}

func TestNarrowMemberScansAsksTheTenantRecord(t *testing.T) {
	space := spaceType(t)
	blocks := []*dql.GraphQuery{memberScan("S_Auth1", "Board", "Board.inSpace")}
	filter := uidIn("Space.hasBoard", "S_Auth1")
	out := narrowMemberScans(blocks, filter, "Space_1", space)
	require.Len(t, out, 2)
	got := dgraph.AsString(out)
	fmt.Println(got)
	// the condition is asked of the one record, and a member of its edge stands for the rest
	require.Contains(t, got, `S_Auth1_tenant as var(func: uid(Space_1)) @filter(eq(Space.name, "s1")) @cascade`)
	require.Contains(t, got, `var(func: uid(S_Auth1_tenant))`)
	require.Contains(t, got, `S_Auth1 as Space.hasBoard @filter((type(Board) AND has(Board.inSpace))) (first: 1)`)
	require.NotContains(t, got, "func: type(Board)")
	// the filter that uses it is unchanged
	require.Equal(t, "uid(S_Auth1)", filter.Func.Args[1].Value)
}

func TestNarrowMemberScansLeavesOtherShapes(t *testing.T) {
	space := spaceType(t)
	cases := map[string]struct {
		blocks []*dql.GraphQuery
		filter *dql.FilterTree
	}{
		"used elsewhere too": {
			blocks: []*dql.GraphQuery{memberScan("S_Auth1", "Board", "Board.inSpace"),
				{Attr: "var", Func: &dql.Function{Name: "uid", Args: []dql.Arg{{Value: "uid(S_Auth1)"}}}}},
			filter: uidIn("Space.hasBoard", "S_Auth1"),
		},
		"used not through uid_in": {
			blocks: []*dql.GraphQuery{memberScan("S_Auth1", "Board", "Board.inSpace")},
			filter: &dql.FilterTree{Func: &dql.Function{Name: "uid", Args: []dql.Arg{{Value: "uid(S_Auth1)"}}}},
		},
		"P is not a field of the tenant": {
			blocks: []*dql.GraphQuery{memberScan("S_Auth1", "Board", "Board.inSpace")},
			filter: uidIn("Note.about", "S_Auth1"),
		},
		"E does not lead to the tenant": {
			blocks: []*dql.GraphQuery{memberScan("S_Auth1", "Note", "Note.about")},
			filter: uidIn("Space.hasNote", "S_Auth1"),
		},
		"used through two edges": {
			blocks: []*dql.GraphQuery{memberScan("S_Auth1", "Board", "Board.inSpace")},
			filter: &dql.FilterTree{Op: "or", Child: []*dql.FilterTree{uidIn("Space.hasBoard", "S_Auth1"), uidIn("Space.hasNote", "S_Auth1")}},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			before := dgraph.AsString(c.blocks)
			out := narrowMemberScans(c.blocks, c.filter, "Space_1", space)
			require.Equal(t, before, dgraph.AsString(out))
			require.True(t, strings.Contains(dgraph.AsString(out), "func: type("))
		})
	}
}
