/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dgraph-io/dgraph/v25/worker"
	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: what an end user's token may do where ACL is on.
//
// ACL authorizes its own users, predicate by predicate. An end user of the deployment
// is not one: the gateway vouches for them with a signed token (x.MethodTenantToken),
// the tenant resolver has put the request in the partition the token names, and the
// partition's door has let the caller in or the request would not be here. Inside,
// the schema's rules decide what they see. ACL has nothing to add for them, and without
// this it would turn every one of them away for want of an access token.
//
// What they are let do is GraphQL, and nothing else:
//
//   - GraphQL, in their partition or (naming no tenant) in the root namespace: allowed.
//     It is what the rules are written for.
//   - Hand-written DQL: refused, in the root namespace and in their own partition alike.
//     DQL has no rules. A member's token would read what the rules hide from that
//     member, and write what they do not let them write. Nothing of the deployment's
//     needs it: its gateway routes GraphQL only, and its own service, which does work
//     by DQL on a caller's behalf, is an ACL user and is authorized as one (it carries
//     the caller's token beside its own, which still decides the partition and still
//     has to pass the door).
//   - No capability: altering the schema, making or deleting a namespace, exports and
//     the rest of the admin API stay with ACL's guardians (AuthorizeCapability asks ACL,
//     which does not know this caller).
//
// So DQL is always the act of a named ACL identity, and the audit log has a name for it.

// tenantTokenCaller reports whether the request is an end user's, on a cluster where
// ACL would otherwise have to authorize it.
func tenantTokenCaller(ctx context.Context) bool {
	if worker.Config.AclSecretKey == nil {
		return false
	}
	p := x.PrincipalFrom(ctx)
	return p != nil && p.Method == x.MethodTenantToken
}

func authorizeTenantToken(ctx context.Context, qc *queryContext) error {
	ns, err := x.ExtractNamespace(ctx)
	if err != nil {
		return status.Error(codes.Unauthenticated, "the request was not attributed to a tenant: "+err.Error())
	}
	if qc.fromGraphQL {
		return nil
	}
	if ns == x.RootNamespace {
		return status.Error(codes.PermissionDenied,
			"a tenant's token cannot run DQL in the root namespace: name the tenant, or use GraphQL")
	}
	return status.Error(codes.PermissionDenied,
		"a tenant's token is taken for GraphQL only: DQL has no rules, and is for a service or an "+
			"operator under its own ACL identity")
}
