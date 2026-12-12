/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"fmt"

	"github.com/pkg/errors"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
)

// A delete of a node is refused while an edge marked @restrictDelete holds anything
// (schema/restrict_delete.go). The refusal is part of the delete's own upsert: a variable
// for each such edge finds the nodes that still hold one, every mutation of the upsert is
// conditional on all of them being empty, and a block answers with one node for the
// message. So the check and the delete read the same snapshot, with no query before it.

const (
	restrictBlock = "restrictDelete_%d"
	restrictVar   = "restrictDelete%d"
)

// guardRestrictedDelete adds the variables, the conditions and the answering blocks for
// the @restrictDelete edges of typ to a delete's upsert.
func guardRestrictedDelete(typ schema.Type, upsert *UpsertMutation) {
	if typ == nil || upsert == nil || !definesVar(upsert.Query, MutationQueryVar) {
		return
	}
	for i, f := range typ.RestrictDeleteFields() {
		variable := fmt.Sprintf(restrictVar, i+1)
		held := &dql.FilterTree{Func: &dql.Function{Name: "has", Args: []dql.Arg{{Value: f.DgraphPredicate()}}}}
		upsert.Query = append(upsert.Query,
			&dql.GraphQuery{
				Var:    variable,
				Attr:   "var",
				Func:   uidOfVar(MutationQueryVar),
				Filter: held,
			},
			&dql.GraphQuery{
				Attr:     fmt.Sprintf(restrictBlock, i+1),
				Func:     uidOfVar(variable),
				Args:     map[string]string{"first": "1"},
				Children: []*dql.GraphQuery{{Attr: "uid"}},
			})
		for _, m := range upsert.Mutations {
			m.Cond = andCond(m.Cond, fmt.Sprintf("eq(len(%s), 0)", variable))
		}
	}
}

// checkRestrictedDelete reads the answers of the blocks guardRestrictedDelete added.
func checkRestrictedDelete(typ schema.Type, result map[string]interface{}) error {
	if typ == nil {
		return nil
	}
	for i, f := range typ.RestrictDeleteFields() {
		if held := blockUIDs(result, fmt.Sprintf(restrictBlock, i+1)); len(held) > 0 {
			return errors.Errorf(
				"%s %s cannot be deleted while a %s refers to it (%s): move it off first",
				typ.Name(), some(held), f.Type().Name(), f.Name())
		}
	}
	return nil
}
