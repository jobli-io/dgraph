/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"fmt"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/pkg/errors"
)

// mutationLimit is the deployment's limit on how much one mutation may take: the most
// records an update, a delete, or a generated trash{X} or restore{X} may name with its
// filter, the most an add may be given, and the largest slice (`first`) of a soft delete
// unit. Zero is no limit.
//
// A filter names as many records as match it, and one call is one transaction: without
// a limit, a caller who may write a type may write all of it at once, and every reader
// waits while that commits. Past the limit nothing is written and the caller is told to
// send it in parts.
//
// Like the page sizes, it is the same for every caller that comes through the gateway,
// and does not apply to a request one of the deployment's own services makes under its
// own identity: those are jobs that act on everything, and pace themselves.
var mutationLimit struct {
	records int64
}

// SetMutationLimit sets the limit (see mutationLimit).
func SetMutationLimit(records int) {
	mutationLimit.records = int64(records)
}

// recordLimit returns the most records a mutation made with ctx may take, 0 for no limit.
func recordLimit(ctx context.Context) int {
	if mutationLimit.records <= 0 || madeByAService(ctx) {
		return 0
	}
	return int(mutationLimit.records)
}

// limitRecords makes every mutation of an upsert conditional on the records it names
// (the variable x) being no more than the limit. Past it the upsert writes nothing, and
// checkRecordLimit, reading the same answer, tells the caller.
func limitRecords(ctx context.Context, queries []*dql.GraphQuery, mutations []*dgoapi.Mutation) {
	limit := recordLimit(ctx)
	if limit == 0 || !definesVar(queries, MutationQueryVar) {
		return
	}
	for _, m := range mutations {
		m.Cond = andCond(m.Cond, fmt.Sprintf("le(len(%s), %d)", MutationQueryVar, limit))
	}
}

// checkRecordLimit reads, from the answer of a mutation's upsert, how many records it
// named, and refuses it past the limit. The upsert wrote nothing in that case.
func checkRecordLimit(ctx context.Context, m schema.Mutation, result map[string]interface{}) error {
	limit := recordLimit(ctx)
	if limit == 0 {
		return nil
	}
	switch m.MutationType() {
	case schema.UpdateMutation, schema.DeleteMutation:
	default:
		return nil
	}
	if named := len(blockUIDs(result, m.Name())); named > limit {
		return tooManyRecords(m.Name(), named, limit)
	}
	return nil
}

// checkAddLimit refuses an add that is given more records than the limit.
func checkAddLimit(ctx context.Context, m schema.Mutation) error {
	limit := recordLimit(ctx)
	if limit == 0 || m.MutationType() != schema.AddMutation {
		return nil
	}
	if given, _ := m.ArgValue(schema.InputArgName).([]interface{}); len(given) > limit {
		return tooManyRecords(m.Name(), len(given), limit)
	}
	return nil
}

func tooManyRecords(name string, named, limit int) error {
	return errors.Errorf("%s names %d records, and one call takes at most %d: narrow the filter, or send it in parts",
		name, named, limit)
}

// sliceLimit holds a slice size to the limit: an error past it.
func sliceLimit(ctx context.Context, name string, first int) error {
	if limit := recordLimit(ctx); limit > 0 && first > limit {
		return errors.Errorf("%s: %s is at most %d", name, schema.SoftSliceArg, limit)
	}
	return nil
}

// batchWithin cuts the size of a batch the engine itself sends, for a slice, to the limit.
func batchWithin(ctx context.Context, size int) int {
	if limit := recordLimit(ctx); limit > 0 && size > limit {
		return limit
	}
	return size
}
