/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

// rewriteEach rewrites every query at the top of one request, each on its own, as the
// resolver does.
func rewriteEach(t *testing.T, gql string, variables map[string]interface{}) ([]schema.Query, [][]*dql.GraphQuery) {
	t.Helper()
	strSchema, meta := loadMinimalIAMSchema(t)
	sch := test.LoadSchemaFromString(t, strSchema)
	op, err := sch.Operation(&schema.Request{Query: gql, Variables: variables})
	require.NoError(t, err)
	ctx, err := meta.AddClaimsToContext(context.Background())
	require.NoError(t, err)
	var out [][]*dql.GraphQuery
	for _, q := range op.Queries() {
		dq, vars, err := NewQueryRewriter().Rewrite(ctx, q)
		require.NoError(t, err)
		require.Empty(t, vars)
		out = append(out, dq)
	}
	return op.Queries(), out
}

func TestAListAndItsCountBecomeOneQuery(t *testing.T) {
	_, dq := rewriteEach(t, `query($f: ContactFilter) {
		queryContact(filter: $f, order: {asc: firstName}, first: 5, offset: 10) { id firstName }
		aggregateContact(filter: $f) { count }
	}`, map[string]interface{}{"f": map[string]interface{}{"firstName": map[string]interface{}{"eq": "ann"}}})
	list, count := dgraph.AsString(dq[0]), dgraph.AsString(dq[1])

	joined, ok := joinListAndCount(dq[0], dq[1], false)
	require.True(t, ok, "the list:\n%s\nthe count:\n%s", list, count)
	assertDQLValid(t, joined)
	one := dgraph.AsString(joined)

	// the records that match are worked out once: the filter and the rule's blocks are
	// there as often as in the list alone
	require.Equal(t, 1, strings.Count(one, `eq(Contact.firstName, "ann")`), one)
	require.Equal(t, strings.Count(list, "_Auth"), strings.Count(one, "_Auth"), one)
	// the set is kept whole, and the page and the count are both taken from it
	require.Contains(t, one, "ContactRootSet as var(func: uid(")
	require.Contains(t, one, "ContactRoot as var(func: uid(ContactRootSet), orderasc: Contact.firstName, first: 5, offset: 10)\n")
	require.Contains(t, one, "var(func: uid(ContactRootSet)) {\n    countVar as count(uid)")
	require.Contains(t, one, "queryContact(func: uid(ContactRoot)")
	require.Contains(t, one, "aggregateContact() {")
	// the set itself is not paged or ordered
	for _, line := range strings.Split(one, "\n") {
		if strings.Contains(line, "ContactRootSet as var(") {
			require.NotContains(t, line, "first:")
			require.NotContains(t, line, "orderasc")
		}
	}
	// nothing is changed in the queries it was made from
	require.Equal(t, list, dgraph.AsString(dq[0]))
	require.Equal(t, count, dgraph.AsString(dq[1]))

	// the answers come in the order the request has them
	require.Less(t, strings.Index(one, "queryContact("), strings.Index(one, "aggregateContact()"))
	countFirst, ok := joinListAndCount(dq[0], dq[1], true)
	require.True(t, ok)
	other := dgraph.AsString(countFirst)
	require.Less(t, strings.Index(other, "aggregateContact()"), strings.Index(other, "queryContact("))
}

func TestAListWithNoPageIsJoinedToo(t *testing.T) {
	_, dq := rewriteEach(t, `{ queryContact { id } aggregateContact { count } }`, nil)
	joined, ok := joinListAndCount(dq[0], dq[1], false)
	require.True(t, ok, "%s\n%s", dgraph.AsString(dq[0]), dgraph.AsString(dq[1]))
	assertDQLValid(t, joined)
	require.Contains(t, dgraph.AsString(joined), "ContactRoot as var(func: uid(ContactRootSet))\n")
}

func TestOnlyTheSameRecordsAreJoined(t *testing.T) {
	// The resolver pairs fields whose filters are equal. The join does not rely on
	// that: it compares what the two queries are.
	_, dq := rewriteEach(t, `{
		queryContact(filter: {firstName: {eq: "ann"}}, first: 5) { id }
		aggregateContact(filter: {firstName: {eq: "bob"}}) { count }
		aggregateContact2: aggregateContact { count }
		aggregateGroup { count }
	}`, nil)
	for i, why := range map[int]string{1: "another filter", 2: "no filter", 3: "another type"} {
		_, ok := joinListAndCount(dq[0], dq[i], false)
		require.False(t, ok, why)
	}
	// a count is not a list, and a list is not a count
	_, ok := joinListAndCount(dq[1], dq[1], false)
	require.False(t, ok)
	_, ok = joinListAndCount(dq[0], dq[0], false)
	require.False(t, ok)
}

func TestWhichCountGoesWithWhichList(t *testing.T) {
	ctx := context.Background()
	queries := func(gql string, variables map[string]interface{}) []schema.Query {
		qs, _ := rewriteEach(t, gql, variables)
		return qs
	}
	f := map[string]interface{}{"f": map[string]interface{}{"firstName": map[string]interface{}{"eq": "ann"}}}
	same := queries(`query($f: ContactFilter) {
		total: aggregateContact(filter: $f) { count }
		queryContact(filter: $f, first: 5) { id }
	}`, f)

	SetShareCount(false)
	require.Empty(t, countPairs(ctx, same), "off unless set")
	SetShareCount(true)
	defer SetShareCount(false)
	require.Equal(t, map[int]int{1: 0}, countPairs(ctx, same))

	require.Equal(t, map[int]int{0: 1}, countPairs(ctx, queries(`{
		queryContact(filter: {firstName: {eq: "ann"}}) { id }
		aggregateContact(filter: {firstName: {eq: "ann"}}) { count }
	}`, nil)), "the same filter written out twice")

	require.Empty(t, countPairs(ctx, queries(`{
		queryContact(filter: {firstName: {eq: "ann"}}) { id }
		aggregateContact(filter: {firstName: {eq: "bob"}}) { count }
		aggregateGroup { count }
	}`, nil)), "another filter, another type")

	require.Equal(t, map[int]int{0: 2, 3: 1}, countPairs(ctx, queries(`{
		a: queryContact(filter: {firstName: {eq: "ann"}}) { id }
		nb: aggregateContact(filter: {firstName: {eq: "bob"}}) { count }
		na: aggregateContact(filter: {firstName: {eq: "ann"}}) { count }
		b: queryContact(filter: {firstName: {eq: "bob"}}) { id }
		again: queryContact(filter: {firstName: {eq: "ann"}}) { id }
		getContact(id: "0x1") { id }
	}`, nil)), "each count with one list of its filter, each list with one count")
}

func TestOneAnswerIsSplitBetweenTheTwoFields(t *testing.T) {
	qs, _ := rewriteEach(t, `{ total: aggregateContact { count } rows: queryContact { id } }`, nil)
	count, list := qs[0], qs[1]

	l, c := splitAnswer([]byte(`{"total":{"count":3},"rows":[{"id":"0x1"},{"id":"0x2"}]}`), list, count)
	require.JSONEq(t, `{"rows":[{"id":"0x1"},{"id":"0x2"}]}`, string(l))
	require.JSONEq(t, `{"total":{"count":3}}`, string(c))

	l, c = splitAnswer([]byte(`{"total":null,"rows":[]}`), list, count)
	require.JSONEq(t, `{"rows":[]}`, string(l))
	require.JSONEq(t, `{"total":null}`, string(c))

	l, c = splitAnswer(nil, list, count)
	require.Nil(t, l)
	require.Nil(t, c)
}

// pairExecutor answers every field with a fixed result, and counts how it was asked.
type pairExecutor struct {
	sync.Mutex
	apart, joined int
	failJoined    bool
}

func (ex *pairExecutor) answer(f schema.Field) string {
	if f.Type().IsAggregateResult() {
		return fmt.Sprintf(`"%s":{"count":3}`, f.ResponseName())
	}
	return fmt.Sprintf(`"%s":[{"id":"0x1"}]`, f.ResponseName())
}

func (ex *pairExecutor) Execute(ctx context.Context, req *dgoapi.Request, field schema.Field) (*dgoapi.Response, error) {
	ex.Lock()
	defer ex.Unlock()
	ex.apart++
	return &dgoapi.Response{Json: []byte("{" + ex.answer(field) + "}")}, nil
}

func (ex *pairExecutor) ExecuteFields(ctx context.Context, req *dgoapi.Request, fields []schema.Field) (*dgoapi.Response, error) {
	ex.Lock()
	defer ex.Unlock()
	ex.joined++
	if ex.failJoined {
		return nil, errors.New("the joined query did not run")
	}
	if _, err := dql.Parse(dql.Request{Str: req.Query}); err != nil {
		return nil, err
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = ex.answer(f)
	}
	return &dgoapi.Response{Json: []byte("{" + strings.Join(parts, ",") + "}")}, nil
}

func (ex *pairExecutor) CommitOrAbort(ctx context.Context, tc *dgoapi.TxnContext) (*dgoapi.TxnContext, error) {
	return &dgoapi.TxnContext{}, nil
}

func TestTheResolverAnswersAPairWithOneQuery(t *testing.T) {
	strSchema, meta := loadMinimalIAMSchema(t)
	sch := test.LoadSchemaFromString(t, strSchema)
	ctx, err := meta.AddClaimsToContext(context.Background())
	require.NoError(t, err)
	ask := func(ex *pairExecutor, gql string) string {
		r := New(sch, NewResolverFactory(nil, nil).WithConventionResolvers(sch, &ResolverFns{
			Qrw: NewQueryRewriter(), Arw: NewAddRewriter, Urw: NewUpdateRewriter, Ex: ex}))
		resp := r.Resolve(ctx, &schema.Request{Query: gql})
		require.Empty(t, resp.Errors)
		return resp.Data.String()
	}
	const pair = `{
		total: aggregateContact(filter: {firstName: {eq: "ann"}}) { count }
		other: queryGroup { groupID }
		rows: queryContact(filter: {firstName: {eq: "ann"}}, first: 5) { id }
	}`
	const whole = `{"total":{"count":3},"other":[{"id":"0x1"}],"rows":[{"id":"0x1"}]}`

	SetShareCount(false)
	ex := &pairExecutor{}
	require.JSONEq(t, whole, ask(ex, pair))
	require.Equal(t, [2]int{3, 0}, [2]int{ex.apart, ex.joined}, "off: each field on its own")

	SetShareCount(true)
	defer SetShareCount(false)
	ex = &pairExecutor{}
	got := ask(ex, pair)
	require.JSONEq(t, whole, got)
	require.Equal(t, [2]int{1, 1}, [2]int{ex.apart, ex.joined}, "on: the pair in one query, the other field in its own")
	// the answer keeps the order of the request, with a field between the two
	require.Less(t, strings.Index(got, `"total"`), strings.Index(got, `"other"`))
	require.Less(t, strings.Index(got, `"other"`), strings.Index(got, `"rows"`))

	// a joined query that does not run costs time and not the answer
	ex = &pairExecutor{failJoined: true}
	require.JSONEq(t, whole, ask(ex, pair))
	require.Equal(t, [2]int{3, 1}, [2]int{ex.apart, ex.joined}, "tried once, then each on its own")

	// another filter: nothing is tried
	ex = &pairExecutor{}
	ask(ex, `{ aggregateContact(filter: {firstName: {eq: "bob"}}) { count } queryContact(filter: {firstName: {eq: "ann"}}) { id } }`)
	require.Equal(t, [2]int{2, 0}, [2]int{ex.apart, ex.joined})
}

func TestATypeWithNoRulesIsLeftAsItIs(t *testing.T) {
	// With no rules the list is one block, with no set of its own to share, and its
	// count is one cheap block too: they are resolved apart.
	_, dq := rewriteEach(t, `{ queryUser(first: 5) { username } aggregateUser { count } }`, nil)
	_, ok := joinListAndCount(dq[0], dq[1], false)
	require.False(t, ok, "%s\n%s", dgraph.AsString(dq[0]), dgraph.AsString(dq[1]))
}
