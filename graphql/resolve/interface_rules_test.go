/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

// The rules of the types that implement an interface are not lost where the interface
// is read: at the top of a query when a caller's grants have compiled a rule to a
// filter with no block of its own, and under a record whatever its sibling fields ask.
// Found by review on 30 Nov 2026; each case here returned every record before.

func rewrittenFor(t *testing.T, sch schema.Schema, query string, claims map[string]interface{}, g *callerGrants) string {
	op, err := sch.Operation(&schema.Request{Query: query})
	require.NoError(t, err)
	q := op.Queries()[0]
	authRw := &authRewriter{
		authVariables:       claims,
		varGen:              NewVariableGenerator(),
		selector:            queryAuthSelector,
		parentVarName:       q.ConstructedFor().Name() + "Root",
		cascadeVarCache:     make(map[cascadeCacheKey]string),
		allowedTypesForEdge: make(map[string][]string),
		grants:              g,
	}
	authRw.hasAuthRules = hasAuthRules(q, authRw)
	authRw.hasCascade = hasCascadeDirective(q)
	return dgraph.AsString(rewriteAsQuery(q, authRw, q.Alias()))
}

func typeOfQuery(t *testing.T, sch schema.Schema, q string) schema.Type {
	op, err := sch.Operation(&schema.Request{Query: "query { " + q + " { __typename } }"})
	require.NoError(t, err)
	return op.Queries()[0].Type()
}

func wrapsIn(rn *schema.RuleNode, out map[*schema.RuleNode]bool) {
	if rn == nil {
		return
	}
	if rn.CascadeWrapPred != "" {
		out[rn] = true
	}
	for _, c := range rn.And {
		wrapsIn(c, out)
	}
	for _, c := range rn.Or {
		wrapsIn(c, out)
	}
	wrapsIn(rn.Not, out)
	wrapsIn(rn.CascadeWrapInner, out)
}

const heldGroupsSchema = `
type Workspace @tenant(claim: "ws", name: "name") @auth(query: { rule: "query($USER: String!) { queryWorkspace(filter: {owner: {eq: $USER}}) { __typename } }" }) {
	name: String! @id
	owner: String @search(by: [hash])
	hasGroups: [Group] @hasInverse(field: inWorkspace)
}
interface WorkspaceMember {
	inWorkspace: Workspace @cascadeAuth()
}
type Group implements WorkspaceMember @grants @auth(query: { rule: "query($USER: String!) { queryGroup(filter: {lead: {eq: $USER}}) { __typename } }" }) {
	id: ID!
	lead: String @search(by: [hash])
	hasMembers: [GroupMember] @hasInverse(field: inGroup)
}
interface GroupMember {
	inGroup: Group @cascadeAuth()
}
type Company implements GroupMember {
	id: ID!
	name: String
}
type Contact implements GroupMember {
	id: ID!
	name: String
}
`

func TestAnInterfaceAtTheTopKeepsARuleThatIsOnlyAFilter(t *testing.T) {
	sch := test.LoadSchemaFromString(t, heldGroupsSchema)
	claims := map[string]interface{}{"USER": "u1"}
	gm, co, ct := typeOfQuery(t, sch, "queryGroupMember"), typeOfQuery(t, sch, "queryCompany"), typeOfQuery(t, sch, "queryContact")

	was := grantsConf.groups
	grantsConf.groups = true
	defer func() { grantsConf.groups = was }()

	// the caller holds none of the groups the two types are read through
	g := &callerGrants{ns: 7, claims: claims, caller: "c",
		answers: make(map[*schema.RuleNode]answer), byText: make(map[string]answer),
		rules: make(map[simplifyKey]*schema.RuleNode)}
	wraps := map[*schema.RuleNode]bool{}
	for _, typ := range []schema.Type{gm, co, ct} {
		wrapsIn(queryAuthSelector(typ), wraps)
	}
	require.NotEmpty(t, wraps)
	for w := range wraps {
		g.answers[w] = answer{}
	}

	one := rewrittenFor(t, sch, `query { queryCompany { name } }`, claims, g)
	require.Contains(t, one, "@filter(uid(0x0))", "the type itself is closed to this caller:\n%s", one)

	all := rewrittenFor(t, sch, `query { queryGroupMember { __typename } }`, claims, g)
	require.Contains(t, all, "(type(Company) AND uid(0x0))", "Company's rule must hold at the interface too:\n%s", all)
	require.Contains(t, all, "(type(Contact) AND uid(0x0))", "Contact's rule must hold at the interface too:\n%s", all)
	require.NotContains(t, all, "as var(func: type(Company))", "no block may stand for every Company:\n%s", all)
	require.NotContains(t, all, "as var(func: type(Contact))", "no block may stand for every Contact:\n%s", all)
}

const itemShelfSchema = `
interface Item {
	id: ID!
	title: String
}
type Open implements Item {
	a: String
}
type Secret implements Item @auth(query: { rule: "query($USER: String!) { querySecret(filter: {owner: {eq: $USER}}) { __typename } }" }) {
	owner: String @search(by: [hash])
}
type Shelf {
	id: ID!
	items: [Item]
	more: [Item]
}
`

func TestAFieldOfAnInterfaceKeepsItsRulesWhateverItsSiblingsAsk(t *testing.T) {
	sch := test.LoadSchemaFromString(t, itemShelfSchema)
	claims := map[string]interface{}{"USER": "u1"}
	secretRuled := func(compiled, field string) {
		t.Helper()
		// the block the field's records are drawn through carries Secret's rule
		require.Regexp(t, `\(type\(Secret\) AND uid\(Secret_Auth\d+\)\) OR type\(Open\)`, compiled, "%s lost Secret's rule:\n%s", field, compiled)
	}

	alone := rewrittenFor(t, sch, `query { queryShelf { more { title } } }`, claims, nil)
	secretRuled(alone, "more")

	// a sibling that names its types must not switch the rules off for this field
	after := rewrittenFor(t, sch, `query { queryShelf { a: items(filter: {memberTypes: [Open]}) { title } more { title } } }`, claims, nil)
	secretRuled(after, "more, after a sibling with memberTypes")
	before := rewrittenFor(t, sch, `query { queryShelf { more { title } a: items(filter: {memberTypes: [Open]}) { title } } }`, claims, nil)
	secretRuled(before, "more, before a sibling with memberTypes")

	// what is counted under the field is held to the same rules
	counted := rewrittenFor(t, sch, `query { queryShelf { itemsAggregate { count titleMin } } }`, claims, nil)
	secretRuled(counted, "itemsAggregate")
	require.Equal(t, 1, strings.Count(counted, "@filter(eq(Secret.owner, \"u1\"))"), counted)
}
