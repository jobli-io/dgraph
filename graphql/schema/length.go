/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
)

// lengthDirective bounds how long a String value may be, in characters (Unicode code points,
// not bytes). It is declared where the schema author knows the field:
//
//	extend schema @length(max: 1000)       # every String field that says nothing else
//	interface Note @length(max: 10000)     # the String fields of a type or interface
//	  text: String @length(max: 65535)     # one field; on a list, each item
//
// The nearest declaration decides: the field, then its type, then the interface that declares
// the field, then the schema. The limit is settled once, when
// the schema is loaded: every String field it reaches carries @length(max:) in the generated
// schema, and its description ends with one sentence that says the limit, so that a client
// reading the schema (introspection, an MCP tool, generated types) sees it.
//
// An add or update whose value is longer is refused before anything is written, with the
// field, the limit and the length in the message.
const lengthDirective = "length"

const lengthMaxArg = "max"

// lengthSentence is how a limit is told in a field's description. One wording for every field,
// so that a client can read it and an integrator can search for it.
func lengthSentence(max int, list bool) string {
	if list {
		return fmt.Sprintf("Maximum length of each item: %d characters.", max)
	}
	return fmt.Sprintf("Maximum length: %d characters.", max)
}

// lengthOf reads the max of a @length directive. ok is false when there is no directive.
func lengthOf(dir *ast.Directive) (max int, ok bool, err *gqlerror.Error) {
	if dir == nil {
		return 0, false, nil
	}
	arg := dir.Arguments.ForName(lengthMaxArg)
	if arg == nil || arg.Value == nil || arg.Value.Kind != ast.IntValue {
		return 0, false, gqlerror.ErrorPosf(dir.Position,
			"@length needs max: a whole number of characters")
	}
	n, convErr := strconv.Atoi(arg.Value.Raw)
	if convErr != nil || n < 1 {
		return 0, false, gqlerror.ErrorPosf(dir.Position,
			"@length(max: %s): max must be a whole number of at least 1", arg.Value.Raw)
	}
	return n, true, nil
}

// isStringField says whether a field holds text: String or a list of String.
func isStringField(fld *ast.FieldDefinition) (ok bool, list bool) {
	if fld.Type == nil {
		return false, false
	}
	if fld.Type.Elem != nil {
		return fld.Type.Elem.NamedType == "String", true
	}
	return fld.Type.NamedType == "String", false
}

// applyLengthLimits settles the limit of every String field of the document, after interfaces
// have been expanded into the types that implement them, and before the schema is completed
// (so that the inputs generated from a field carry its description).
func applyLengthLimits(doc *ast.SchemaDocument) *gqlerror.Error {
	schemaMax := 0
	declared := func(dirs ast.DirectiveList) *gqlerror.Error {
		for _, dir := range dirs {
			if dir.Name != lengthDirective {
				continue
			}
			n, _, err := lengthOf(dir)
			if err != nil {
				return err
			}
			if schemaMax != 0 && schemaMax != n {
				return gqlerror.ErrorPosf(dir.Position,
					"@length is declared on the schema more than once, with %d and %d", schemaMax, n)
			}
			schemaMax = n
		}
		return nil
	}
	for _, s := range doc.Schema {
		if err := declared(s.Directives); err != nil {
			return err
		}
	}
	for _, s := range doc.SchemaExtension {
		if err := declared(s.Directives); err != nil {
			return err
		}
	}

	byName := make(map[string]*ast.Definition, len(doc.Definitions))
	for _, defn := range doc.Definitions {
		byName[defn.Name] = defn
	}
	// typeMax is the limit a type or interface declares for its String fields; for a field a
	// type has from an interface, the interface's when the type declares none.
	typeMax := func(defn *ast.Definition, field string) (int, *gqlerror.Error) {
		n, ok, err := lengthOf(defn.Directives.ForName(lengthDirective))
		if err != nil || ok {
			return n, err
		}
		for _, name := range defn.Interfaces {
			if iface := byName[name]; iface != nil && iface.Fields.ForName(field) != nil {
				n, _, err := lengthOf(iface.Directives.ForName(lengthDirective))
				return n, err
			}
		}
		return 0, nil
	}

	for _, defn := range doc.Definitions {
		if defn.BuiltIn || (defn.Kind != ast.Object && defn.Kind != ast.Interface) {
			continue
		}
		if isQueryOrMutation(defn.Name) || defn.Name == "Subscription" {
			continue
		}
		remote := defn.Directives.ForName(remoteDirective) != nil
		for _, fld := range defn.Fields {
			text, list := isStringField(fld)
			own := fld.Directives.ForName(lengthDirective)
			n, ok, err := lengthOf(own)
			if err != nil {
				return err
			}
			if ok && !text {
				return gqlerror.ErrorPosf(own.Position,
					"Type %s; Field %s: @length can only be used on a String or [String] field, not %s",
					defn.Name, fld.Name, fld.Type.String())
			}
			if ok && (remote || hasCustomOrLambda(fld)) {
				return gqlerror.ErrorPosf(own.Position,
					"Type %s; Field %s: @length cannot be used on a field that is not stored "+
						"(@remote, @custom or @lambda)", defn.Name, fld.Name)
			}
			if !text || remote || hasCustomOrLambda(fld) {
				continue
			}
			if !ok {
				ofType, err := typeMax(defn, fld.Name)
				if err != nil {
					return err
				}
				switch {
				case ofType > 0:
					n = ofType
				case schemaMax > 0:
					n = schemaMax
				default:
					continue
				}
				// the settled limit travels with the field into the generated schema
				fld.Directives = append(fld.Directives, &ast.Directive{
					Name: lengthDirective,
					Arguments: ast.ArgumentList{{
						Name:  lengthMaxArg,
						Value: &ast.Value{Kind: ast.IntValue, Raw: strconv.Itoa(n)},
					}},
					Location: ast.LocationFieldDefinition,
					Position: fld.Position,
				})
			}
			fld.Description = withLengthSentence(fld.Description, n, list)
		}
	}
	return nil
}

// withLengthSentence ends a description with the limit's sentence, once.
func withLengthSentence(desc string, max int, list bool) string {
	sentence := lengthSentence(max, list)
	desc = strings.TrimRight(desc, " \t\n")
	if strings.HasSuffix(desc, sentence) {
		return desc
	}
	if desc == "" {
		return sentence
	}
	return desc + "\n\n" + sentence
}

// MaxLength is the most characters the field's value (or each item of a list) may hold;
// 0 when it has no limit.
func (fd *fieldDefinition) MaxLength() int {
	if fd.fieldDef == nil {
		return 0
	}
	dir := fd.fieldDef.Directives.ForName(lengthDirective)
	if dir == nil {
		return 0
	}
	arg := dir.Arguments.ForName(lengthMaxArg)
	if arg == nil || arg.Value == nil {
		return 0
	}
	n, _ := strconv.Atoi(arg.Value.Raw)
	return n
}

// TooLong says why a value written to a field of the given limit is refused, or "" when it is
// not. A list is checked item by item. Characters are counted as Unicode code points; a string
// no longer in bytes than the limit is within it without being counted.
func TooLong(field string, max int, value interface{}) string {
	if max <= 0 {
		return ""
	}
	check := func(s string, item int) string {
		if len(s) <= max {
			return ""
		}
		n := utf8.RuneCountInString(s)
		if n <= max {
			return ""
		}
		if item >= 0 {
			return fmt.Sprintf("Field %s: item %d is %d characters long, more than the %d allowed",
				field, item+1, n, max)
		}
		return fmt.Sprintf("Field %s is %d characters long, more than the %d allowed", field, n, max)
	}
	switch v := value.(type) {
	case string:
		return check(v, -1)
	case []interface{}:
		for i, item := range v {
			if s, ok := item.(string); ok {
				if why := check(s, i); why != "" {
					return why
				}
			}
		}
	case []string:
		for i, s := range v {
			if why := check(s, i); why != "" {
				return why
			}
		}
	}
	return ""
}
