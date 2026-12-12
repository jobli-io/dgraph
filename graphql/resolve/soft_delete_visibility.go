/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
)

// withIncludeFlagged works out, once for a request, whether it sees the records a soft
// delete has flagged, and says so to the rules (schema/soft_delete_visibility.go):
//
//  1. the operation's @includeDeleted decides, when it is written;
//  2. else a claim the schema names for it (@softDelete(includeClaim: ...)), true in
//     the caller's token;
//  3. else the flagged records are left out.
//
// Where the operation's directive decides, the claim is given its word too, so that a rule
// that reads the claim itself follows it. A schema that flags nothing is left alone.
func withIncludeFlagged(ctx context.Context, sch schema.Schema, op schema.Operation) context.Context {
	claims, hides := sch.SoftDeleteIncludeClaims()
	if !hides {
		return ctx
	}
	include, said := op.IncludeDeleted()
	if !said && len(claims) > 0 {
		// a token that does not verify fails the request where its rules are read; here
		// it only means no claim asks for the flagged records
		if cc, err := sch.Meta().AuthMeta().ExtractCustomClaims(ctx); err == nil && cc != nil {
			for _, c := range claims {
				include = include || claimIsTrue(cc.AuthVariables[c])
			}
		}
	}
	if said {
		// A rule that reads the claim itself (one written for a type that keeps its own
		// flag) is given the directive's word in its place: the directive decides.
		for _, c := range claims {
			ctx = authorization.WithSettledClaim(ctx, c, include)
		}
	}
	if !include {
		return ctx
	}
	return authorization.WithDerivedVariables(ctx, map[string]interface{}{schema.IncludeFlaggedVar: true})
}

// claimIsTrue takes a claim as gateways write it: the Boolean, or the word.
func claimIsTrue(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true"
	}
	return false
}
