/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTenantAndGrantsMarkers(t *testing.T) {
	load := func(sch string) error {
		_, err := NewHandler(sch, false)
		return err
	}

	t.Run("one tenant, with grants held on it and on other types", func(t *testing.T) {
		require.NoError(t, load(`
			interface Resource @grants { id: ID! }
			type Workspace implements Resource @tenant { name: String! @id }
			type Group implements Resource { title: String }
			type Board @grants { id: ID! title: String }`))
	})

	t.Run("a schema that marks nothing is as it was", func(t *testing.T) {
		require.NoError(t, load(`type Workspace { name: String! @id }`))
	})

	t.Run("two tenants are refused", func(t *testing.T) {
		err := load(`
			type Workspace @tenant { name: String! @id }
			type Organisation @tenant { name: String! @id }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "a schema can have only one tenant type")
	})

	t.Run("grants with no tenant to hold them in are refused", func(t *testing.T) {
		err := load(`
			interface Resource @grants { id: ID! }
			type Group implements Resource { title: String }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "@grants needs a type with @tenant")
	})

	t.Run("a tenant is a type, not an interface", func(t *testing.T) {
		err := load(`
			interface Owner @tenant { id: ID! }
			type Workspace implements Owner { name: String! @id }`)
		require.Error(t, err)
	})

	t.Run("a tenant is stored", func(t *testing.T) {
		err := load(`
			type Workspace @tenant @remote { name: String! }
			type Other { id: ID! }`)
		require.Error(t, err)
	})
}

func TestAccessDeclaresARuleAboutTheTenant(t *testing.T) {
	load := func(sch string) error {
		_, err := NewHandler(sch, false)
		return err
	}
	const base = `
		type Workspace @tenant {
			name: String! @id
			members: [Member] @hasInverse(field: inWorkspace)
		}
		type Member { id: ID! userId: String! @search(by: [hash]) inWorkspace: Workspace! }
		interface InWorkspace { id: ID! inWorkspace: Workspace! }
	`

	t.Run("a rule that only walks to the tenant, on the type or through another interface", func(t *testing.T) {
		require.NoError(t, load(base+`
			interface Shared @access(scope: SHARED) @auth(query: { and: [
				{ rule: """query ($sub: String!) { queryShared { ...on InWorkspace {
					inWorkspace { members(filter: {userId: {eq: $sub}}) { __typename } } } } }""" }
				{ rule: "{ $scope: { in: [\"read\"] } }" }
			] }) { id: ID! }
			type Candidate implements Shared & InWorkspace { name: String }
			type Note @access(scope: TENANT) @auth(query: { rule: """query ($ws: String!) {
				queryNote { inWorkspace(filter: {name: {eq: $ws}}) { __typename } } }""" }) {
				id: ID!
				text: String
				inWorkspace: Workspace!
			}`))
	})

	for name, c := range map[string]struct{ rule, want string }{
		"a rule that filters the records themselves": {
			`query { queryNote(filter: {text: {eq: "x"}}) { inWorkspace { __typename } } }`, "has arguments"},
		"a rule that selects something else of the record": {
			`query { queryNote { inWorkspace { __typename } author { __typename } } }`, "not a non-null edge to Workspace"},
		"a rule that never reaches the tenant": {
			`query ($sub: String!) { queryNote { __typename } }`, "selects it 0 times"},
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			err := load(base + `
				type Note @access(scope: SHARED) @auth(query: { rule: """` + c.rule + `""" }) {
					id: ID!
					text: String @search(by: [hash])
					inWorkspace: Workspace!
					author: Member
				}`)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}

	t.Run("an edge to the tenant that can be missing is refused", func(t *testing.T) {
		err := load(base + `
			type Note @access(scope: SHARED) @auth(query: { rule: """query {
				queryNote { maybe { __typename } } }""" }) { id: ID! maybe: Workspace }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "not a non-null edge to Workspace")
	})

	t.Run("with no rule to declare anything about, it is refused", func(t *testing.T) {
		err := load(base + `type Note @access(scope: SHARED) { id: ID! inWorkspace: Workspace! }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "needs a query rule")
	})

	t.Run("with no tenant in the schema, it is refused", func(t *testing.T) {
		err := load(`type Note @access(scope: SHARED) { id: ID! text: String }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "needs a type with @tenant")
	})

	t.Run("a scope that is not one of the two is refused", func(t *testing.T) {
		require.Error(t, load(base+`type Note @access(scope: PUBLIC) { id: ID! inWorkspace: Workspace! }`))
	})
}

func TestScopePlacesTypesInAPlane(t *testing.T) {
	load := func(sch string) error {
		_, err := NewHandler(sch, false)
		return err
	}
	const base = `
		type Workspace @tenant { name: String! @id }
		interface InWorkspace @scope(plane: tenant) { id: ID! inWorkspace: Workspace! }
		type App @scope(plane: control) { clientId: String! @id title: String }
	`

	t.Run("a tenant type may point at a control type, one way", func(t *testing.T) {
		require.NoError(t, load(base+`
			type Plugin implements InWorkspace { label: String hasApp: App }
			type Candidate { id: ID! name: String madeBy: App }`))
	})

	t.Run("a schema that places nothing is as it was", func(t *testing.T) {
		require.NoError(t, load(`
			type App { clientId: String! @id plugins: [Plugin] @hasInverse(field: hasApp) }
			type Plugin { id: ID! hasApp: App }`))
	})

	for name, c := range map[string]struct{ sch, want string }{
		"an edge into the control plane with an inverse": {`
			type App2 @scope(plane: control) { clientId: String! @id plugins: [Plugin] }
			type Plugin implements InWorkspace { label: String hasApp: App2 @hasInverse(field: plugins) }`,
			"cannot hold an edge to Plugin"},
		"an inverse declared from the tenant side": {`
			type Plugin implements InWorkspace { label: String hasApp: App @hasInverse(field: title) }`,
			"read-only and cannot have @hasInverse"},
		"a control type that points at a tenant type": {`
			type Catalogue @scope(plane: control) { id: ID! featured: [Candidate] }
			type Candidate { id: ID! name: String }`,
			"a control type cannot hold an edge to Candidate"},
		"a type in two planes": {`
			interface Listed @scope(plane: control) { id: ID! }
			type Plugin implements InWorkspace & Listed { label: String }`,
			"puts it in two planes"},
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			err := load(base + c.sch)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}
}

func TestTenantSaysWhichClaimNamesIt(t *testing.T) {
	sch := func(s string) (Schema, error) {
		h, err := NewHandler(s, false)
		if err != nil {
			return nil, err
		}
		return FromString(h.GQLSchema(), 0)
	}
	s, err := sch(`type Workspace @tenant(claim: "ws", name: "name") { name: String! @id title: String }`)
	require.NoError(t, err)
	require.Equal(t, "ws", s.TenantClaim())
	require.Equal(t, "name", s.TenantNameField())

	s, err = sch(`type Workspace @tenant { name: String! @id }`)
	require.NoError(t, err)
	require.Equal(t, "", s.TenantClaim(), "a bare marker says nothing about the claim")

	for name, bad := range map[string]string{
		"a claim with no name field":       `type Workspace @tenant(claim: "ws") { name: String! @id }`,
		"a name field that does not exist": `type Workspace @tenant(claim: "ws", name: "slug") { name: String! @id }`,
		"a name field that is not an @id":  `type Workspace @tenant(claim: "ws", name: "title") { name: String! @id title: String! }`,
		"a name field that can be missing": `type Workspace @tenant(claim: "ws", name: "title") { name: String! @id title: String @id }`,
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			_, err := sch(bad)
			require.Error(t, err)
			require.Contains(t, err.Error(), "@tenant")
		})
	}
}

func TestATenantRuleIsAskedOfTheTenant(t *testing.T) {
	const base = `
		type Member { id: ID! email: String! @search(by: [hash]) mayPublish: Boolean @search }
		type Workspace @tenant(claim: "ws", name: "name") { name: String! @id members: [Member] }
		# Dgraph.Authorization {"VerificationKey":"secret","Header":"X-Auth","Namespace":"https://x/claims","Algo":"HS256"}
	`
	const rule = `query($USER: String!) { queryWorkspace { members(filter: {email: {eq: $USER}, mayPublish: true}) { id } } }`
	load := func(sch string) (Schema, error) {
		h, err := NewHandler(sch, false)
		if err != nil {
			return nil, err
		}
		return FromString(h.GQLSchema(), 0)
	}

	t.Run("on a control type, beside a rule about the record", func(t *testing.T) {
		sch, err := load(base + `
			type App @scope(plane: control) @auth(update: { and: [
				{ rule: "query($ws: String!) { queryApp(filter: {ownedBy: {eq: $ws}}) { slug } }" },
				{ tenantRule: "` + rule + `" } ] }) {
				slug: String! @id
				ownedBy: String! @search(by: [hash])
			}`)
		require.NoError(t, err)
		require.True(t, sch.HasTenantRules())

		names := sch.TenantRulesOf("App")
		require.Len(t, names, 1)
		require.True(t, strings.HasPrefix(names[0], TenantRulePrefix))
		require.Empty(t, sch.TenantRulesOf("Member"))

		tenant, inner := sch.TenantRule(names[0])
		require.NotNil(t, inner)
		require.NotNil(t, inner.Rule)
		require.Equal(t, "Workspace", tenant.Name())

		// With no answer the rule does not pass; nor with one a token could not have set.
		var leaf *RBACQuery
		for typ, ta := range sch.(*schema).authRules {
			if typ == "App" {
				leaf = ta.Rules.Update.And[1].RBACRule
			}
		}
		require.NotNil(t, leaf)
		require.Equal(t, Negative, leaf.EvaluateRBACRule(map[string]interface{}{}))
		require.Equal(t, Negative, leaf.EvaluateRBACRule(map[string]interface{}{names[0]: false}))
		require.Equal(t, Negative, leaf.EvaluateRBACRule(map[string]interface{}{names[0]: "true"}))
		require.Equal(t, Positive, leaf.EvaluateRBACRule(map[string]interface{}{names[0]: true}))
	})

	t.Run("the same text has the same name wherever it is written", func(t *testing.T) {
		sch, err := load(base + `
			type App @auth(update: { tenantRule: "` + rule + `" }) { slug: String! @id }
			type Plan @auth(delete: { tenantRule: "` + rule + `" }) { code: String! @id }`)
		require.NoError(t, err)
		require.Equal(t, sch.TenantRulesOf("App"), sch.TenantRulesOf("Plan"))
	})

	t.Run("an interface answers for the types under it", func(t *testing.T) {
		sch, err := load(base + `
			interface Listed { slug: String! @id }
			type App implements Listed @auth(query: { tenantRule: "` + rule + `" }) { title: String }`)
		require.NoError(t, err)
		require.Len(t, sch.TenantRulesOf("Listed"), 1)
	})

	t.Run("it needs a tenant type", func(t *testing.T) {
		_, err := load(`
			type App @auth(update: { tenantRule: "query { queryApp { slug } }" }) { slug: String! @id }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no type is marked @tenant")
	})

	t.Run("it is a query on the tenant type and no other", func(t *testing.T) {
		_, err := load(base + `
			type App @auth(update: { tenantRule: "query { queryApp { slug } }" }) { slug: String! @id }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "it must be one query on the tenant type, queryWorkspace")
	})

	t.Run("it takes no placeholders", func(t *testing.T) {
		_, err := load(base + `
			type App @auth(update: { tenantRule: "query { queryWorkspace(filter: <<SCOPE>>) { name } }" }) { slug: String! @id }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot use @authVariables placeholders")
	})

	t.Run("it stands alone in its place, like a rule", func(t *testing.T) {
		_, err := load(base + `
			type App @auth(update: { rule: "query { queryApp { slug } }", tenantRule: "` + rule + `" }) { slug: String! @id }`)
		require.Error(t, err)
	})
}

func TestDiscoverySaysHowACallerWithNoTenantIsFound(t *testing.T) {
	load := func(sch string) (Schema, error) {
		h, err := NewHandler(sch, false)
		if err != nil {
			return nil, err
		}
		return FromString(h.GQLSchema(), 0)
	}
	const tenant = `type Workspace @tenant(claim: "ws", name: "name", discovery: ["*", "any"]) { name: String! @id }
	`

	t.Run("the fields, each with its claim, and the values that name no tenant", func(t *testing.T) {
		sch, err := load(tenant + `
			interface Member { id: ID! email: String @search(by: [hash]) @foundBy(claim: "email") }
			type User implements Member { userId: String @search(by: [exact]) @foundBy(claim: "sub") }
			type Guest implements Member { note: String }
			type Plugin { clientId: String! @id @foundBy(claim: "azp") }`)
		require.NoError(t, err)
		require.Equal(t, []string{"*", "any"}, sch.TenantDiscovery())
		require.Equal(t, []DiscoveryField{
			// the interface's field once, under the interface's predicate, however many types implement it
			{Type: "Member", Field: "email", Predicate: "Member.email", Claim: "email"},
			{Type: "Plugin", Field: "clientId", Predicate: "Plugin.clientId", Claim: "azp"},
			{Type: "User", Field: "userId", Predicate: "User.userId", Claim: "sub"},
		}, sch.DiscoveryFields())
	})

	t.Run("a schema that declares none has none", func(t *testing.T) {
		sch, err := load(`type Workspace @tenant(claim: "ws", name: "name") { name: String! @id }
			type User { userId: String @search(by: [hash]) }`)
		require.NoError(t, err)
		require.Empty(t, sch.TenantDiscovery())
		require.Empty(t, sch.DiscoveryFields())
	})

	for name, c := range map[string]struct{ schema, want string }{
		"it needs a tenant type": {
			`type User { userId: String @search(by: [hash]) @foundBy(claim: "sub") }`,
			"needs a type with @tenant"},
		"the field is found by an exact match": {
			tenant + `type User { userId: String @search(by: [term]) @foundBy(claim: "sub") }`,
			"found by an exact match"},
		"the field is a single String": {
			tenant + `type User { ids: [String] @search(by: [hash]) @foundBy(claim: "sub") }`,
			"is for a single String"},
		"the field is of a tenant's record": {
			tenant + `type App @scope(plane: control) { clientId: String! @id @foundBy(claim: "azp") }`,
			"is in the control plane"},
		"the claim is given": {
			tenant + `type User { userId: String @search(by: [hash]) @foundBy(claim: "") }`,
			"needs the claim"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(c.schema)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}
}

func TestThePredicatesTheRulesRead(t *testing.T) {
	h, err := NewHandler(`
		type Member { id: ID! userId: String @search(by: [hash]) status: String @search(by: [hash]) nick: String }
		type Workspace @tenant(claim: "ws", name: "name") { name: String! @id members: [Member] plan: String }
		type Note @auth(
			query: { rule: "query($ws: String, $sub: String!) { queryNote(filter: {archived: false}) { inWorkspace(filter: {name: {eq: $ws}}) { members(filter: {userId: {eq: $sub}, and: {not: {has: status}}}) { id } } } }" },
			delete: { tenantRule: "query($sub: String!) { queryWorkspace(filter: {has: plan}) { members(filter: {userId: {eq: $sub}}) { id } } }" }
		) {
			id: ID!
			text: String
			archived: Boolean @search
			inWorkspace: Workspace!
		}
		# Dgraph.Authorization {"VerificationKey":"secret","Header":"X-Auth","Namespace":"https://x/claims","Algo":"HS256"}
	`, false)
	require.NoError(t, err)
	sch, err := FromString(h.GQLSchema(), 0)
	require.NoError(t, err)

	read, all := sch.RulePredicates()
	require.False(t, all)
	for _, p := range []string{"Note.archived", "Note.inWorkspace", "Workspace.name", "Workspace.members",
		"Member.userId", "Member.status", "Workspace.plan"} {
		require.True(t, read[p], "%s is read by a rule", p)
	}
	for _, p := range []string{"Note.text", "Member.nick"} {
		require.False(t, read[p], "%s is read by no rule", p)
	}
}

func TestADeclaredDiscoveryQuery(t *testing.T) {
	const base = `
		type Workspace @tenant(claim: "ws", name: "name", discovery: ["*"]) {
			name: String! @id
			title: String
			members: [Member]
		}
		type Member {
			id: ID!
			email: String! @search(by: [hash]) @foundBy(claim: "email")
			status: String @search(by: [hash])
			nick: String @search(by: [hash])
		}
		type App @scope(plane: control) { slug: String! @id }
		type DiscoveredWorkspace @remote { name: String! title: String members: [DiscoveredStanding] }
		type DiscoveredStanding @remote { status: String }
		# Dgraph.Authorization {"VerificationKey":"secret","Header":"X-Auth","Namespace":"https://x/claims","Algo":"HS256"}
	`
	load := func(query string) (Schema, error) {
		h, err := NewHandler(base+query, false)
		if err != nil {
			return nil, err
		}
		return FromString(h.GQLSchema(), 0)
	}
	const good = `query ($email: String!, $status: String) {
		queryWorkspace @cascade(fields: [\"members\"]) {
			name title
			members(filter: { and: [{ email: { eq: $email } }, { status: { eq: $status } }] }) { status }
		}
	}`

	t.Run("declared, read and described", func(t *testing.T) {
		sch, err := load(`type Query { discoverWorkspaces(status: String): [DiscoveredWorkspace] @discovery(query: "` + strings.ReplaceAll(good, "\n", " ") + `") }`)
		require.NoError(t, err)
		dq := sch.DiscoveryQuery("discoverWorkspaces")
		require.NotNil(t, dq)
		require.Equal(t, []string{"status"}, dq.Args)
		require.Equal(t, []string{"email"}, dq.Claims)
		require.Equal(t, "queryWorkspace", dq.Root)
		require.Equal(t, "DiscoveredWorkspace", dq.Returns)
		require.Equal(t, []string{"discoverWorkspaces"}, sch.Queries(DeclaredDiscoveryQuery))
		require.Nil(t, sch.DiscoveryQuery("queryWorkspace"))
	})

	one := func(q string) string {
		return `type Query { mine: [DiscoveredWorkspace] @discovery(query: "` + strings.ReplaceAll(q, "\n", " ") + `") }`
	}
	for name, c := range map[string]struct{ schema, want string }{
		"it must be anchored to the caller": {
			one(`query { queryWorkspace { name title members { status } } }`), "not anchored to the caller"},
		"a filter on a field nobody is found by does not anchor it": {
			one(`query ($email: String!) { queryWorkspace @cascade { name title members(filter: { nick: { eq: $email } }) { status } } }`),
			"not anchored to the caller"},
		"a selection that is not required does not anchor it": {
			one(`query ($email: String!) { queryWorkspace { name title members(filter: { email: { eq: $email } }) { status } } }`),
			"not anchored to the caller"},
		"a test under `or` does not anchor it": {
			one(`query ($email: String!) { queryWorkspace @cascade { name title members(filter: { or: { email: { eq: $email } } }) { status } } }`),
			"not anchored to the caller"},
		"a literal is not the caller": {
			one(`query { queryWorkspace @cascade { name title members(filter: { email: { eq: \"a@x.test\" } }) { status } } }`),
			"not anchored to the caller"},
		"it produces all of its answer": {
			one(`query ($email: String!) { queryWorkspace @cascade { name members(filter: { email: { eq: $email } }) { status } } }`),
			"does not produce DiscoveredWorkspace.title"},
		"it is a query of a tenant's records": {
			one(`query { queryApp { slug } }`), "is in the control plane"},
		"it is one query": {
			one(`query ($email: String!) { a: queryWorkspace { name } b: queryWorkspace { name } }`), "one query with one field"},
		"it is valid against the schema": {
			one(`query ($email: String!) { queryWorkspace { nope } }`), "the query is not valid"},
		"an argument is a variable of the query": {
			`type Query { mine(extra: String): [DiscoveredWorkspace] @discovery(query: "query ($email: String!) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email } }) { status } } }") }`,
			"the argument extra is not a variable"},
		"an argument and its variable are declared alike": {
			`type Query { mine(status: Int): [DiscoveredWorkspace] @discovery(query: "query ($email: String!, $status: String) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email }, status: { eq: $status } }) { status } } }") }`,
			"must be declared alike"},
		"it answers with a list of a @remote type": {
			`type Query { mine: [Workspace] @discovery(query: "query ($email: String!) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email } }) { status } } }") }`,
			"a list of a @remote type"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(c.schema)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}

	t.Run("for the deployment's own clients, in every tenant", func(t *testing.T) {
		// not anchored to its caller, who is in no tenant: it says who it is for instead
		sch, err := load(`type Query { all: [DiscoveredWorkspace] @discovery(claim: "azp", everywhere: ["the-system", "the-biller"],
			query: "query { queryWorkspace { name title members { status } } }") }`)
		require.NoError(t, err)
		dq := sch.DiscoveryQuery("all")
		require.NotNil(t, dq)
		require.True(t, dq.RunsEverywhere())
		require.Equal(t, "azp", dq.EverywhereClaim)
		require.Equal(t, []string{"the-system", "the-biller"}, dq.Everywhere)

		require.True(t, dq.Admits(map[string]interface{}{"azp": "the-biller", "email": "a@x.test"}))
		require.False(t, dq.Admits(map[string]interface{}{"azp": "web-app"}), "another client")
		require.False(t, dq.Admits(map[string]interface{}{"email": "the-system"}), "the value under another claim")
		require.False(t, dq.Admits(map[string]interface{}{"azp": ""}), "an empty claim")
		require.False(t, dq.Admits(map[string]interface{}{"azp": []interface{}{"the-system"}}), "a claim that is not a string")
		require.False(t, dq.Admits(nil))

		// a query run where its caller is found admits nobody this way
		sch, err = load(`type Query { discoverWorkspaces(status: String): [DiscoveredWorkspace] @discovery(query: "` + strings.ReplaceAll(good, "\n", " ") + `") }`)
		require.NoError(t, err)
		found := sch.DiscoveryQuery("discoverWorkspaces")
		require.False(t, found.RunsEverywhere())
		require.False(t, found.Admits(map[string]interface{}{"azp": "the-system"}))
	})

	for name, c := range map[string]struct{ schema, want string }{
		"everywhere needs the claim it is about": {
			`type Query { all: [DiscoveredWorkspace] @discovery(everywhere: ["the-system"], query: "query { queryWorkspace { name title members { status } } }") }`,
			"give both"},
		"a claim alone says nobody": {
			`type Query { all: [DiscoveredWorkspace] @discovery(claim: "azp", query: "query { queryWorkspace { name title members { status } } }") }`,
			"give both"},
		"an empty list says nobody": {
			`type Query { all: [DiscoveredWorkspace] @discovery(claim: "azp", everywhere: [], query: "query { queryWorkspace { name title members { status } } }") }`,
			"give both"},
		"an empty value would admit a token without the claim": {
			`type Query { all: [DiscoveredWorkspace] @discovery(claim: "azp", everywhere: ["the-system", ""], query: "query { queryWorkspace { name title members { status } } }") }`,
			"an empty value"},
		"it is still a query of a tenant's records": {
			`type Query { all: [DiscoveredWorkspace] @discovery(claim: "azp", everywhere: ["the-system"], query: "query { queryApp { slug } }") }`,
			"is in the control plane"},
		"it still produces all of its answer": {
			`type Query { all: [DiscoveredWorkspace] @discovery(claim: "azp", everywhere: ["the-system"], query: "query { queryWorkspace { name } }") }`,
			"does not produce DiscoveredWorkspace.title"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(c.schema)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}

	t.Run("for some of the callers found in a tenant", func(t *testing.T) {
		// run where its caller is found, so anchored as any other; it says which of them it answers
		anchoredQuery := strings.ReplaceAll(good, "\n", " ")
		sch, err := load(`type Query { discoverWorkspaces(status: String): [DiscoveredWorkspace] @discovery(claim: "sub", only: ["anonymous"], query: "` + anchoredQuery + `") }`)
		require.NoError(t, err)
		dq := sch.DiscoveryQuery("discoverWorkspaces")
		require.NotNil(t, dq)
		require.False(t, dq.RunsEverywhere(), "it is not run in every tenant")
		require.Equal(t, "sub", dq.OnlyClaim)
		require.Equal(t, []string{"anonymous"}, dq.Only)

		require.False(t, dq.Refuses(map[string]interface{}{"sub": "anonymous", "azp": "an-app"}), "an application asking as itself")
		require.True(t, dq.Refuses(map[string]interface{}{"sub": "a-person", "azp": "an-app"}), "a person signed in through it")
		require.True(t, dq.Refuses(map[string]interface{}{"azp": "anonymous"}), "the value under another claim")
		require.True(t, dq.Refuses(map[string]interface{}{"sub": ""}), "an empty claim")
		require.True(t, dq.Refuses(map[string]interface{}{"sub": []interface{}{"anonymous"}}), "a claim that is not a string")
		require.True(t, dq.Refuses(nil))

		// a query that names nobody refuses nobody
		sch, err = load(`type Query { discoverWorkspaces(status: String): [DiscoveredWorkspace] @discovery(query: "` + anchoredQuery + `") }`)
		require.NoError(t, err)
		require.False(t, sch.DiscoveryQuery("discoverWorkspaces").Refuses(map[string]interface{}{"sub": "a-person"}))
	})

	for name, c := range map[string]struct{ schema, want string }{
		"only needs the claim it is about": {
			`type Query { mine: [DiscoveredWorkspace] @discovery(only: ["anonymous"], query: "query ($email: String!) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email } }) { status } } }") }`,
			"give both"},
		"an empty list of them says nobody": {
			`type Query { mine: [DiscoveredWorkspace] @discovery(claim: "sub", only: [], query: "query ($email: String!) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email } }) { status } } }") }`,
			"give both"},
		"an empty value of them would admit a token without the claim": {
			`type Query { mine: [DiscoveredWorkspace] @discovery(claim: "sub", only: [""], query: "query ($email: String!) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email } }) { status } } }") }`,
			"an empty value"},
		"it is one or the other": {
			`type Query { mine: [DiscoveredWorkspace] @discovery(claim: "sub", only: ["anonymous"], everywhere: ["the-system"], query: "query ($email: String!) { queryWorkspace @cascade { name title members(filter: { email: { eq: $email } }) { status } } }") }`,
			"not both"},
		"naming who it answers does not anchor it": {
			`type Query { mine: [DiscoveredWorkspace] @discovery(claim: "sub", only: ["anonymous"], query: "query { queryWorkspace { name title members { status } } }") }`,
			"not anchored to the caller"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(c.schema)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}

	t.Run("only a field of Query declares one", func(t *testing.T) {
		_, err := load(`type Other { id: ID! x: String @discovery(query: "query { queryWorkspace { name } }") }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "goes on a field of Query")
	})
}
