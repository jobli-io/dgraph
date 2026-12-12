/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package x

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/pkg/errors"
	"google.golang.org/grpc/metadata"
)

// Partition namespaces (SPIKE).
//
// A stock namespace owns a full copy of the schema and one tablet per predicate
// in Zero, so Zero's membership state grows with namespaces x predicates. A
// partition namespace owns only data: its keys still carry its namespace, but
// its schema, types and tablets are those of the root namespace, which acts as
// the template. Zero therefore holds one tablet set regardless of how many
// partitions exist.
//
// In this spike every non-root namespace is a partition when the feature flag is
// on. Where the list of partitions should live is an open design question.

// PartitionNsHeader is the HTTP header (and gRPC metadata key) the spike tenant
// resolver reads the partition namespace from. It is client-controlled, so the
// resolver is for local proof points only: the real resolver must derive the
// namespace from a verified credential.
const PartitionNsHeader = "x-dgraph-partition-ns"

var partitionNamespaces atomic.Bool

// rootNsPrefix is the namespaced-attribute prefix of the root namespace.
const rootNsPrefix = "0" + NsSeparator

// SetPartitionNamespaces turns partition namespaces on or off. Call it during
// command setup, before any listener starts serving.
func SetPartitionNamespaces(on bool) {
	partitionNamespaces.Store(on)
}

// PartitionNamespacesEnabled reports whether partition namespaces are on.
func PartitionNamespacesEnabled() bool {
	return partitionNamespaces.Load()
}

type discoveryKey struct{}

// AttachDiscovery marks a request as in discovery: it carries a verified token, and
// the token names no tenant. The request is in the root namespace; a query of a
// tenant's records has no one namespace to read, and is run in the tenants the
// caller is found in (graphql/resolve/partition_discovery.go).
func AttachDiscovery(ctx context.Context, on bool) context.Context {
	return context.WithValue(ctx, discoveryKey{}, on)
}

// InDiscovery reports whether the request is in discovery.
func InDiscovery(ctx context.Context) bool {
	on, _ := ctx.Value(discoveryKey{}).(bool)
	return on
}

type tenantSelectionKey struct{}

// WithTenantSelection records the tenant a request names itself (the directive of its
// operation), for the resolver to take in place of a token that names none. It is what
// the caller wrote and nothing more: the resolver decides whether it stands.
func WithTenantSelection(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, tenantSelectionKey{}, tenant)
}

// TenantSelection returns the tenant the request names itself, or "".
func TenantSelection(ctx context.Context) string {
	s, _ := ctx.Value(tenantSelectionKey{}).(string)
	return s
}

type tenantInTrashKey struct{}

// AttachTenantInTrash marks a request as let into a partition whose tenant record is
// in the Trash. The caller is one who may take it out again; what such a request may
// do is the tenant record's own business and nothing else
// (graphql/resolve/partition_trash.go).
func AttachTenantInTrash(ctx context.Context, on bool) context.Context {
	if !on {
		return ctx
	}
	return context.WithValue(ctx, tenantInTrashKey{}, true)
}

// TenantInTrash reports whether the request is in a partition whose tenant record is
// in the Trash.
func TenantInTrash(ctx context.Context) bool {
	on, _ := ctx.Value(tenantInTrashKey{}).(bool)
	return on
}

var partitionNewPredicates atomic.Bool

// SetPartitionNewPredicates says what happens when a mutation in a partition names a
// predicate the template does not have. A partition owns no schema, so it cannot
// define one of its own. With this off the mutation is refused. With it on the
// predicate is defined in the template, with the type the mutation implies, as a
// mutation defines a new predicate in a namespace of its own: every partition then
// has it, and Zero holds one more tablet however many partitions there are.
func SetPartitionNewPredicates(on bool) {
	partitionNewPredicates.Store(on)
}

// PartitionNewPredicates reports whether a mutation in a partition may introduce a
// predicate, which is then defined in the template.
func PartitionNewPredicates() bool {
	return partitionNewPredicates.Load()
}

var serviceGroup atomic.Value

// SetServiceGroup names the ACL group of the root namespace whose members are the
// deployment's own services. Empty, the default, means there is no such group and
// only a guardian of the root namespace can do what a service does.
//
// A service acts for the deployment in every tenant: it may state the claims a
// request is run under, read and write the tenants' data and the root's, and make a
// partition. It is not an administrator: the schema, dropping data, deleting a
// namespace, the ACL's own users and groups, backups and the cluster's settings stay
// with the guardians. Before this group existed a service had to be a guardian to
// do the first three, and so held all the rest as well.
func SetServiceGroup(name string) {
	serviceGroup.Store(strings.TrimSpace(name))
}

// ServiceGroup returns the name of the services' group, or "" where none is set.
func ServiceGroup() string {
	name, _ := serviceGroup.Load().(string)
	return name
}

// IsService reports whether groups, held by a user of namespace ns, make that user
// one of the deployment's services. Only a user of the root namespace can be one: a
// group of the same name in another namespace is that namespace's own business.
func IsService(ns uint64, groups []string) bool {
	name := ServiceGroup()
	if name == "" || ns != RootNamespace {
		return false
	}
	for _, g := range groups {
		if g == name {
			return true
		}
	}
	return false
}

// IsPartitionNamespace reports whether ns inherits its schema and tablets from
// the root namespace.
func IsPartitionNamespace(ns uint64) bool {
	return ns != RootNamespace && partitionNamespaces.Load()
}

// TemplateNamespace returns the namespace whose schema, types, tablets and
// GraphQL schema serve ns.
func TemplateNamespace(ns uint64) uint64 {
	if IsPartitionNamespace(ns) {
		return RootNamespace
	}
	return ns
}

// IsPartitionAttr reports whether the namespaced attr belongs to a partition.
func IsPartitionAttr(attr string) bool {
	if !partitionNamespaces.Load() || strings.HasPrefix(attr, rootNsPrefix) {
		return false
	}
	return strings.Contains(attr, NsSeparator)
}

// TemplateAttr maps a namespaced attribute (or type name) of a partition to the
// same attribute in the root namespace. It is the key under which schema state
// and tablets are looked up. Attributes of the root namespace, and all
// attributes when partitions are off, are returned unchanged.
//
// It must never be used to build a storage key: data keys keep their own
// namespace.
func TemplateAttr(attr string) string {
	if !partitionNamespaces.Load() {
		return attr
	}
	return RootAttr(attr)
}

// RootAttr maps a namespaced attribute to the same attribute in the root
// namespace, whether or not partition namespaces are on in this process. It is
// for code that learns from its input that namespaces are partitions, such as a
// restore reading a backup taken from a partitioned cluster.
func RootAttr(attr string) string {
	if strings.HasPrefix(attr, rootNsPrefix) {
		return attr
	}
	i := strings.Index(attr, NsSeparator)
	if i < 0 {
		return attr
	}
	return rootNsPrefix + attr[i+len(NsSeparator):]
}

// AttrInNamespaceOf returns attr re-homed into the namespace of like. Schema
// state is stored under the template's names, so anything read out of it and
// handed back to a caller working in a partition has to be re-homed, or the
// caller would go on to read the root namespace's data.
func AttrInNamespaceOf(like, attr string) string {
	i := strings.Index(like, NsSeparator)
	j := strings.Index(attr, NsSeparator)
	if i < 0 || j < 0 {
		return attr
	}
	return like[:i] + attr[j:]
}

// TenantCredentialAttacher copies whatever the installed tenant resolver needs
// from an HTTP request into the context metadata. Each resolver brings its own,
// so a header one resolver trusts is never even read under another.
type TenantCredentialAttacher func(ctx context.Context, r *http.Request) context.Context

var tenantCredentialAttacher atomic.Pointer[TenantCredentialAttacher]

// SetTenantCredentialAttacher installs the attacher that goes with the tenant
// resolver. Call it during command setup, before any listener starts serving.
func SetTenantCredentialAttacher(a TenantCredentialAttacher) {
	if a == nil {
		tenantCredentialAttacher.Store(nil)
		return
	}
	tenantCredentialAttacher.Store(&a)
}

// SPIKE: a tenant resolver remembers which namespace a name leads to. When a
// namespace is deleted, what it remembers of it is forgotten at once, so a namespace
// made under the same name afterwards is not mistaken for the one that is gone.
var tenantForgetter atomic.Pointer[func(ns uint64)]

// SetTenantForgetter installs what a tenant resolver does when a namespace is deleted.
func SetTenantForgetter(f func(ns uint64)) {
	if f == nil {
		tenantForgetter.Store(nil)
		return
	}
	tenantForgetter.Store(&f)
}

var tenantForgottenTeller func(ns uint64)

// SetTenantForgottenTeller installs how the cluster's other alphas are told to forget
// what they remember of a namespace.
func SetTenantForgottenTeller(f func(ns uint64)) {
	tenantForgottenTeller = f
}

// ForgetTenantEverywhere drops what this alpha's tenant resolver remembers of a
// namespace and tells the other alphas to do the same: who is let into it has changed.
func ForgetTenantEverywhere(ns uint64) {
	ForgetTenant(ns)
	if tenantForgottenTeller != nil {
		tenantForgottenTeller(ns)
	}
}

// ForgetTenant tells the tenant resolver, if there is one, that a namespace is gone.
// It reaches this alpha only: another alpha's resolver forgets when what it
// remembers runs out (partition-dir-ttl).
func ForgetTenant(ns uint64) {
	if f := tenantForgetter.Load(); f != nil {
		(*f)(ns)
	}
}

func attachTenantCredential(ctx context.Context, r *http.Request) context.Context {
	if a := tenantCredentialAttacher.Load(); a != nil {
		return (*a)(ctx, r)
	}
	return ctx
}

// AttachPartitionNs copies the partition header of an HTTP request into the
// context metadata, where PartitionHeaderResolver reads it.
func AttachPartitionNs(ctx context.Context, r *http.Request) context.Context {
	if !partitionNamespaces.Load() || r == nil {
		return ctx
	}
	v := r.Header.Get(PartitionNsHeader)
	if v == "" {
		return ctx
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		md = metadata.New(nil)
	} else {
		md = md.Copy()
	}
	md.Set(PartitionNsHeader, v)
	return metadata.NewIncomingContext(ctx, md)
}

// PartitionHeaderResolver is the spike TenantResolver: the request acts in the
// namespace named by PartitionNsHeader, or in the root namespace without one.
func PartitionHeaderResolver(ctx context.Context) (context.Context, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return AttachNamespace(ctx, RootNamespace), nil
	}
	v := md.Get(PartitionNsHeader)
	if len(v) == 0 {
		return AttachNamespace(ctx, RootNamespace), nil
	}
	ns, err := strconv.ParseUint(v[0], 10, 64)
	if err != nil {
		return ctx, errors.Wrapf(err, "invalid %s", PartitionNsHeader)
	}
	return AttachNamespace(ctx, ns), nil
}

// CommittedTxn is what one committed transaction wrote in a namespace, as the
// transaction layer (edgraph) saw it: by name, for whatever remembers answers that a
// write can change, and record by record, for the subscriptions. It is passed to the
// GraphQL layer through a hook because edgraph cannot import that package.
type CommittedTxn struct {
	Namespace uint64
	// StartTs is the transaction's, which names it.
	StartTs uint64
	// Preds are the predicates written; Types the dgraph.type values given or taken.
	Preds, Types []string
	// All: something was written that cannot be named (a whole record deleted).
	All bool
	// DQL: some of it was written other than by a GraphQL mutation.
	DQL bool

	// The records. New are the records the transaction made. Subjects are the records
	// that were there before and were written to, with the predicates written on each;
	// Objects the records an edge written points at, with the edge's predicate. The
	// predicates of a record are in no particular order.
	New               []uint64
	Subjects, Objects map[uint64][]string
	// Unnamed, when set, says the records could not all be named (too many of them,
	// or a whole record deleted): nothing can be concluded record by record.
	Unnamed string

	// What a GraphQL mutation said of itself (NoteTxnRoots): the records of the mutated
	// type it made or matched, the names of that type, and whether it was a delete.
	Roots     []uint64
	RootTypes []string
	Delete    bool
}

var committedTxnNoter func(*CommittedTxn)

// SetCommittedTxnNoter sets the function NoteCommittedTxn calls.
func SetCommittedTxnNoter(f func(*CommittedTxn)) { committedTxnNoter = f }

// NoteCommittedTxn reports what a committed transaction wrote.
func NoteCommittedTxn(t *CommittedTxn) {
	if f := committedTxnNoter; f != nil && t != nil {
		f(t)
	}
}

// CommittedWritesNoted reports whether anyone is listening.
func CommittedWritesNoted() bool { return committedTxnNoter != nil }

var txnRootsNoter func(startTs uint64, roots []string, types []string, isDelete bool)

// SetTxnRootsNoter sets the function NoteTxnRoots calls (the transaction layer's).
func SetTxnRootsNoter(f func(startTs uint64, roots []string, types []string, isDelete bool)) {
	txnRootsNoter = f
}

// NoteTxnRoots is how a GraphQL mutation tells the transaction it runs in, before it
// commits, which records are its roots and of what type: what the transaction layer
// cannot tell from the triples, and what lets a subscription that cannot hold such a
// record be left alone.
func NoteTxnRoots(startTs uint64, roots []string, types []string, isDelete bool) {
	if f := txnRootsNoter; f != nil && startTs != 0 {
		f(startTs, roots, types, isDelete)
	}
}
