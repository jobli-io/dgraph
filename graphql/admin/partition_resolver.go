/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/pkg/errors"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/metadata"

	"github.com/dgraph-io/dgraph/v25/edgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/graphql/resolve"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

// Claim-based tenant resolver for partition namespaces (SPIKE).
//
// The namespace a request acts in is derived from a verified credential and
// nothing else: the JWT the root namespace's GraphQL schema already declares in
// its `# Dgraph.Authorization` line. The token's workspace claim is looked up in
// the engine's registry of namespaces (edgraph/namespace_registry.go), which
// holds the name each partition was made under.
//
//	no token                      root namespace (the control plane)
//	token fails verification      rejected
//	claim absent, "" or "*"       root namespace (discovery mode)
//	claim names a known workspace that workspace's partition
//	claim names anything else     rejected, never the root namespace
//
// A request therefore reaches a partition only by presenting a token that
// verifies and names it. The root namespace holds no tenant data, so what an
// unauthenticated caller can reach there is a question for the control plane's
// own access rules, not for this resolver.
const (
	// tenantJwtMdKey carries the request's auth JWT from the HTTP edge to the
	// resolver. It is a credential, not a claim: whatever arrives under it is
	// verified before it is believed, so it does not matter that a gRPC client
	// can set it directly.
	tenantJwtMdKey = "partition-tenant-jwt"

	// A workspace that is not in the directory is re-checked after this long, so
	// one created a moment ago becomes reachable quickly.
	dirMissTTL = 2 * time.Second
	// maxCached bounds both caches; they are dropped whole when they fill up.
	maxCached = 50000
)

type dirEntry struct {
	ns    uint64
	found bool
	until time.Time
}

type tokenEntry struct {
	ns    uint64
	until time.Time
	// refused: the caller holds nothing in the partition its token names.
	refused bool
	// discovery: the token names no tenant.
	discovery bool
	// doorEpoch: where the door was asked, the partition's count of writes to what the
	// rules read (resolve.GrantsEpoch) when it answered. The answer stands for that
	// count only: a person just added is let in on their next request, and one just
	// removed is turned away on theirs, without waiting for the answer to run out.
	doorEpoch uint64
	// doorReads are the names the door's questions read, and doorCoarse a door that
	// could not say: the answer stands until one of them (or, coarse, anything) is written.
	doorReads  []string
	doorCoarse bool
	doorAsked  bool
}

// door is the membership check made before a request enters a partition.
var door struct {
	on  bool
	ttl time.Duration
	// asked counts the times a partition was asked about a caller, and refused
	// the times the answer was no.
	asked, refused atomic.Uint64
	// asking makes the requests that arrive with the same token while it is
	// being asked about wait for that one answer instead of each asking.
	asking singleflight.Group
}

// EnablePartitionDoor makes the resolver refuse a request for a partition from a
// caller who holds nothing in it. The answer about a token is believed for ttl,
// so a caller whose last grant is revoked keeps getting in for up to that long.
//
// The resolver runs more than once for one request (at the HTTP edge, in the
// GraphQL handler and in the resolver), so an answer has to be kept at least long
// enough to cover a request: a ttl under a second is taken as a second.
func EnablePartitionDoor(ttl time.Duration) {
	if ttl < time.Second {
		glog.Warningf("SPIKE: partition-door-ttl %s is under a second; using 1s", ttl)
		ttl = time.Second
	}
	door.on, door.ttl = true, ttl
}

// PartitionDoorStats returns how often a partition was asked about a caller and
// how often it said no.
func PartitionDoorStats() (asked, refused uint64) {
	return door.asked.Load(), door.refused.Load()
}

func refusal(ws string) error {
	return errors.Errorf("the caller holds nothing in workspace %q", ws)
}

// holdsAnything asks the partition whether its rules show the caller any record
// that can hold a grant. Each question is a GraphQL query resolved in the
// partition with the caller's own token, on a context the resolver does not
// attribute again. They are asked in turn and the first record found settles it.
// doorAnswer is what a partition said about a caller, and what the questions read to
// say it: the answer stands until one of those is written.
type doorAnswer struct {
	in     bool
	reads  []string
	coarse bool
}

func holdsAnything(ns uint64, headerName, token string, who *x.Principal) (doorAnswer, error) {
	ctx, reading := resolve.WithReadsCollector(x.WithPrincipal(x.AttachTrustedTenant(context.Background(), ns), who))
	in, err := holdsAnythingUnder(ctx, ns, headerName, token)
	reads, coarse := reading.Read()
	return doorAnswer{in: in, reads: reads, coarse: coarse}, err
}

func holdsAnythingUnder(ctx context.Context, ns uint64, headerName, token string) (bool, error) {
	gh, ok := adminServerVar.gqlServer.(*graphqlHandler)
	if !ok {
		return false, errors.New("no GraphQL server to ask")
	}
	schemaNs := x.TemplateNamespace(ns)
	if err := adminServerVar.lazyLoadSchema(schemaNs); err != nil {
		return false, err
	}
	gh.resolverMux.RLock()
	r := gh.resolver[schemaNs]
	gh.resolverMux.RUnlock()
	if r == nil || r.Schema() == nil {
		return false, errors.New("the GraphQL schema is not loaded, so its rules cannot be asked")
	}
	questions := resolve.DoorQuestions(r.Schema())
	if len(questions) == 0 {
		return false, errors.New("the schema marks no @tenant or @grants type to ask about")
	}
	header := http.Header{}
	header.Set(headerName, token)
	door.asked.Add(1)
	start := time.Now()
	for i, q := range questions {
		// The question is asked as the caller: their token is on it, and so is who they
		// are, or a cluster that takes no request without an identity would refuse it.
		resp := r.Resolve(ctx, &schema.Request{Query: q, Header: header})
		if len(resp.Errors) > 0 {
			return false, resp.Errors
		}
		var out map[string][]json.RawMessage
		if err := json.Unmarshal(resp.Data.Bytes(), &out); err != nil {
			return false, err
		}
		if len(out[resolve.DoorField]) > 0 {
			glog.V(2).Infof("partition door: namespace %d let the caller in on question %d of %d, in %s",
				ns, i+1, len(questions), time.Since(start))
			return true, nil
		}
	}
	glog.V(2).Infof("partition door: namespace %d refused the caller after %d questions, in %s",
		ns, len(questions), time.Since(start))
	return false, nil
}

type jwtTenantResolver struct {
	claim  string
	dirTTL time.Duration

	mu     sync.RWMutex
	dir    map[string]dirEntry
	tokens map[string]tokenEntry
}

// InstallJWTTenantResolver makes the workspace claim of the root schema's auth
// JWT the only way to select a partition namespace. Call it during command
// setup, before any listener starts serving.
func InstallJWTTenantResolver(claim string, dirTTL time.Duration) {
	t := &jwtTenantResolver{
		claim:  claim,
		dirTTL: dirTTL,
		dir:    make(map[string]dirEntry),
		tokens: make(map[string]tokenEntry),
	}
	x.SetTenantCredentialAttacher(t.attach)
	x.SetTenantResolver(t.resolve)
	x.SetTenantForgetter(t.forget)
	// The same token is the end user's identity: see tenantTokenAuthenticator.
	x.SetAuthenticator(tenantTokenAuthenticator{inner: edgraph.PresharedAuthenticator()})
}

// tenantTokenAuthenticator adds the deployment's own token to the ways a caller is
// identified. An operator or a service is an ACL user (or presents the --security
// token) and is identified as before. An end user presents the auth JWT the root
// schema declares, which the gateway signed: that is who vouches for them, and it
// makes them an identified caller, of the method x.MethodTenantToken.
//
// With it a cluster can refuse every request that carries no credential
// (--security "anonymous=none") and keep its end users, who are not ACL users.
//
// An ACL identity wins when a request carries both: it is the more specific one, and
// it is Dgraph's own.
type tenantTokenAuthenticator struct {
	inner x.Authenticator
}

func (a tenantTokenAuthenticator) Name() string { return a.inner.Name() + "+tenant-token" }

// tenantPrincipal is the identity a verified auth token gives its bearer.
func tenantPrincipal(claims *authorization.CustomClaims) *x.Principal {
	subject := claims.Subject
	if subject == "" {
		subject, _ = claims.AuthVariables["sub"].(string)
	}
	issuer := claims.Issuer
	if issuer == "" {
		issuer = "tenant-token"
	}
	return &x.Principal{
		Issuer:  issuer,
		Subject: subject,
		Claims:  claims.AuthVariables,
		Method:  x.MethodTenantToken,
	}
}

func (a tenantTokenAuthenticator) Authenticate(ctx context.Context) (*x.Principal, error) {
	p, err := a.inner.Authenticate(ctx)
	if p != nil {
		return p, nil
	}
	token, terr := presentedToken(ctx)
	if terr != nil {
		return nil, terr
	}
	if token == "" {
		return nil, err
	}
	meta := rootAuthMeta()
	if meta == nil {
		return nil, errors.New("cannot verify the auth token: the root namespace's GraphQL " +
			"schema declares no Dgraph.Authorization")
	}
	vctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs(string(authorization.AuthJwtCtxKey), token))
	claims, cerr := meta.ExtractCustomClaims(vctx)
	if cerr != nil {
		return nil, errors.Wrap(cerr, "auth token rejected")
	}
	return tenantPrincipal(claims), nil
}

// forget drops what is remembered of a namespace that has been deleted: the names
// that led to it, and the tokens resolved to it.
func (t *jwtTenantResolver) forget(ns uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for name, e := range t.dir {
		if e.found && e.ns == ns {
			delete(t.dir, name)
		}
	}
	for token, e := range t.tokens {
		if e.ns == ns && !e.discovery {
			delete(t.tokens, token)
		}
	}
}

// rootAuthMeta returns the JWT settings of the root namespace's GraphQL schema,
// or nil if the root has no schema yet or declares no authorization.
//
// The settings are one line of the schema's text and do not depend on the rest
// of it. So when the schema is stored but cannot be loaded (it calls lambda
// while it loads, and lambda may be down; or it uses something this build does
// not know), they are read from the stored text. Without that the resolver would
// not know which header carries the token, would see no token on any request,
// and would serve every request from the root namespace, token or not.
func rootAuthMeta() *authorization.AuthMeta {
	if adminServerVar == nil {
		return nil
	}
	if err := adminServerVar.lazyLoadSchema(x.RootNamespace); err == nil {
		if gh, ok := adminServerVar.gqlServer.(*graphqlHandler); ok {
			gh.resolverMux.RLock()
			r := gh.resolver[x.RootNamespace]
			gh.resolverMux.RUnlock()
			if r != nil && r.Schema() != nil && r.Schema().Meta() != nil {
				if meta := r.Schema().Meta().AuthMeta(); meta != nil {
					return meta
				}
			}
		}
	}
	// Nothing loaded says how a token is carried. A first load that failed leaves the
	// schema marked as loaded with nothing in it, so this is not only the error case.
	return storedAuthMeta()
}

// stored is the JWT settings last read from the stored schema's text, kept for a
// few seconds so that an alpha whose schema will not load does not read the
// schema from disk on every request.
var stored struct {
	mu    sync.Mutex
	until time.Time
	meta  *authorization.AuthMeta
}

const storedAuthTTL = 5 * time.Second

func storedAuthMeta() *authorization.AuthMeta {
	stored.mu.Lock()
	defer stored.mu.Unlock()
	now := time.Now()
	if now.Before(stored.until) {
		return stored.meta
	}
	stored.meta = nil
	sch, err := getCurrentGraphQLSchema(x.RootNamespace)
	if err != nil || sch == nil {
		// Not read: an alpha that is still starting cannot read it yet. Nothing is
		// remembered, so the next request tries again.
		stored.until = time.Time{}
		return nil
	}
	stored.until = now.Add(storedAuthTTL)
	if sch.Schema == "" {
		// nothing stored: there is no token to know of, and every request is the root's
		return nil
	}
	// The settings are the comment line that begins "# Dgraph.Authorization", read
	// here as the schema generator reads it: that line and nothing else.
	line := ""
	for _, text := range strings.Split(sch.Schema, "\n") {
		text = strings.TrimSpace(text)
		if strings.HasPrefix(text, "#") &&
			strings.HasPrefix(strings.TrimSpace(text[1:]), authorization.AuthMetaHeader) {
			line = text
		}
	}
	if line == "" {
		return nil
	}
	meta, err := authorization.ParseAuthMeta(line)
	if err != nil {
		glog.Errorf("the root schema will not load and its Dgraph.Authorization cannot be read: %v", err)
		return nil
	}
	if meta != nil && len(meta.JWKUrls) != 0 {
		meta.InitHttpClient()
		if err := meta.FetchJWKs(); err != nil {
			glog.Errorf("the root schema will not load and its JWKs cannot be fetched: %v", err)
			return nil
		}
	}
	if meta != nil {
		glog.Warningf("the root namespace's GraphQL schema is stored but not loaded; " +
			"reading Dgraph.Authorization from its text so that requests are still attributed by their token")
	}
	stored.meta = meta
	return meta
}

// attach copies the auth JWT of an HTTP request into the context metadata. It
// reads the header the root schema names, so there is one place that says which
// header carries the credential.
func (t *jwtTenantResolver) attach(ctx context.Context, r *http.Request) context.Context {
	if r == nil {
		return ctx
	}
	meta := rootAuthMeta()
	if meta == nil || meta.GetHeader() == "" {
		return ctx
	}
	val := r.Header.Get(meta.GetHeader())
	if val == "" {
		return ctx
	}
	if strings.HasPrefix(strings.ToLower(val), "bearer ") {
		val = strings.TrimSpace(val[len("bearer "):])
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		md = metadata.New(nil)
	} else {
		md = md.Copy()
	}
	md.Set(tenantJwtMdKey, val)
	return metadata.NewIncomingContext(ctx, md)
}

// presentedToken returns the auth JWT on ctx. The HTTP edge files it under
// tenantJwtMdKey; the GraphQL layer files the same header under its own key. If
// both are there they must agree, or the request could be routed by one token
// and authorized by another.
func presentedToken(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", nil
	}
	token := ""
	for _, key := range []string{tenantJwtMdKey, string(authorization.AuthJwtCtxKey)} {
		for _, v := range md.Get(key) {
			if v == "" {
				continue
			}
			if token != "" && token != v {
				return "", errors.New("request carries more than one auth token")
			}
			token = v
		}
	}
	return token, nil
}

func (t *jwtTenantResolver) resolve(ctx context.Context) (context.Context, error) {
	// Whatever namespace the client put on the request has no standing.
	ctx = x.ClearIncomingNamespace(ctx)

	token, err := presentedToken(ctx)
	if err != nil {
		return ctx, err
	}
	if token == "" {
		// No token of an end user. With ACL on the caller may be an operator or a
		// service, an ACL user: the namespace is the one their access token was
		// issued for (a guardian of the root namespace may log in to a partition).
		// With ACL off, and for a request that carries nothing, it is the root.
		if x.WorkerConfig.AclEnabled {
			return x.ACLTenantResolver(ctx)
		}
		return x.AttachNamespace(ctx, x.RootNamespace), nil
	}

	now := time.Now()
	if authorization.IsUnsigned(token) {
		return t.resolveStated(ctx, token, now)
	}
	t.mu.RLock()
	cached, ok := t.tokens[token]
	t.mu.RUnlock()
	if ok && now.Before(cached.until) && (!cached.doorAsked ||
		!resolve.WrittenSince(cached.ns, cached.doorReads, cached.doorCoarse, cached.doorEpoch)) {
		if cached.refused {
			return ctx, refusal("named by the token")
		}
		return x.AttachDiscovery(x.AttachNamespace(ctx, cached.ns), cached.discovery), nil
	}

	meta := rootAuthMeta()
	if meta == nil {
		return ctx, errors.New("cannot verify the auth token: the root namespace's GraphQL " +
			"schema declares no Dgraph.Authorization")
	}
	// ExtractCustomClaims reads the token from context metadata; hand it a context
	// that carries this token and nothing else.
	vctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs(string(authorization.AuthJwtCtxKey), token))
	claims, err := meta.ExtractCustomClaims(vctx)
	if err != nil {
		return ctx, errors.Wrap(err, "auth token rejected")
	}

	ws, _ := claims.AuthVariables[t.claimName()].(string)
	ns := x.RootNamespace
	// A claim that is absent or empty names no tenant, and so does one of the values
	// the schema declares for that (@tenant(discovery: [...])): the request is in
	// discovery, in the root namespace.
	discovery := ws == "" || t.namesNoTenant(ws)
	if !discovery {
		found, ok, err := t.lookup(ws, now)
		if err != nil {
			return ctx, errors.Wrap(err, "namespace registry lookup failed")
		}
		if !ok {
			return ctx, errors.Errorf("no namespace is registered under the name %q", ws)
		}
		ns = found
	}

	// Believe this token for as long as the directory entry, and no longer than
	// the token itself is valid.
	until := now.Add(t.dirTTL)
	if claims.ExpiresAt != nil && claims.ExpiresAt.Time.Before(until) {
		until = claims.ExpiresAt.Time
	}

	// The door: a partition is entered only by a caller who holds something in
	// it. What the partition says is believed for the door's ttl at most.
	refused := false
	doorAsked, doorEpoch := false, uint64(0)
	var doorReads []string
	doorCoarse := false
	if door.on && ns != x.RootNamespace {
		// read before asking: a write that lands while the question is out makes the
		// answer one of an older count, and it is asked again
		doorAsked, doorEpoch = true, resolve.GrantsEpoch(ns)
		// The count is part of the name the question is shared under: a request that
		// read a newer count does not take the answer of a question put before it.
		answer, err, _ := door.asking.Do(token+"\x00"+strconv.FormatUint(doorEpoch, 10), func() (interface{}, error) {
			return holdsAnything(ns, meta.GetHeader(), token, tenantPrincipal(claims))
		})
		said, _ := answer.(doorAnswer)
		in := said.in
		doorReads, doorCoarse = said.reads, said.coarse
		if err != nil {
			return ctx, errors.Wrapf(err, "could not ask workspace %q about the caller", ws)
		}
		refused = !in
		if now.Add(door.ttl).Before(until) {
			until = now.Add(door.ttl)
		}
		if refused {
			door.refused.Add(1)
		}
	}

	t.mu.Lock()
	if len(t.tokens) >= maxCached {
		t.tokens = make(map[string]tokenEntry)
	}
	if until.After(now) {
		t.tokens[token] = tokenEntry{ns: ns, until: until, refused: refused, discovery: discovery,
			doorEpoch: doorEpoch, doorAsked: doorAsked, doorReads: doorReads, doorCoarse: doorCoarse}
	}
	t.mu.Unlock()

	if refused {
		return ctx, refusal(ws)
	}
	return x.AttachDiscovery(x.AttachNamespace(ctx, ns), discovery), nil
}

// namesNoTenant reports whether ws is one of the values the loaded schema declares
// to name no tenant. With no schema loaded none is, and such a value is looked up as
// a name like any other.
func (t *jwtTenantResolver) namesNoTenant(ws string) bool {
	if adminServerVar == nil {
		return false
	}
	gh, ok := adminServerVar.gqlServer.(*graphqlHandler)
	if !ok {
		return false
	}
	gh.resolverMux.RLock()
	r := gh.resolver[x.RootNamespace]
	gh.resolverMux.RUnlock()
	if r == nil || r.Schema() == nil {
		return false
	}
	for _, v := range r.Schema().TenantDiscovery() {
		if v == ws {
			return true
		}
	}
	return false
}

// statedFor is how long an unsigned token stays readable after a caller who may state
// claims presented it: long enough for the request it came with, and for what the
// engine asks on that request's behalf, to finish.
const statedFor = 2 * time.Minute

// mayStateClaims returns the ACL user of the request if it is one who may state claims
// in place of a signed token: one of the deployment's services (x.SetServiceGroup) or a
// guardian of the root namespace, by Dgraph's own access token. It is asked of the
// request itself, each time: nothing about it is remembered.
func mayStateClaims(ctx context.Context) (string, bool) {
	if !x.WorkerConfig.AclEnabled {
		return "", false
	}
	p, err := x.ACLAuthenticator().Authenticate(ctx)
	if err != nil || p == nil || p.Method != x.MethodACL {
		return "", false
	}
	if ns, ok := p.Claims["namespace"].(float64); !ok || uint64(ns) != x.RootNamespace {
		return "", false
	}
	if !x.IsSuperAdmin(p.Groups) && !x.IsService(x.RootNamespace, p.Groups) {
		return "", false
	}
	return p.Subject, true
}

// resolveStated attributes a request that carries an unsigned token: claims stated by
// one of the deployment's own services, acting as the system (authorization/stated.go).
//
// It is taken only from a caller who may state claims, checked on every such request
// and never from what an earlier one was answered. The tenant is the one the claims
// name. The door is not asked: the service is not a member of anything, it is vouched
// for by its own ACL identity, and a tenant's first records are written this way,
// before anyone holds anything in it.
func (t *jwtTenantResolver) resolveStated(ctx context.Context, token string, now time.Time) (context.Context, error) {
	who, ok := mayStateClaims(ctx)
	if !ok {
		return ctx, errors.New("auth token rejected: the token is unsigned. Only one of the deployment's services or a " +
			"guardian of the root namespace, by its ACL access token, may state claims")
	}
	meta := rootAuthMeta()
	if meta == nil {
		return ctx, errors.New("cannot read the stated claims: the root namespace's GraphQL " +
			"schema declares no Dgraph.Authorization")
	}
	authorization.AcceptStatedToken(token, now.Add(statedFor))
	vctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs(string(authorization.AuthJwtCtxKey), token))
	claims, err := meta.ExtractCustomClaims(vctx)
	if err != nil {
		return ctx, errors.Wrap(err, "stated claims rejected")
	}
	ws, _ := claims.AuthVariables[t.claimName()].(string)
	ns := x.RootNamespace
	discovery := ws == "" || t.namesNoTenant(ws)
	if !discovery {
		found, ok, err := t.lookup(ws, now)
		if err != nil {
			return ctx, errors.Wrap(err, "namespace registry lookup failed")
		}
		if !ok {
			return ctx, errors.Errorf("no namespace is registered under the name %q", ws)
		}
		ns = found
	}
	glog.V(2).Infof("partition system: %s states claims for %q in namespace %d", who, claims.Subject, ns)
	return x.AttachDiscovery(x.AttachNamespace(ctx, ns), discovery), nil
}

// claimName returns the claim that names a request's tenant. The schema says which
// it is, on the type it marks @tenant. An alpha whose schema is not loaded, or
// whose schema does not say, uses the one it was started with.
func (t *jwtTenantResolver) claimName() string {
	if adminServerVar != nil {
		if gh, ok := adminServerVar.gqlServer.(*graphqlHandler); ok {
			gh.resolverMux.RLock()
			r := gh.resolver[x.RootNamespace]
			gh.resolverMux.RUnlock()
			if r != nil && r.Schema() != nil {
				if claim := r.Schema().TenantClaim(); claim != "" {
					return claim
				}
			}
		}
	}
	return t.claim
}

// lookup returns the namespace registered under the name ws.
func (t *jwtTenantResolver) lookup(ws string, now time.Time) (uint64, bool, error) {
	t.mu.RLock()
	e, ok := t.dir[ws]
	t.mu.RUnlock()
	if ok && now.Before(e.until) {
		return e.ns, e.found, nil
	}

	// The registry is read on the resolver's own authority.
	ns, found, err := edgraph.NamespaceByName(context.Background(), ws)
	if err != nil {
		return 0, false, err
	}
	e = dirEntry{until: now.Add(dirMissTTL)}
	if found {
		e = dirEntry{ns: ns, found: true, until: now.Add(t.dirTTL)}
	}
	t.mu.Lock()
	if len(t.dir) >= maxCached {
		t.dir = make(map[string]dirEntry)
	}
	t.dir[ws] = e
	t.mu.Unlock()
	return e.ns, e.found, nil
}
