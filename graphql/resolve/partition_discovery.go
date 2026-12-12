/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"golang.org/x/sync/singleflight"

	"github.com/dgraph-io/dgraph/v25/edgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

// SPIKE: discovery. A query of a tenant's records by a caller whose token names no
// tenant.
//
// Such a request is in the root namespace, and the records it asks for are in the
// partitions. Nothing about who belongs where is kept in the root namespace: the
// query is run in the partitions themselves, each under its own rules, and the
// answers are joined. What a caller sees of a tenant is what that tenant's rules show
// a caller with no tenant named, as they do where every tenant shares one namespace.
//
// The partitions it is run in are the ones the caller is found in: those that hold a
// record whose field, marked @discovery(claim: "..."), has the value of that claim in
// the caller's token. Each partition's own index is asked; the answer is kept for a
// ttl. The root namespace is always one of the places, so tenants that are still in
// it are found as they were.
//
// Only a read of stored records is run this way (get, query, aggregate). A mutation,
// and a field resolved by custom logic, stays in the root namespace.

var discoveryConf struct {
	// on: a read of a tenant's records by a request that names no tenant is run in the
	// tenants its caller is found in, whatever the query (the open way, as where
	// every tenant shares a namespace). declaredOnly: such a read is refused, and only
	// the queries the schema declares with @discovery reach the tenants.
	on           bool
	declaredOnly bool
	ttl          time.Duration

	mu    sync.RWMutex
	found map[string]foundPlaces
	// preds are the predicates the answers in found were read from: a write to one of
	// them is what makes them out of date (forgetPlacesAfter).
	preds map[string]struct{}
	// one look across the partitions at a time for each caller
	looking singleflight.Group
	// looks counts the times the partitions were asked where a caller is, probes the
	// partitions asked in all.
	looks, probes atomic.Uint64
}

type foundPlaces struct {
	places []uint64
	until  time.Time
}

const maxCachedPlaces = 20000

// SetPartitionDiscovery says how a request that names no tenant reads the tenants'
// records: "open" runs any read in the tenants its caller is found in; "declared"
// refuses any but the queries the schema declares with @discovery; anything else
// leaves such a read in the root namespace, where a tenant's records are not. The
// declared queries are run whatever the mode. Where a caller is found is believed
// for ttl: a caller added to a tenant is not found there until then, unless a
// mutation that could have changed it was seen (forgetPlacesAfter).
func SetPartitionDiscovery(mode string, ttl time.Duration) {
	discoveryConf.ttl = ttl
	discoveryConf.on = mode == "open" || mode == "true"
	discoveryConf.declaredOnly = mode == "declared"
}

func init() {
	discoveryConf.found = make(map[string]foundPlaces)
}

// PartitionDiscoveryStats returns how many times the partitions were asked where a
// caller is, and how many partitions were asked in all.
func PartitionDiscoveryStats() (looks, probes uint64) {
	return discoveryConf.looks.Load(), discoveryConf.probes.Load()
}

// forgetPlacesAfter drops the remembered answers of where callers are found when a
// committed transaction wrote a predicate those answers were read from (a person
// added to a tenant, or a user's ID or email changed), or something that cannot be
// named. A caller added to a tenant is then found there by its next request, not
// after the ttl, whether the write was a GraphQL mutation or DQL.
func forgetPlacesAfter(preds []string, all bool) {
	if discoveryConf.ttl <= 0 {
		return
	}
	discoveryConf.mu.Lock()
	defer discoveryConf.mu.Unlock()
	if len(discoveryConf.found) == 0 {
		return
	}
	wrote := all
	for _, p := range preds {
		if _, ok := discoveryConf.preds[p]; ok {
			wrote = true
			break
		}
	}
	if wrote {
		discoveryConf.found = make(map[string]foundPlaces)
	}
}

// discovering reports whether q is a read of a tenant's stored records by a request
// in discovery.
func discovering(ctx context.Context, q schema.Query) bool {
	if !discoveryConf.on || !x.PartitionNamespacesEnabled() || !x.InDiscovery(ctx) {
		return false
	}
	switch q.QueryType() {
	case schema.GetQuery, schema.FilterQuery, schema.AggregateQuery:
	default:
		return false
	}
	typ := q.ConstructedFor()
	return typ != nil && typ.Plane() != schema.PlaneControl
}

// discoveryQuestion returns the query that asks one partition whether it holds the
// caller, and the key the answer is kept under. ok is false if the caller's token
// carries none of the claims the schema finds a caller by.
func discoveryQuestion(sch schema.Schema, claims map[string]interface{}) (query, key string, ok bool) {
	var blocks []string
	for i, f := range sch.DiscoveryFields() {
		v, isString := claims[f.Claim].(string)
		if !isString || v == "" {
			continue
		}
		blocks = append(blocks, fmt.Sprintf("f%d(func: eq(%s, %s), first: 1) { uid }", i, f.Predicate, strconv.Quote(v)))
	}
	if len(blocks) == 0 {
		return "", "", false
	}
	query = "{ " + strings.Join(blocks, " ") + " }"
	return query, query, true
}

// discoveryPlaces returns the partitions the caller is found in.
func discoveryPlaces(ctx context.Context, sch schema.Schema, claims map[string]interface{}) ([]uint64, error) {
	query, key, ok := discoveryQuestion(sch, claims)
	if !ok {
		return nil, nil
	}
	now := time.Now()
	discoveryConf.mu.RLock()
	kept, hit := discoveryConf.found[key]
	discoveryConf.mu.RUnlock()
	if hit && now.Before(kept.until) {
		return kept.places, nil
	}
	answer, err, _ := discoveryConf.looking.Do(key, func() (interface{}, error) {
		entries, err := edgraph.RegisteredNamespaces(ctx)
		if err != nil {
			return nil, err
		}
		discoveryConf.looks.Add(1)
		discoveryConf.probes.Add(uint64(len(entries)))
		started := time.Now()
		holds := make([]bool, len(entries))
		var wg sync.WaitGroup
		slots := make(chan struct{}, 32)
		var failed atomic.Value
		for i, e := range entries {
			// a partition whose removal was asked for is closed to every tenant's token,
			// and to a question asked across the partitions as well
			if e.Removal != nil {
				continue
			}
			wg.Add(1)
			slots <- struct{}{}
			go func(i int, ns uint64) {
				defer func() { <-slots; wg.Done() }()
				rows, err := readPartition(ns, query)
				if err != nil {
					failed.Store(err)
					return
				}
				for _, r := range rows {
					if len(r) > 0 {
						holds[i] = true
						return
					}
				}
			}(i, e.Id)
		}
		wg.Wait()
		if err, _ := failed.Load().(error); err != nil {
			// A partition that could not be asked may hold the caller: say so, and keep nothing.
			return nil, err
		}
		var places []uint64
		for i, e := range entries {
			if holds[i] {
				places = append(places, e.Id)
			}
		}
		sort.Slice(places, func(i, j int) bool { return places[i] < places[j] })
		glog.V(2).Infof("partition discovery: asked %d partitions, the caller is in %d, in %s",
			len(entries), len(places), time.Since(started))
		if discoveryConf.ttl > 0 {
			discoveryConf.mu.Lock()
			if len(discoveryConf.found) >= maxCachedPlaces {
				discoveryConf.found = make(map[string]foundPlaces)
			}
			discoveryConf.found[key] = foundPlaces{places: places, until: time.Now().Add(discoveryConf.ttl)}
			if discoveryConf.preds == nil {
				discoveryConf.preds = make(map[string]struct{})
			}
			for _, f := range sch.DiscoveryFields() {
				discoveryConf.preds[f.Predicate] = struct{}{}
			}
			discoveryConf.mu.Unlock()
		}
		return places, nil
	})
	if err != nil {
		return nil, err
	}
	places, _ := answer.([]uint64)
	return places, nil
}

// resolveAcross answers q in the root namespace and in every partition the caller is
// found in, and joins the answers.
func (r *RequestResolver) resolveAcross(ctx context.Context, q schema.Query) *Resolved {
	claims, err := r.schema.Meta().AuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return EmptyResult(q, err)
	}
	places, err := discoveryPlaces(ctx, r.schema, claims.AuthVariables)
	if err != nil {
		return EmptyResult(q, schema.GQLWrapf(err, "could not find the tenants the caller is in"))
	}
	places = append([]uint64{x.RootNamespace}, places...)
	answers := make([]*Resolved, len(places))
	var wg sync.WaitGroup
	for i, ns := range places {
		wg.Add(1)
		go func(i int, ns uint64) {
			defer wg.Done()
			// inside a partition the request is a request of that partition
			in := x.AttachNamespace(x.AttachDiscovery(ctx, false), ns)
			// each place its own copy: resolving writes into the query's arguments
			own := schema.AsUnresolved(q)
			answers[i] = r.resolvers.queryResolverFor(own).Resolve(withTenantRules(in, r.schema, own, nil), own)
		}(i, ns)
	}
	wg.Wait()
	return joinAnswers(q, answers)
}

// joinAnswers makes one answer of the answers a query got in several namespaces: a
// list is the lists one after another in the order of the namespaces, a single
// record is the first one found, a count is the sum of the counts.
func joinAnswers(q schema.Query, answers []*Resolved) *Resolved {
	out := &Resolved{Field: q}
	var values []json.RawMessage
	for _, a := range answers {
		if a == nil {
			continue
		}
		out.Err = schema.AppendGQLErrs(out.Err, a.Err)
		if a.Extensions != nil {
			if out.Extensions == nil {
				out.Extensions = &schema.Extensions{}
			}
			out.Extensions.Merge(a.Extensions)
		}
		if len(a.Data) == 0 {
			continue
		}
		var field map[string]json.RawMessage
		if err := json.Unmarshal(a.Data, &field); err != nil {
			out.Err = schema.AppendGQLErrs(out.Err, schema.GQLWrapf(err, "could not read an answer of %s", q.ResponseName()))
			continue
		}
		if v, ok := field[q.ResponseName()]; ok {
			values = append(values, v)
		}
	}
	var joined json.RawMessage = []byte("null")
	switch q.QueryType() {
	case schema.FilterQuery:
		items := []json.RawMessage{}
		for _, v := range values {
			var list []json.RawMessage
			if json.Unmarshal(v, &list) == nil {
				items = append(items, list...)
			}
		}
		joined, _ = json.Marshal(items)
	case schema.AggregateQuery:
		joined = joinAggregates(values)
	default:
		for _, v := range values {
			if string(v) != "null" {
				joined = v
				break
			}
		}
	}
	// a field's answer is an object of the field's name and its value
	name, _ := json.Marshal(q.ResponseName())
	out.Data = append(append(append(append([]byte("{"), name...), ':'), joined...), '}')
	return out
}

// joinAggregates adds up the counts of the same aggregate asked in several
// namespaces. Any other aggregate (a minimum, an average) cannot be made from its
// parts here and is left out, as null.
func joinAggregates(values []json.RawMessage) json.RawMessage {
	sum := map[string]interface{}{}
	var order []string
	for _, v := range values {
		var one map[string]interface{}
		if json.Unmarshal(v, &one) != nil || one == nil {
			continue
		}
		for k, val := range one {
			if _, seen := sum[k]; !seen {
				order = append(order, k)
				sum[k] = nil
			}
			n, isNumber := val.(float64)
			switch {
			case k == "__typename":
				sum[k] = val
			case k == "count" && isNumber:
				had, _ := sum[k].(float64)
				sum[k] = had + n
			}
		}
	}
	if len(order) == 0 {
		return []byte("null")
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		name, _ := json.Marshal(k)
		val, _ := json.Marshal(sum[k])
		parts = append(parts, string(name)+":"+string(val))
	}
	return []byte("{" + strings.Join(parts, ",") + "}")
}
