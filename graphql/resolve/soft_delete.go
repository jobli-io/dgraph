/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/pkg/errors"
)

// Soft delete, as the resolvers hold it. The schema declares it (schema/soft_delete.go):
// @softDelete names a type's flag and the fields stamped beside it, and
// @cascadeDelete(soft: true) marks the edges to the records a type owns.
//
// Four rules follow, for every caller, whichever mutation it sends:
//
//  1. An update that sets the flag on a record sets it on every record it owns, to any
//     depth, in the same transaction. Each owned record is given the time and the unit
//     the update gave the record itself, so that what went together can be found, and
//     brought back, together. A record already flagged is left where it is.
//  2. An update that clears the flag is refused while an owner of the record is flagged,
//     and takes the stamps off the record.
//  3. A record cannot be tied to a flagged owner while it is not flagged itself.
//  4. A record of a type marked `required` is deleted for good only once flagged, and
//     takes the records it owns with it, which must be flagged too.
//
// Rules 1, 2 and 4 are written into the mutation's own upsert: the blocks that find the
// records are read at the snapshot the write is made at, and the refusals are read from
// the blocks' answers before the transaction commits. Rule 3 is read inside the
// transaction after the write (checkSoftOwners), since the owner of a new record can
// come from a default.

const (
	// softAlreadyBlock answers with the records an update would flag that already are.
	softAlreadyBlock = "softDeleteAlready"
	// softOwnerBlock answers, one per owner field, with the records an update would
	// unflag whose owner by that field is flagged.
	softOwnerBlock = "softDeleteOwner_%d"
	// softOwnedBlock answers, one per owned edge, with the records flagged with the root.
	softOwnedBlock   = "softDeleteOwned_%d"
	softOwnedVar     = "softOwned%d"
	softCandVar      = "softCandidate%d"
	softAllVar       = "softAll%d"
	softRefusedVar   = "softRefused%d"
	softRefusedBlock = "softDeleteRefused_%d"
	// softUnflaggedBlock answers with the records a delete would remove that are not flagged.
	softUnflaggedBlock = "softDeleteUnflagged"
	softUnflaggedVar   = "softUnflagged"
	softUnitVar        = "softUnit"
	// softUnitsBlock answers with the units of the records a restore or a delete for good
	// names, read before they leave them.
	softUnitsBlock = "softDeleteUnits"
	// softAuthBatch is how many records one authorization query is asked about.
	softAuthBatch = 1000
)

// softOwned is one owned edge reached from the mutated type: the records it finds are in
// the upsert variable `variable`, and answered in the block `block`.
type softOwned struct {
	block, variable string
	typ             schema.Type
	cfg             *schema.SoftDeleteConfig
	authMode        string
}

// softOwnerGuard is one owner field of the mutated type, checked when the flag is cleared.
// item: the field is the back of an item edge, and the record may have several holders.
type softOwnerGuard struct {
	block string
	field schema.FieldDefinition
	item  bool
}

// softDeletePlan is what an update that sets or clears a type's soft-delete flag adds to
// its upsert, kept so that the answers can be read once the upsert has run.
type softDeletePlan struct {
	typ      schema.Type
	cfg      *schema.SoftDeleteConfig
	setting  bool
	clearing bool
	owned    []softOwned
	owners   []softOwnerGuard
	// refusals are the owned records that stop the delete: live records, at any depth,
	// that match the refuseIf of the edge they are owned by.
	refusals []softRefusal
	// first is the size of a slice, where the delete was asked for in slices: it takes
	// its own records and at most that many of each kind of record they own directly. The
	// rest is taken by the unit's own mutation, a slice a call (soft_delete_slice.go).
	first int
	// guard is a condition every mutation of the upsert is held to, the update's own
	// included: no kind of owned record is more than the limit. Past the limit the delete
	// writes nothing, where a check made after the write would have written it all first.
	guard string
	// overLimit is set by check when the delete was refused for the limit alone, and
	// could be started in slices instead (see sliceFallback).
	overLimit bool
	// Items (soft_delete_items.go). going holds the variables of the owned records that go
	// to the Trash in this delete, wherever in the tree they are: an item that one of
	// them holds, and nothing that stays, goes too. itemPath holds the items the walk is
	// under. items are the item edges met, worked out once the whole tree is known; after
	// holds the blocks that follow the tree: those, and what the items own.
	going    []string
	itemPath []string
	items    []softItem
	after    []*dql.GraphQuery
}

// softItem is one item edge of a delete: the edge, the variable of the items on it that
// are not in the Trash, the variable of the ones that go, and the items it was met under.
type softItem struct {
	n                  int
	field              schema.FieldDefinition
	candidates, orphan string
	under              []string
}

// softDeletePlanner is a rewriter that may have planned a soft delete.
type softDeletePlanner interface {
	SoftDeletePlan() *softDeletePlan
}

// SoftDeletePlan returns what the last Rewrite added for soft delete, if anything.
func (urw *UpdateRewriter) SoftDeletePlan() *softDeletePlan {
	if urw == nil {
		return nil
	}
	return urw.softDelete
}

func definesVar(queries []*dql.GraphQuery, name string) bool {
	for _, q := range queries {
		if q != nil && q.Var == name {
			return true
		}
	}
	return false
}

func uidOfVar(name string) *dql.Function {
	return &dql.Function{
		Name:     "uid",
		Args:     []dql.Arg{{Value: name, IsDQLVar: true}},
		NeedsVar: []dql.VarContext{{Name: name, Typ: dql.UidVar}},
	}
}

func flagged(pred string) *dql.FilterTree {
	return &dql.FilterTree{Func: &dql.Function{
		Name: "eq",
		Args: []dql.Arg{{Value: pred}, {Value: "true"}},
	}}
}

func notFlagged(pred string) *dql.FilterTree {
	return &dql.FilterTree{Op: "not", Child: []*dql.FilterTree{flagged(pred)}}
}

// softVerbState holds a generated trash{X} to the records that are not in the Trash, and
// a restore{X} to the records that are: it adds the state to the query that names the
// mutation's records. A call made twice, as a caller does after an answer that did not
// arrive, takes nothing the second time and says so with a count of 0, where the update
// of the flag would refuse the first (a record goes into a unit once) and would write the
// second again, with its history and its events. An update that sets the flag itself is
// left as it was.
func softVerbState(m schema.Mutation, queries []*dql.GraphQuery) {
	verb := m.SoftVerb()
	typ := m.MutatedType()
	if verb == "" || typ == nil || typ.SoftDelete() == nil {
		return
	}
	state := notFlagged(typ.SoftDelete().FlagPred)
	if verb != schema.SoftVerbActions[0] {
		state = flagged(typ.SoftDelete().FlagPred)
	}
	for _, q := range queries {
		if q == nil || q.Var != MutationQueryVar {
			continue
		}
		andFilter(q, state)
		return
	}
}

// sliceFallback is a generated trash{X} that can be started in slices if it turns out to
// be past its type's limit: the mutation, and its filter as the caller gave it.
//
// A delete past the limit writes nothing. Where the schema names the field that marks a
// unit as having records left to take (@softDelete(pending: ...)), something reads that
// field and carries such deletes on, so the delete is not refused: it is made again as a
// delete in slices of the limit. The records the caller named go to the Trash now, with
// the first slice of what they own; the unit is marked; and the rest follows, a slice a
// call, from whatever carries it on. Without that field nothing would, and the refusal
// stands.
//
// It is the caller's own mutation resolved a second time, so the filter is put back as
// it was first (rewriting a filter takes the ids out of it), and the input the verb
// stands for is made anew (the first attempt wrote defaults into it).
type sliceFallback struct {
	m     schema.Mutation
	limit int
	kept  map[string]interface{}
}

// sliceFallbackFor returns the fallback for m, or nil if m is not one that has it: a
// generated trash{X}, with no slice size of its own, of a type with a limit, a unit and
// the pending mark; not a dry run, which writes nothing either way.
func sliceFallbackFor(m schema.Mutation) *sliceFallback {
	typ := m.MutatedType()
	if typ == nil || m.SoftVerb() != schema.SoftVerbActions[0] || m.IsDryRun() ||
		m.ArgValue(schema.SoftSliceArg) != nil {
		return nil
	}
	cfg := typ.SoftDelete()
	if cfg == nil || cfg.Limit <= 0 || cfg.UnitPred == "" || cfg.PendingPred == "" {
		return nil
	}
	filter, _ := m.Arguments()["filter"].(map[string]interface{})
	return &sliceFallback{m: m, limit: cfg.Limit, kept: x.DeepCopyJsonMap(filter)}
}

// refusedForTheLimit says whether the rewriter's last soft delete was refused because it
// was past the limit, and for nothing else.
func refusedForTheLimit(rewriter MutationRewriter) bool {
	planner, ok := rewriter.(softDeletePlanner)
	return ok && planner.SoftDeletePlan() != nil && planner.SoftDeletePlan().overLimit
}

// start resolves the mutation again, in slices of the limit.
func (f *sliceFallback) start(ctx context.Context, executor DgraphExecutor) (*Resolved, bool) {
	args := f.m.Arguments()
	if filter, ok := args["filter"].(map[string]interface{}); ok {
		for k := range filter {
			delete(filter, k)
		}
		for k, v := range f.kept {
			filter[k] = v
		}
	}
	delete(args, schema.InputArgName)
	rewriter := &UpdateRewriter{sliceFallback: f.limit}
	return (&dgraphResolver{mutationRewriter: rewriter, executor: executor}).rewriteAndExecute(ctx, f.m)
}

// flagVerbOf returns the verb a mutation is, or stands for: "trash" or "restore" for a
// generated trash{X} or restore{X}, and for an update that sets the type's soft-delete
// flag to true or to false. "" for any other mutation.
func flagVerbOf(m schema.Mutation) string {
	if verb := m.SoftVerb(); verb != "" {
		return verb
	}
	typ := m.MutatedType()
	if typ == nil || m.MutationType() != schema.UpdateMutation || typ.SoftDelete() == nil {
		return ""
	}
	inp, _ := m.ArgValue(schema.InputArgName).(map[string]interface{})
	set, _ := inp["set"].(map[string]interface{})
	switch flag, _ := set[typ.SoftDelete().Flag].(bool); {
	case set[typ.SoftDelete().Flag] == nil:
		return ""
	case flag:
		return schema.SoftVerbActions[0]
	default:
		return schema.SoftVerbActions[1]
	}
}

// andSoftVerbState adds the same state to a query of the mutation's records that is
// not the one the write is made from: the one that reads their values for its rules.
func andSoftVerbState(m schema.Mutation, q *dql.GraphQuery) {
	verb := m.SoftVerb()
	typ := m.MutatedType()
	if q == nil || verb == "" || typ == nil || typ.SoftDelete() == nil {
		return
	}
	if verb == schema.SoftVerbActions[0] {
		andFilter(q, notFlagged(typ.SoftDelete().FlagPred))
		return
	}
	andFilter(q, flagged(typ.SoftDelete().FlagPred))
}

func andFilter(q *dql.GraphQuery, more *dql.FilterTree) {
	if q.Filter == nil {
		q.Filter = more
		return
	}
	q.Filter = &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{q.Filter, more}}
}

// softRefusal is one edge with a refuseIf: the block that answers with a record that
// matches it, the type of that record and what to tell the caller.
type softRefusal struct {
	block  string
	typ    schema.Type
	reason string
}

// refusalParts returns the blocks that find the live owned records that stop the delete
// (@cascadeDelete(soft: true, refuseIf: ...)), and the condition that holds every
// mutation of the upsert to there being none. It walks the whole tree of what the named
// records own, whatever the size of a slice: a delete in slices is refused at its start
// or not at all.
func (p *softDeletePlan) refusalParts() ([]*dql.GraphQuery, []string) {
	n := 0
	type found struct {
		variable string
		typ      schema.Type
		cfg      *schema.CascadeDeleteFieldConfig
	}
	var stops []found
	var walk func(typ schema.Type, onPath map[string]bool) []*dql.GraphQuery
	walk = func(typ schema.Type, onPath map[string]bool) []*dql.GraphQuery {
		var edges []*dql.GraphQuery
		for _, f := range typ.SoftCascadeFields() {
			child := f.Type()
			cfg := child.SoftDelete()
			if cfg == nil || onPath[child.Name()] {
				continue
			}
			// Only an edge that can stop the delete keeps what it finds in a variable: one
			// that is defined and not used is refused by Dgraph.
			variable := ""
			before := len(stops)
			if edge := f.CascadeDeleteConfig(); len(edge.RefuseIf) > 0 {
				n++
				variable = fmt.Sprintf(softAllVar, n)
				stops = append(stops, found{variable, child, edge})
			}
			onPath[child.Name()] = true
			below := walk(child, onPath)
			delete(onPath, child.Name())
			// an edge that neither stops the delete nor leads to one that does is not walked
			if len(stops) == before {
				continue
			}
			edges = append(edges, &dql.GraphQuery{
				Var:      variable,
				Attr:     f.DgraphPredicate(),
				Filter:   notFlagged(cfg.FlagPred),
				Children: below,
			})
		}
		return edges
	}
	tree := walk(p.typ, map[string]bool{p.typ.Name(): true})
	if len(stops) == 0 {
		return nil, nil
	}
	queries := []*dql.GraphQuery{{Attr: "var", Func: uidOfVar(MutationQueryVar), Children: tree}}
	var guards []string
	for i, s := range stops {
		filter, _ := buildFilter(s.typ, x.DeepCopyJsonMap(s.cfg.RefuseIf), nil, "")
		refused := fmt.Sprintf(softRefusedVar, i+1)
		block := fmt.Sprintf(softRefusedBlock, i+1)
		queries = append(queries,
			&dql.GraphQuery{Var: refused, Attr: "var", Func: uidOfVar(s.variable), Filter: filter},
			&dql.GraphQuery{
				Attr:     block,
				Func:     uidOfVar(refused),
				Args:     map[string]string{"first": "1"},
				Children: []*dql.GraphQuery{{Attr: "uid"}},
			})
		guards = append(guards, fmt.Sprintf("eq(len(%s), 0)", refused))
		p.refusals = append(p.refusals, softRefusal{block: block, typ: s.typ, reason: s.cfg.RefuseReason})
	}
	return queries, guards
}

// planSoftDelete reads the root fragment of an update for the type's flag. nil unless the
// type declares soft delete and the update writes the flag.
func planSoftDelete(typ schema.Type, setFrag *mutationFragment) *softDeletePlan {
	if typ == nil || setFrag == nil {
		return nil
	}
	cfg := typ.SoftDelete()
	if cfg == nil {
		return nil
	}
	root, _ := setFrag.fragment.(map[string]interface{})
	value, ok := root[cfg.FlagPred].(bool)
	if !ok {
		return nil
	}
	return &softDeletePlan{typ: typ, cfg: cfg, setting: value, clearing: !value}
}

// refuseThroughInterface refuses the mutation of an interface that would do, to the
// records of a type with a Trash, what only that type's own mutations are held to the
// rules of: an update that writes the type's flag or its unit (the owned records would
// not go with it, nor the owners be asked), and a delete of records that are removed for
// good only once in the Trash. frag is the update's set or remove fragment, nil for a
// delete.
func refuseThroughInterface(m schema.Mutation, frag *mutationFragment) error {
	typ := m.MutatedType()
	if typ == nil || !typ.IsInterface() {
		return nil
	}
	var root map[string]interface{}
	if frag != nil {
		root, _ = frag.fragment.(map[string]interface{})
	}
	for _, t := range typ.ImplementingTypes() {
		cfg := t.SoftDelete()
		if cfg == nil {
			continue
		}
		if m.MutationType() == schema.DeleteMutation {
			if cfg.Required {
				return errors.Errorf("%s is refused: a %s is deleted for good only from the Trash, by %s",
					m.Name(), t.Name(), t.MutationFor("delete"))
			}
			continue
		}
		for _, pred := range []string{cfg.FlagPred, cfg.UnitPred} {
			if _, written := root[pred]; pred != "" && written {
				return errors.Errorf("%s is refused: the Trash of a %s is written by its own mutations (%s, %s), "+
					"not through %s", m.Name(), t.Name(), t.MutationFor(schema.SoftVerbActions[0]),
					t.MutationFor(schema.SoftVerbActions[1]), typ.Name())
			}
		}
	}
	return nil
}

// refuseRemoveOfSoftState refuses an update whose `remove` names the flag of a type with
// a Trash, or the unit its records go into.
func refuseRemoveOfSoftState(typ schema.Type, delFrag *mutationFragment) error {
	if typ == nil || delFrag == nil {
		return nil
	}
	cfg := typ.SoftDelete()
	if cfg == nil {
		return nil
	}
	root, _ := delFrag.fragment.(map[string]interface{})
	for _, held := range []struct{ pred, field string }{{cfg.FlagPred, cfg.Flag}, {cfg.UnitPred, cfg.Unit}} {
		if _, named := root[held.pred]; held.pred != "" && named {
			how := "is set and cleared, not removed"
			if verb := typ.MutationFor(schema.SoftVerbActions[1]); verb != "" {
				how = "is taken off by " + verb
			}
			return errors.Errorf("%s.%s cannot be removed from a %s: it %s", typ.Name(), held.field, typ.Name(), how)
		}
	}
	return nil
}

// upsertParts returns the query blocks and the mutations the plan adds to the update's
// upsert. root is the update's own fragment: the values it writes to the records it
// names are the values written to the records they own. cond is the update's condition.
func (p *softDeletePlan) upsertParts(root map[string]interface{}, cond string) (
	[]*dql.GraphQuery, []*dgoapi.Mutation, error) {
	if p.setting {
		return p.setParts(root, cond)
	}
	return p.clearParts(root, cond)
}

func (p *softDeletePlan) setParts(root map[string]interface{}, cond string) (
	[]*dql.GraphQuery, []*dgoapi.Mutation, error) {

	// A record that goes into a unit is deleted once: a second delete would move it to a
	// new unit and leave what it owns in the old one. A type with a flag and no unit is
	// left as it was, flagged again without complaint.
	var queries []*dql.GraphQuery
	if p.cfg.UnitPred != "" {
		queries = append(queries, &dql.GraphQuery{
			Attr:     softAlreadyBlock,
			Func:     uidOfVar(MutationQueryVar),
			Filter:   flagged(p.cfg.FlagPred),
			Children: []*dql.GraphQuery{{Attr: "uid"}},
		})
	}

	// The records the delete names are marked as picked. The ones that go with them are
	// not marked: one write for a delete tells the two apart, where a mark on each record
	// that went with its owner would be one write for each of them.
	var mutations []*dgoapi.Mutation
	if p.cfg.PickedPred != "" {
		if _, written := root[p.cfg.PickedPred]; !written {
			b, err := json.Marshal(map[string]interface{}{"uid": MutationQueryVarUID, p.cfg.PickedPred: true})
			if err != nil {
				return nil, nil, err
			}
			mutations = append(mutations, &dgoapi.Mutation{SetJson: b, Cond: cond})
		}
	}

	refusalQueries, guards := p.refusalParts()
	queries = append(queries, refusalQueries...)
	p.guard = strings.Join(guards, " AND ")

	var tree, takes []*dql.GraphQuery
	if p.first > 0 {
		if p.cfg.UnitPred == "" {
			return nil, nil, errors.Errorf(
				"%s cannot be deleted in slices: it declares no unit for a later slice to carry on from",
				p.typ.Name())
		}
		if p.cfg.Limit > 0 && p.first > p.cfg.Limit {
			return nil, nil, errors.Errorf(
				"%s cannot be deleted in slices of %d: the limit is %d", p.typ.Name(), p.first, p.cfg.Limit)
		}
		tree, takes = p.sliceTree()
	} else {
		tree = p.ownedTree(p.typ, map[string]bool{p.typ.Name(): true})
	}
	if len(tree) == 0 {
		return queries, mutations, nil
	}
	queries = append(queries, &dql.GraphQuery{
		Attr:     "var",
		Func:     uidOfVar(MutationQueryVar),
		Children: tree,
	})
	queries = append(queries, takes...)
	queries = append(queries, p.itemBlocks()...)
	queries = append(queries, p.after...)
	limited := p.cfg.Limit > 0 && p.first == 0

	var unit map[string]interface{}
	if p.cfg.UnitPred != "" {
		if u, ok := root[p.cfg.UnitPred].(map[string]interface{}); ok {
			if uid, ok := u["uid"].(string); ok && uid != "" {
				unit = map[string]interface{}{"uid": uid}
			}
		}
	}
	var at interface{}
	if p.cfg.AtPred != "" {
		at = root[p.cfg.AtPred]
	}

	// A delete started in slices marks its unit as having records left to take. It is
	// marked whatever the first slice took: the slice goes down one level, and whether
	// anything is left below it is the next slice's to find. The slice that finds
	// nothing left takes the mark off (soft_delete_slice.go).
	if p.first > 0 && p.cfg.PendingPred != "" && unit != nil {
		b, err := json.Marshal(map[string]interface{}{"uid": unit["uid"], p.cfg.PendingPred: true})
		if err != nil {
			return nil, nil, err
		}
		mutations = append(mutations, &dgoapi.Mutation{SetJson: b, Cond: cond})
	}

	// One mutation for each owned edge, made only if the edge found a record. A set
	// that names an empty variable would not be a no-op: Dgraph makes a new node for it,
	// as an upsert that finds nothing is meant to.
	for _, o := range p.owned {
		var sets []interface{}
		answer := &dql.GraphQuery{
			Attr:     o.block,
			Func:     uidOfVar(o.variable),
			Children: []*dql.GraphQuery{{Attr: "uid"}},
		}
		if limited {
			// Past the limit nothing is written (see guard), so the answer need only
			// show that the limit was passed.
			answer.Args = map[string]string{"first": strconv.Itoa(p.cfg.Limit + 1)}
			guards = append(guards, fmt.Sprintf("le(len(%s), %d)", o.variable, p.cfg.Limit))
		}
		queries = append(queries, answer)
		ref := map[string]interface{}{"uid": fmt.Sprintf("uid(%s)", o.variable)}
		record := map[string]interface{}{"uid": ref["uid"], o.cfg.FlagPred: true}
		if o.cfg.AtPred != "" && at != nil {
			record[o.cfg.AtPred] = at
		}
		if o.cfg.UnitPred != "" && unit != nil {
			record[o.cfg.UnitPred] = unit
		}
		sets = append(sets, record)
		if o.cfg.UnitInversePred != "" && unit != nil {
			var held interface{} = ref
			if o.cfg.UnitInverseList {
				held = []interface{}{ref}
			}
			sets = append(sets, map[string]interface{}{"uid": unit["uid"], o.cfg.UnitInversePred: held})
		}
		b, err := json.Marshal(sets)
		if err != nil {
			return nil, nil, err
		}
		mutations = append(mutations, &dgoapi.Mutation{
			SetJson: b,
			Cond:    andCond(cond, fmt.Sprintf("gt(len(%s), 0)", o.variable)),
		})
	}
	p.guard = strings.Join(guards, " AND ")
	return queries, mutations, nil
}

// itemBlocks returns the blocks that work out which items go, for every item edge the
// walk met: an item goes if nothing holds it but the records the delete names, the owned
// records that go with them, and the items it was met under.
func (p *softDeletePlan) itemBlocks() []*dql.GraphQuery {
	var blocks []*dql.GraphQuery
	for _, item := range p.items {
		going := append(append([]string{MutationQueryVar}, p.going...), item.under...)
		blocks = append(blocks, orphanBlocks(item.n, item.field, item.candidates, item.orphan, going)...)
	}
	return blocks
}

// sliceTree is ownedTree for a delete in slices: only the records the named records own
// directly, and of each kind only the first `first`. It returns the edges, which find
// every such record, and the blocks that keep the ones this slice takes.
func (p *softDeletePlan) sliceTree() (edges, takes []*dql.GraphQuery) {
	for _, f := range p.typ.SoftCascadeFields() {
		child := f.Type()
		cfg := child.SoftDelete()
		if cfg == nil {
			continue
		}
		n := len(p.owned) + 1
		candidates := fmt.Sprintf(softCandVar, n)
		owned := softOwned{
			block:    fmt.Sprintf(softOwnedBlock, n),
			variable: fmt.Sprintf(softOwnedVar, n),
			typ:      child,
			cfg:      cfg,
			authMode: f.CascadeDeleteConfig().AuthMode,
		}
		p.owned = append(p.owned, owned)
		edges = append(edges, &dql.GraphQuery{
			Var:    candidates,
			Attr:   f.DgraphPredicate(),
			Filter: notFlagged(cfg.FlagPred),
		})
		from := candidates
		if isItemEdge(f) {
			// Of the items on the edge, the ones nothing else holds that stays. What the
			// named records own is not in the Trash yet in this slice, so an item one of
			// those holds as well stays for now, and goes with the slice that follows it.
			from = fmt.Sprintf(softItemCandVar, n)
			takes = append(takes, orphanBlocks(n, f, candidates, from, []string{MutationQueryVar})...)
		}
		takes = append(takes, &dql.GraphQuery{
			Var:  owned.variable,
			Attr: "var",
			Func: uidOfVar(from),
			Args: map[string]string{"first": strconv.Itoa(p.first)},
		})
	}
	return edges, takes
}

// sliceArg reads the size of a slice from a mutation that takes one: 0 where it is not
// given.
func sliceArg(m schema.Mutation) int {
	switch v := m.ArgValue(schema.SoftSliceArg).(type) {
	case int64:
		return int(v)
	case int:
		return v
	case float64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

// andCond adds a condition to an upsert's `@if(...)`, or makes one of it.
func andCond(cond, more string) string {
	if cond == "" {
		return fmt.Sprintf("@if(%s)", more)
	}
	return fmt.Sprintf("@if(%s AND %s)",
		strings.TrimSuffix(strings.TrimPrefix(cond, "@if("), ")"), more)
}

// ownedTree returns, as children of a block over records of typ, one edge per record type
// typ owns, each with the edges of what that type owns under it. Each edge finds the
// records not yet flagged and keeps them in a variable of its own. onPath holds the types
// between the root and typ, so that a schema with a cycle of ownership stops.
func (p *softDeletePlan) ownedTree(typ schema.Type, onPath map[string]bool) []*dql.GraphQuery {
	var edges []*dql.GraphQuery
	for _, f := range typ.SoftCascadeFields() {
		child := f.Type()
		cfg := child.SoftDelete()
		if cfg == nil || onPath[child.Name()] {
			continue
		}
		n := len(p.owned) + 1
		owned := softOwned{
			block:    fmt.Sprintf(softOwnedBlock, n),
			variable: fmt.Sprintf(softOwnedVar, n),
			typ:      child,
			cfg:      cfg,
			authMode: f.CascadeDeleteConfig().AuthMode,
		}
		p.owned = append(p.owned, owned)

		if isItemEdge(f) {
			// The edge finds the candidates. Which of them go is worked out once the whole
			// tree is known (itemBlocks), and what those own is found from there.
			candidates := fmt.Sprintf(softItemCandVar, n)
			edges = append(edges, &dql.GraphQuery{
				Var:    candidates,
				Attr:   f.DgraphPredicate(),
				Filter: notFlagged(cfg.FlagPred),
			})
			p.items = append(p.items, softItem{n: n, field: f, candidates: candidates, orphan: owned.variable,
				under: append([]string{}, p.itemPath...)})
			p.itemPath = append(p.itemPath, owned.variable)
			onPath[child.Name()] = true
			below := p.ownedTree(child, onPath)
			delete(onPath, child.Name())
			p.itemPath = p.itemPath[:len(p.itemPath)-1]
			if len(below) > 0 {
				p.after = append(p.after, &dql.GraphQuery{Attr: "var", Func: uidOfVar(owned.variable), Children: below})
			}
			continue
		}

		// An owned record. One that is not under an item is among the records an item's
		// other holders are looked for among; one that is under an item depends on that
		// item going, and cannot be asked about to decide it.
		if len(p.itemPath) == 0 {
			p.going = append(p.going, owned.variable)
		}
		onPath[child.Name()] = true
		edges = append(edges, &dql.GraphQuery{
			Var:      owned.variable,
			Attr:     f.DgraphPredicate(),
			Filter:   notFlagged(cfg.FlagPred),
			Children: p.ownedTree(child, onPath),
		})
		delete(onPath, child.Name())
	}
	return edges
}

func (p *softDeletePlan) clearParts(root map[string]interface{}, cond string) (
	[]*dql.GraphQuery, []*dgoapi.Mutation, error) {

	var queries []*dql.GraphQuery
	for _, back := range p.typ.SoftOwnerFields() {
		flags := ownerFlags(back.Type())
		if len(flags) == 0 {
			continue
		}
		n := len(p.owners) + 1
		guard := softOwnerGuard{block: fmt.Sprintf(softOwnerBlock, n), field: back}
		if forward := back.Inverse(); forward != nil && isItemEdge(forward) {
			// An item is held back only while none of the records that hold it is out of
			// the Trash. One that nothing holds is not held back.
			guard.item = true
			p.owners = append(p.owners, guard)
			live, free := fmt.Sprintf("softLiveHolder%d", n), fmt.Sprintf("softFree%d", n)
			queries = append(queries,
				&dql.GraphQuery{Attr: "var", Func: uidOfVar(MutationQueryVar), Children: []*dql.GraphQuery{
					{Var: live, Attr: back.DgraphPredicate(), Filter: notFlaggedByAny(flags)}}},
				&dql.GraphQuery{Attr: "var", Func: uidOfVar(live), Children: []*dql.GraphQuery{
					{Var: free, Attr: forward.DgraphPredicate(), Filter: &dql.FilterTree{Func: uidOfVar(MutationQueryVar)}}}},
				&dql.GraphQuery{
					Attr: guard.block,
					Func: uidOfVar(MutationQueryVar),
					Filter: andFilters(flagged(p.cfg.FlagPred),
						&dql.FilterTree{Func: &dql.Function{Name: "has", Args: []dql.Arg{{Value: back.DgraphPredicate()}}}},
						&dql.FilterTree{Op: "not", Child: []*dql.FilterTree{{Func: uidOfVar(free)}}}),
					Children: []*dql.GraphQuery{{Attr: "uid"}},
				})
			continue
		}
		p.owners = append(p.owners, guard)
		queries = append(queries, &dql.GraphQuery{
			Attr:    guard.block,
			Func:    uidOfVar(MutationQueryVar),
			Filter:  flagged(p.cfg.FlagPred),
			Cascade: []string{"__all__"},
			Children: []*dql.GraphQuery{
				{Attr: "uid"},
				{
					Attr:     back.DgraphPredicate(),
					Filter:   flaggedByAny(flags),
					Children: []*dql.GraphQuery{{Attr: "uid"}},
				},
			},
		})
	}

	// The stamps come off with the flag, unless the update writes one itself.
	record := map[string]interface{}{"uid": MutationQueryVarUID}
	for _, pred := range []string{p.cfg.AtPred, p.cfg.PickedPred, p.cfg.UnitPred} {
		if pred == "" {
			continue
		}
		if _, written := root[pred]; !written {
			record[pred] = nil
		}
	}
	if len(record) == 1 {
		return queries, nil, nil
	}
	deletes := []interface{}{record}
	if _, cleared := record[p.cfg.UnitPred]; cleared && p.cfg.UnitPred != "" && p.cfg.UnitInversePred != "" {
		queries = append(queries, &dql.GraphQuery{
			Attr:     "var",
			Func:     uidOfVar(MutationQueryVar),
			Children: []*dql.GraphQuery{{Var: softUnitVar, Attr: p.cfg.UnitPred}},
		})
		var held interface{} = map[string]interface{}{"uid": MutationQueryVarUID}
		if p.cfg.UnitInverseList {
			held = []interface{}{held}
		}
		deletes = append(deletes, map[string]interface{}{
			"uid":                 fmt.Sprintf("uid(%s)", softUnitVar),
			p.cfg.UnitInversePred: held,
		})
		// the units the records leave, for removeEmptiedUnits
		queries = append(queries, &dql.GraphQuery{
			Attr:     softUnitsBlock,
			Func:     uidOfVar(softUnitVar),
			Children: []*dql.GraphQuery{{Attr: "uid"}},
		})
	}
	b, err := json.Marshal(deletes)
	if err != nil {
		return nil, nil, err
	}
	return queries, []*dgoapi.Mutation{{DeleteJson: b, Cond: cond}}, nil
}

// blockUIDs returns the UIDs a query block of an upsert answered with.
func blockUIDs(result map[string]interface{}, block string) []string {
	rows, _ := result[block].([]interface{})
	uids := make([]string, 0, len(rows))
	for _, row := range rows {
		if m, ok := row.(map[string]interface{}); ok {
			if uid, ok := m["uid"].(string); ok && uid != "" {
				uids = append(uids, uid)
			}
		}
	}
	return uids
}

// some returns the first few of uids, for a message.
func some(uids []string) string {
	const shown = 5
	if len(uids) <= shown {
		return strings.Join(uids, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(uids[:shown], ", "), len(uids)-shown)
}

// softDeleted returns the records flagged with the update's own, by the name of their type.
func (p *softDeletePlan) softDeleted(result map[string]interface{}) map[string][]string {
	if p == nil || !p.setting {
		return nil
	}
	byType := map[string][]string{}
	seen := map[string]bool{}
	for _, o := range p.owned {
		for _, uid := range blockUIDs(result, o.block) {
			if !seen[uid] {
				seen[uid] = true
				byType[o.typ.Name()] = append(byType[o.typ.Name()], uid)
			}
		}
	}
	if len(byType) == 0 {
		return nil
	}
	return byType
}

// check reads the answers of the blocks the plan added, once the upsert has run and
// before the transaction commits. An error is a refusal: the caller aborts.
func (p *softDeletePlan) check(ctx context.Context, executor DgraphExecutor,
	auth schema.AuthCtx, result map[string]interface{}) error {
	if p == nil {
		return nil
	}
	if p.clearing {
		for _, guard := range p.owners {
			if held := blockUIDs(result, guard.block); len(held) > 0 {
				if guard.item {
					return errors.Errorf(
						"%s %s cannot be restored while every record it is on (%s) is deleted: restore one of them first",
						p.typ.Name(), some(held), guard.field.Name())
				}
				return errors.Errorf(
					"%s %s cannot be restored while its %s is deleted: restore the %s first",
					p.typ.Name(), some(held), guard.field.Name(), guard.field.Type().Name())
			}
		}
		return nil
	}

	if already := blockUIDs(result, softAlreadyBlock); len(already) > 0 {
		return errors.Errorf("%s %s is already deleted", p.typ.Name(), some(already))
	}

	for _, r := range p.refusals {
		if stopped := blockUIDs(result, r.block); len(stopped) > 0 {
			reason := r.reason
			if reason == "" {
				reason = "it stops the delete of what owns it"
			}
			// the owned record is not named: the caller may delete its owner and may still
			// not be one who reads it
			return errors.Errorf("%s cannot be deleted while a %s it owns stops it: %s",
				p.typ.Name(), r.typ.Name(), reason)
		}
	}

	// The limit comes first: past it, no owned record has been checked or written. A
	// delete in slices is held to its slice, which is within the limit.
	if p.cfg.Limit > 0 && p.first == 0 {
		total := 0
		for _, o := range p.owned {
			n := len(blockUIDs(result, o.block))
			if n > p.cfg.Limit {
				p.overLimit = true
				return errors.Errorf(
					"%s cannot be deleted in one step: more than %d records would go with it, and the limit is %d",
					p.typ.Name(), p.cfg.Limit, p.cfg.Limit)
			}
			total += n
		}
		if total > p.cfg.Limit {
			p.overLimit = true
			return errors.Errorf(
				"%s cannot be deleted in one step: %d records would go with it, and the limit is %d",
				p.typ.Name(), total, p.cfg.Limit)
		}
	}

	for _, o := range p.owned {
		uids := blockUIDs(result, o.block)
		if o.authMode != "enforce" {
			continue
		}
		for start := 0; start < len(uids); start += softAuthBatch {
			end := start + softAuthBatch
			if end > len(uids) {
				end = len(uids)
			}
			if _, err := applyAuthMode(ctx, executor, auth, o.typ, uids[start:end],
				"enforce", updateAuthSelector, "update"); err != nil {
				return errors.Wrapf(err, "%s cannot be deleted with the %s it owns",
					p.typ.Name(), o.typ.Name())
			}
		}
	}
	return nil
}

// guardDeleteOfUnflagged makes a delete of a type marked `required` conditional on every
// record it names being flagged, and adds the block that answers with those that are not.
// The condition holds at the snapshot the delete is made at, so a record restored a
// moment before is not removed.
func guardDeleteOfUnflagged(typ schema.Type, upsert *UpsertMutation) {
	if typ == nil || upsert == nil {
		return
	}
	cfg := typ.SoftDelete()
	if cfg == nil || !cfg.Required || !definesVar(upsert.Query, MutationQueryVar) {
		return
	}
	upsert.Query = append(upsert.Query,
		&dql.GraphQuery{
			Var:    softUnflaggedVar,
			Attr:   "var",
			Func:   uidOfVar(MutationQueryVar),
			Filter: notFlagged(cfg.FlagPred),
		},
		&dql.GraphQuery{
			Attr:     softUnflaggedBlock,
			Func:     uidOfVar(softUnflaggedVar),
			Children: []*dql.GraphQuery{{Attr: "uid"}},
		})
	for _, m := range upsert.Mutations {
		m.Cond = andCond(m.Cond, fmt.Sprintf("eq(len(%s), 0)", softUnflaggedVar))
	}
}

// noteUnitsOfDelete adds, to the delete of a type whose records go into a unit, the block
// that answers with the units of the records it names: removeEmptiedUnits reads it once
// the delete has committed.
func noteUnitsOfDelete(typ schema.Type, upsert *UpsertMutation) {
	if typ == nil || upsert == nil {
		return
	}
	cfg := typ.SoftDelete()
	if cfg == nil || cfg.UnitPred == "" || !definesVar(upsert.Query, MutationQueryVar) {
		return
	}
	upsert.Query = append(upsert.Query,
		&dql.GraphQuery{
			Attr:     "var",
			Func:     uidOfVar(MutationQueryVar),
			Children: []*dql.GraphQuery{{Var: softUnitVar, Attr: cfg.UnitPred}},
		},
		&dql.GraphQuery{
			Attr:     softUnitsBlock,
			Func:     uidOfVar(softUnitVar),
			Children: []*dql.GraphQuery{{Attr: "uid"}},
		})
}

// removeEmptiedUnits is run once a restore or a delete for good has committed. A unit
// that the mutation took the last record out of is removed with it: the Trash is the
// list of units, and one that holds nothing would stay in it for good.
//
// It is the unit type's own delete, as the caller: held to the rule the schema gives it,
// and to its @restrictDelete, so a unit that a record came into in the meantime stays. A
// unit the rule keeps is left as it was, and so is one this cannot read: the mutation has
// done what it was asked, and nothing here can change its answer.
func removeEmptiedUnits(ctx context.Context, m schema.Mutation, executor DgraphExecutor,
	result map[string]interface{}) {

	typ := m.MutatedType()
	if typ == nil {
		return
	}
	cfg := typ.SoftDelete()
	if cfg == nil || cfg.Unit == "" || cfg.UnitInversePred == "" {
		return
	}
	var units []string
	for _, uid := range blockUIDs(result, softUnitsBlock) {
		if _, err := strconv.ParseUint(strings.TrimPrefix(uid, "0x"), 16, 64); err == nil {
			units = append(units, uid)
		}
	}
	field := typ.Field(cfg.Unit)
	if len(units) == 0 || field == nil {
		return
	}
	unit := field.Type()
	name, id := unit.MutationFor("delete"), unit.IDField()
	if name == "" || id == nil {
		return
	}
	resp, err := executor.Execute(ctx, &dgoapi.Request{
		Query: fmt.Sprintf("query {\n  %s(func: uid(%s)) @filter(NOT has(%s)) {\n    uid\n  }\n}",
			softUnitsBlock, strings.Join(units, ", "), cfg.UnitInversePred),
		ReadOnly: true,
	}, nil)
	if err != nil || len(resp.GetJson()) == 0 {
		return
	}
	var read map[string]interface{}
	if err := json.Unmarshal(resp.GetJson(), &read); err != nil {
		return
	}
	var empty []interface{}
	for _, uid := range blockUIDs(read, softUnitsBlock) {
		empty = append(empty, uid)
	}
	if len(empty) == 0 {
		return
	}
	op, err := m.Operation().Schema().Operation(&schema.Request{
		Query: fmt.Sprintf("mutation($ids: [ID!]) { %s(filter: {%s: $ids}) { %s } }",
			name, id.Name(), schema.NumUid),
		Variables: map[string]interface{}{"ids": empty},
	})
	if err != nil || len(op.Mutations()) != 1 {
		return
	}
	NewDgraphResolver(NewDeleteRewriter(), executor).Resolve(ctx, op.Mutations()[0])
}

// checkDeleteOfUnflagged reads the answer of the block guardDeleteOfUnflagged added.
func checkDeleteOfUnflagged(typ schema.Type, result map[string]interface{}) error {
	if typ == nil {
		return nil
	}
	if unflagged := blockUIDs(result, softUnflaggedBlock); len(unflagged) > 0 {
		first := "delete it first"
		if verb := typ.SoftDeleteMutation(); verb != "" {
			first = "call " + verb + " first"
		}
		return errors.Errorf(
			"%s %s cannot be deleted for good while it is not deleted: %s",
			typ.Name(), some(unflagged), first)
	}
	return nil
}

// checkSoftOwners holds rule 3 for an add or an update: once it has written, and inside
// its transaction, no record it made or re-tied may be unflagged under a flagged owner,
// and no flagged record it tied a record to may own an unflagged one.
func checkSoftOwners(ctx context.Context, mutation schema.Mutation, executor DgraphExecutor,
	rewriter MutationRewriter, mutResp *dgoapi.Response, newNodes map[string]schema.Type,
	result map[string]interface{}) error {

	if mutResp == nil || mutResp.Txn == nil {
		return nil
	}
	mutatedType := mutation.MutatedType()
	if mutatedType == nil {
		return nil
	}

	// The records to ask about, by type: the ones the mutation made, and for an update
	// that writes an owner field or an owned edge, the ones it named.
	byType := map[string][]string{}
	types := map[string]schema.Type{}
	note := func(typ schema.Type, uid string) {
		if typ == nil || uid == "" || typ.SoftDelete() == nil {
			return
		}
		types[typ.Name()] = typ
		byType[typ.Name()] = append(byType[typ.Name()], uid)
	}
	for name, uid := range mutResp.GetUids() {
		note(newNodes[name], uid)
	}

	ownerSide := false
	if mutation.MutationType() == schema.UpdateMutation {
		inp, _ := mutation.ArgValue(schema.InputArgName).(map[string]interface{})
		set, _ := inp["set"].(map[string]interface{})
		writes := func(fields []schema.FieldDefinition) bool {
			for _, f := range fields {
				if _, ok := set[f.Name()]; ok {
					return true
				}
			}
			return false
		}
		childSide := writes(mutatedType.SoftOwnerFields())
		ownerSide = writes(mutatedType.SoftCascadeFields())
		if childSide || ownerSide {
			for _, uid := range rewriter.MutatedRootUIDs(mutation, mutResp.GetUids(), result) {
				note(mutatedType, uid)
			}
		}
	}
	if len(byType) == 0 {
		return nil
	}

	type asked struct {
		typ   schema.Type
		field schema.FieldDefinition
		owner bool // the records asked about are the owners
		item  bool // the field is an item edge, or the back of one
	}
	questions := map[string]asked{}
	var queries []*dql.GraphQuery
	names := make([]string, 0, len(byType))
	for name := range byType {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		typ := types[name]
		cfg := typ.SoftDelete()
		uids := make([]uint64, 0, len(byType[name]))
		for _, uid := range byType[name] {
			if v := mustParseUID(uid); v != 0 {
				uids = append(uids, v)
			}
		}
		if len(uids) == 0 {
			continue
		}
		for _, back := range typ.SoftOwnerFields() {
			flags := ownerFlags(back.Type())
			if len(flags) == 0 {
				continue
			}
			n := len(questions) + 1
			block := fmt.Sprintf("softOwnerCheck_%d", n)
			if forward := back.Inverse(); forward != nil && isItemEdge(forward) {
				// An item may be on a record that is in the Trash, as long as one that is
				// not holds it too: what is refused is an item, not in the Trash, that only
				// records in the Trash hold.
				questions[block] = asked{typ: typ, field: back, item: true}
				live, free := fmt.Sprintf("softCheckLive%d", n), fmt.Sprintf("softCheckFree%d", n)
				queries = append(queries,
					&dql.GraphQuery{Attr: "var", Func: &dql.Function{Name: "uid", UID: uids}, Children: []*dql.GraphQuery{
						{Var: live, Attr: back.DgraphPredicate(), Filter: notFlaggedByAny(flags)}}},
					&dql.GraphQuery{Attr: "var", Func: uidOfVar(live), Children: []*dql.GraphQuery{
						{Var: free, Attr: forward.DgraphPredicate(), Filter: &dql.FilterTree{Func: &dql.Function{Name: "uid", UID: uids}}}}},
					&dql.GraphQuery{
						Attr: block,
						Func: &dql.Function{Name: "uid", UID: uids},
						Filter: andFilters(notFlagged(cfg.FlagPred),
							&dql.FilterTree{Func: &dql.Function{Name: "has", Args: []dql.Arg{{Value: back.DgraphPredicate()}}}},
							&dql.FilterTree{Op: "not", Child: []*dql.FilterTree{{Func: uidOfVar(free)}}}),
						Children: []*dql.GraphQuery{{Attr: "uid"}},
					})
				continue
			}
			questions[block] = asked{typ: typ, field: back}
			queries = append(queries, &dql.GraphQuery{
				Attr:    block,
				Func:    &dql.Function{Name: "uid", UID: uids},
				Filter:  notFlagged(cfg.FlagPred),
				Cascade: []string{"__all__"},
				Children: []*dql.GraphQuery{
					{Attr: "uid"},
					{
						Attr:     back.DgraphPredicate(),
						Filter:   flaggedByAny(flags),
						Children: []*dql.GraphQuery{{Attr: "uid"}},
					},
				},
			})
		}
		if !ownerSide || name != mutatedType.Name() {
			continue
		}
		for _, f := range typ.SoftCascadeFields() {
			child := f.Type().SoftDelete()
			if child == nil {
				continue
			}
			if inverse := f.Inverse(); inverse != nil && isItemEdge(f) {
				// the items, not in the Trash, of the records written that are in it; of
				// those, the ones no record out of the Trash holds
				n := len(questions) + 1
				block := fmt.Sprintf("softOwnerCheck_%d", n)
				questions[block] = asked{typ: typ, field: f, owner: true, item: true}
				items, live, free := fmt.Sprintf("softCheckItems%d", n), fmt.Sprintf("softCheckLive%d", n), fmt.Sprintf("softCheckFree%d", n)
				queries = append(queries,
					&dql.GraphQuery{Attr: "var", Func: &dql.Function{Name: "uid", UID: uids}, Filter: flagged(cfg.FlagPred),
						Children: []*dql.GraphQuery{{Var: items, Attr: f.DgraphPredicate(), Filter: notFlagged(child.FlagPred)}}},
					&dql.GraphQuery{Attr: "var", Func: uidOfVar(items), Children: []*dql.GraphQuery{
						{Var: live, Attr: inverse.DgraphPredicate(), Filter: notFlaggedByAny(ownerFlags(inverse.Type()))}}},
					&dql.GraphQuery{Attr: "var", Func: uidOfVar(live), Children: []*dql.GraphQuery{
						{Var: free, Attr: f.DgraphPredicate(), Filter: &dql.FilterTree{Func: uidOfVar(items)}}}},
					&dql.GraphQuery{Attr: block, Func: uidOfVar(items), Args: map[string]string{"first": "1"},
						Filter:   &dql.FilterTree{Op: "not", Child: []*dql.FilterTree{{Func: uidOfVar(free)}}},
						Children: []*dql.GraphQuery{{Attr: "uid"}}})
				continue
			}
			block := fmt.Sprintf("softOwnerCheck_%d", len(questions)+1)
			questions[block] = asked{typ: typ, field: f, owner: true}
			queries = append(queries, &dql.GraphQuery{
				Attr:    block,
				Func:    &dql.Function{Name: "uid", UID: uids},
				Filter:  flagged(cfg.FlagPred),
				Cascade: []string{"__all__"},
				Children: []*dql.GraphQuery{
					{Attr: "uid"},
					{
						Attr:     f.DgraphPredicate(),
						Filter:   notFlagged(child.FlagPred),
						Args:     map[string]string{"first": "1"},
						Children: []*dql.GraphQuery{{Attr: "uid"}},
					},
				},
			})
		}
	}
	if len(queries) == 0 {
		return nil
	}

	resp, err := executor.Execute(ctx, &dgoapi.Request{
		Query:    dgraph.AsString(queries),
		ReadOnly: false, // must share the uncommitted txn
		StartTs:  mutResp.Txn.GetStartTs(),
	}, nil)
	if err != nil {
		return errors.Wrapf(err, "soft delete: the owners of the records written could not be read")
	}
	var answer map[string]interface{}
	if len(resp.GetJson()) > 0 {
		if err := json.Unmarshal(resp.GetJson(), &answer); err != nil {
			return errors.Wrapf(err, "soft delete: the owners of the records written could not be read")
		}
	}
	blocks := make([]string, 0, len(questions))
	for block := range questions {
		blocks = append(blocks, block)
	}
	sort.Strings(blocks)
	for _, block := range blocks {
		held := blockUIDs(answer, block)
		if len(held) == 0 {
			continue
		}
		q := questions[block]
		if q.item && q.owner {
			return errors.Errorf("a %s cannot be added to a %s that is deleted, unless a record that is not deleted holds it too",
				q.field.Type().Name(), q.typ.Name())
		}
		if q.item {
			return errors.Errorf("%s %s cannot be tied only to records that are deleted (%s)",
				q.typ.Name(), some(held), q.field.Name())
		}
		if q.owner {
			return errors.Errorf("%s %s is deleted: a %s cannot be added to it",
				q.typ.Name(), some(held), q.field.Type().Name())
		}
		return errors.Errorf("%s %s cannot be tied to a deleted %s (%s)",
			q.typ.Name(), some(held), q.field.Type().Name(), q.field.Name())
	}
	return nil
}

// checkSoftDelete holds the soft-delete rules for a mutation that has written and not
// yet committed. An error is a refusal: the caller aborts the transaction.
func checkSoftDelete(ctx context.Context, mutation schema.Mutation, executor DgraphExecutor,
	rewriter MutationRewriter, mutResp *dgoapi.Response, newNodes map[string]schema.Type,
	result map[string]interface{}) error {

	switch mutation.MutationType() {
	case schema.DeleteMutation:
		if err := checkDeleteOfUnflagged(mutation.MutatedType(), result); err != nil {
			return err
		}
		return checkRestrictedDelete(mutation.MutatedType(), result)
	case schema.AddMutation, schema.UpdateMutation:
	default:
		return nil
	}
	if planner, ok := rewriter.(softDeletePlanner); ok {
		if plan := planner.SoftDeletePlan(); plan != nil {
			claims, err := mutation.GetAuthMeta().ExtractCustomClaims(ctx)
			if err != nil {
				return err
			}
			auth := schema.AuthCtx{AuthVariables: claims.AuthVariables}
			if err := plan.check(ctx, executor, auth, result); err != nil {
				return err
			}
		}
	}
	return checkSoftOwners(ctx, mutation, executor, rewriter, mutResp, newNodes, result)
}

// softDeletedWith returns the records an update flagged with its own, by type; nil for
// any other mutation.
func softDeletedWith(rewriter MutationRewriter, result map[string]interface{}) map[string][]string {
	if planner, ok := rewriter.(softDeletePlanner); ok {
		return planner.SoftDeletePlan().softDeleted(result)
	}
	return nil
}
