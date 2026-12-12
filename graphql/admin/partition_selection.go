/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package admin

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/dgraph/v25/edgraph"
	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/pkg/errors"
)

// A tenant named by the request, and a tenant named by its ID.
//
// A token names the tenant a request acts in with its claim (partition_resolver.go).
// Two more ways are taken here, and both end in the same lookup and the same door:
//
//   - The operation may name the tenant itself, with the directive the schema declares
//     for it (@tenant(directive: "...")). It stands where the token names none (the
//     claim is absent, or one of the schema's discovery values: a token that leaves the
//     choice open). Where the token names a tenant, the operation must name the same
//     one: which tenants a token may be used for is its issuer's to say, and a request
//     cannot widen it.
//   - Either may name the tenant by the ID of its record instead of by its name. A
//     value written as an ID (0x...) is looked up as one first, and as a name if no
//     tenant has that ID.
//
// Whichever way it was named, the rules read the claim as the tenant's name, so the
// request is given the name there (authorization.WithSettledClaim), and a caller is let
// in only if they hold something in the tenant, as before.

// tenantIDOf reads v as the ID of a record: 0x and hex digits.
func tenantIDOf(v string) (uint64, bool) {
	if len(v) < 3 || !(strings.HasPrefix(v, "0x") || strings.HasPrefix(v, "0X")) {
		return 0, false
	}
	id, err := strconv.ParseUint(v[2:], 16, 64)
	return id, err == nil && id != 0
}

// tenantIndex holds, for each partition looked at, the ID of its tenant's record and
// the name the partition is registered under. A partition is read once: the record of
// its tenant does not change its ID. It is filled the first time a tenant is named by
// ID, and again for partitions made since.
var tenantIndex struct {
	mu      sync.Mutex
	byID    map[uint64]string
	ofNs    map[uint64][]uint64
	checked time.Time
}

// forgetTenantIDs drops what is kept of a partition that was removed or renamed.
func forgetTenantIDs(ns uint64) {
	tenantIndex.mu.Lock()
	defer tenantIndex.mu.Unlock()
	for _, id := range tenantIndex.ofNs[ns] {
		delete(tenantIndex.byID, id)
	}
	delete(tenantIndex.ofNs, ns)
	tenantIndex.checked = time.Time{}
}

// nameOfTenantID returns the name of the tenant whose record has the ID. Partitions
// not yet read are read first, no more often than a missed name is looked up again.
func (t *jwtTenantResolver) nameOfTenantID(id uint64, now time.Time) (string, bool, error) {
	tenantIndex.mu.Lock()
	defer tenantIndex.mu.Unlock()
	if name, ok := tenantIndex.byID[id]; ok {
		return name, true, nil
	}
	if now.Sub(tenantIndex.checked) < dirMissTTL {
		return "", false, nil
	}
	typ := t.tenantDgraphType()
	if typ == "" {
		return "", false, nil
	}
	entries, err := edgraph.RegisteredNamespaces(context.Background())
	if err != nil {
		return "", false, err
	}
	if tenantIndex.byID == nil {
		tenantIndex.byID, tenantIndex.ofNs = make(map[uint64]string), make(map[uint64][]uint64)
	}
	for _, e := range entries {
		if e.Name == "" || e.Removal != nil {
			continue
		}
		if _, read := tenantIndex.ofNs[e.Id]; read {
			continue
		}
		ids, err := edgraph.TenantRecordIDs(context.Background(), e.Id, typ)
		if err != nil {
			return "", false, errors.Wrapf(err, "while reading the tenant of namespace %d", e.Id)
		}
		if len(ids) != 1 {
			// a partition with no tenant record yet (it is being made), or with more
			// than one: it is asked again the next time
			continue
		}
		tenantIndex.ofNs[e.Id] = ids
		tenantIndex.byID[ids[0]] = e.Name
	}
	tenantIndex.checked = now
	name, ok := tenantIndex.byID[id]
	return name, ok, nil
}

// tenantDgraphType returns the Dgraph type of the schema's tenant type, or "".
func (t *jwtTenantResolver) tenantDgraphType() string {
	if adminServerVar == nil {
		return ""
	}
	gh, ok := adminServerVar.gqlServer.(*graphqlHandler)
	if !ok {
		return ""
	}
	gh.resolverMux.RLock()
	r := gh.resolver[x.RootNamespace]
	gh.resolverMux.RUnlock()
	if r == nil || r.Schema() == nil || r.Schema().TenantType() == nil {
		return ""
	}
	return r.Schema().TenantType().DgraphName()
}

// tenantNamed returns the name a tenant is registered under, given the name or the ID
// of its record as a caller wrote it.
func (t *jwtTenantResolver) tenantNamed(written string, now time.Time) (string, error) {
	if id, ok := tenantIDOf(written); ok {
		name, found, err := t.nameOfTenantID(id, now)
		if err != nil {
			return "", err
		}
		if found {
			return name, nil
		}
	}
	return written, nil
}

// errOtherTenant is told to a request whose operation names a tenant other than the
// one its token is for.
func errOtherTenant(operation, token string) error {
	return errors.Errorf("the operation names %q, and the token it came with is for %q: "+
		"a request acts in the workspace its token names", operation, token)
}
