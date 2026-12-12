/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/golang/glog"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

// A list and the count of the same records, in one query.
//
// A request that pages a list usually asks beside it how many records there are:
//
//	queryJob(filter: $f, first: 20) { ... }
//	aggregateJob(filter: $f) { count }
//
// Each field at the top of a request is rewritten and run on its own, so the filter
// and the rules of the type are worked out twice, once for each. Here the two are
// answered by one query instead: the records that match are kept in a variable, the
// count is made of that variable and the page is taken from it.
//
// Nothing is assumed about the two being the same. Each is rewritten as it always is,
// and the two are joined only when the set the count is made of and the set the list
// pages are the same query, block for block, by the text they are sent as
// (sameMatchingSet). Anything else is resolved as before: a different filter, a shape
// not known here, a field resolved by something other than the standard resolver.
//
// Off unless set: --graphql "share-count=true".

var shareCount atomic.Bool

// SetShareCount turns the joining of a list and its count on or off.
func SetShareCount(on bool) {
	shareCount.Store(on)
}

// fieldsExecutor is an executor that can answer several fields of a request with one
// query.
type fieldsExecutor interface {
	ExecuteFields(ctx context.Context, req *dgoapi.Request, fields []schema.Field) (*dgoapi.Response, error)
}

// countPairs returns, for the queries of one request, which count can be answered with
// which list: the index of the list to the index of the count. A list is paired with
// one count at most, and a count with one list.
func countPairs(ctx context.Context, queries []schema.Query) map[int]int {
	if !shareCount.Load() || len(queries) < 2 {
		return nil
	}
	var pairs map[int]int
	taken := make(map[int]bool)
	for ci, c := range queries {
		if c.QueryType() != schema.AggregateQuery || !pairable(ctx, c) {
			continue
		}
		of := c.ConstructedFor()
		for li, l := range queries {
			if taken[li] || l.QueryType() != schema.FilterQuery || !pairable(ctx, l) {
				continue
			}
			if t := l.Type(); t == nil || of == nil || t.Name() != of.Name() {
				continue
			}
			if !reflect.DeepEqual(l.ArgValue("filter"), c.ArgValue("filter")) {
				continue
			}
			if pairs == nil {
				pairs = make(map[int]int)
			}
			pairs[li], taken[li] = ci, true
			break
		}
	}
	return pairs
}

func pairable(ctx context.Context, q schema.Query) bool {
	return !q.Skip() && q.Include() && !discovering(ctx, q) && undeclaredDiscovery(ctx, q) == nil
}

// resolveListAndCount answers list and its count with one query. The third result is
// false when they cannot be joined, or the one query did not run; each is to be
// resolved on its own then.
func (r *RequestResolver) resolveListAndCount(ctx context.Context, list, count schema.Query,
	countFirst bool) (*Resolved, *Resolved, bool) {

	lr, ok := r.resolvers.queryResolverFor(list).(*queryResolver)
	if !ok {
		return nil, nil, false
	}
	cr, ok := r.resolvers.queryResolverFor(count).(*queryResolver)
	if !ok {
		return nil, nil, false
	}
	ex, ok := lr.executor.(fieldsExecutor)
	if !ok {
		return nil, nil, false
	}
	if _, ok := cr.executor.(fieldsExecutor); !ok {
		return nil, nil, false
	}

	// Both are of one type, so of one plane, and the tenant rules the list needs
	// include the count's.
	lctx := planeContext(withTenantRules(ctx, r.schema, list, nil), list.ConstructedFor())
	cctx := planeContext(withTenantRules(ctx, r.schema, count, nil), count.ConstructedFor())
	lq, lvars, err := lr.queryRewriter.Rewrite(lctx, list)
	if err != nil || len(lvars) > 0 {
		return nil, nil, false
	}
	cq, cvars, err := cr.queryRewriter.Rewrite(cctx, count)
	if err != nil || len(cvars) > 0 {
		return nil, nil, false
	}
	joined, ok := joinListAndCount(lq, cq, countFirst)
	if !ok {
		return nil, nil, false
	}

	fields := []schema.Field{list, count}
	if countFirst {
		fields = []schema.Field{count, list}
	}
	qry := dgraph.AsString(inlinePlainSelections(joined))

	dgraphDuration := &schema.LabeledOffsetDuration{Label: "query"}
	trace := func(q schema.Query) *schema.ResolverTrace {
		return &schema.ResolverTrace{
			Path:       []interface{}{q.ResponseName()},
			ParentType: "Query",
			FieldName:  q.ResponseName(),
			ReturnType: q.Type().String(),
			Dgraph:     []*schema.LabeledOffsetDuration{dgraphDuration},
		}
	}
	ltrace, ctrace := trace(list), trace(count)
	ltimer, ctimer := newtimer(ctx, &ltrace.OffsetDuration), newtimer(ctx, &ctrace.OffsetDuration)
	ltimer.Start()
	ctimer.Start()
	queryTimer := newtimer(ctx, &dgraphDuration.OffsetDuration)
	queryTimer.Start()
	resp, err := ex.ExecuteFields(lctx, &dgoapi.Request{Query: qry, ReadOnly: true}, fields)
	queryTimer.Stop()
	ltimer.Stop()
	ctimer.Stop()

	if err != nil && !x.IsGqlErrorList(err) {
		if ctx.Err() == nil {
			// The one query did not run. Each field is resolved on its own instead, as
			// if this had not been tried: a fault in the joining costs time, not the
			// answer.
			glog.Warningf("a list and its count, joined, did not run and are resolved apart: %s", err)
			return nil, nil, false
		}
		err = schema.GQLWrapf(err, "Dgraph query failed")
		glog.Infof("Dgraph query execution failed : %s", err)
	}

	extensions := func(t *schema.ResolverTrace) *schema.Extensions {
		return &schema.Extensions{Tracing: &schema.Trace{Execution: &schema.ExecutionTrace{
			Resolvers: []*schema.ResolverTrace{t}}}}
	}
	lext, cext := extensions(ltrace), extensions(ctrace)
	// the one query is the list's, in what is reported of it
	lext.TouchedUids = resp.GetMetrics().GetNumUids()[touchedUidsKey]
	if x.Config.GraphQL.GetBool("debug") {
		lext.DQLQuery = qry
	}

	// With no answer (the query failed, or an error at the top of what was written) the
	// two are left without data, as a field resolved on its own is.
	ldata, cdata := splitAnswer(resp.GetJson(), list, count)
	lres := &Resolved{Data: ldata, Field: list, Err: schema.SetPathIfEmpty(err, list.ResponseName()), Extensions: lext}
	cres := &Resolved{Data: cdata, Field: count, Extensions: cext}
	return lres, cres, true
}

// splitAnswer gives each of the two fields its part of the one answer: for each, an
// object with its own key.
func splitAnswer(data []byte, list, count schema.Query) ([]byte, []byte) {
	if len(data) == 0 {
		return nil, nil
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return nil, nil
	}
	one := func(q schema.Query) []byte {
		raw, ok := parts[q.ResponseName()]
		if !ok {
			return nil
		}
		key, _ := json.Marshal(q.ResponseName())
		out := make([]byte, 0, len(key)+len(raw)+3)
		out = append(out, '{')
		out = append(out, key...)
		out = append(out, ':')
		out = append(out, raw...)
		return append(out, '}')
	}
	return one(list), one(count)
}

// joinListAndCount makes one query of a list's and its count's, as each was rewritten:
//
//	queryJob(func: uid(JobRoot)) { ... }
//	JobRoot as var(func: uid(Job_1), first: 20) @filter(<rules>)
//	Job_1 as var(func: type(Job)) @filter(<filter>)
//	<the blocks the rules need>
//
// and
//
//	aggregateJob() { count : max(val(countVar)) }
//	JobRoot as var(func: uid(Job_1)) @filter(<rules>)
//	Job_1 as var(func: type(Job)) @filter(<filter>)
//	<the blocks the rules need>
//	var(func: uid(JobRoot)) { countVar as count(uid) }
//
// become
//
//	queryJob(func: uid(JobRoot)) { ... }
//	aggregateJob() { count : max(val(countVar)) }
//	JobRootSet as var(func: uid(Job_1)) @filter(<rules>)
//	JobRoot as var(func: uid(JobRootSet), first: 20)
//	Job_1 as var(func: type(Job)) @filter(<filter>)
//	<the blocks the rules need>
//	var(func: uid(JobRootSet)) { countVar as count(uid) }
//
// It answers false, and changes nothing, when either query is not of this shape or the
// two sets are not the same query.
func joinListAndCount(lq, cq []*dql.GraphQuery, countFirst bool) ([]*dql.GraphQuery, bool) {
	// The count: the block that answers, the block that counts, and the set counted.
	if len(cq) < 3 || len(lq) < 2 {
		return nil, false
	}
	answer := cq[0]
	if answer == nil || answer.Var != "" || !strings.HasSuffix(answer.Attr, "()") {
		return nil, false
	}
	// The counting block is the one that defines what the answer reads; the rules' own
	// blocks read sets without naming a result too.
	var counting *dql.GraphQuery
	read := valsUsedBy(answer)
	for _, b := range cq[1:] {
		if b == nil {
			return nil, false
		}
		if b.Var == "" && b.Attr == "var" && isUIDOfOneVar(b.Func) && definesAny(b, read) {
			if counting != nil {
				return nil, false
			}
			counting = b
		}
	}
	if counting == nil {
		return nil, false
	}
	countedName := counting.Func.Args[0].Value
	cdefs := varDefinitions(cq)
	counted := cdefs[countedName]
	if counted == nil || counted.Var != countedName {
		return nil, false
	}

	// The list: the block that answers, and the set it pages.
	main := lq[0]
	if main == nil || main.Var != "" || main.Attr == "var" || !isUIDOfOneVar(main.Func) {
		return nil, false
	}
	for _, b := range lq[1:] {
		if b == nil || (b.Var == "" && b.Attr != "var") {
			return nil, false
		}
	}
	pagedName := main.Func.Args[0].Value
	ldefs := varDefinitions(lq)
	paged := ldefs[pagedName]
	if paged == nil || paged.Var != pagedName || len(paged.Children) > 0 {
		return nil, false
	}

	// The set the list pages, before the page is taken.
	whole := *paged
	whole.Order = nil
	whole.Args = nil
	for k, v := range paged.Args {
		if k == "first" || k == "offset" {
			continue
		}
		if whole.Args == nil {
			whole.Args = make(map[string]string)
		}
		whole.Args[k] = v
	}
	if !sameMatchingSet(ldefs, pagedName, &whole, paged, cdefs, countedName, counted, counted) {
		return nil, false
	}

	// No name of the count's may be one of the list's.
	setName := pagedName + "Set"
	if ldefs[setName] != nil {
		return nil, false
	}
	for name := range definedIn(counting) {
		if ldefs[name] != nil || name == setName {
			return nil, false
		}
	}

	// The page: order and page size, over the set.
	whole.Var = setName
	page := &dql.GraphQuery{
		Var:   pagedName,
		Attr:  "var",
		Func:  &dql.Function{Name: "uid", Args: []dql.Arg{{Value: setName}}},
		Order: paged.Order,
	}
	for _, k := range []string{"first", "offset"} {
		if v, ok := paged.Args[k]; ok {
			if page.Args == nil {
				page.Args = make(map[string]string)
			}
			page.Args[k] = v
		}
	}
	counter := *counting
	counter.Func = &dql.Function{Name: "uid", Args: []dql.Arg{{Value: setName}}}

	out := make([]*dql.GraphQuery, 0, len(lq)+3)
	if countFirst {
		out = append(out, answer, main)
	} else {
		out = append(out, main, answer)
	}
	for _, b := range lq[1:] {
		if b == paged {
			out = append(out, &whole, page)
			continue
		}
		out = append(out, b)
	}
	return append(out, &counter), true
}

func isUIDOfOneVar(f *dql.Function) bool {
	return f != nil && f.Name == "uid" && len(f.UID) == 0 && len(f.Args) == 1 && f.Args[0].Value != ""
}

// definedIn returns the names of the variables b defines: its own and its children's.
func definedIn(b *dql.GraphQuery) map[string]bool {
	names := make(map[string]bool)
	var walk func(q *dql.GraphQuery)
	walk = func(q *dql.GraphQuery) {
		if q == nil {
			return
		}
		if q.Var != "" {
			names[q.Var] = true
		}
		for _, c := range q.Children {
			walk(c)
		}
	}
	walk(b)
	return names
}

var valOf = regexp.MustCompile(`val\((\w+)\)`)

// valsUsedBy returns the names of the value variables the children of b read.
func valsUsedBy(b *dql.GraphQuery) map[string]bool {
	names := make(map[string]bool)
	for _, c := range b.Children {
		for _, m := range valOf.FindAllStringSubmatch(c.Attr, -1) {
			names[m[1]] = true
		}
	}
	return names
}

func definesAny(b *dql.GraphQuery, names map[string]bool) bool {
	for name := range definedIn(b) {
		if names[name] {
			return true
		}
	}
	return false
}

// varDefinitions maps the name of each variable a query defines to the block, at the top
// of the query, that defines it.
func varDefinitions(qs []*dql.GraphQuery) map[string]*dql.GraphQuery {
	defs := make(map[string]*dql.GraphQuery)
	for _, b := range qs {
		for name := range definedIn(b) {
			defs[name] = b
		}
	}
	return defs
}

// sameMatchingSet reports whether variable a of one query (its definitions adefs) and
// variable b of another are the same set of records. ablock and bblock are the blocks to read as their
// definitions; aorig and borig are the blocks of the queries those stand for.
//
// Two variables are the same set when the blocks that define them are the same text
// once every variable they read is replaced by what that variable is, in the same
// way, down to blocks that read none. The names themselves do not count: the two
// queries were rewritten apart and number their variables differently.
func sameMatchingSet(adefs map[string]*dql.GraphQuery, a string, ablock, aorig *dql.GraphQuery,
	bdefs map[string]*dql.GraphQuery, b string, bblock, borig *dql.GraphQuery) bool {
	ca, cb := newCanon(adefs), newCanon(bdefs)
	sa, sb := ca.of(a, ablock, aorig, 0), cb.of(b, bblock, borig, 0)
	return sa != "" && sa == sb
}

// canon gives each variable of one query a text that says what it is and not what it
// is called.
type canon struct {
	defs  map[string]*dql.GraphQuery
	names *regexp.Regexp
	memo  map[string]string
}

func newCanon(defs map[string]*dql.GraphQuery) *canon {
	names := make([]string, 0, len(defs))
	for n := range defs {
		names = append(names, regexp.QuoteMeta(n))
	}
	// the longest first, so that a name is not taken for the start of a longer one
	sort.Slice(names, func(i, j int) bool {
		if len(names[i]) != len(names[j]) {
			return len(names[i]) > len(names[j])
		}
		return names[i] < names[j]
	})
	c := &canon{defs: defs, memo: make(map[string]string)}
	if len(names) > 0 {
		c.names = regexp.MustCompile(`\b(` + strings.Join(names, "|") + `)\b`)
	}
	return c
}

// of returns the text of variable name, defined by block (which stands for orig in the
// query). It is empty when the variable cannot be described.
func (c *canon) of(name string, block, orig *dql.GraphQuery, depth int) string {
	if block == nil || c.names == nil || depth > 64 {
		return ""
	}
	if block == orig {
		if s, ok := c.memo[name]; ok {
			return s
		}
	}
	text := dgraph.AsString([]*dql.GraphQuery{block})
	siblings := make(map[string]string)
	bad := false
	text = c.names.ReplaceAllStringFunc(text, func(tok string) string {
		if tok == name {
			return "$self"
		}
		def := c.defs[tok]
		if def == orig {
			// another variable of the same block: by its place among them
			if _, ok := siblings[tok]; !ok {
				siblings[tok] = "$sibling" + string(rune('a'+len(siblings)%26)) + strings.Repeat("'", len(siblings)/26)
			}
			return siblings[tok]
		}
		inner := c.of(tok, def, def, depth+1)
		if inner == "" {
			bad = true
			return tok
		}
		sum := sha256.Sum256([]byte(inner))
		return "<" + hex.EncodeToString(sum[:12]) + ">"
	})
	if bad {
		return ""
	}
	if block == orig {
		c.memo[name] = text
	}
	return text
}
