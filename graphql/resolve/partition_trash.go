/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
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

	"github.com/golang/glog"
	"github.com/pkg/errors"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/edgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: a tenant in the Trash, and its removal.
//
// A partition is built around one record, of the type marked @tenant. Where that type
// declares a Trash (@softDelete), the record's own state is the partition's:
//
//   - While the record is flagged, the partition is closed. A tenant's token is let in
//     only if its bearer may take the record out again (the type's update rule, which
//     is what restore{T} is held to), and such a request may do three things: read the
//     tenant type, restore{T} and delete{T}. Nothing else in the partition is read or
//     written through GraphQL, and DQL was never open to a tenant's token.
//   - delete{T}, where the type's delete rule and the rules of its Trash allow it,
//     removes nothing. It records, in the registry of namespaces, that the removal of
//     the partition was asked for. From then on no tenant's token is let in at all.
//     Dropping the partition is an administrative act, for a service or an operator:
//     it is slow at size, it cannot be undone, and what the tenant holds outside the
//     database has to be removed first.
//
// The schema declares all of it with what it already has: which type is the tenant,
// that it has a Trash, and who may update and delete it. An operator or a service,
// under its own ACL identity, is not a tenant's token and is not held to any of this.

// tenantTrashFlag returns the tenant type and the predicate of its flag, or nil if the
// schema marks no tenant or the tenant has no Trash.
func tenantTrashFlag(sch schema.Schema) (schema.Type, string) {
	if sch == nil {
		return nil, ""
	}
	typ := sch.TenantType()
	if typ == nil {
		return nil, ""
	}
	cfg := typ.SoftDelete()
	if cfg == nil || cfg.FlagPred == "" {
		return nil, ""
	}
	return typ, cfg.FlagPred
}

// flaggedTenants returns the tenant records of the partition ctx is in that are flagged.
func flaggedTenants(ctx context.Context, executor DgraphExecutor, typ schema.Type, flagPred string) ([]string, error) {
	query := fmt.Sprintf("{ t(func: type(%s)) @filter(eq(%s, true)) { uid } }", typ.DgraphName(), flagPred)
	resp, err := executor.Execute(ctx, &dgoapi.Request{Query: query, ReadOnly: true}, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		T []struct{ Uid string } `json:"t"`
	}
	if len(resp.GetJson()) > 0 {
		if err := json.Unmarshal(resp.GetJson(), &out); err != nil {
			return nil, err
		}
	}
	uids := make([]string, 0, len(out.T))
	for _, t := range out.T {
		uids = append(uids, t.Uid)
	}
	return uids, nil
}

// TenantTrash says, for the partition ctx is in, whether its tenant record is in the
// Trash and, if it is, whether a caller with these claims may take it out again. It is
// asked by the partition's door, as the caller.
func TenantTrash(ctx context.Context, sch schema.Schema, claims map[string]interface{}) (
	inTrash, mayRestore bool, err error) {

	typ, flagPred := tenantTrashFlag(sch)
	if typ == nil {
		return false, false, nil
	}
	executor := NewDgraphExecutor()
	// What the door is told stands until what it read is written: the flag, for a
	// partition that is open; anything at all, for one that is closed, where who may
	// restore is the rules' to say and next to nothing is written.
	reading := readsCollectorOf(ctx)
	if reading != nil {
		reading.add([]string{typ.DgraphName(), flagPred}, true)
	}
	uids, err := flaggedTenants(ctx, executor, typ, flagPred)
	if err != nil || len(uids) == 0 {
		return false, false, err
	}
	if reading != nil {
		reading.add(nil, false)
	}
	allowed, err := applyAuthMode(ctx, executor, schema.AuthCtx{AuthVariables: claims}, typ, uids,
		"filter", updateAuthSelector, "update")
	if err != nil {
		return true, false, err
	}
	return true, len(allowed) > 0, nil
}

// checkTenantInTrash refuses what a request let into a closed partition may not do:
// anything but a read of the tenant type and the tenant's own restore and delete.
func checkTenantInTrash(ctx context.Context, sch schema.Schema, op schema.Operation) error {
	if !x.TenantInTrash(ctx) {
		return nil
	}
	typ, _ := tenantTrashFlag(sch)
	if typ == nil {
		return nil
	}
	refuse := func(name string) error {
		return errors.Errorf("%s is refused: this %s is in the Trash. It can be read, restored with %s, "+
			"or removed for good with %s", name, typ.Name(), typ.MutationFor("restore"), typ.MutationFor("delete"))
	}
	// What is read is the tenant record's own values. A selection that goes on from it,
	// to the records the tenant holds, would read the rest of the partition through it.
	beyond := func(name string, f schema.Field) error {
		if at := beyondTenantRecord(f, typ, false); at != "" {
			return errors.Errorf("%s is refused at %s: this %s is in the Trash, and only its own values are read, "+
				"not what it holds", name, at, typ.Name())
		}
		return nil
	}
	if op.IsQuery() {
		for _, q := range op.Queries() {
			switch q.QueryType() {
			case schema.SchemaQuery:
				continue
			case schema.GetQuery, schema.FilterQuery, schema.AggregateQuery:
				if of := q.ConstructedFor(); of != nil && of.Name() == typ.Name() {
					if err := beyond(q.Name(), q); err != nil {
						return err
					}
					continue
				}
			}
			return refuse(q.Name())
		}
		return nil
	}
	if op.IsMutation() {
		for _, m := range op.Mutations() {
			of := m.MutatedType()
			if of != nil && of.Name() == typ.Name() &&
				(m.Name() == typ.MutationFor("restore") || m.Name() == typ.MutationFor("delete")) {
				// the answer of a mutation holds the tenant record a level down
				if err := beyond(m.Name(), m); err != nil {
					return err
				}
				continue
			}
			return refuse(m.Name())
		}
		return nil
	}
	// a subscription would go on reading what the partition holds
	return refuse("a subscription")
}

// beyondTenantRecord returns the first selection under f that reads more than the tenant
// record's own values, or "" if there is none. Under a query of the tenant type every
// selection has to be a value: one with selections of its own leads to another record,
// and one resolved by @custom or @lambda is answered by a service that reads what it
// likes. Under the answer of a mutation, the one field of the tenant type is the record
// itself, and is held to the same.
func beyondTenantRecord(f schema.Field, typ schema.Type, inRecord bool) string {
	for _, sel := range f.SelectionSet() {
		if sel.IsCustomHTTP() || sel.HasLambdaDirective() {
			return sel.Name()
		}
		if len(sel.SelectionSet()) == 0 {
			continue
		}
		if _, isMutation := f.(schema.Mutation); isMutation && !inRecord && sel.Type().Name() == typ.Name() {
			if at := beyondTenantRecord(sel, typ, true); at != "" {
				return sel.Name() + "." + at
			}
			continue
		}
		return sel.Name()
	}
	return ""
}

// tenantOfPartition returns the tenant type if m is a mutation of the tenant's record
// made inside a partition, where that record's Trash is the partition's.
func tenantOfPartition(ctx context.Context, m schema.Mutation) (schema.Type, string, uint64) {
	typ := m.MutatedType()
	if typ == nil || !typ.IsTenant() {
		return nil, "", 0
	}
	cfg := typ.SoftDelete()
	if cfg == nil || cfg.FlagPred == "" {
		return nil, "", 0
	}
	ns, err := x.ExtractNamespace(ctx)
	if err != nil || !x.IsPartitionNamespace(ns) {
		return nil, "", 0
	}
	return typ, cfg.FlagPred, ns
}

// isTenantTrashVerb says whether m is a mutation of the tenant type, in a partition,
// that can close or open it: trash{T} and restore{T}, and any other add or update of the
// record, since the flag is a field of it and an update that sets it closes the
// partition just the same.
func isTenantTrashVerb(ctx context.Context, m schema.Mutation) bool {
	typ, _, _ := tenantOfPartition(ctx, m)
	return typ != nil && (m.MutationType() == schema.UpdateMutation || m.MutationType() == schema.AddMutation)
}

// isTenantRemoval says whether m is delete{T} of the tenant type, in a partition.
func isTenantRemoval(ctx context.Context, m schema.Mutation) bool {
	typ, _, _ := tenantOfPartition(ctx, m)
	return typ != nil && m.MutationType() == schema.DeleteMutation
}

// tenantTrashResolver resolves a mutation of the tenant record as any other type's, and
// then brings the registry's record of the partition in step with the tenant record:
// closed since now, or not closed. The record in the partition is what the door reads;
// the registry is how a job finds the partitions in the Trash.
//
// The registry is read first and written only where it differs from the record, and
// only then is what the alphas remember of the partition dropped. So a mutation that
// changed nothing (one a caller may not make, or one made twice) costs two reads and
// disturbs nobody, and a mutation whose registry write failed is put right by making it
// again, whatever it answers the second time.
//
// Once the removal of the partition has been asked for, none of them is made: the
// request cannot be taken back, and a record restored then would be open in a partition
// that is about to be dropped.
type tenantTrashResolver struct {
	inner MutationResolver
	ex    DgraphExecutor
}

func (r *tenantTrashResolver) Resolve(ctx context.Context, m schema.Mutation) (*Resolved, bool) {
	typ, flagPred, ns := tenantOfPartition(ctx, m)
	if typ == nil {
		return r.inner.Resolve(ctx, m)
	}
	entry, found, err := edgraph.NamespaceEntryOf(ctx, ns)
	if err != nil {
		return EmptyResult(m, errors.Wrapf(err, "%s could not read the registry of partitions", m.Name())), false
	}
	if found && entry.Removal != nil {
		return EmptyResult(m, errors.Errorf("%s is refused: the removal of this %s has been asked for, and "+
			"cannot be taken back", m.Name(), typ.Name())), false
	}
	resolved, ok := r.inner.Resolve(ctx, m)
	if m.IsDryRun() {
		return resolved, ok
	}
	uids, err := flaggedTenants(ctx, r.ex, typ, flagPred)
	if err == nil && found && (len(uids) > 0) != (entry.Closed != nil) {
		var at *time.Time
		if len(uids) > 0 {
			now := time.Now().UTC()
			at = &now
		}
		err = edgraph.SetNamespaceClosed(ctx, ns, at)
		// what the alphas remember of the partition is dropped: the next request asks again
		x.ForgetTenantEverywhere(ns)
	}
	if err != nil {
		glog.Errorf("partition %d: the registry was not brought in step after %s: %v", ns, m.Name(), err)
		if resolved == nil {
			resolved = EmptyResult(m, nil)
		}
		resolved.Err = schema.AppendGQLErrs(resolved.Err, errors.Wrapf(err,
			"%s was done, but the registry of partitions was not updated: call it again", m.Name()))
		return resolved, false
	}
	return resolved, ok
}

// tenantRemovalResolver resolves delete{T} of the tenant type in a partition. It finds
// the record the caller's delete would remove, held to the type's delete rule exactly
// as that delete is; refuses a record that is not in the Trash; and then, in place of
// removing it and all it holds, records that the removal of the partition was asked for.
type tenantRemovalResolver struct {
	ex DgraphExecutor
}

func (r *tenantRemovalResolver) Resolve(ctx context.Context, m schema.Mutation) (*Resolved, bool) {
	typ, flagPred, ns := tenantOfPartition(ctx, m)
	if typ == nil {
		return EmptyResult(m, errors.Errorf("(internal error) %s is not the removal of a tenant", m.Name())), false
	}
	if sliceArg(m) > 0 {
		return EmptyResult(m, errors.Errorf("%s takes no %s: it removes nothing itself, and the partition is "+
			"dropped whole", m.Name(), schema.SoftSliceArg)), false
	}
	claims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return EmptyResult(m, err), false
	}
	// Rewriting a filter takes the ids out of it; it is put back as it was, for
	// whatever reads the mutation after this.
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
		selector:      deleteAuthSelector,
		parentVarName: typ.Name() + "Root",
		mutVarCache:   &cache,
		forceForward:  true,
		grants:        mutationGrants(ctx, claims.AuthVariables, typ, deleteAuthSelector, true),
	}
	q := strings.TrimSpace(dgraph.AsString(
		RewriteUpsertQueryFromMutation(m, authRw, MutationQueryVar, m.Name(), "")))
	q = strings.TrimSuffix(q, "}")
	q += fmt.Sprintf("  found(func: uid(%s)) {\n    uid\n  }\n  live(func: uid(%s)) @filter(NOT eq(%s, true)) {\n    uid\n  }\n}",
		MutationQueryVar, MutationQueryVar, flagPred)

	resp, err := r.ex.Execute(ctx, &dgoapi.Request{Query: q, ReadOnly: true}, nil)
	if err != nil {
		return EmptyResult(m, errors.Wrapf(err, "%s could not read the %s", m.Name(), typ.Name())), false
	}
	var result map[string]interface{}
	if len(resp.GetJson()) > 0 {
		if err := json.Unmarshal(resp.GetJson(), &result); err != nil {
			return EmptyResult(m, err), false
		}
	}
	answer := func(n int, msg string) *Resolved {
		return DataResult(m, map[string]interface{}{m.Name(): map[string]interface{}{
			schema.NumUid: json.Number(strconv.Itoa(n)),
			schema.Msg:    msg,
		}}, nil)
	}
	if len(blockUIDs(result, "found")) == 0 {
		// no such record, or none this caller may delete: as any delete answers
		return answer(0, "No nodes were deleted"), true
	}
	if live := blockUIDs(result, "live"); len(live) > 0 {
		return EmptyResult(m, errors.Errorf("%s %s is not in the Trash, and can only be deleted for good from there: call %s first",
			typ.Name(), live[0], typ.MutationFor("trash"))), false
	}
	if m.IsDryRun() {
		// what the call would do, and nothing written: the request cannot be taken back
		return answer(1, fmt.Sprintf("Dry run: the removal of the %s would be requested, and it would be closed "+
			"for good", typ.Name())), true
	}
	at, err := edgraph.RequestNamespaceRemoval(ctx, ns, time.Now())
	x.ForgetTenantEverywhere(ns)
	if err != nil {
		return EmptyResult(m, errors.Wrapf(err, "%s could not record the request", m.Name())), false
	}
	return answer(1, fmt.Sprintf("Removal requested at %s: the %s is closed and will be removed",
		at.UTC().Format(time.RFC3339), typ.Name())), true
}

// tenantResolver resolves a mutation of the tenant type. In a partition, its trash and
// restore close and open the partition and its delete asks for the partition's removal;
// anywhere else, and for any other mutation, it is the type's own resolver.
type tenantResolver struct {
	inner MutationResolver
	ex    DgraphExecutor
}

// withTenantTrash wraps the resolver of a mutation of the tenant type.
func withTenantTrash(m schema.Mutation, inner MutationResolver, ex DgraphExecutor) MutationResolver {
	if typ := m.MutatedType(); typ == nil || !typ.IsTenant() || typ.SoftDelete() == nil {
		return inner
	}
	return &tenantResolver{inner: inner, ex: ex}
}

func (r *tenantResolver) Resolve(ctx context.Context, m schema.Mutation) (*Resolved, bool) {
	switch {
	case isTenantRemoval(ctx, m):
		return (&tenantRemovalResolver{ex: r.ex}).Resolve(ctx, m)
	case isTenantTrashVerb(ctx, m):
		return (&tenantTrashResolver{inner: r.inner, ex: r.ex}).Resolve(ctx, m)
	}
	return r.inner.Resolve(ctx, m)
}
