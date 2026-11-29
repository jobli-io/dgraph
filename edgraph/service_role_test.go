/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dgraph-io/dgraph/v25/worker"
	"github.com/dgraph-io/dgraph/v25/x"
)

// TestServiceRole pins what a member of the services' group holds: the making of a
// namespace and the data, and nothing an administrator holds beside them.
func TestServiceRole(t *testing.T) {
	prevEnabled, prevSecret, prevGroup := x.WorkerConfig.AclEnabled, worker.Config.AclSecretKey, x.ServiceGroup()
	t.Cleanup(func() {
		x.WorkerConfig.AclEnabled, worker.Config.AclSecretKey = prevEnabled, prevSecret
		x.SetServiceGroup(prevGroup)
	})
	x.WorkerConfig.AclEnabled = true
	worker.Config.AclSecretKey = x.Sensitive("6ABBAA2014CFF00289D20D20DA296F67")
	x.SetServiceGroup("services")

	as := func(ns uint64, user string, groups ...string) context.Context {
		token := generateJWT(ns, user, groups, time.Now().Add(30*time.Minute).Unix())
		return x.WithResolvedIdentity(metadata.NewIncomingContext(
			context.Background(), metadata.Pairs("accessJwt", token)))
	}
	service := as(0, "svc", "services")

	t.Run("a service may make a namespace", func(t *testing.T) {
		require.NoError(t, predicateACL{}.AuthorizeCapability(service, CapCreateTenant))
	})
	t.Run("and so may a root guardian", func(t *testing.T) {
		require.NoError(t, predicateACL{}.AuthorizeCapability(as(0, "groot", "guardians"), CapCreateTenant))
	})
	t.Run("a service holds no other capability", func(t *testing.T) {
		for _, c := range []Capability{CapClusterAdmin, CapTenantAdmin, CapAssumeTenant, CapLeaseUIDs} {
			err := predicateACL{}.AuthorizeCapability(service, c)
			require.Errorf(t, err, "%s", c)
			require.Equalf(t, codes.PermissionDenied, status.Code(err), "%s", c)
		}
	})
	t.Run("a group of the same name in another namespace is no service", func(t *testing.T) {
		other := as(7, "svc", "services")
		require.False(t, serviceCaller(other))
		require.Error(t, predicateACL{}.AuthorizeCapability(other, CapCreateTenant))
	})
	t.Run("a root user in another group is no service", func(t *testing.T) {
		carol := as(0, "carol", "readers")
		require.False(t, serviceCaller(carol))
		require.Error(t, predicateACL{}.AuthorizeCapability(carol, CapCreateTenant))
	})
	t.Run("nobody is a service where no group is named", func(t *testing.T) {
		x.SetServiceGroup("")
		defer x.SetServiceGroup("services")
		require.False(t, serviceCaller(service))
		require.Error(t, predicateACL{}.AuthorizeCapability(service, CapCreateTenant))
	})
	t.Run("a service touches data and a record's type, not the engine's own records", func(t *testing.T) {
		for _, pred := range []string{"Candidate.name", "name", "dgraph.type", "Dgraph.Type"} {
			require.Truef(t, serviceMayTouch(pred), "%s", pred)
		}
		for _, pred := range []string{"dgraph.xid", "dgraph.password", "dgraph.user.group", "dgraph.acl.rule",
			"dgraph.graphql.schema", "dgraph.namespace.name", "DGRAPH.XID", "dgraph.drop.op"} {
			require.Falsef(t, serviceMayTouch(pred), "%s", pred)
		}
		kept := keptFromService([]string{"Candidate.name", "dgraph.type", "dgraph.xid", "dgraph.graphql.schema"})
		require.Len(t, kept, 2)
		require.Contains(t, kept, "dgraph.xid")
		require.Contains(t, kept, "dgraph.graphql.schema")
	})
}
