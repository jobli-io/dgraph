/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/pkg/errors"
)

// The rules of an update, asked about each record it names.
//
// An update that names several records is written as one `set` for all of them:
//
//	{ "uid": "uid(x)", "JobAd.title": "new" }
//
// Its rules (@default, @transform, @validate) read the record they are about: `before`
// is the record as stored, `after` is the record with the update applied. They used to
// be asked once, about the records merged into one map, the last record read winning
// each field. A rule that keeps a stored value (`status` defaults to `before.status`,
// a file's `link` is made from `after.sId`) then wrote one record's value onto all of
// them: a live ad went back to draft with its neighbour, two releases held one manifest,
// two restored files one link.
//
// So the rules are asked about each record, with that record's own stored values: the
// update is rewritten once for each record, from the same starting state, and the
// results are compared field by field.
//
//   - A field every record comes to the same value for stays in the one `set`.
//
//   - A field the records come to different values for (or that some write and some do
//     not) is taken out of it and written for each record in its own mutation, under
//     its own block, as a new record of one record is (owned_per_record.go):
//
//     x_p0 as var(func: uid(x)) @filter(uid(0x1))
//     @if(<the update's conditions> AND eq(len(x_p0), 1))
//     { "uid": "uid(x_p0)", "JobAd.status": "ACTIVE" }
//
//     x still decides which records are written: one the update's filter or rules leave
//     out when the upsert runs gets nothing.
//
//   - A refusal of any record refuses the update, as a refusal of one record always did.
//
//   - Where the records differ in more than values (the update's own blocks, conditions
//     or deletes, the soft-delete state, or a new record also named elsewhere in the
//     set), the update is refused, naming the field: writing it as one would be wrong,
//     and it cannot be split safely. It can be sent a record at a time.
//
// An update of one record is rewritten as it always was. Past perRecordMax records an
// update whose records come to different values is refused, and asked to be sent in
// pages: that many blocks are the most one mutation is given.
const perRecordMax = ownedPerRecordMax

// perRecordVar is the name of the block that holds record i of an update.
func perRecordVar(i int) string { return fmt.Sprintf("%s_p%d", MutationQueryVar, i) }

// rewriteStart is what rewriting an update starts from: each record's rewrite starts
// from its own copy, so that what one rewrite notes is not seen by the next, and the
// names each gives its variables and new records are the same.
type rewriteStart struct {
	varGen      *VariableGenerator
	xm          *xidMetadata
	idExistence map[string]string
	set, del    map[string]interface{}
}

func newRewriteStart(varGen *VariableGenerator, xm *xidMetadata, idExistence map[string]string,
	set, del map[string]interface{}) *rewriteStart {
	return &rewriteStart{
		varGen:      cloneVarGen(varGen),
		xm:          cloneXidMetadata(xm),
		idExistence: cloneStrings(idExistence),
		set:         deepCopyMap(set),
		del:         deepCopyMap(del),
	}
}

// copy returns a fresh copy of the start, for one record's rewrite.
func (s *rewriteStart) copy() *rewriteStart {
	return newRewriteStart(s.varGen, s.xm, s.idExistence, s.set, s.del)
}

// recordRewrite is one record's rewrite of an update's set.
type recordRewrite struct {
	uid  string
	frag *mutationFragment
}

// splitPerRecord compares the set each record of an update came to (rewrites[0] is the
// update's own set, urw.setFrag) and moves out of the update's own set every field the
// records differ on. It returns the blocks and mutations that write those fields for
// each record, or an error that refuses the update when the records cannot be written
// apart. cond is the condition the update's own set is written under.
func splitPerRecord(typ schema.Type, rewrites []recordRewrite, cond string) (
	[]*dql.GraphQuery, []*dgoapi.Mutation, error) {

	if len(rewrites) < 2 {
		return nil, nil, nil
	}
	main := rewrites[0].frag
	if main == nil {
		return nil, nil, nil
	}
	root, ok := main.fragment.(map[string]interface{})
	if !ok {
		return nil, nil, nil
	}
	roots := make([]map[string]interface{}, len(rewrites))
	// the first record's own values, as they are before they are taken out of the set
	roots[0] = make(map[string]interface{}, len(root))
	for k, v := range root {
		roots[0][k] = v
	}
	for i := 1; i < len(rewrites); i++ {
		f := rewrites[i].frag
		if f == nil {
			return nil, nil, refusal(typ, "", "the rules write nothing for some of the records")
		}
		r, ok := f.fragment.(map[string]interface{})
		if !ok {
			return nil, nil, refusal(typ, "", "the rules write the records differently")
		}
		roots[i] = r
		// what is not a value of the record itself has to be the same for every record
		if !sameStrings(main.conditions, f.conditions) {
			return nil, nil, refusal(typ, "", "the rules put different conditions on the records")
		}
		if !sameJSON(main.deletes, f.deletes) {
			return nil, nil, refusal(typ, "", "the rules remove different values from the records")
		}
		if dgraph.AsString(main.queries) != dgraph.AsString(f.queries) {
			return nil, nil, refusal(typ, "", "the rules read different records for the records")
		}
	}

	// the fields the records differ on
	keys := map[string]bool{}
	for _, r := range roots {
		for k := range r {
			keys[k] = true
		}
	}
	var differ []string
	for k := range keys {
		if k == "uid" {
			continue
		}
		first, inFirst := roots[0][k]
		for _, r := range roots[1:] {
			v, in := r[k]
			if in != inFirst || !sameJSON(first, v) {
				differ = append(differ, k)
				break
			}
		}
	}
	if len(differ) == 0 {
		return nil, nil, nil
	}
	sort.Strings(differ)
	if len(rewrites) > perRecordMax {
		return nil, nil, refusal(typ, predField(typ, differ[0]), fmt.Sprintf(
			"the rules give the %d records different values; update at most %d at a time",
			len(rewrites), perRecordMax))
	}
	if cfg := typ.SoftDelete(); cfg != nil {
		for _, k := range differ {
			if k == cfg.FlagPred || k == cfg.AtPred || k == cfg.UnitPred || k == cfg.PickedPred {
				return nil, nil, refusal(typ, predField(typ, k), "the rules give the records a different Trash state")
			}
		}
	}

	// A new record written in a field the records differ on is written once for each of
	// them, under a name of its own. It cannot also be named from what stays shared.
	shared := map[string]interface{}{}
	for k, v := range root {
		if !contains(differ, k) {
			shared[k] = v
		}
	}
	sharedNodes := map[string]bool{}
	blankNodes(shared, sharedNodes)
	blankNodes(main.deletes, sharedNodes)
	for i, rw := range rewrites {
		for _, k := range differ {
			mine := map[string]bool{}
			blankNodes(roots[i][k], mine)
			for n := range mine {
				if sharedNodes[n] {
					return nil, nil, refusal(typ, predField(typ, k),
						"the rules make a record that is named both for each record and for them all")
				}
				if _, isNew := rw.frag.newNodes[n]; !isNew {
					return nil, nil, refusal(typ, predField(typ, k),
						"the rules name a record that is not made here")
				}
			}
		}
	}

	for _, k := range differ {
		delete(root, k)
	}
	var queries []*dql.GraphQuery
	var mutations []*dgoapi.Mutation
	for i, rw := range rewrites {
		n, err := strconv.ParseUint(strings.TrimPrefix(rw.uid, "0x"), 16, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("a record the update names has no ID to write for: %q", rw.uid)
		}
		set := perRecordVar(i)
		suffix := fmt.Sprintf("_p%d", i)
		one := map[string]interface{}{"uid": fmt.Sprintf("uid(%s)", set)}
		for _, k := range differ {
			if v, in := roots[i][k]; in {
				one[k] = forRecord(v, suffix, set)
			}
		}
		if len(one) == 1 {
			continue
		}
		queries = append(queries, &dql.GraphQuery{
			Var:    set,
			Attr:   "var",
			Func:   &dql.Function{Name: "uid", Args: []dql.Arg{{Value: MutationQueryVar}}},
			Filter: &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: []uint64{n}}},
		})
		b, err := json.Marshal(one)
		if err != nil {
			return nil, nil, err
		}
		mutations = append(mutations, &dgoapi.Mutation{
			SetJson: b,
			Cond:    andCond(cond, fmt.Sprintf("eq(len(%s), 1)", set)),
		})
		// the new records are known by their new names
		mine := map[string]bool{}
		for _, k := range differ {
			blankNodes(roots[i][k], mine)
		}
		for name := range mine {
			if t, ok := rw.frag.newNodes[name]; ok {
				delete(main.newNodes, name)
				if main.newNodes == nil {
					main.newNodes = map[string]schema.Type{}
				}
				main.newNodes[name+suffix] = t
			}
		}
	}
	return queries, mutations, nil
}

func refusal(typ schema.Type, field, why string) error {
	if field != "" {
		return errors.Errorf("Type %s; %s: %s; update these records one at a time", typ.Name(), field, why)
	}
	return errors.Errorf("Type %s; %s; update these records one at a time", typ.Name(), why)
}

// predField is the GraphQL name of a predicate of typ, or the predicate where none is.
func predField(typ schema.Type, pred string) string {
	for _, f := range typ.Fields() {
		if typ.DgraphPredicate(f.Name()) == pred {
			return f.Name()
		}
	}
	return pred
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sameJSON reports whether a and b are written the same.
func sameJSON(a, b interface{}) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

func deepCopyMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		return deepCopyMap(t)
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, c := range t {
			out[i] = deepCopyValue(c)
		}
		return out
	case []map[string]interface{}:
		out := make([]map[string]interface{}, len(t))
		for i, c := range t {
			out[i] = deepCopyMap(c)
		}
		return out
	}
	return v
}

func cloneStrings(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneBools(m map[string]bool) map[string]bool {
	if m == nil {
		return nil
	}
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneSet[K comparable](m map[K]struct{}) map[K]struct{} {
	if m == nil {
		return nil
	}
	out := make(map[K]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

func cloneVarGen(v *VariableGenerator) *VariableGenerator {
	if v == nil {
		return nil
	}
	out := *v
	out.xidVarNameMap = cloneStrings(v.xidVarNameMap)
	out.settledBlocks = cloneSet(v.settledBlocks)
	out.ruleReads = cloneSet(v.ruleReads)
	out.ruleInverse = cloneSet(v.ruleInverse)
	return &out
}

func cloneXidMetadata(xm *xidMetadata) *xidMetadata {
	if xm == nil {
		return nil
	}
	out := *xm
	out.variableObjMap = make(map[string]map[string]interface{}, len(xm.variableObjMap))
	for k, v := range xm.variableObjMap {
		out.variableObjMap[k] = deepCopyMap(v)
	}
	out.seenAtTopLevel = cloneBools(xm.seenAtTopLevel)
	out.seenUIDs = cloneBools(xm.seenUIDs)
	out.variableOldValueMap = make(map[string]map[string]interface{}, len(xm.variableOldValueMap))
	for k, v := range xm.variableOldValueMap {
		out.variableOldValueMap[k] = v // read, never written
	}
	out.forwardRefs = cloneStrings(xm.forwardRefs)
	out.blankNodeResolutions = cloneStrings(xm.blankNodeResolutions)
	out.pendingForwardRefs = make(map[string]*pendingForwardRef, len(xm.pendingForwardRefs))
	for k, v := range xm.pendingForwardRefs {
		if v == nil {
			continue
		}
		p := *v
		p.refObjs = append([]map[string]interface{}(nil), v.refObjs...)
		p.xids = append([]schema.FieldDefinition(nil), v.xids...)
		out.pendingForwardRefs[k] = &p
	}
	out.pendingScope = append([]*dql.GraphQuery(nil), xm.pendingScope...)
	out.pendingChecks = append([]*refScopeCheck(nil), xm.pendingChecks...)
	if xm.refScopes != nil {
		out.refScopes = make(map[string]*refScopeCheck, len(xm.refScopes))
		for k, v := range xm.refScopes {
			out.refScopes[k] = v
		}
	}
	out.softVerbRows = xm.softVerbRows
	out.matched = xm.matched
	return &out
}

// recordBeforeKey is the key a record an update names keeps its stored values under, by
// its ID, beside the update's own (UpdateMutationFilterVar).
func recordBeforeKey(uid string) string { return UpdateMutationFilterVar + ":" + uid }
