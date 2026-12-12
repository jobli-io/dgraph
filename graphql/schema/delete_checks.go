/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"sort"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
	"github.com/dgraph-io/gqlparser/v2/parser"
	"github.com/dgraph-io/gqlparser/v2/validator"

	"github.com/dgraph-io/dgraph/v25/x"
)

// RequiredReferences reads a schema as a load does, as far as the validations, and
// returns what requiredReferenceErrors finds in it, a line each, sorted. It is for
// tools: it does not say whether the schema loads.
func RequiredReferences(text string) ([]string, error) {
	doc, gqlErr := parser.ParseSchemas(validator.Prelude, &ast.Source{Input: text})
	if gqlErr != nil {
		return nil, gqlErr
	}
	var names []string
	for _, defn := range doc.Definitions {
		if !defn.BuiltIn {
			names = append(names, defn.Name)
		}
	}
	if gqlErr = expandSchema(doc); gqlErr != nil {
		return nil, gqlErr
	}
	sch, gqlErr := validator.ValidateSchemaDocument(doc)
	if gqlErr != nil {
		return nil, gqlErr
	}
	var lines []string
	for _, e := range requiredReferenceErrors(sch, names) {
		lines = append(lines, e.Message)
	}
	sort.Strings(lines)
	return lines, nil
}

// requiredReferenceErrors lists the required references a delete can leave pointing at
// nothing: a field `f: U!` on a type T, where a U can be deleted on its own and nothing
// then removes the T or refuses the delete. The T is left without a value for a field
// that must have one, and every query that asks for the field fails on it.
//
// A reference is safe when the type at the other end has the inverse of the field and
// marks it @cascadeDelete (the T goes with the U) or @restrictDelete (the U stays while a
// T refers to it). A target with no delete mutation of its own is not looked at: it goes
// only with an owner, and whether the holder goes with the same owner is not worked out
// here.
//
// It is not among the validations a schema is held to when it is loaded: a schema has to
// be clear of these before it can be.
func requiredReferenceErrors(sch *ast.Schema, definitions []string) gqlerror.List {
	var errs gqlerror.List
	reported := map[string]bool{}
	for _, name := range definitions {
		holder := sch.Types[name]
		if holder == nil || holder.Kind != ast.Object || holder.Directives.ForName(remoteDirective) != nil {
			continue
		}
		// the root types hold no nodes
		if holder.Name == "Query" || holder.Name == "Mutation" || holder.Name == "Subscription" {
			continue
		}
		for _, f := range holder.Fields {
			// required, and one: a list is not left without a value
			if f.Type == nil || !f.Type.NonNull || f.Type.Elem != nil {
				continue
			}
			target := sch.Types[f.Type.NamedType]
			if target == nil || target.BuiltIn || (target.Kind != ast.Object && target.Kind != ast.Interface) ||
				target.Directives.ForName(remoteDirective) != nil {
				continue
			}
			if f.Directives.ForName(customDirective) != nil || f.Directives.ForName(lambdaDirective) != nil {
				continue
			}
			declared := declaringType(sch, holder, f.Name)
			for _, removed := range concreteTypes(sch, target) {
				if !deletedOnItsOwn(sch, removed) {
					continue
				}
				// Where each tenant has a partition, the delete of the tenant's record
				// removes nothing itself: the partition is dropped whole, and no holder
				// is left in it (graphql/resolve/partition_trash.go).
				if x.PartitionNamespacesEnabled() && removed.Directives.ForName(tenantDirective) != nil &&
					softDeleteArgs(sch, removed) != nil {
					continue
				}
				back := inverseField(sch, holder, f, removed)
				if back != nil && (back.Directives.ForName(cascadeDeleteDirective) != nil ||
					back.Directives.ForName(restrictDeleteDirective) != nil) {
					continue
				}
				// A field an interface declares is told once where no implementing type's
				// reference has an inverse. Where one has, the inverse is that type's own,
				// so it is told for that type.
				named, key := declared, declared+"."+f.Name+">"+removed.Name
				why := removed.Name + " has no field that is its inverse"
				if back != nil {
					named, key = holder.Name, holder.Name+"."+f.Name+">"+removed.Name
					why = "its inverse " + removed.Name + "." + back.Name +
						" is neither @cascadeDelete nor @restrictDelete"
				}
				if reported[key] {
					continue
				}
				reported[key] = true

				// a field the engine adds to a type has no place in the text
				at := f.Position
				if at == nil {
					at = holder.Position
				}
				errs = append(errs, gqlerror.ErrorPosf(at,
					"Type %s; Field %s: is required, and a %s can be deleted while the %s that refers to it "+
						"stays, with nothing in the field: %s. Mark the inverse @cascadeDelete or "+
						"@restrictDelete, or make the field optional.",
					named, f.Name, removed.Name, named, why))
			}
		}
	}
	return errs
}

// declaringType returns the interface of typ that declares the field, or typ itself.
func declaringType(sch *ast.Schema, typ *ast.Definition, field string) string {
	for _, name := range typ.Interfaces {
		if iface := sch.Types[name]; iface != nil && iface.Fields.ForName(field) != nil {
			return name
		}
	}
	return typ.Name
}

// concreteTypes returns the stored types a reference to typ can point at.
func concreteTypes(sch *ast.Schema, typ *ast.Definition) []*ast.Definition {
	if typ.Kind == ast.Object {
		return []*ast.Definition{typ}
	}
	var types []*ast.Definition
	for _, t := range sch.GetPossibleTypes(typ) {
		if t.Kind == ast.Object && t.Directives.ForName(remoteDirective) == nil {
			types = append(types, t)
		}
	}
	return types
}

// deletedOnItsOwn says whether a node of typ can be named by a delete mutation: the
// type's own, or that of an interface it implements.
func deletedOnItsOwn(sch *ast.Schema, typ *ast.Definition) bool {
	if parseGenerateDirectiveParams(typ).generateDeleteMutation {
		return true
	}
	for _, name := range typ.Interfaces {
		if iface := sch.Types[name]; iface != nil && parseGenerateDirectiveParams(iface).generateDeleteMutation {
			return true
		}
	}
	return false
}

// inverseField returns the field of other that is the inverse of holder's field f, named
// by @hasInverse at either end.
func inverseField(sch *ast.Schema, holder *ast.Definition, f *ast.FieldDefinition,
	other *ast.Definition) *ast.FieldDefinition {

	if dir := f.Directives.ForName(inverseDirective); dir != nil {
		if arg := dir.Arguments.ForName(inverseArg); arg != nil && arg.Value != nil {
			return other.Fields.ForName(arg.Value.Raw)
		}
	}
	for _, back := range other.Fields {
		dir := back.Directives.ForName(inverseDirective)
		if dir == nil {
			continue
		}
		arg := dir.Arguments.ForName(inverseArg)
		if arg == nil || arg.Value == nil || arg.Value.Raw != f.Name {
			continue
		}
		// the field must point back at the holder, or at an interface the holder implements
		if to := back.Type.Name(); to == holder.Name || implementsNamed(holder, to) {
			return back
		}
	}
	return nil
}

func implementsNamed(typ *ast.Definition, iface string) bool {
	for _, name := range typ.Interfaces {
		if name == iface {
			return true
		}
	}
	return false
}
