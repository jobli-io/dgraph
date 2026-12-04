/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"sort"
	"strings"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
	"github.com/dgraph-io/gqlparser/v2/parser"
	"github.com/dgraph-io/gqlparser/v2/validator"
)

// SPIKE: a declared discovery query.
//
//	type Query {
//	  discoverWorkspaces: [DiscoveredWorkspace] @discovery(query: """
//	    query ($email: String!) {
//	      queryWorkspace @cascade(fields: ["hasUser"]) {
//	        name
//	        hasUser(filter: { email: { eq: $email } }) { status }
//	      }
//	    }""")
//	}
//
// It is to a read across tenants what a rule is to permission: a query the schema's
// author writes, that the engine runs with the caller's verified claims as its
// inputs. It is run in each tenant the caller is found in (the fields marked
// @foundBy) and the answers are joined; the tenants' rules are not applied to it,
// as they are not applied inside a rule. A caller chooses which of the fields of
// the declared answer to take, and nothing else.
//
// A query for the deployment's own clients is declared with who it is for:
//
//	allWorkspaces: [SystemWorkspace] @discovery(claim: "azp", everywhere: ["the-system"],
//	  query: "query { queryWorkspace { name } }")
//
// It is run in every tenant, for a caller whose token carries that claim with one of
// the values listed, and answers nobody else. It is what a job that goes over every
// tenant asks (a billing run, a reconcile): such a caller is in no tenant, so there is
// nothing to anchor the query to. The values are the schema author's, as a rule's are.
//
// A query for some of the callers found in a tenant is declared with who they are:
//
//	installedIn: [InstalledWorkspace] @discovery(claim: "sub", only: ["anonymous"],
//	  query: "query ($azp: String!) { queryWorkspace @cascade { name apps(filter: { clientId: { eq: $azp } }) { id } } }")
//
// It is run where its caller is found, as any other, and answers only a caller whose
// token carries that claim with one of the values listed: here an application asking
// as itself where it is installed, and not a person signed in through it, who would
// otherwise be told of every workspace the application is in.
//
// Checked when the schema is loaded:
//
//   - it is one query of the records of one stored type, in the tenant plane
//   - its variables are the arguments its field declares, by name and type, and
//     claims of the caller's token; nothing else reaches it
//   - it is anchored: somewhere it requires a record whose @foundBy field equals the
//     claim that field is found by, so it returns nothing of a tenant the caller is
//     not in. The requirement is a filter on the query itself, or on a selection
//     that @cascade makes required. A query declared with `everywhere` is not asked
//     this: it says outright which callers it is for
//   - it produces every field of the type its field of Query returns, a @remote type

// DiscoveryQuery is a query declared with @discovery.
type DiscoveryQuery struct {
	// Name is the field of Query that declares it, and Text the query.
	Name, Text string
	// Args are its variables given by the field's arguments, and Claims those
	// given by the caller's token, each by the name they share.
	Args, Claims []string
	// Root is the response name of the query's one field, whose answer is a list.
	Root string
	// Returns is the name of the type its field of Query returns a list of.
	Returns string
	// EverywhereClaim and Everywhere say, of a query run in every tenant, which claim
	// of the caller's token admits to it and with which values. Both are empty for a
	// query run where its caller is found.
	EverywhereClaim string
	Everywhere      []string
	// OnlyClaim and Only say, of a query run where its caller is found, which claim of
	// the caller's token admits to it and with which values. Both are empty for a query
	// that answers anyone found.
	OnlyClaim string
	Only      []string
}

// Refuses reports whether a query that answers only some of the callers found is not
// for a caller with these verified claims. A claim that is absent, empty or not a
// string is refused.
func (dq *DiscoveryQuery) Refuses(claims map[string]interface{}) bool {
	if dq == nil || dq.OnlyClaim == "" {
		return false
	}
	held, ok := claims[dq.OnlyClaim].(string)
	if !ok || held == "" {
		return true
	}
	for _, v := range dq.Only {
		if v == held {
			return false
		}
	}
	return true
}

// RunsEverywhere reports whether the query is run in every tenant, for the callers
// its declaration lists.
func (dq *DiscoveryQuery) RunsEverywhere() bool {
	return dq != nil && dq.EverywhereClaim != ""
}

// Admits reports whether a caller with these verified claims is one a query run in
// every tenant is for. A claim that is absent, empty or not a string admits nobody.
func (dq *DiscoveryQuery) Admits(claims map[string]interface{}) bool {
	if !dq.RunsEverywhere() {
		return false
	}
	held, ok := claims[dq.EverywhereClaim].(string)
	if !ok || held == "" {
		return false
	}
	for _, v := range dq.Everywhere {
		if v == held {
			return true
		}
	}
	return false
}

func (s *schema) DiscoveryQuery(name string) *DiscoveryQuery {
	if s == nil {
		return nil
	}
	return s.discoveryQueries[name]
}

// discoveryQueries reads and checks every query declared with @discovery.
func discoveryQueries(sch *schema) (map[string]*DiscoveryQuery, error) {
	if sch.schema.Query == nil {
		return nil, nil
	}
	var errs gqlerror.List
	out := make(map[string]*DiscoveryQuery)
	for _, fld := range sch.schema.Query.Fields {
		dir := fld.Directives.ForName(discoveryDirective)
		if dir == nil {
			continue
		}
		dq, err := parseDiscoveryQuery(sch, fld, dir)
		if err != nil {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position, "Type Query; Field %s: @discovery: %s", fld.Name, err.Message))
			continue
		}
		out[fld.Name] = dq
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return out, nil
}

func parseDiscoveryQuery(sch *schema, fld *ast.FieldDefinition, dir *ast.Directive) (*DiscoveryQuery, *gqlerror.Error) {
	text := dir.Arguments.ForName("query").Value.Raw
	doc, gqlErr := parser.ParseQuery(&ast.Source{Input: text})
	if gqlErr != nil {
		return nil, gqlerror.Errorf("the query does not parse [reason : %s]", gqlErr.Message)
	}
	if len(doc.Operations) != 1 || doc.Operations[0].Operation != ast.Query || len(doc.Operations[0].SelectionSet) != 1 {
		return nil, gqlerror.Errorf("it is one query with one field at its root")
	}
	if list := validator.Validate(sch.schema, doc, nil); len(list) != 0 {
		return nil, gqlerror.Errorf("the query is not valid [reason : %s]", list[0].Message)
	}
	op := doc.Operations[0]
	root, ok := op.SelectionSet[0].(*ast.Field)
	if !ok || root.Definition == nil {
		return nil, gqlerror.Errorf("it is one query with one field at its root")
	}
	of := sch.schema.Types[root.Definition.Type.Name()]
	if !strings.HasPrefix(root.Name, "query") || root.Definition.Type.Elem == nil || of == nil ||
		(of.Kind != ast.Object && of.Kind != ast.Interface) || of.Directives.ForName(remoteDirective) != nil {
		return nil, gqlerror.Errorf("its root is a query of the records of a stored type (query<Type>), found %s", root.Name)
	}
	if planeOf(sch.schema, of) == PlaneControl {
		return nil, gqlerror.Errorf("it reads the tenants, and %s is in the control plane, which a caller reads without it", of.Name)
	}

	dq := &DiscoveryQuery{Name: fld.Name, Text: text, Root: root.Name}
	if root.Alias != "" {
		dq.Root = root.Alias
	}
	for _, v := range op.VariableDefinitions {
		if arg := fld.Arguments.ForName(v.Variable); arg != nil {
			if arg.Type.String() != v.Type.String() {
				return nil, gqlerror.Errorf("the variable $%s is %s and the argument %s is %s: they are the same thing and must be declared alike",
					v.Variable, v.Type.String(), arg.Name, arg.Type.String())
			}
			dq.Args = append(dq.Args, v.Variable)
			continue
		}
		// what is not an argument is a claim of the caller's token
		if name := v.Type.Name(); name != "String" {
			return nil, gqlerror.Errorf("the variable $%s is not an argument of the field, so it is a claim of the caller's token, "+
				"and a claim is a String or a list of them", v.Variable)
		}
		dq.Claims = append(dq.Claims, v.Variable)
	}
	for _, arg := range fld.Arguments {
		if op.VariableDefinitions.ForName(arg.Name) == nil {
			return nil, gqlerror.Errorf("the argument %s is not a variable of the query", arg.Name)
		}
	}
	sort.Strings(dq.Args)
	sort.Strings(dq.Claims)

	// the arguments are checked where the directive is (discoveryDirectiveValidation):
	// a claim comes with the values of one of the two lists
	values := func(name string) []string {
		var out []string
		if list := dir.Arguments.ForName(name); list != nil && list.Value != nil {
			for _, v := range list.Value.Children {
				if v.Value != nil {
					out = append(out, v.Value.Raw)
				}
			}
		}
		return out
	}
	if claim := dir.Arguments.ForName("claim"); claim != nil && claim.Value != nil {
		if only := values("only"); len(only) > 0 {
			dq.OnlyClaim, dq.Only = strings.TrimSpace(claim.Value.Raw), only
		} else {
			dq.EverywhereClaim, dq.Everywhere = strings.TrimSpace(claim.Value.Raw), values("everywhere")
		}
	}
	if !dq.RunsEverywhere() && !anchored(sch.schema, of, root, false, dq.Claims) {
		return nil, gqlerror.Errorf("it is not anchored to the caller: it must require a record whose @foundBy field equals the claim " +
			"that field is found by ({ field: { eq: $claim } }), in its own filter or in the filter of a selection @cascade requires")
	}

	// what it answers with: a list of a @remote type, every field of which the query produces
	ret := sch.schema.Types[fld.Type.Name()]
	if fld.Type.Elem == nil || ret == nil || ret.Kind != ast.Object || ret.Directives.ForName(remoteDirective) == nil {
		return nil, gqlerror.Errorf("its field returns a list of a @remote type, which says what a caller may take of the answer")
	}
	if err := produces(sch.schema, ret, root.SelectionSet, ret.Name); err != nil {
		return nil, err
	}
	dq.Returns = ret.Name
	return dq, nil
}

// anchored reports whether the selection f, of records of typ, requires a record
// that names the caller: a filter on f that tests a @foundBy field against its own
// claim, or a selection under f that @cascade requires and that is anchored itself.
// required is true once a bare @cascade above f requires everything under it.
func anchored(sch *ast.Schema, typ *ast.Definition, f *ast.Field, required bool, claims []string) bool {
	if typ == nil {
		return false
	}
	if arg := f.Arguments.ForName("filter"); arg != nil && filterAnchors(typ, arg.Value, claims) {
		return true
	}
	all, named := required, map[string]bool{}
	if c := f.Directives.ForName(cascadeDirective); c != nil {
		fields := c.Arguments.ForName(cascadeArg)
		if fields == nil || fields.Value == nil || len(fields.Value.Children) == 0 {
			all = true
		} else {
			for _, n := range fields.Value.Children {
				named[n.Value.Raw] = true
			}
		}
	}
	for _, sel := range f.SelectionSet {
		child, ok := sel.(*ast.Field)
		if !ok || child.Definition == nil || !(all || named[child.Name]) {
			continue
		}
		if anchored(sch, sch.Types[child.Definition.Type.Name()], child, all, claims) {
			return true
		}
	}
	return false
}

// filterAnchors reports whether a filter on records of typ requires a @foundBy field
// to equal the claim it is found by. Only what the filter requires outright counts:
// its own keys and those under `and`.
func filterAnchors(typ *ast.Definition, filter *ast.Value, claims []string) bool {
	if filter == nil {
		return false
	}
	if filter.Kind == ast.ListValue {
		for _, c := range filter.Children {
			if filterAnchors(typ, c.Value, claims) {
				return true
			}
		}
		return false
	}
	for _, c := range filter.Children {
		if c.Name == "and" {
			if filterAnchors(typ, c.Value, claims) {
				return true
			}
			continue
		}
		fd := typ.Fields.ForName(c.Name)
		if fd == nil || c.Value == nil {
			continue
		}
		by := fd.Directives.ForName(foundByDirective)
		if by == nil || by.Arguments.ForName("claim") == nil {
			continue
		}
		claim := by.Arguments.ForName("claim").Value.Raw
		isClaim := false
		for _, name := range claims {
			isClaim = isClaim || name == claim
		}
		if eq := c.Value.Children.ForName("eq"); isClaim && eq != nil && eq.Kind == ast.Variable && eq.Raw == claim {
			return true
		}
	}
	return false
}

// produces checks that a selection gives every field of the @remote type ret, under
// the field's own name, and the same for the @remote types under it.
func produces(sch *ast.Schema, ret *ast.Definition, sels ast.SelectionSet, path string) *gqlerror.Error {
	got := make(map[string]*ast.Field)
	for _, sel := range sels {
		if f, ok := sel.(*ast.Field); ok {
			name := f.Alias
			if name == "" {
				name = f.Name
			}
			got[name] = f
		}
	}
	for _, want := range ret.Fields {
		if strings.HasPrefix(want.Name, "__") {
			continue
		}
		f := got[want.Name]
		if f == nil || f.Definition == nil {
			return gqlerror.Errorf("the query does not produce %s.%s, which its answer declares", path, want.Name)
		}
		if (want.Type.Elem != nil) != (f.Definition.Type.Elem != nil) {
			return gqlerror.Errorf("%s.%s is declared %s and the query produces %s", path, want.Name, want.Type.String(), f.Definition.Type.String())
		}
		under := sch.Types[want.Type.Name()]
		if under != nil && under.Kind == ast.Object {
			if under.Directives.ForName(remoteDirective) == nil {
				return gqlerror.Errorf("%s.%s is of type %s, which is not a @remote type", path, want.Name, under.Name)
			}
			if err := produces(sch, under, f.SelectionSet, path+"."+want.Name); err != nil {
				return err
			}
		}
	}
	return nil
}
