/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
)

// Items: the records of an owned edge that more than one record may hold.
//
// An owned edge (@cascadeDelete(soft: true)) says that a record goes to the Trash with
// its owner. Marked onlyIfOrphan as well, it says the record may have several owners, of
// several types (a note on a company and on one of its jobs; a file attached to a
// candidate and to an application), and goes with one of them only when no other holds
// it. For the Trash "holds it" is said of the living: an item goes when none of the
// records that hold it is left out of the Trash, and comes back as soon as one of them
// is back.
//
// So where an owned record is found by walking the edge, an item is found in three
// steps, each a block of the same query: the items on the edge that are not in the
// Trash (the candidates); the records that hold a candidate and stay (not in the Trash,
// and not going there in this delete); and the candidates none of those holds.

const (
	// softItemCandVar holds the items on an edge that are not in the Trash.
	softItemCandVar = "softItemCand%d"
	// softItemHolderVar holds the records that hold one of them and stay out of the Trash.
	softItemHolderVar = "softItemHolder%d"
	// softItemKeptVar holds the items one of those records holds.
	softItemKeptVar = "softItemKept%d"
)

// isItemEdge says whether an owned edge is one whose records may have other holders.
func isItemEdge(f schema.FieldDefinition) bool {
	cfg := f.CascadeDeleteConfig()
	return cfg != nil && cfg.Soft && cfg.OnlyIfOrphan
}

// ownerFlags returns the predicates by which a record of typ can be flagged: its own
// type's flag, or, where typ is an interface that declares none (the edge to an item is
// declared on the interface its holders implement), the flags of the types that
// implement it. A type with no Trash has none: its records are never in the Trash.
func ownerFlags(typ schema.Type) []string {
	if typ == nil {
		return nil
	}
	if cfg := typ.SoftDelete(); cfg != nil {
		return []string{cfg.FlagPred}
	}
	var preds []string
	seen := map[string]bool{}
	for _, t := range typ.ImplementingTypes() {
		if cfg := t.SoftDelete(); cfg != nil && !seen[cfg.FlagPred] {
			seen[cfg.FlagPred] = true
			preds = append(preds, cfg.FlagPred)
		}
	}
	return preds
}

// flaggedByAny is the filter of a record flagged by one of preds; nil if there is none.
func flaggedByAny(preds []string) *dql.FilterTree {
	switch len(preds) {
	case 0:
		return nil
	case 1:
		return flagged(preds[0])
	}
	or := &dql.FilterTree{Op: "or"}
	for _, p := range preds {
		or.Child = append(or.Child, flagged(p))
	}
	return or
}

// notFlaggedByAny is the filter of a record flagged by none of preds; nil if there is
// none, where every record passes.
func notFlaggedByAny(preds []string) *dql.FilterTree {
	f := flaggedByAny(preds)
	if f == nil {
		return nil
	}
	return &dql.FilterTree{Op: "not", Child: []*dql.FilterTree{f}}
}

// uidOfVars is uid(a, b, ...) over upsert variables.
func uidOfVars(names ...string) *dql.Function {
	f := &dql.Function{Name: "uid"}
	for _, name := range names {
		f.Args = append(f.Args, dql.Arg{Value: name, IsDQLVar: true})
		f.NeedsVar = append(f.NeedsVar, dql.VarContext{Name: name, Typ: dql.UidVar})
	}
	return f
}

func andFilters(filters ...*dql.FilterTree) *dql.FilterTree {
	var kept []*dql.FilterTree
	for _, f := range filters {
		if f != nil {
			kept = append(kept, f)
		}
	}
	switch len(kept) {
	case 0:
		return nil
	case 1:
		return kept[0]
	}
	return &dql.FilterTree{Op: "and", Child: kept}
}

// orphanBlocks returns the blocks that keep, in the variable orphans, the candidates of
// an item edge that no record holds but one that is in the Trash or is going there: the
// records in the variables of going.
//
// n numbers the edge's variables. f is the edge, from the holder to the item.
func orphanBlocks(n int, f schema.FieldDefinition, candidates, orphans string, going []string) []*dql.GraphQuery {
	inverse := f.Inverse()
	if inverse == nil {
		// the schema is refused at load without one; with nothing to ask by, no item goes
		return []*dql.GraphQuery{{Var: orphans, Attr: "var", Func: uidOfVar(candidates),
			Filter: &dql.FilterTree{Op: "not", Child: []*dql.FilterTree{{Func: uidOfVar(candidates)}}}}}
	}
	holders := fmt.Sprintf(softItemHolderVar, n)
	kept := fmt.Sprintf(softItemKeptVar, n)
	stays := notFlaggedByAny(ownerFlags(inverse.Type()))
	if len(going) > 0 {
		stays = andFilters(stays, &dql.FilterTree{Op: "not", Child: []*dql.FilterTree{{Func: uidOfVars(going...)}}})
	}
	return []*dql.GraphQuery{
		{Attr: "var", Func: uidOfVar(candidates), Children: []*dql.GraphQuery{
			{Var: holders, Attr: inverse.DgraphPredicate(), Filter: stays},
		}},
		{Attr: "var", Func: uidOfVar(holders), Children: []*dql.GraphQuery{
			{Var: kept, Attr: f.DgraphPredicate(), Filter: &dql.FilterTree{Func: uidOfVar(candidates)}},
		}},
		{Var: orphans, Attr: "var", Func: uidOfVar(candidates),
			Filter: &dql.FilterTree{Op: "not", Child: []*dql.FilterTree{{Func: uidOfVar(kept)}}}},
	}
}

// isItemType says whether records of typ are items: held over an item edge.
func isItemType(typ schema.Type) bool {
	for _, back := range typ.SoftOwnerFields() {
		if forward := back.Inverse(); forward != nil && isItemEdge(forward) {
			return true
		}
	}
	return false
}

// filterText writes a filter as it stands in a query: the inside of @filter(...).
func filterText(f *dql.FilterTree) string {
	if f == nil {
		return "has(dgraph.type)"
	}
	q := dgraph.AsString([]*dql.GraphQuery{{Attr: "q", Func: &dql.Function{Name: "has", Args: []dql.Arg{{Value: "dgraph.type"}}}, Filter: f,
		Children: []*dql.GraphQuery{{Attr: "uid"}}}})
	start := strings.Index(q, "@filter(")
	end := strings.LastIndex(q, ") {")
	if start < 0 || end < start {
		return "has(dgraph.type)"
	}
	return q[start+len("@filter(") : end]
}

// ownerAuthorityKey marks a context under which a record is restored on the strength of
// the caller's right over a record that owns or holds it, and not of a rule of its own.
// Only restoreUnder sets it: it is no part of a request.
type ownerAuthorityKey struct{}

func withOwnerAuthority(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerAuthorityKey{}, true)
}

// updateSelector returns the rule an update of a record is held to under ctx: the type's
// update rule, or none where the record is restored under its owner's authority.
func updateSelector(ctx context.Context) func(schema.Type) *schema.RuleNode {
	if on, _ := ctx.Value(ownerAuthorityKey{}).(bool); on {
		return func(schema.Type) *schema.RuleNode { return nil }
	}
	return updateAuthSelector
}

// restoredUnderOwner returns, of the records uids of typ that a restore of their unit is
// about to bring back, the ones that come back on the strength of the caller's right
// over a record that owns or holds them.
//
// It is the other half of how they went. A record that goes to the Trash with its owner
// is not asked about one by one unless its edge says so (authMode "enforce"): the right
// to delete the owner is the right to delete what it owns, whoever that belongs to (a
// colleague's task on a company). So what went that way comes back that way: where a
// record's owner, by an edge that is not held to "enforce", is out of the Trash and the
// caller may update that owner, the record is restored without its own rule being asked.
// Anything else (a record the caller picked, one whose edge is held to "enforce", one
// with no such owner) is held to its own rule, as before.
func restoredUnderOwner(ctx context.Context, executor DgraphExecutor, auth schema.AuthCtx,
	typ schema.Type, uids []string) (map[string]bool, error) {

	type edge struct {
		alias  string
		owners []schema.Type
	}
	var edges []edge
	var selects []string
	for _, back := range typ.SoftOwnerFields() {
		forward := back.Inverse()
		if forward == nil || forward.CascadeDeleteConfig() == nil || forward.CascadeDeleteConfig().AuthMode == "enforce" {
			continue
		}
		owners := []schema.Type{back.Type()}
		if back.Type().IsInterface() {
			owners = back.Type().ImplementingTypes()
		}
		e := edge{alias: fmt.Sprintf("o%d", len(edges)), owners: owners}
		edges = append(edges, e)
		filter := ""
		if live := notFlaggedByAny(ownerFlags(back.Type())); live != nil {
			filter = " @filter(" + filterText(live) + ")"
		}
		selects = append(selects, fmt.Sprintf("%s: %s%s { uid dgraph.type }", e.alias, back.DgraphPredicate(), filter))
	}
	if len(edges) == 0 || len(uids) == 0 {
		return nil, nil
	}
	resp, err := executor.Execute(ctx, &dgoapi.Request{
		Query:    fmt.Sprintf("{ q(func: uid(%s)) { uid %s } }", strings.Join(uids, ", "), strings.Join(selects, " ")),
		ReadOnly: true,
	}, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Q []map[string]interface{} `json:"q"`
	}
	if len(resp.GetJson()) > 0 {
		if err := json.Unmarshal(resp.GetJson(), &raw); err != nil {
			return nil, err
		}
	}
	// the owners, by their type, and which records each holds
	ownersOf := map[string][]string{} // record -> owners
	byType := map[string]map[string]bool{}
	types := map[string]schema.Type{}
	for _, row := range raw.Q {
		record, _ := row["uid"].(string)
		for _, e := range edges {
			var list []interface{}
			switch v := row[e.alias].(type) {
			case []interface{}:
				list = v
			case map[string]interface{}:
				list = []interface{}{v}
			}
			for _, item := range list {
				o, _ := item.(map[string]interface{})
				owner, _ := o["uid"].(string)
				if owner == "" {
					continue
				}
				names := map[string]bool{}
				if ts, ok := o["dgraph.type"].([]interface{}); ok {
					for _, t := range ts {
						if name, ok := t.(string); ok {
							names[name] = true
						}
					}
				}
				for _, t := range e.owners {
					if names[t.DgraphName()] && !t.IsInterface() {
						if byType[t.Name()] == nil {
							byType[t.Name()] = map[string]bool{}
							types[t.Name()] = t
						}
						byType[t.Name()][owner] = true
						ownersOf[record] = append(ownersOf[record], owner)
						break
					}
				}
			}
		}
	}
	may := map[string]bool{}
	for name, set := range byType {
		owners := make([]string, 0, len(set))
		for uid := range set {
			owners = append(owners, uid)
		}
		for start := 0; start < len(owners); start += softAuthBatch {
			end := start + softAuthBatch
			if end > len(owners) {
				end = len(owners)
			}
			allowed, err := applyAuthMode(ctx, executor, auth, types[name], owners[start:end], "filter", updateAuthSelector, "update")
			if err != nil {
				return nil, err
			}
			for _, uid := range allowed {
				may[uid] = true
			}
		}
	}
	under := map[string]bool{}
	for record, owners := range ownersOf {
		for _, owner := range owners {
			if may[owner] {
				under[record] = true
				break
			}
		}
	}
	return under, nil
}
