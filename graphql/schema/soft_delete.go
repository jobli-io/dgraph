/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"sort"
	"strconv"
	"strings"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
	"github.com/dgraph-io/gqlparser/v2/parser"
)

// Soft delete, as a schema declares it.
//
// @softDelete on a type or an interface names the fields that mark a record as deleted
// without removing it:
//
//	flag      Boolean   true while the record is deleted
//	at        DateTime  when it was deleted (optional)
//	unit      an edge   the record of the delete it went in (optional)
//	picked    Boolean   true on a record the delete named, as against one that went
//	                    with its owner (optional)
//	required  Boolean   a record of this type is deleted for good only once flagged
//	limit     Int       the most records one delete may take with it
//	pending   Boolean   a field of the unit's type: true while a delete that was started
//	                    in slices has records left to take (optional, needs `unit`).
//	                    With it, a delete past the limit is started in slices in place
//	                    of being refused, for whatever reads the field to carry on
//
// A type takes each argument from itself first, then from the interfaces it implements,
// so an interface declares the fields once and a type adds `required` where it wants it.
//
// @cascadeDelete(soft: true) on an edge marks the child as owned: it is flagged when its
// owner is, in the same transaction, and cannot be unflagged while an owner is flagged.
// The resolvers that hold those rules are in resolve/soft_delete.go.

// SoftDeleteConfig is what @softDelete declares for one type, with the predicates the
// named fields are stored under.
type SoftDeleteConfig struct {
	Flag, At, Unit, Picked                 string
	FlagPred, AtPred, UnitPred, PickedPred string
	// UnitInversePred is the unit's own edge back to the records it holds, if the unit
	// field has an inverse; UnitInverseList whether that edge is a list.
	UnitInversePred string
	UnitInverseList bool
	Required        bool
	Limit           int
	// PendingPred is the predicate, on the unit's type, of the field `pending` names.
	PendingPred string
	// IncludeClaim names the claim that, true in a caller's token, shows them the
	// flagged records a query otherwise leaves out.
	IncludeClaim string
}

// softOwnerRef names one @cascadeDelete(soft: true) edge: the owner's type and field.
type softOwnerRef struct {
	owner, field string
}

var softDeleteFieldArgs = []string{"flag", "at", "unit", "picked"}

// softDeleteArgs returns the arguments of @softDelete as they hold for def: its
// interfaces' in the order written, then its own over them. nil if none declares it.
func softDeleteArgs(sch *ast.Schema, def *ast.Definition) map[string]string {
	if sch == nil || def == nil {
		return nil
	}
	var args map[string]string
	read := func(d *ast.Definition) {
		dir := d.Directives.ForName(softDeleteDirective)
		if dir == nil {
			return
		}
		if args == nil {
			args = map[string]string{}
		}
		for _, a := range dir.Arguments {
			if a.Value != nil {
				args[a.Name] = a.Value.Raw
			}
		}
	}
	for _, name := range def.Interfaces {
		if i := sch.Types[name]; i != nil {
			read(i)
		}
	}
	read(def)
	return args
}

// SoftDelete returns what @softDelete declares for this type; nil if nothing does, or
// no flag is named.
func (t *astType) SoftDelete() *SoftDeleteConfig {
	if t == nil || t.inSchema == nil {
		return nil
	}
	args := softDeleteArgs(t.inSchema.schema, t.inSchema.schema.Types[t.Name()])
	if args["flag"] == "" {
		return nil
	}
	cfg := &SoftDeleteConfig{
		Flag:     args["flag"],
		At:       args["at"],
		Unit:     args["unit"],
		Picked:   args["picked"],
		Required: args["required"] == "true",

		IncludeClaim: args["includeClaim"],
	}
	if n, err := strconv.Atoi(args["limit"]); err == nil && n > 0 {
		cfg.Limit = n
	}
	cfg.FlagPred = t.DgraphPredicate(cfg.Flag)
	if cfg.At != "" {
		cfg.AtPred = t.DgraphPredicate(cfg.At)
	}
	if cfg.Picked != "" {
		cfg.PickedPred = t.DgraphPredicate(cfg.Picked)
	}
	if cfg.Unit != "" {
		cfg.UnitPred = t.DgraphPredicate(cfg.Unit)
		if f := t.Field(cfg.Unit); f != nil {
			if inv := f.Inverse(); inv != nil {
				cfg.UnitInversePred = inv.DgraphPredicate()
				cfg.UnitInverseList = inv.Type().ListType() != nil
			}
			if name := args["pending"]; name != "" {
				if pending := f.Type().Field(name); pending != nil {
					cfg.PendingPred = pending.DgraphPredicate()
				}
			}
		}
	}
	if cfg.FlagPred == "" {
		return nil
	}
	return cfg
}

// SoftCascadeFields returns the fields of this type marked @cascadeDelete(soft: true).
func (t *astType) SoftCascadeFields() []FieldDefinition {
	var owned []FieldDefinition
	for _, f := range t.CascadeDeleteFields() {
		if cfg := f.CascadeDeleteConfig(); cfg != nil && cfg.Soft {
			owned = append(owned, f)
		}
	}
	return owned
}

// SoftOwnerFields returns the fields of this type that point back at an owner: the
// inverse of every @cascadeDelete(soft: true) edge into this type or into an interface
// it implements.
func (t *astType) SoftOwnerFields() []FieldDefinition {
	if t == nil || t.inSchema == nil {
		return nil
	}
	sch := t.inSchema
	sch.softOwnersOnce.Do(func() { sch.softOwners = softOwnerIndex(sch.schema) })

	names := []string{t.Name()}
	if def := sch.schema.Types[t.Name()]; def != nil {
		names = append(names, def.Interfaces...)
	}
	var back []FieldDefinition
	seen := map[string]bool{}
	for _, name := range names {
		for _, ref := range sch.softOwners[name] {
			owner := &astType{
				typ:             &ast.Type{NamedType: ref.owner},
				inSchema:        sch,
				dgraphPredicate: t.dgraphPredicate,
			}
			f := owner.Field(ref.field)
			if f == nil {
				continue
			}
			inv := f.Inverse()
			if inv == nil || seen[inv.DgraphPredicate()] {
				continue
			}
			seen[inv.DgraphPredicate()] = true
			back = append(back, inv)
		}
	}
	return back
}

// softOwnerIndex lists, by the name of the type an edge points at, every
// @cascadeDelete(soft: true) edge in the schema.
func softOwnerIndex(sch *ast.Schema) map[string][]softOwnerRef {
	index := map[string][]softOwnerRef{}
	// in the order of the types' names, so that the fields come out the same every time
	names := make([]string, 0, len(sch.Types))
	for name := range sch.Types {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		def := sch.Types[name]
		if def.Kind != ast.Object && def.Kind != ast.Interface {
			continue
		}
		for _, f := range def.Fields {
			if !isSoftCascade(f) {
				continue
			}
			// An interface's field is copied into each type that implements it; the edge
			// is counted where it is declared.
			if def.Kind == ast.Object && declaredOnInterface(sch, def, f.Name) {
				continue
			}
			target := f.Type.Name()
			index[target] = append(index[target], softOwnerRef{owner: def.Name, field: f.Name})
		}
	}
	return index
}

func isSoftCascade(f *ast.FieldDefinition) bool {
	dir := f.Directives.ForName(cascadeDeleteDirective)
	if dir == nil {
		return false
	}
	arg := dir.Arguments.ForName("soft")
	return arg != nil && arg.Value != nil && arg.Value.Raw == "true"
}

func declaredOnInterface(sch *ast.Schema, def *ast.Definition, field string) bool {
	for _, name := range def.Interfaces {
		if i := sch.Types[name]; i != nil && i.Fields.ForName(field) != nil {
			return true
		}
	}
	return false
}

// softDeleteDirectiveValidation checks @softDelete and @cascadeDelete(soft: true) across
// the schema: the fields @softDelete names exist with the types the engine writes, and
// an owned edge joins two types that both declare soft delete, has an inverse to find
// the owner by, and carries no argument that would leave an owned record behind.
func softDeleteDirectiveValidation(sch *ast.Schema, definitions []string) gqlerror.List {
	var errs gqlerror.List
	for _, name := range definitions {
		typ := sch.Types[name]
		if typ == nil || (typ.Kind != ast.Object && typ.Kind != ast.Interface) {
			continue
		}
		// A type is checked whole, with what its interfaces declare for it. An interface
		// may declare a part (the flag on one, the unit on another), so only the fields
		// it names itself are checked on it.
		dir := typ.Directives.ForName(softDeleteDirective)
		if typ.Kind == ast.Object && softDeleteArgs(sch, typ) != nil {
			errs = append(errs, softDeleteTypeErrors(sch, typ, dir, softDeleteArgs(sch, typ), true)...)
		} else if dir != nil {
			own := map[string]string{}
			for _, a := range dir.Arguments {
				if a.Value != nil {
					own[a.Name] = a.Value.Raw
				}
			}
			errs = append(errs, softDeleteTypeErrors(sch, typ, dir, own, false)...)
		}
		for _, f := range typ.Fields {
			if isSoftCascade(f) {
				errs = append(errs, softCascadeFieldErrors(sch, typ, f)...)
			}
		}
	}
	return errs
}

// softDeleteTypeErrors checks the fields args names against typ. dir is typ's own
// @softDelete, nil where typ has it from an interface only. needFlag is set for a type,
// which must end up with a flag; an interface may leave it to another.
func softDeleteTypeErrors(sch *ast.Schema, typ *ast.Definition, dir *ast.Directive,
	args map[string]string, needFlag bool) gqlerror.List {
	var errs gqlerror.List
	if dir == nil {
		// errors are placed at the type, and a field an interface names was checked there
		dir = &ast.Directive{Position: typ.Position}
	}
	if typ.Directives.ForName(remoteDirective) != nil {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; @softDelete is for a stored type and cannot be used with @remote.", typ.Name)}
	}
	if needFlag && args["flag"] == "" {
		return gqlerror.List{gqlerror.ErrorPosf(dir.Position,
			"Type %s; @softDelete needs `flag`, the Boolean field that marks a record as deleted, "+
				"on the type or on an interface it implements.", typ.Name)}
	}
	want := map[string]string{"flag": "Boolean", "at": "DateTime", "picked": "Boolean"}
	for _, arg := range softDeleteFieldArgs {
		field := args[arg]
		if field == "" {
			continue
		}
		f := typ.Fields.ForName(field)
		if f == nil {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(%s: %q): the type has no field %s.", typ.Name, arg, field, field))
			continue
		}
		if f.Type.Elem != nil {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(%s: %q): the field must hold one value, not a list.",
				typ.Name, arg, field))
			continue
		}
		if arg == "unit" {
			target := sch.Types[f.Type.Name()]
			if target == nil || (target.Kind != ast.Object && target.Kind != ast.Interface) {
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; @softDelete(unit: %q): the field must be an edge to a type, not %s.",
					typ.Name, field, f.Type.Name()))
			}
			continue
		}
		if f.Type.Name() != want[arg] {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(%s: %q): the field must be %s, not %s.",
				typ.Name, arg, field, want[arg], f.Type.Name()))
		}
	}
	if raw, ok := args["limit"]; ok {
		if n, err := strconv.Atoi(raw); err != nil || n <= 0 {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete limit must be a positive integer, got %q.", typ.Name, raw))
		}
	}
	// The flag is what a query leaves flagged records out by, so it is filtered on.
	if flag := ownSoftDeleteArg(typ, "flag"); flag != "" {
		if f := typ.Fields.ForName(flag); f != nil && f.Directives.ForName(searchDirective) == nil {
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(flag: %q): %s needs @search, so that queries can leave the flagged records out.",
				typ.Name, flag, flag))
		}
	}
	if claim, ok := args["includeClaim"]; ok {
		switch {
		case claim == "" || strings.ContainsAny(claim, " \t$"):
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(includeClaim: %q) names a claim of the caller's token, without `$`.", typ.Name, claim))
		case strings.HasPrefix(claim, authorization.DerivedPrefix):
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(includeClaim: %q): names under %q are the engine's, and no token sets them.",
				typ.Name, claim, authorization.DerivedPrefix))
		case args["flag"] == "":
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(includeClaim: %q) needs `flag`: it is the flagged records the claim shows.", typ.Name, claim))
		}
	}
	// pending names a field of the unit's type, where the unit is known here (a type, or
	// an interface that declares both).
	if name := args["pending"]; name != "" {
		unit := typ.Fields.ForName(args["unit"])
		switch {
		case args["unit"] == "":
			errs = append(errs, gqlerror.ErrorPosf(dir.Position,
				"Type %s; @softDelete(pending: %q) needs `unit`: it names a field of the unit's type.", typ.Name, name))
		case unit != nil && sch.Types[unit.Type.Name()] != nil:
			target := sch.Types[unit.Type.Name()]
			f := target.Fields.ForName(name)
			if f == nil {
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; @softDelete(pending: %q): %s, the unit's type, has no field %s.",
					typ.Name, name, target.Name, name))
			} else if f.Type.Name() != "Boolean" || f.Type.Elem != nil {
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; @softDelete(pending: %q): %s.%s must be Boolean.", typ.Name, name, target.Name, name))
			} else if f.Directives.ForName(searchDirective) == nil {
				errs = append(errs, gqlerror.ErrorPosf(dir.Position,
					"Type %s; @softDelete(pending: %q): %s.%s needs @search, so that the units with records "+
						"left to take can be found.", typ.Name, name, target.Name, name))
			}
		}
	}
	return errs
}

func softCascadeFieldErrors(sch *ast.Schema, typ *ast.Definition, f *ast.FieldDefinition) gqlerror.List {
	var errs gqlerror.List
	dir := f.Directives.ForName(cascadeDeleteDirective)
	fail := func(format string, args ...interface{}) {
		errs = append(errs, gqlerror.ErrorPosf(dir.Position,
			"Type %s; Field %s: @cascadeDelete(soft: true) "+format,
			append([]interface{}{typ.Name, f.Name}, args...)...))
	}
	// An interface may declare the edge for the types that implement it, each of which is
	// checked as itself.
	if softDeleteArgs(sch, typ)["flag"] == "" && typ.Kind != ast.Interface {
		fail("needs @softDelete on %s, or on an interface it implements.", typ.Name)
	}
	target := sch.Types[f.Type.Name()]
	if target == nil {
		return errs
	}
	if softDeleteArgs(sch, target)["flag"] == "" {
		fail("needs @softDelete on %s, the type the edge points at.", target.Name)
	}
	if !hasInverseEitherSide(typ, f, target) {
		fail("needs @hasInverse, so that a %s can be asked for its owner.", target.Name)
	}
	// What a record owns is walked from it, and the walk stops where it meets a type it
	// has been through: owned edges that come round to the type they started from would
	// have part of what is owned left out of a delete, with nothing said.
	if path := softOwnedPath(sch, target, typ.Name, map[string]bool{}); path != nil {
		fail("comes round to %s again (%s): a type does not own records of its own type, itself or through "+
			"the types it owns.", typ.Name, strings.Join(append([]string{typ.Name}, path...), " owns "))
	}
	// onlyIfOrphan is allowed: the edge is then to items, which several records may hold,
	// and one goes with a record only when no other record out of the Trash holds it
	// (resolve/soft_delete_items.go). The other two would leave an owned record behind.
	for _, arg := range []string{"filter", "depth"} {
		if a := dir.Arguments.ForName(arg); a != nil && a.Value != nil && a.Value.Raw != "" && a.Value.Raw != "false" {
			fail("cannot be used with %s: every owned record goes with its owner.", arg)
		}
	}
	if a := dir.Arguments.ForName("authMode"); a != nil && a.Value != nil && a.Value.Raw == "filter" {
		fail(`cannot be used with authMode "filter": every owned record goes with its owner.`)
	}
	if a := dir.Arguments.ForName("refuseIf"); a != nil && a.Value != nil && a.Value.Raw != "" {
		filter, err := parseFilterLiteral(a.Value.Raw)
		if err != nil {
			fail("has a refuseIf that is not a filter on %s: %s", target.Name, err)
		}
		for key := range filter {
			if key == "and" || key == "or" || key == "not" {
				continue
			}
			field := target.Fields.ForName(key)
			for _, i := range target.Interfaces {
				if field == nil && sch.Types[i] != nil {
					field = sch.Types[i].Fields.ForName(key)
				}
			}
			if field == nil {
				fail("has a refuseIf on %s, which is not a field of %s.", key, target.Name)
			} else if field.Directives.ForName(searchDirective) == nil && field.Type.Name() != "ID" {
				fail("has a refuseIf on %s.%s, which has no @search to filter by.", target.Name, key)
			}
		}
	}
	return errs
}

// softOwnedPath returns the types on the way from `from` to the type named to, over owned
// edges (@cascadeDelete(soft: true)), ending with to; nil if there is no way.
func softOwnedPath(sch *ast.Schema, from *ast.Definition, to string, seen map[string]bool) []string {
	if from == nil || seen[from.Name] {
		return nil
	}
	if from.Name == to {
		return []string{to}
	}
	seen[from.Name] = true
	for _, f := range from.Fields {
		if !isSoftCascade(f) {
			continue
		}
		if path := softOwnedPath(sch, sch.Types[f.Type.Name()], to, seen); path != nil {
			return append([]string{from.Name}, path...)
		}
	}
	return nil
}

// parseFilterLiteral reads a filter written as a GraphQL input object, as it would be
// given to a query: `{ status: { in: [ACTIVE, SCHEDULED] } }`.
func parseFilterLiteral(literal string) (map[string]interface{}, error) {
	doc, gqlErr := parser.ParseQuery(&ast.Source{Input: "query { f(filter: " + literal + ") }"})
	if gqlErr != nil {
		return nil, gqlErr
	}
	if len(doc.Operations) != 1 || len(doc.Operations[0].SelectionSet) != 1 {
		return nil, gqlerror.Errorf("not a filter")
	}
	field, ok := doc.Operations[0].SelectionSet[0].(*ast.Field)
	if !ok || len(field.Arguments) != 1 {
		return nil, gqlerror.Errorf("not a filter")
	}
	value, err := field.Arguments[0].Value.Value(nil)
	if err != nil {
		return nil, err
	}
	filter, ok := value.(map[string]interface{})
	if !ok || len(filter) == 0 {
		return nil, gqlerror.Errorf("a filter is an object that names at least one field")
	}
	return filter, nil
}

// hasInverseEitherSide reports whether field f of typ and a field of target are declared
// as each other's inverse, whichever of the two the directive is written on.
func hasInverseEitherSide(typ *ast.Definition, f *ast.FieldDefinition, target *ast.Definition) bool {
	if f.Directives.ForName(inverseDirective) != nil {
		return true
	}
	for _, tf := range target.Fields {
		inv := tf.Directives.ForName(inverseDirective)
		if inv == nil {
			continue
		}
		arg := inv.Arguments.ForName(inverseArg)
		if arg == nil || arg.Value == nil || arg.Value.Raw != f.Name {
			continue
		}
		if tf.Type.Name() == typ.Name || typ.OneOf(tf.Type.Name()) {
			return true
		}
		for _, i := range typ.Interfaces {
			if tf.Type.Name() == i {
				return true
			}
		}
	}
	return false
}

// The two mutations generated for a type that declares a soft delete flag. trash{X} sets
// the flag and restore{X} clears it. Each stands for the update of that one field, so it
// runs through the update pipeline and is held to the same rules as an update that sets
// the flag by hand.
const (
	softDeleteSetVerb   = "trash"
	softDeleteClearVerb = "restore"
)

// SoftVerbActions are the actions a rule can be declared for beside add and update: one
// for each verb. A trash{X} or restore{X} is held to the rules declared for its own
// action, on every field of the type and on the type, and to no other: the rules for
// `update`, and the rules declared for no action, are about what a record holds, which a
// change of the flag alone does not touch.
//
//	status: Status @validate(trash: { expr: "before.status != 'ACTIVE'", reason: "close it first" })
var SoftVerbActions = []string{softDeleteSetVerb, softDeleteClearVerb}

// isSoftVerbAction says whether action is one of SoftVerbActions.
func isSoftVerbAction(action string) bool {
	return action == softDeleteSetVerb || action == softDeleteClearVerb
}

// ruleActions are all the actions a @validate or @postValidate rule can be declared for.
var ruleActions = append([]string{"add", "update"}, SoftVerbActions...)

// SoftVerb returns the action of a generated trash{X} or restore{X} ("trash", "restore"),
// and "" for any other mutation, the slice mutations of a unit's type among them.
func (m *mutation) SoftVerb() string {
	v, ok := m.op.inSchema.softVerbs[m.Name()]
	if !ok || v.unit {
		return ""
	}
	if v.set {
		return softDeleteSetVerb
	}
	return softDeleteClearVerb
}

// softVerb is a generated trash{X} or restore{X}: the type it is for, and whether it
// sets the flag. unit is true where X is the type of a unit (the record of a delete): the
// verb then acts, a slice at a time, on the records the unit holds.
type softVerb struct {
	typeName string
	set      bool
	unit     bool
}

// The argument that gives a slice its size, and the payload of a slice.
const (
	SoftSliceArg           = "first"
	softSlicePayloadSuffix = "SlicePayload"
	softSliceRemaining     = "remaining"
)

// softUnitField returns the field of def that @softDelete names as its unit, looked for
// on def and then on the interfaces it implements. nil where def declares none.
func softUnitField(sch *ast.Schema, def *ast.Definition) *ast.FieldDefinition {
	name := softDeleteArgs(sch, def)["unit"]
	if name == "" {
		return nil
	}
	if f := def.Fields.ForName(name); f != nil {
		return f
	}
	for _, i := range def.Interfaces {
		if d := sch.Types[i]; d != nil {
			if f := d.Fields.ForName(name); f != nil {
				return f
			}
		}
	}
	return nil
}

// isSoftUnit says whether some type of the schema names typeName as the type of its unit.
func isSoftUnit(sch *ast.Schema, typeName string) bool {
	if sch == nil || typeName == "" {
		return false
	}
	for _, def := range sch.Types {
		if def.Kind != ast.Object && def.Kind != ast.Interface {
			continue
		}
		if f := softUnitField(sch, def); f != nil && f.Type.Name() == typeName {
			return true
		}
	}
	return false
}

// softVerbOf says whether a Mutation field is a generated trash{X} or restore{X}: its
// name is a verb followed by the name of a type that declares a soft delete flag, and it
// is not a custom mutation.
func softVerbOf(sch *ast.Schema, f *ast.FieldDefinition) (softVerb, bool) {
	var v softVerb
	if sch == nil || f == nil ||
		f.Directives.ForName(customDirective) != nil || f.Directives.ForName(lambdaDirective) != nil {
		return v, false
	}
	switch {
	case strings.HasPrefix(f.Name, softDeleteSetVerb):
		v = softVerb{typeName: strings.TrimPrefix(f.Name, softDeleteSetVerb), set: true}
	case strings.HasPrefix(f.Name, softDeleteClearVerb):
		v = softVerb{typeName: strings.TrimPrefix(f.Name, softDeleteClearVerb)}
	default:
		return v, false
	}
	def := sch.Types[v.typeName]
	if def == nil {
		return v, false
	}
	// On the type of a unit the verbs act on what the unit holds. A unit is not itself
	// soft-deleted, whatever flag it may carry.
	if isSoftUnit(sch, v.typeName) {
		v.unit = true
		return v, true
	}
	if softDeleteArgs(sch, def)["flag"] == "" {
		return v, false
	}
	return v, true
}

// SoftDeleteMutation is the name of the generated mutation that soft-deletes this type,
// or "" where the schema has none.
func (t *astType) SoftDeleteMutation() string {
	if t == nil || t.inSchema == nil {
		return ""
	}
	name := softDeleteSetVerb + t.Name()
	if v, ok := t.inSchema.softVerbs[name]; ok && v.set {
		return name
	}
	return ""
}

// softVerbMapping gives, by name, the generated trash{X} and restore{X} of a schema.
func softVerbMapping(sch *ast.Schema) map[string]softVerb {
	if sch == nil || sch.Mutation == nil {
		return nil
	}
	var verbs map[string]softVerb
	for _, f := range sch.Mutation.Fields {
		if v, ok := softVerbOf(sch, f); ok {
			if verbs == nil {
				verbs = map[string]softVerb{}
			}
			verbs[f.Name] = v
		}
	}
	return verbs
}

// addSoftDeleteMutations generates trash{X} and restore{X} for a type that declares a
// soft delete flag and has an update mutation. Both take the filter of the update and
// answer with its payload. Where the type declares a unit, trash{X} also takes the id of
// a unit to put the records in, under the name of the unit's field.
func addSoftDeleteMutations(schema *ast.Schema, defn *ast.Definition) {
	args := softDeleteArgs(schema, defn)
	if args["flag"] == "" || !hasFilterable(defn) || isSoftUnit(schema, defn.Name) {
		return
	}
	if _, ok := schema.Types[defn.Name+"Patch"]; !ok {
		return
	}
	verb := func(prefix, description string) *ast.FieldDefinition {
		return &ast.FieldDefinition{
			Description: description,
			Name:        prefix + defn.Name,
			Type:        &ast.Type{NamedType: "Update" + defn.Name + "Payload"},
			Arguments: []*ast.ArgumentDefinition{{
				Name: "filter",
				Type: &ast.Type{NamedType: defn.Name + "Filter", NonNull: true},
			}},
		}
	}
	set := verb(softDeleteSetVerb, "Soft-deletes what the filter matches, with everything it owns.")
	if unit := args["unit"]; unit != "" {
		set.Arguments = append(set.Arguments,
			&ast.ArgumentDefinition{
				Description: "A unit made by an earlier soft delete, to put these in the same one.",
				Name:        unit,
				Type:        &ast.Type{NamedType: "ID"},
			},
			&ast.ArgumentDefinition{
				Description: "Start a soft delete in slices: take at most this many of each kind " +
					"of record it owns, and leave the rest to the unit's own " + softDeleteSetVerb + " mutation.",
				Name: SoftSliceArg,
				Type: &ast.Type{NamedType: "Int"},
			})
	}
	clear := verb(softDeleteClearVerb, "Restores what the filter matches. Refused while an owner is soft-deleted.")
	for _, f := range []*ast.FieldDefinition{set, clear} {
		if schema.Mutation.Fields.ForName(f.Name) == nil {
			schema.Mutation.Fields = append(schema.Mutation.Fields, f)
		}
	}
}

// addSoftUnitMutations generates, for the type of a unit, the mutations that act on the
// records the unit holds, one slice a call:
//
//	trash{U}(filter, first)    carries on a soft delete that was started in slices
//	restore{U}(filter, first)  restores what the unit holds, owners first
//	delete{U}(filter, first)   deletes what it holds for good, leaves first, then the unit
//
// The first two answer with {U}SlicePayload: how many records the slice took and how
// many are left. delete{U} is the type's own delete mutation, given the slice argument
// and, on its payload, the count of what is left.
func addSoftUnitMutations(schema *ast.Schema, defn *ast.Definition) {
	if defn.Kind != ast.Object || !hasFilterable(defn) || !isSoftUnit(schema, defn.Name) {
		return
	}
	payload := defn.Name + softSlicePayloadSuffix
	if schema.Types[payload] == nil {
		schema.Types[payload] = &ast.Definition{
			Kind: ast.Object,
			Name: payload,
			Fields: []*ast.FieldDefinition{
				{Name: NumUid, Type: &ast.Type{NamedType: "Int"},
					Description: "The records this slice took."},
				{Name: softSliceRemaining, Type: &ast.Type{NamedType: "Int"},
					Description: "The records left for a later slice. For " + softDeleteSetVerb +
						" it counts only those next in line, so call until both counts are 0."},
			},
		}
	}
	slice := func(prefix, description string) *ast.FieldDefinition {
		return &ast.FieldDefinition{
			Description: description,
			Name:        prefix + defn.Name,
			Type:        &ast.Type{NamedType: payload},
			Arguments: []*ast.ArgumentDefinition{
				{Name: "filter", Type: &ast.Type{NamedType: defn.Name + "Filter", NonNull: true}},
				{Name: SoftSliceArg, Type: &ast.Type{NamedType: "Int", NonNull: true}},
			},
		}
	}
	for _, f := range []*ast.FieldDefinition{
		slice(softDeleteSetVerb, "Carries on a soft delete that was started in slices: soft-deletes the next "+
			"records owned by what the unit already holds. The filter must match one unit."),
		slice(softDeleteClearVerb, "Restores the next records the unit holds, owners first. A record whose "+
			"owner is soft-deleted in another unit waits. The filter must match one unit."),
	} {
		if schema.Mutation.Fields.ForName(f.Name) == nil {
			schema.Mutation.Fields = append(schema.Mutation.Fields, f)
		}
	}
	if del := schema.Mutation.Fields.ForName("delete" + defn.Name); del != nil &&
		del.Arguments.ForName(SoftSliceArg) == nil {
		del.Arguments = append(del.Arguments, &ast.ArgumentDefinition{
			Description: "Delete in slices: delete for good at most this many of each kind of record " +
				"the unit holds, leaves first, and the unit itself once it holds nothing.",
			Name: SoftSliceArg,
			Type: &ast.Type{NamedType: "Int"},
		})
		if p := schema.Types["Delete"+defn.Name+"Payload"]; p != nil && p.Fields.ForName(softSliceRemaining) == nil {
			p.Fields = append(p.Fields, &ast.FieldDefinition{
				Name: softSliceRemaining, Type: &ast.Type{NamedType: "Int"},
				Description: "With `" + SoftSliceArg + "`: the records the unit still holds.",
			})
		}
	}
}

// SoftUnitMembers returns, for the type of a unit, the types whose records it holds: the
// object types that name it as their unit. nil for any other type.
func (t *astType) SoftUnitMembers() []Type {
	if t == nil || t.inSchema == nil {
		return nil
	}
	sch := t.inSchema.schema
	var names []string
	for name, def := range sch.Types {
		if def.Kind != ast.Object {
			continue
		}
		if f := softUnitField(sch, def); f != nil && f.Type.Name() == t.Name() {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var members []Type
	for _, name := range names {
		members = append(members, &astType{
			typ:             &ast.Type{NamedType: name},
			inSchema:        t.inSchema,
			dgraphPredicate: t.dgraphPredicate,
		})
	}
	return members
}

// MutationFor returns the name of the generated mutation of this type with the given
// prefix (trash, restore, delete), or "" where the schema has none.
func (t *astType) MutationFor(prefix string) string {
	if t == nil || t.inSchema == nil || t.inSchema.schema.Mutation == nil {
		return ""
	}
	name := prefix + t.Name()
	if t.inSchema.schema.Mutation.Fields.ForName(name) == nil {
		return ""
	}
	return name
}
