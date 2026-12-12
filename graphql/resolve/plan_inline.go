/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"strings"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
)

// A test that reads only the record itself, asked where the record is read.
//
// What the rules of a type leave for a caller is often a test of the record alone: the
// flag of a soft delete (NOT eq(<flag>, true)), a type, a value. The rewriter asks every
// rule in one shape, the shape a rule that walks the graph needs:
//
//	queryJob(func: uid(JobRoot), orderdesc: createdAt) {
//	  Job.hasJobAd @filter(uid(JobAd_1)) { ... }
//	}
//	JobRoot as var(func: uid(Job_3), orderdesc: createdAt, first: 50) @filter(NOT eq(deleted, true))
//	Job_3 as var(func: type(Job))
//	var(func: uid(JobRoot)) { JobAd_2 as Job.hasJobAd }
//	JobAd_1 as var(func: uid(JobAd_2)) @filter(type(JobAd) AND NOT eq(deleted, true))
//
// Every record of the type is collected before the page is cut, and for each list
// underneath two blocks collect its records and test them. Asked where the record is
// read, the same test needs none of that, and the page is cut from the index:
//
//	queryJob(func: type(Job), orderdesc: createdAt, first: 50) @filter(NOT eq(deleted, true)) {
//	  Job.hasJobAd @filter(type(JobAd) AND NOT eq(deleted, true)) { ... }
//	}
//
// It is done on the compiled query, just before it is sent, so nothing is assumed about
// which rule left the test: a block is folded only when it is of the exact shape above
// and every use of what it defines is accounted for. Anything else is sent as it was.
//
// The records are the same. Two records that sort the same (the same createdAt) may
// come in the other order: which of them is first was never defined.

// inlinePlainOn turns the folding off, for a test that compares the two.
var inlinePlainOn = true

func inlinePlainSelections(queries []*dql.GraphQuery) []*dql.GraphQuery {
	if !inlinePlainOn || len(queries) < 2 {
		return queries
	}
	for _, q := range queries {
		if q == nil {
			return queries
		}
	}
	out := tidied(queries)
	// lists underneath, from the leaves up: a list is folded while the list above it
	// still names the set its own records were collected from
	for {
		folded, ok := foldOneEdge(out)
		if !ok {
			break
		}
		out = folded
	}
	if folded, ok := foldRoot(out); ok {
		out = folded
	}
	return withoutTypeTwice(out)
}

// tidied returns the query with each filter's ANDs flattened and a term written twice
// written once. A rule read for an interface is ANDed with the type it was read for,
// and so is the test a soft delete leaves: the same type test, twice.
func tidied(queries []*dql.GraphQuery) []*dql.GraphQuery {
	out := make([]*dql.GraphQuery, len(queries))
	for i, q := range queries {
		out[i] = tidiedBlock(q)
	}
	return out
}

func tidiedBlock(q *dql.GraphQuery) *dql.GraphQuery {
	nf := tidiedFilter(q.Filter)
	changed := nf != q.Filter
	children := make([]*dql.GraphQuery, len(q.Children))
	for i, c := range q.Children {
		children[i] = tidiedBlock(c)
		changed = changed || children[i] != c
	}
	if !changed {
		return q
	}
	cp := *q
	cp.Filter, cp.Children = nf, children
	return &cp
}

func tidiedFilter(ft *dql.FilterTree) *dql.FilterTree {
	if ft == nil || ft.Func != nil {
		return ft
	}
	changed := false
	var kids []*dql.FilterTree
	for _, c := range ft.Child {
		nc := tidiedFilter(c)
		changed = changed || nc != c
		if ft.Op == "and" && nc != nil && nc.Func == nil && nc.Op == "and" {
			kids = append(kids, nc.Child...)
			changed = true
			continue
		}
		kids = append(kids, nc)
	}
	if ft.Op == "and" {
		if once := deduplicateFilters(kids); len(once) != len(kids) {
			kids, changed = once, true
		}
	}
	if !changed {
		return ft
	}
	if ft.Op == "and" && len(kids) == 1 {
		return kids[0]
	}
	return &dql.FilterTree{Op: ft.Op, Child: kids}
}

// withoutTypeTwice drops, from the filter of a block that starts from every record of
// a type, the test that the record is of that type: of a block that starts from
// type(T) itself, or from a variable that is exactly type(T).
func withoutTypeTwice(queries []*dql.GraphQuery) []*dql.GraphQuery {
	everyOf := map[string]string{}
	for _, q := range queries {
		if q.Var != "" && plainBlock(q, 0) && q.Filter == nil && len(q.Order) == 0 && len(q.Args) == 0 &&
			q.Func != nil && q.Func.Name == "type" && len(q.Func.Args) == 1 {
			everyOf[q.Var] = q.Func.Args[0].Value
		}
	}
	out := queries
	for i, q := range queries {
		if q.Filter == nil || q.Func == nil {
			continue
		}
		typ := ""
		if q.Func.Name == "type" && len(q.Func.Args) == 1 {
			typ = q.Func.Args[0].Value
		} else if v, ok := isUIDOf(q.Func); ok {
			typ = everyOf[v]
		}
		if typ == "" {
			continue
		}
		nf, dropped := withoutTypeTest(q.Filter, typ)
		if !dropped {
			continue
		}
		if &out[0] == &queries[0] {
			out = append([]*dql.GraphQuery(nil), queries...)
		}
		cp := *q
		cp.Filter = nf
		out[i] = &cp
	}
	return out
}

// withoutTypeTest removes type(typ) where it is the filter or a term ANDed at its top.
func withoutTypeTest(ft *dql.FilterTree, typ string) (*dql.FilterTree, bool) {
	isIt := func(f *dql.FilterTree) bool {
		return f != nil && f.Func != nil && f.Func.Name == "type" && len(f.Func.Args) == 1 && f.Func.Args[0].Value == typ
	}
	if isIt(ft) {
		return nil, true
	}
	if ft == nil || ft.Func != nil || ft.Op != "and" {
		return ft, false
	}
	var kids []*dql.FilterTree
	for _, c := range ft.Child {
		if !isIt(c) {
			kids = append(kids, c)
		}
	}
	switch {
	case len(kids) == len(ft.Child):
		return ft, false
	case len(kids) == 0:
		return nil, true
	case len(kids) == 1:
		return kids[0], true
	}
	return &dql.FilterTree{Op: "and", Child: kids}, true
}

// isUIDOf reports whether f is uid(<one variable>), and names the variable.
func isUIDOf(f *dql.Function) (string, bool) {
	if f == nil || f.Name != "uid" || len(f.Args) != 1 || len(f.UID) > 0 || len(f.NeedsVar) > 0 {
		return "", false
	}
	v := f.Args[0].Value
	if v == "" || strings.HasPrefix(v, "0x") || f.Args[0].IsValueVar || f.Args[0].IsDQLVar {
		return "", false
	}
	return v, true
}

// readsOnlyTheRecord reports whether a filter tests nothing but values of the record it
// is applied to: it names no variable, and walks no edge.
func readsOnlyTheRecord(ft *dql.FilterTree) bool {
	if ft == nil {
		return true
	}
	if f := ft.Func; f != nil {
		if f.IsValueVar || f.IsLenVar || len(f.NeedsVar) > 0 {
			return false
		}
		switch f.Name {
		case "uid":
			if len(f.Args) > 0 {
				return false
			}
		case "uid_in", "similar_to":
			return false
		}
		for _, a := range f.Args {
			if a.IsValueVar || a.IsDQLVar || strings.Contains(a.Value, "val(") || strings.Contains(a.Value, "uid(") {
				return false
			}
		}
	}
	for _, c := range ft.Child {
		if !readsOnlyTheRecord(c) {
			return false
		}
	}
	return true
}

// plainBlock reports whether a block at the top of a query is a variable's definition
// with nothing about it but its function, its filter and what the caller allows.
func plainBlock(q *dql.GraphQuery, children int) bool {
	return q.Attr == "var" && len(q.Children) == children && len(q.Cascade) == 0 && !q.Normalize &&
		!q.Recurse && !q.IsGroupby && !q.IsCount && !q.Template && q.MathExp == nil &&
		q.Facets == nil && q.FacetsFilter == nil && len(q.NeedsVar) == 0 && q.Expand == ""
}

// mentions counts how often name is written in the query as it is sent, as a whole
// word. It is the check that nothing reads a variable in a way not looked at here.
func mentions(text, name string) int {
	n := 0
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return n
		}
		start, end := i+j, i+j+len(name)
		if !(start > 0 && wordByte(text[start-1])) && !(end < len(text) && wordByte(text[end])) {
			n++
		}
		i = end
	}
}

func wordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// edgeUse is one edge whose filter reads a variable: the edge, and what it is under.
type edgeUse struct {
	edge, parent *dql.GraphQuery
	parentAtTop  bool
}

// edgeUsesOf finds every filter, on an edge below the top of a block, that reads uid(name).
func edgeUsesOf(queries []*dql.GraphQuery, name string) []edgeUse {
	var uses []edgeUse
	var walk func(q *dql.GraphQuery, top bool)
	walk = func(q *dql.GraphQuery, top bool) {
		for _, c := range q.Children {
			if filterTreeReferencesVar(c.Filter, name) {
				uses = append(uses, edgeUse{edge: c, parent: q, parentAtTop: top})
			}
			walk(c, false)
		}
	}
	for _, q := range queries {
		walk(q, true)
	}
	return uses
}

// keepsWithin reports whether the records q holds are all in the set named: q starts
// from that set, or (an edge) its filter keeps only records in it.
func keepsWithin(q *dql.GraphQuery, top bool, set string) bool {
	if top {
		v, ok := isUIDOf(q.Func)
		return ok && v == set
	}
	return andedLeaf(q.Filter, set)
}

// andedLeaf reports whether uid(name) is the filter, or one of the terms ANDed at its top.
func andedLeaf(ft *dql.FilterTree, name string) bool {
	if ft == nil {
		return false
	}
	if ft.Func != nil {
		v, ok := isUIDOf(ft.Func)
		return ok && v == name
	}
	if ft.Op == "and" {
		for _, c := range ft.Child {
			if andedLeaf(c, name) {
				return true
			}
		}
	}
	return false
}

// withTest returns ft with every uid(name) replaced by test. ok is false where the
// replacement cannot be written: no test (every record passes) under a NOT or an OR.
func withTest(ft *dql.FilterTree, name string, test *dql.FilterTree) (out *dql.FilterTree, ok bool) {
	if ft == nil {
		return nil, true
	}
	if ft.Func != nil {
		if v, is := isUIDOf(ft.Func); is && v == name {
			return cloneFilterTree(test), true
		}
		return ft, true
	}
	if !filterTreeReferencesVar(ft, name) {
		return ft, true
	}
	if ft.Op != "and" && test == nil {
		return nil, false
	}
	next := &dql.FilterTree{Op: ft.Op}
	for _, c := range ft.Child {
		nc, ok := withTest(c, name, test)
		if !ok {
			return nil, false
		}
		if nc != nil {
			next.Child = append(next.Child, nc)
		}
	}
	switch {
	case len(next.Child) == 0:
		return nil, true
	case len(next.Child) == 1 && next.Op == "and":
		return next.Child[0], true
	}
	return next, true
}

// foldOneEdge folds one list: the pair of blocks
//
//	var(func: uid(P)) { Got as <edge> }
//	Kept as var(func: uid(Got)) @filter(<test of the record alone>)
//
// is removed, and each edge filter that read uid(Kept) is given the test itself. It is
// done only when Got is read by nothing but the second block, and Kept by nothing but
// filters on that same edge, each under records that are all in P: then the records of
// the edge that pass the test are exactly those in Kept.
func foldOneEdge(queries []*dql.GraphQuery) ([]*dql.GraphQuery, bool) {
	var text string
	for ki, keep := range queries {
		got, ok := isUIDOf(keep.Func)
		if !ok || keep.Var == "" || !plainBlock(keep, 0) || len(keep.Order) > 0 || len(keep.Args) > 0 ||
			!readsOnlyTheRecord(keep.Filter) {
			continue
		}
		for ci, collect := range queries {
			from, ok := isUIDOf(collect.Func)
			if !ok || collect.Var != "" || !plainBlock(collect, 1) || collect.Filter != nil ||
				len(collect.Order) > 0 || len(collect.Args) > 0 {
				continue
			}
			edge := collect.Children[0]
			if edge.Var != got || edge.Filter != nil || len(edge.Children) > 0 || len(edge.Args) > 0 ||
				len(edge.Order) > 0 || edge.IsCount || edge.Func != nil || len(edge.Cascade) > 0 || edge.Template {
				continue
			}
			uses := edgeUsesOf(queries, keep.Var)
			if len(uses) == 0 {
				continue
			}
			sound := true
			for _, u := range uses {
				if u.edge.Attr != edge.Attr || u.edge.Template || !keepsWithin(u.parent, u.parentAtTop, from) {
					sound = false
					break
				}
			}
			if !sound {
				continue
			}
			// nothing else reads either variable: each is written once where it is
			// defined, Got once more in the second block, Kept once in each filter
			if text == "" {
				text = dgraph.AsString(queries)
			}
			keptReads := 0
			for _, u := range uses {
				keptReads += countLeaves(u.edge.Filter, keep.Var)
			}
			if mentions(text, got) != 2 || mentions(text, keep.Var) != 1+keptReads {
				continue
			}
			replaced := make(map[*dql.GraphQuery]*dql.FilterTree, len(uses))
			for _, u := range uses {
				nf, ok := withTest(u.edge.Filter, keep.Var, keep.Filter)
				if !ok {
					sound = false
					break
				}
				replaced[u.edge] = nf
			}
			if !sound {
				continue
			}
			out := make([]*dql.GraphQuery, 0, len(queries)-2)
			for i, q := range queries {
				if i == ki || i == ci {
					continue
				}
				out = append(out, withFilters(q, replaced))
			}
			return out, true
		}
	}
	return queries, false
}

func countLeaves(ft *dql.FilterTree, name string) int {
	if ft == nil {
		return 0
	}
	if ft.Func != nil {
		if v, ok := isUIDOf(ft.Func); ok && v == name {
			return 1
		}
		return 0
	}
	n := 0
	for _, c := range ft.Child {
		n += countLeaves(c, name)
	}
	return n
}

// withFilters returns q with the filters of the named edges replaced. What is not
// changed is shared with q: a query rewritten once may be read again.
func withFilters(q *dql.GraphQuery, replaced map[*dql.GraphQuery]*dql.FilterTree) *dql.GraphQuery {
	var changed bool
	children := make([]*dql.GraphQuery, len(q.Children))
	for i, c := range q.Children {
		children[i] = withFilters(c, replaced)
		changed = changed || children[i] != c
	}
	nf, mine := replaced[q]
	if !changed && !mine {
		return q
	}
	cp := *q
	cp.Children = children
	if mine {
		cp.Filter = nf
	}
	return &cp
}

// foldRoot folds the top of a query:
//
//	<answer>(func: uid(Root), <order>) { ... }
//	Root as var(func: uid(All), <order>, first: N) @filter(<test of the record alone>)
//	All as var(func: type(T))
//
// becomes
//
//	<answer>(func: type(T), <order>, first: N) @filter(<test>) { ... }
//
// when nothing else reads Root or All. The set is filtered, sorted and cut in the same
// order either way; asked in one block, it is cut from the index the sort uses.
func foldRoot(queries []*dql.GraphQuery) ([]*dql.GraphQuery, bool) {
	main := queries[0]
	rootName, ok := isUIDOf(main.Func)
	if !ok || main.Var != "" || main.Attr == "var" || main.Filter != nil || len(main.Cascade) > 0 ||
		main.IsGroupby || main.Normalize || main.Recurse || len(main.Args) > 0 {
		return queries, false
	}
	ri := -1
	for i, q := range queries[1:] {
		if q.Var == rootName {
			if ri >= 0 {
				return queries, false
			}
			ri = i + 1
		}
	}
	if ri < 0 {
		return queries, false
	}
	root := queries[ri]
	if !plainBlock(root, 0) || !readsOnlyTheRecord(root.Filter) || root.Func == nil {
		return queries, false
	}
	// the answer is written in the order the page was cut in
	if !sameOrder(main, root) {
		return queries, false
	}
	text := dgraph.AsString(queries)
	if mentions(text, rootName) != 2 {
		return queries, false
	}
	fn, drop := root.Func, -1
	if allName, ok := isUIDOf(root.Func); ok {
		// the set the page is cut from: every record of a type, and nothing else
		for i, q := range queries[1:] {
			if q.Var == allName {
				if drop >= 0 {
					return queries, false
				}
				drop = i + 1
			}
		}
		if drop < 0 {
			return queries, false
		}
		all := queries[drop]
		if !plainBlock(all, 0) || all.Filter != nil || len(all.Order) > 0 || len(all.Args) > 0 ||
			all.Func == nil || all.Func.Name != "type" || mentions(text, allName) != 2 {
			return queries, false
		}
		fn = all.Func
	} else if !readsOnlyTheRecord(&dql.FilterTree{Func: root.Func}) && !(root.Func.Name == "uid" && len(root.Func.Args) == 0) {
		return queries, false
	}
	folded := *main
	folded.Func = fn
	folded.Filter = root.Filter
	folded.Order = root.Order
	folded.Args = root.Args
	out := make([]*dql.GraphQuery, 0, len(queries)-1)
	out = append(out, &folded)
	for i, q := range queries[1:] {
		if i+1 == ri || i+1 == drop {
			continue
		}
		out = append(out, q)
	}
	return out, true
}

func sameOrder(a, b *dql.GraphQuery) bool {
	if len(a.Order) != len(b.Order) {
		return false
	}
	for i := range a.Order {
		if a.Order[i].Attr != b.Order[i].Attr || a.Order[i].Desc != b.Order[i].Desc ||
			strings.Join(a.Order[i].Langs, ",") != strings.Join(b.Order[i].Langs, ",") {
			return false
		}
	}
	return true
}
