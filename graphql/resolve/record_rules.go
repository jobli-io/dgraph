/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"strings"

	"github.com/dgraph-io/dgraph/v25/dql"
)

// Rules about the record itself, compiled as filters (SPIKE).
//
// An @auth rule is a query, and the rewriter compiles every one into a block of
// its own and filters the records by that block's result:
//
//	JobRoot as var(func: uid(Job_1), first: 25) @filter(uid(Job_Auth2))
//	Job_Auth2 as var(func: uid(Job_1)) @filter(NOT (eq(Recordable.deleted, true))) @cascade {
//	  dgraph.type
//	}
//
// Where the rule only tests the record's own values, the block is the same set
// as its filter applied to the records directly, and it costs a read of every
// record of the type. This file puts the filter where the block's result was:
//
//	JobRoot as var(func: uid(Job_1), first: 25) @filter(NOT (eq(Recordable.deleted, true)))
//
// It is a rewrite of what the rewriter produced, not of the rule, so it does not
// depend on how the rule was written or on partitions. A block is replaced only
// when all of this is true:
//
//   - it starts from the same records the filter is applied to
//   - its filter compares the record's own values and names no variable
//   - it selects dgraph.type and nothing else
//   - nothing but the filter uses its result
//
// The block also drops a node that has no type at all. To keep that, the filter
// is joined with type(T) unless the records are known to come from type(T).

var inlineRecordRulesOn bool

// EnableInlineRecordRules turns the rewrite on.
func EnableInlineRecordRules() {
	inlineRecordRulesOn = true
}

// ownValueFuncs are the filter functions that test a value of the record itself.
var ownValueFuncs = map[string]bool{
	"eq": true, "le": true, "lt": true, "ge": true, "gt": true, "between": true, "has": true,
	"anyofterms": true, "allofterms": true, "anyoftext": true, "alloftext": true, "regexp": true, "match": true,
}

// inlineRecordRules replaces, in filter, the result of every block of blocks that
// only tests the record itself by that block's own filter, and drops the block.
// filter must be one that is applied to records drawn from uid(root). typ, when
// not empty, is the Dgraph type those records are not yet known to have.
func inlineRecordRules(blocks []*dql.GraphQuery, filter *dql.FilterTree, root, typ string) (
	[]*dql.GraphQuery, *dql.FilterTree) {

	if !inlineRecordRulesOn || filter == nil || root == "" {
		return blocks, filter
	}
	kept := make([]*dql.GraphQuery, 0, len(blocks))
	for i, b := range blocks {
		if !testsOnlyTheRecord(b, root) || !usesVar(filter, b.Var) {
			kept = append(kept, b)
			continue
		}
		usedElsewhere := false
		for j, other := range blocks {
			if j != i && blockUsesVar(other, b.Var) {
				usedElsewhere = true
				break
			}
		}
		if usedElsewhere {
			kept = append(kept, b)
			continue
		}
		with := b.Filter
		if typ != "" {
			with = &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{
				{Func: &dql.Function{Name: "type", Args: []dql.Arg{{Value: typ}}}}, b.Filter}}
		}
		filter = replaceVar(filter, b.Var, with)
	}
	return kept, filter
}

// testsOnlyTheRecord reports whether b is
//
//	V as var(func: uid(root)) @filter(<own values>) @cascade { dgraph.type }
func testsOnlyTheRecord(b *dql.GraphQuery, root string) bool {
	if b == nil || b.Var == "" || b.Attr != "var" || b.Func == nil || b.Filter == nil {
		return false
	}
	if b.Func.Name != "uid" || len(b.Func.UID) != 0 || len(b.Func.Args) != 1 || b.Func.Args[0].Value != root {
		return false
	}
	if len(b.Args) != 0 || len(b.Order) != 0 || len(b.Cascade) == 0 || b.Recurse || b.ShortestPathArgs.From != nil ||
		b.ShortestPathArgs.To != nil || len(b.GroupbyAttrs) != 0 || b.Normalize || b.IgnoreReflex {
		return false
	}
	for _, c := range b.Children {
		if c.Attr != "dgraph.type" || c.Var != "" || c.Filter != nil || len(c.Children) != 0 {
			return false
		}
	}
	return len(b.Children) > 0 && ownValues(b.Filter)
}

func ownValues(f *dql.FilterTree) bool {
	if f == nil {
		return false
	}
	if f.Func != nil {
		if !ownValueFuncs[f.Func.Name] || len(f.Func.UID) != 0 || len(f.Func.NeedsVar) != 0 || len(f.Child) != 0 ||
			f.Func.IsCount || f.Func.IsValueVar || f.Func.IsLenVar {
			return false
		}
		for _, a := range f.Func.Args {
			if a.IsValueVar || a.IsDQLVar || strings.Contains(a.Value, "uid(") || strings.Contains(a.Value, "val(") {
				return false
			}
		}
		return true
	}
	if f.Op != "and" && f.Op != "or" && f.Op != "not" {
		return false
	}
	if len(f.Child) == 0 {
		return false
	}
	for _, c := range f.Child {
		if !ownValues(c) {
			return false
		}
	}
	return true
}

func isVarRef(f *dql.FilterTree, name string) bool {
	return f != nil && f.Func != nil && f.Func.Name == "uid" && len(f.Func.UID) == 0 && len(f.Func.Args) == 1 &&
		f.Func.Args[0].Value == name && len(f.Child) == 0
}

// namesVar reports whether s mentions the variable name as a whole word.
func namesVar(s, name string) bool {
	for i := strings.Index(s, name); i >= 0; {
		end := i + len(name)
		before := i == 0 || !isWordByte(s[i-1])
		after := end == len(s) || !isWordByte(s[end])
		if before && after {
			return true
		}
		next := strings.Index(s[end:], name)
		if next < 0 {
			break
		}
		i = end + next
	}
	return false
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func funcUsesVar(fn *dql.Function, name string) bool {
	if fn == nil {
		return false
	}
	for _, a := range fn.Args {
		if namesVar(a.Value, name) {
			return true
		}
	}
	for _, v := range fn.NeedsVar {
		if v.Name == name {
			return true
		}
	}
	return false
}

func usesVar(f *dql.FilterTree, name string) bool {
	if f == nil {
		return false
	}
	if funcUsesVar(f.Func, name) {
		return true
	}
	for _, c := range f.Child {
		if usesVar(c, name) {
			return true
		}
	}
	return false
}

func blockUsesVar(q *dql.GraphQuery, name string) bool {
	if q == nil {
		return false
	}
	if funcUsesVar(q.Func, name) || usesVar(q.Filter, name) {
		return true
	}
	for _, v := range q.NeedsVar {
		if v.Name == name {
			return true
		}
	}
	for _, c := range q.Children {
		if blockUsesVar(c, name) {
			return true
		}
	}
	return false
}

// replaceVar returns f with every uid(name) replaced by a copy of with. A use of
// the variable in any other form is left alone; the caller has checked for those.
func replaceVar(f *dql.FilterTree, name string, with *dql.FilterTree) *dql.FilterTree {
	if f == nil {
		return nil
	}
	if isVarRef(f, name) {
		return copyFilter(with)
	}
	if len(f.Child) == 0 {
		return f
	}
	out := *f
	out.Child = make([]*dql.FilterTree, len(f.Child))
	for i, c := range f.Child {
		out.Child[i] = replaceVar(c, name, with)
	}
	return &out
}

func copyFilter(f *dql.FilterTree) *dql.FilterTree {
	if f == nil {
		return nil
	}
	out := &dql.FilterTree{Op: f.Op}
	if f.Func != nil {
		fn := *f.Func
		fn.Args = append([]dql.Arg(nil), f.Func.Args...)
		out.Func = &fn
	}
	for _, c := range f.Child {
		out.Child = append(out.Child, copyFilter(c))
	}
	return out
}

// inlineTypedRecordRules is the same rewrite for a block that starts from every
// record of a type instead of from the records being filtered:
//
//	Note_2 as var(func: type(Note))
//	Note_Auth3 as var(func: uid(Note_2)) @filter(NOT (eq(Recordable.deleted, true))) @cascade {
//	  dgraph.type
//	}
//	... @filter(uid(Note_Auth3) OR ...)
//
// which is what a read through an interface compiles to, once for each type that
// implements it: every record of every such type is read to answer for one page.
// The block's result is the records of the type that pass its filter, so wherever
// it is used as a filter it is the same as
//
//	... @filter((type(Note) AND NOT (eq(Recordable.deleted, true))) OR ...)
//
// It works on a whole compiled query, so it sees every use of a variable. A block
// is replaced only when all of this is true:
//
//   - it starts from a variable defined as var(func: type(T)) and nothing else
//   - it is a block testsOnlyTheRecord accepts
//   - every use of its result, anywhere in the query, is a filter uid(V)
//   - its filter does not test has(): as a filter, has() is worked out over every
//     record the filter is applied to, which for an interface is every record of
//     every type (measured: 130 ms each over a workspace's records, against 1 ms for
//     a comparison of a value), so such a block is cheaper left over its own type
//
// A type's own variable is dropped when nothing is left that uses it.
func inlineTypedRecordRules(queries []*dql.GraphQuery) []*dql.GraphQuery {
	if !inlineRecordRulesOn || len(queries) < 3 {
		return queries
	}
	// the variables that are every record of one type
	ofType := make(map[string]string)
	for _, q := range queries {
		if t, ok := everyRecordOf(q); ok {
			ofType[q.Var] = t
		}
	}
	if len(ofType) == 0 {
		return queries
	}
	replaced := make(map[*dql.GraphQuery]bool)
	for _, b := range queries {
		if b == nil || b.Func == nil || len(b.Func.Args) != 1 {
			continue
		}
		typ, ok := ofType[b.Func.Args[0].Value]
		if !ok || !testsOnlyTheRecord(b, b.Func.Args[0].Value) || filterCalls(b.Filter, "has") {
			continue
		}
		asFilter, other := 0, 0
		for _, q := range queries {
			if q != b {
				countUses(q, b.Var, &asFilter, &other)
			}
		}
		if asFilter == 0 || other != 0 {
			continue
		}
		with := &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{
			{Func: &dql.Function{Name: "type", Args: []dql.Arg{{Value: typ}}}}, b.Filter}}
		for _, q := range queries {
			if q != b {
				replaceVarIn(q, b.Var, with)
			}
		}
		replaced[b] = true
	}
	if len(replaced) == 0 {
		return queries
	}
	kept := make([]*dql.GraphQuery, 0, len(queries)-len(replaced))
	for _, q := range queries {
		if !replaced[q] {
			kept = append(kept, q)
		}
	}
	// a type's variable that only the replaced blocks used
	out := kept[:0:0]
	for _, q := range kept {
		if _, ok := everyRecordOf(q); ok {
			used := false
			for _, o := range kept {
				if o != q && blockUsesVar(o, q.Var) {
					used = true
					break
				}
			}
			if !used {
				continue
			}
		}
		out = append(out, q)
	}
	return out
}

// everyRecordOf reports whether q is `V as var(func: type(T))` and nothing more.
func everyRecordOf(q *dql.GraphQuery) (string, bool) {
	if q == nil || q.Var == "" || q.Attr != "var" || q.Func == nil || q.Func.Name != "type" ||
		len(q.Func.Args) != 1 || q.Filter != nil || len(q.Children) != 0 || len(q.Args) != 0 ||
		len(q.Order) != 0 || len(q.Cascade) != 0 || len(q.NeedsVar) != 0 || q.Recurse || q.Normalize ||
		len(q.GroupbyAttrs) != 0 {
		return "", false
	}
	return q.Func.Args[0].Value, true
}

// countUses counts, in q and everything under it, the uses of the variable name as
// a filter `uid(name)` and its uses in any other form.
func countUses(q *dql.GraphQuery, name string, asFilter, other *int) {
	if q == nil {
		return
	}
	if funcUsesVar(q.Func, name) {
		*other++
	}
	for _, v := range q.NeedsVar {
		if v.Name == name {
			*other++
		}
	}
	countFilterUses(q.Filter, name, asFilter, other)
	for _, c := range q.Children {
		countUses(c, name, asFilter, other)
	}
}

func countFilterUses(f *dql.FilterTree, name string, asFilter, other *int) {
	if f == nil {
		return
	}
	if isVarRef(f, name) && len(f.Func.NeedsVar) == 0 {
		*asFilter++
		return
	}
	if funcUsesVar(f.Func, name) {
		*other++
	}
	for _, c := range f.Child {
		countFilterUses(c, name, asFilter, other)
	}
}

// replaceVarIn replaces every filter uid(name) in q and under it by a copy of with.
func replaceVarIn(q *dql.GraphQuery, name string, with *dql.FilterTree) {
	if q == nil {
		return
	}
	if q.Filter != nil && usesVar(q.Filter, name) {
		q.Filter = replaceVar(q.Filter, name, with)
	}
	for _, c := range q.Children {
		replaceVarIn(c, name, with)
	}
}

// filterCalls reports whether f calls the function name anywhere.
func filterCalls(f *dql.FilterTree, name string) bool {
	if f == nil {
		return false
	}
	if f.Func != nil && f.Func.Name == name {
		return true
	}
	for _, c := range f.Child {
		if filterCalls(c, name) {
			return true
		}
	}
	return false
}
