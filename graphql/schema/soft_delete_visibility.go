/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"fmt"
	"sort"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
)

// What a soft delete hides. A type that declares a flag (@softDelete(flag: ...)) leaves
// its flagged records out of every query: of the type, of an interface it implements, and
// of every edge that leads to it. The schema writes no rule for it.
//
// A request sees the flagged records when it says so, in this order:
//
//  1. the operation's own directive, @includeDeleted (or @includeDeleted(enabled: false)
//     to leave them out whatever the token says);
//  2. else the claim the declaration names (includeClaim), true in the caller's token;
//  3. else not.
//
// The answer is worked out once for a request (resolve/soft_delete_visibility.go) and
// handed to the rules as IncludeFlaggedVar, a variable no token can set.
//
// The test is compiled as a rule of the declaring type is: one node, ANDed last into
// the query rules of each type the declaration holds for. That keeps what a rule on the
// declaring interface gave before: an edge marked @bypassAuth shows flagged records
// unless it excepts the declaring type (@bypassAuth(except: ["<type>"])), and a cascade
// does not escape it. What it compiles to is the index test itself, of records of the
// type, on the query's own filter where the type has no other rule left for the caller
// (resolve/plan_inline.go).

// IncludeFlaggedVar is the auth variable that is true for a request that sees flagged
// records. It is under DerivedPrefix: whatever a token says under that name is dropped.
const IncludeFlaggedVar = authorization.DerivedPrefix + "includeDeleted"

// softDeleteFlagOwners returns the definitions whose own @softDelete names a flag, in
// name order, with the flag's field name.
func softDeleteFlagOwners(sch *ast.Schema) []*ast.Definition {
	var out []*ast.Definition
	for _, def := range sch.Types {
		if def.Kind != ast.Object && def.Kind != ast.Interface {
			continue
		}
		if ownSoftDeleteArg(def, "flag") != "" {
			out = append(out, def)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func ownSoftDeleteArg(def *ast.Definition, name string) string {
	dir := def.Directives.ForName(softDeleteDirective)
	if dir == nil {
		return ""
	}
	if a := dir.Arguments.ForName(name); a != nil && a.Value != nil {
		return a.Value.Raw
	}
	return ""
}

// SoftDeleteIncludeClaims returns the claims the schema names as showing flagged
// records, in name order; hides says whether any type hides flagged records at all.
func (s *schema) SoftDeleteIncludeClaims() (claims []string, hides bool) {
	if s == nil || s.schema == nil {
		return nil, false
	}
	seen := map[string]bool{}
	for _, def := range s.schema.Types {
		if def.Kind != ast.Object && def.Kind != ast.Interface {
			continue
		}
		if ownSoftDeleteArg(def, "flag") != "" {
			hides = true
		}
		if c := ownSoftDeleteArg(def, "includeClaim"); c != "" && !seen[c] {
			seen[c] = true
			claims = append(claims, c)
		}
	}
	sort.Strings(claims)
	return claims, hides
}

// visibilityRule is the rule that leaves flagged records out, written for def:
//
//	or: [ { $<IncludeFlaggedVar>: { eq: true } }, query { query<def>(filter: { not: { <flag>: true } }) } ]
func visibilityRule(sch *schema, def *ast.Definition, flag string) (*RuleNode, error) {
	rule := fmt.Sprintf("query { query%s(filter: { not: { %s: true } }) { __typename } }", def.Name, flag)
	unflagged := &RuleNode{RuleTemplate: rule, Unflagged: sch.dgraphPredicate[def.Name][flag]}
	if err := gqlValidateRule(sch, def, rule, unflagged); err != nil {
		return nil, err
	}
	return &RuleNode{Or: []*RuleNode{
		{RBACRule: &RBACQuery{Variable: IncludeFlaggedVar, Operator: "eq", Operand: true}},
		unflagged,
	}}, nil
}

// mergeSoftDeleteVisibility ANDs, into the query rules of every concrete type a flag is
// declared for, the rule that leaves its flagged records out. The rule is written for
// the declaring definition, as a rule on an interface is, and carries its name
// (CascadeRootType), so that @bypassAuth(except: [...]) can keep it by that name. Where
// the declaring definition has no query of its own to write the rule with, it is written
// for each type.
func mergeSoftDeleteVisibility(sch *schema, authRules map[string]*TypeAuth) error {
	s := sch.schema
	var errs error
	for _, owner := range softDeleteFlagOwners(s) {
		flag := ownSoftDeleteArg(owner, "flag")
		shared, sharedErr := visibilityRule(sch, owner, flag)
		names := make([]string, 0, len(s.Types))
		for name := range s.Types {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			typ := s.Types[name]
			if typ.Kind != ast.Object {
				continue
			}
			holds := typ == owner
			for _, iface := range typ.Interfaces {
				holds = holds || iface == owner.Name
			}
			if !holds {
				continue
			}
			rule := shared
			if sharedErr != nil {
				var err error
				if rule, err = visibilityRule(sch, typ, flag); err != nil {
					errs = AppendGQLErrs(errs, gqlerror.ErrorPosf(owner.Position,
						"Type %s; @softDelete(flag: %q) cannot leave flagged records out of a query of %s: "+
							"neither %s nor %s has a query to filter by the flag (%s).",
						owner.Name, flag, typ.Name, owner.Name, typ.Name, err.Error()))
					continue
				}
			}
			ta := authRules[typeName(typ)]
			if ta == nil {
				ta = &TypeAuth{Fields: make(map[string]*AuthContainer)}
				authRules[typeName(typ)] = ta
			}
			mine := cloneWithCascadeRootType(&AuthContainer{Query: rule}, owner.Name)
			for _, leaf := range mine.Query.Or {
				if leaf.Unflagged != "" {
					leaf.UnflaggedType = typeName(typ)
				}
			}
			ta.Rules = mergeAuthRules(ta.Rules, mine, mergeAuthNodeWithAnd)
		}
	}
	return errs
}
