/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"strings"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
)

// SPIKE: the tenant record's question without a scan of every member.
//
// A tenant type's rules can let a caller see the tenant record through its members
// (a cascade from the members' side: the record passes where it holds a member whose
// tenant meets some condition). Compiled for the tenant record's question
// (tenantRecordQuestion) each such branch is a block of every member,
//
//	X as var(func: type(T)) @cascade { E @filter(F) { REST } }
//
// where E is the member's edge to its tenant, used once, as uid_in(P, uid(X)) on the
// tenant record, P being the record's edge to those members. It walks every member
// of the partition, then its tenant, to learn one thing about the one tenant record a
// partition holds: on dev's demo workspace 16k candidates made the question 2.3 s.
//
// A partition holds one tenant record, so every member's E leads to it, and
// uid_in(P, uid(X)) holds exactly when the record meets F and REST and P holds a member
// of T that has E. That is asked of the record itself, and one member is enough to
// show the second:
//
//	Xc as var(func: uid(root)) @filter(F) @cascade { REST }
//	var(func: uid(Xc)) { X as P (first: 1) @filter(type(T) AND has(E)) }
//
// X is non-empty, and holds a member of the record's P, exactly when the scan's X met
// the record's P. The filter that uses it is not changed. What qualifies is the
// schema's to say: P is a field of the tenant type, E the field of P's type that leads
// to the tenant. A block of any other shape, or used anywhere else, is left as it is.

// narrowMemberScans rewrites the member scans of blocks, as above, for the tenant
// record root of type tenant, where filter is the only place their results are used.
func narrowMemberScans(blocks []*dql.GraphQuery, filter *dql.FilterTree, root string,
	tenant schema.Type) []*dql.GraphQuery {

	if tenant == nil || filter == nil || root == "" {
		return blocks
	}
	// where each var is used: as uid_in(P, uid(var)) in filter, or anywhere else
	usedBy := make(map[string][]string) // var -> P of each uid_in use in filter
	elsewhere := make(map[string]bool)
	collectUses(filter, usedBy, elsewhere, true)
	for _, b := range blocks {
		collectBlockUses(b, elsewhere)
	}

	out := make([]*dql.GraphQuery, 0, len(blocks)+4)
	for _, b := range blocks {
		repl, ok := narrowOne(b, usedBy, elsewhere, root, tenant)
		if !ok {
			out = append(out, b)
			continue
		}
		out = append(out, repl...)
	}
	return out
}

func narrowOne(b *dql.GraphQuery, usedBy map[string][]string, elsewhere map[string]bool,
	root string, tenant schema.Type) ([]*dql.GraphQuery, bool) {

	x := b.Var
	if x == "" || elsewhere[x] || len(usedBy[x]) == 0 || b.Func == nil || b.Func.Name != "type" ||
		len(b.Func.Args) != 1 || len(b.Cascade) == 0 || len(b.Args) != 0 || len(b.Order) != 0 ||
		b.Filter != nil {
		return nil, false
	}
	// every use is through the same P
	p := usedBy[x][0]
	for _, other := range usedBy[x][1:] {
		if other != p {
			return nil, false
		}
	}
	// the members' block: dgraph.type, and one edge E to the tenant
	var e *dql.GraphQuery
	for _, c := range b.Children {
		if c.Attr == "dgraph.type" && c.Filter == nil && len(c.Children) == 0 {
			continue
		}
		if e != nil {
			return nil, false
		}
		e = c
	}
	if e == nil || e.Var != "" || len(e.Args) != 0 || len(e.Order) != 0 || len(e.Children) == 0 {
		return nil, false
	}
	// the schema says P is the tenant's edge to its members, and E their edge to it
	pf := fieldByPredicate(tenant, p)
	if pf == nil || pf.Type() == nil {
		return nil, false
	}
	ef := fieldByPredicate(pf.Type(), e.Attr)
	if ef == nil || ef.Type() == nil || !ef.Type().IsTenant() || ef.Type().ListType() != nil {
		return nil, false
	}
	t := b.Func.Args[0].Value

	held := x + "_tenant"
	onRecord := &dql.GraphQuery{
		Attr:     "var",
		Var:      held,
		Func:     &dql.Function{Name: "uid", Args: []dql.Arg{{Value: root}}},
		Filter:   e.Filter,
		Cascade:  append([]string(nil), b.Cascade...),
		Children: e.Children,
	}
	witness := &dql.GraphQuery{
		Attr: "var",
		Func: &dql.Function{Name: "uid", Args: []dql.Arg{{Value: held}}},
		Children: []*dql.GraphQuery{{
			Attr: p,
			Var:  x,
			Args: map[string]string{"first": "1"},
			Filter: &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{
				{Func: &dql.Function{Name: "type", Args: []dql.Arg{{Value: t}}}},
				{Func: &dql.Function{Name: "has", Args: []dql.Arg{{Value: e.Attr}}}},
			}},
		}},
	}
	return []*dql.GraphQuery{onRecord, witness}, true
}

// varOf returns v for an argument uid(v), else "".
func varOf(arg string) string {
	if strings.HasPrefix(arg, "uid(") && strings.HasSuffix(arg, ")") {
		return arg[len("uid(") : len(arg)-1]
	}
	return ""
}

// collectUses notes, for each var filter uses, whether as uid_in(P, uid(var)) (in
// usedBy, when top is true) or otherwise (in elsewhere).
func collectUses(f *dql.FilterTree, usedBy map[string][]string, elsewhere map[string]bool, top bool) {
	if f == nil {
		return
	}
	if fn := f.Func; fn != nil {
		if fn.Name == "uid_in" && len(fn.Args) == 2 && top {
			if v := varOf(fn.Args[1].Value); v != "" {
				usedBy[v] = append(usedBy[v], fn.Args[0].Value)
			}
		} else {
			for _, a := range fn.Args {
				if v := varOf(a.Value); v != "" {
					elsewhere[v] = true
				}
				if a.IsValueVar || a.IsDQLVar {
					elsewhere[a.Value] = true
				}
			}
			for _, v := range fn.NeedsVar {
				elsewhere[v.Name] = true
			}
		}
	}
	for _, c := range f.Child {
		collectUses(c, usedBy, elsewhere, top)
	}
}

// collectBlockUses notes every var a block, its children and their filters use.
func collectBlockUses(b *dql.GraphQuery, elsewhere map[string]bool) {
	if b == nil {
		return
	}
	if b.Func != nil {
		for _, a := range b.Func.Args {
			if v := varOf(a.Value); v != "" {
				elsewhere[v] = true
			}
		}
		for _, v := range b.Func.NeedsVar {
			elsewhere[v.Name] = true
		}
	}
	for _, v := range b.NeedsVar {
		elsewhere[v.Name] = true
	}
	collectUses(b.Filter, map[string][]string{}, elsewhere, false)
	for _, c := range b.Children {
		collectBlockUses(c, elsewhere)
	}
}
