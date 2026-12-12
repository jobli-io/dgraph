/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const tenantDirectiveSchema = `
	type Space @tenant(claim: "ws", name: "name", discovery: ["*"], directive: "space") {
		id: ID!
		name: String! @id
	}
	type Doc { id: ID! title: String }`

func loadedSchema(t *testing.T, sch string) Schema {
	t.Helper()
	h, err := NewHandler(sch, false)
	require.NoError(t, err)
	s, err := FromString(h.GQLSchema(), 0)
	require.NoError(t, err)
	return s
}

// The schema names the directive an operation names a tenant with; the operation's value
// is the tenant's name or its ID, written out or in a variable, and a value left out
// names none.
func TestTheTenantDirectiveIsTheSchemas(t *testing.T) {
	s := loadedSchema(t, tenantDirectiveSchema)
	require.Equal(t, "space", s.TenantDirective())
	named := func(q string, vars map[string]interface{}) string {
		op, err := s.Operation(&Request{Query: q, Variables: vars})
		require.NoError(t, err, q)
		return op.TenantSelection()
	}
	require.Equal(t, "acme", named(`query @space(id: "acme") { queryDoc { id } }`, nil))
	require.Equal(t, "0x1f", named(`query @space(id: " 0x1f ") { queryDoc { id } }`, nil))
	require.Equal(t, "acme", named(`query($s: String) @space(id: $s) { queryDoc { id } }`, map[string]interface{}{"s": "acme"}))
	require.Equal(t, "", named(`query($s: String) @space(id: $s) { queryDoc { id } }`, nil))
	require.Equal(t, "", named(`query($s: String) @space(id: $s) { queryDoc { id } }`, map[string]interface{}{"s": nil}))
	require.Equal(t, "", named(`query { queryDoc { id } }`, nil))
	require.Equal(t, "acme", named(`mutation @space(id: "acme") { addDoc(input: [{title: "t"}]) { numUids } }`, nil))

	// a schema that names none has none, and an operation that uses it is not valid
	plain := loadedSchema(t, `type Space @tenant(claim: "ws", name: "name") { id: ID! name: String! @id }
		type Doc { id: ID! title: String }`)
	require.Equal(t, "", plain.TenantDirective())
	_, err := plain.Operation(&Request{Query: `query @space(id: "acme") { queryDoc { id } }`})
	require.Error(t, err)
}

func TestTheTenantDirectiveIsChecked(t *testing.T) {
	for sch, want := range map[string]string{
		`type S @tenant(claim: "ws", name: "name", directive: "two words") { id: ID! name: String! @id }`: "is the name of the directive an operation names a tenant with",
		`type S @tenant(directive: "space") { id: ID! name: String! @id }`:                                "needs claim and name",
		`type S @tenant(claim: "ws", name: "name", directive: "cascade") { id: ID! name: String! @id }`:   "there is already a directive @cascade",
	} {
		_, err := NewHandler(sch, false)
		require.Error(t, err, sch)
		require.Contains(t, err.Error(), want)
	}
}
