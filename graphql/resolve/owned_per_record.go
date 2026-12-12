/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
)

// A new record under each record an update changes.
//
// An update of several records in one mutation writes its `set` once, for all of them:
//
//	{ "uid": "uid(x)", "T.audit": [{ "uid": "_:A1", "A.of": { "uid": "uid(x)" }, ... }] }
//
// A new record in it (a blank node: one the caller sends, or one a @default makes, as
// the record of an update is made) is therefore one record, tied to every record the
// update changed. Where the edge back says the new record is of one record (the
// inverse holds one value, not a list) that is wrong three ways: the edge back keeps
// only the last of them, the record is one history entry for many records, and a delete
// of any one of them that takes what it owns takes the entry from the rest.
//
// So such a record is written once for each record the update changes. The records are
// known before the update is rewritten (the query that reads their old values), and
// each gets its own block and its own mutation in the same upsert:
//
//	x_r0 as var(func: uid(x)) @filter(uid(0x1))
//	@if(<the update's conditions> AND eq(len(x_r0), 1))
//	{ "uid": "uid(x_r0)", "T.audit": [{ "uid": "_:A1_r0", "A.of": { "uid": "uid(x_r0)" }, ... }] }
//
// x is still what decides: a record the update's filter or rules leave out when the
// upsert runs gets nothing. An update of one record is written as before. So is an edge
// whose inverse is a list or that has none (a note on several records is one note), a
// new record that has an @id field (two cannot have the same) or that makes other
// records in turn, and an update of more records than ownedPerRecordMax.

// ownedPerRecordMax is the most records an update writes a new record apiece for. It is
// the size of the largest page; a deployment's limit on one mutation is no more.
const ownedPerRecordMax = 1000

// ownedOnUpdate reports whether an update of typ with this `set` may make a new record
// that is of one record only: a field with an inverse that holds one value, which the
// caller writes or a @default of the update fills. It is what decides whether the
// records an update names are read before it is rewritten.
func ownedOnUpdate(typ schema.Type, set map[string]interface{}) bool {
	for _, f := range typ.FieldsInDefaultValueEvaluationOrder("update") {
		if f.HasDefault("update") && ownedByOne(f) {
			return true
		}
	}
	for _, f := range typ.Fields() {
		if _, written := set[f.Name()]; written && ownedByOne(f) {
			return true
		}
	}
	return false
}

func ownedByOne(f schema.FieldDefinition) bool {
	if f == nil || f.Type() == nil || f.IsID() {
		return false
	}
	inv := f.Inverse()
	if inv == nil || inv.Type() == nil || inv.Type().ListType() != nil {
		return false
	}
	for _, cf := range f.Type().Fields() {
		if cf.HasIDDirective() {
			return false
		}
	}
	return true
}

// blankNodes returns the names of the new nodes written in v, to any depth.
func blankNodes(v interface{}, into map[string]bool) {
	switch t := v.(type) {
	case map[string]interface{}:
		if uid, ok := t["uid"].(string); ok && strings.HasPrefix(uid, "_:") {
			into[strings.TrimPrefix(uid, "_:")] = true
		}
		for _, c := range t {
			blankNodes(c, into)
		}
	case []interface{}:
		for _, c := range t {
			blankNodes(c, into)
		}
	}
}

// forRecord returns a copy of v written for one record: every new node renamed with
// suffix, and every mention of the records the update names made a mention of this one.
func forRecord(v interface{}, suffix, set string) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, c := range t {
			out[k] = forRecord(c, suffix, set)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, c := range t {
			out[i] = forRecord(c, suffix, set)
		}
		return out
	case string:
		if strings.HasPrefix(t, "_:") {
			return t + suffix
		}
		if t == MutationQueryVarUID {
			return fmt.Sprintf("uid(%s)", set)
		}
	}
	return v
}

// ownedPerRecord takes, out of the set of an update of typ, each new record that is of
// one record only, and returns the blocks and mutations that write it once for each of
// the records named (uids). cond is the condition the update's own set is written
// under. Nothing is changed where there is nothing to split.
func ownedPerRecord(typ schema.Type, frag *mutationFragment, uids []string, cond string) (
	[]*dql.GraphQuery, []*dgoapi.Mutation, error) {

	if frag == nil || len(uids) < 2 || len(uids) > ownedPerRecordMax {
		return nil, nil, nil
	}
	root, ok := frag.fragment.(map[string]interface{})
	if !ok {
		return nil, nil, nil
	}
	owned := map[string]interface{}{}
	names := map[string]bool{}
	for _, f := range typ.Fields() {
		if !ownedByOne(f) {
			continue
		}
		pred := typ.DgraphPredicate(f.Name())
		v, written := root[pred]
		if !written {
			continue
		}
		// only records that are new, and that make no other record in turn
		mine := map[string]bool{}
		blankNodes(v, mine)
		top := 0
		switch t := v.(type) {
		case map[string]interface{}:
			top = 1
			if uid, _ := t["uid"].(string); !strings.HasPrefix(uid, "_:") {
				top = -1
			}
		case []interface{}:
			for _, c := range t {
				m, _ := c.(map[string]interface{})
				if uid, _ := m["uid"].(string); m == nil || !strings.HasPrefix(uid, "_:") {
					top = -1
					break
				}
				top++
			}
		}
		if top <= 0 || top != len(mine) {
			continue
		}
		owned[pred] = v
		for n := range mine {
			names[n] = true
		}
	}
	if len(owned) == 0 {
		return nil, nil, nil
	}
	for pred := range owned {
		delete(root, pred)
	}
	var queries []*dql.GraphQuery
	var mutations []*dgoapi.Mutation
	for i, uid := range uids {
		n, err := strconv.ParseUint(strings.TrimPrefix(uid, "0x"), 16, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("a record the update names has no ID to write for: %q", uid)
		}
		set := fmt.Sprintf("%s_r%d", MutationQueryVar, i)
		suffix := fmt.Sprintf("_r%d", i)
		queries = append(queries, &dql.GraphQuery{
			Var:    set,
			Attr:   "var",
			Func:   &dql.Function{Name: "uid", Args: []dql.Arg{{Value: MutationQueryVar}}},
			Filter: &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: []uint64{n}}},
		})
		one := map[string]interface{}{"uid": fmt.Sprintf("uid(%s)", set)}
		for pred, v := range owned {
			one[pred] = forRecord(v, suffix, set)
		}
		b, err := json.Marshal(one)
		if err != nil {
			return nil, nil, err
		}
		mutations = append(mutations, &dgoapi.Mutation{
			SetJson: b,
			Cond:    andCond(cond, fmt.Sprintf("eq(len(%s), 1)", set)),
		})
	}
	// the new records are known by their new names
	for name := range names {
		if t, ok := frag.newNodes[name]; ok {
			delete(frag.newNodes, name)
			for i := range uids {
				frag.newNodes[fmt.Sprintf("%s_r%d", name, i)] = t
			}
		}
	}
	return queries, mutations, nil
}
