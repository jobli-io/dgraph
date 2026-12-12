/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"

	"github.com/dgraph-io/dgraph/v25/x"
)

// Restrict.
//
// @restrictDelete on an edge says that a node of this type is not deleted while the edge
// holds anything: the nodes at the other end depend on it, and the caller moves them off
// it first. It is one of the things a delete can do along an edge:
//
//	@cascadeDelete              the node at the other end is deleted with this one
//	@cascadeDelete(soft: true)  it is soft-deleted, restored and deleted with this one
//	@restrictDelete             this node is not deleted while the other refers to it
//	(nothing)                   the edge is removed and the other node is left
//
// It holds for the node a delete names. A node removed because its owner was (a cascade)
// goes with its owner whatever refers to it. The resolver is in resolve/restrict_delete.go.

// RestrictDeleteFields returns the edges of this type marked @restrictDelete, its own and
// those of the interfaces it implements.
func (t *astType) RestrictDeleteFields() []FieldDefinition {
	var result []FieldDefinition
	if t == nil || t.inSchema == nil {
		return result
	}
	typeDef := t.inSchema.schema.Types[t.Name()]
	if typeDef == nil {
		return result
	}
	seen := map[string]bool{}
	for _, fd := range typeDef.Fields {
		if fd.Directives.ForName(restrictDeleteDirective) != nil {
			seen[fd.Name] = true
			result = append(result, &fieldDefinition{
				fieldDef:        fd,
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
				parentType:      t,
			})
		}
	}
	// The directive may be on the interface's field only.
	for _, ifaceName := range typeDef.Interfaces {
		ifaceDef := t.inSchema.schema.Types[ifaceName]
		if ifaceDef == nil {
			continue
		}
		for _, fd := range ifaceDef.Fields {
			if seen[fd.Name] || fd.Directives.ForName(restrictDeleteDirective) == nil {
				continue
			}
			seen[fd.Name] = true
			result = append(result, &fieldDefinition{
				fieldDef:        fd,
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
				parentType: &astType{
					typ:             &ast.Type{NamedType: ifaceName},
					inSchema:        t.inSchema,
					dgraphPredicate: t.dgraphPredicate,
				},
			})
		}
	}
	// The edge by which a soft delete unit holds its records is held the same way,
	// marked or not: a unit deleted while it holds records would leave them in the Trash
	// with no unit, where no restore or delete of a unit would find them again.
	for _, member := range t.SoftUnitMembers() {
		cfg := member.SoftDelete()
		if cfg == nil || cfg.Unit == "" {
			continue
		}
		unit := member.Field(cfg.Unit)
		if unit == nil || unit.Inverse() == nil || seen[unit.Inverse().Name()] {
			continue
		}
		fd := typeDef.Fields.ForName(unit.Inverse().Name())
		if fd == nil {
			continue
		}
		seen[fd.Name] = true
		result = append(result, &fieldDefinition{
			fieldDef:        fd,
			inSchema:        t.inSchema,
			dgraphPredicate: t.dgraphPredicate,
			parentType:      t,
		})
	}
	return result
}

// restrictDeleteDirectiveValidation validates the @restrictDelete directive.
func restrictDeleteDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	refuse := func(format string, args ...interface{}) gqlerror.List {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @restrictDelete "+format,
			append([]interface{}{typ.Name, field.Name}, args...)...)}
	}
	if typ.Directives.ForName(remoteDirective) != nil {
		return refuse("cannot be used on a @remote type")
	}
	target := sch.Types[field.Type.Name()]
	if isScalar(field.Type.Name()) || target == nil ||
		(target.Kind != ast.Object && target.Kind != ast.Interface) {
		return refuse("can only be used on an edge to a type or an interface, not %s", field.Type.Name())
	}
	if field.Directives.ForName(customDirective) != nil || field.Directives.ForName(lambdaDirective) != nil {
		return refuse("cannot be used on a @custom or @lambda field")
	}
	if field.Directives.ForName(cascadeDeleteDirective) != nil {
		return refuse("cannot be used with @cascadeDelete: a delete either takes the node " +
			"at the other end or is refused because of it")
	}
	return nil
}
