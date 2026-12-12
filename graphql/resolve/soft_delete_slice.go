/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/pkg/errors"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

// Soft delete in slices.
//
// A soft delete that would take more records than one transaction should is done a slice
// at a time. trash{X}(filter, first: N) starts it: it soft-deletes the records it names
// and at most N of each kind of record they own directly (soft_delete.go). What is left
// is reached through the unit the delete made, with three mutations on the unit's type.
// Each does one slice and answers with how many records it took and how many are left:
//
//	trash{U}(filter, first)    soft-deletes the next live records owned by a record the
//	                           unit holds, into the unit. It goes down a level at a time,
//	                           so `remaining` counts only the level it is on: the delete
//	                           is finished when a call answers 0 and 0.
//	restore{U}(filter, first)  restores the next records the unit holds whose owners are
//	                           all live, so owners go first. A record whose owner is
//	                           soft-deleted waits.
//	delete{U}(filter, first)   deletes for good the next records the unit holds that own
//	                           nothing, so leaves go first; and the unit itself once it
//	                           holds nothing.
//
// trash{U} writes in one upsert: the records it takes are chosen and written at the same
// snapshot. restore{U} and delete{U} choose with one query and then run restore{X} and
// delete{X} on what they chose, a type at a time, as a client would: every rule those
// mutations are held to holds here, and a record that stopped being ready between the
// choice and the write is refused there and chosen again by a later slice.
//
// Each mutation acts on one unit: a filter that matches more is refused.

const (
	sliceMemberVar   = "sliceMember"
	sliceMemberCount = "sliceMembers"
	sliceTakeVar     = "sliceTake%d"
	sliceTakenBlock  = "sliceTaken_%d"
	sliceLeftBlock   = "sliceLeft_%d"
	// slicePickedBlock answers with the records of one type the unit was started from.
	slicePickedBlock = "slicePicked_%d"
	// sliceStopVar and sliceStopBlock: the records of a slice that stop the delete.
	sliceStopVar    = "sliceStop%d"
	sliceStopBlock  = "sliceStopped_%d"
	sliceReadyBlock = "sliceReady_%d"
)

// softNow is the time stamped on the records a slice soft-deletes.
var softNow = func() string { return time.Now().UTC().Format(time.RFC3339Nano) }

type softSliceResolver struct {
	fns *ResolverFns
}

// NewSoftSliceResolver resolves trash{U} and restore{U} on the type of a soft delete
// unit, and delete{U} where it is asked for in slices.
func NewSoftSliceResolver(fns *ResolverFns) MutationResolver {
	return &softSliceResolver{fns: fns}
}

// isSoftSliceDelete says whether a delete mutation is the delete of a unit in slices.
func isSoftSliceDelete(m schema.Mutation) bool {
	return m.ArgValue(schema.SoftSliceArg) != nil && m.MutatedType() != nil &&
		len(m.MutatedType().SoftUnitMembers()) > 0
}

func (r *softSliceResolver) Resolve(ctx context.Context, m schema.Mutation) (*Resolved, bool) {
	unit := m.MutatedType()
	first := sliceArg(m)
	if first <= 0 {
		return EmptyResult(m, errors.Errorf("%s must be more than 0", schema.SoftSliceArg)), false
	}
	if err := sliceLimit(ctx, m.Name(), first); err != nil {
		return EmptyResult(m, err), false
	}
	// A slice is made of transactions of its own, each committed as it goes: there is no
	// one transaction to run and then give up, which is what a dry run is.
	if m.IsDryRun() {
		return EmptyResult(m, errors.Errorf("%s cannot be tried out with @dryRun: a slice commits as it goes",
			m.Name())), false
	}

	var taken, left int
	var err error
	switch {
	case m.MutationType() == schema.DeleteMutation:
		taken, left, err = r.purge(ctx, m, unit, first)
	case m.Name() == unit.MutationFor("trash"):
		taken, left, err = r.carryOn(ctx, m, unit, first)
	default:
		taken, left, err = r.restore(ctx, m, unit, first)
	}
	if err != nil {
		return EmptyResult(m, err), false
	}
	// A call that took nothing while records are left cannot be carried on by making it
	// again: what is left waits on something outside this unit, or is not this caller's.
	// It is told, where "0 taken, some left" would have a caller repeat it for ever.
	if taken == 0 && left > 0 {
		return EmptyResult(m, errors.Errorf("%s took nothing, and %d records are left in the %s: each waits on a "+
			"record that is in the Trash in another %s (its owner, for a restore; a record it owns, for a delete), "+
			"or is not the caller's to work on", m.Name(), left, unit.Name(), unit.Name())), false
	}
	return DataResult(m, map[string]interface{}{m.Name(): map[string]interface{}{
		schema.NumUid: json.Number(strconv.Itoa(taken)),
		"remaining":   json.Number(strconv.Itoa(left)),
		schema.Msg:    "Deleted",
	}}, nil), true
}

// unitQuery returns the block that finds the unit the mutation names, as x, held to the
// rule the selector picks; and the block that finds the records the unit holds.
func (r *softSliceResolver) unitQuery(ctx context.Context, m schema.Mutation,
	selector func(schema.Type) *schema.RuleNode, inverse string) (string, error) {

	claims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return "", err
	}
	// Rewriting a filter takes the ids out of it as it turns them into the root of the
	// query. The mutation's filter is put back as it was: delete{U} goes on to resolve
	// the same mutation with the type's own delete, which, given a filter with no ids
	// left in it, would take every node of the type.
	if filter := extractMutationFilter(m); filter != nil {
		kept := x.DeepCopyJsonMap(filter)
		defer func() {
			for k := range filter {
				delete(filter, k)
			}
			for k, v := range kept {
				filter[k] = v
			}
		}()
	}
	cache := make(map[string]string)
	authRw := &authRewriter{
		authVariables: claims.AuthVariables,
		varGen:        NewVariableGenerator(),
		selector:      selector,
		parentVarName: m.MutatedType().Name() + "Root",
		mutVarCache:   &cache,
		forceForward:  true,
		grants:        mutationGrants(ctx, claims.AuthVariables, m.MutatedType(), selector, true),
	}
	q := strings.TrimSpace(dgraph.AsString(
		RewriteUpsertQueryFromMutation(m, authRw, MutationQueryVar, m.Name(), "")))
	q = strings.TrimSuffix(q, "}")
	q += fmt.Sprintf("  var(func: uid(%s)) {\n    %s as %s\n  }\n", MutationQueryVar, sliceMemberVar, inverse)
	return q, nil
}

// unitInverse returns the edge by which the unit holds its records. Every type that goes
// into the unit must name the same one.
func unitInverse(unit schema.Type, members []schema.Type) (string, error) {
	inverse := ""
	for _, t := range members {
		cfg := t.SoftDelete()
		if cfg == nil {
			continue
		}
		if cfg.UnitInversePred == "" || (inverse != "" && inverse != cfg.UnitInversePred) {
			return "", errors.Errorf(
				"%s cannot be worked on in slices: every type that goes into it must point at it "+
					"with the same inverse edge", unit.Name())
		}
		inverse = cfg.UnitInversePred
	}
	if inverse == "" {
		return "", errors.Errorf("%s holds no records", unit.Name())
	}
	return inverse, nil
}

// oneUnit reads how many units the filter matched: an error for more than one.
func oneUnit(m schema.Mutation, result map[string]interface{}) (bool, error) {
	switch n := len(blockUIDs(result, m.Name())); {
	case n == 0:
		return false, nil
	case n > 1:
		return false, errors.Errorf("%s works on one %s a call: the filter matches %d",
			m.Name(), m.MutatedType().Name(), n)
	}
	return true, nil
}

// noUnit is the refusal of a slice call that names no unit the caller may work on. It is
// an error and not a count of 0 with 0 remaining: that answer is how a caller that
// repeats the call is told the work is done, and nothing was done here. It does not say
// which of the two it is, as a count of 0 does not: a unit that is not there, or one the
// rules keep from this caller.
func noUnit(m schema.Mutation) error {
	return errors.Errorf("%s did nothing: no %s matches the filter, or the caller may not work on it",
		m.Name(), m.MutatedType().Name())
}

func blockCount(result map[string]interface{}, block string) int {
	rows, _ := result[block].([]interface{})
	for _, row := range rows {
		if obj, ok := row.(map[string]interface{}); ok {
			if n, ok := obj["count"].(float64); ok {
				return int(n)
			}
		}
	}
	return 0
}

// carryOn is trash{U}: it soft-deletes, into the unit, at most `first` of each kind of
// live record owned by a record the unit holds.
func (r *softSliceResolver) carryOn(ctx context.Context, m schema.Mutation, unit schema.Type,
	first int) (taken, left int, err error) {

	members := unit.SoftUnitMembers()
	inverse, err := unitInverse(unit, members)
	if err != nil {
		return 0, 0, err
	}

	type edge struct {
		pred     string
		child    schema.Type
		cfg      *schema.SoftDeleteConfig
		authMode string
		// refuseIf and reason: what stops the delete of the owner (@cascadeDelete(refuseIf)).
		refuseIf map[string]interface{}
		reason   string
		// field is the edge itself; item, whether its records may have other holders.
		field schema.FieldDefinition
		item  bool
	}
	var edges []edge
	seen := map[string]bool{}
	for _, t := range members {
		for _, f := range t.SoftCascadeFields() {
			cfg := f.Type().SoftDelete()
			if cfg == nil || cfg.UnitPred == "" || seen[f.DgraphPredicate()] {
				continue
			}
			if cfg.Limit > 0 && first > cfg.Limit {
				return 0, 0, errors.Errorf("%s cannot be deleted in slices of %d: the limit is %d",
					f.Type().Name(), first, cfg.Limit)
			}
			seen[f.DgraphPredicate()] = true
			own := f.CascadeDeleteConfig()
			edges = append(edges, edge{f.DgraphPredicate(), f.Type(), cfg, own.AuthMode, own.RefuseIf, own.RefuseReason,
				f, isItemEdge(f)})
		}
	}
	if len(edges) == 0 {
		return 0, 0, nil
	}

	q, err := r.unitQuery(ctx, m, updateAuthSelector, inverse)
	if err != nil {
		return 0, 0, err
	}
	q += fmt.Sprintf("  var(func: uid(%s)) {\n", sliceMemberVar)
	for i, e := range edges {
		q += fmt.Sprintf("    "+softCandVar+" as %s @filter(NOT (eq(%s, true)))\n", i+1, e.pred, e.cfg.FlagPred)
	}
	q += "  }\n"
	// from holds, for each edge, the variable of the records a slice may take. For an
	// owned record that is every live record on the edge. For an item it is the ones no
	// record holds that is out of the Trash: everything the unit holds is in it already,
	// so nothing has to be set aside as going.
	from := make([]string, len(edges))
	for i, e := range edges {
		from[i] = fmt.Sprintf(softCandVar, i+1)
		if !e.item {
			continue
		}
		from[i] = fmt.Sprintf(softItemCandVar, i+1)
		blocks := strings.TrimSpace(dgraph.AsString(orphanBlocks(i+1, e.field, fmt.Sprintf(softCandVar, i+1), from[i], nil)))
		q += "  " + strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(blocks, "query {"), "}")) + "\n"
	}
	// The records the deletion was started from: the ones its caller picked. Carrying it
	// on is held to the right to have started it (below).
	var picked []schema.Type
	for _, t := range members {
		if cfg := t.SoftDelete(); cfg != nil && cfg.PickedPred != "" {
			picked = append(picked, t)
			q += fmt.Sprintf("  "+slicePickedBlock+"(func: uid(%s)) @filter(type(%s) AND eq(%s, true)) {\n    uid\n  }\n",
				len(picked), sliceMemberVar, t.DgraphName(), cfg.PickedPred)
		}
	}
	now := softNow()
	var mutations []*dgoapi.Mutation
	var stops []string
	for i, e := range edges {
		take := fmt.Sprintf(sliceTakeVar, i+1)
		q += fmt.Sprintf("  %s as var(func: uid(%s), first: %d)\n", take, from[i], first)
		q += fmt.Sprintf("  "+sliceTakenBlock+"(func: uid(%s)) {\n    uid\n  }\n", i+1, take)
		q += fmt.Sprintf("  "+sliceLeftBlock+"(func: uid(%s)) {\n    count(uid)\n  }\n", i+1, from[i])
		// A record that stops the delete of its owner stops the slice that would take it:
		// it was asked when the delete was started, and the record may have changed since
		// (an ad made live under a job that is on its way to the Trash).
		if len(e.refuseIf) > 0 {
			filter, _ := buildFilter(e.child, x.DeepCopyJsonMap(e.refuseIf), nil, "")
			stopped := fmt.Sprintf(sliceStopVar, i+1)
			blocks := strings.TrimSpace(dgraph.AsString([]*dql.GraphQuery{
				{Var: stopped, Attr: "var", Func: uidOfVar(take), Filter: filter},
				{Attr: fmt.Sprintf(sliceStopBlock, i+1), Func: uidOfVar(stopped), Args: map[string]string{"first": "1"},
					Children: []*dql.GraphQuery{{Attr: "uid"}}},
			}))
			q += "  " + strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(blocks, "query {"), "}")) + "\n"
			stops = append(stops, fmt.Sprintf("eq(len(%s), 0)", stopped))
		}

		ref := map[string]interface{}{"uid": fmt.Sprintf("uid(%s)", take)}
		record := map[string]interface{}{
			"uid":          ref["uid"],
			e.cfg.FlagPred: true,
			e.cfg.UnitPred: map[string]interface{}{"uid": MutationQueryVarUID},
		}
		if e.cfg.AtPred != "" {
			record[e.cfg.AtPred] = now
		}
		var held interface{} = ref
		if e.cfg.UnitInverseList {
			held = []interface{}{ref}
		}
		b, err := json.Marshal([]interface{}{
			record,
			map[string]interface{}{"uid": MutationQueryVarUID, e.cfg.UnitInversePred: held},
		})
		if err != nil {
			return 0, 0, err
		}
		mutations = append(mutations, &dgoapi.Mutation{
			SetJson: b,
			Cond:    fmt.Sprintf("@if(eq(len(%s), 1) AND gt(len(%s), 0))", MutationQueryVar, take),
		})
	}
	// nothing of the slice is written if any record of it stops the delete
	for _, mut := range mutations {
		for _, stop := range stops {
			mut.Cond = andCond(mut.Cond, stop)
		}
	}
	// The slice that finds no live record left under anything the unit holds takes the
	// mark off the unit: the delete that was started in slices is done.
	for _, t := range members {
		cfg := t.SoftDelete()
		if cfg == nil || cfg.PendingPred == "" {
			continue
		}
		b, err := json.Marshal(map[string]interface{}{"uid": MutationQueryVarUID, cfg.PendingPred: false})
		if err != nil {
			return 0, 0, err
		}
		done := fmt.Sprintf("@if(eq(len(%s), 1)", MutationQueryVar)
		for i := range edges {
			done += fmt.Sprintf(" AND eq(len(%s), 0)", from[i])
		}
		mutations = append(mutations, &dgoapi.Mutation{SetJson: b, Cond: done + ")"})
		break
	}
	q += "}"

	resp, err := r.fns.Ex.Execute(ctx, &dgoapi.Request{Query: q, Mutations: mutations}, nil)
	commit := false
	defer func() {
		if !commit && resp != nil && resp.Txn != nil {
			resp.Txn.Aborted = true
			_, _ = r.fns.Ex.CommitOrAbort(ctx, resp.Txn)
		}
	}()
	if err != nil {
		return 0, 0, errors.Wrapf(err, "%s failed", m.Name())
	}
	var result map[string]interface{}
	if len(resp.GetJson()) > 0 {
		if err := json.Unmarshal(resp.GetJson(), &result); err != nil {
			return 0, 0, err
		}
	}
	if found, err := oneUnit(m, result); err != nil {
		return 0, 0, err
	} else if !found {
		return 0, 0, noUnit(m)
	}

	for i, e := range edges {
		if len(e.refuseIf) == 0 {
			continue
		}
		if stopped := blockUIDs(result, fmt.Sprintf(sliceStopBlock, i+1)); len(stopped) > 0 {
			reason := e.reason
			if reason == "" {
				reason = "it stops the delete of what owns it"
			}
			return 0, 0, errors.Errorf("%s cannot go on: a %s stops it: %s", m.Name(), e.child.Name(), reason)
		}
	}

	claims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return 0, 0, err
	}
	auth := schema.AuthCtx{AuthVariables: claims.AuthVariables}
	// Carrying a delete on takes what the records in the unit own without asking of each
	// whether the caller may, as the delete that started it did: the right to delete the
	// owner is the right to delete what it owns. So the caller of this has to be one who
	// could have started it, by the update rule of the records it was started from.
	for i, t := range picked {
		uids := blockUIDs(result, fmt.Sprintf(slicePickedBlock, i+1))
		for start := 0; start < len(uids); start += softAuthBatch {
			end := start + softAuthBatch
			if end > len(uids) {
				end = len(uids)
			}
			if _, err := applyAuthMode(ctx, r.fns.Ex, auth, t, uids[start:end],
				"enforce", updateAuthSelector, "update"); err != nil {
				return 0, 0, errors.Errorf("%s is not the caller's to carry on: the %s it was started from is not "+
					"theirs to delete", m.Name(), t.Name())
			}
		}
	}
	for i, e := range edges {
		uids := blockUIDs(result, fmt.Sprintf(sliceTakenBlock, i+1))
		taken += len(uids)
		left += blockCount(result, fmt.Sprintf(sliceLeftBlock, i+1)) - len(uids)
		if e.authMode != "enforce" {
			continue
		}
		for start := 0; start < len(uids); start += softAuthBatch {
			end := start + softAuthBatch
			if end > len(uids) {
				end = len(uids)
			}
			if _, err := applyAuthMode(ctx, r.fns.Ex, auth, e.child, uids[start:end],
				"enforce", updateAuthSelector, "update"); err != nil {
				return 0, 0, errors.Wrapf(err, "the %s of this %s cannot be deleted", e.child.Name(), unit.Name())
			}
		}
	}
	if resp.Txn != nil {
		// what only this layer knows of the transaction: its root is the unit
		x.NoteTxnRoots(resp.Txn.GetStartTs(), blockUIDs(result, m.Name()),
			[]string{unit.Name(), unit.DgraphName()}, false)
		if _, err := r.fns.Ex.CommitOrAbort(ctx, resp.Txn); err != nil {
			return 0, 0, errors.Wrapf(err, "%s failed to commit", m.Name())
		}
	}
	commit = true
	return taken, left, nil
}

// choose runs the query that finds the unit and, for each type it holds, the records a
// slice may take. filterOf gives, for a type, the blocks to run before its choice and the
// filter that makes the choice.
func (r *softSliceResolver) choose(ctx context.Context, m schema.Mutation, unit schema.Type,
	selector func(schema.Type) *schema.RuleNode, first int,
	filterOf func(t schema.Type) (before string, filter string)) (
	members []schema.Type, chosen map[string][]string, held int, found string, err error) {

	members = unit.SoftUnitMembers()
	inverse, err := unitInverse(unit, members)
	if err != nil {
		return nil, nil, 0, "", err
	}
	q, err := r.unitQuery(ctx, m, selector, inverse)
	if err != nil {
		return nil, nil, 0, "", err
	}
	for i, t := range members {
		before, filter := filterOf(t)
		q += before
		q += fmt.Sprintf("  "+sliceReadyBlock+"(func: uid(%s), first: %d) @filter(%s) {\n    uid\n  }\n",
			i+1, sliceMemberVar, first, filter)
	}
	q += fmt.Sprintf("  %s(func: uid(%s)) {\n    count(uid)\n  }\n}", sliceMemberCount, sliceMemberVar)

	resp, err := r.fns.Ex.Execute(ctx, &dgoapi.Request{Query: q, ReadOnly: true}, nil)
	if err != nil {
		return nil, nil, 0, "", errors.Wrapf(err, "%s could not read what the %s holds", m.Name(), unit.Name())
	}
	var result map[string]interface{}
	if len(resp.GetJson()) > 0 {
		if err := json.Unmarshal(resp.GetJson(), &result); err != nil {
			return nil, nil, 0, "", err
		}
	}
	if one, err := oneUnit(m, result); err != nil || !one {
		return nil, nil, 0, "", err
	}
	found = blockUIDs(result, m.Name())[0]
	chosen = map[string][]string{}
	for i, t := range members {
		chosen[t.Name()] = blockUIDs(result, fmt.Sprintf(sliceReadyBlock, i+1))
	}
	return members, chosen, blockCount(result, sliceMemberCount), found, nil
}

// restore is restore{U}: it restores at most `first` of each type of record the unit
// holds, taking only those none of whose owners is soft-deleted.
func (r *softSliceResolver) restore(ctx context.Context, m schema.Mutation, unit schema.Type,
	first int) (taken, left int, err error) {

	n := 0
	members, chosen, held, found, err := r.choose(ctx, m, unit, updateAuthSelector, first,
		func(t schema.Type) (string, string) {
			before := ""
			filter := fmt.Sprintf("type(%s)", t.DgraphName())
			// A record is held back by an owner that is soft-deleted. From the records the
			// unit holds, find such owners along the edge back to the owner; what those
			// owners own, along the edge forward, is what waits.
			for _, back := range t.SoftOwnerFields() {
				forward := back.Inverse()
				flags := ownerFlags(back.Type())
				if len(flags) == 0 || forward == nil {
					continue
				}
				n++
				if isItemEdge(forward) {
					// An item comes back once one of the records that hold it is out of the
					// Trash, and waits while none is. One that nothing holds does not wait.
					before += fmt.Sprintf("  var(func: uid(%s)) @filter(type(%s)) {\n"+
						"    sliceLiveHolder%d as %s @filter(%s)\n  }\n"+
						"  var(func: uid(sliceLiveHolder%d)) {\n    sliceFree%d as %s\n  }\n",
						sliceMemberVar, t.DgraphName(), n, back.DgraphPredicate(), filterText(notFlaggedByAny(flags)),
						n, n, forward.DgraphPredicate())
					filter += fmt.Sprintf(" AND (NOT has(%s) OR uid(sliceFree%d))", back.DgraphPredicate(), n)
					continue
				}
				before += fmt.Sprintf("  var(func: uid(%s)) @filter(type(%s)) {\n"+
					"    sliceHeldBy%d as %s @filter(%s)\n  }\n"+
					"  var(func: uid(sliceHeldBy%d)) {\n    sliceHeld%d as %s\n  }\n",
					sliceMemberVar, t.DgraphName(), n, back.DgraphPredicate(), filterText(flaggedByAny(flags)),
					n, n, forward.DgraphPredicate())
				filter += fmt.Sprintf(" AND NOT uid(sliceHeld%d)", n)
			}
			return before, filter
		})
	if err != nil {
		return 0, 0, err
	}
	if found == "" {
		return 0, 0, noUnit(m)
	}
	claims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return 0, 0, err
	}
	auth := schema.AuthCtx{AuthVariables: claims.AuthVariables}
	// A type that is refused does not hold the others up: each is tried, and what was
	// refused is told at the end with what was done.
	var refused []string
	for _, t := range members {
		uids := chosen[t.Name()]
		if len(uids) == 0 {
			continue
		}
		name := t.MutationFor("restore")
		if name == "" {
			refused = append(refused, fmt.Sprintf("%s has no restore mutation", t.Name()))
			continue
		}
		// What went with its owner comes back with it, on the same right (restoredUnderOwner);
		// the rest is held to its own rule.
		under, err := restoredUnderOwner(ctx, r.fns.Ex, auth, t, uids)
		if err != nil {
			refused = append(refused, fmt.Sprintf("%s: %s", t.Name(), err))
			continue
		}
		var byOwner, own []string
		for _, uid := range uids {
			if under[uid] {
				byOwner = append(byOwner, uid)
			} else {
				own = append(own, uid)
			}
		}
		for _, part := range []struct {
			ctx  context.Context
			uids []string
		}{{withOwnerAuthority(ctx), byOwner}, {ctx, own}} {
			if len(part.uids) == 0 {
				continue
			}
			done, err := r.inBatches(part.ctx, m, name, t, part.uids, batchWithin(ctx, softRestoreBatch), r.fns.Urw)
			taken += done
			if err != nil {
				refused = append(refused, fmt.Sprintf("%s: %s", t.Name(), err))
			}
		}
	}
	if len(refused) > 0 {
		return taken, held - taken, errors.Errorf("%s restored %d records, %d are left, and was refused for: %s",
			m.Name(), taken, held-taken, strings.Join(refused, "; "))
	}
	return taken, held - taken, nil
}

// purge is delete{U} in slices: it deletes for good at most `first` of each type of
// record the unit holds, taking only those that own nothing. The call that takes the
// last of them deletes the unit too, with the type's own delete, and counts it. A unit
// that already holds nothing is deleted the same way.
func (r *softSliceResolver) purge(ctx context.Context, m schema.Mutation, unit schema.Type,
	first int) (taken, left int, err error) {

	members, chosen, held, found, err := r.choose(ctx, m, unit, deleteAuthSelector, first,
		func(t schema.Type) (string, string) {
			filter := fmt.Sprintf("type(%s)", t.DgraphName())
			for _, f := range t.SoftCascadeFields() {
				// Items do not make a record wait: the delete of the record takes the ones
				// nothing else holds, and lets go of the rest.
				if isItemEdge(f) {
					continue
				}
				filter += fmt.Sprintf(" AND NOT has(%s)", f.DgraphPredicate())
			}
			return "", filter
		})
	if err != nil {
		return 0, 0, err
	}
	if found == "" {
		return 0, 0, noUnit(m)
	}
	// The unit goes by its id, the one this call found, with the type's own delete: held
	// to its rule, and refused if a record has come into the unit since. It is not the
	// caller's filter asked again, which could by then name another unit.
	removeUnit := func() (int, error) {
		name := unit.MutationFor("delete")
		if name == "" {
			return 0, errors.Errorf("%s has no delete mutation", unit.Name())
		}
		return r.run(ctx, m, name, unit, []string{found}, r.fns.Drw)
	}
	if held == 0 {
		n, err := removeUnit()
		return n, 0, err
	}
	var refused []string
	for _, t := range members {
		uids := chosen[t.Name()]
		if len(uids) == 0 {
			continue
		}
		name := t.MutationFor("delete")
		if name == "" {
			// A type with no delete of its own is removed with a record that holds it
			// (its notes, its tasks): it is not deleted here, and is not a refusal while a
			// record of the unit can still take it.
			if !isItemType(t) {
				refused = append(refused, fmt.Sprintf("%s has no delete mutation", t.Name()))
			}
			continue
		}
		done, err := r.inBatches(ctx, m, name, t, uids, batchWithin(ctx, softPurgeBatch), func() MutationRewriter { return r.fns.Drw })
		taken += done
		if err != nil {
			refused = append(refused, fmt.Sprintf("%s: %s", t.Name(), err))
		}
	}
	if len(refused) > 0 {
		return taken, held - taken, errors.Errorf("%s deleted %d records, %d are left, and was refused for: %s",
			m.Name(), taken, held-taken, strings.Join(refused, "; "))
	}
	if taken < held {
		return taken, held - taken, nil
	}
	// The call took the last of what the unit held, so the unit goes in it too: a caller
	// that stops when nothing remains leaves no empty unit behind. The delete of the last
	// record may have taken it already (removeEmptiedUnits); it is counted either way,
	// since it is gone either way.
	if _, err := removeUnit(); err != nil {
		return taken, 0, errors.Errorf("%s deleted %d records and could not remove the %s: %s",
			m.Name(), taken, unit.Name(), err)
	}
	return taken + 1, 0, nil
}

// The most records one restore{X} or delete{X} is given by a slice. A record deleted for
// good takes its parts with it (a job ad its forms, their fields, its history), so a
// delete is counted in the thousands of writes a record, and a batch of the size of a
// slice would be more than a transaction may hold.
const (
	softRestoreBatch = 1000
	softPurgeBatch   = 50
)

// inBatches runs name on uids, a batch at a time, each batch a transaction of its own.
// A batch refused for being too much for one transaction is tried again in halves, down
// to a record at a time. Any other refusal ends it: what was done stays done.
func (r *softSliceResolver) inBatches(ctx context.Context, parent schema.Mutation, name string,
	typ schema.Type, uids []string, size int, rewriter func() MutationRewriter) (int, error) {

	done := 0
	for start := 0; start < len(uids); {
		end := start + size
		if end > len(uids) {
			end = len(uids)
		}
		n, err := r.run(ctx, parent, name, typ, uids[start:end], rewriter())
		if err != nil {
			if size > 1 && tooMuchForATransaction(err) {
				size = (size + 1) / 2
				continue
			}
			return done, err
		}
		done += n
		start = end
	}
	return done, nil
}

// tooMuchForATransaction says whether err is the engine refusing a request for its size.
func tooMuchForATransaction(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "NQuad count in the request") || strings.Contains(msg, "transaction is too big")
}

// run resolves name(filter: {id: uids}) as the caller of parent, with the rewriter of its
// kind, and returns how many records it wrote.
func (r *softSliceResolver) run(ctx context.Context, parent schema.Mutation, name string,
	typ schema.Type, uids []string, rewriter MutationRewriter) (int, error) {

	id := typ.IDField()
	if id == nil {
		return 0, errors.Errorf("%s has no ID field to name its records by", typ.Name())
	}
	ids := make([]interface{}, len(uids))
	for i, uid := range uids {
		ids[i] = uid
	}
	op, err := parent.Operation().Schema().Operation(&schema.Request{
		Query: fmt.Sprintf("mutation($ids: [ID!]) { %s(filter: {%s: $ids}) { %s } }",
			name, id.Name(), schema.NumUid),
		Variables: map[string]interface{}{"ids": ids},
	})
	if err != nil {
		return 0, err
	}
	mutations := op.Mutations()
	if len(mutations) != 1 {
		return 0, errors.Errorf("(internal error) %s did not parse as one mutation", name)
	}
	resolved, _ := NewDgraphResolver(rewriter, r.fns.Ex).Resolve(ctx, mutations[0])
	if resolved == nil {
		return 0, errors.Errorf("(internal error) %s gave no answer", name)
	}
	// An empty list of errors is not an error.
	if errs := schema.AsGQLErrors(resolved.Err); len(errs) > 0 {
		return 0, errs
	}
	var answer map[string]map[string]interface{}
	if len(resolved.Data) > 0 {
		if err := json.Unmarshal(resolved.Data, &answer); err != nil {
			return 0, err
		}
	}
	n, _ := answer[name][schema.NumUid].(float64)
	return int(n), nil
}
