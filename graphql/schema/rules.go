/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
	"github.com/dgraph-io/gqlparser/v2/parser"
	"github.com/dgraph-io/gqlparser/v2/validator"
	"github.com/expr-lang/expr"
	"gopkg.in/yaml.v3"
)

const (
	baseRules         = -2
	listCoercionRules = -1
)

func init() {
	schemaDocValidations = append(schemaDocValidations, typeNameValidation,
		customQueryNameValidation, customMutationNameValidation)
	defnValidations = append(defnValidations, dataTypeCheck, nameCheck, directiveLocationCheck)

	schemaValidations = append(schemaValidations, dgraphDirectivePredicateValidation,
		tenantDirectiveValidation, scopeDirectiveValidation, softDeleteDirectiveValidation)
	typeValidations = append(typeValidations, idCountCheck, dgraphDirectiveTypeValidation,
		passwordDirectiveValidation, conflictingDirectiveValidation, nonIdFieldsCheck,
		remoteTypeValidation, generateDirectiveValidation, apolloKeyValidation,
		apolloExtendsValidation, lambdaOnMutateValidation, postValidateDirectiveValidation,
		referenceScopeDirectiveValidation, accessDirectiveValidation,
		validateInterfacePolicy, validateTypeDirectiveValidation)
	fieldValidations = append(fieldValidations, listValidityCheck, fieldArgumentCheck,
		fieldNameCheck, isValidFieldForList, hasAuthDirective, fieldDirectiveCheck)

	validator.AddRuleWithOrder("Check variable type is correct", baseRules, variableTypeCheck)
	validator.AddRuleWithOrder("Check arguments of cascade directive", baseRules, directiveArgumentsCheck)
	validator.AddRuleWithOrder("Check range for Int type", baseRules, intRangeCheck)
	validator.AddRuleWithOrder("Check filter functions", baseRules, filterCheck)
	validator.AddRuleWithOrder("Check memberTypes not nested in and/or/not", baseRules, memberTypesCheck)
	validator.AddRuleWithOrder("Check groupBy query arguments", baseRules, groupByArgumentsCheck)
	// Graphql accept both single object and array of objects as value when the schema is defined
	// as an array. listInputCoercion changes the value to array if the single object is provided.
	// Changing the value can mess up with the other data validation rules hence we are setting
	// up the order to a high value so that it will be executed last.
	validator.AddRuleWithOrder("Input Coercion to List", listCoercionRules, listInputCoercion)

}

func dgraphDirectivePredicateValidation(gqlSch *ast.Schema, definitions []string) gqlerror.List {
	var errs []*gqlerror.Error

	type pred struct {
		name       string
		parentName string
		typ        string
		position   *ast.Position
		isId       bool
		isSecret   bool
	}

	preds := make(map[string]pred)
	interfacePreds := make(map[string]map[string]bool)

	secretError := func(secretPred, newPred pred) *gqlerror.Error {
		return gqlerror.ErrorPosf(newPred.position,
			"Type %s; Field %s: has the @dgraph predicate, but that conflicts with type %s "+
				"@secret directive on the same predicate. @secret predicates are stored encrypted"+
				" and so the same predicate can't be used as a %s.", newPred.parentName,
			newPred.name, secretPred.parentName, newPred.typ)
	}

	typeError := func(existingPred, newPred pred) *gqlerror.Error {
		return gqlerror.ErrorPosf(newPred.position,
			"Type %s; Field %s: has type %s, which is different to type %s; field %s, which has "+
				"the same @dgraph directive but type %s. These fields must have either the same "+
				"GraphQL types, or use different Dgraph predicates.", newPred.parentName,
			newPred.name, newPred.typ, existingPred.parentName, existingPred.name,
			existingPred.typ)
	}

	idError := func(idPred, newPred pred) *gqlerror.Error {
		return gqlerror.ErrorPosf(newPred.position,
			"Type %s; Field %s: doesn't have @id directive, which conflicts with type %s; field "+
				"%s, which has the same @dgraph directive along with @id directive. Both these "+
				"fields must either use @id directive, or use different Dgraph predicates.",
			newPred.parentName, newPred.name, idPred.parentName, idPred.name)
	}

	existingInterfaceFieldError := func(interfacePred, newPred pred) *gqlerror.Error {
		return gqlerror.ErrorPosf(newPred.position,
			"Type %s; Field %s: has the @dgraph directive, which conflicts with interface %s; "+
				"field %s, that this type implements. These fields must use different Dgraph "+
				"predicates.", newPred.parentName, newPred.name, interfacePred.parentName,
			interfacePred.name)
	}

	conflictingFieldsInImplementedInterfacesError := func(def *ast.Definition,
		interfaces []string, pred string) *gqlerror.Error {
		return gqlerror.ErrorPosf(def.Position,
			"Type %s; implements interfaces %v, all of which have fields with @dgraph predicate:"+
				" %s. These fields must use different Dgraph predicates.", def.Name, interfaces,
			pred)
	}

	checkExistingInterfaceFieldError := func(def *ast.Definition, existingPred, newPred pred) {
		for _, defName := range def.Interfaces {
			if existingPred.parentName == defName {
				errs = append(errs, existingInterfaceFieldError(existingPred, newPred))
			}
		}
	}

	checkConflictingFieldsInImplementedInterfacesError := func(typ *ast.Definition) {
		fieldsToReport := make(map[string][]string)
		interfaces := typ.Interfaces

		for i := range interfaces {
			intr1 := interfaces[i]
			interfacePreds1 := interfacePreds[intr1]
			for j := i + 1; j < len(interfaces); j++ {
				intr2 := interfaces[j]
				for fname := range interfacePreds[intr2] {
					if interfacePreds1[fname] {
						if len(fieldsToReport[fname]) == 0 {
							fieldsToReport[fname] = append(fieldsToReport[fname], intr1)
						}
						fieldsToReport[fname] = append(fieldsToReport[fname], intr2)
					}
				}
			}
		}

		for fname, interfaces := range fieldsToReport {
			errs = append(errs, conflictingFieldsInImplementedInterfacesError(typ, interfaces,
				fname))
		}
	}

	// make sure all the interfaces are validated before validating any concrete types
	// this is required when validating that a type if implements two interfaces, then none of the
	// fields in those interfaces has the same dgraph predicate
	var interfaces, concreteTypes []string
	for _, def := range definitions {
		if gqlSch.Types[def].Kind == ast.Interface {
			interfaces = append(interfaces, def)
		} else {
			concreteTypes = append(concreteTypes, def)
		}
	}
	definitions = append(interfaces, concreteTypes...)

	for _, key := range definitions {
		def := gqlSch.Types[key]
		switch def.Kind {
		case ast.Object, ast.Interface:
			typName := typeName(def)
			if def.Kind == ast.Interface {
				interfacePreds[def.Name] = make(map[string]bool)
			} else {
				checkConflictingFieldsInImplementedInterfacesError(def)
			}

			for _, f := range def.Fields {
				if f.Type.Name() == "ID" {
					continue
				}

				fname := fieldName(f, typName)
				// this field could have originally been defined in an interface that this type
				// implements. If we get a parent interface, that means this field gets validated
				// during the validation of that interface. So, no need to validate this field here.
				if parentInterface(gqlSch, def, f.Name) == nil {
					if def.Kind == ast.Interface {
						interfacePreds[def.Name][fname] = true
					}

					var prefix, suffix string
					if f.Type.Elem != nil {
						prefix = "["
						suffix = "]"
					}

					predTypStr := fmt.Sprintf("%s%s%s", prefix, f.Type.Name(), suffix)
					if f.Directives.ForName(orderedDirective) != nil {
						predTypStr = "stringvector"
					}
					thisPred := pred{
						name:       f.Name,
						parentName: def.Name,
						typ:        predTypStr,
						position:   f.Position,
						isId:       f.Directives.ForName(idDirective) != nil,
						isSecret:   false,
					}

					// Skip the checks related to same Dgraph predicates being used twice with
					// different types in case it is an inverse edge.
					if strings.HasPrefix(fname, "~") || strings.HasPrefix(fname, "<~") {
						continue
					}
					if pred, ok := preds[fname]; ok {
						if pred.isSecret {
							errs = append(errs, secretError(pred, thisPred))
						} else if thisPred.typ != pred.typ {
							errs = append(errs, typeError(pred, thisPred))
						}
						if pred.isId != thisPred.isId {
							if pred.isId {
								errs = append(errs, idError(pred, thisPred))
							} else {
								errs = append(errs, idError(thisPred, pred))
							}
						}
						if def.Kind == ast.Object {
							checkExistingInterfaceFieldError(def, pred, thisPred)
						}
					} else {
						preds[fname] = thisPred
					}
				}
			}

			pwdField := getPasswordField(def)
			if pwdField != nil {
				fname := fieldName(pwdField, typName)
				if getDgraphDirPredArg(pwdField) != nil && parentInterfaceForPwdField(gqlSch, def,
					pwdField.Name) == nil {
					thisPred := pred{
						name:       pwdField.Name,
						parentName: def.Name,
						typ:        pwdField.Type.Name(),
						position:   pwdField.Position,
						isId:       false,
						isSecret:   true,
					}

					if pred, ok := preds[fname]; ok {
						if thisPred.typ != pred.typ || !pred.isSecret {
							errs = append(errs, secretError(thisPred, pred))
						}
						if def.Kind == ast.Object {
							checkExistingInterfaceFieldError(def, pred, thisPred)
						}
					} else {
						preds[fname] = thisPred
					}
				}
			}
		}
	}

	return errs
}

// typeNameValidation checks that no user-defined type can have a name that may be
// statically/dynamically generated by us
func typeNameValidation(schema *ast.SchemaDocument) gqlerror.List {
	var errs []*gqlerror.Error
	forbiddenTypeNames := map[string]bool{
		// The static types that we define in schemaExtras
		"Int64":                true,
		"DateTime":             true,
		"DgraphIndex":          true,
		"AuthRule":             true,
		"HTTPMethod":           true,
		"Mode":                 true,
		"CustomHTTP":           true,
		"IntFilter":            true,
		"Int64Filter":          true,
		"FloatFilter":          true,
		"DateTimeFilter":       true,
		"StringTermFilter":     true,
		"StringRegExpFilter":   true,
		"StringFullTextFilter": true,
		"StringExactFilter":    true,
		"StringHashFilter":     true,
		"PointGeoFilter":       true,
		"PointRef":             true,
		"NearFilter":           true,
	}

	for _, defn := range schema.Definitions {
		// prelude definitions are built in and we don't want to validate them.
		if defn.BuiltIn {
			continue
		}

		defName := defn.Name
		if isQueryOrMutation(defName) {
			continue
		}

		// If the type has a remote directive, then the input types below are not forbidden and can
		// be used.
		remote := defn.Directives.ForName(remoteDirective)
		if remote != nil {
			continue
		}

		// adding the types that we dynamically generate to forbidden names
		switch {
		case defn.Kind == ast.Union:
			// for unions we generate only `Ref` and `Filter` inputs and a `Type` enum
			forbiddenTypeNames[defName+"Ref"] = true
			forbiddenTypeNames[defName+"Filter"] = true
			forbiddenTypeNames[defName+"Type"] = true
		case defn.Kind == ast.Object || defn.Kind == ast.Interface:
			// types that are generated by us for objects and interfaces
			forbiddenTypeNames[defName+"Ref"] = true
			forbiddenTypeNames[defName+"Patch"] = true
			forbiddenTypeNames["Update"+defName+"Input"] = true
			forbiddenTypeNames["Update"+defName+"Payload"] = true
			forbiddenTypeNames["Delete"+defName+"Input"] = true
			forbiddenTypeNames[defName+"AggregateResult"] = true

			if defn.Kind == ast.Object {
				forbiddenTypeNames["Add"+defName+"Input"] = true
				forbiddenTypeNames["Add"+defName+"Payload"] = true
			}

			forbiddenTypeNames[defName+"Filter"] = true
			forbiddenTypeNames[defName+"Order"] = true
			forbiddenTypeNames[defName+"Orderable"] = true
		}
	}

	for _, typ := range schema.Definitions {
		if !typ.BuiltIn && forbiddenTypeNames[typ.Name] {
			errs = append(errs, gqlerror.ErrorPosf(typ.Position,
				"%s is a reserved word, so you can't declare a %s with this name. "+
					"Pick a different name for the %s.", typ.Name, typ.Kind, typ.Kind))
		}
	}

	return errs
}

func customQueryNameValidation(schema *ast.SchemaDocument) gqlerror.List {
	var errs []*gqlerror.Error
	forbiddenNames := map[string]bool{}
	definedQueries := make([]*ast.FieldDefinition, 0)

	for _, defn := range schema.Definitions {
		defName := defn.Name
		if defName == "Query" {
			definedQueries = append(definedQueries, defn.Fields...)
			continue
		}
		if defn.Kind != ast.Object && defn.Kind != ast.Interface {
			continue
		}

		// If the type has a remote directive, then getT, checkT and queryT are not forbidden
		// since we won't automatically generate them.
		remote := defn.Directives.ForName(remoteDirective)
		if remote != nil {
			continue
		}

		// forbid query names that are generated by us
		forbiddenNames["get"+defName] = true
		forbiddenNames["check"+defName+"Password"] = true
		forbiddenNames["query"+defName] = true
	}

	for _, qry := range definedQueries {
		if forbiddenNames[qry.Name] {
			errs = append(errs, gqlerror.ErrorPosf(qry.Position,
				"%s is a reserved word, so you can't declare a query with this name. "+
					"Pick a different name for the query.", qry.Name))
		}
	}

	return errs
}

func customMutationNameValidation(schema *ast.SchemaDocument) gqlerror.List {
	var errs []*gqlerror.Error
	forbiddenNames := map[string]bool{}
	definedMutations := make([]*ast.FieldDefinition, 0)

	for _, defn := range schema.Definitions {
		defName := defn.Name
		if defName == "Mutation" {
			definedMutations = append(definedMutations, defn.Fields...)
			continue
		}
		if defn.Kind != ast.Object && defn.Kind != ast.Interface {
			continue
		}

		// If the type has a remote directive, then updateT, deleteT and addT are not forbidden
		// since we won't automatically generate them.
		remote := defn.Directives.ForName(remoteDirective)
		if remote != nil {
			continue
		}

		// forbid mutation names that are generated by us
		switch defn.Kind {
		case ast.Interface:
			forbiddenNames["update"+defName] = true
			forbiddenNames["delete"+defName] = true
		case ast.Object:
			forbiddenNames["add"+defName] = true
			forbiddenNames["update"+defName] = true
			forbiddenNames["delete"+defName] = true
		}
	}

	for _, mut := range definedMutations {
		if forbiddenNames[mut.Name] {
			errs = append(errs, gqlerror.ErrorPosf(mut.Position,
				"%s is a reserved word, so you can't declare a mutation with this name. "+
					"Pick a different name for the mutation.", mut.Name))
		}
	}

	return errs
}

func dataTypeCheck(schema *ast.Schema, defn *ast.Definition) gqlerror.List {
	if defn.Kind == ast.Scalar {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			defn.Position, "You can't add scalar definitions. "+
				"Only type, interface, union, input and enums are allowed in initial schema.")}
	}
	return nil
}

func nameCheck(schema *ast.Schema, defn *ast.Definition) gqlerror.List {
	if defn.Kind != ast.Scalar && isReservedKeyWord(defn.Name) {
		if isQueryOrMutationType(defn) {
			for _, fld := range defn.Fields {
				// If we find any query or mutation field defined without a @custom/@lambda
				// directive, that is an error for us.
				if !hasCustomOrLambda(fld) && !(defn.Name == "Query" && fld.Directives.ForName(discoveryDirective) != nil) {
					return []*gqlerror.Error{gqlerror.ErrorPosf(defn.Position,
						"GraphQL Query and Mutation types are only allowed to have fields "+
							"with @custom/@lambda directive. Other fields are built automatically for"+
							" you. Found %v %v without @custom/@lambda.", defn.Name, fld.Name)}
				}
			}
		} else {
			return []*gqlerror.Error{gqlerror.ErrorPosf(defn.Position,
				"%s is a reserved word, so you can't declare a type with this name. "+
					"Pick a different name for the type.", defn.Name)}
		}
	}

	return nil
}

// This could be removed once the following gqlparser bug is fixed:
//
//	https://github.com/dgraph-io/gqlparser/issues/128
func directiveLocationCheck(schema *ast.Schema, defn *ast.Definition) gqlerror.List {
	var errs []*gqlerror.Error
	for _, dir := range defn.Directives {
		dirLocInfo, ok := directiveLocationMap[dir.Name]
		if !ok {
			continue
		}
		if dirLocInfo == nil {
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position, "Type %s; has the @%s directive, "+
					"but it is not applicable at type level.", defn.Name, dir.Name))
			continue
		}
		if !dirLocInfo[defn.Kind] {
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position, "Type %s; has the @%s directive, "+
					"but it is not applicable on types of %s kind.", defn.Name, dir.Name, defn.Kind))
		}
	}
	return errs
}

func collectFieldNames(idFields []*ast.FieldDefinition) (string, []gqlerror.Location) {
	var fieldNames []string
	var errLocations []gqlerror.Location

	for _, f := range idFields {
		fieldNames = append(fieldNames, f.Name)
		errLocations = append(errLocations, gqlerror.Location{
			Line:   f.Position.Line,
			Column: f.Position.Column,
		})
	}

	fieldNamesString := fmt.Sprintf(
		"%s and %s",
		strings.Join(fieldNames[:len(fieldNames)-1], ", "), fieldNames[len(fieldNames)-1],
	)
	return fieldNamesString, errLocations
}

func conflictingDirectiveValidation(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	var hasAuth, hasRemote, hasSubscription bool
	for _, dir := range typ.Directives {
		if dir.Name == authDirective {
			hasAuth = true
		}
		if dir.Name == remoteDirective {
			hasRemote = true
		}
		if dir.Name == subscriptionDirective {
			hasSubscription = true
		}
	}
	if hasAuth && hasRemote {
		return []*gqlerror.Error{gqlerror.ErrorPosf(typ.Position, `Type %s; cannot have both @%s and @%s directive`,
			typ.Name, authDirective, remoteDirective)}
	}
	if hasSubscription && hasRemote {
		return []*gqlerror.Error{gqlerror.ErrorPosf(typ.Position, `Type %s; cannot have both @%s and @%s directive`,
			typ.Name, subscriptionDirective, remoteDirective)}
	}
	return nil
}

func passwordDirectiveValidation(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	dirs := make([]string, 0)
	var errs []*gqlerror.Error

	for _, dir := range typ.Directives {
		if dir.Name != secretDirective {
			continue
		}
		val := dir.Arguments.ForName("field").Value.Raw
		if val == "" {
			errs = append(errs, gqlerror.ErrorPosf(typ.Position,
				`Type %s; Argument "field" of secret directive is empty`, typ.Name))
			return errs
		}
		dirs = append(dirs, val)
	}

	if len(dirs) == 0 {
		return nil
	} else if len(dirs) > 1 {
		val := strings.Join(dirs, ",")
		errs = append(errs, gqlerror.ErrorPosf(typ.Position,
			"Type %s; has more than one secret fields %s", typ.Name, val))
		return errs
	}

	val := dirs[0] //nolint:gosec
	for _, f := range typ.Fields {
		if f.Name == val {
			errs = append(errs, gqlerror.ErrorPosf(typ.Position,
				"Type %s; has a secret directive and field of the same name %s",
				typ.Name, val))
			return errs
		}
	}

	return nil
}

func dgraphDirectiveTypeValidation(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(dgraphDirective)
	if dir == nil {
		return nil
	}

	typeArg := dir.Arguments.ForName(dgraphTypeArg)
	if typeArg == nil || typeArg.Value.Raw == "" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; type argument for @dgraph directive should not be empty.", typ.Name)}
	}

	if typeArg.Value.Kind != ast.StringValue {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; type argument for @dgraph directive should of type String.", typ.Name)}
	}

	if isReservedKeyWord(typeArg.Value.Raw) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; type argument '%s' for @dgraph directive is a reserved keyword.", typ.Name, typeArg.Value.Raw)}
	}

	return nil
}

// A type should have other fields apart from fields of
// 1. Type ID!
// 2. Fields with @custom directive.
// to be a valid type. Otherwise its not possible to add objects of that type.
func nonIdFieldsCheck(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	if typ.Kind != ast.Object || isQueryOrMutationType(typ) {
		return nil
	}

	// We don't generate mutations for remote types, so we skip this check for them.
	remote := typ.Directives.ForName(remoteDirective)
	if remote != nil {
		return nil
	}

	hasNonIdField := false
	for _, field := range typ.Fields {
		if isIDField(typ, field) || hasCustomOrLambda(field) {
			continue
		}
		hasNonIdField = true
		break
	}

	if !hasNonIdField {
		return []*gqlerror.Error{gqlerror.ErrorPosf(typ.Position, "Type %s; is invalid, a type must have atleast "+
			"one field that is not of ID! type and doesn't have @custom/@lambda directive.",
			typ.Name)}
	}
	return nil
}

func remoteTypeValidation(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	if isQueryOrMutationType(typ) {
		return nil
	}
	remote := typ.Directives.ForName(remoteDirective)
	if remote == nil {
		for _, field := range typ.Fields {
			// If the field is being resolved through a custom directive, then we don't care if
			// the type for the field is a remote or a non-remote type.
			if hasCustomOrLambda(field) {
				continue
			}
			t := field.Type.Name()
			origTyp := schema.Types[t]
			remoteDir := origTyp.Directives.ForName(remoteDirective)
			if remoteDir != nil {
				return []*gqlerror.Error{gqlerror.ErrorPosf(field.Position, "Type %s; "+
					"field %s; is of a type that has @remote directive. Those would need to be "+
					"resolved by a @custom/@lambda directive.", typ.Name, field.Name)}
			}
		}

		for _, implements := range typ.Interfaces {
			origTyp := schema.Types[implements]
			remoteDir := origTyp.Directives.ForName(remoteDirective)
			if remoteDir != nil {
				return []*gqlerror.Error{gqlerror.ErrorPosf(typ.Position, "Type %s; "+
					"without @remote directive can't implement an interface %s; with have "+
					"@remote directive.", typ.Name, implements)}
			}
		}
		return nil
	}

	// This means that the type was a remote type.
	for _, field := range typ.Fields {
		if hasCustomOrLambda(field) {
			return []*gqlerror.Error{gqlerror.ErrorPosf(field.Position, "Type %s; "+
				"field %s; can't have @custom/@lambda directive as a @remote type can't have"+
				" fields with @custom/@lambda directive.", typ.Name, field.Name)}
		}

	}

	for _, implements := range typ.Interfaces {
		origTyp := schema.Types[implements]
		remoteDir := origTyp.Directives.ForName(remoteDirective)
		if remoteDir == nil {
			return []*gqlerror.Error{gqlerror.ErrorPosf(typ.Position, "Type %s; "+
				"with @remote directive implements interface %s; which doesn't have @remote "+
				"directive.", typ.Name, implements)}
		}
	}

	return nil
}

func idCountCheck(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	var idFields []*ast.FieldDefinition
	for _, field := range typ.Fields {
		if isIDField(typ, field) {
			idFields = append(idFields, field)
		}
	}

	var errs []*gqlerror.Error
	if len(idFields) > 1 {
		fieldNamesString, errLocations := collectFieldNames(idFields)
		errMessage := fmt.Sprintf(
			"Fields %s are listed as IDs for type %s, "+
				"but a type can have only one ID field. "+
				"Pick a single field as the ID for type %s.",
			fieldNamesString, typ.Name, typ.Name,
		)

		errs = append(errs, &gqlerror.Error{
			Message:   errMessage,
			Locations: errLocations,
		})
	}

	return errs
}

func hasAuthDirective(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	for _, directive := range field.Directives {
		if directive.Name != authDirective {
			continue
		}
		return []*gqlerror.Error{gqlerror.ErrorPosf(field.Position,
			"Type %s; Field %s: @%s directive is not allowed on fields",
			typ.Name, field.Name, authDirective)}
	}
	return nil
}

func isValidFieldForList(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	if field.Type.Elem == nil && field.Type.NamedType != "" {
		return nil
	}

	// ID and Boolean list are not allowed.
	// [Boolean] is not allowed as dgraph schema doesn't support [bool] yet.
	switch field.Type.Elem.Name() {
	case
		"ID",
		"Boolean":
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			field.Position, "Type %s; Field %s: %s lists are invalid.",
			typ.Name, field.Name, field.Type.Elem.Name())}
	}
	return nil
}

func fieldArgumentCheck(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	if isQueryOrMutationType(typ) {
		return nil
	}

	// We don't need to verify the argument names for fields which are part of a remote type as
	// we don't add any of our own arguments to them.
	remote := typ.Directives.ForName(remoteDirective)
	if remote != nil {
		return nil
	}
	for _, arg := range field.Arguments {
		if isReservedArgument(arg.Name) {
			return []*gqlerror.Error{gqlerror.ErrorPosf(field.Position, "Type %s; Field %s:"+
				" can't have %s as an argument because it is a reserved argument.",
				typ.Name, field.Name, arg.Name)}
		}
	}
	return nil
}

func fieldDirectiveCheck(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	// field name cannot be a reserved word
	subsDir := field.Directives.ForName(subscriptionDirective)
	customDir := field.Directives.ForName(customDirective)
	if subsDir != nil && typ.Name != "Query" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			field.Position, "Type %s; Field %s: @withSubscription directive is applicable only on types "+
				"and custom dql queries",
			typ.Name, field.Name)}
	}

	if subsDir != nil && typ.Name == "Query" && customDir != nil {
		hasDql := customDir.Arguments.ForName("dql") != nil
		var hasSSEMode bool
		if httpArg := customDir.Arguments.ForName(httpArg); httpArg != nil && httpArg.Value != nil {
			if modeChild := httpArg.Value.Children.ForName(mode); modeChild != nil && modeChild.Raw == SSE {
				hasSSEMode = true
			}
		}

		if !hasDql && !hasSSEMode {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				field.Position, "Type %s; Field %s: custom query should have dql argument if @withSubscription "+
					"directive is set",
				typ.Name, field.Name)}
		}
	}

	return nil
}

func fieldNameCheck(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	// field name cannot be a reserved word
	if isReservedKeyWord(field.Name) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			field.Position, "Type %s; Field %s: %s is a reserved keyword and "+
				"you cannot declare a field with this name.",
			typ.Name, field.Name, field.Name)}
	}
	// ensure that there are not fields with "Aggregate" as suffix
	if strings.HasSuffix(field.Name, "Aggregate") {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			field.Position, "Type %s; Field %s: Aggregate is a reserved keyword and "+
				"you cannot declare a field with Aggregate as suffix.",
			typ.Name, field.Name)}
	}

	return nil
}

func listValidityCheck(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	if field.Type.Elem == nil && field.Type.NamedType != "" {
		return nil
	}

	// Nested lists are not allowed.
	if field.Type.Elem.Elem != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(field.Position,
			"Type %s; Field %s: Nested lists are invalid.",
			typ.Name, field.Name)}
	}

	return nil
}

func embeddingValidation(sch *ast.Schema, typ *ast.Definition,
	field *ast.FieldDefinition, dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error
	if field.Type.Elem == nil {
		errs = append(errs,
			gqlerror.ErrorPosf(
				field.Position,
				"Type %s; Field %s: The field with @embedding directive is of type %s,"+
					" but @embedding directive only applies"+
					" to fields of type [Float!].", typ.Name, field.Name, field.Type.Name()))
		return errs
	}

	if !strings.EqualFold(field.Type.Elem.NamedType, "Float") ||
		!field.Type.Elem.NonNull {
		errs = append(errs,
			gqlerror.ErrorPosf(
				field.Position,
				"Type %s; Field %s: The field with @embedding directive is of type [%s], "+
					"but @embedding directive only applies"+
					" to fields of type [Float!].", typ.Name, field.Name, field.Type.Name()))
	}

	return errs
}

func orderedValidation(sch *ast.Schema, typ *ast.Definition,
	field *ast.FieldDefinition, dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error
	if field.Type.Elem == nil || field.Type.Elem.Elem != nil {
		errs = append(errs,
			gqlerror.ErrorPosf(
				field.Position,
				"Type %s; Field %s: The field with @ordered directive is of type %s,"+
					" but @ordered directive only applies"+
					" to list fields of String or Enum.", typ.Name, field.Name, field.Type.String()))
		return errs
	}

	elemName := field.Type.Elem.NamedType
	elemDef := sch.Types[elemName]
	isStringOrEnum := elemName == "String" || (elemDef != nil && elemDef.Kind == ast.Enum)
	if !isStringOrEnum {
		errs = append(errs,
			gqlerror.ErrorPosf(
				field.Position,
				"Type %s; Field %s: The field with @ordered directive is of type %s,"+
					" but @ordered directive only applies"+
					" to list fields of String or Enum.", typ.Name, field.Name, field.Type.String()))
	}

	if field.Directives.ForName(embeddingDirective) != nil {
		errs = append(errs,
			gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @ordered directive cannot be combined with @embedding.",
				typ.Name, field.Name))
	}
	if field.Directives.ForName(idDirective) != nil {
		errs = append(errs,
			gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @ordered directive cannot be combined with @id.",
				typ.Name, field.Name))
	}
	if isMultiLangField(field, false) {
		errs = append(errs,
			gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @ordered directive cannot be used on language-tagged fields.",
				typ.Name, field.Name))
	}

	return errs
}

func hasInverseValidation(sch *ast.Schema, typ *ast.Definition,
	field *ast.FieldDefinition, dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error

	invTypeName := field.Type.Name()
	if sch.Types[invTypeName].Kind != ast.Object && sch.Types[invTypeName].Kind != ast.Interface {
		errs = append(errs,
			gqlerror.ErrorPosf(
				field.Position,
				"Type %s; Field %s: Field %[2]s is of type %s, but @hasInverse directive only applies"+
					" to fields with object types.", typ.Name, field.Name, invTypeName))
		return errs
	}

	invFieldArg := dir.Arguments.ForName("field")
	if invFieldArg == nil {
		// This check can be removed once gqlparser bug
		// #107(https://github.com/dgraph-io/gqlparser/issues/107) is fixed.
		errs = append(errs,
			gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @hasInverse directive doesn't have field argument.",
				typ.Name, field.Name))
		return errs
	}

	invFieldName := invFieldArg.Value.Raw
	invType := sch.Types[invTypeName]
	invField := invType.Fields.ForName(invFieldName)
	if invField == nil {
		errs = append(errs,
			gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: inverse field %s doesn't exist for type %s.",
				typ.Name, field.Name, invFieldName, invTypeName))
		return errs
	}

	if errMsg := isInverse(sch, typ.Name, field.Name, invTypeName, invField); errMsg != "" {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position, "%v", errMsg))
		return errs
	}

	invDirective := invField.Directives.ForName(inverseDirective)
	if invDirective == nil {
		addDirective := func(fld *ast.FieldDefinition) {
			fld.Directives = append(fld.Directives, &ast.Directive{
				Name: inverseDirective,
				Arguments: []*ast.Argument{
					{
						Name: inverseArg,
						Value: &ast.Value{
							Raw:      field.Name,
							Position: dir.Position,
							Kind:     ast.EnumValue,
						},
					},
				},
				Position: dir.Position,
			})
		}

		addDirective(invField)

		// If it was an interface, we also need to copy the @hasInverse directive
		// to all implementing types
		if invType.Kind == ast.Interface {
			for _, t := range sch.Types {
				if implements(t, invType) {
					f := t.Fields.ForName(invFieldName)
					if f != nil {
						addDirective(f)
					}
				}
			}
		}
	}

	return nil
}

func implements(typ, intfc *ast.Definition) bool {
	for _, t := range typ.Interfaces {
		if t == intfc.Name {
			return true
		}
	}
	return false
}

func isInverse(sch *ast.Schema, expectedInvType, expectedInvField, typeName string,
	field *ast.FieldDefinition) string {

	// We might have copied this directive in from an interface we are implementing.
	// If so, make the check for that interface.
	parentInt := parentInterface(sch, sch.Types[expectedInvType], expectedInvField)
	if parentInt != nil {
		fld := parentInt.Fields.ForName(expectedInvField)
		if fld.Directives != nil && fld.Directives.ForName(inverseDirective) != nil {
			expectedInvType = parentInt.Name
		}
	}

	invType := field.Type.Name()
	if invType != expectedInvType {
		return fmt.Sprintf(
			"Type %s; Field %s: @hasInverse is required to link the fields"+
				" of same type, but the field %s is of the type %s instead of"+
				" %[1]s. To link these make sure the fields are of the same type.",
			expectedInvType, expectedInvField, field.Name, field.Type,
		)
	}

	invDirective := field.Directives.ForName(inverseDirective)
	if invDirective == nil {
		return ""
	}

	invFieldArg := invDirective.Arguments.ForName("field")
	if invFieldArg == nil || invFieldArg.Value.Raw != expectedInvField {
		return fmt.Sprintf(
			"Type %s; Field %s: @hasInverse should be consistant."+
				" %[1]s.%[2]s is the inverse of %[3]s.%[4]s, but"+
				" %[3]s.%[4]s is the inverse of %[1]s.%[5]s.",
			expectedInvType, expectedInvField, typeName, field.Name,
			invFieldArg.Value.Raw,
		)
	}

	return ""
}

// validateSearchArg checks that the argument for search is valid and compatible
// with the type it is applied to.
func validateSearchArg(searchArg string,
	sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive) *gqlerror.Error {

	isEnum := sch.Types[field.Type.Name()].Kind == ast.Enum
	searchType := parseSearchType(searchArg)
	search, ok := supportedSearches[searchType]
	switch {
	case !ok:
		// This check can be removed once gqlparser bug
		// #107(https://github.com/dgraph-io/gqlparser/issues/107) is fixed.
		return gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: the argument to @search %s isn't valid."+
				"Fields of type %s %s.",
			typ.Name, field.Name, searchArg, field.Type.Name(), searchMessage(sch, field))

	case search.gqlType != field.Type.Name() && !isEnum:
		return gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: has the @search directive but the argument %s "+
				"doesn't apply to field type %s.  Search by %[3]s applies to fields of type %[5]s. "+
				"Fields of type %[4]s %[6]s.",
			typ.Name, field.Name, searchArg, field.Type.Name(),
			supportedSearches[searchArg].gqlType, searchMessage(sch, field))

	case isEnum && !enumDirectives[searchArg]:
		return gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: has the @search directive but the argument %s "+
				"doesn't apply to field type %s which is an Enum. Enum only supports "+
				"hash, exact, regexp and trigram",
			typ.Name, field.Name, searchArg, field.Type.Name())

	case search.dgIndex == "hnsw":
		if !hasEmbeddingDirective(field) {
			return gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: has the @search directive but the argument %s "+
					"requires the field also has @%s directive.",
				typ.Name, field.Name, searchArg, embeddingDirective)
		}
		_, valid := getSearchOptions(searchArg)
		if !valid {
			return gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: has the @search directive but the argument '%s' "+
					"with search options is malformed. Search options are comma-separated "+
					"key-value pairs in YAML format => <optionName><COLON><SPACE><VALUE>",
				typ.Name, field.Name, searchArg)
		}
	}

	return nil
}

func isGeoType(typ *ast.Type) bool {
	if typ.Name() == "Point" || typ.Name() == "Polygon" || typ.Name() == "MultiPolygon" {
		return true
	}
	return false
}

func searchValidation(
	sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error

	arg := dir.Arguments.ForName(searchArgs)
	if arg == nil {
		// If there's no arg, then it can be an enum or Geo type or has to be a scalar that's
		// not ID. The schema generation will add the default search
		// for that type.
		if sch.Types[field.Type.Name()].Kind == ast.Enum || isGeoType(field.Type) ||
			(sch.Types[field.Type.Name()].Kind == ast.Scalar && !isIDField(typ, field)) {
			return nil
		}

		// If the field is an object, it is require to have an inverse edge for filtering.
		// It's not enough to just check for the @hasInverse directive as it
		// may be defined in the inverse type.
		if isCustomType(sch, field.Type) {
			// SPIKE: an edge from a tenant's record into the control plane has no
			// inverse (scopeDirectiveValidation) and is filtered forward: the control
			// records that match are found first, and the edge is tested against them.
			if planeOf(sch, typ) != PlaneControl && planeOf(sch, sch.Types[field.Type.Name()]) == PlaneControl {
				return nil
			}
			if !hasInverse(sch, typ, field) {
				errs = append(errs, gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: has the @search directive for type %s "+
						"but also requires the @hasInverse directive.",
					typ.Name, field.Name, field.Type.Name()))
				return errs
			}
			return nil
		}

		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: has the @search directive but fields of type %s "+
				"can't have the @search directive.",
			typ.Name, field.Name, field.Type.Name()))
		return errs
	}

	// This check can be removed once gqlparser bug
	// #107(https://github.com/dgraph-io/gqlparser/issues/107) is fixed.
	if arg.Value.Kind != ast.ListValue {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: the @search directive requires a list argument, like @search(by: [\"hash\"])",
			typ.Name, field.Name))
		return errs
	}

	searchArgs := getSearchArgs(field)
	searchIndexes := make(map[string]string)
	for _, searchArg := range searchArgs {
		if err := validateSearchArg(searchArg, sch, typ, field, dir); err != nil {
			errs = append(errs, err)
			return errs
		}

		// Checks that the filter indexes aren't repeated and they
		// don't clash with each other.
		searchType := parseSearchType(searchArg)
		searchIndex := builtInFilters[searchType]
		if len(searchIndex) == 0 {
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: the argument to @search '%s' is not among "+
					"supported search types.",
				typ.Name, field.Name, searchArg))
			return errs
		}
		if val, ok := searchIndexes[searchIndex]; ok {
			if field.Type.Name() == "String" || sch.Types[field.Type.Name()].Kind == ast.Enum {
				errs = append(errs, gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: the argument to @search '%s' is the same "+
						"as the index '%s' provided before and shouldn't "+
						"be used together",
					typ.Name, field.Name, searchArg, val))
				return errs
			}

			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: has the search directive on %s. %s "+
					"allows only one argument for @search.",
				typ.Name, field.Name, field.Type.Name(), field.Type.Name()))
			return errs
		}

		for _, index := range filtersCollisions[searchIndex] {
			if val, ok := searchIndexes[index]; ok {
				errs = append(errs, gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: the arguments '%s' and '%s' can't "+
						"be used together as arguments to @search.",
					typ.Name, field.Name, searchArg, val))
				return errs
			}
		}

		searchIndexes[searchIndex] = searchType
	}

	return errs
}

// parseSearchType(searchArg) parses the searchType from searchArg
// searchArg is specified with the following syntax
//
//	<searchArg> := <searchType> [ <openParen> <searchOptions> <closeParen> ]
//
//	hnsw(metric: euclidean, exponent: 6)
//	hnsw
//	hnsw(exponent: 3)
func parseSearchType(searchArg string) string {
	searchType := searchArg
	if strings.IndexByte(searchArg, '(') >= 0 {
		searchType = searchArg[:strings.IndexByte(searchArg, '(')]
		searchType = strings.TrimSpace(searchType)
	}
	return searchType
}

// parseSearchOptions(searchArg) parses searchOptions from searchArg
// searchArg is specified with the following syntax
//
//	<searchArg> := <searchType> [ <openParen> <searchOptions> <closeParen> ]
//
// searchOptions := <searchOption>*
// <searchOption> := <OptionName><COLON><SPACE><OptionValue>
// Examples:
//
//	hnsw(metric: euclidean, exponent: 6)
//	hnsw
//	hnsw(exponent: 3)
func parseSearchOptions(searchArg string) (map[string]string, bool) {
	searchArg = strings.TrimSpace(searchArg)
	openParen := strings.Index(searchArg, "(")

	if openParen < 0 && searchArg[len(searchArg)-1] != ')' {
		// no search options and supported searchType found
		return map[string]string{}, true // valid = true, no search options
	}

	if openParen+1 == len(searchArg)-1 {
		// found <searchType>() with no index options between
		// '(' & ')'
		// TODO: If DQL schema parser allows the pair of parentheses
		// without any options then we need to allow this in GraphQL
		// schema too
		return map[string]string{}, false
	}

	if openParen < 0 || searchArg[len(searchArg)-1] != ')' {
		// does not have open/close parenthesis
		return map[string]string{}, false // valid = false
	}

	indexOptions := "{" + searchArg[openParen+1:len(searchArg)-1] + "}"
	var kvMap map[string]string
	err := yaml.Unmarshal([]byte(indexOptions), &kvMap)
	if err != nil {
		return map[string]string{}, false
	}

	return kvMap, true // parsed valid options
}

// getSearchOptions(searchArg) Stringifies search options using DQL syntax
func getSearchOptions(searchArg string) (string, bool) {
	res := ""
	kvMap, ok := parseSearchOptions(searchArg)
	if len(kvMap) == 0 {
		return res, ok
	}

	keys := make([]string, 0, len(kvMap))
	for k := range kvMap {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	res += "("
	i := 0
	for _, key := range keys {
		if len(kvMap[key]) == 0 {
			// If the value is null, then return invalid
			return "", false
		}
		res += strings.TrimSpace(key) + ": \"" +
			strings.TrimSpace(kvMap[key]) + "\""
		if i < len(keys)-1 {
			res += ", "
		}
		i++
	}
	res += ")"

	return res, true // parsed valid options
}

func dgraphDirectiveValidation(sch *ast.Schema, typ *ast.Definition, field *ast.FieldDefinition,
	dir *ast.Directive, secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error

	if isID(field) {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: has the @dgraph directive but fields of type ID "+
				"can't have the @dgraph directive.", typ.Name, field.Name))
		return errs
	}

	predArg := dir.Arguments.ForName(dgraphPredArg)
	if predArg == nil || predArg.Value.Raw == "" {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: pred argument for @dgraph directive should not be empty.",
			typ.Name, field.Name))
		return errs
	}

	if predArg.Value.Kind != ast.StringValue {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: pred argument for @dgraph directive should be of type String.",
			typ.Name, field.Name))
		return errs
	}

	if isReservedKeyWord(predArg.Value.Raw) {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: pred argument '%s' for @dgraph directive is a reserved keyword.",
			typ.Name, field.Name, predArg.Value.Raw))
		return errs
	}

	if strings.HasPrefix(predArg.Value.Raw, "~") || strings.HasPrefix(predArg.Value.Raw, "<~") {
		if sch.Types[typ.Name].Kind == ast.Interface {
			// We don't want to consider the field of an interface but only the fields with
			// ~ in concrete types.
			return nil
		}
		// The inverse directive is not required on this field as given that the dgraph field name
		// starts with ~ we already know this field has to be a reverse edge of some other field.
		invDirective := field.Directives.ForName(inverseDirective)
		if invDirective != nil {
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @hasInverse directive is not allowed when pred argument in "+
					"@dgraph directive starts with a ~.",
				typ.Name, field.Name))
			return errs
		}

		forwardEdgePred := strings.Trim(predArg.Value.Raw, "<~>")
		invTypeName := field.Type.Name()
		if sch.Types[invTypeName].Kind != ast.Object &&
			sch.Types[invTypeName].Kind != ast.Interface {
			errs = append(errs, gqlerror.ErrorPosf(
				field.Position,
				"Type %s; Field %s is of type %s, but reverse predicate in @dgraph"+
					" directive only applies to fields with object types.", typ.Name, field.Name,
				invTypeName))
			return errs
		}

		if field.Type.NamedType != "" {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s: with a dgraph directive that starts with ~ should be of type "+
					"list.", typ.Name, field.Name))
			return errs
		}

		invType := sch.Types[invTypeName]
		forwardFound := false
		// We need to loop through all the fields of the invType and see if we find a field which
		// is a forward edge field for this reverse field.
		for _, fld := range invType.Fields {
			dir := fld.Directives.ForName(dgraphDirective)
			if dir == nil {
				continue
			}
			predArg := dir.Arguments.ForName(dgraphPredArg)
			if predArg == nil || predArg.Value.Raw == "" {
				continue
			}
			if predArg.Value.Raw == forwardEdgePred {
				possibleTypes := append([]string{typ.Name}, typ.Interfaces...)
				allowedType := false
				for _, pt := range possibleTypes {
					if fld.Type.Name() == pt {
						allowedType = true
						break
					}
				}
				if !allowedType {
					typeMsg := ""
					if len(possibleTypes) == 1 {
						typeMsg = fmt.Sprintf("of type %s", possibleTypes[0])
					} else {
						l := len(possibleTypes)
						typeMsg = fmt.Sprintf("any of types %s or %s",
							strings.Join(possibleTypes[:l-1], ", "), possibleTypes[l-1])
					}
					errs = append(errs, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: "+
						"should be %s to be compatible with @dgraph"+
						" reverse directive but is of type %s.",
						invTypeName, fld.Name, typeMsg, fld.Type.Name()))
					return errs
				}

				invDirective := fld.Directives.ForName(inverseDirective)
				if invDirective != nil {
					errs = append(errs, gqlerror.ErrorPosf(
						dir.Position,
						"Type %s; Field %s: @hasInverse directive is not allowed "+
							"because field is forward edge of another field with reverse directive.",
						invType.Name, fld.Name))
					return errs
				}
				forwardFound = true
				break
			}
		}
		if !forwardFound {
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: pred argument: %s is not supported as forward edge doesn't "+
					"exist for type %s.", typ.Name, field.Name, predArg.Value.Raw, invTypeName))
			return errs
		}
	}

	if strings.Contains(predArg.Value.String(), "@") {
		if field.Type.Name() != "String" {
			errs = append(errs, gqlerror.ErrorPosf(field.Position,
				"Type %s; Field %s: Expected type `String`"+
					" for language tag field but got `%s`", typ.Name, field.Name, field.Type.Name()))
			return errs
		}
		if field.Directives.ForName(idDirective) != nil {
			errs = append(errs, gqlerror.ErrorPosf(field.Directives.ForName(idDirective).Position,
				"Type %s; Field %s: @id "+
					"directive not supported on language tag fields", typ.Name, field.Name))
			return errs
		}

		if field.Directives.ForName(searchDirective) != nil && isMultiLangField(field, false) {
			errs = append(errs, gqlerror.ErrorPosf(field.Directives.ForName(searchDirective).Position,
				"Type %s; Field %s: @search directive not applicable"+
					" on language tag field with multiple languages", typ.Name, field.Name))
			return errs
		}

		allTags := strings.Split(predArg.Value.Raw, "@")
		tags := allTags[1]
		if tags == "*" {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: `*` language tag not"+
				" supported in GraphQL", typ.Name, field.Name))
			return errs
		}
		if tags == "" {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: empty language"+
				" tag not supported", typ.Name, field.Name))
			return errs
		}
		if len(allTags) > 2 {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: multiple language"+
				" tag not supported", typ.Name, field.Name))
			return errs
		}

	}
	return nil
}

func passwordValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	return passwordDirectiveValidation(sch, typ)
}

func lambdaDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	// if the lambda url wasn't specified during alpha startup,
	// just return that error. Don't confuse the user with errors from @custom yet.
	if x.LambdaUrl(x.RootNamespace) == "" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: has the @lambda directive, but the "+
				`--graphql "lambda-url=...;" flag wasn't specified during alpha startup.`,
			typ.Name, field.Name)}
	}
	// reuse @custom directive validation
	errs := customDirectiveValidation(sch, typ, field, buildCustomDirectiveForLambda(typ, field,
		dir, x.RootNamespace, func(f *ast.FieldDefinition) bool { return false }), secrets)
	for _, err := range errs {
		err.Message = "While building @custom for @lambda: " + err.Message
	}
	return errs
}

// defaultDirectiveValidation will prevents use of @default on:
// Types with @remote directive
// Fields of type ID
// Fields that are not scalar types (Int, Float, String, Boolean, DateTime) or an enum
// Fields that are list types (ie `[String])
// Fields with @custom, @lambda
func defaultDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	if typ.Directives.ForName(remoteDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @default directive on a @remote type",
			typ.Name, field.Name)}
	}
	// @default is intentionally allowed on non-scalar, list, and @id fields.
	// The checks below are preserved as comments in case the policy changes.
	// if !isScalar(field.Type.Name()) && sch.Types[field.Type.Name()].Kind != ast.Enum {
	// 	return []*gqlerror.Error{gqlerror.ErrorPosf(
	// 		dir.Position,
	// 		"Type %s; Field %s: cannot use @default directive on field with non-scalar type %s",
	// 		typ.Name, field.Name, field.Type.Name())}
	// }
	// if field.Type.Elem != nil {
	// 	return []*gqlerror.Error{gqlerror.ErrorPosf(
	// 		dir.Position,
	// 		"Type %s; Field %s: cannot use @default directive on field with list type [%s]",
	// 		typ.Name, field.Name, field.Type.Name())}
	// }
	// if field.Directives.ForName(idDirective) != nil {
	// 	return []*gqlerror.Error{gqlerror.ErrorPosf(
	// 		dir.Position,
	// 		"Type %s; Field %s: cannot use @default directive on field with @id directive",
	// 		typ.Name, field.Name)}
	// }
	if isID(field) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @default directive on field with type ID",
			typ.Name, field.Name)}
	}
	if field.Directives.ForName(customDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @default directive on field with @custom directive",
			typ.Name, field.Name)}
	}
	if field.Directives.ForName(lambdaDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @default directive on field with @lambda directive",
			typ.Name, field.Name)}
	}
	for _, arg := range dir.Arguments {
		fieldType := field.Type.Name()
		if v := arg.Value.Children.ForName("value"); v != nil {
			value := v.Raw
			if value == "$now" && fieldType != "DateTime" {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
					typ.Name, field.Name, value, fieldType)}
			}
			if fieldType == "Int" {
				if _, err := strconv.ParseInt(value, 10, 64); err != nil {
					return []*gqlerror.Error{gqlerror.ErrorPosf(
						dir.Position,
						"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
						typ.Name, field.Name, value, fieldType)}
				}
			}
			if fieldType == "Float" {
				if _, err := strconv.ParseFloat(value, 64); err != nil {
					return []*gqlerror.Error{gqlerror.ErrorPosf(
						dir.Position,
						"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
						typ.Name, field.Name, value, fieldType)}
				}
			}
			if fieldType == "Boolean" && value != "true" && value != "false" {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
					typ.Name, field.Name, value, fieldType)}
			}
		} else if v := arg.Value.Children.ForName("expr"); v != nil {
			exprString := v.Raw
			_, _, err := getDefaultValue(sch, field, arg.Name, typ.Name, map[string]interface{}{}, AuthCtx{}, nil, nil)
			if err != nil {
				var ce *CompileError
				if errors.As(err, &ce) {
					return []*gqlerror.Error{gqlerror.ErrorPosf(
						dir.Position,
						"Type %s; Field %s: @default directive provides extr \"%s\" which cannot be compiled: %s",
						typ.Name, field.Name, exprString, err.Error())}
				}
			}
		} else if v := arg.Value.Children.ForName("evaluationOrder"); v != nil {
			if _, err := strconv.ParseInt(v.Raw, 10, 64); err != nil {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default directive provides a non-integer value \"%s\" for evaluationOrder",
					typ.Name, field.Name, v.Raw)}
			}
		}
	}

	// Validate root-level evaluationOrder is a valid integer.
	if rootOrder := dir.Arguments.ForName("evaluationOrder"); rootOrder != nil && rootOrder.Value.Raw != "" {
		if _, err := strconv.ParseInt(rootOrder.Value.Raw, 10, 64); err != nil {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @default directive provides a non-integer value \"%s\" for evaluationOrder",
				typ.Name, field.Name, rootOrder.Value.Raw)}
		}
	}

	// Validate root-level value and expr args (shorthand that applies to both add and update).
	fieldType := field.Type.Name()
	if rootValue := dir.Arguments.ForName("value"); rootValue != nil && rootValue.Value.Raw != "" {
		value := rootValue.Value.Raw
		if value == "$now" && fieldType != "DateTime" {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
				typ.Name, field.Name, value, fieldType)}
		}
		if fieldType == "Int" {
			if _, err := strconv.ParseInt(value, 10, 64); err != nil {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
					typ.Name, field.Name, value, fieldType)}
			}
		}
		if fieldType == "Float" {
			if _, err := strconv.ParseFloat(value, 64); err != nil {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
					typ.Name, field.Name, value, fieldType)}
			}
		}
		if fieldType == "Boolean" && value != "true" && value != "false" {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @default directive provides value \"%s\" which cannot be used with %s",
				typ.Name, field.Name, value, fieldType)}
		}
	}
	if rootExpr := dir.Arguments.ForName("expr"); rootExpr != nil && rootExpr.Value.Raw != "" {
		_, _, err := getDefaultValue(sch, field, "add", typ.Name, map[string]interface{}{}, AuthCtx{}, nil, nil)
		if err != nil {
			var ce *CompileError
			if errors.As(err, &ce) {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default directive provides expr \"%s\" which cannot be compiled: %s",
					typ.Name, field.Name, rootExpr.Value.Raw, err.Error())}
			}
		}
	}
	// Validate add: and update: DgraphDefault sub-args.
	//
	// The GraphQL type system does NOT validate unknown fields in directive
	// argument input objects during SDL parsing (only query-time variables get
	// that treatment). We therefore enforce the DgraphDefault field set
	// explicitly so that typos like `refOnlyxx` are caught at schema load.
	//
	// Known fields of DgraphDefault: value, expr, evaluationOrder, refOnly.
	//
	// Additional semantic rules:
	//   Gap 1 — refOnly only makes sense on relation (object) fields.
	//   Gap 2 — refOnly without a paired value or expr is a no-op.
	knownDgraphDefaultFields := map[string]bool{
		"value": true, "expr": true, "evaluationOrder": true, "refOnly": true,
	}
	for _, opName := range []string{"add", "update"} {
		opArg := dir.Arguments.ForName(opName)
		if opArg == nil {
			continue
		}
		// Unknown-field check.
		for _, child := range opArg.Value.Children {
			if !knownDgraphDefaultFields[child.Name] {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @default %s has unknown field %q; valid fields are value, expr, evaluationOrder, refOnly",
					typ.Name, field.Name, opName, child.Name)}
			}
		}
		ro := opArg.Value.Children.ForName("refOnly")
		if ro == nil {
			continue
		}
		// Gap 1 — refOnly on scalar/enum.
		fieldTypeName := field.Type.Name()
		if isScalar(fieldTypeName) || sch.Types[fieldTypeName].Kind == ast.Enum {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @default %s.refOnly can only be used on relation (object) fields, not on scalar or enum type %s",
				typ.Name, field.Name, opName, fieldTypeName)}
		}
		// Gap 2 — refOnly without value or expr.
		hasValue := opArg.Value.Children.ForName("value") != nil
		hasExpr := opArg.Value.Children.ForName("expr") != nil
		if !hasValue && !hasExpr {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @default %s.refOnly has no effect without value or expr in the same argument",
				typ.Name, field.Name, opName)}
		}
	}
	// Validate top-level refOnly (applies to both add and update as a shorthand).
	// Gap 2 (orphan check) does NOT apply here: the add:/update: sub-objects can
	// supply their own expr, so a top-level refOnly without a root-level value/expr
	// is a valid pattern (e.g. @default(add:{expr:"..."}, refOnly:true)).
	if roArg := dir.Arguments.ForName("refOnly"); roArg != nil && roArg.Value.Raw != "" {
		fieldTypeName := field.Type.Name()
		if isScalar(fieldTypeName) || sch.Types[fieldTypeName].Kind == ast.Enum {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @default refOnly can only be used on relation (object) fields, not on scalar or enum type %s",
				typ.Name, field.Name, fieldTypeName)}
		}
	}
	return nil
}

// transformDirectiveValidation prevents use of @transform on:
// Types with @remote directive
// Fields of type ID
// Fields with @custom or @lambda directive
// It also validates that any provided expr argument compiles without errors.
func transformDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	if typ.Directives.ForName(remoteDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @transform directive on a @remote type",
			typ.Name, field.Name)}
	}
	if isID(field) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @transform directive on field with type ID",
			typ.Name, field.Name)}
	}
	if field.Directives.ForName(customDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @transform directive on field with @custom directive",
			typ.Name, field.Name)}
	}
	if field.Directives.ForName(lambdaDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: cannot use @transform directive on field with @lambda directive",
			typ.Name, field.Name)}
	}

	// Validate each expr (top-level and inside add/update) compiles successfully.
	// We resolve the expr string from: dir.Arguments["expr"] (top-level),
	// dir.Arguments["add"].Children["expr"], and dir.Arguments["update"].Children["expr"].
	collectExprs := func() []string {
		var exprs []string
		if topExpr := dir.Arguments.ForName("expr"); topExpr != nil {
			if topExpr.Value.Raw != "" {
				exprs = append(exprs, topExpr.Value.Raw)
			}
		}
		for _, opName := range []string{"add", "update"} {
			if opArg := dir.Arguments.ForName(opName); opArg != nil {
				if exprVal := opArg.Value.Children.ForName("expr"); exprVal != nil && exprVal.Raw != "" {
					exprs = append(exprs, exprVal.Raw)
				}
			}
		}
		return exprs
	}

	for _, exprStr := range collectExprs() {
		_, err := getTransformValue(sch, field, "add", typ.Name, map[string]interface{}{}, AuthCtx{}, nil, nil, exprStr)
		if err != nil {
			var ce *CompileError
			if errors.As(err, &ce) {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dir.Position,
					"Type %s; Field %s: @transform directive expr %q cannot be compiled: %s",
					typ.Name, field.Name, exprStr, err.Error())}
			}
		}
	}

	// Validate that evaluationOrder inside add/update args is a valid integer.
	for _, opName := range []string{"add", "update"} {
		if opArg := dir.Arguments.ForName(opName); opArg != nil {
			if v := opArg.Value.Children.ForName("evaluationOrder"); v != nil {
				if _, err := strconv.ParseInt(v.Raw, 10, 64); err != nil {
					return []*gqlerror.Error{gqlerror.ErrorPosf(
						dir.Position,
						"Type %s; Field %s: @transform directive provides a non-integer value %q for evaluationOrder",
						typ.Name, field.Name, v.Raw)}
				}
			}
		}
	}

	// Validate root-level evaluationOrder is a valid integer.
	if rootOrder := dir.Arguments.ForName("evaluationOrder"); rootOrder != nil && rootOrder.Value.Raw != "" {
		if _, err := strconv.ParseInt(rootOrder.Value.Raw, 10, 64); err != nil {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @transform directive provides a non-integer value %q for evaluationOrder",
				typ.Name, field.Name, rootOrder.Value.Raw)}
		}
	}
	return nil
}

// validateDirectiveValidation prevents use of @validate on unsupported fields and validates the rule syntax.
// It also ensures that the validation rules themselves (the `rule` string and `expr` expression)
// are syntactically valid and do not cause panics when applied.
func validateDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	var combinedErrors gqlerror.List // Use a new slice to collect all gql errors

	// --- Rule 1: Directive Placement Checks (remain the same) ---
	if typ.Directives.ForName(remoteDirective) != nil {
		combinedErrors = append(combinedErrors, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: cannot use @validate directive on a @remote type", typ.Name, field.Name))
	}
	if isID(field) {
		combinedErrors = append(combinedErrors, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: cannot use @validate directive on field with type ID", typ.Name, field.Name))
	}
	if field.Directives.ForName(customDirective) != nil {
		combinedErrors = append(combinedErrors, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: cannot use @validate directive on field with @custom directive", typ.Name, field.Name))
	}
	if field.Directives.ForName(lambdaDirective) != nil {
		combinedErrors = append(combinedErrors, gqlerror.ErrorPosf(dir.Position, "Type %s; Field %s: cannot use @validate directive on field with @lambda directive", typ.Name, field.Name))
	}

	// If any placement errors found, return them immediately before checking rules syntax.
	if len(combinedErrors) > 0 {
		return combinedErrors
	}

	// --- Rule 2: Validation Rule Syntax Check ---
	// This function primarily checks the syntax of the 'rule' and 'expr' arguments by doing a dry run.
	// It should only report errors that indicate a malformed rule definition, not a rule that simply fails a test value.

	// A dummy value for the field, used to perform a "dry run" validation.
	// This value is chosen to be a zero-value that `go-playground/validator` can process,
	// allowing us to check the rule string's syntax without needing a real input.
	var testValue interface{}
	switch field.Type.Name() {
	case "DateTime":
		// Use an RFC3339 string, not time.Time.  DateTime fields arrive as strings
		// in every real context (JSON-decoded mutation input and Dgraph query
		// results), so the test value must match.  Using time.Now() (time.Time)
		// would cause date(after.expiryDate) in @validate exprs to panic with
		// "interface {} is time.Time, not string" at schema load time.
		testValue = time.Now().Format(time.RFC3339)
	case "Int":
		testValue = 0
	case "Float":
		testValue = 0.0
	case "Boolean":
		testValue = false
	case "String":
		testValue = ""
	default:
		if sch.Types[field.Type.Name()].Kind == ast.Enum {
			testValue = ""
		} else if !isScalar(field.Type.Name()) && sch.Types[field.Type.Name()].Kind != ast.Enum {
			testValue = map[string]interface{}{}
		} else {
			// This case should ideally be caught by the `isScalar` check above.
			combinedErrors = append(combinedErrors, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @validate is not supported for field type %s",
				typ.Name, field.Name, field.Type.Name()))
			return combinedErrors
		}
	}

	// Create a temporary parent map with the test value for `ValidateValue`.
	// The `auth` context is `nil` as it's not relevant for schema validation.
	// Run a dry-run for both operations so operation-specific add/update args are also validated.
	parentForTest := map[string]interface{}{field.Name: testValue}
	seenErrors := make(map[string]bool)
	for _, dryRunAction := range ruleActions {
		for _, err := range validateValue(sch, field, dryRunAction, typ.Name, parentForTest, AuthCtx{}, nil, nil) {
			// Check if the error returned by ValidateValue is a PanicWrappedError.
			// This specifically indicates a schema definition problem (malformed rule/expression).
			var ce *CompileError
			if errors.As(err, &ce) {
				msg := fmt.Sprintf("Type %s; Field %s: malformed validation rule or expression. Reason: %v",
					typ.Name, field.Name, ce.Unwrap())
				if !seenErrors[msg] {
					seenErrors[msg] = true
					combinedErrors = append(combinedErrors, gqlerror.ErrorPosf(dir.Position, "%s", msg))
				}
			}
		}
	}

	// Returns nil if no schema validation errors were found.
	return combinedErrors
}

// validateTypeDirectiveValidation validates @validate directive placement on types/interfaces
// and compiles all expr arguments at schema load time so that syntax errors and unknown
// functions are surfaced immediately.
func validateTypeDirectiveValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(validateDirective)
	if dir == nil {
		return nil
	}

	var errs gqlerror.List

	// Rule 1: Directive placement check
	if typ.Directives.ForName(remoteDirective) != nil {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position, "Type %s: cannot use @validate directive on a @remote type", typ.Name))
		return errs
	}

	// Rule 2: Argument literal kind checks
	for _, argName := range []string{"reason", "rule", "expr"} {
		if arg := dir.Arguments.ForName(argName); arg != nil && arg.Value != nil {
			if arg.Value.Kind != ast.StringValue && arg.Value.Kind != ast.BlockValue && arg.Value.Kind != 0 {
				errs = append(errs, gqlerror.ErrorPosf(arg.Position, "%s argument for @validate directive on type '%s' must be a string literal, got %v", argName, typ.Name, arg.Value.Kind))
			}
		}
	}
	for _, argName := range append([]string{"rules"}, ruleActions...) {
		if arg := dir.Arguments.ForName(argName); arg != nil && arg.Value != nil {
			if arg.Value.Kind != ast.ListValue && arg.Value.Kind != ast.ObjectValue {
				errs = append(errs, gqlerror.ErrorPosf(arg.Position, "%s argument for @validate directive on type '%s' must be a list or object, got %v", argName, typ.Name, arg.Value.Kind))
			}
		}
	}
	if len(errs) > 0 {
		return errs
	}

	// Collect all expr strings from: top-level expr, rules, add, update.
	type exprEntry struct {
		raw string
		arm string // "" | "rules" | "add" | "update"
	}
	var exprs []exprEntry

	collectFromArg := func(arg *ast.Argument, arm string) {
		if arg == nil || arg.Value == nil {
			return
		}
		switch arg.Value.Kind {
		case ast.ListValue:
			for _, child := range arg.Value.Children {
				if child.Value != nil && child.Value.Kind == ast.ObjectValue {
					if exprVal := child.Value.Children.ForName("expr"); exprVal != nil && exprVal.Raw != "" {
						exprs = append(exprs, exprEntry{exprVal.Raw, arm})
					}
				}
			}
		case ast.ObjectValue:
			if exprVal := arg.Value.Children.ForName("expr"); exprVal != nil && exprVal.Raw != "" {
				exprs = append(exprs, exprEntry{exprVal.Raw, arm})
			}
		}
	}

	if topExpr := dir.Arguments.ForName("expr"); topExpr != nil && topExpr.Value.Raw != "" {
		exprs = append(exprs, exprEntry{topExpr.Value.Raw, ""})
	}
	collectFromArg(dir.Arguments.ForName("rules"), "rules")
	for _, arm := range ruleActions {
		collectFromArg(dir.Arguments.ForName(arm), arm)
	}

	if len(exprs) == 0 {
		return nil
	}

	env := NewExprEvaluationContext(typ.Name, map[string]interface{}{}, nil, nil, AuthCtx{}, "add")
	env.FieldValue = env.After

	for _, e := range exprs {
		_, compErr := expr.Compile(e.raw, expr.Env(env.As()))
		if compErr != nil {
			arm := e.arm
			if arm == "" {
				arm = "top-level"
			}
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s: @validate %s expr %q cannot be compiled: %s",
				typ.Name, arm, e.raw, compErr.Error()))
		}
	}

	return errs
}

// tenantDirectiveValidation checks the two markers a partition's permissions are read
// from. @tenant names the type a partition holds exactly one record of, so a schema
// can have one at most, and it must be a stored type. @grants names the types whose
// records can hold a grant; it means nothing without a tenant to hold them in.
func tenantDirectiveValidation(sch *ast.Schema, definitions []string) gqlerror.List {
	var errs gqlerror.List
	var tenants, holders []*ast.Definition
	for _, name := range definitions {
		typ := sch.Types[name]
		if typ == nil {
			continue
		}
		if typ.Directives.ForName(tenantDirective) != nil {
			tenants = append(tenants, typ)
			if typ.Directives.ForName(remoteDirective) != nil {
				errs = append(errs, gqlerror.ErrorPosf(typ.Position,
					"Type %s; @tenant is for a stored type and cannot be used with @remote.", typ.Name))
			}
		}
		if typ.Directives.ForName(grantsDirective) != nil {
			holders = append(holders, typ)
			if typ.Directives.ForName(remoteDirective) != nil {
				errs = append(errs, gqlerror.ErrorPosf(typ.Position,
					"Type %s; @grants is for a stored type and cannot be used with @remote.", typ.Name))
			}
		}
	}
	for _, typ := range tenants {
		dir := typ.Directives.ForName(tenantDirective)
		claim, name := tenantArg(dir, "claim"), tenantArg(dir, "name")
		if (claim == "") != (name == "") {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @tenant takes claim and name together: the claim of the token that names the tenant, "+
					"and the field of this type that holds that name.", typ.Name))
			continue
		}
		// directive names the directive an operation selects a tenant with
		if d := tenantArg(dir, "directive"); d != "" {
			ok := name != ""
			for i, c := range d {
				ok = ok && (c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9'))
			}
			switch {
			case !ok:
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; @tenant(directive: %q) is the name of the directive an operation names a tenant with "+
						"(letters, digits, _), and needs claim and name: it stands for the claim.", typ.Name, d))
			case sch.Directives[d] != nil:
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; @tenant(directive: %q): there is already a directive @%s.", typ.Name, d, d))
			}
		}
		if name == "" {
			continue
		}
		f := typ.Fields.ForName(name)
		if f == nil || f.Type.Elem != nil || f.Type.NamedType != "String" || !f.Type.NonNull ||
			f.Directives.ForName(idDirective) == nil {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @tenant(name: %q) must name a field of this type declared String! @id: "+
					"it holds the name a token's claim is matched to.", typ.Name, name))
		}
	}
	for _, typ := range tenants[min(1, len(tenants)):] {
		errs = append(errs, gqlerror.ErrorPosf(typ.Position,
			"Type %s; @tenant is already on type %s, and a schema can have only one tenant type.",
			typ.Name, tenants[0].Name))
	}
	if len(tenants) == 0 {
		for _, typ := range holders {
			errs = append(errs, gqlerror.ErrorPosf(typ.Position,
				"Type %s; @grants needs a type with @tenant in the schema: a grant is held inside a tenant.",
				typ.Name))
		}
	}
	return errs
}

// foundByDirectiveValidation checks a field marked @foundBy(claim: "..."): a field a
// caller is found by. A read across tenants (a discovery query, or a request that
// names no tenant) is run in the tenants that hold a record whose field has the
// value of the caller's claim, so the field is one of a tenant's records, a single
// String, and indexed for an exact match.
func foundByDirectiveValidation(sch *ast.Schema, typ *ast.Definition, field *ast.FieldDefinition,
	dir *ast.Directive, secrets map[string]x.Sensitive) gqlerror.List {
	var errs gqlerror.List
	fail := func(format string, args ...interface{}) {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @foundBy "+format, append([]interface{}{typ.Name, field.Name}, args...)...))
	}
	if a := dir.Arguments.ForName("claim"); a == nil || a.Value == nil || a.Value.Raw == "" {
		fail("needs the claim of a token whose value the field is matched to.")
	}
	if tenantOf(sch) == "" {
		fail("needs a type with @tenant in the schema: it finds the tenants a caller is in.")
	}
	if planeOf(sch, typ) == PlaneControl {
		fail("is for a field of a tenant's record, and %s is in the control plane.", typ.Name)
	}
	if field.Type.Elem != nil || field.Type.NamedType != "String" {
		fail("is for a single String.")
	}
	exact := field.Directives.ForName(idDirective) != nil
	for _, arg := range getSearchArgs(field) {
		exact = exact || arg == "hash" || arg == "exact"
	}
	if !exact {
		fail("needs the field to be found by an exact match: @id, or @search(by: [hash]) or [exact].")
	}
	return errs
}

// discoveryDirectiveValidation checks where @discovery(query: "...") is: on a field
// of Query. The query it carries is checked against the finished schema, when the
// schema is loaded (discovery_query.go).
func discoveryDirectiveValidation(sch *ast.Schema, typ *ast.Definition, field *ast.FieldDefinition,
	dir *ast.Directive, secrets map[string]x.Sensitive) gqlerror.List {
	if typ.Name != "Query" {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @discovery declares a query that is read across tenants, and goes on a field of Query.",
			typ.Name, field.Name)}
	}
	if a := dir.Arguments.ForName("query"); a == nil || a.Value == nil || strings.TrimSpace(a.Value.Raw) == "" {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @discovery needs the query to run in each tenant the caller is found in.",
			typ.Name, field.Name)}
	}
	// claim goes with everywhere or with only: who the query is run in every tenant for,
	// or who, of the callers found in a tenant, it answers
	claim, everywhere, only := dir.Arguments.ForName("claim"), dir.Arguments.ForName("everywhere"), dir.Arguments.ForName("only")
	if claim == nil && everywhere == nil && only == nil {
		return nil
	}
	if everywhere != nil && only != nil {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @discovery runs the query in every tenant for the callers listed (everywhere), or where "+
				"its caller is found for the callers listed (only): not both.",
			typ.Name, field.Name)}
	}
	list, name, does := everywhere, "everywhere", "runs the query in every tenant for a caller"
	if only != nil {
		list, name, does = only, "only", "answers, of the callers found in a tenant, a caller"
	}
	if claim == nil || claim.Value == nil || strings.TrimSpace(claim.Value.Raw) == "" ||
		list == nil || list.Value == nil || len(list.Value.Children) == 0 {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @discovery(claim: ..., %s: [...]) %s "+
				"whose claim is one of the values listed: give both, the claim's name and at least one value.",
			typ.Name, field.Name, name, does)}
	}
	for _, v := range list.Value.Children {
		if v.Value == nil || strings.TrimSpace(v.Value.Raw) == "" {
			return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s: @discovery(%s: [...]) lists the values of the claim %s it is for: "+
					"an empty value would let in a caller whose token has no such claim.",
				typ.Name, field.Name, name, claim.Value.Raw)}
		}
	}
	return nil
}

// tenantDiscovery returns the values of @tenant(discovery: [...]): what a token's
// tenant claim holds when it names no tenant, beside being absent or empty.
func tenantDiscovery(dir *ast.Directive) []string {
	if dir == nil {
		return nil
	}
	a := dir.Arguments.ForName("discovery")
	if a == nil || a.Value == nil {
		return nil
	}
	var out []string
	for _, c := range a.Value.Children {
		if c.Value != nil {
			out = append(out, c.Value.Raw)
		}
	}
	return out
}

// tenantArg returns a string argument of @tenant, or "".
func tenantArg(dir *ast.Directive, name string) string {
	if dir == nil {
		return ""
	}
	if a := dir.Arguments.ForName(name); a != nil && a.Value != nil {
		return a.Value.Raw
	}
	return ""
}

// The two planes a type's records can live in.
const (
	PlaneTenant  = "tenant"
	PlaneControl = "control"
)

// declaredPlanes returns the planes @scope gives def: its own, and those of the
// interfaces it implements.
func declaredPlanes(sch *ast.Schema, def *ast.Definition) map[string]string {
	out := make(map[string]string)
	add := func(d *ast.Definition) {
		if d == nil {
			return
		}
		if dir := d.Directives.ForName(scopeDirective); dir != nil {
			if a := dir.Arguments.ForName("plane"); a != nil && a.Value != nil {
				out[a.Value.Raw] = d.Name
			}
		}
	}
	add(def)
	for _, name := range def.Interfaces {
		add(sch.Types[name])
	}
	return out
}

// planeOf returns the plane def's records live in. A type that says nothing, and
// implements no interface that does, is a tenant's: it is the control plane that
// is declared.
func planeOf(sch *ast.Schema, def *ast.Definition) string {
	if sch == nil || def == nil {
		return PlaneTenant
	}
	if _, ok := declaredPlanes(sch, def)[PlaneControl]; ok {
		return PlaneControl
	}
	return PlaneTenant
}

// usesPlanes reports whether any type of the schema is placed in the control plane.
func usesPlanes(sch *ast.Schema) bool {
	for _, def := range sch.Types {
		if dir := def.Directives.ForName(scopeDirective); dir != nil {
			if a := dir.Arguments.ForName("plane"); a != nil && a.Value != nil && a.Value.Raw == PlaneControl {
				return true
			}
		}
	}
	return false
}

// scopeDirectiveValidation checks where @scope puts the schema's types. A tenant's
// records are in its own namespace and the control plane's are in the root, and a
// request reads one namespace for each root field, so:
//
//   - a type is in one plane: it cannot implement an interface of each
//   - a control type cannot hold an edge to a tenant type: there is no one
//     namespace to follow it into
//   - a tenant type may hold an edge to a control type, which is read from the root
//     namespace, but only one way: the edge cannot have an inverse, because the
//     inverse would be a write to the control plane from inside a tenant
func scopeDirectiveValidation(sch *ast.Schema, definitions []string) gqlerror.List {
	if !usesPlanes(sch) {
		return nil
	}
	var errs gqlerror.List
	stored := func(def *ast.Definition) bool {
		return def != nil && (def.Kind == ast.Object || def.Kind == ast.Interface) && !def.BuiltIn &&
			!isQueryOrMutationType(def) && def.Directives.ForName(remoteDirective) == nil
	}
	for _, name := range definitions {
		def := sch.Types[name]
		if !stored(def) {
			continue
		}
		planes := declaredPlanes(sch, def)
		if len(planes) > 1 {
			errs = append(errs, gqlerror.ErrorPosf(def.Position,
				"Type %s; @scope puts it in two planes: tenant (from %s) and control (from %s). A type's records live in one.",
				def.Name, planes[PlaneTenant], planes[PlaneControl]))
			continue
		}
		from := planeOf(sch, def)
		for _, f := range def.Fields {
			to := sch.Types[f.Type.Name()]
			if !stored(to) || f.Directives.ForName(customDirective) != nil || f.Directives.ForName(lambdaDirective) != nil {
				continue
			}
			target := planeOf(sch, to)
			if to.Kind == ast.Interface && target == PlaneTenant {
				// an interface of both kinds of type is an edge into both planes
				for _, impl := range sch.PossibleTypes[to.Name] {
					if planeOf(sch, impl) == PlaneControl {
						target = "both"
					}
				}
			}
			switch {
			case from == target:
			case from == PlaneControl:
				errs = append(errs, gqlerror.ErrorPosf(f.Position,
					"Type %s; Field %s: a control type cannot hold an edge to %s, which is %s.",
					def.Name, f.Name, to.Name, map[bool]string{true: "a tenant type", false: "implemented by tenant types"}[target == PlaneTenant]))
			case target == "both":
				errs = append(errs, gqlerror.ErrorPosf(f.Position,
					"Type %s; Field %s: %s is implemented by tenant types and by control types, so the edge has no one namespace to be read from.",
					def.Name, f.Name, to.Name))
			default: // tenant -> control
				if inv := f.Directives.ForName(inverseDirective); inv != nil {
					errs = append(errs, gqlerror.ErrorPosf(f.Position,
						"Type %s; Field %s: an edge from a tenant type to the control type %s is read-only and cannot have @hasInverse.",
						def.Name, f.Name, to.Name))
				}
			}
		}
	}
	return errs
}

// accessRuleTexts returns the text of every rule in the query rule of def's @auth.
func accessRuleTexts(def *ast.Definition) []string {
	auth := def.Directives.ForName(authDirective)
	if auth == nil {
		return nil
	}
	qry := auth.Arguments.ForName("query")
	if qry == nil || qry.Value == nil {
		return nil
	}
	var out []string
	var walk func(v *ast.Value)
	walk = func(v *ast.Value) {
		if v == nil {
			return
		}
		for _, c := range v.Children {
			if c.Name == "rule" && c.Value != nil {
				out = append(out, c.Value.Raw)
				continue
			}
			walk(c.Value)
		}
	}
	walk(qry.Value)
	return out
}

var authVarPlaceholder = regexp.MustCompile(`<<[^>]*>>`)

// tenantOnlyRule reports why a rule, as written on a type, is not one that tests only
// the tenant the record is in, or "" if it is one. Such a rule asks nothing of the
// record itself and selects one thing from it: its non-null edge to the tenant type.
// What it asks under that edge is the rule's business. A rule about claims alone
// (it starts with "{") asks nothing of any record and passes.
func tenantOnlyRule(sch *ast.Schema, tenant, rule string) string {
	text := strings.TrimSpace(rule)
	if strings.HasPrefix(text, RBACQueryPrefix) {
		return ""
	}
	// placeholders of @authVariables stand for lists and are not GraphQL
	doc, err := parser.ParseQuery(&ast.Source{Input: authVarPlaceholder.ReplaceAllString(text, "[]")})
	if err != nil {
		return "it does not parse: " + err.Error()
	}
	if len(doc.Operations) != 1 || len(doc.Operations[0].SelectionSet) != 1 {
		return "it must be one query with one field"
	}
	root, ok := doc.Operations[0].SelectionSet[0].(*ast.Field)
	if !ok || !strings.HasPrefix(root.Name, "query") {
		return "it must be a query<Type> field"
	}
	if len(root.Arguments) > 0 {
		return "it filters or orders the records themselves (" + root.Name + " has arguments)"
	}
	edges := 0
	var walk func(on string, set ast.SelectionSet) string
	walk = func(on string, set ast.SelectionSet) string {
		for _, sel := range set {
			switch f := sel.(type) {
			case *ast.InlineFragment:
				if why := walk(f.TypeCondition, f.SelectionSet); why != "" {
					return why
				}
			case *ast.Field:
				if f.Name == "__typename" {
					continue
				}
				def := sch.Types[on]
				if def == nil {
					return "type " + on + " is not in the schema"
				}
				fd := def.Fields.ForName(f.Name)
				if fd == nil {
					return "type " + on + " has no field " + f.Name
				}
				if fd.Type.NamedType != tenant || !fd.Type.NonNull {
					return "it selects " + on + "." + f.Name + ", which is not a non-null edge to " + tenant
				}
				edges++
			default:
				return "it uses a named fragment"
			}
		}
		return ""
	}
	if why := walk(strings.TrimPrefix(root.Name, "query"), root.SelectionSet); why != "" {
		return why
	}
	if edges != 1 {
		return fmt.Sprintf("it must select the edge to %s once, and selects it %d times", tenant, edges)
	}
	return ""
}

// accessDirectiveValidation checks the declaration @access makes: that the query rule
// written on this type is decided by the tenant and the caller alone, so that every
// record of the tenant passes it or none does. The engine relies on that to ask the
// tenant once in place of walking from every record, so a rule that says more than
// that under @access fails the schema load.
func accessDirectiveValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(accessDirective)
	if dir == nil {
		return nil
	}
	scope := ""
	if a := dir.Arguments.ForName("scope"); a != nil && a.Value != nil {
		scope = a.Value.Raw
	}
	tenant := tenantOf(sch)
	if tenant == "" {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; @access(scope: %s) needs a type with @tenant in the schema.", typ.Name, scope)}
	}
	rules := accessRuleTexts(typ)
	graph := 0
	var errs gqlerror.List
	for _, rule := range rules {
		if !strings.HasPrefix(strings.TrimSpace(rule), RBACQueryPrefix) {
			graph++
		}
		if why := tenantOnlyRule(sch, tenant, rule); why != "" {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @access(scope: %s) says the query rule here tests only the tenant, but a rule does not: %s.",
				typ.Name, scope, why))
		}
	}
	if graph == 0 {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position,
			"Type %s; @access(scope: %s) needs a query rule in @auth on this type that tests the tenant.",
			typ.Name, scope))
	}
	return errs
}

// referenceScopeDirectiveValidation checks that the path of @referenceScope walks edges
// of the type and ends on a scalar or enum field, and that a claim is named.
func referenceScopeDirectiveValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(referenceScopeDirective)
	if dir == nil {
		return nil
	}
	claim, path := "", ""
	if a := dir.Arguments.ForName("claim"); a != nil && a.Value != nil {
		claim = a.Value.Raw
	}
	if a := dir.Arguments.ForName("path"); a != nil && a.Value != nil {
		path = a.Value.Raw
	}
	if claim == "" || path == "" {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; @referenceScope needs a claim and a path.", typ.Name)}
	}
	cur := typ
	segments := strings.Split(path, ".")
	for i, seg := range segments {
		fd := cur.Fields.ForName(seg)
		if fd == nil {
			return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
				"Type %s; @referenceScope path %q names unknown field %q on type %s.",
				typ.Name, path, seg, cur.Name)}
		}
		next := sch.Types[fd.Type.Name()]
		leaf := isScalar(fd.Type.Name()) || (next != nil && next.Kind == ast.Enum)
		if i == len(segments)-1 {
			if !leaf {
				return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
					"Type %s; @referenceScope path %q must end on a scalar or enum field.",
					typ.Name, path)}
			}
			return nil
		}
		if leaf || next == nil {
			return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
				"Type %s; @referenceScope path %q cannot walk through field %q on type %s.",
				typ.Name, path, seg, cur.Name)}
		}
		cur = next
	}
	return nil
}

// postValidateDirectiveValidation compiles the @postValidate expr arguments at
// schema load time so that syntax errors (including unknown functions) are surfaced
// immediately — the same behaviour @transform, @default, and @validate provide.
//
// The compilation uses the same typed postValidateEnv struct used at runtime, so the
// compiler type-checks all identifier references. Unknown functions (e.g. xcallLambda)
// are rejected here rather than at first mutation. Let bindings are resolved by the
// compiler itself and do not require the env to declare them.
func postValidateDirectiveValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(postValidateDirective)
	if dir == nil {
		return nil
	}

	// Collect all expr strings from: top-level expr, rules, add, update.
	type exprEntry struct {
		raw string
		arm string // "" | "rules" | "add" | "update"
	}
	var exprs []exprEntry

	collectFromArg := func(arg *ast.Argument, arm string) {
		if arg == nil || arg.Value == nil {
			return
		}
		switch arg.Value.Kind {
		case ast.ListValue:
			for _, child := range arg.Value.Children {
				if child.Value != nil && child.Value.Kind == ast.ObjectValue {
					if exprVal := child.Value.Children.ForName("expr"); exprVal != nil && exprVal.Raw != "" {
						exprs = append(exprs, exprEntry{exprVal.Raw, arm})
					}
				}
			}
		case ast.ObjectValue:
			if exprVal := arg.Value.Children.ForName("expr"); exprVal != nil && exprVal.Raw != "" {
				exprs = append(exprs, exprEntry{exprVal.Raw, arm})
			}
		}
	}

	if topExpr := dir.Arguments.ForName("expr"); topExpr != nil && topExpr.Value.Raw != "" {
		exprs = append(exprs, exprEntry{topExpr.Value.Raw, ""})
	}
	collectFromArg(dir.Arguments.ForName("rules"), "rules")
	for _, arm := range ruleActions {
		collectFromArg(dir.Arguments.ForName(arm), arm)
	}

	if len(exprs) == 0 {
		return nil
	}

	// Zero-value environment mirrors the struct used in runPostValidate.
	// AllowUndefinedVariables lets jwt/node fields be absent at compile time.
	type postValidateEnv struct {
		Nodes    []map[string]interface{} `expr:"nodes"`
		Before   []map[string]interface{} `expr:"before"`
		After    []map[string]interface{} `expr:"after"`
		New      []map[string]interface{} `expr:"new"`
		Action   string                   `expr:"action"`
		Auth     map[string]interface{}   `expr:"auth"`
		IsDryRun bool                     `expr:"isDryRun"`
		Txn      map[string]interface{}   `expr:"txn"`
		ExprFuncs
	}
	env := postValidateEnv{
		Txn: map[string]interface{}{
			"startTs": uint64(0),
		},
	}

	var errs gqlerror.List
	for _, e := range exprs {
		_, compErr := expr.Compile(e.raw, expr.Env(env))
		if compErr != nil {
			arm := e.arm
			if arm == "" {
				arm = "top-level"
			}
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s: @postValidate %s expr %q cannot be compiled: %s",
				typ.Name, arm, e.raw, compErr.Error()))
		}
	}
	return errs
}

func oldValueDirectiveValidation(sch *ast.Schema, typ *ast.Definition,
	field *ast.FieldDefinition, dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error

	fieldsArg := dir.Arguments.ForName("fields")
	if fieldsArg == nil {
		// No-argument form — valid on any field, existing behaviour.
		return nil
	}

	// `fields` is only meaningful on edge (object) fields.
	if isScalar(field.Type.Name()) || (sch.Types[field.Type.Name()] != nil &&
		sch.Types[field.Type.Name()].Kind == ast.Enum) {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: @oldValue(fields: [...]) is not allowed on scalar or enum fields; use @oldValue without arguments on scalars.",
			typ.Name, field.Name))
		return errs
	}

	// Walk each dot-separated path through the schema type graph.
	for _, pathVal := range fieldsArg.Value.Children {
		path := pathVal.Value.Raw
		if err := validateOldValuePath(sch, field.Type.Name(), path, dir, typ.Name, field.Name,
			make(map[string]bool)); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// validateOldValuePath validates a single dot-separated path against the schema,
// walking type-by-type at each segment. visited guards against cycles.
func validateOldValuePath(sch *ast.Schema, typeName, path string,
	dir *ast.Directive, parentTypName, parentFieldName string,
	visited map[string]bool) *gqlerror.Error {

	if visited[typeName] {
		return gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @oldValue path %q contains a cycle at type %s",
			parentTypName, parentFieldName, path, typeName)
	}
	visited[typeName] = true
	defer func() { delete(visited, typeName) }()

	def := sch.Types[typeName]
	if def == nil {
		return gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @oldValue references unknown type %s while validating path %q",
			parentTypName, parentFieldName, typeName, path)
	}

	idx := strings.IndexByte(path, '.')
	var head, tail string
	if idx < 0 {
		head = path
	} else {
		head, tail = path[:idx], path[idx+1:]
	}

	fd := def.Fields.ForName(head)
	if fd == nil {
		// A path may name a field that only some implementors of an interface have,
		// such as inWorkspace on the records an attachment is held by. Every
		// implementor that has it must store it the same way, because the path
		// becomes one DQL edge.
		var mismatch string
		fd, mismatch = oldValueFieldOnImplementor(sch, def, head)
		if mismatch != "" {
			return gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s: @oldValue path %q %s",
				parentTypName, parentFieldName, path, mismatch)
		}
	}
	if fd == nil {
		return gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @oldValue path %q references unknown field %q on type %s",
			parentTypName, parentFieldName, path, head, typeName)
	}

	if tail == "" {
		// Leaf reached — valid.
		return nil
	}

	// There is more path to walk — the current field must be an object type.
	nextTypeName := fd.Type.Name()
	if isScalar(nextTypeName) || (sch.Types[nextTypeName] != nil &&
		sch.Types[nextTypeName].Kind == ast.Enum) {
		return gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @oldValue path %q cannot traverse through scalar/enum field %q on type %s",
			parentTypName, parentFieldName, path, head, typeName)
	}

	return validateOldValuePath(sch, nextTypeName, tail, dir, parentTypName, parentFieldName, visited)
}

// oldValueFieldOnImplementor returns a field of that name held by a type that
// implements def, when def is an interface and does not have the field itself.
// A non-empty string says why the field cannot be used.
func oldValueFieldOnImplementor(sch *ast.Schema, def *ast.Definition, head string) (*ast.FieldDefinition, string) {
	if def.Kind != ast.Interface {
		return nil, ""
	}
	var found *ast.FieldDefinition
	var pred, typ, ownerName string
	for _, impl := range sch.PossibleTypes[def.Name] {
		fd := impl.Fields.ForName(head)
		if fd == nil {
			continue
		}
		owner := impl
		if parent := parentInterface(sch, impl, head); parent != nil {
			owner = parent
		}
		p := fieldName(fd, owner.Name)
		t := fd.Type.Name()
		if found == nil {
			found, pred, typ, ownerName = fd, p, t, impl.Name
			continue
		}
		if p != pred || t != typ {
			return nil, fmt.Sprintf("field %q is stored differently by %s and %s, which both implement %s",
				head, ownerName, impl.Name, def.Name)
		}
	}
	return found, ""
}

// cascadeDeleteDirectiveValidation validates the @cascadeDelete directive.
// Rules:
//   - May only appear on edge (non-scalar, non-enum) fields
//   - Not allowed on @remote types, @custom or @lambda fields
//   - depth must be a positive integer if supplied
//   - onlyIfOrphanScope must be "type" or "all" if supplied
//   - filter expr must compile
//   - No circular cascade chains (detected via DFS over @cascadeDelete edges)
func cascadeDeleteDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	// Placement: disallow on @remote types.
	if typ.Directives.ForName(remoteDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @cascadeDelete cannot be used on a @remote type", typ.Name, field.Name)}
	}

	// Placement: disallow on scalar fields and enums (must be an edge field).
	fieldTypeName := field.Type.Name()
	if isScalar(fieldTypeName) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @cascadeDelete can only be used on edge (non-scalar) fields, not %s",
			typ.Name, field.Name, fieldTypeName)}
	}
	if sch.Types[fieldTypeName] != nil && sch.Types[fieldTypeName].Kind == ast.Enum {
		return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @cascadeDelete cannot be used on enum fields", typ.Name, field.Name)}
	}

	// Placement: disallow on @custom and @lambda fields.
	if field.Directives.ForName(customDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @cascadeDelete cannot be used on fields with @custom directive",
			typ.Name, field.Name)}
	}
	if field.Directives.ForName(lambdaDirective) != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @cascadeDelete cannot be used on fields with @lambda directive",
			typ.Name, field.Name)}
	}

	// Validate depth: must be a positive integer if supplied.
	if depthArg := dir.Arguments.ForName("depth"); depthArg != nil && depthArg.Value.Raw != "" {
		d, err := strconv.ParseInt(depthArg.Value.Raw, 10, 64)
		if err != nil || d <= 0 {
			return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s: @cascadeDelete depth must be a positive integer, got %q",
				typ.Name, field.Name, depthArg.Value.Raw)}
		}
	}

	// Validate onlyIfOrphanScope: must be "type" or "all" if supplied.
	if scopeArg := dir.Arguments.ForName("onlyIfOrphanScope"); scopeArg != nil && scopeArg.Value.Raw != "" {
		scope := scopeArg.Value.Raw
		if scope != "type" && scope != "all" {
			return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
				`Type %s; Field %s: @cascadeDelete onlyIfOrphanScope must be "type" or "all", got %q`,
				typ.Name, field.Name, scope)}
		}
	}

	// Validate onlyIfOrphanScope must be "type" or "all" is already validated above; add authMode.
	// Validate authMode: must be "skip", "enforce", or "filter" if supplied.
	if authModeArg := dir.Arguments.ForName("authMode"); authModeArg != nil && authModeArg.Value.Raw != "" {
		mode := authModeArg.Value.Raw
		if mode != "skip" && mode != "enforce" && mode != "filter" {
			return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
				`Type %s; Field %s: @cascadeDelete authMode must be "skip", "enforce", or "filter", got %q`,
				typ.Name, field.Name, mode)}
		}
	}

	// Validate filter CEL expression if supplied.
	if filterArg := dir.Arguments.ForName("filter"); filterArg != nil && filterArg.Value.Raw != "" {
		env := NewExprEvaluationContext(typ.Name, map[string]interface{}{}, nil, nil, AuthCtx{}, "add")
		if _, err := expr.Compile(filterArg.Value.Raw, expr.Env(env.As())); err != nil {
			return []*gqlerror.Error{gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s: @cascadeDelete filter expr %q cannot be compiled: %s",
				typ.Name, field.Name, filterArg.Value.Raw, err.Error())}
		}
	}

	return nil
}

func lambdaOnMutateValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(lambdaOnMutateDirective)
	if dir == nil {
		return nil
	}

	var errs []*gqlerror.Error

	// lambda url must be specified during alpha startup
	if x.LambdaUrl(x.RootNamespace) == "" {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position,
			"Type %s: has the @lambdaOnMutate directive, but the "+
				"`--graphql lambda-url` flag wasn't specified during alpha startup.", typ.Name))
	}

	if typ.Directives.ForName(remoteDirective) != nil {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; @lambdaOnMutate directive not allowed along with @remote directive.",
			typ.Name))
	}

	for _, arg := range dir.Arguments {
		// validate add/update/delete args
		if arg.Value.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				arg.Position,
				"Type %s; %s argument in @lambdaOnMutate directive can only be "+
					"true/false, found: `%s`.",
				typ.Name, arg.Name, arg.Value.String()))
		}
	}

	return errs
}

func generateDirectiveValidation(schema *ast.Schema, typ *ast.Definition) gqlerror.List {
	dir := typ.Directives.ForName(generateDirective)
	if dir == nil {
		return nil
	}

	var errs []*gqlerror.Error

	queryArg := dir.Arguments.ForName(generateQueryArg)
	if queryArg != nil {
		if queryArg.Value.Kind != ast.ObjectValue {
			errs = append(errs, gqlerror.ErrorPosf(
				queryArg.Position,
				"Type %s; query argument for @generate directive should be of type Object.",
				typ.Name))
		}
		// Validate children of queryArg
		getField := queryArg.Value.Children.ForName(generateGetField)
		if getField != nil && getField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				getField.Position,
				"Type %s; get field inside query argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, getField.Raw))
		}

		queryField := queryArg.Value.Children.ForName(generateQueryField)
		if queryField != nil && queryField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				queryField.Position,
				"Type %s; query field inside query argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, queryField.Raw))
		}

		passwordField := queryArg.Value.Children.ForName(generatePasswordField)
		if passwordField != nil && passwordField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				passwordField.Position,
				"Type %s; password field inside query argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, passwordField.Raw))
		}

		aggregateField := queryArg.Value.Children.ForName(generateAggregateField)
		if aggregateField != nil && aggregateField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				aggregateField.Position,
				"Type %s; aggregate field inside query argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, aggregateField.Raw))
		}

		// Reject unknown fields — they are silently ignored by the parser, which can
		// mislead users (e.g. `query: { mutation: false }` has no effect).
		knownQueryFields := map[string]bool{
			generateGetField:       true,
			generateQueryField:     true,
			generatePasswordField:  true,
			generateAggregateField: true,
		}
		for _, child := range queryArg.Value.Children {
			if !knownQueryFields[child.Name] {
				errs = append(errs, gqlerror.ErrorPosf(
					child.Position,
					"Type %s; unknown field %q inside query argument of @generate directive. "+
						"Valid fields are: get, query, password, aggregate.",
					typ.Name, child.Name))
			}
		}
	}

	mutationArg := dir.Arguments.ForName(generateMutationArg)
	if mutationArg != nil {
		if mutationArg.Value.Kind != ast.ObjectValue {
			errs = append(errs, gqlerror.ErrorPosf(
				mutationArg.Position,
				"Type %s; mutation argument for @generate directive should be of type Object.",
				typ.Name))
		}
		// Validate children of mutationArg
		addField := mutationArg.Value.Children.ForName(generateAddField)
		if addField != nil && addField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				addField.Position,
				"Type %s; add field inside mutation argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, addField.Raw))
		}

		updateField := mutationArg.Value.Children.ForName(generateUpdateField)
		if updateField != nil && updateField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				updateField.Position,
				"Type %s; update field inside mutation argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, updateField.Raw))
		}

		deleteField := mutationArg.Value.Children.ForName(generateDeleteField)
		if deleteField != nil && deleteField.Kind != ast.BooleanValue {
			errs = append(errs, gqlerror.ErrorPosf(
				deleteField.Position,
				"Type %s; delete field inside mutation argument of @generate directive can "+
					"only be true/false, found: `%s",
				typ.Name, deleteField.Raw))
		}

		// Reject unknown fields — they are silently ignored by the parser, which can
		// mislead users (e.g. `mutation: { query: false }` has no effect).
		knownMutationFields := map[string]bool{
			generateAddField:    true,
			generateUpdateField: true,
			generateDeleteField: true,
		}
		for _, child := range mutationArg.Value.Children {
			if !knownMutationFields[child.Name] {
				errs = append(errs, gqlerror.ErrorPosf(
					child.Position,
					"Type %s; unknown field %q inside mutation argument of @generate directive. "+
						"Valid fields are: add, update, delete.",
					typ.Name, child.Name))
			}
		}
	}

	subscriptionArg := dir.Arguments.ForName(generateSubscriptionArg)
	if subscriptionArg != nil && subscriptionArg.Value.Kind != ast.BooleanValue {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position,
			"Type %s; subscription argument in @generate directive can only be "+
				"true/false, found: `%s`.",
			typ.Name, subscriptionArg.Value.Raw))
	}

	return errs
}

func customDirectiveValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error

	// 1. Validating custom directive itself
	search := field.Directives.ForName(searchDirective)
	if search != nil {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s; custom directive not allowed along with @search directive.",
			typ.Name, field.Name))
	}

	dgraph := field.Directives.ForName(dgraphDirective)
	if dgraph != nil {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s; custom directive not allowed along with @dgraph directive.",
			typ.Name, field.Name))
	}

	defn := sch.Types[typ.Name]
	id := getIDField(defn, nil)
	xid := getXIDField(defn, nil)
	if !isQueryOrMutationType(typ) {
		if len(id) == 0 && len(xid) == 0 {
			errs = append(errs, gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s; @custom directive is only allowed on fields where the type"+
					" definition has a field with type ID! or a field with @id directive.",
				typ.Name, field.Name))
		}
	}

	// 2. Validating arguments to custom directive
	l := len(dir.Arguments)
	if l == 0 || l > 1 {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: has %d arguments for @custom directive, "+
				"it should contain exactly one of `http` or `dql` arguments.",
			typ.Name, field.Name, l))
	}

	httpArg := dir.Arguments.ForName(httpArg)
	dqlArg := dir.Arguments.ForName(dqlArg)

	if httpArg == nil && dqlArg == nil {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: one of `http` or `dql` arguments must be present for @custom"+
				" directive.",
			typ.Name, field.Name))
		return errs
	}

	// 3.1 Validating dql argument
	if dqlArg != nil {
		if typ.Name != "Query" {
			errs = append(errs, gqlerror.ErrorPosf(
				dqlArg.Position,
				"Type %s; Field %s: @custom directive with `dql` can be used only on queries.",
				typ.Name, field.Name))
		}
		if dqlArg.Value.Kind != ast.StringValue && dqlArg.Value.Kind != ast.BlockValue {
			errs = append(errs, gqlerror.ErrorPosf(
				dqlArg.Position,
				"Type %s; Field %s: dql argument for @custom directive must be of type String.",
				typ.Name, field.Name))
		}
		if strings.TrimSpace(dqlArg.Value.Raw) == "" {
			errs = append(errs, gqlerror.ErrorPosf(
				dqlArg.Position,
				"Type %s; Field %s: dql argument for @custom directive must not be empty.",
				typ.Name, field.Name))
		}
		// TODO: parse the DQL request here and validate it for errors. Not doing it now because the
		// dql.Parse() method requires the variables to be present with the query, which can't be
		// there at schema input time. Also check for following special conditions:
		// * same query name as GraphQL
		// * correct return type mapping
		// * correct field aliases
		// * correct argument names in comparison to GraphQL args, their types
		for _, arg := range field.Arguments {
			if arg.Type.NamedType == "" || !isScalar(arg.Type.Name()) {
				errs = append(errs, gqlerror.ErrorPosf(
					dqlArg.Position,
					"Type %s; Field %s: Argument %s: must be of a scalar type. "+
						"@custom DQL queries accept only scalar arguments.",
					typ.Name, field.Name, arg.Name))
			}
		}

		// if there was dql, always return no matter we found errors or not,
		// as rest of the validation is for http arg, and http won't be present together with dql
		return errs
	}

	// 3.2 Validating http argument
	// if we reach here, it means that httpArg != nil
	if httpArg.Value.String() == "" {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s: http argument for @custom directive should not be empty.",
			typ.Name, field.Name))
		return errs
	}
	if httpArg.Value.Kind != ast.ObjectValue {
		errs = append(errs, gqlerror.ErrorPosf(
			httpArg.Position,
			"Type %s; Field %s: http argument for @custom directive should be of type Object.",
			typ.Name, field.Name))
	}

	// Start validating children of http argument

	// 4. Validating url
	httpUrl := httpArg.Value.Children.ForName(httpUrl)
	if httpUrl == nil {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s; url field inside @custom directive is mandatory.", typ.Name,
			field.Name))
		return errs
	}
	parsedURL, err := url.ParseRequestURI(httpUrl.Raw)
	if err != nil {
		errs = append(errs, gqlerror.ErrorPosf(
			httpUrl.Position,
			"Type %s; Field %s; url field inside @custom directive is invalid.", typ.Name,
			field.Name))
		return errs
	}

	// collect all the url variables
	type urlVar struct {
		varName  string
		location string // path or query
	}
	elems := strings.Split(parsedURL.Path, "/")
	urlVars := make([]urlVar, 0)
	for _, elem := range elems {
		if strings.HasPrefix(elem, "$") {
			urlVars = append(urlVars, urlVar{varName: elem[1:], location: "path"})
		}
	}
	for _, valList := range parsedURL.Query() {
		for _, val := range valList {
			if strings.HasPrefix(val, "$") {
				urlVars = append(urlVars, urlVar{varName: val[1:], location: "query"})
			}
		}
	}
	// will be used later while validating graphql field for @custom
	urlHasParams := len(urlVars) > 0
	// check errors for url variables
	for _, v := range urlVars {
		if !isQueryOrMutationType(typ) {
			// For fields url variables come from the fields defined within the type. So we
			// check that they should be a valid field in the type definition.
			fd := defn.Fields.ForName(v.varName)
			if fd == nil {
				errs = append(errs, gqlerror.ErrorPosf(
					httpUrl.Position,
					"Type %s; Field %s; url %s inside @custom directive uses a field %s that is "+
						"not defined.", typ.Name, field.Name, v.location, v.varName))
				continue
			}
			if v.location == "path" && !fd.Type.NonNull {
				errs = append(errs, gqlerror.ErrorPosf(
					httpUrl.Position,
					"Type %s; Field %s; url %s inside @custom directive uses a field %s that "+
						"can be null.", typ.Name, field.Name, v.location, v.varName))
			}
		} else {
			arg := field.Arguments.ForName(v.varName)
			if arg == nil {
				errs = append(errs, gqlerror.ErrorPosf(
					httpUrl.Position,
					"Type %s; Field %s; url %s inside @custom directive uses an argument %s that "+
						"is not defined.", typ.Name, field.Name, v.location, v.varName))
				continue
			}
			if v.location == "path" && !arg.Type.NonNull {
				errs = append(errs, gqlerror.ErrorPosf(
					httpUrl.Position,
					"Type %s; Field %s; url %s inside @custom directive uses an argument %s"+
						" that can be null.", typ.Name, field.Name, v.location, v.varName))
			}
		}
	}

	// 5. Validating method
	method := httpArg.Value.Children.ForName(httpMethod)
	if method == nil {
		errs = append(errs, gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s; method field inside @custom directive is mandatory.", typ.Name,
			field.Name))
	} else if !(method.Raw == "GET" || method.Raw == "POST" || method.Raw == "PUT" || method.
		Raw == "PATCH" || method.Raw == "DELETE") {
		errs = append(errs, gqlerror.ErrorPosf(
			method.Position,
			"Type %s; Field %s; method field inside @custom directive can only be GET/POST/PUT"+
				"/PATCH/DELETE.",
			typ.Name, field.Name))
	}

	// 6. Validating mode
	mode := httpArg.Value.Children.ForName(mode)
	var isBatchMode bool
	if mode != nil {
		op := mode.Raw
		isSSEOnQuery := op == SSE && typ.Name == "Query" && field.Directives.ForName(subscriptionDirective) != nil

		if isQueryOrMutationType(typ) && !isSSEOnQuery {
			errs = append(errs, gqlerror.ErrorPosf(
				mode.Position,
				"Type %s; Field %s; mode field inside @custom directive can't be "+
					"present on Query/Mutation.", typ.Name, field.Name))
		}

		if op != SINGLE && op != BATCH && !isSSEOnQuery {
			errs = append(errs, gqlerror.ErrorPosf(
				mode.Position,
				"Type %s; Field %s; mode field inside @custom directive can only be "+
					"SINGLE/BATCH.", typ.Name, field.Name))
		}

		isBatchMode = op == BATCH
		if isBatchMode && urlHasParams {
			errs = append(errs, gqlerror.ErrorPosf(
				httpUrl.Position,
				"Type %s; Field %s; has parameters in url inside @custom directive while"+
					" mode is BATCH, url can't contain parameters if mode is BATCH.",
				typ.Name, field.Name))
		}
	}

	// 7. Validating graphql combination with url params, method and body
	body := httpArg.Value.Children.ForName(httpBody)
	graphql := httpArg.Value.Children.ForName(httpGraphql)
	if graphql != nil {
		if urlHasParams {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s; has parameters in url along with graphql field inside"+
					" @custom directive, url can't contain parameters if graphql field is present.",
				typ.Name, field.Name))
		}
		if method.Raw != "POST" {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s; has method %s while graphql field is also present inside"+
					" @custom directive, method can only be POST if graphql field is present.",
				typ.Name, field.Name, method.Raw))
		}
		if !isBatchMode {
			if body != nil {
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; Field %s; has both body and graphql field inside @custom directive, "+
						"they can't be present together.",
					typ.Name, field.Name))
			}
		} else {
			if body == nil {
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; Field %s; both body and graphql field inside @custom directive "+
						"are required if mode is BATCH.",
					typ.Name, field.Name))
			}
		}
	}

	// 8. Validating body
	var requiredFields map[string]bool
	if body != nil {
		_, requiredFields, err = parseBodyTemplate(body.Raw, graphql == nil)
		if err != nil {
			errs = append(errs, gqlerror.ErrorPosf(body.Position,
				"Type %s; Field %s; body template inside @custom directive could not be parsed: %s",
				typ.Name, field.Name, err.Error()))
		}
		// Validating params to body template for Query/Mutation types. For other types the
		// validation is performed later along with graphql.
		if isQueryOrMutationType(typ) {
			for fname := range requiredFields {
				fd := field.Arguments.ForName(fname)
				if fd == nil {
					errs = append(errs, gqlerror.ErrorPosf(body.Position,
						"Type %s; Field %s; body template inside @custom directive uses an"+
							" argument %s that is not defined.", typ.Name, field.Name, fname))
				}
			}
		}
	}

	// 9. Validating graphql
	var graphqlOpDef *ast.OperationDefinition
	if graphql != nil {
		// TODO: we should actually construct *ast.Schema from remote introspection response, and
		// first validate that schema and then validate this graphql query against that schema
		// using:
		//		validator.Validate(schema *Schema, doc *QueryDocument)
		// This will help in keeping the custom validation code at a minimum. Lot of cases like:
		//		*	undefined variables being used in query,
		//		*	multiple args with same name at the same level in query, etc.
		// will get checked with the default validation itself.
		// Added an issue in gqlparser to allow building ast.Schema from Introspection response
		// similar to graphql-js utilities: https://github.com/dgraph-io/gqlparser/issues/125
		// Once that is closed, we should be able to do this.
		queryDoc, gqlErr := parser.ParseQuery(&ast.Source{Input: graphql.Raw})
		if gqlErr != nil {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: unable to parse graphql in @custom directive because: %s",
				typ.Name, field.Name, gqlErr.Message))
			return errs
		}
		opCount := len(queryDoc.Operations)
		if opCount == 0 || opCount > 1 {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found %d operations, "+
					"it can have exactly one operation.", typ.Name, field.Name, opCount))
			return errs
		}
		graphqlOpDef = queryDoc.Operations[0]
		if graphqlOpDef.Operation != "query" && graphqlOpDef.Operation != "mutation" {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found `%s` operation, "+
					"it can only have query/mutation.", typ.Name, field.Name,
				graphqlOpDef.Operation))
		}
		if graphqlOpDef.Name != "" {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found operation with "+
					"name `%s`, it can't have a name.", typ.Name, field.Name, graphqlOpDef.Name))
		}
		if graphqlOpDef.VariableDefinitions != nil {
			if isQueryOrMutationType(typ) {
				for _, vd := range graphqlOpDef.VariableDefinitions {
					ad := field.Arguments.ForName(vd.Variable)
					if ad == nil {
						errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
							"Type %s; Field %s; @custom directive, graphql variables must use "+
								"fields defined within the type, found `%s`.", typ.Name,
							field.Name, vd.Variable))
					}
				}
			} else if !isBatchMode {
				// For BATCH mode we already verify that body should use fields defined inside the
				// parent type.
				requiredFields = make(map[string]bool)
				for _, vd := range graphqlOpDef.VariableDefinitions {
					requiredFields[vd.Variable] = true
				}
			}
		}
		if graphqlOpDef.Directives != nil {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found operation with "+
					"directives, it can't have any directives.", typ.Name, field.Name))
		}
		opSelSetCount := len(graphqlOpDef.SelectionSet)
		if opSelSetCount == 0 || opSelSetCount > 1 {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found %d fields inside "+
					"operation `%s`, it can have exactly one field.", typ.Name, field.Name,
				opSelSetCount, graphqlOpDef.Operation))
		}
		query := graphqlOpDef.SelectionSet[0].(*ast.Field)
		if query.Alias != query.Name {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found %s `%s` with alias"+
					" `%s`, it can't have any alias.",
				typ.Name, field.Name, graphqlOpDef.Operation, query.Name, query.Alias))
		}
		// There can't be any ObjectDefinition as it is a query document; if there were, parser
		// would have given error. So not checking that query.ObjectDefinition is nil
		if query.Directives != nil {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found %s `%s` with "+
					"directives, it can't have any directives.",
				typ.Name, field.Name, graphqlOpDef.Operation, query.Name))
		}
		if len(query.SelectionSet) != 0 {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, found %s `%s` with a "+
					"selection set, it can't have any selection set.",
				typ.Name, field.Name, graphqlOpDef.Operation, query.Name))
		}
		// Validate that argument values used within remote query are from variable definitions.
		if len(query.Arguments) > 0 {
			// validate the specific input requirements for BATCH mode
			if isBatchMode {
				if len(query.Arguments) != 1 || query.Arguments[0].Value.Kind != ast.Variable {
					errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
						"Type %s; Field %s: inside graphql in @custom directive, for BATCH "+
							"mode, %s `%s` can have only one argument whose value should "+
							"be a variable.",
						typ.Name, field.Name, graphqlOpDef.Operation, query.Name))
					return errs
				}
				argVal := query.Arguments[0].Value.Raw
				vd := graphqlOpDef.VariableDefinitions.ForName(argVal)
				if vd == nil {
					errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
						"Type %s; Field %s; @custom directive, graphql must use fields with "+
							"a variable definition, found `%s`.", typ.Name, field.Name, argVal))
				}
			} else {
				var bodyBuilder strings.Builder
				comma := ","
				bodyBuilder.WriteString("{")
				for i, arg := range query.Arguments {
					if i == len(query.Arguments)-1 {
						comma = ""
					}
					bodyBuilder.WriteString(arg.Name)
					bodyBuilder.WriteString(":")
					bodyBuilder.WriteString(arg.Value.String())
					bodyBuilder.WriteString(comma)
				}
				bodyBuilder.WriteString("}")
				_, requiredVars, err := parseBodyTemplate(bodyBuilder.String(), false)
				if err != nil {
					errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
						"Type %s; Field %s: inside graphql in @custom directive, "+
							"error in parsing arguments for %s `%s`: %s.", typ.Name, field.Name,
						graphqlOpDef.Operation, query.Name, err.Error()))
				}
				for varName := range requiredVars {
					vd := graphqlOpDef.VariableDefinitions.ForName(varName)
					if vd == nil {
						errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
							"Type %s; Field %s; @custom directive, graphql must use fields with "+
								"a variable definition, found `%s`.", typ.Name, field.Name, varName))
					}
				}
			}
		}
	}

	// 10. Validating params to body/graphql template for fields in types other than Query/Mutation
	if !isQueryOrMutationType(typ) {
		var idField, xidField string
		if len(id) > 0 {
			idField = id[0].Name
		}
		if len(xid) > 0 {
			xidField = xid[0].Name
		}

		if field.Name == idField || field.Name == xidField {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; Field %s; custom directive not allowed on field of type ID! or field "+
					"with @id directive.", typ.Name, field.Name))
		}

		// TODO - We also need to have point no. 2 validation for custom queries/mutation.
		// Add that later.

		// 1. The required fields within the body/graphql template should contain an ID! field
		// or a field with @id directive as we use that to do de-duplication before resolving
		// these entities from the remote endpoint.
		// 2. All the required fields should be defined within this type.
		// 3. The required fields for a given field can't contain this field itself.
		// 4. All required fields should be of scalar type
		if body != nil || graphql != nil {
			var errPos *ast.Position
			var errIn string
			switch {
			case body != nil:
				errPos = body.Position
				errIn = "body template"
			case graphql != nil:
				errPos = graphql.Position
				errIn = "graphql"
			default:
				// this case is not possible, as requiredFields will have non-0 length only if there was
				// some body or graphql. Written only to satisfy logic flow, so that errPos is always
				// non-nil.
				errPos = dir.Position
				errIn = "@custom"
			}

			requiresID := false
			for fname := range requiredFields {
				if fname == field.Name {
					errs = append(errs, gqlerror.ErrorPosf(errPos,
						"Type %s; Field %s; @custom directive, %s can't require itself.",
						typ.Name, field.Name, errIn))
				}

				fd := typ.Fields.ForName(fname)
				if fd == nil {
					errs = append(errs, gqlerror.ErrorPosf(errPos,
						"Type %s; Field %s; @custom directive, %s must use fields defined "+
							"within the type, found `%s`.", typ.Name, field.Name, errIn, fname))
					continue
				}

				typName := fd.Type.Name()
				if !isScalar(typName) {
					errs = append(errs, gqlerror.ErrorPosf(errPos,
						"Type %s; Field %s; @custom directive, %s must use scalar fields, "+
							"found field `%s` of type `%s`.", typ.Name, field.Name, errIn,
						fname, typName))
				}

				if hasCustomOrLambda(fd) {
					errs = append(errs, gqlerror.ErrorPosf(errPos,
						"Type %s; Field %s; @custom directive, %s can't use another field with "+
							"@custom/@lambda directive, found field `%s` with @custom/@lambda.",
						typ.Name, field.Name, errIn, fname))
				}

				if fname == idField || fname == xidField {
					requiresID = true
				}
			}
			if !requiresID {
				errs = append(errs, gqlerror.ErrorPosf(errPos,
					"Type %s; Field %s: @custom directive, %s must use a field with type "+
						"ID! or a field with @id directive.", typ.Name, field.Name, errIn))
			}
		}
	}

	// 12. Finally validate the given graphql operation on remote server, when all locally doable
	// validations have finished
	var skip bool
	iHeaders := make(map[string]string)
	if body != nil || graphql != nil {
		var errPos *ast.Position
		switch {
		case body != nil:
			errPos = body.Position
		case graphql != nil:
			errPos = graphql.Position
		default:
			// this case is not possible, as requiredFields will have non-0 length only if there was
			// some body or graphql. Written only to satisfy logic flow, so that errPos is always
			// non-nil.
			errPos = dir.Position
		}
		si := httpArg.Value.Children.ForName("skipIntrospection")
		if si != nil {
			skip, err = strconv.ParseBool(si.Raw)
			if err != nil {
				errs = append(errs, gqlerror.ErrorPosf(errPos,
					"Type %s; Field %s; skipIntrospection in @custom directive can only be "+
						"true/false, found: `%s`.",
					typ.Name, field.Name, si.Raw))
			}
		}

		forwardHeaders := httpArg.Value.Children.ForName("forwardHeaders")
		fHeaders := make(map[string]bool)
		if forwardHeaders != nil {
			for _, h := range forwardHeaders.Children {
				key := strings.Split(h.Value.Raw, ":")
				if len(key) > 2 {
					return append(errs, gqlerror.ErrorPosf(
						errPos,
						"Type %s; Field %s; forwardHeaders in @custom directive should be of the form "+
							"'remote_headername:local_headername' or just 'headername'"+
							", found: `%s`.",
						typ.Name,
						field.Name,
						h.Value.Raw,
					))
				}
				fHeaders[key[0]] = true
			}
		}

		secretHeaders := httpArg.Value.Children.ForName("secretHeaders")
		if secretHeaders != nil {
			for _, h := range secretHeaders.Children {
				secretKey := strings.Split(h.Value.Raw, ":")
				if len(secretKey) > 2 {
					return append(errs, gqlerror.ErrorPosf(
						errPos,
						"Type %s; Field %s; secretHeaders in @custom directive should be of the form "+
							"'remote_headername:local_headername' or just 'headername'"+
							", found: `%s`.",
						typ.Name,
						field.Name,
						h.Value.Raw,
					))
				}
				if fHeaders[secretKey[0]] {
					return append(errs, gqlerror.ErrorPosf(
						errPos,
						"Type %s; Field %s; secretHeaders and forwardHeaders in @custom directive cannot have overlapping headers"+
							", found: `%s`.",
						typ.Name,
						field.Name,
						h.Value.Raw,
					))
				}
			}
		}

		introspectionHeaders := httpArg.Value.Children.ForName("introspectionHeaders")
		if introspectionHeaders != nil {
			for _, h := range introspectionHeaders.Children {
				key := strings.Split(h.Value.Raw, ":")
				if len(key) == 1 {
					key = []string{h.Value.Raw, h.Value.Raw}
				}
				if len(key) > 2 {
					return append(errs, gqlerror.ErrorPosf(
						errPos,
						"Type %s; Field %s; introspectionHeaders in @custom directive should be of the form "+
							"'remote_headername:local_headername' or just 'headername'"+
							", found: `%s`.",
						typ.Name,
						field.Name,
						h.Value.Raw,
					))
				}
				iHeaders[key[0]] = key[1]
			}
		}
	}

	if errs != nil {
		return errs
	}

	if graphql != nil && !skip && graphqlOpDef != nil {
		headers := http.Header{}
		for key, val := range iHeaders {
			// We try and fetch the value from the stored secrets.
			value, ok := secrets[val]
			if !ok {
				return append(errs, gqlerror.ErrorPosf(
					graphql.Position,
					"Type %s; Field %s; introspectionHeaders in @custom directive should use secrets to "+
						"store the header value. To do that specify `%s` in this format '#Dgraph.Secret name value' "+
						"at the bottom of your schema file.",
					typ.Name,
					field.Name,
					val,
				))
			}
			headers.Add(key, string(value))
		}
		if err := validateRemoteGraphql(&remoteGraphqlMetadata{
			parentType:   typ,
			parentField:  field,
			graphqlOpDef: graphqlOpDef,
			isBatch:      isBatchMode,
			url:          httpUrl.Raw,
			headers:      headers,
			schema:       sch,
		}); err != nil {
			errs = append(errs, gqlerror.ErrorPosf(graphql.Position,
				"Type %s; Field %s: inside graphql in @custom directive, %s",
				typ.Name, field.Name, err.Error()))
		}
	}

	return errs
}

func idValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	if field.Type.NamedType == "String" ||
		field.Type.NamedType == "Int" ||
		field.Type.NamedType == "Int64" {

		var inherited bool
		for _, implements := range sch.Implements[typ.Name] {
			if implements.Fields.ForName(field.Name) != nil {
				inherited = true
			}
		}
		if typ.Kind != "INTERFACE" && hasInterfaceArg(field) && !inherited {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @id field with interface argument can only be defined"+
					" in interface,not in Type", typ.Name, field.Name)}
		}
		return nil
	}
	return []*gqlerror.Error{gqlerror.ErrorPosf(
		dir.Position,
		"Type %s; Field %s: with @id directive must be of type String, Int or Int64, not %s",
		typ.Name, field.Name, field.Type.String())}

}

func apolloKeyValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	dirList := typ.Directives.ForNames(apolloKeyDirective)
	if len(dirList) == 0 {
		return nil
	}

	if len(dirList) > 1 {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dirList[1].Position,
			"Type %s; @key directive should not be defined more than once.", typ.Name)}
	}
	dir := dirList[0]
	arg := dir.Arguments.ForName(apolloKeyArg)
	if arg == nil || arg.Value.Raw == "" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Argument %s inside @key directive must be defined.", typ.Name, apolloKeyArg)}
	}

	fld := typ.Fields.ForName(arg.Value.Raw)
	if fld == nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			arg.Position,
			"Type %s; @key directive uses a field %s which is not defined inside the type.", typ.Name, arg.Value.Raw)}
	}

	if !(isID(fld) || hasIDDirective(fld)) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			arg.Position,
			"Type %s: Field %s: used inside @key directive should be of type ID or have @id directive.",
			typ.Name,
			fld.Name,
		)}
	}

	remoteDirective := typ.Directives.ForName(remoteDirective)
	if remoteDirective != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			remoteDirective.Definition.Position,
			"Type %s; @remote directive cannot be defined with @key directive", typ.Name)}
	}
	return nil
}

func apolloExtendsValidation(sch *ast.Schema, typ *ast.Definition) gqlerror.List {
	extendsDirective := typ.Directives.ForName(apolloExtendsDirective)
	if extendsDirective == nil {
		return nil
	}
	keyDirective := typ.Directives.ForName(apolloKeyDirective)
	if keyDirective == nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			extendsDirective.Definition.Position,
			"Type %s; Type Extension cannot be defined without @key directive", typ.Name)}
	}
	remoteDirective := typ.Directives.ForName(remoteDirective)
	if remoteDirective != nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			remoteDirective.Definition.Position,
			"Type %s; @remote directive cannot be defined with @extends directive", typ.Name)}
	}
	return nil
}

func apolloRequiresValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	extendsDirective := typ.Directives.ForName(apolloExtendsDirective)
	if extendsDirective == nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s: Field %s: @requires directive can only be defined on fields in type extensions. "+
				"i.e., the type must have `@extends` or use `extend` keyword.",
			typ.Name,
			field.Name,
		)}
	}

	arg := dir.Arguments.ForName(apolloKeyArg)
	if arg == nil || arg.Value.Raw == "" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Argument %s inside @requires directive must be defined.", typ.Name, apolloKeyArg)}
	}

	fldList := strings.Fields(arg.Value.Raw)
	for _, fld := range fldList {
		fldDefn := typ.Fields.ForName(fld)
		if fldDefn == nil {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; @requires directive uses a field %s which is not defined inside the type.", typ.Name, fld)}
		}
		if !hasExternal(fldDefn) {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s must be @external.", typ.Name, fld)}
		}
	}
	return nil
}

func apolloProvidesValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	fldTypeDefn := sch.Types[field.Type.Name()]
	keyDirective := fldTypeDefn.Directives.ForName(apolloKeyDirective)
	if keyDirective == nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Field %s does not return a type that has a @key.", typ.Name, field.Name)}
	}

	arg := dir.Arguments.ForName(apolloKeyArg)
	if arg == nil || arg.Value.Raw == "" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s; Argument %s inside @provides directive must be defined.", typ.Name, apolloKeyArg)}
	}

	fldList := strings.Fields(arg.Value.Raw)
	for _, fld := range fldList {
		fldDefn := fldTypeDefn.Fields.ForName(fld)
		if fldDefn == nil {
			return []*gqlerror.Error{gqlerror.ErrorPosf(
				dir.Position,
				"Type %s; Field %s: @provides field %s doesn't exist for type %s.",
				typ.Name,
				field.Name,
				fld,
				fldTypeDefn.Name,
			)}
		}
	}
	return nil
}

func apolloExternalValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	extendsDirective := typ.Directives.ForName(apolloExtendsDirective)
	if extendsDirective == nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s: Field %s: @external directive can only be defined on fields in type extensions. "+
				"i.e., the type must have `@extends` or use `extend` keyword.",
			typ.Name,
			field.Name,
		)}
	}

	if hasCustomOrLambda(field) {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s: Field %s: @external directive can not be defined on  fields with @custom or @lambda directive.",
			typ.Name,
			field.Name,
		)}
	}

	if !isKeyField(field, typ) {
		directiveList := []string{inverseDirective, searchDirective, dgraphDirective, idDirective, orderedDirective}
		for _, directive := range directiveList {
			dirDefn := field.Directives.ForName(directive)
			if dirDefn != nil {
				return []*gqlerror.Error{gqlerror.ErrorPosf(
					dirDefn.Position,
					"Type %s: Field %s: @%s directive can not be defined on @external fields that are not @key.",
					typ.Name,
					field.Name,
					directive,
				)}
			}
		}
	}
	return nil
}

func remoteResponseValidation(sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	remoteDirectiveDefn := typ.Directives.ForName(remoteDirective)
	if remoteDirectiveDefn == nil {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s: Field %s: @remoteResponse directive can only be defined on fields of @remote type.",
			typ.Name,
			field.Name,
		)}
	}

	arg := dir.Arguments.ForName("name")
	if arg == nil || arg.Value.Raw == "" {
		return []*gqlerror.Error{gqlerror.ErrorPosf(
			dir.Position,
			"Type %s: Field %s: Argument %s inside @remoteResponse directive must be defined.",
			typ.Name,
			field.Name,
			"name",
		)}
	}
	return nil
}

func searchMessage(sch *ast.Schema, field *ast.FieldDefinition) string {
	var possibleSearchArgs []string
	for name, typ := range supportedSearches {
		if typ.gqlType == field.Type.Name() {
			possibleSearchArgs = append(possibleSearchArgs, name)
		}
	}

	switch {
	case len(possibleSearchArgs) == 1 || sch.Types[field.Type.Name()].Kind == ast.Enum:
		return "are searchable by just @search"
	case len(possibleSearchArgs) == 0:
		return "can't have the @search directive"
	default:
		sort.Strings(possibleSearchArgs)
		return fmt.Sprintf(
			"can have @search by %s and %s",
			strings.Join(possibleSearchArgs[:len(possibleSearchArgs)-1], ", "),
			possibleSearchArgs[len(possibleSearchArgs)-1])
	}
}

func isScalar(s string) bool {
	_, ok := inbuiltTypeToDgraph[s]
	return ok
}

func isReservedArgument(name string) bool {
	switch name {
	case "first", "offset", "filter", "order":
		return true
	}
	return false
}

func isReservedKeyWord(name string) bool {
	reservedTypeNames := map[string]bool{
		// Reserved Type names
		"uid":          true,
		"Subscription": true,
		"Point":        true,
	}

	caseInsensitiveKeywords := map[string]bool{
		"as": true, // this is reserved keyword because DQL uses this for variables
	}

	if isScalar(name) || isQueryOrMutation(name) || reservedTypeNames[name] ||
		caseInsensitiveKeywords[strings.ToLower(name)] {
		return true
	}

	return false
}

func isQueryOrMutationType(typ *ast.Definition) bool {
	return typ.Kind == ast.Object && isQueryOrMutation(typ.Name)
}

func isQueryOrMutation(name string) bool {
	return name == "Query" || name == "Mutation"
}

func bypassAuthValidation(
	sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {

	var errs []*gqlerror.Error

	targetTypeName := field.Type.Name()

	// 1. Validate 'if' expression if present
	if ifArg := dir.Arguments.ForName("if"); ifArg != nil && ifArg.Value != nil && strings.TrimSpace(ifArg.Value.Raw) != "" {
		exprVal := strings.TrimSpace(ifArg.Value.Raw)
		env := NewExprEvaluationContext(targetTypeName, map[string]interface{}{}, nil, nil, AuthCtx{}, "query")
		if _, compErr := expr.Compile(exprVal, expr.Env(env.As())); compErr != nil {
			var pos *ast.Position
			if ifArg.Position != nil {
				pos = ifArg.Position
			} else {
				pos = dir.Position
			}
			errs = append(errs, gqlerror.ErrorPosf(pos,
				"Type %s; Field %s: @bypassAuth if expr %q cannot be compiled: %s",
				typ.Name, field.Name, exprVal, compErr.Error()))
		}
	}

	exceptArg := dir.Arguments.ForName("except")
	if exceptArg == nil {
		return errs
	}

	targetTypeDef := sch.Types[targetTypeName]
	if targetTypeDef == nil {
		return errs
	}

	validIdentifiers := make(map[string]bool)
	validFields := make(map[string]bool)
	validIdentifiers[targetTypeName] = true

	// Add implemented interfaces (e.g., CommonWorkspaceMember)
	for _, ifaceName := range targetTypeDef.Interfaces {
		validIdentifiers[ifaceName] = true
	}

	// Add relationship fields carrying @cascadeAuth
	for _, f := range targetTypeDef.Fields {
		validIdentifiers[f.Name] = true
		validFields[f.Name] = true
	}
	for _, item := range exceptArg.Value.Children {
		exceptValue := item.Value.Raw

		var pos *ast.Position
		if item.Position != nil {
			pos = item.Position
		} else {
			pos = dir.Position
		}

		// 1. Shorthand Match (".application")
		if strings.HasPrefix(exceptValue, ".") {
			fieldName := strings.TrimPrefix(exceptValue, ".")
			if !validFields[fieldName] {
				errs = append(errs, gqlerror.ErrorPosf(pos,
					"Type %s; Field %s: @bypassAuth excepts field shorthand '%s', but '%s' is not a valid relationship field on target type '%s'.",
					typ.Name, field.Name, exceptValue, fieldName, targetTypeName))
			}
			continue
		}

		// 2. Fully Qualified Path Match ("Candidate.application")
		if strings.Contains(exceptValue, ".") {
			parts := strings.Split(exceptValue, ".")
			if len(parts) != 2 || parts[0] != targetTypeName || !validFields[parts[1]] {
				errs = append(errs, gqlerror.ErrorPosf(pos,
					"Type %s; Field %s: @bypassAuth excepts fully qualified path '%s', but it must follow the format '%s.relation_field' where field exists on target type.",
					typ.Name, field.Name, exceptValue, targetTypeName))
			}
			continue
		}

		// 3. Bare Identifier Match ("application")
		if !validIdentifiers[exceptValue] {
			errs = append(errs, gqlerror.ErrorPosf(pos,
				"Type %s; Field %s: @bypassAuth excepts '%s', but '%s' is not a valid type, interface, or field name on target type '%s'.",
				typ.Name, field.Name, exceptValue, exceptValue, targetTypeName))
		}
	}

	return errs
}
