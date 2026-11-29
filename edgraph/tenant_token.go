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
//   - In a partition: reads and writes are allowed. It is the caller's tenant.
//   - In the root namespace: only what the GraphQL layer asks on the caller's behalf,
//     where the rules of the shared types apply. Hand-written DQL there is refused: the
//     root namespace holds every tenant's shared records and the registry, and DQL has
//     no rules.
//   - No capability: altering the schema, making or deleting a namespace, exports and
//     the rest of the admin API stay with ACL's guardians (AuthorizeCapability asks ACL,
//     which does not know this caller).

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
	if ns != x.RootNamespace {
		return nil
	}
	if qc.fromGraphQL {
		return nil
	}
	return status.Error(codes.PermissionDenied,
		"a tenant's token cannot run DQL in the root namespace: name the tenant, or use GraphQL")
}
