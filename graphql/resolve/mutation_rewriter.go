/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/pkg/errors"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/protos/pb"
	"github.com/dgraph-io/dgraph/v25/x"
)

const (
	MutationQueryVar          = "x"
	MutationQueryVarUID       = "uid(x)"
	updateMutationCondition   = `gt(len(x), 0)`
	defaultDirectiveUpdateAct = "update"
	defaultDirectiveAddAct    = "add"
	defaultDirectiveRemoveAct = "remove"
	UpdateMutationFilterVar   = "xx"
)

// Enum passed on to rewriteObject function.

// MutationType is the type of mutation being performed.
type MutationType int

const (
	// Add Mutation
	Add MutationType = iota
	// Add Mutation with Upsert
	AddWithUpsert
	// Update Mutation used for to setting new nodes, edges.
	UpdateWithSet
	// Update Mutation used for removing edges.
	UpdateWithRemove
)

type Rewriter struct {
	// VarGen is the VariableGenerator used accross RewriteQueries and Rewrite functions
	// for Mutation. It generates unique variable names for DQL queries and mutations.
	VarGen *VariableGenerator
	// XidMetadata stores data like seenUIDs and variableObjMap to be used across Rewrite
	// and RewriteQueries functions for Mutations.
	XidMetadata *xidMetadata
}

type AddRewriter struct {
	frags []*mutationFragment
	Rewriter
}
type UpdateRewriter struct {
	setFrag *mutationFragment
	delFrag *mutationFragment
	// softDelete is what the last Rewrite added for a type's soft-delete flag (soft_delete.go).
	softDelete *softDeletePlan
	// sliceFallback is the slice size a soft delete is given when the mutation names
	// none: set where a delete was refused for the limit and is started again in slices
	// (startInSlices).
	sliceFallback int
	Rewriter
}
type deleteRewriter struct {
	Rewriter
}

// A mutationFragment is a partially built Dgraph mutation.  Given a GraphQL
// mutation input, we traverse the input data and build a Dgraph mutation.  That
// mutation might require queries (e.g. to check types), conditions (to guard the
// upsert mutation to only run in the right conditions), post mutation checks (
// so we can investigate the mutation result and know what guarded mutations
// actually ran.
//
// In the case of XIDs a mutation might result in two fragments - one for the case
// of add a new object for the XID and another for link to an existing XID, depending
// on what condition evaluates to true in the upsert.
type mutationFragment struct {
	queries    []*dql.GraphQuery
	conditions []string
	fragment   interface{}
	deletes    []interface{}
	check      resultChecker
	newNodes   map[string]schema.Type
}

// xidMetadata is used to handle cases where we get multiple objects which have same xid value in a
// single mutation
type xidMetadata struct {
	// variableObjMap stores the mapping of xidVariable -> the input object which contains that xid
	variableObjMap map[string]map[string]interface{}
	// seenAtTopLevel tells whether the xidVariable has been previously seen at top level or not
	seenAtTopLevel map[string]bool
	// seenUIDs tells whether the UID is previously been seen during DFS traversal
	seenUIDs map[string]bool
	// variableOldValueMap stores the mapping of xidVariable -> the old object which contains that xid/id
	variableOldValueMap map[string]map[string]interface{}
	// softVerbRows holds, for a generated trash{X} or restore{X}, the old values of each
	// record the mutation names, a record apiece: the verb's rules are asked about every
	// one of them (rewriteObject), where an update is asked about them merged into one.
	softVerbRows []map[string]interface{}
	// matched holds the IDs of the records an update names, as read before it is
	// rewritten: a new record that is of one record only is written once for each
	// (owned_per_record.go).
	matched []string
	// flagVerb is the verb an update stands for when it writes the type's soft-delete
	// flag itself (`set: {deleted: true}` is a trash, `false` a restore), and softVerb
	// for a generated verb. Such an update is held to the rules for an update and, as
	// the verb is, to the rules for that verb, of each record: the older spelling of a
	// trash is no way round what a trash is held to.
	flagVerb string
	// forwardRefs records blank-node UIDs emitted as isRefOnly forward references,
	// keyed by xidVariable (e.g. "User_3"). When a @default later adds the same XID
	// to a node being created, the node's blank-node UID is unified with the forward
	// ref so both edges resolve to exactly one Dgraph node.
	forwardRefs map[string]string
	// blankNodeResolutions maps a blank-node UID (e.g. "_:User_3") to a real Dgraph UID
	// (e.g. "0xABC") or a real blank-node (e.g. "_:User_5"). This is used to patch
	// dangling forward-ref entries after an existing node was discovered via a different
	// @id field (Case 3: existing user found by xId but forward-ref was emitted by sId).
	// patchBlankNodes walks the final mutation fragments and applies these resolutions
	// before the setJSON is marshaled.
	blankNodeResolutions map[string]string
	// pendingForwardRefs tracks every isRefOnly blank-node forward reference emitted
	// during Rewrite. Keyed by xidVariables[0] (the canonical variable for the first
	// non-nil @id field). Multiple occurrences of the same XID value accumulate into
	// the same entry (refObjs slice) so ALL live maps in the parent fragments can be
	// patched at once during post-processing.
	// Entries are removed when a full (non-XID-only) definition for the same XID is
	// encountered, at which point the full definition handles node creation.
	pendingForwardRefs map[string]*pendingForwardRef
	// isDryRun indicates whether the mutation operation has the @dryRun directive enabled.
	isDryRun bool
	// softVerb is "trash" or "restore" where the mutation is a generated trash{X} or
	// restore{X}: the records it names are then held to the rules declared for that
	// action, not to the rules for an update (schema/soft_delete.go).
	softVerb string
	// pendingScope and pendingChecks are the @referenceScope blocks noted while the
	// payload is walked, and refScopes the ones sent with the existence queries, by
	// block name (see reference_scope.go).
	pendingScope  []*dql.GraphQuery
	pendingChecks []*refScopeCheck
	refScopes     map[string]*refScopeCheck
}

// A mutationBuilder can build a json mutation []byte from a mutationFragment
type mutationBuilder func(frag *mutationFragment) ([]byte, error)

// A resultChecker checks an upsert (query) result and returns an error if the
// result indicates that the upsert didn't succeed.
type resultChecker func(map[string]interface{}) error

// A VariableGenerator generates unique variable names.
type VariableGenerator struct {
	counter       int
	xidVarNameMap map[string]string
	// What the rules of the request came to (SPIKE, see run_facts.go).
	settledBlocks map[*dql.GraphQuery]struct{}
	ruleReads     map[string]struct{}
	ruleInverse   map[string]struct{}
	ruled         bool
	ruledBy       string
}

func NewVariableGenerator() *VariableGenerator {
	return &VariableGenerator{
		counter:       0,
		xidVarNameMap: make(map[string]string),
	}
}

// SetOldValue adds old value to Rewriter
func (xm *xidMetadata) SetOldValue(
	key string,
	value map[string]interface{}) {
	if xm == nil || xm.variableOldValueMap == nil {
		return
	}
	xm.variableOldValueMap[key] = value
}

// GetOldValueMap returns a shallow copy of the variableOldValueMap.
func (xm *xidMetadata) GetOldValueMap() map[string]map[string]interface{} {
	if xm == nil || xm.variableOldValueMap == nil {
		return nil
	}
	return xm.variableOldValueMap
}

// Next gets the Next variable name for the given type and xid.
// So, if two objects of the same type have same value for xid field,
// then they will get same variable name.
func (v *VariableGenerator) Next(typ schema.Type, xidName, xidVal string, auth bool) string {
	// return previously allocated variable name for repeating xidVal
	var key string
	flagAndXidName := xidName

	// We pass the xidName as "Int.xidName" to generate variable for existence query
	// of interface type when id filed is inherited from interface and have interface Argument set
	// Here we handle that case
	if strings.Contains(flagAndXidName, ".") {
		xidName = strings.Split(flagAndXidName, ".")[1]
	}

	if xidName == "" || xidVal == "" {
		key = typ.Name()
	} else {
		// here we are using the assertion that field name or type name can't have "." in them
		// We add "." between values while generating key to removes duplicate xidError from below type of cases
		// mutation {
		//  addABC(input: [{ ab: "cd", abc: "d" }]) {
		//    aBC {
		//      ab
		//      abc
		//    }
		//   }
		// }
		// The two generated keys for this case will be
		// ABC.ab.cd and ABC.abc.d
		// It also ensures that xids from different types gets different variable names
		// here we are using the assertion that field name or type name can't have "." in them
		xidType, _ := typ.FieldOriginatedFrom(xidName)
		key = fmt.Sprintf("%s.%s.%s", xidType.Name(), flagAndXidName, xidVal)
	}

	if varName, ok := v.xidVarNameMap[key]; ok {
		return varName
	}

	// create new variable name
	v.counter++
	var varName string
	if auth {
		varName = fmt.Sprintf("%s_Auth%v", typ.Name(), v.counter)
	} else {
		varName = fmt.Sprintf("%s_%v", typ.Name(), v.counter)
	}

	// save it, if it was created for xidVal
	if xidName != "" && xidVal != "" {
		v.xidVarNameMap[key] = varName
	}

	return varName
}

// NextFromTypeName generates the next variable name from a plain type-name string.
// Use this when no schema.Type is available (e.g., CascadeBundlePred intermediate vars).
func (v *VariableGenerator) NextFromTypeName(typeName string, auth bool) string {
	v.counter++
	if auth {
		return fmt.Sprintf("%s_Auth%v", typeName, v.counter)
	}
	return fmt.Sprintf("%s_%v", typeName, v.counter)
}

func NewAddRewriter() MutationRewriter {
	return &AddRewriter{}
}

// NewUpdateRewriter returns new MutationRewriter for add & update mutations.
func NewUpdateRewriter() MutationRewriter {
	return &UpdateRewriter{}
}

// NewDeleteRewriter returns new MutationRewriter for delete mutations..
func NewDeleteRewriter() MutationRewriter {
	return &deleteRewriter{}
}

// pendingForwardRef tracks an isRefOnly blank-node forward reference emitted
// during Rewrite that has not yet been resolved by a full object definition.
// refObjs accumulates every live map[string]interface{} that carries the forward
// ref's blank-node uid so ALL parent fragments can be patched retroactively in
// resolvePendingForwardRefs once the mutation payload is fully scanned.
type pendingForwardRef struct {
	refUID  string
	refObjs []map[string]interface{} // one entry per occurrence of this XID as isRefOnly
	obj     map[string]interface{}   // richest object seen (most @id fields)
	typ     schema.Type
	exclude string
	xids    []schema.FieldDefinition
	// refOnlyErr, when non-nil, means this pending ref was emitted by a user-declared
	// @default(refOnly:true) field. If no full definition arrives by resolvePendingForwardRefs,
	// return this error instead of running EnsureNonNulls (which might pass when the target
	// type has @default annotations covering all required fields).
	refOnlyErr error
}

// NewXidMetadata returns a new empty *xidMetadata for storing the metadata.
func NewXidMetadata() *xidMetadata {
	return &xidMetadata{
		variableObjMap:       make(map[string]map[string]interface{}),
		seenAtTopLevel:       make(map[string]bool),
		seenUIDs:             make(map[string]bool),
		variableOldValueMap:  make(map[string]map[string]interface{}),
		forwardRefs:          make(map[string]string),
		blankNodeResolutions: make(map[string]string),
		pendingForwardRefs:   make(map[string]*pendingForwardRef),
	}
}

// resolveExactFwdRef records that the forward-ref blank node blankNode
// (e.g. "_:User_3") should be replaced by realUID (e.g. "0xABC") during
// patchBlankNodes. It only records if the blank node is not already resolved.
func (xm *xidMetadata) resolveExactFwdRef(blankNode, realUID string) {
	if _, already := xm.blankNodeResolutions[blankNode]; !already {
		xm.blankNodeResolutions[blankNode] = realUID
	}
}

// resolvePendingForwardRefs processes all tracked isRefOnly forward references
// where EnsureNonNulls failed immediately (required fields absent at the time
// of the first encounter). For each entry:
//   - Skip if variableObjMap holds a FULL (non-ref-only) definition — either a
//     non-ref-only object (Case b) or an inline-creation that passed EnsureNonNulls
//     (Case a3). In both cases the blank-node uid is the same, so DGraph merges.
//   - Skip if blankNodeResolutions already resolved the blank-node (Case 3:
//     an existing node was found via a different @id field).
//   - Otherwise re-run EnsureNonNulls on the best obj captured (the richest obj
//     seen across all occurrences of this XID):
//   - Error → propagate (nil required field, absent non-@id required field).
//   - OK → retroactively patch every refObj in refObjs with dgraph.type and
//     all @id predicate values. Since each refObj is the live Go map embedded
//     in a parent mutation fragment, the mutation JSON will include the complete
//     node data when the fragment is marshaled — no separate fragment needed.
func (xm *xidMetadata) resolvePendingForwardRefs() x.GqlErrorList {
	if len(xm.pendingForwardRefs) == 0 {
		return nil
	}
	var errs x.GqlErrorList
	for xidVar0, pending := range xm.pendingForwardRefs {
		// A full (non-ref-only) definition was registered later (Case b or a3) — it
		// handles node creation via inline creation; skip post-processing for this XID.
		// NOTE: existenceQueries also writes variableObjMap (even for ref-only entries),
		// so we must verify the entry is genuinely full (has non-@id data) not just a
		// ref-only entry written by existenceQueries.
		if cached, resolved := xm.variableObjMap[xidVar0]; resolved {
			// Determine if cached obj is full (has non-@id data).
			cacheIsRefOnly := true
			for key := range cached {
				if isDgraphInternalField(key) {
					continue
				}
				fieldIsXid := false
				for _, xid := range pending.xids {
					if xid.Name() == key {
						fieldIsXid = true
						break
					}
				}
				if !fieldIsXid {
					cacheIsRefOnly = false
					break
				}
			}
			if !cacheIsRefOnly {
				// Full definition exists — it handles node creation.
				continue
			}
			// cached is still ref-only (set by existenceQueries) — fall through to validate.
		}
		// Resolved via Case 3 @default mechanism (existing node found by different @id).
		if _, resolved := xm.blankNodeResolutions[pending.refUID]; resolved {
			continue
		}
		// Validate — catches nil required fields ({email:nil}) and absent required
		// non-@id fields ({code:"CA"} on a type with name:String!).
		// refOnlyErr is set when a user-declared @default(refOnly:true) field emitted
		// this pending ref. If no full definition arrived, return that error directly
		// rather than running EnsureNonNulls (which may pass when the target type has
		// @default annotations covering all required fields, giving a false OK).
		if pending.refOnlyErr != nil {
			errs = append(errs, x.GqlErrorf("%s", pending.refOnlyErr.Error()))
			continue
		}
		if err := pending.typ.EnsureNonNulls(pending.obj, pending.exclude); err != nil {
			errs = append(errs, schema.AsGQLErrors(err)...)
			continue
		}
		// Validation passed: the isRefOnly object IS a complete self-contained node.
		// Patch every parent fragment that embedded this blank-node reference.
		for _, refObj := range pending.refObjs {
			refObj["dgraph.type"] = []interface{}{pending.typ.Name()}
			for _, xid := range pending.xids {
				if v, ok := pending.obj[xid.Name()]; ok && v != nil {
					refObj[xid.DgraphPredicate()] = v
				}
			}
		}
	}
	return errs
}

// patchBlankNodes recursively walks a mutation fragment value and replaces any

// {"uid": blankNode} where blankNode appears in xm.blankNodeResolutions with
// the corresponding real UID. This is safe because the fragment is built from
// Go maps/slices that are not shared with the GraphQL response.
func patchBlankNodes(v interface{}, resolutions map[string]string) {
	switch node := v.(type) {
	case map[string]interface{}:
		if uidVal, ok := node["uid"]; ok {
			if blankNode, isStr := uidVal.(string); isStr {
				if realUID, resolved := resolutions[blankNode]; resolved {
					node["uid"] = realUID
				}
			}
		}
		for _, child := range node {
			patchBlankNodes(child, resolutions)
		}
	case []interface{}:
		for _, item := range node {
			patchBlankNodes(item, resolutions)
		}
	}
}

// isDuplicateXid returns true if:
//  1. we are at top level and this xid has already been seen at top level, OR
//  2. we are in a deep mutation and:
//     a. this newXidObj has a field which is inverse of srcField and that
//     invField is not of List type, OR
//     b. newXidObj has some values other than xid and isn't equal to existingXidObject
//
// It is used in places where we don't want to allow duplicates.
func (xidMetadata *xidMetadata) isDuplicateXid(atTopLevel bool, xidVar string,
	newXidObj map[string]interface{}, srcField schema.FieldDefinition) bool {
	if atTopLevel && xidMetadata.seenAtTopLevel[xidVar] {
		return true
	}

	if srcField != nil {
		invField := srcField.Inverse()
		if invField != nil && invField.Type().ListType() == nil {
			return true
		}
	}

	// We return an error if both occurrences of xid contain more than one values
	// and are not equal.
	// XID should be defined with all its values at one of the places and references with its
	// XID from other places.
	if len(newXidObj) > 1 && len(xidMetadata.variableObjMap[xidVar]) > 1 &&
		!reflect.DeepEqual(xidMetadata.variableObjMap[xidVar], newXidObj) {
		return true
	}

	return false
}

// RewriteQueries takes a GraphQL schema.Mutation add and creates queries to find out if
// referenced nodes by XID and UID exist or not.
// m must have a single argument called 'input' that carries the mutation data.
//
// For example, a GraphQL add mutation to add an object of type Author,
// with GraphQL input object (where country code is @id)
//
//	{
//	  name: "A.N. Author",
//	  country: { code: "ind", name: "India" },
//	  posts: [ { title: "A Post", text: "Some text" }]
//	  friends: [ { id: "0x123" } ]
//	}
//
// The following queries would be generated
//
//	query {
//	  Country2(func: eq(Country.code, "ind")) @filter(type: Country) {
//	    uid
//	  }
//	  Person3(func: uid(0x123)) @filter(type: Person) {
//	    uid
//	  }
//	}
//
// This query will be executed and depending on the result it would be decided whether
// to create a new country as part of this mutation or link it to an existing country.
// If it is found out that there is an existing country, no modifications are made to
// the country's attributes and its children. Mutations of the country's children are
// simply ignored.
// If it is found out that the Person with id 0x123 does not exist, the corresponding
// mutation will fail.
func (arw *AddRewriter) RewriteQueries(
	ctx context.Context,
	m schema.Mutation) ([]*dql.GraphQuery, []string, error) {

	arw.VarGen = NewVariableGenerator()
	arw.XidMetadata = NewXidMetadata()

	mutatedType := m.MutatedType()
	val, _ := m.ArgValue(schema.InputArgName).([]interface{})

	var ret []*dql.GraphQuery
	var retTypes []string
	var retErrors error

	// // Check static auth rules: prevent unnecessary queries from being executed
	// // when authorization fails, improving performance
	// customClaims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	// if err != nil {
	// 	return nil, nil, err
	// }
	// authRw := &authRewriter{
	// 	authVariables: customClaims.AuthVariables,
	// 	varGen:        arw.VarGen,
	// 	selector:      addAuthSelector,
	// }
	// authRw.hasAuthRules = hasAuthRules(m.QueryField(), authRw)
	// if authRw.evaluateStaticRules(mutatedType) == schema.Negative {
	// 	return nil, nil, x.GqlErrorf("authorization failed for type %s", mutatedType.Name())
	// }

	for _, i := range val {
		obj := i.(map[string]interface{})
		queries, typs, errs := existenceQueries(ctx, mutatedType, nil, arw.VarGen, obj, arw.XidMetadata)
		if len(errs) > 0 {
			var gqlErrors x.GqlErrorList
			for _, err := range errs {
				gqlErrors = append(gqlErrors, schema.AsGQLErrors(err)...)
			}
			retErrors = schema.AppendGQLErrs(retErrors, schema.GQLWrapf(gqlErrors,
				"failed to rewrite mutation payload"))
		}
		ret = append(ret, queries...)
		retTypes = append(retTypes, typs...)
		scopeQueries, scopeTypes := arw.XidMetadata.takeReferenceScopeQueries()
		ret = append(ret, scopeQueries...)
		retTypes = append(retTypes, scopeTypes...)
	}
	return ret, retTypes, retErrors
}

// RewriteQueries creates and rewrites set and remove update patches queries.
// The GraphQL updates look like:
//
//	input UpdateAuthorInput {
//		filter: AuthorFilter!
//		set: PatchAuthor
//		remove: PatchAuthor
//	}
//
// which gets rewritten in to a DQL queries to check if
// - referenced UIDs and XIDs in set and remove exist or not.
//
// Depending on the result of these executed queries, it is then decided whether to
// create new nodes or link to existing ones.
//
// Note that queries rewritten using RewriteQueries don't include UIDs or XIDs referenced
// as part of filter argument.
//
// See AddRewriter for how the rewritten queries look like.
func (urw *UpdateRewriter) RewriteQueries(
	ctx context.Context,
	m schema.Mutation) ([]*dql.GraphQuery, []string, error) {
	mutatedType := m.MutatedType()

	urw.VarGen = NewVariableGenerator()
	urw.XidMetadata = NewXidMetadata()

	inp := m.ArgValue(schema.InputArgName).(map[string]interface{})
	setArg := inp["set"]
	delArg := inp["remove"]
	filterArg := inp["filter"]

	var ret []*dql.GraphQuery
	var retTypes []string
	var retErrors error

	// Write query for filter: fetch current field values so that @validate, @default,
	// and @oldValue CEL expressions can access before.* fields.
	// Only emit this extra pre-query when the mutated type has @oldValue, @immutable
	// inverse fields, or @validate/@default that reference pre-existing node state
	// (i.e. getFieldsForExistsQuery returns more than the baseline {uid, dgraph.type}).
	filterQueryFields := getFieldsForExistsQuery(mutatedType)
	// A filter that names one record by its ID names no more than one: there is nothing
	// to write apiece, and nothing to read for it.
	setObj, _ := setArg.(map[string]interface{})
	filterObj, _ := filterArg.(map[string]interface{})
	apiece := ownedOnUpdate(mutatedType, setObj) && len(idFilter(filterObj, mutatedType.IDField())) != 1
	if filterArg != nil && (len(filterQueryFields) > 2 || m.HasLambdaOnMutate() || apiece) {
		obj := filterArg.(map[string]interface{})
		// A trash{X} or restore{X} is asked for whatever the filter: its rules are about
		// each record it names, and a filter that names them all names them none the less.
		// So is an update of a type that may make a record of one record only: it is
		// written once for each record named, and they are read here.
		if len(obj) != 0 || flagVerbOf(m) != "" || apiece {
			dgQuery := &dql.GraphQuery{
				Attr: UpdateMutationFilterVar,
			}
			dgQuery.Children = filterQueryFields
			addTypeFunc(dgQuery, mutatedType.DgraphName())

			customClaims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
			if err != nil {
				return nil, nil, err
			}
			updateAuthVarCache := make(map[string]string)
			authRw := &authRewriter{
				authVariables: customClaims.AuthVariables,
				varGen:        urw.VarGen,
				selector:      updateSelector(ctx),
				parentVarName: m.MutatedType().Name() + "Root",
				mutVarCache:   &updateAuthVarCache,
				forceForward:  true,
				grants:        mutationGrants(ctx, customClaims.AuthVariables, m.MutatedType(), updateSelector(ctx), true),
			}
			authRw.hasAuthRules = hasAuthRules(m.QueryField(), authRw)

			_, varQry := addFilter(dgQuery, mutatedType, obj, authRw, m.Alias())
			// the records a verb names are the ones in the other state, here as in the write
			andSoftVerbState(m, dgQuery)
			// Past the limit the mutation is refused whatever its rules say: the values of
			// one record more than the limit are all that is read to know it.
			if limit := recordLimit(ctx); limit > 0 {
				if dgQuery.Args == nil {
					dgQuery.Args = map[string]string{}
				}
				if _, paged := dgQuery.Args["first"]; !paged {
					dgQuery.Args["first"] = strconv.Itoa(limit + 1)
				}
			} else if len(obj) == 0 && flagVerbOf(m) == "" {
				// read only to know the records by: no more than are written for apiece
				if dgQuery.Args == nil {
					dgQuery.Args = map[string]string{}
				}
				dgQuery.Args["first"] = strconv.Itoa(ownedPerRecordMax + 1)
			}

			ret = append(ret, dgQuery)
			ret = append(ret, varQry...)
			retTypes = append(retTypes, mutatedType.Name())
			for range varQry {
				retTypes = append(retTypes, mutatedType.Name())
			}
		}
	}

	// Write existence queries for set
	if setArg != nil {
		obj := setArg.(map[string]interface{})
		if len(obj) != 0 {
			queries, typs, errs := existenceQueries(ctx, mutatedType, nil, urw.VarGen, obj, urw.XidMetadata)
			if len(errs) > 0 {
				var gqlErrors x.GqlErrorList
				for _, err := range errs {
					gqlErrors = append(gqlErrors, schema.AsGQLErrors(err)...)
				}
				retErrors = schema.AppendGQLErrs(retErrors, schema.GQLWrapf(gqlErrors,
					"failed to rewrite mutation payload"))
			}
			ret = append(ret, queries...)
			retTypes = append(retTypes, typs...)
			scopeQueries, scopeTypes := urw.XidMetadata.takeReferenceScopeQueries()
			ret = append(ret, scopeQueries...)
			retTypes = append(retTypes, scopeTypes...)
		}
	}

	// Write existence queries for remove
	if delArg != nil {
		obj := delArg.(map[string]interface{})
		if len(obj) != 0 {
			queries, typs, errs := existenceQueries(ctx, mutatedType, nil, urw.VarGen, obj, urw.XidMetadata)
			if len(errs) > 0 {
				var gqlErrors x.GqlErrorList
				for _, err := range errs {
					gqlErrors = append(gqlErrors, schema.AsGQLErrors(err)...)
				}
				retErrors = schema.AppendGQLErrs(retErrors, schema.GQLWrapf(gqlErrors,
					"failed to rewrite mutation payload"))
			}
			ret = append(ret, queries...)
			retTypes = append(retTypes, typs...)
			// What an update removes is not tested: a record tied across the
			// boundary has to be untied.
			urw.XidMetadata.dropReferenceScopeQueries()
		}
	}
	return ret, retTypes, retErrors
}

// SetOldValue adds old value to Rewriter
func (arw *AddRewriter) SetOldValue(
	key string,
	value map[string]interface{}) {
	if arw == nil || arw.XidMetadata == nil {
		return
	}
	arw.XidMetadata.SetOldValue(key, value)
}

// GetOldValueMap returns the pre-mutation @oldValue data for all blank-node variables
// produced during this add mutation. Keys are blank-node names (e.g. "Post_1").
func (arw *AddRewriter) GetOldValueMap() map[string]map[string]interface{} {
	if arw == nil || arw.XidMetadata == nil {
		return nil
	}
	return arw.XidMetadata.GetOldValueMap()
}

// SetOldValue adds old value to Rewriter
func (urw *UpdateRewriter) SetOldValue(
	key string,
	value map[string]interface{}) {
	if urw == nil || urw.XidMetadata == nil {
		return
	}
	urw.XidMetadata.SetOldValue(key, value)
}

// SetOldRows gives the rewriter the old values of each record an update names, a record
// apiece. Only a generated trash{X} or restore{X} reads them.
func (urw *UpdateRewriter) SetOldRows(rows []map[string]interface{}) {
	if urw == nil || urw.XidMetadata == nil {
		return
	}
	urw.XidMetadata.softVerbRows = rows
}

// SetMatched gives the rewriter the IDs of the records an update names.
func (urw *UpdateRewriter) SetMatched(uids []string) {
	if urw == nil || urw.XidMetadata == nil {
		return
	}
	urw.XidMetadata.matched = uids
}

// GetOldValueMap returns the pre-mutation @oldValue data.
// For update mutations the root-level matched nodes are stored under the special
// key UpdateMutationFilterVar ("xx") as a merged map (last-writer-wins across all
// nodes matched by the filter). Nested add/upsert nodes are stored by blank-node name.
func (urw *UpdateRewriter) GetOldValueMap() map[string]map[string]interface{} {
	if urw == nil || urw.XidMetadata == nil {
		return nil
	}
	return urw.XidMetadata.GetOldValueMap()
}

// SetOldValue adds old value to Rewriter
func (drw *deleteRewriter) SetOldValue(
	key string,
	value map[string]interface{}) {
	if drw == nil || drw.XidMetadata == nil {
		return
	}
	drw.XidMetadata.SetOldValue(key, value)
}

// GetOldValueMap returns nil for delete mutations (no before state is fetched).
func (drw *deleteRewriter) GetOldValueMap() map[string]map[string]interface{} {
	return nil
}

// Rewrite takes a GraphQL schema.Mutation add and builds a Dgraph upsert mutation.
// m must have a single argument called 'input' that carries the mutation data.
// The arguments also consist of idExistence map which is a map from
// Variable Name --> UID . This map is used to know which referenced nodes exists and
// whether to link the newly created node to existing node or create a new one.
//
// That argument could have been passed in the mutation like:
//
// addPost(input: { title: "...", ... })
//
// or be passed in a GraphQL variable like:
//
// addPost(input: $newPost)
//
// Either way, the data needs to have type information added and have some rewriting
// done - for example, rewriting field names from the GraphQL view to what's stored
// in Dgraph, and rewriting ID fields from their names to uid.
//
// For example, a GraphQL add mutation to add an object of type Author,
// with GraphQL input object (where country code is @id) :
//
//	{
//	  name: "A.N. Author",
//	  country: { code: "ind", name: "India" },
//	  posts: [ { title: "A Post", text: "Some text" }]
//	  friends: [ { id: "0x123" } ]
//	}
//
// and idExistence
//
//	{
//	  "Country2": "0x234",
//	  "Person3": "0x123"
//	}
//
// becomes an unconditional mutation.
//
//	{
//	  "uid":"_:Author1",
//	  "dgraph.type":["Author"],
//	  "Author.name":"A.N. Author",
//	  "Author.country": {
//	    "uid":"0x234"
//	  },
//	  "Author.posts": [ {
//	    "uid":"_:Post3"
//	    "dgraph.type":["Post"],
//	    "Post.text":"Some text",
//	    "Post.title":"A Post",
//	  } ],
//	  "Author.friends":[ {"uid":"0x123"} ],
//	}
func (arw *AddRewriter) Rewrite(
	ctx context.Context,
	m schema.Mutation,
	idExistence map[string]string) ([]*UpsertMutation, error) {

	mutationType := Add
	mutatedType := m.MutatedType()
	val, _ := m.ArgValue(schema.InputArgName).([]interface{})

	varGen := arw.VarGen
	xidMetadata := arw.XidMetadata
	if xidMetadata != nil {
		xidMetadata.isDryRun = m.IsDryRun()
	}
	// ret stores a slice of Upsert Mutations. These are used in executing upsert queries in graphql/resolve/mutation.go
	var ret []*UpsertMutation
	// queries contains queries which are performed along with mutations. These include
	// queries aiding upserts or additional deletes.
	// Example:
	// var(func: uid(0x123)) {
	//   Author_4 as Post.author
	// }
	// The above query is used to find old Author of the Post. The edge between the Post and
	// Author is then deleted using the accompanied mutation.
	var queries []*dql.GraphQuery
	// newNodes is map from variable name to node type.
	// This is used for applying auth on newly added nodes.
	// This is collated from newNodes of each fragment.
	// Example
	// newNodes["Project3"] = schema.Type(Project)
	newNodes := make(map[string]schema.Type)
	// mutationsAll stores mutations computed from fragment. These are returned as Mutation parameter
	// of UpsertMutation
	var mutationsAll []*dgoapi.Mutation
	// retErrors stores errors found out during rewriting mutations.
	// These are returned by this function.
	var retErrors error

	// Parse upsert parameter from addMutation input.
	// If upsert is set to True, this add mutation will be carried as an Upsert Mutation.
	upsert := false
	upsertVal := m.ArgValue(schema.UpsertArgName)
	if upsertVal != nil {
		upsert = upsertVal.(bool)
	}
	if upsert {
		mutationType = AddWithUpsert
	}

	customClaims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return ret, err
	}

	for pos, i := range val {
		obj := i.(map[string]interface{})
		fragment, upsertVar, errs := rewriteObject(
			ctx,
			mutatedType,
			nil,
			"",
			varGen,
			obj,
			xidMetadata,
			idExistence,
			mutationType,
			customClaims.AuthVariables,
			nil,
		)
		if len(errs) > 0 {
			var gqlErrors x.GqlErrorList
			for _, err := range errs {
				gqlErrors = append(gqlErrors, schema.AsGQLErrors(err)...)
			}
			retErrors = schema.AppendGQLErrs(retErrors, schema.GQLWrapf(gqlErrors,
				"failed to rewrite mutation payload"))
		}
		// upsertVar is non-empty in case this is an upsert Mutation and the XID at
		// top level exists. upsertVar in this case contains variable name of the node
		// which is going to be updated. Eg. State3 .
		if upsertVar != "" {
			// Add auth queries for upsert mutation.
			upsertAuthVarCache := make(map[string]string)
			authRw := &authRewriter{
				authVariables: customClaims.AuthVariables,
				varGen:        varGen,
				selector:      updateAuthSelector,
				parentVarName: fmt.Sprintf("%sRoot_%d", m.MutatedType().Name(), pos), // append node position to avoid conflict in multi-node upsert.
				mutVarCache:   &upsertAuthVarCache,
				forceForward:  true,
				grants:        mutationGrants(ctx, customClaims.AuthVariables, m.MutatedType(), updateAuthSelector, true),
			}
			authRw.hasAuthRules = hasAuthRules(m.QueryField(), authRw)
			// Get upsert query of the form,
			// State1 as addState(func: uid(0x11)) @filter(type(State)) {
			// 		uid
			// }
			// These are formed while doing Upserts with Add Mutations. These also contain
			// any related auth queries.
			queries = append(queries, RewriteUpsertQueryFromMutation(
				m, authRw, upsertVar, upsertVar, idExistence[upsertVar])...)
			// Add upsert condition to ensure that the upsert takes place only when the node
			// exists and has proper auth permission.
			// Example condition:  cond: "@if(gt(len(State1), 0))"
			fragment.conditions = append(fragment.conditions, fmt.Sprintf("gt(len(%s), 0)", upsertVar))
		}
		if fragment != nil {
			arw.frags = append(arw.frags, fragment)
		}
	}

	// Deferred validation: validate all tracked isRefOnly forward refs that were
	// not subsequently resolved by a full definition or existence query.
	if pendingErrs := xidMetadata.resolvePendingForwardRefs(); len(pendingErrs) > 0 {
		for _, e := range pendingErrs {
			retErrors = schema.AppendGQLErrs(retErrors,
				schema.GQLWrapf(schema.AsGQLErrors(e), "failed to rewrite mutation payload"))
		}
	}

	for _, frag := range arw.frags {
		// Apply any blank-node resolutions accumulated during rewriting
		// (Case 3: existing node found via one @id field after a forward-ref was
		// emitted for a different @id field of the same type, e.g. xId vs sId).
		if len(xidMetadata.blankNodeResolutions) > 0 {
			patchBlankNodes(frag.fragment, xidMetadata.blankNodeResolutions)
		}
		mutation, _ := mutationFromFragment(
			frag,
			func(frag *mutationFragment) ([]byte, error) {
				return json.Marshal(frag.fragment)
			},
			func(frag *mutationFragment) ([]byte, error) {
				if len(frag.deletes) > 0 {
					return json.Marshal(frag.deletes)
				}
				return nil, nil
			})

		if mutation != nil {
			mutationsAll = append(mutationsAll, mutation)
		}
		queries = append(queries, frag.queries...)
		copyTypeMap(frag.newNodes, newNodes)
	}

	if len(mutationsAll) > 0 {
		ret = append(ret, &UpsertMutation{
			Query:     queries,
			Mutations: mutationsAll,
			NewNodes:  newNodes,
		})
	}

	return ret, retErrors
}

// Rewrite rewrites set and remove update patches into dql upsert mutations.
// The GraphQL updates look like:
//
//	input UpdateAuthorInput {
//		filter: AuthorFilter!
//		set: PatchAuthor
//		remove: PatchAuthor
//	}
//
// which gets rewritten in to a Dgraph upsert mutation
// - filter becomes the query
// - set becomes the Dgraph set mutation
// - remove becomes the Dgraph delete mutation
//
// The semantics is the same as the Dgraph mutation semantics.
//   - Any values in set become the new values for those predicates (or add to the existing
//     values for lists)
//   - Any nulls in set are ignored.
//   - Explicit values in remove mean delete this if it is the actual value
//   - Nulls in remove become like delete * for the corresponding predicate.
//
// See AddRewriter for how the set and remove fragments get created.
func (urw *UpdateRewriter) Rewrite(
	ctx context.Context,
	m schema.Mutation,
	idExistence map[string]string) ([]*UpsertMutation, error) {
	mutatedType := m.MutatedType()

	varGen := urw.VarGen
	xidMetadata := urw.XidMetadata
	if xidMetadata != nil {
		xidMetadata.isDryRun = m.IsDryRun()
		xidMetadata.softVerb = m.SoftVerb()
		xidMetadata.flagVerb = flagVerbOf(m)
	}

	inp := m.ArgValue(schema.InputArgName).(map[string]interface{})
	setArg := inp["set"]
	delArg := inp["remove"]

	// ret stores a slice of Upsert Mutations. These are used in executing upsert queries in graphql/resolve/mutation.go
	var ret []*UpsertMutation
	// queries contains queries which are performed along with mutations. These include
	// queries aiding upserts or additional deletes.
	// Example:
	// var(func: uid(0x123)) {
	//   Author_4 as Post.author
	// }
	// The above query is used to find old Author of the Post. The edge between the Post and
	// Author is then deleted using the accompanied mutation.
	var queries []*dql.GraphQuery
	// newNodes is map from variable name to node type.
	// This is used for applying auth on newly added nodes.
	// This is collated from newNodes of each fragment.
	// Example
	// newNodes["Project3"] = schema.Type(Project)
	newNodes := make(map[string]schema.Type)
	// mutations stores mutations computed from fragment. These are returned as Mutation parameter
	// of UpsertMutation
	var mutations []*dgoapi.Mutation
	// retErrors stores errors found out during rewriting mutations.
	// These are returned by this function.
	var retErrors error

	customClaims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return ret, err
	}

	updateMutAuthVarCache := make(map[string]string)
	authRw := &authRewriter{
		authVariables: customClaims.AuthVariables,
		varGen:        varGen,
		selector:      updateSelector(ctx),
		parentVarName: m.MutatedType().Name() + "Root",
		mutVarCache:   &updateMutAuthVarCache,
		forceForward:  true,
		grants:        mutationGrants(ctx, customClaims.AuthVariables, m.MutatedType(), updateSelector(ctx), true),
	}
	authRw.hasAuthRules = hasAuthRules(m.QueryField(), authRw)

	rootQueries := RewriteUpsertQueryFromMutation(m, authRw, MutationQueryVar, m.Name(), "")
	softVerbState(m, rootQueries)
	queries = append(queries, rootQueries...)
	srcUID := MutationQueryVarUID
	objDel, okDelArg := delArg.(map[string]interface{})
	objSet, okSetArg := setArg.(map[string]interface{})
	// if set and remove arguments in update patch are not present or they are empty
	// then we return from here
	if (setArg == nil || (len(objSet) == 0 && okSetArg)) && (delArg == nil || (len(objDel) == 0 && okDelArg)) {
		return ret, nil
	}

	// The rules of an update of several records are asked about each record, with its
	// own stored values (per_record_rules.go): the update's own set is rewritten for the
	// first, and each other record's from a copy of the same starting state.
	var start *rewriteStart
	var rows []map[string]interface{}
	if xidMetadata != nil && len(xidMetadata.matched) >= 2 && len(xidMetadata.softVerbRows) == len(xidMetadata.matched) {
		rows = xidMetadata.softVerbRows
	}
	// what refuses many records is told once
	toldErr := map[string]bool{}
	tell := func(errs []error) {
		var gqlErrors x.GqlErrorList
		for _, err := range errs {
			for _, e := range schema.AsGQLErrors(err) {
				if !toldErr[e.Message] {
					toldErr[e.Message] = true
					gqlErrors = append(gqlErrors, e)
				}
			}
		}
		if len(gqlErrors) > 0 {
			retErrors = schema.AppendGQLErrs(retErrors, schema.GQLWrapf(gqlErrors,
				"failed to rewrite mutation payload"))
		}
	}
	var others []recordRewrite

	// In case @default directive is present for update mutation,
	// we'll execute set operation also when delArg is set.
	if setArg != nil || delArg != nil {
		if objSet == nil {
			objSet = make(map[string]interface{})
		}
		if rows != nil {
			xidMetadata.SetOldValue(UpdateMutationFilterVar, rows[0])
			start = newRewriteStart(varGen, xidMetadata, idExistence, objSet, objDel)
		}
		if len(objSet) != 0 || len(objDel) != 0 {
			fragment, _, errs := rewriteObject(
				ctx,
				mutatedType,
				nil,
				srcUID,
				varGen,
				objSet,
				xidMetadata,
				idExistence,
				UpdateWithSet,
				customClaims.AuthVariables,
				objDel,
			)
			tell(errs)
			if fragment != nil {
				urw.setFrag = fragment
			}
			// each other record, from its own copy of where the first started
			for i := 1; i < len(rows) && start != nil; i++ {
				s := start.copy()
				s.xm.variableOldValueMap[UpdateMutationFilterVar] = rows[i]
				frag, _, errs := rewriteObject(ctx, mutatedType, nil, srcUID, s.varGen, s.set,
					s.xm, s.idExistence, UpdateWithSet, customClaims.AuthVariables, s.del)
				tell(errs)
				others = append(others, recordRewrite{uid: xidMetadata.matched[i], frag: frag})
			}
		}
	}

	if delArg != nil {
		if len(objDel) != 0 {
			// Set additional deletes to false
			fragment, _, errs := rewriteObject(
				ctx,
				mutatedType,
				nil,
				srcUID,
				varGen,
				objDel,
				xidMetadata,
				idExistence,
				UpdateWithRemove,
				customClaims.AuthVariables,
				nil,
			)
			tell(errs)
			if fragment != nil {
				urw.delFrag = fragment
			}
			// what is removed is the same for every record; its rules are asked about each
			for i := 1; i < len(rows) && start != nil; i++ {
				s := start.copy()
				s.xm.variableOldValueMap[UpdateMutationFilterVar] = rows[i]
				_, _, errs := rewriteObject(ctx, mutatedType, nil, srcUID, s.varGen, s.del,
					s.xm, s.idExistence, UpdateWithRemove, customClaims.AuthVariables, nil)
				tell(errs)
			}
		}
	}

	// Deferred validation: validate all tracked isRefOnly forward refs that were
	// not subsequently resolved by a full definition or existence query.
	if pendingErrs := xidMetadata.resolvePendingForwardRefs(); len(pendingErrs) > 0 {
		for _, e := range pendingErrs {
			retErrors = schema.AppendGQLErrs(retErrors,
				schema.GQLWrapf(schema.AsGQLErrors(e), "failed to rewrite mutation payload"))
		}
	}

	if urw.setFrag != nil {
		// Only generate the set mutation if the fragment carries at least one real
		// field update beyond the mandatory "uid" key. When setArg is nil but delArg
		// is present (e.g. a geo remove-only mutation), rewriteObject still runs
		// for @default computation but produces a trivial {"uid": "uid(x)"} fragment.
		// Emitting that as a set mutation is a no-op but breaks tests expecting only
		// the delete mutation.
		fragMap, _ := urw.setFrag.fragment.(map[string]interface{})
		hasRealUpdate := len(urw.setFrag.deletes) > 0
		if !hasRealUpdate {
			for k := range fragMap {
				if k != "uid" {
					hasRealUpdate = true
					break
				}
			}
		}
		if hasRealUpdate {
			urw.setFrag.conditions = append(urw.setFrag.conditions, updateMutationCondition)
			// what the records came to differently is written for each of them
			var perQueries []*dql.GraphQuery
			var perMutations []*dgoapi.Mutation
			if len(others) > 0 {
				rewrites := append([]recordRewrite{{uid: xidMetadata.matched[0], frag: urw.setFrag}}, others...)
				for _, o := range others {
					if o.frag != nil {
						o.frag.conditions = append(o.frag.conditions, updateMutationCondition)
					}
				}
				var errSplit error
				perQueries, perMutations, errSplit = splitPerRecord(mutatedType, rewrites,
					fmt.Sprintf("@if(%s)", strings.Join(urw.setFrag.conditions, " AND ")))
				if errSplit != nil {
					tell([]error{errSplit})
				}
			}
			// a new record that is of one record only is written once for each record
			// the update names, not once for them all (owned_per_record.go)
			apieceQueries, apiece, errApiece := ownedPerRecord(mutatedType, urw.setFrag, xidMetadata.matched,
				fmt.Sprintf("@if(%s)", strings.Join(urw.setFrag.conditions, " AND ")))
			retErrors = schema.AppendGQLErrs(retErrors, errApiece)
			mutSet, errSet := mutationFromFragment(
				urw.setFrag,
				func(frag *mutationFragment) ([]byte, error) {
					return json.Marshal(frag.fragment)
				},
				func(frag *mutationFragment) ([]byte, error) {
					if len(frag.deletes) > 0 {
						return json.Marshal(frag.deletes)
					}
					return nil, nil
				})

			if mutSet != nil {
				mutations = append(mutations, mutSet)
			}
			retErrors = schema.AppendGQLErrs(retErrors, errSet)
			queries = append(queries, urw.setFrag.queries...)
			mutations = append(mutations, apiece...)
			queries = append(queries, apieceQueries...)
			mutations = append(mutations, perMutations...)
			queries = append(queries, perQueries...)
		}
	}

	if urw.delFrag != nil {
		urw.delFrag.conditions = append(urw.delFrag.conditions, updateMutationCondition)
		mutDel, errDel := mutationFromFragment(
			urw.delFrag,
			func(frag *mutationFragment) ([]byte, error) {
				return nil, nil
			},
			func(frag *mutationFragment) ([]byte, error) {
				return json.Marshal(frag.fragment)
			})

		if mutDel != nil {
			mutations = append(mutations, mutDel)
		}
		retErrors = schema.AppendGQLErrs(retErrors, errDel)
		queries = append(queries, urw.delFrag.queries...)
	}

	if urw.setFrag != nil {
		copyTypeMap(urw.setFrag.newNodes, newNodes)
	}
	if urw.delFrag != nil {
		copyTypeMap(urw.delFrag.newNodes, newNodes)
	}

	// The flag and the unit of a record in the Trash are not taken off with `remove`: that
	// would bring the record back past everything a restore is held to (its owners, its
	// rules), with its unit still holding it.
	if err := refuseRemoveOfSoftState(mutatedType, urw.delFrag); err != nil {
		return ret, schema.AsGQLErrors(err)
	}
	for _, frag := range []*mutationFragment{urw.setFrag, urw.delFrag} {
		if err := refuseThroughInterface(m, frag); err != nil {
			return ret, schema.AsGQLErrors(err)
		}
	}

	// An update that writes the type's soft-delete flag takes the records it owns with
	// it, or is held to its owners (soft_delete.go). Only where the update itself runs.
	urw.softDelete = nil
	if len(mutations) > 0 && retErrors == nil && definesVar(queries, MutationQueryVar) {
		if plan := planSoftDelete(mutatedType, urw.setFrag); plan != nil {
			plan.first = sliceArg(m)
			if m.ArgValue(schema.SoftSliceArg) != nil && plan.first <= 0 {
				return ret, schema.AsGQLErrors(errors.Errorf("%s must be more than 0", schema.SoftSliceArg))
			}
			if plan.first == 0 && plan.setting {
				plan.first = urw.sliceFallback
			}
			root, _ := urw.setFrag.fragment.(map[string]interface{})
			softQueries, softMutations, err := plan.upsertParts(root,
				fmt.Sprintf("@if(%s)", updateMutationCondition))
			if err != nil {
				return ret, schema.AsGQLErrors(err)
			}
			queries = append(queries, softQueries...)
			mutations = append(mutations, softMutations...)
			if plan.guard != "" {
				for _, m := range mutations {
					m.Cond = andCond(m.Cond, plan.guard)
				}
			}
			urw.softDelete = plan
		}
	}
	limitRecords(ctx, queries, mutations)

	if len(mutations) > 0 {
		ret = append(ret, &UpsertMutation{
			Query:     queries,
			Mutations: mutations,
			NewNodes:  newNodes,
		})
	}
	return ret, retErrors
}

// FromMutationResult rewrites the query part of a GraphQL add mutation into a Dgraph query.
func (arw *AddRewriter) FromMutationResult(
	ctx context.Context,
	mutation schema.Mutation,
	assigned map[string]string,
	result map[string]interface{}) ([]*dql.GraphQuery, error) {

	var errs error

	for _, frag := range arw.frags {
		err := checkResult(frag, result)
		errs = schema.AppendGQLErrs(errs, err)
	}

	// Find any newly added/updated rootUIDs.
	uids, err := convertIDsWithErr(arw.MutatedRootUIDs(mutation, assigned, result))
	errs = schema.AppendGQLErrs(errs, err)

	// Find out if its an upsert with Add mutation.
	// In this case, it may happen that no new node is created, but there may still
	// be some updated nodes. We don't throw an error in this case.
	upsert := false
	upsertVal := mutation.ArgValue(schema.UpsertArgName)
	if upsertVal != nil {
		upsert = upsertVal.(bool)
	}

	// This error is only relevant in case this is not an Upsert with Add Mutation.
	// During upsert with Add mutation, it may happen that no new nodes are created and
	// everything is perfectly alright.
	if len(uids) == 0 && errs == nil && !upsert {
		errs = schema.AsGQLErrors(errors.Errorf("no new node was created"))
	}

	customClaims, err := mutation.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return nil, err
	}

	addResultAuthVarCache := make(map[string]string)
	authRw := &authRewriter{
		authVariables: customClaims.AuthVariables,
		varGen:        NewVariableGenerator(),
		selector:      queryAuthSelector,
		parentVarName: mutation.MutatedType().Name() + "Root",
		mutVarCache:   &addResultAuthVarCache,
		forceForward:  true,
		grants:        mutationResultGrants(ctx, customClaims.AuthVariables, mutation.QueryField()),
	}
	authRw.hasAuthRules = hasAuthRules(mutation.QueryField(), authRw)

	if errs != nil {
		return nil, errs
	}
	// No errors are thrown while rewriting queries by Ids.
	return rewriteAsQueryByIds(mutation.QueryField(), uids, authRw, mutation.Alias()), nil
}

// FromMutationResult rewrites the query part of a GraphQL update mutation into a Dgraph query.
func (urw *UpdateRewriter) FromMutationResult(
	ctx context.Context,
	mutation schema.Mutation,
	assigned map[string]string,
	result map[string]interface{}) ([]*dql.GraphQuery, error) {

	err := checkResult(urw.setFrag, result)
	if err != nil {
		return nil, err
	}
	err = checkResult(urw.delFrag, result)
	if err != nil {
		return nil, err
	}

	uids, err := convertIDsWithErr(urw.MutatedRootUIDs(mutation, assigned, result))
	if err != nil {
		return nil, err
	}

	customClaims, err := mutation.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return nil, err
	}

	updateResultAuthVarCache := make(map[string]string)
	authRw := &authRewriter{
		authVariables: customClaims.AuthVariables,
		varGen:        NewVariableGenerator(),
		selector:      queryAuthSelector,
		parentVarName: mutation.MutatedType().Name() + "Root",
		mutVarCache:   &updateResultAuthVarCache,
		forceForward:  true,
		grants:        mutationResultGrants(ctx, customClaims.AuthVariables, mutation.QueryField()),
	}
	authRw.hasAuthRules = hasAuthRules(mutation.QueryField(), authRw)
	return rewriteAsQueryByIds(mutation.QueryField(), uids, authRw, mutation.Alias()), nil
}

func (arw *AddRewriter) MutatedRootUIDs(
	mutation schema.Mutation,
	assigned map[string]string,
	result map[string]interface{}) []string {

	var rootUIDs []string // This stores a list of added or updated rootUIDs.

	for _, frag := range arw.frags {
		fragUid := frag.fragment.(map[string]interface{})["uid"].(string)
		blankNodeName := strings.TrimPrefix(fragUid, "_:")
		uid, ok := assigned[blankNodeName]
		if ok {
			// any newly added uids will be present in assigned map
			rootUIDs = append(rootUIDs, uid)
		} else {
			// node was not part of assigned map. It is likely going to be part of Updated UIDs map.
			// Extract and add any updated uids. This is done for upsert With Add Mutation.
			// We extract out the variable name, eg. Project1 from uid(Project1)
			uidVar := strings.TrimSuffix(strings.TrimPrefix(fragUid, "uid("), ")")
			rootUIDs = append(rootUIDs, extractMutated(result, uidVar)...)
		}
	}

	return rootUIDs
}

func (urw *UpdateRewriter) MutatedRootUIDs(
	mutation schema.Mutation,
	assigned map[string]string,
	result map[string]interface{}) []string {

	return extractMutated(result, mutation.Name())
}

func extractMutated(result map[string]interface{}, mutatedField string) []string {
	var mutated []string

	if val, ok := result[mutatedField].([]interface{}); ok {
		for _, v := range val {
			if obj, vok := v.(map[string]interface{}); vok {
				if uid, uok := obj["uid"].(string); uok {
					mutated = append(mutated, uid)
				}
			}
		}
	}
	return mutated
}

// convertIDsWithErr is similar to convertIDs, except that it also returns the errors, if any.
func convertIDsWithErr(uidSlice []string) ([]uint64, error) {
	var errs error
	ret := make([]uint64, 0, len(uidSlice))
	for _, id := range uidSlice {
		uid, err := strconv.ParseUint(id, 0, 64)
		if err != nil {
			errs = schema.AppendGQLErrs(errs, schema.GQLWrapf(err,
				"received %s as a uid from Dgraph, but couldn't parse it as uint64", id))
			continue
		}
		ret = append(ret, uid)
	}
	return ret, errs
}

// checkResult checks if any mutationFragment in frags was successful in result.
// If any one of the frags (which correspond to conditional mutations) succeeded,
// then the mutation ran through ok.  Otherwise return an error showing why
// at least one of the mutations failed.
func checkResult(frag *mutationFragment, result map[string]interface{}) error {
	if frag == nil {
		return nil
	}

	if result == nil {
		return nil
	}

	err := frag.check(result)
	return err
}

func extractMutationFilter(m schema.Mutation) map[string]interface{} {
	var filter map[string]interface{}
	mutationType := m.MutationType()
	if mutationType == schema.UpdateMutation {
		input, ok := m.ArgValue("input").(map[string]interface{})
		if ok {
			filter, _ = input["filter"].(map[string]interface{})
		}
	} else if mutationType == schema.DeleteMutation || mutationType == schema.SoftSliceMutation {
		filter, _ = m.ArgValue("filter").(map[string]interface{})
	}
	return filter
}

func RewriteUpsertQueryFromMutation(
	m schema.Mutation,
	authRw *authRewriter,
	mutationQueryVar string,
	queryAttribute string,
	nodeID string) []*dql.GraphQuery {
	// The query needs to assign the results to a variable, so that the mutation can use them.
	dgQuery := []*dql.GraphQuery{{
		Var:  mutationQueryVar,
		Attr: queryAttribute,
	}}

	rbac := authRw.evaluateStaticRules(m.MutatedType())
	if rbac == schema.Negative {
		dgQuery[0].Attr = m.ResponseName() + "()"
		return dgQuery
	}

	// For interface, empty delete mutation should be returned if Auth rules are
	// not satisfied even for a single implementing type
	if m.MutatedType().IsInterface() {
		implementingTypesHasFailedRules := false
		implementingTypes := m.MutatedType().ImplementingTypes()
		for _, typ := range implementingTypes {
			if authRw.evaluateStaticRules(typ) != schema.Negative {
				implementingTypesHasFailedRules = true
			}
		}

		if !implementingTypesHasFailedRules {
			dgQuery[0].Attr = m.ResponseName() + "()"
			return dgQuery
		}
	}

	// Add uid, dgraph.type and old value fields to the upsert query.
	// uid is used to get the list of nodes upserted.
	// dgraph.type is used for filtering.
	// old values are returned to the user.
	dgQuery[0].Children = append(dgQuery[0].Children, getFieldsForExistsQuery(m.MutatedType())...)

	// TODO - Cache this instead of this being a loop to find the IDField.
	// nodeID is contains upsertVar in case this is an upsert with Add Mutation.
	// In all other cases nodeID is set to empty.
	// If it is set to empty, this is either a delete or update mutation.
	// In that case, we extract the IDs on which to apply this mutation using
	// extractMutationFilter.
	if nodeID == "" {
		filter := extractMutationFilter(m)
		if ids := idFilter(filter, m.MutatedType().IDField()); ids != nil {
			addUIDFunc(dgQuery[0], ids)
		} else {
			addTypeFunc(dgQuery[0], m.MutatedType().DgraphName())
		}

		_, varQry := addFilter(dgQuery[0], m.MutatedType(), filter, authRw, m.Alias())
		dgQuery = append(dgQuery, varQry...)
	} else {
		// It means this is called from upsert with Add mutation.
		// nodeID will be uid of the node to be upserted. We add UID func
		// and type filter to generate query like
		// State3 as addState(func: uid(0x13)) @filter(type(State)) {
		//  	uid
		// }
		uid, err := strconv.ParseUint(nodeID, 0, 64)
		if err != nil {
			dgQuery[0].Attr = m.ResponseName() + "()"
			return dgQuery
		}
		addUIDFunc(dgQuery[0], []uint64{uid})
		addTypeFilter(dgQuery[0], m.MutatedType())
	}
	dgQuery, _ = authRw.addAuthQueries(m.MutatedType(), dgQuery, rbac)

	return dgQuery
}

// removeNodeReference removes any reference we know about (via @hasInverse) into a node.
func removeNodeReference(m schema.Mutation, authRw *authRewriter,
	qry *dql.GraphQuery) []interface{} {
	var deletes []interface{}
	for _, fld := range m.MutatedType().Fields() {
		invField := fld.Inverse()
		if invField == nil {
			// This field be a reverse edge, in that case we need to delete the incoming connections
			// to this node via its forward edges.
			invField = fld.ForwardEdge()
			if invField == nil {
				continue
			}
		}
		varName := authRw.varGen.Next(fld.Type(), "", "", false)

		qry.Children = append(qry.Children,
			&dql.GraphQuery{
				Var:  varName,
				Attr: invField.Type().DgraphPredicate(fld.Name()),
			})

		delFldName := fld.Type().DgraphPredicate(invField.Name())
		del := map[string]interface{}{"uid": MutationQueryVarUID}
		if invField.Type().ListType() == nil {
			deletes = append(deletes, map[string]interface{}{
				"uid":      fmt.Sprintf("uid(%s)", varName),
				delFldName: del})
		} else {
			deletes = append(deletes, map[string]interface{}{
				"uid":      fmt.Sprintf("uid(%s)", varName),
				delFldName: []interface{}{del}})
		}
	}
	return deletes
}

func (drw *deleteRewriter) Rewrite(
	ctx context.Context,
	m schema.Mutation,
	idExistence map[string]string) ([]*UpsertMutation, error) {

	if m.MutationType() != schema.DeleteMutation {
		return nil, errors.Errorf(
			"(internal error) call to build delete mutation for %s mutation type",
			m.MutationType())
	}

	if err := refuseThroughInterface(m, nil); err != nil {
		return nil, err
	}

	customClaims, err := m.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return nil, err
	}

	deleteAuthVarCache := make(map[string]string)
	authRw := &authRewriter{
		authVariables: customClaims.AuthVariables,
		varGen:        drw.VarGen,
		selector:      deleteAuthSelector,
		parentVarName: m.MutatedType().Name() + "Root",
		mutVarCache:   &deleteAuthVarCache,
		forceForward:  true,
		grants:        mutationGrants(ctx, customClaims.AuthVariables, m.MutatedType(), deleteAuthSelector, true),
	}
	// Delete root queries don't have nested auth traversals referencing the root var;
	// the result pre-query (queryAuthRw below) handles its own auth separately.
	authRw.hasAuthRules = false

	dgQry := RewriteUpsertQueryFromMutation(m, authRw, MutationQueryVar, m.Name(), "")
	qry := dgQry[0]

	deletes := []interface{}{map[string]interface{}{"uid": "uid(x)"}}
	// We need to remove node reference only if auth rule succeeds.
	if qry.Attr != m.ResponseName()+"()" {
		// We need to delete the node and then any reference we know about (via @hasInverse)
		// into this node.
		deletes = append(deletes, removeNodeReference(m, authRw, qry)...)
	}

	b, err := json.Marshal(deletes)
	if err != nil {
		return nil, err
	}

	upserts := []*UpsertMutation{{
		Query:     dgQry,
		Mutations: []*dgoapi.Mutation{{DeleteJson: b}},
	}}
	// A type that must be flagged before it is deleted for good (soft_delete.go).
	guardDeleteOfUnflagged(m.MutatedType(), upserts[0])
	noteUnitsOfDelete(m.MutatedType(), upserts[0])
	limitRecords(ctx, upserts[0].Query, upserts[0].Mutations)
	// A type with an edge that other nodes depend on (restrict_delete.go).
	guardRestrictedDelete(m.MutatedType(), upserts[0])

	// If the mutation had the query field, then we also need to query the nodes which are going to
	// be deleted before they are deleted. Let's add a query to do that.
	if queryField := m.QueryField(); queryField != nil {
		deleteQryAuthVarCache := make(map[string]string)
		// hasAuthRules should reflect whether any CHILD field (not the root type itself) has
		// query auth that will emit traversal vars referencing the parent root var (parentVarName).
		// Checking the root type's own auth (Log, Tweets) would incorrectly set this to true —
		// those rules are handled by the root-var scaffolding that addAuthQueries generates for
		// itself, not by a child traversal that references parentVarName.
		childHasQueryAuth := false
		for _, f := range queryField.SelectionSet() {
			if hasAuthRules(f, &authRewriter{selector: queryAuthSelector}) {
				childHasQueryAuth = true
				break
			}
		}
		queryAuthRw := &authRewriter{
			authVariables: customClaims.AuthVariables,
			varGen:        drw.VarGen,
			selector:      queryAuthSelector,
			filterByUid:   true,
			parentVarName: drw.VarGen.Next(queryField.Type(), "", "", false),
			varName:       MutationQueryVar,
			hasAuthRules:  childHasQueryAuth,
			mutVarCache:   &deleteQryAuthVarCache,
			forceForward:  true,
			grants:        mutationResultGrants(ctx, customClaims.AuthVariables, queryField),
		}

		// these queries are responsible for querying the queryField
		queryFieldQry := rewriteAsQuery(queryField, queryAuthRw, MutationQueryVar)

		// we don't want the `x` query to show up in GraphQL JSON response while querying the query
		// field. So, need to make it `var` query and remove any children from it as there can be
		// variables in them which won't be used in this query.
		// Need to make a copy because the query for the 1st upsert shouldn't be affected.
		qryCopy := &dql.GraphQuery{
			Var:      MutationQueryVar,
			Attr:     "var",
			Func:     qry.Func,
			Children: nil, // no need to copy children
			Filter:   qry.Filter,
		}
		// if there wasn't any root func because auth RBAC processing may have filtered out
		// everything, then need to append () to attr so that a valid DQL is formed.
		if qryCopy.Func == nil {
			qryCopy.Attr = qryCopy.Attr + "()"
		}
		// if the queryFieldQry didn't use the variable `x`, then need to make qryCopy not use that
		// variable name, so that a valid DQL is formed. This happens when RBAC processing returns
		// false.
		if queryFieldQry[0].Attr == queryField.DgraphAlias()+"()" {
			qryCopy.Var = ""
		}
		queryFieldQry = append(append([]*dql.GraphQuery{qryCopy}, dgQry[1:]...), queryFieldQry...)
		upserts = append(upserts, &UpsertMutation{Query: queryFieldQry})
	}

	return upserts, err
}

func (drw *deleteRewriter) FromMutationResult(
	ctx context.Context,
	mutation schema.Mutation,
	assigned map[string]string,
	result map[string]interface{}) ([]*dql.GraphQuery, error) {

	// There's no query that follows a delete
	return nil, nil
}

func (drw *deleteRewriter) MutatedRootUIDs(
	mutation schema.Mutation,
	assigned map[string]string,
	result map[string]interface{}) []string {

	return extractMutated(result, mutation.Name())
}

// RewriteQueries on deleteRewriter does not return any queries. queries to check
// existence of nodes are not needed as part of Delete Mutation.
// The function generates VarGen and XidMetadata which are used in Rewrite function.
func (drw *deleteRewriter) RewriteQueries(
	ctx context.Context,
	m schema.Mutation) ([]*dql.GraphQuery, []string, error) {

	drw.VarGen = NewVariableGenerator()

	return []*dql.GraphQuery{}, []string{}, nil
}

func asUID(val interface{}) (uint64, error) {
	if val == nil {
		return 0, errors.Errorf("ID value was null")
	}

	id, ok := val.(string)
	uid, err := strconv.ParseUint(id, 0, 64)

	if !ok || err != nil {
		return 0, errors.Errorf("ID argument (%s) was not able to be parsed", id)
	}

	return uid, nil
}

func addAuthSelector(t schema.Type) *schema.RuleNode {
	auth := t.AuthRules()
	if auth == nil || auth.Rules == nil {
		return nil
	}
	// Cascade auth rules (CascadeBundlePred/CascadeInversePred) are fully enforced for add.
	// The OR structure means an efficient arm (e.g. ownership via Workspace lookup) satisfies
	// the check without requiring expensive IAMBinding var-chains to succeed in mutation context.
	// Dgraph's fillVars gracefully returns empty UIDs for unresolvable var-blocks, failing only
	// those specific OR arms — not the whole auth check.
	return auth.Rules.Add
}

func updateAuthSelector(t schema.Type) *schema.RuleNode {
	auth := t.AuthRules()
	if auth == nil || auth.Rules == nil {
		return nil
	}
	// Same rationale as addAuthSelector — cascade auth is enforced for update mutations.
	return auth.Rules.Update
}

func deleteAuthSelector(t schema.Type) *schema.RuleNode {
	auth := t.AuthRules()
	if auth == nil || auth.Rules == nil {
		return nil
	}
	return auth.Rules.Delete
}

func mutationFromFragment(
	frag *mutationFragment,
	setBuilder, delBuilder mutationBuilder) (*dgoapi.Mutation, error) {

	if frag == nil {
		return nil, nil
	}

	var conditions string
	if len(frag.conditions) > 0 {
		conditions = fmt.Sprintf("@if(%s)", strings.Join(frag.conditions, " AND "))
	}

	set, err := setBuilder(frag)
	if err != nil {
		return nil, schema.AsGQLErrors(err)
	}

	del, err := delBuilder(frag)
	if err != nil {
		return nil, schema.AsGQLErrors(err)
	}

	return &dgoapi.Mutation{
		SetJson:    set,
		DeleteJson: del,
		Cond:       conditions,
	}, nil

}

// getFieldsForExistsQuery collects all fields marked @oldValue for a given type,
// preparing them for inclusion in a DQL query. Edge fields with nested selections
// (from @oldValue(fields:[...])) are emitted as nested GraphQuery children.
func getFieldsForExistsQuery(typ schema.Type) []*dql.GraphQuery {
	children := []*dql.GraphQuery{
		{Attr: "uid"},
		{Attr: "dgraph.type"},
	}
	selections := typ.GetOldValueFieldsForQuery()
	children = append(children, oldValueSelectionToGraphQuery(selections)...)

	// Also fetch @hasInverse(immutable: true) fields so the pre-mutation existence
	// result carries the current edge target. This is used in rewriteObject to enforce
	// the write-once constraint: if the edge is already set to a DIFFERENT node, the
	// mutation is rejected. The field is aliased to its GraphQL name so OldValues is
	// keyed by field name (e.g. "workspace"), matching the schema field lookup below.
	//
	// Skip any field already covered by the @oldValue selection above — the @oldValue
	// DQL node always starts with a {uid} child, so the immutable-inverse check in
	// rewriteObject can read the linked uid from OldValues without a duplicate entry.
	// Emitting the same predicate twice in a DQL block causes Dgraph to reject the
	// query with "X not allowed multiple times in same sub-query".
	for _, fld := range typ.Fields() {
		if !fld.IsImmutableInverse() {
			continue
		}
		if _, coveredByOldValue := selections[fld.Name()]; coveredByOldValue {
			// Already emitted by oldValueSelectionToGraphQuery above; uid is
			// always the first child of that selection, so the immutable-inverse
			// enforcement still reads the correct linked uid from OldValues.
			continue
		}
		// For list-type inverse fields (one-to-many, e.g. JobBoard.hasPortalForm: [PortalForm]),
		// the collision check in rewriteObject is skipped entirely — the immutability
		// constraint is enforced from the scalar side (PortalForm.forJobBoard) only.
		// Fetching the list here would pull an unbounded number of uids for no benefit,
		// so skip it to avoid overfetching on large collections.
		if fld.Type().ListType() != nil {
			continue
		}
		children = append(children, &dql.GraphQuery{
			// Use "alias : predicate" form so the Dgraph response keys the result
			// by the GraphQL field name (fld.Name()). The immutability check in
			// rewriteObject looks up nodeData[invField.Name()], which must match.
			Attr: fmt.Sprintf("%s : %s", fld.Name(), fld.DgraphPredicate()),
			Children: []*dql.GraphQuery{
				{Attr: "uid"},
			},
		})
	}
	return children
}

// oldValueSelectionToGraphQuery converts a map[string]*OldValueSelection into
// a flat list of *dql.GraphQuery nodes, recursing into SubFields for edges.
// When an edge selection carries First > 0 or a non-empty Sort, those are
// applied to the corresponding DQL query node so the pre-query is bounded
// and/or ordered before the result is captured as `before`.
func oldValueSelectionToGraphQuery(selections map[string]*schema.OldValueSelection) []*dql.GraphQuery {
	var result []*dql.GraphQuery
	for gqlName, sel := range selections {
		// ID field (type: ID!) — alias the DQL built-in `uid` to the GraphQL
		// field name so the result carries `"id": "0x1abc"` alongside the
		// always-present `"uid"` key. This makes before.owner.id accessible in
		// CEL when the user declares `@oldValue(fields: ["id"])` or a path like
		// `@oldValue(fields: ["owner.id"])`.
		if sel.IsUID {
			result = append(result, &dql.GraphQuery{
				Attr: fmt.Sprintf("%s : uid", gqlName),
			})
			continue
		}
		if len(sel.SubFields) == 0 {
			// Scalar leaf — alias GraphQL name to Dgraph predicate.
			result = append(result, &dql.GraphQuery{
				Attr: fmt.Sprintf("%s : %s", gqlName, sel.DgraphPredicate),
			})
		} else {
			// Edge field — alias the predicate to the GraphQL field name so the
			// result key is `hasAddress` (not `Company.hasAddress`), making
			// `before.hasAddress` accessible in expr context.
			subChildren := []*dql.GraphQuery{{Attr: "uid"}}
			subChildren = append(subChildren, oldValueSelectionToGraphQuery(sel.SubFields)...)
			gq := &dql.GraphQuery{
				Attr:     fmt.Sprintf("%s : %s", gqlName, sel.DgraphPredicate),
				Children: subChildren,
			}
			// Apply first (pagination limit).
			if sel.First > 0 {
				if gq.Args == nil {
					gq.Args = make(map[string]string)
				}
				gq.Args["first"] = strconv.Itoa(sel.First)
			}
			// Apply sort. The sort value is either a plain field name (ascending)
			// or prefixed with "-" (descending).
			if sel.Sort != "" {
				desc := false
				pred := sel.Sort
				if len(pred) > 0 && pred[0] == '-' {
					desc = true
					pred = pred[1:]
				}
				gq.Order = append(gq.Order, &pb.Order{
					Attr: pred,
					Desc: desc,
				})
			}
			result = append(result, gq)
		}
	}
	return result
}

// BuildOldValuePreQuery takes the upsert query blocks produced by deleteRewriter and
// returns an augmented slice that can be executed read-only to resolve the pre-deletion
// state for any fields marked with @oldValue.
func BuildOldValuePreQuery(queryBlocks []*dql.GraphQuery, rootVar, rootTypeName string, selections map[string]*schema.OldValueSelection) []*dql.GraphQuery {
	var allVars []string
	var collectVars func(blocks []*dql.GraphQuery)
	collectVars = func(blocks []*dql.GraphQuery) {
		for _, b := range blocks {
			if b.Var != "" {
				allVars = append(allVars, b.Var)
			}
			collectVars(b.Children)
		}
	}
	if len(queryBlocks) > 0 {
		collectVars([]*dql.GraphQuery{queryBlocks[0]})
	}

	if len(allVars) == 0 {
		return queryBlocks
	}

	consumerFunc := &dql.Function{Name: "uid"}
	for _, varName := range allVars {
		consumerFunc.Args = append(consumerFunc.Args, dql.Arg{Value: varName, IsDQLVar: true})
		consumerFunc.NeedsVar = append(consumerFunc.NeedsVar, dql.VarContext{Name: varName, Typ: dql.UidVar})
	}

	children := []*dql.GraphQuery{
		{Attr: "uid"},
		{Attr: "dgraph.type"},
	}
	children = append(children, oldValueSelectionToGraphQuery(selections)...)

	beforeBlock := &dql.GraphQuery{
		Attr: "before",
		Func: consumerFunc,
		Filter: &dql.FilterTree{
			Func: &dql.Function{
				Name: "type",
				Args: []dql.Arg{{Value: rootTypeName}},
			},
		},
		Children: children,
	}

	return append(queryBlocks, beforeBlock)
}

// BuildOldValuePostQuery constructs a DQL query block to fetch the post-mutation
// state ("after") for fields annotated with @oldValue on the given root UIDs.
func BuildOldValuePostQuery(rootUIDs []string, rootTypeName string, selections map[string]*schema.OldValueSelection) []*dql.GraphQuery {
	parsedUIDs := make([]uint64, 0, len(rootUIDs))
	for _, uid := range rootUIDs {
		if v := mustParseUID(uid); v != 0 {
			parsedUIDs = append(parsedUIDs, v)
		}
	}
	if len(parsedUIDs) == 0 {
		return nil
	}

	children := []*dql.GraphQuery{
		{Attr: "uid"},
		{Attr: "dgraph.type"},
	}
	children = append(children, oldValueSelectionToGraphQuery(selections)...)

	afterBlock := &dql.GraphQuery{
		Attr: "after",
		Func: &dql.Function{
			Name: "uid",
			UID:  parsedUIDs,
		},
		Filter: &dql.FilterTree{
			Func: &dql.Function{
				Name: "type",
				Args: []dql.Arg{{Value: rootTypeName}},
			},
		},
		Children: children,
	}

	return []*dql.GraphQuery{afterBlock}
}

func checkXIDExistsQuery(xidVariable, xidString, xidPredicate string, typ schema.Type,
	interfaceType schema.Type) *dql.GraphQuery {
	qry := &dql.GraphQuery{
		Attr: xidVariable,
		Func: &dql.Function{
			Name: "eq",
			Args: []dql.Arg{
				{Value: typ.DgraphPredicate(xidPredicate)},
				{Value: maybeQuoteArg("eq", xidString)},
			},
		},
		Children: getFieldsForExistsQuery(typ),
	}

	return qry
}

func checkUIDExistsQuery(val interface{}, variable string, typ schema.Type) (*dql.GraphQuery, error) {
	uid, err := asUID(val)
	if err != nil {
		return nil, err
	}

	query := &dql.GraphQuery{
		Attr:     variable,
		UID:      []uint64{uid},
		Children: getFieldsForExistsQuery(typ),
	}
	addUIDFunc(query, []uint64{uid})
	return query, nil
}

// asIDReference makes a mutation fragment that resolves a reference to the uid in val.  There's
// a bit of extra mutation to build if the original mutation contains a reference to
// another node: e.g it was say adding a Post with:
// { "title": "...", "author": { "id": "0x123" }, ... }
// and we'd gotten to here        ^^
// in rewriteObject with srcField = "author" srcUID = "XYZ"
// and the schema says that Post.author and Author.Posts are inverses of each other, then we need
// to make sure that inverse link is added/removed.  We have to make sure the Dgraph upsert
// mutation ends up like:
//
// mutation :
// { "uid": "XYZ", "title": "...", "author": { "id": "0x123", "posts": [ { "uid": "XYZ" } ] }, ... }
// asIDReference builds the fragment
// { "id": "0x123", "posts": [ { "uid": "XYZ" } ] }

// isDgraphInternalField reports whether key is a DQL-internal field that the Dgraph
// engine injects into query results but that is never part of the GraphQL schema.
// Specifically:
//
//   - "uid"          — the raw 64-bit Dgraph node identifier
//   - "dgraph.type"  — internal type annotation array
//   - "__typename"   — GraphQL introspection field
//
// These keys may appear inside objects passed to rewriteObject when a @transform
// expression forwards a before/after sub-object that was returned by a Phase-1
// existence / @oldValue DQL query.  They must be:
//   - skipped when deciding if an object is "ref-only" (contains only @id fields), and
//   - never mistaken for unknown schema fields that would fail validation.
func isDgraphInternalField(key string) bool {
	switch key {
	case "uid", "dgraph.type", "__typename",
		// __refOnly is a transient sentinel injected by the @default loop when a
		// DgraphDefault action arg declares refOnly: true/false. It is stripped at
		// the top of rewriteObject before any field processing. This case is a
		// belt-and-suspenders guard so the sentinel is treated as inert even if it
		// somehow reaches computeIsRefOnly.
		"__refOnly":
		return true
	}
	return false
}

// computeIsRefOnly reports whether obj is a pure cross-reference — i.e. every
// key (after excluding the inverse field, Dgraph-internal fields, and any
// caller-supplied skipFields) is an @id (XID) field.
//
// skipFields is optional (nil is valid). It allows the caller to declare
// fields that are present in obj for operational reasons (e.g. injected by a
// @transform or lambda) but should not count as "node content" for the
// ref-only determination.
//
// Typical call with no skips:
//
//	computeIsRefOnly(obj, xids, exclude, nil)
//
// Typical call skipping a transform-injected field:
//
//	computeIsRefOnly(obj, xids, exclude, map[string]struct{}{"inWorkspace": {}})
func computeIsRefOnly(
	obj map[string]interface{},
	xids []schema.FieldDefinition,
	exclude string,
	skipFields map[string]struct{},
) bool {
	for key := range obj {
		if key == exclude || isDgraphInternalField(key) {
			continue
		}
		if _, skip := skipFields[key]; skip {
			continue
		}
		fieldIsXid := false
		for _, xid := range xids {
			if xid.Name() == key {
				fieldIsXid = true
				break
			}
		}
		if !fieldIsXid {
			return false
		}
	}
	return true
}
func asIDReference(
	ctx context.Context,
	val interface{},
	srcField schema.FieldDefinition,
	srcUID string,
	varGen *VariableGenerator,
	isRemove bool) *mutationFragment {

	result := make(map[string]interface{}, 2)
	frag := newFragment(result)

	// No need to check if this is a valid UID. It is because this would have been checked
	// in checkUIDExistsQuery function called from corresponding getExistenceQueries function.

	result["uid"] = val // val will contain the UID string.

	addInverseLink(result, srcField, srcUID)

	// Delete any additional old edges from inverse nodes in case this is not a remove
	// as part of an Update Mutation.
	if !isRemove {
		addAdditionalDeletes(ctx, frag, varGen, srcField, srcUID, val.(string))
	}
	return frag

}

// rewriteObject rewrites obj to a list of mutation fragments.  See AddRewriter.Rewrite
// for a description of what those fragments look like.
//
// GraphQL validation has already ensured that the types of arguments (or variables)
// are correct and has ensured that non-nullables are not null.  But for deep mutations
// that's not quite enough, and we have add some extra checking on the reference
// types.
//
// Currently adds enforce the schema ! restrictions, but updates don't.
// e.g. a Post might have `title: String!“ in the schema, but,  a Post update could
// set that to null. ATM we allow this and it'll just triggers GraphQL error propagation
// when that is in a query result.  This is the same case as deletes: e.g. deleting
// an author might make the `author: Author!` field of a bunch of Posts invalid.
// (That might actually be helpful if you want to run one mutation to remove something
// and then another to correct it.)
//
// rewriteObject builds a set of mutations. Using the argument idExistence, it is decided
// whether to create new nodes or link to existing nodes. Mutations are built recursively
// in a dfs like algorithm.
// In addition to returning the mutationFragment and any errors. It also returns upsertVar.
// In case this is an upsert Add mutation and top level node exists with XID, upsertVar stores
// the variable name of the top level node. Eg. State1
// In all other cases, upsertVar is "".
func rewriteObject(
	ctx context.Context,
	typ schema.Type,
	srcField schema.FieldDefinition,
	srcUID string,
	varGen *VariableGenerator,
	obj map[string]interface{},
	xidMetadata *xidMetadata,
	idExistence map[string]string,
	mutationType MutationType,
	authVariables map[string]interface{},
	objDel map[string]interface{}) (*mutationFragment, string, []error) {

	// There could be the following cases:
	// 1. We need to create a new node.
	// 2. We use an existing node and link it to the parent.
	//    We may have to add an inverse edge in this case. But generally, no other amendments
	//    to the node need to be done.
	// Note that as similar traversal of input tree was carried with getExistenceQueries, we
	// don't have to report the same errors.

	upsertVar := ""
	atTopLevel := srcField == nil
	var retErrors []error
	variable := ""

	// Extract the __refOnly sentinel injected by the @default loop when a field
	// carries refOnly: true/false in its DgraphDefault action arg.
	// Strip it immediately so it does not participate in any field processing.
	var refOnlyOverride *bool
	if v, ok := obj["__refOnly"]; ok {
		if b, ok := v.(bool); ok {
			refOnlyOverride = &b
		}
		delete(obj, "__refOnly")
	}

	id := typ.IDField()
	if id != nil {
		// Check if the ID field is referenced in the mutation
		if idVal, ok := obj[id.Name()]; ok {
			// This node is referenced and must definitely exist.
			// If it does not exist, we should be throwing an error.
			// No need to add query if the UID is already been seen.

			// Fetch corresponding variable name
			variable = varGen.Next(typ, id.Name(), idVal.(string), false)

			// Get whether UID exists or not from existenceQueriesResult
			if _, ok := idExistence[variable]; ok {
				// UID exists.
				// We return an error if this is at toplevel. Else, we return the ID reference
				if atTopLevel {
					// We need to conceal the error because we might be leaking information to the user if it
					// tries to add duplicate data to the field with @id.
					var err error
					if queryAuthSelector(typ) == nil {
						err = x.GqlErrorf("id %s already exists for type %s", idVal.(string), typ.Name())
					} else {
						// This error will only be reported in debug mode.
						err = x.GqlErrorf("GraphQL debug: id already exists for type %s", typ.Name())
					}
					retErrors = append(retErrors, err)
					return nil, upsertVar, retErrors
				} else {
					// @hasInverse(immutable: true) enforcement:
					// The pre-mutation existence query fetched the target node's immutable
					// inverse fields into OldValues (see getFieldsForExistsQuery).
					// Check: if srcField is the forward side of an immutable inverse pair,
					// the target node's inverse field must be unset OR already point to srcUID.
					if srcField != nil && srcField.IsImmutableInverse() {
						invField := srcField.Inverse()
						if invField != nil {
							// For list-type inverse fields (one-to-many, e.g. JobBoard.hasPortalForm: [PortalForm]),
							// the immutability is enforced from the scalar side only (PortalForm.forJobBoard).
							// A JobBoard can legitimately accumulate many PortalForms, so seeing an occupied
							// list is not a collision. Only enforce for scalar (one-to-one) inverses.
							if invField.Type().ListType() != nil {
								// one-to-many: list inverse — no collision check here.
								// The scalar side (PortalForm.forJobBoard) will enforce
								// immutability when that PortalForm itself is the target.
							} else {
								// one-to-one: scalar inverse — check for reassignment.
								oldValueMap := xidMetadata.GetOldValueMap()
								if nodeData, ok := oldValueMap[variable]; ok {
									if currentEdge, ok := nodeData[invField.Name()]; ok && currentEdge != nil {
										// Extract the current target uid from the edge map.
										var currentUID string
										switch v := currentEdge.(type) {
										case map[string]interface{}:
											currentUID, _ = v["uid"].(string)
										}
										// Allow if the edge already points to srcUID (idempotent re-establish).
										// srcUID may be a blank-node var like "uid(Group1)" for new nodes —
										// these can never match an existing UID, so they always fail the check.
										if currentUID != "" && currentUID != srcUID {
											err := x.GqlErrorf(
												"cannot link to %s %s — %s.%s is immutable "+
													"and already points to %s",
												srcField.Type().Name(), idVal.(string),
												srcField.Type().Name(), invField.Name(),
												currentUID,
											)
											retErrors = append(retErrors, err)
											return nil, upsertVar, retErrors
										}
									}
								}
							}
						}
					}
					return asIDReference(ctx, idVal, srcField, srcUID, varGen, mutationType == UpdateWithRemove), upsertVar, nil
				}
			} else {
				// Reference UID not found in idExistence.
				// If the object also carries a raw Dgraph "uid" field equal to idVal it was
				// fetched from Dgraph by a server-side query (e.g. a @transform expression
				// that reads before.someField.forJobBoard). The "uid" key is a DQL-internal
				// field that cannot appear in user-provided GraphQL input, so it is safe to
				// treat as an implicit existence proof.
				uidStr := idVal.(string)
				if rawUID, ok := obj["uid"].(string); ok && rawUID == uidStr {
					idExistence[variable] = uidStr
					return asIDReference(ctx, uidStr, srcField, srcUID, varGen,
						mutationType == UpdateWithRemove), upsertVar, nil
				}
				err := errors.Errorf("ID \"%s\" isn't a %s", uidStr, srcField.Type().Name())
				retErrors = append(retErrors, err)
				return nil, upsertVar, retErrors
			}
		}
	}

	// registeredXidVariables holds the XID variable names registered into idExistence
	// for this node. It is declared here (function scope) so the @defaults loop below
	// can read and update the registrations even though xidVariables itself is scoped
	// inside the `if len(xids) != 0 {}` block.
	var registeredXidVariables []string

	xids := typ.XIDFields()
	if len(xids) != 0 {
		// multipleNodesForSameID is true when there are multiple nodes present
		// in a result of existence queries
		multipleNodesForSameID := gotMultipleExistingNodes(xids, obj, typ, varGen, idExistence)
		// xidVariables stores the variable names for each XID.
		var xidVariables []string
		for _, xid := range xids {
			var xidString string
			if xidVal, ok := obj[xid.Name()]; ok && xidVal != nil {
				xidString, _ = extractVal(xidVal, xid.Name(), xid.Type().Name())
				variable = varGen.Next(typ, xid.Name(), xidString, false)
				existenceError := x.GqlErrorf("multiple nodes found for given xid values," +
					" updation not possible")

				// If this xid field is inherited from interface and have interface argument set, we also
				// have existence query for interface to make sure that this xid is unique across all
				// implementation types of the interface.
				// We have following cases
				// 1. If the queryResult UID exists for any of existence query (type or interface),
				//    then add a reference.
				// 2. If the queryResult UID does not exist and this is the first time we are seeing
				//    this. Then, return error.
				// 3. The queryResult UID does not exist. But, this could be a reference to an XID
				//    node added during the mutation rewriting. This is handled by adding the new blank UID
				//    to existenceQueryResult.
				interfaceTyp, interfaceVar := interfaceVariable(typ, varGen, xid.Name(), xidString)

				// Get whether node with XID exists or not from existenceQueriesResults
				_, interfaceUidExist := idExistence[interfaceVar]
				typUid, typUidExist := idExistence[variable]

				if interfaceUidExist || typUidExist {
					// node with XID exists. This is a reference.
					// We return an error if this is at toplevel. Else, we return the ID reference if
					// found node is of same type as xid field type. Because that node can be of some other
					// type in case xidField is inherited from interface.

					if atTopLevel {
						if mutationType == AddWithUpsert {
							// returns from here if we got multiple nodes as a result of existence queries.
							if multipleNodesForSameID {
								if queryAuthSelector(typ) == nil {
									retErrors = append(retErrors, existenceError)
								} else {
									retErrors = append(retErrors, x.GqlErrorf("GraphQL debug: %v", existenceError.Error()))
								}

								return nil, "", retErrors
							}
							if typUidExist {
								// This means we are in Add Mutation with upsert: true and node belong to
								// same type as of the xid field.
								// In this case, we don't return an error and continue updating this node.
								// upsertVar is set to variable and srcUID is set to uid(variable) to continue
								// updating this node.
								upsertVar = variable
								srcUID = fmt.Sprintf("uid(%s)", variable)
							} else {
								// if node is some other type as of xid Field then we can't upsert that
								// and we returns error
								retErrors = append(retErrors, xidErrorForInterfaceType(typ, xidString, xid,
									interfaceTyp.Name()))
								return nil, "", retErrors
							}
						} else {
							// We return an error as we are at top level of non-upsert mutation and the XID exists.
							// We need to conceal the error because we might be leaking information to the user if it
							// tries to add duplicate data to the field with @id.
							var err error
							if typUidExist {
								if queryAuthSelector(typ) == nil {
									err = x.GqlErrorf("id %s already exists for field %s inside type %s",
										xidString, xid.Name(), typ.Name())
								} else {
									// This error will only be reported in debug mode.
									err = x.GqlErrorf("GraphQL debug: id %s already exists for field %s"+
										" inside type %s", xidString, xid.Name(), typ.Name())
								}
								retErrors = append(retErrors, err)
								return nil, upsertVar, retErrors
							}

							retErrors = append(retErrors, xidErrorForInterfaceType(typ, xidString, xid,
								interfaceTyp.Name()))
							return nil, upsertVar, retErrors

						}
					} else {
						if multipleNodesForSameID {
							// returns from here if we got multiple nodes as a result of existence queries.
							if queryAuthSelector(typ) == nil {
								retErrors = append(retErrors, existenceError)
							} else {
								retErrors = append(retErrors, x.GqlErrorf("GraphQL debug: %v", existenceError.Error()))
							}
							return nil, "", retErrors
						}
						// As we are not at top level, we return the XID reference. We don't update this node
						// further.
						if typUidExist {
							// Case 3 fix: existing node found via one @id field (e.g. xId → 0xABC).
							// A different @id field (e.g. sId, generated by @default on the parent
							// type's @defaults loop) may have already emitted a forward-ref blank node
							// BEFORE this field was resolved (alphabetical field ordering means
							// "createdBy" is visited before "ownedBy").
							//
							// To resolve the right forward refs (and not accidentally resolve refs
							// for other nodes of the same type), we re-evaluate the @default
							// expressions for every @id field of this type using the current obj.
							// Each computed XID value uniquely identifies WHICH forward ref (if any)
							// should be patched to point to the found node's real UID.
							for _, xid := range typ.XIDFields() {
								if _, present := obj[xid.Name()]; present {
									// XID value already in obj — skip; it was already used in Phase-1
									// and would have been handled via idExistence directly.
									continue
								}
								// @id field not present in user input → may be a @default-computed XID.
								// Compute the default value using the current obj.
								defVal, _, err := xid.GetDefaultValue(defaultDirectiveAddAct, typ.Name(), obj, schema.AuthCtx{}, nil, nil)
								if err != nil || defVal == nil {
									continue
								}
								defStr, xerr := extractVal(defVal, xid.Name(), xid.Type().Name())
								if xerr != nil || defStr == "" {
									continue
								}
								// varGen.Next is idempotent for values already registered.
								xidVar := varGen.Next(typ, xid.Name(), defStr, false)
								if blankNode, hasFwd := xidMetadata.forwardRefs[xidVar]; hasFwd {
									xidMetadata.resolveExactFwdRef(blankNode, typUid)
								}
							}
							return asIDReference(ctx, typUid, srcField, srcUID, varGen,
								mutationType == UpdateWithRemove), upsertVar, nil
						}
						// returns error if xid is present in some other implementing type
						retErrors = append(retErrors, xidErrorForInterfaceType(typ, xidString, xid,
							interfaceTyp.Name()))
						return nil, upsertVar, retErrors
					}
				} else {
					xidVariables = append(xidVariables, variable)
				}
			}
		}

		if len(xidVariables) != 0 {
			exclude := ""
			if srcField != nil {
				invField := srcField.Inverse()
				if invField != nil {
					exclude = invField.Name()
				}
			}
			// Node with XIDs does not exist. It means this is a new node.
			// This node will be created later.
			//
			// Normally variableObjMap[xidVariables[0]] holds the first (full) definition of
			// this XID node seen during Phase-1 existenceQueries scanning, and we switch obj
			// to it so that subsequent reference-only occurrences of the same XID still carry
			// all the field values.
			//
			// However, when a @transform directive adds an @id field (e.g. sId) that was absent
			// from the original mutation input, Phase-1 never registered this node and
			// variableObjMap has no entry for it.  In that case we must NOT replace obj with nil
			// — the current obj is already the correct, fully-populated definition.  Register it
			// in variableObjMap so that any later occurrences of the same XID resolve correctly.
			//
			// A second edge-case arises when another @transform on a sibling field emits a
			// reference-only object {sId: "..."} for a node whose full definition will appear
			// in a later field (alphabetical iteration means the reference arrives first).
			// Such an object contains ONLY @id fields and no other data — it is intentionally
			// a cross-reference, not a new-node definition.  We must NOT call EnsureNonNulls
			// (the required non-@id fields are absent by design) and must NOT register in
			// idExistence (that would suppress the actual node creation when the full
			// definition is processed next).  Instead we emit a blank-node forward reference
			// using the same variable name that varGen will produce for the full definition.
			// isRefOnly is true when every key in obj (excluding the inverse field,
			// Dgraph-internal DQL fields, and any caller-supplied skipFields) is an
			// @id (XID) field. Such objects are pure cross-references to a node
			// that is either already in Dgraph or will be created later in this mutation.
			// refOnlyOverride (from a @default(add:{refOnly:true/false}) annotation)
			// takes precedence over the computed value.
			var isRefOnly bool
			if refOnlyOverride != nil {
				isRefOnly = *refOnlyOverride
			} else {
				isRefOnly = computeIsRefOnly(obj, xids, exclude, nil)
			}

			resolvedObj := xidMetadata.variableObjMap[xidVariables[0]]

			if resolvedObj != nil && !isRefOnly {
				// Current obj has non-XID data (full definition). Use the cached obj
				// only if it is itself a full (non-ref-only) definition.
				//
				// A ref-only obj can end up in variableObjMap when it passes EnsureNonNulls
				// because all required non-XID fields carry @default(add:...). If the cached
				// obj is that ref-only stub, the CURRENT obj is the richer full definition
				// and must not be replaced.
				if !computeIsRefOnly(resolvedObj, xids, exclude, nil) {
					obj = resolvedObj
				}
			} else if isRefOnly {
				// Exception (a): raw Dgraph uid from server-side query.
				if rawUID, ok := obj["uid"].(string); ok && rawUID != "" && !strings.HasPrefix(rawUID, "_:") {
					idExistence[variable] = rawUID
					return asIDReference(ctx, rawUID, srcField, srcUID, varGen,
						mutationType == UpdateWithRemove), upsertVar, nil
				}

				// Exception (b): check whether resolvedObj is a full (non-XID-only) definition.
				// If the variableObjMap already holds a full definition for this XID, the current
				// ref-only occurrence is a forward reference to that full definition — just emit a
				// bare forward ref (no tracking needed; the full definition handles creation).
				resolvedIsRefOnly := resolvedObj == nil ||
					computeIsRefOnly(resolvedObj, xids, exclude, nil)

				if !resolvedIsRefOnly {
					// Exception (b): full definition already in variableObjMap — no tracking
					// needed; the full definition's fragment handles node creation.
					canonicalVar := xidVariables[0]
					refUID := fmt.Sprintf("_:%s", canonicalVar)
					for _, xidVar := range xidVariables {
						xidMetadata.forwardRefs[xidVar] = refUID
					}
					refObj := map[string]interface{}{"uid": refUID}
					if srcField != nil {
						addInverseLink(refObj, srcField, srcUID)
					}
					return newFragment(refObj), upsertVar, nil
				}

				// Case (a1): resolvedObj is a fuller XID-only definition (more @id fields)
				// than the current obj. Use it so the full set of @id fields is considered.
				if resolvedObj != nil && len(resolvedObj) > len(obj) {
					obj = resolvedObj
				}

				// --- EnsureNonNulls-based inline-vs-defer decision ---
				//
				// Try EnsureNonNulls on the current obj immediately:
				//   PASS → all required data is present → create the node inline (Case a3).
				//          EXCEPTION: when refOnlyOverride is explicitly true (user-declared via
				//          @default(add:{refOnly:true})), we must NOT create the node even if
				//          EnsureNonNulls passes — the caller said "reference only, never create".
				//          In that case, return an error so the mutation fails cleanly instead of
				//          silently instantiating a node the caller never intended to create.
				//   FAIL → required data is absent (e.g. required non-@id field missing, or
				//           required @id field present but nil) → this obj may be a forward
				//           reference to a fuller definition that appears LATER in the payload.
				//           Defer EnsureNonNulls to post-processing (resolvePendingForwardRefs).
				//
				// IMPORTANT: we do NOT set idExistence here so that the fuller definition
				// (when it comes) uses the SAME xid variable and thus the SAME blank-node uid,
				// ensuring both forward refs and the inline creation merge in DGraph.
				// refOnlyMissHandler is called when refOnlyOverride=true and the node is not
				// in idExistence. Instead of returning an error immediately (which would fail
				// when the creating path hasn't run yet), emit a pending forward ref and let
				// resolvePendingForwardRefs decide after the full batch is scanned:
				//
				//   - Creating path ran FIRST (exception b/c already handled above) → those
				//     branches return early before this handler is reached.
				//   - refOnly path ran FIRST → emit pending ref; when the creating path runs
				//     later it registers in variableObjMap → resolvePendingForwardRefs skips
				//     the entry → blank-node refs merge in Dgraph. ✓
				//   - No creating path at all (node truly absent) → variableObjMap stays empty
				//     → resolvePendingForwardRefs fires the refOnlyErr. ✓
				refOnlyMissHandler := func() (*mutationFragment, string, []error) {
					xidStr := ""
					for _, xid := range xids {
						if v, ok := obj[xid.Name()]; ok {
							xidStr, _ = extractVal(v, xid.Name(), xid.Type().Name())
							break
						}
					}
					refOnlyErr := x.GqlErrorf(
						"%s with %q does not exist — the referenced node must already exist or be created in the same mutation",
						typ.Name(), xidStr)

					canonicalVar := xidVariables[0]
					refUID := fmt.Sprintf("_:%s", canonicalVar)
					for _, xidVar := range xidVariables {
						xidMetadata.forwardRefs[xidVar] = refUID
					}
					refObj := map[string]interface{}{"uid": refUID}
					if srcField != nil {
						addInverseLink(refObj, srcField, srcUID)
					}
					if existing, ok := xidMetadata.pendingForwardRefs[canonicalVar]; ok {
						existing.refObjs = append(existing.refObjs, refObj)
						if len(obj) > len(existing.obj) {
							existing.obj = obj
						}
						// Preserve the refOnlyErr even if this is a duplicate occurrence.
						if existing.refOnlyErr == nil {
							existing.refOnlyErr = refOnlyErr
						}
					} else {
						xidMetadata.pendingForwardRefs[canonicalVar] = &pendingForwardRef{
							refUID:     refUID,
							refObjs:    []map[string]interface{}{refObj},
							obj:        obj,
							typ:        typ,
							exclude:    exclude,
							xids:       xids,
							refOnlyErr: refOnlyErr,
						}
					}
					return newFragment(refObj), upsertVar, nil
				}

				if err := typ.EnsureNonNulls(obj, exclude); err == nil {
					// User-declared refOnly: true — never create even when EnsureNonNulls passes.
					if refOnlyOverride != nil && *refOnlyOverride {
						return refOnlyMissHandler()
					}
					// All required fields satisfied — create the node inline (Case a3 original).
					// Register in variableObjMap so that:
					//   a) post-processing skips any pending forward ref for this XID, and
					//   b) subsequent occurrences of this XID find the cached obj and take
					//      the asIDReference path (via the idExistence assignment below).
					xidMetadata.variableObjMap[xidVariables[0]] = obj
					// Fall through to EnsureNonNulls and node creation below.
				} else {
					// Required data absent.
					//
					// User-declared refOnly: true — deferring would only delay the failure (or
					// silently create the node when a fuller definition arrives from a @default
					// that should NOT be creating this node). Resolve immediately.
					if refOnlyOverride != nil && *refOnlyOverride {
						return refOnlyMissHandler()
					}
					// Required data absent — defer. Emit a blank-node forward reference and
					// track in pendingForwardRefs. resolvePendingForwardRefs will:
					//   • Skip the entry if a full definition came later (variableObjMap set).
					//   • Return the EnsureNonNulls error if no full definition ever arrived.
					canonicalVar := xidVariables[0]
					refUID := fmt.Sprintf("_:%s", canonicalVar)
					// Register in forwardRefs for ALL xidVariables so:
					//   1. The @defaults uid-alignment loop can detect this forward ref.
					//   2. The new uid-alignment loop (after myUID is set) can patch
					//      blankNodeResolutions when a later inline creation uses the same XID.
					for _, xidVar := range xidVariables {
						xidMetadata.forwardRefs[xidVar] = refUID
					}
					// DO NOT set idExistence — the fuller definition must be able to use
					// the same xid variable (e.g. "User_2") and thus the same blank-node uid
					// ("_:User_2") so both refs and the creation merge in DGraph automatically.
					refObj := map[string]interface{}{"uid": refUID}
					if srcField != nil {
						addInverseLink(refObj, srcField, srcUID)
					}
					// Accumulate in pendingForwardRefs. Multiple occurrences of the same
					// ref-only XID each produce a separate refObj embedded in a different
					// parent fragment — collect all so post-processing can patch them all.
					if existing, ok := xidMetadata.pendingForwardRefs[canonicalVar]; ok {
						existing.refObjs = append(existing.refObjs, refObj)
						if len(obj) > len(existing.obj) {
							existing.obj = obj
						}
					} else {
						xidMetadata.pendingForwardRefs[canonicalVar] = &pendingForwardRef{
							refUID:  refUID,
							refObjs: []map[string]interface{}{refObj},
							obj:     obj,
							typ:     typ,
							exclude: exclude,
							xids:    xids,
						}
					}
					return newFragment(refObj), upsertVar, nil
				}
			} else {
				// Case (b): current obj is NOT ref-only — register as the canonical full
				// definition and fall through to EnsureNonNulls + node creation.
				// Any pending forward ref for this XID is now resolved: the full definition
				// will be created with the same blank-node uid (because the xid variable
				// "canonicalVar" is the same, and we didn't set idExistence in the tracking
				// path). DGraph merges all blank-node refs with the same uid automatically.
				xidMetadata.variableObjMap[xidVariables[0]] = obj
				delete(xidMetadata.pendingForwardRefs, xidVariables[0])
			}

			if err := typ.EnsureNonNulls(obj, exclude); (err != nil) &&
				!(mutationType == UpdateWithSet) {
				// Skip EnsureNonNulls for update mutations at any level:
				//   1. Forward-ref with full node in the same transaction — the
				//      isRefOnly early-return above already handles this case before
				//      we reach this point, so it's a no-op here.
				//   2. Previously-created node not in the same transaction — the
				//      existence query should have populated idExistence and returned
				//      via asIDReference above; if it didn't (e.g. auth filtered it
				//      out), the XID/blank-node path is still safe: Dgraph will match
				//      or upsert the node via the XID predicate.
				// We keep the check for Add mutations: a new node must satisfy all
				// non-null constraints at write time.
				retErrors = append(retErrors, err)
				return nil, upsertVar, retErrors
			}

			// Set existenceQueryResult to _:variable. This is to make referencing to
			// this node later easier.
			// Set idExistence for all variables which are referencing this node to
			// the blank node _:variable.
			// Example: if We have multiple xids inside a type say person, then
			// we create a single blank node e.g. _:person1
			// and also two different query variables for xids say person1,person2 and assign
			// _:person1 to both of them in idExistence map
			// i.e. idExistence[person1]= _:person1
			// idExistence[person2]= _:person1
			for _, xidVariable := range xidVariables {
				idExistence[xidVariable] = fmt.Sprintf("_:%s", variable)
			}
			// Expose to the @defaults loop which runs after this block closes.
			registeredXidVariables = xidVariables
		}

		if upsertVar == "" {
			for _, xid := range xids {
				xidType := xid.Type().String()
				if xidVal, ok := obj[xid.Name()]; ok && xidVal != nil {
					// This is handled in the for loop above
					continue
				} else if (mutationType == Add || mutationType == AddWithUpsert || !atTopLevel) &&
					(xidType == "String!" || xidType == "Int!" || xidType == "Int64!") {
					// When we reach this stage we are absolutely sure that this is not a reference and is
					// a new node and one of the XIDs is missing.
					// There are two possibilities here:
					// 1. This is an Add Mutation or we are at some deeper level inside Update Mutation:
					//    In this case this is an error as XID field if referenced anywhere inside Add Mutation
					//    or at deeper levels in Update Mutation has to be present. If multiple xids are not present
					//    then we return error for only one.
					// 2. This is an Update Mutation and we are at top level:
					//    In this case this is not an error as the UID at top level of Update Mutation is
					//    referenced as uid(x) in mutations. We don't throw an error in this case and continue
					//    with the function.

					err := errors.Errorf("field %s cannot be empty", xid.Name())
					retErrors = append(retErrors, err)
					return nil, upsertVar, retErrors
				}
			}
		}
	}

	action := defaultDirectiveUpdateAct

	// This is not an XID reference. This is also not a UID reference.
	// This is definitely a new node.
	// Create new node
	if variable == "" && mutationType == UpdateWithSet && atTopLevel {
		// using the update filter mutation variable
		variable = UpdateMutationFilterVar
	} else if variable == "" {
		// This will happen in case when this is a new node and does not contain XID.
		variable = varGen.Next(typ, "", "", false)
	}

	// myUID is used for referencing this node. It is set to _:variable
	myUID := fmt.Sprintf("_:%s", variable)

	// After myUID is determined, check all registered XID variables for previously
	// emitted forward references and align them to myUID via blankNodeResolutions.
	// This handles the multi-@id case where the tracking path emitted a forward ref
	// with uid "_:xidVariables[0]" but the inline creation's last @id variable produces
	// a different uid "_:variable" (e.g. Tag_2 vs Tag_3 for key vs value).
	// patchBlankNodes will then replace the forward-ref uid with myUID in all fragments.
	for _, xidVar := range registeredXidVariables {
		if fwdUID, hasFwd := xidMetadata.forwardRefs[xidVar]; hasFwd && fwdUID != myUID {
			xidMetadata.resolveExactFwdRef(fwdUID, myUID)
		}
	}

	// Assign dgraph.types attribute.
	dgraphTypes := []string{typ.DgraphName()}
	dgraphTypes = append(dgraphTypes, typ.Interfaces()...)

	// Create newObj map. This map will be returned as part of mutationFragment.
	newObj := make(map[string]interface{}, len(obj))

	if (mutationType != Add && mutationType != AddWithUpsert && atTopLevel) || upsertVar != "" {
		// Two Cases
		// Case 1:
		// It's an update and we are at top level. So, the UID of node(s) for which
		// we are rewriting is/are referenced using "uid(x)" as part of mutations.
		// We don't need to create a new blank node in this case.
		// srcUID is equal to uid(x) in this case.
		// Case 2:
		// This is an upsert with Add Mutation and upsertVar is non-empty (which means
		// the XID at top level exists and this is an upsert).
		// We continue updating in this case and no new node is created. srcUID will be
		// equal to uid(variable) in this case. Eg. uid(State1)
		newObj["uid"] = srcUID
		myUID = srcUID
	} else if mutationType == UpdateWithRemove {
		// It's a remove. As remove can only be part of Update Mutation. It can
		// be inferred that this is an Update Mutation.
		// In case of remove of Update, deeper level nodes have to be referenced by ID
		// or XID. If we have reached this stage, we can be sure that no such reference
		// to ID or XID exists. In that case, we throw an error.
		err := errors.Errorf("id is not provided")
		retErrors = append(retErrors, err)
		return nil, upsertVar, retErrors
	} else {
		// We are in Add Mutation or at a deeper level in Update Mutation set.
		// If we have reached this stage, we can be sure that we need to create a new
		// node as part of the mutation. The new node is referenced as a blank node like
		// "_:Project2" . myUID will store the variable generated to reference this node.
		newObj["dgraph.type"] = dgraphTypes
		newObj["uid"] = myUID
		action = defaultDirectiveAddAct
	}

	// set action to remove
	if mutationType == UpdateWithRemove {
		action = defaultDirectiveRemoveAct
	}

	// gather additional contex data
	authCtx := schema.AuthCtx{}
	authCtx.AuthVariables = authVariables
	authCtx.AccessJWT, _ = x.ExtractJwt(ctx)
	if typ.IDField() != nil {
		authCtx.AuthHeaderKey = typ.IDField().GetAuthMeta().GetHeader()
		authCtx.AuthHeaderValue = authorization.GetJwtToken(ctx)
	}
	if xidMetadata != nil {
		authCtx.IsDryRun = xidMetadata.isDryRun
	}

	// Snapshot the raw user-provided input before any @default values are merged
	// in. This is exposed as `input` in expression contexts so that @validate
	// and @default expressions can distinguish client-supplied values from
	// server-computed defaults (e.g. `input?.search == nil` is true when the
	// client did not explicitly set the search embedding).
	rawInputSnapshot := make(map[string]interface{}, len(obj))
	for k, v := range obj {
		rawInputSnapshot[k] = v
	}
	authCtx.RawInput = rawInputSnapshot

	// Now we know whether this is a new node or not, we can set @default(add/update) fields
	// We don't want to set default value or validation during an update remove mutation.
	if mutationType != UpdateWithRemove {
		for _, field := range typ.FieldsInDefaultValueEvaluationOrder(action) {
			if obj[field.Name()] != nil {
				continue
			}

			oldValue := xidMetadata.variableOldValueMap[variable] // retrieve the old value
			value, refOnly, err := field.GetDefaultValue(action, typ.Name(), obj, authCtx, oldValue, objDel)
			if err != nil {
				retErrors = append(retErrors, errors.Errorf("Type %s; %s", typ.Name(), err.Error()))
				continue
			}

			if value != nil {
				// When the @default action arg declares refOnly: true/false, inject a
				// __refOnly sentinel into any map sub-object so that the recursive
				// rewriteObject call picks it up and overrides the isRefOnly computation.
				if refOnly != nil {
					switch v := value.(type) {
					case map[string]interface{}:
						v["__refOnly"] = *refOnly
					case []interface{}:
						for _, elem := range v {
							if m, ok := elem.(map[string]interface{}); ok {
								m["__refOnly"] = *refOnly
							}
						}
					}
				}
				obj[field.Name()] = value
				shouldReRun := false

				// update idExistence for default node
				var fieldQueries []*dql.GraphQuery
				var fieldTypes []string
				// A @default can build a reference from what the caller sent, so the record
				// it names is held to its type's @referenceScope like one the caller wrote.
				var scopeQueries []*dql.GraphQuery
				var scopeChecks map[string]*refScopeCheck
				xidMetadata.dropReferenceScopeQueries()
				// defaultXidVar is set when the defaulted field is an @id (XID) field.
				// It is read after the existence-query execution block below.
				var defaultXidVar string
				if val, ok := value.([]interface{}); ok {
					for _, i := range val {
						obj, ok := i.(map[string]interface{})
						if !ok {
							// Scalar element (e.g. float64, string) — no existence queries needed.
							continue
						}
						queries, typs, errs := existenceQueries(ctx, typ.Field(field.Name()).Type(), field, varGen, obj, xidMetadata)
						if len(errs) > 0 {
							// for _, err := range errs {
							// 	retErrors = append(retErrors, errors.Wrapf(err, "failed to rewrite mutation payload for default value"))
							// }
						}
						fieldQueries = append(fieldQueries, queries...)
						fieldTypes = append(fieldTypes, typs...)
					}
				} else if val, ok := value.(map[string]interface{}); ok {
					queries, typs, errs := existenceQueries(ctx, typ.Field(field.Name()).Type(), field, varGen, val, xidMetadata)
					if len(errs) > 0 {
						// for _, err := range errs {
						// 	retErrors = append(retErrors, errors.Wrapf(err, "failed to rewrite mutation payload for default value"))
						// }
					}
					fieldQueries = append(fieldQueries, queries...)
					fieldTypes = append(fieldTypes, typs...)

				} else {
					// Scalar @default on an @id (XID) field.
					// Pass a xid-only projection of obj so that existenceQueries does NOT
					// update variableObjMap with the full mutation obj.  Without this,
					// a later isRefOnly lookup for {sId:"..."} would load the full obj
					// (with createdAt, firstName, etc.) and trigger validate failures.
					for _, xid := range typ.XIDFields() {
						if xid.Name() == field.Name() {
							xidOnlyObj := map[string]interface{}{field.Name(): obj[field.Name()]}
							queries, typs, errs := existenceQueries(ctx, typ, field, varGen, xidOnlyObj, xidMetadata)
							if len(errs) > 0 {
								// for _, err := range errs {
								// 	retErrors = append(retErrors, errors.Wrapf(err, "failed to rewrite mutation payload for default value"))
								// }
							}
							fieldQueries = append(fieldQueries, queries...)
							fieldTypes = append(fieldTypes, typs...)
							// Compute the xidVariable for post-execution handling.
							xidVal, xerr := extractVal(obj[field.Name()], field.Name(), field.Type().Name())
							if xerr == nil && xidVal != "" {
								defaultXidVar = varGen.Next(typ, field.Name(), xidVal, false)
							}
							break
						}
					}
				}

				switch value.(type) {
				case []interface{}, map[string]interface{}:
					scopeQueries, scopeChecks = xidMetadata.takeReferenceScopeChecks()
				default:
					// The record's own @id value: not a reference.
					xidMetadata.dropReferenceScopeQueries()
				}

				// Execute existence queries
				// todo: consider moving the execution of the existence queries to outside this loop.
				if len(fieldQueries) > 0 {
					// Execute queries and parse its result into a map
					{
						// Executing and processing existence queries. A record of a
						// control type is looked for in the root namespace (SPIKE, see
						// partition_planes.go), as one the caller named is.
						queryResultMap, err := lookUpByPlane(ctx, typ, fieldQueries, fieldTypes, scopeQueries)
						if err != nil {
							retErrors = append(retErrors, err)
							continue
						}

						hiddenRefs, err := outOfScope(scopeChecks, queryResultMap, authVariables)
						if err != nil {
							retErrors = append(retErrors, err)
							continue
						}

						x.AssertTrue(len(fieldTypes) == len(fieldQueries))
						// qNameToType map contains the mapping from the query name to type/interface the query response
						// has to be filtered upon.
						qNameToType := make(map[string]string)
						for i, typ := range fieldTypes {
							qNameToType[fieldQueries[i].Attr] = typ
						}
						// The above response is parsed into map[string]string as follows:
						// {
						// 		"Project_1" : "0x123",
						// 		"Column_2" : "0x234"
						// }
						// As only Add and Update mutations generate queries using RewriteQueries,
						// qNameToUID map will be non-empty only in case of Add or Update Mutation.
						for key, result := range queryResultMap {
							if _, isScope := scopeChecks[key]; isScope || hiddenRefs[key] {
								// A scope block, or a record the caller cannot name: as if not there.
								continue
							}
							var matchedResults []idExistenceRes
							typ := qNameToType[key]
							for _, res := range result {
								if x.HasString(res.Types, typ) {
									matchedResults = append(matchedResults, res)
								}
							}

							if len(matchedResults) > 1 {
								var uids []string
								for _, res := range matchedResults {
									uids = append(uids, res.Uid)
								}
								// Found multiple UIDs for query. This should ideally not happen.
								// This indicates that there are multiple nodes with same XIDs / UIDs. Throw an error.
								err = errors.New(fmt.Sprintf("Found multiple nodes with UIDs: [%s]",
									strings.Join(uids, ", ")))
								retErrors = append(retErrors, err)
								continue
							}

							if len(matchedResults) == 1 {
								res := matchedResults[0]
								idExistence[key] = res.Uid
								xidMetadata.SetOldValue(key, res.OldValues)
							}
						}
					}
				}

				// Post-execution: handle @default on an @id field for a new-node creation.
				// defaultXidVar is non-empty only when the field that just got its default
				// value set is an @id (XID) field (see the else-branch above).
				if defaultXidVar != "" {
					if existingUID, found := idExistence[defaultXidVar]; found {
						// Case A: XID already exists in Dgraph (e.g. the user was already created
						// in a previous mutation).  Re-run rewriteObject so the XID loop picks
						// up this XID in the existence map and returns asIDReference.
						if !strings.HasPrefix(existingUID, "_:") {
							shouldReRun = true
						} else if existingUID != myUID {
							// Case A': idExistence has a blank-node for this XID (a forward ref
							// emitted earlier in this mutation by another field).  Align this
							// node's UID so both edges resolve to the same blank node.
							for _, xidVar := range registeredXidVariables {
								idExistence[xidVar] = existingUID
							}
							myUID = existingUID
							newObj["uid"] = existingUID
						}
					} else {
						// Case B: XID is brand-new (not in Dgraph, not yet seen in this mutation).
						if fwdUID, hasFwd := xidMetadata.forwardRefs[defaultXidVar]; hasFwd {
							// Case B1: A forward-ref was already emitted for this XID (e.g.
							// Workspace.createdBy was processed before Workspace.ownedBy).
							// Align this node's blank-node UID to the forward ref so the DQL
							// mutation has exactly one Dgraph node for both edges.
							for _, xidVar := range registeredXidVariables {
								idExistence[xidVar] = fwdUID
							}
							idExistence[defaultXidVar] = fwdUID
							xidMetadata.variableObjMap[defaultXidVar] = obj
							myUID = fwdUID
							newObj["uid"] = fwdUID
						} else {
							// Case B2: No forward-ref exists yet.  Register this node's UID so
							// any subsequent reference to the same XID (createdBy, Plugin.createdBy
							// etc.) resolves via asIDReference instead of emitting a new forward ref.
							idExistence[defaultXidVar] = myUID
							xidMetadata.variableObjMap[defaultXidVar] = obj
						}
					}
					// Reset so we don't re-apply this logic for other fields in the same loop.
					defaultXidVar = ""
				}

				if shouldReRun {
					// Clear blank-node registrations made by this run's XID loop so the
					// re-run starts fresh and takes the correct asIDReference path.
					//
					// Pass a snapshot that contains only user-provided values plus any
					// @id (XID) fields computed by the @default loop.  We must exclude
					// non-@id defaults (e.g. disabled=false) because they make
					// isRefOnly=false in the re-run, which causes EnsureNonNulls to fire
					// on an incomplete object and fail.
					//
					// We include XID-valued defaults so the re-run's XID loop can look up
					// the computed values in idExistence and take the asIDReference path.
					xidSet := make(map[string]bool, len(xids))
					for _, xf := range xids {
						xidSet[xf.Name()] = true
					}
					rerunObj := make(map[string]interface{}, len(rawInputSnapshot))
					// Copy original user-supplied fields.
					for k, v := range rawInputSnapshot {
						rerunObj[k] = v
					}
					// Promote @id-computed defaults so the XID lookup succeeds in the re-run.
					for k, v := range obj {
						if xidSet[k] {
							rerunObj[k] = v
						}
					}
					for _, xidVar := range registeredXidVariables {
						delete(idExistence, xidVar)
					}
					return rewriteObject(ctx, typ, srcField, srcUID, varGen, rerunObj, xidMetadata, idExistence,
						mutationType, authVariables, objDel)
				}
			}
		}
	}

	// Execute input transformation with @transform directive.
	// At this point, default values have been populated in obj.
	// @transform runs after @default and before @validate, allowing normalization
	// (e.g. lowercasing, trimming) of both user-provided and defaulted values.
	// Fields are processed in evaluationOrder so that transforms that depend on the
	// already-transformed value of another field see the correct value.
	// Resolution order within @transform: operation-specific expr > top-level expr.
	if mutationType != UpdateWithRemove {
		for _, field := range typ.FieldsInTransformEvaluationOrder(action) {
			oldValue := xidMetadata.variableOldValueMap[variable]
			newVal, err := field.TransformValue(action, typ.Name(), obj, authCtx, oldValue, objDel)
			if err != nil {
				retErrors = append(retErrors, errors.Errorf("Type %s; %s", typ.Name(), err.Error()))
				continue
			}
			if newVal != nil {
				obj[field.Name()] = newVal
			}
		}
	}

	// Execute input validation with @validate directive.
	// At this point, default values for the object type has also been populated in obj.
	// We can now validate the values before mutation.

	oldValue := xidMetadata.variableOldValueMap[variable] // retrieve the old value
	ruleAction := action
	// An update is asked about the records it names merged into one. A trash{X} or a
	// restore{X} is asked about each: its rules say which records may go to the Trash
	// (an ad that is live may not), and merged, one record that may would carry the rest.
	merged := []map[string]interface{}{oldValue}
	each := merged
	// passes are the rules the object is held to, and the records each is asked about.
	type pass struct {
		action  string
		befores []map[string]interface{}
	}
	passes := []pass{{action, merged}}
	if atTopLevel && action == defaultDirectiveUpdateAct && xidMetadata.flagVerb != "" {
		if len(xidMetadata.softVerbRows) > 0 {
			each = xidMetadata.softVerbRows
		}
		if xidMetadata.softVerb != "" {
			// a generated verb: its own rules, of each record, and no other
			ruleAction = xidMetadata.softVerb
			passes = []pass{{ruleAction, each}}
		} else {
			// an update that writes the flag: the rules for an update, and the verb's
			passes = append(passes, pass{xidMetadata.flagVerb, each})
		}
	}
	// what refuses many records is told once, and no more than a few refusals are listed
	told := map[string]bool{}
	refuse := func(err error) {
		if msg := err.Error(); !told[msg] && len(told) < 10 {
			told[msg] = true
			retErrors = append(retErrors, errors.Errorf("Type %s; %s", typ.Name(), msg))
		}
	}
	// @length: what is written may be no longer than the field's limit, whoever sends it
	// (values @default and @transform filled in included). Removing a value is not writing one.
	if mutationType != UpdateWithRemove {
		names := make([]string, 0, len(obj))
		for name := range obj {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if fd := typ.Field(name); fd != nil {
				if why := schema.TooLong(name, fd.MaxLength(), obj[name]); why != "" {
					refuse(errors.New(why))
				}
			}
		}
	}
	for _, p := range passes {
		for _, before := range p.befores {
			for _, err := range typ.ValidateObject(p.action, obj, authCtx, before, objDel) {
				refuse(err)
			}
			for _, field := range typ.Fields() {
				for _, err := range field.ValidateValue(p.action, typ.Name(), obj, authCtx, before, objDel) {
					refuse(err)
				}
			}
		}
	}

	// Add Inverse Link if necessary
	deleteInverseObject(obj, srcField)
	addInverseLink(newObj, srcField, srcUID)

	frag := newFragment(newObj)
	// TODO(Rajas)L Check if newNodes only needs to be set in case new nodes have been added.
	frag.newNodes[variable] = typ

	updateFromChildren := func(parentFragment, childFragment *mutationFragment) {
		copyTypeMap(childFragment.newNodes, parentFragment.newNodes)
		frag.queries = append(parentFragment.queries, childFragment.queries...)
		frag.deletes = append(parentFragment.deletes, childFragment.deletes...)
		frag.check = func(lcheck, rcheck resultChecker) resultChecker {
			return func(m map[string]interface{}) error {
				return schema.AppendGQLErrs(lcheck(m), rcheck(m))
			}
		}(parentFragment.check, childFragment.check)
	}

	// Iterate on fields and call the same function recursively.
	var fields []string
	for field := range obj {
		fields = append(fields, field)
	}
	// Fields are sorted to ensure that they are traversed in specific order each time. Golang maps
	// don't store keys in sorted order.
	sort.Strings(fields)
	for _, field := range fields {
		val := obj[field]

		fieldDef := typ.Field(field)
		if fieldDef == nil {
			// The @secret directive injects a password field (e.g. "pwd") into
			// AddXxxInput but NOT into the type's field list, so typ.Field() returns nil.
			// Detect it via PasswordField() and emit the scalar using the type-level
			// DgraphPredicate() which has the correct predicate map populated.
			if pwdFld := typ.PasswordField(); pwdFld != nil && pwdFld.Name() == field {
				newObj[typ.DgraphPredicate(field)] = val
			}
			continue
		}
		fieldName := typ.DgraphPredicate(field)

		// This fixes mutation when dgraph predicate has special characters. PR #5526
		if strings.HasPrefix(fieldName, "<") && strings.HasSuffix(fieldName, ">") {
			fieldName = fieldName[1 : len(fieldName)-1]
		}

		if fieldDef.HasEmbeddingDirective() {
			if val == nil {
				// nil embedding value means "not set" — omit from the mutation payload.
				// Without this guard, json.Marshal(nil) produces the string "null"
				// which Dgraph rejects with "cannot convert null to vfloat".
				continue
			}
			// embedding is a JSON array of numbers. Rewrite it as a string, for now
			var valBytes []byte
			valBytes, _ = json.Marshal(val)
			val = string(valBytes)
		}

		if fieldDef.HasOrderedDirective() {
			slice, isSlice := val.([]interface{})
			// Note: gqlparser coerces an inline GraphQL `null` literal on a list input field
			// into []interface{}{nil}, whereas JSON variables pass untyped nil. Meanwhile, an
			// inline empty list `[]` arrives as ([]interface{})(nil) (len 0).
			isNull := val == nil || (isSlice && len(slice) == 1 && slice[0] == nil)
			if mutationType == UpdateWithRemove {
				if !isNull {
					retErrors = append(retErrors, x.GqlErrorf(
						"cannot remove specific elements from @ordered field %s.%s; "+
							"use remove: {%s: null} to clear or set: {%s: [...]} to replace",
						typ.Name(), field, field, field))
					continue
				}
				newObj[fieldName] = nil
				continue
			}
			if isNull {
				continue
			}
			if isSlice {
				hasNullElem := false
				for _, elem := range slice {
					if elem == nil {
						retErrors = append(retErrors, x.GqlErrorf(
							"cannot store null element in @ordered field %s.%s",
							typ.Name(), field))
						hasNullElem = true
						break
					}
				}
				if hasNullElem {
					continue
				}
			}
		}
		// TODO: Write a function for aggregating data of fragment from child nodes.
		switch val := val.(type) {
		case map[string]interface{}:

			if fieldDef.Type().IsUnion() {
				fieldMutationFragment, _, err := rewriteUnionField(
					ctx,
					fieldDef,
					myUID,
					varGen,
					val,
					xidMetadata,
					idExistence,
					mutationType,
					authVariables)
				if fieldMutationFragment != nil {
					newObj[fieldName] = fieldMutationFragment.fragment
					updateFromChildren(frag, fieldMutationFragment)
				}
				retErrors = append(retErrors, err...)
			} else if fieldDef.Type().IsGeo() {
				newObj[fieldName] =
					map[string]interface{}{
						"type":        fieldDef.Type().Name(),
						"coordinates": rewriteGeoObject(val, fieldDef.Type()),
					}
			} else {
				fieldMutationFragment, _, err := rewriteObject(
					ctx,
					fieldDef.Type(),
					fieldDef,
					myUID,
					varGen,
					val,
					xidMetadata,
					idExistence,
					mutationType,
					authVariables,
					nil)
				if fieldMutationFragment != nil {
					newObj[fieldName] = fieldMutationFragment.fragment
					updateFromChildren(frag, fieldMutationFragment)
				}
				retErrors = append(retErrors, err...)
			}
		case []interface{}:
			mutationFragments := make([]interface{}, 0)
			var fieldMutationFragment *mutationFragment
			var err []error
			for _, object := range val {
				switch object := object.(type) {
				case map[string]interface{}:
					if fieldDef.Type().IsUnion() {
						fieldMutationFragment, _, err = rewriteUnionField(
							ctx,
							fieldDef,
							myUID,
							varGen,
							object,
							xidMetadata,
							idExistence,
							mutationType,
							authVariables)
					} else if fieldDef.Type().IsGeo() {
						fieldMutationFragment = newFragment(
							map[string]interface{}{
								"type":        fieldDef.Type().Name(),
								"coordinates": rewriteGeoObject(object, fieldDef.Type()),
							},
						)
					} else {
						fieldMutationFragment, _, err = rewriteObject(
							ctx,
							fieldDef.Type(),
							fieldDef,
							myUID,
							varGen,
							object,
							xidMetadata,
							idExistence,
							mutationType,
							authVariables,
							nil)
					}
					if fieldMutationFragment != nil {
						mutationFragments = append(mutationFragments, fieldMutationFragment.fragment)
						updateFromChildren(frag, fieldMutationFragment)
					}
					retErrors = append(retErrors, err...)
				default:
					// This is a scalar list.
					mutationFragments = append(mutationFragments, object)
				}

			}
			if newObj[fieldName] != nil {
				newObj[fieldName] = append(newObj[fieldName].([]interface{}), mutationFragments...)
			} else {
				newObj[fieldName] = mutationFragments
			}
		default:
			// This field is either a scalar value or a null.
			newObj[fieldName] = val
		}
	}

	return frag, upsertVar, retErrors
}

func xidErrorForInterfaceType(typ schema.Type, xidString string, xid schema.FieldDefinition,
	interfaceName string) error {

	// TODO(GRAPHQL): currently we are checking typ of the mutated field for auth rules,
	//  But we need to check auth rule on implementing type for which we found existing node
	//  with same @id.
	if queryAuthSelector(typ) == nil {
		return x.GqlErrorf("id %s already exists for field %s in some other"+
			" implementing type of interface %s", xidString, xid.Name(), interfaceName)
	}
	// This error will only be reported in debug mode.
	return x.GqlErrorf("GraphQL debug: id %s already exists for field %s in some other"+
		" implementing type of interface %s", xidString, xid.Name(), interfaceName)
}

// existenceQueries takes a GraphQL JSON object as obj and creates queries to find
// out if referenced nodes by XID and UID exist or not.
// This is done in recursive fashion using a dfs.
// This function is called from RewriteQueries function on AddRewriter and UpdateRewriter
// objects.
// Look at description of RewriteQueries for an example of generated existence queries.
func existenceQueries(
	ctx context.Context,
	typ schema.Type,
	srcField schema.FieldDefinition,
	varGen *VariableGenerator,
	obj map[string]interface{},
	xidMetadata *xidMetadata) ([]*dql.GraphQuery, []string, []error) {

	atTopLevel := srcField == nil
	var ret []*dql.GraphQuery
	var retTypes []string
	var retErrors []error

	// Inverse Object field is deleted. This is to ensure that we don't refer any conflicting
	// inverse node as inverse of a field.
	// Example: For the given mutation,
	// addAuthor (input: [{name: ..., posts: [ {author: { id: "some id"}} ]} ] ),
	// the part, author: { id: "some id"} is removed. This ensures that the author
	// for the post is not set to something different but is set to the real author.
	deleteInverseObject(obj, srcField)

	id := typ.IDField()
	if id != nil {
		// Check if the ID field is referenced in the mutation
		if idVal, ok := obj[id.Name()]; ok {
			if idVal != nil {
				// No need to add query if the UID is already been seen.
				if xidMetadata.seenUIDs[idVal.(string)] {
					return ret, retTypes, retErrors
				}
				// Mark this UID as seen.
				xidMetadata.seenUIDs[idVal.(string)] = true
				variable := varGen.Next(typ, id.Name(), idVal.(string), false)

				query, err := checkUIDExistsQuery(idVal, variable, typ)
				if err != nil {
					retErrors = append(retErrors, err)
				} else if !atTopLevel {
					xidMetadata.noteReferenceScope(query, typ, false)
				}
				ret = append(ret, query)
				retTypes = append(retTypes, srcField.Type().DgraphName())
				return ret, retTypes, retErrors
				// Add check UID query and return it.
				// There is no need to move forward. If reference ID field is given,
				// it has to exist.
			}
			// As the type has not been referenced by ID field, remove it so that it does
			// not interfere with further processing.
			delete(obj, id.Name())
		}
	}

	xids := typ.XIDFields()
	var xidString string
	var err error
	if len(xids) != 0 {
		for _, xid := range xids {
			if xidVal, ok := obj[xid.Name()]; ok && xidVal != nil {
				xidString, err = extractVal(xidVal, xid.Name(), xid.Type().Name())
				if err != nil {
					return nil, nil, append(retErrors, err)
				}
				variable := varGen.Next(typ, xid.Name(), xidString, false)
				// There are two cases:
				// Case 1: We are at top level:
				// 	       We return an error if the same node is referenced twice at top level.
				// Case 2: We are not at top level:
				//         We don't return an error if one of the occurrences of XID is a reference
				//         and other is definition.
				//         We return an error if both occurrences contain values other than XID and are
				//         not equal.
				if xidMetadata.variableObjMap[variable] != nil {
					// if we already encountered an object with same xid earlier, and this object is
					// considered a duplicate of the existing object, then return error.

					if xidMetadata.isDuplicateXid(atTopLevel, variable, obj, srcField) {
						// TODO(Jatin): Add this error for inherited @id field with interface arg.
						//  Currently we don't return this error for the nested case when
						//  at both root and nested level we have same value of @id fields
						//  which have interface arg set and are inherited from same interface
						//  but are in different implementing type, we currently treat that as reference.
						err := errors.Errorf("duplicate XID found: %s", xidString)
						retErrors = append(retErrors, err)
						return nil, nil, retErrors
					}
					// In the other case it is not duplicate, we update variableObjMap in case the new
					// occurrence of XID is its description and the old occurrence was a reference.
					// Example:
					// obj = { "id": "1", "name": "name1"}
					// xidMetadata.variableObjMap[variable] = { "id": "1" }
					// In this case, as obj is the correct definition of the object, we update variableObjMap
					oldObj := xidMetadata.variableObjMap[variable]
					// TODO(Jatin): This condition also needs to change in accordance with multiple xids.
					//  Also consider the case when @id fields can be nullable.
					if len(oldObj) == 1 && len(obj) > 1 {
						// Continue execution to perform dfs in this case. There may be more nodes
						// in the subtree of this node.
						xidMetadata.variableObjMap[variable] = obj
					} else {
						// This is just a node reference. No need to proceed further.
						return ret, retTypes, retErrors
					}
				} else {

					// if not encountered till now, add it to the map,
					xidMetadata.variableObjMap[variable] = obj

					// save if this node was seen at top level.
					xidMetadata.seenAtTopLevel[variable] = atTopLevel

					// Add the corresponding existence query. As this is the first time we have
					// encountered this variable, the query is added only once per variable.
					query := checkXIDExistsQuery(variable, xidString, xid.Name(), typ, nil)
					ret = append(ret, query)
					retTypes = append(retTypes, typ.DgraphName())
					if !atTopLevel {
						xidMetadata.noteReferenceScope(query, typ, true)
					}

					// Add one more existence query if given xid field is inherited from interface and has
					// interface argument set. This is added to ensure that this xid is unique across all the
					// implementation of the interface.
					interfaceTyp, varInterface := interfaceVariable(typ, varGen,
						xid.Name(), xidString)
					if interfaceTyp != nil {
						queryInterface := checkXIDExistsQuery(varInterface, xidString, xid.Name(),
							typ, interfaceTyp)
						ret = append(ret, queryInterface)
						retTypes = append(retTypes, interfaceTyp.DgraphName())
					}
					// Don't return just over here as there maybe more nodes in the children tree.
				}
			}
		}
	}

	// Iterate on fields and call the same function recursively.
	var fields []string
	for field := range obj {
		fields = append(fields, field)
	}
	// Fields are sorted to ensure that they are traversed in specific order each time. Golang maps
	// don't store keys in sorted order.
	sort.Strings(fields)
	for _, field := range fields {
		val := obj[field]

		fieldDef := typ.Field(field)
		if fieldDef == nil {
			continue
		}
		fieldName := typ.DgraphPredicate(field)

		// This fixes mutation when dgraph predicate has special characters. PR #5526
		if strings.HasPrefix(fieldName, "<") && strings.HasSuffix(fieldName, ">") {
			fieldName = fieldName[1 : len(fieldName)-1]
		}

		switch val := val.(type) {
		case map[string]interface{}:
			if fieldDef.Type().IsUnion() {
				fieldQueries, fieldTypes, err := existenceQueriesUnion(
					ctx, typ, fieldDef, varGen, val, xidMetadata, -1)
				retErrors = append(retErrors, err...)
				ret = append(ret, fieldQueries...)
				retTypes = append(retTypes, fieldTypes...)
			} else {
				fieldQueries, fieldTypes, err := existenceQueries(ctx,
					fieldDef.Type(), fieldDef, varGen, val, xidMetadata)
				retErrors = append(retErrors, err...)
				ret = append(ret, fieldQueries...)
				retTypes = append(retTypes, fieldTypes...)
			}
		case []interface{}:
			for i, object := range val {
				switch object := object.(type) {
				case map[string]interface{}:
					var fieldQueries []*dql.GraphQuery
					var fieldTypes []string
					var err []error
					if fieldDef.Type().IsUnion() {
						fieldQueries, fieldTypes, err = existenceQueriesUnion(
							ctx, typ, fieldDef, varGen, object, xidMetadata, i)
					} else {
						fieldQueries, fieldTypes, err = existenceQueries(
							ctx, fieldDef.Type(), fieldDef, varGen, object, xidMetadata)
					}
					retErrors = append(retErrors, err...)
					ret = append(ret, fieldQueries...)
					retTypes = append(retTypes, fieldTypes...)
				default:
					// This is a scalar list. So, it won't contain any XID.
					// Don't do anything.
				}

			}
		default:
			// This field is either a scalar value or a null.
			// Fields with ID directive cannot have empty values. Checking it here.
			if fieldDef.HasIDDirective() && val == "" {
				err := fmt.Errorf("encountered an empty value for @id field `%s`", fieldName)
				retErrors = append(retErrors, err)
				return nil, nil, retErrors
			}
		}
	}

	return ret, retTypes, retErrors
}

func existenceQueriesUnion(
	ctx context.Context,
	parentTyp schema.Type,
	srcField schema.FieldDefinition,
	varGen *VariableGenerator,
	obj map[string]interface{},
	xidMetadata *xidMetadata,
	listIndex int) ([]*dql.GraphQuery, []string, []error) {

	var retError []error
	if len(obj) != 1 {
		var err error
		// if this was called from rewriteList,
		// the listIndex will tell which particular item in the list has an error.
		if listIndex >= 0 {
			err = fmt.Errorf(
				"value for field `%s` in type `%s` index `%d` must have exactly one child, "+
					"found %d children", srcField.Name(), parentTyp.Name(), listIndex, len(obj))
		} else {
			err = fmt.Errorf(
				"value for field `%s` in type `%s` must have exactly one child, found %d children",
				srcField.Name(), parentTyp.Name(), len(obj))
		}
		retError = append(retError, err)
		return nil, nil, retError
	}

	var newtyp schema.Type
	for memberRef, memberRefVal := range obj {
		memberTypeName := strings.ToUpper(memberRef[:1]) + memberRef[1:len(
			memberRef)-3]
		srcField = srcField.WithMemberType(memberTypeName)
		newtyp = srcField.Type()
		obj = memberRefVal.(map[string]interface{})
	}
	return existenceQueries(ctx, newtyp, srcField, varGen, obj, xidMetadata)
}

// if this is a union field, then obj should have only one key which will be a ref
// to one of the member types. Eg:
// { "dogRef" : { ... } }
// So, just rewrite it as an object with correct underlying type.
func rewriteUnionField(
	ctx context.Context,
	srcField schema.FieldDefinition,
	srcUID string,
	varGen *VariableGenerator,
	obj map[string]interface{},
	xidMetadata *xidMetadata,
	existenceQueriesResult map[string]string,
	mutationType MutationType,
	authVariables map[string]interface{}) (*mutationFragment, string, []error) {

	var newtyp schema.Type
	for memberRef, memberRefVal := range obj {
		memberTypeName := strings.ToUpper(memberRef[:1]) + memberRef[1:len(
			memberRef)-3]
		srcField = srcField.WithMemberType(memberTypeName)
		newtyp = srcField.Type()
		obj = memberRefVal.(map[string]interface{})
	}
	return rewriteObject(ctx, newtyp, srcField, srcUID, varGen, obj, xidMetadata, existenceQueriesResult, mutationType, authVariables, nil)
}

// rewriteGeoObject rewrites the given value correctly based on the underlying Geo type.
// Currently, it supports Point, Polygon and MultiPolygon.
func rewriteGeoObject(val map[string]interface{}, typ schema.Type) []interface{} {
	switch typ.Name() {
	case schema.Point:
		return rewritePoint(val)
	case schema.Polygon:
		return rewritePolygon(val)
	case schema.MultiPolygon:
		return rewriteMultiPolygon(val)
	}
	return nil
}

// rewritePoint constructs coordinates for Point type.
// For Point type, the mutation json is as follows:
// { "type": "Point", "coordinates": [11.11, 22.22] }
func rewritePoint(point map[string]interface{}) []interface{} {
	return []interface{}{point[schema.Longitude], point[schema.Latitude]}
}

// rewritePolygon constructs coordinates for Polygon type.
// For Polygon type, the mutation json is as follows:
//
//	{
//		"type": "Polygon",
//		"coordinates": [[[22.22,11.11],[16.16,15.15],[21.21,20.2]],[[22.28,11.18],[16.18,15.18],[21.28,20.28]]]
//	}
func rewritePolygon(val map[string]interface{}) []interface{} {
	// type casting this is safe, because of strict GraphQL schema
	coordinates := val[schema.Coordinates].([]interface{})
	resPoly := make([]interface{}, 0, len(coordinates))
	for _, pointList := range coordinates {
		// type casting this is safe, because of strict GraphQL schema
		points := pointList.(map[string]interface{})[schema.Points].([]interface{})
		resPointList := make([]interface{}, 0, len(points))
		for _, point := range points {
			resPointList = append(resPointList, rewritePoint(point.(map[string]interface{})))
		}
		resPoly = append(resPoly, resPointList)
	}
	return resPoly
}

// rewriteMultiPolygon constructs coordinates for MultiPolygon type.
// For MultiPolygon type, the mutation json is as follows:
//
//	{
//		"type": "MultiPolygon",
//		"coordinates": [[[[22.22,11.11],[16.16,15.15],[21.21,20.2]],[[22.28,11.18],[16.18,15.18],[21.28,20.28]]],
//	 	[[[92.22,91.11],[16.16,15.15],[21.21,20.2]],[[22.28,11.18],[16.18,15.18],[21.28,20.28]]]]
//	}
func rewriteMultiPolygon(val map[string]interface{}) []interface{} {
	// type casting this is safe, because of strict GraphQL schema
	polygons := val[schema.Polygons].([]interface{})
	res := make([]interface{}, 0, len(polygons))
	for _, polygon := range polygons {
		res = append(res, rewritePolygon(polygon.(map[string]interface{})))
	}
	return res
}

func checkQueryResult(qry string, yes, no error) resultChecker {
	return func(m map[string]interface{}) error {
		if val, exists := m[qry]; exists && val != nil {
			if data, ok := val.([]interface{}); ok && len(data) > 0 {
				return yes
			}
		}
		return no
	}
}

// addAdditionalDeletes creates any additional deletes that are needed when a reference changes.
// E.g. if we have
// type Post { ... author: Author @hasInverse(field: posts) ... }
// type Author { ... posts: [Post] ... }
// then if edge
// Post1 --- author --> Author1
// exists, there must also be edge
// Author1 --- posts --> Post1
// So if we did an update that changes the author of Post1 to Author2, we need to
// * add edge Post1 --- author --> Author2 (done by asIDReference/asXIDReference)
// * add edge Author2 --- posts --> Post1 (done by addInverseLink)
// * delete edge Author1 --- posts --> Post1 (done here by addAdditionalDeletes)
//
// This delete only needs to be done for singular edges - i.e. it doesn't need to be
// done when we add a new post to an author; that just adds new edges and doesn't
// leave an edge.
func addAdditionalDeletes(
	ctx context.Context,
	frag *mutationFragment,
	varGen *VariableGenerator,
	srcField schema.FieldDefinition,
	srcUID, variable string) {

	if srcField == nil {
		return
	}

	invField := srcField.Inverse()
	if invField == nil {
		return
	}

	addDelete(ctx, frag, varGen, variable, srcUID, invField, srcField)
	addDelete(ctx, frag, varGen, srcUID, variable, srcField, invField)
}

// addDelete adds a delete to the mutation if adding/updating an edge will cause another
// edge to disappear (see notes at addAdditionalDeletes)
//
// e.g. we have edges
// Post2 --- author --> Author3
// Author3 --- posts --> Post2
//
// we are about to attach
//
// Post2 --- author --> Author1
//
// # So Post2 should get removed from Author3's posts edge
//
// qryVar - is the variable storing Post2's uid
// excludeVar - is the uid we might have to exclude from the query
//
// e.g. if qryVar = Post2, we'll generate
//
//	query {
//	  ...
//		 var(func: uid(Post2)) {
//		  Author3 as Post.author
//		 }
//	 }
//
// and delete Json
//
// { "uid": "uid(Author3)", "Author.posts": [ { "uid": "uid(Post2)" } ] }
//
// removing the post from Author3
//
// but if there's a chance (e.g. during an update) that Author1 and Author3 are the same
// e.g. the update isn't really changing an existing edge, we have to definitely not
// do the delete. So we add a condition using the excludeVar
//
//	var(func: uid(Post2)) {
//	 Author3 as Post.author @filter(NOT(uid(Author1)))
//	}
//
// and the delete won't run.
func addDelete(
	ctx context.Context,
	frag *mutationFragment,
	varGen *VariableGenerator,
	qryVar, excludeVar string,
	qryFld, delFld schema.FieldDefinition) {

	// only add the delete for singular edges
	if qryFld.Type().ListType() != nil {
		return
	}

	if strings.HasPrefix(qryVar, "_:") {
		return
	}

	if strings.HasPrefix(qryVar, "uid(") {
		qryVar = qryVar[4 : len(qryVar)-1]
	}

	targetVar := varGen.Next(qryFld.Type(), "", "", false)
	delFldName := qryFld.Type().DgraphPredicate(delFld.Name())

	qry := &dql.GraphQuery{
		Attr: "var",
		Func: &dql.Function{
			Name: "uid",
			Args: []dql.Arg{{Value: qryVar}},
		},
		Children: []*dql.GraphQuery{{
			Var:  targetVar,
			Attr: delFld.Type().DgraphPredicate(qryFld.Name()),
		}},
	}

	exclude := excludeVar
	if strings.HasPrefix(excludeVar, "uid(") {
		exclude = excludeVar[4 : len(excludeVar)-1]
	}

	// We shouldn't do the delete if it ends up that the mutation is linking to the existing
	// value for this edge in Dgraph - otherwise (because there's a non-deterministic order
	// in executing set and delete) we might end up deleting the value in a set mutation.
	//
	// The only time that we always remove the edge and not check is a new node: e.g.
	// excludeVar is a blank node like _:Author1.   E.g. if
	// Post2 --- author --> Author3
	// Author3 --- posts --> Post2
	// is in the graph and we are creating a new node _:Author1 ... there's no way
	// Author3 and _:Author1 can be the same uid, so the check isn't required.
	if !strings.HasPrefix(excludeVar, "_:") {
		qry.Children[0].Filter = &dql.FilterTree{
			Op: "not",
			Child: []*dql.FilterTree{{
				Func: &dql.Function{
					Name: "uid",
					Args: []dql.Arg{{Value: exclude}}}}},
		}
	}

	frag.queries = append(frag.queries, qry)

	del := qryVar
	// Add uid around qryVar in case qryVar is not UID.
	if _, err := asUID(qryVar); err != nil {
		del = fmt.Sprintf("uid(%s)", qryVar)
	}

	if delFld.Type().ListType() == nil {
		frag.deletes = append(frag.deletes,
			map[string]interface{}{
				"uid":      fmt.Sprintf("uid(%s)", targetVar),
				delFldName: map[string]interface{}{"uid": del}})
	} else {
		frag.deletes = append(frag.deletes,
			map[string]interface{}{
				"uid":      fmt.Sprintf("uid(%s)", targetVar),
				delFldName: []interface{}{map[string]interface{}{"uid": del}}})
	}

	// If the type that we are adding the edge removal for has auth on it, we need to check
	// that we have permission to update it.  E.G. (see example at top)
	// if we end up needing to remove edge
	//  Author1 --- posts --> Post1
	// then we need update permission on Author1

	// grab the auth for Author1
	customClaims, err := qryFld.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		// If the edge has unconditional @bypassAuth, bypass even if auth context failed to extract claims
		if (qryFld != nil && qryFld.EvaluateBypassAuth(nil) && len(qryFld.BypassAuthExcept()) == 0) ||
			(delFld != nil && delFld.EvaluateBypassAuth(nil) && len(delFld.BypassAuthExcept()) == 0) {
			return
		}
		frag.check =
			checkQueryResult("auth.failed", nil, schema.GQLWrapf(err, "authorization failed"))
		return
	}

	var authVars map[string]interface{}
	if customClaims != nil {
		authVars = customClaims.AuthVariables
	}

	// Check if the edge being severed has @bypassAuth configured.
	// If bypassed without exceptions, we do not require update permissions on the disconnected target node.
	selector := updateAuthSelector
	if qryFld != nil && qryFld.EvaluateBypassAuth(authVars) {
		exceptRules := qryFld.BypassAuthExcept()
		if len(exceptRules) == 0 {
			return
		}
		currSelector := selector
		selector = func(t schema.Type) *schema.RuleNode {
			return schema.FilterRuleNode(currSelector(t), exceptRules)
		}
	} else if delFld != nil && delFld.EvaluateBypassAuth(authVars) {
		exceptRules := delFld.BypassAuthExcept()
		if len(exceptRules) == 0 {
			return
		}
		currSelector := selector
		selector = func(t schema.Type) *schema.RuleNode {
			return schema.FilterRuleNode(currSelector(t), exceptRules)
		}
	}

	nestedAuthVarCache := make(map[string]string)
	newRw := &authRewriter{
		authVariables: authVars,
		varGen:        varGen,
		varName:       targetVar,
		selector:      selector,
		parentVarName: qryFld.Type().Name() + "Root",
		mutVarCache:   &nestedAuthVarCache,
		forceForward:  true,
		grants:        mutationGrants(ctx, authVars, qryFld.Type(), selector, true),
	}
	if rn := newRw.selector(qryFld.Type()); rn != nil {
		newRw.hasAuthRules = true
	}

	authQueries, authFilter := newRw.rewriteAuthQueries(qryFld.Type())
	if len(authQueries) == 0 && authFilter == nil {
		// there's no auth to add for this type
		return
	}

	// There's already a query block like this added above
	// var(func: uid(Post3)) {
	//   Author4 as Post.author
	// }
	//
	// We'll bring out Author4 to a query so we can check it's length against the auth query.
	//
	// Author4(func: uid(Author4))
	// Author4.auth(func: uid(Auth4)) @filter(...auth filter...)
	// Author5, Author6, etc. ... auth queries...

	frag.queries = append(frag.queries,
		&dql.GraphQuery{
			Attr: targetVar,
			Func: &dql.Function{
				Name: "uid",
				Args: []dql.Arg{{Value: targetVar}}},
			Children: []*dql.GraphQuery{{Attr: "uid"}, {Attr: "dgraph.type"}}},
		&dql.GraphQuery{
			Attr: targetVar + ".auth",
			Func: &dql.Function{
				Name: "uid",
				Args: []dql.Arg{{Value: targetVar}}},
			Filter:   authFilter,
			Children: []*dql.GraphQuery{{Attr: "uid"}, {Attr: "dgraph.type"}}})

	frag.queries = append(frag.queries, authQueries...)

	frag.check = authCheck(frag.check, targetVar)
}

func authCheck(chk resultChecker, qry string) resultChecker {
	return func(m map[string]interface{}) error {

		if val, exists := m[qry]; exists && val != nil {
			if data, ok := val.([]interface{}); ok && len(data) > 0 {
				// There was an existing node ... did it pass auth?

				authVal, authExists := m[qry+".auth"]
				if !authExists || authVal == nil {
					return x.GqlErrorf("authorization failed")
				}

				if authData, ok := authVal.([]interface{}); ok && len(authData) != len(data) {
					return x.GqlErrorf("authorization failed")
				}

				// auth passed, but still need to check the existing conditions

				return chk(m)
			}
		}

		// There was no existing node, so auth wasn't needed, but still need to
		// apply the existing check function
		return chk(m)
	}
}

func attachChild(res map[string]interface{}, parent schema.Type, child schema.FieldDefinition, childUID string) {
	if parent == nil {
		return
	}
	if child.Type().ListType() != nil {
		res[parent.DgraphPredicate(child.Name())] =
			[]interface{}{map[string]interface{}{"uid": childUID}}
	} else {
		res[parent.DgraphPredicate(child.Name())] = map[string]interface{}{"uid": childUID}
	}
}

func deleteInverseObject(obj map[string]interface{}, srcField schema.FieldDefinition) {
	if srcField != nil {
		invField := srcField.Inverse()
		if invField != nil && invField.Type().ListType() == nil {
			delete(obj, invField.Name())
		}
	}
}

func addInverseLink(obj map[string]interface{}, srcField schema.FieldDefinition, srcUID string) {
	if srcField != nil {
		invField := srcField.Inverse()
		if invField != nil {
			attachChild(obj, srcField.Type(), invField, srcUID)
		}
	}
}

func newFragment(f interface{}) *mutationFragment {
	return &mutationFragment{
		fragment: f,
		check:    func(m map[string]interface{}) error { return nil },
		newNodes: make(map[string]schema.Type),
	}
}

func copyTypeMap(from, to map[string]schema.Type) {
	for name, typ := range from {
		to[name] = typ
	}
}

func extractVal(xidVal interface{}, xidName, typeName string) (string, error) {
	switch typeName {
	case "Int":
		switch xVal := xidVal.(type) {
		case json.Number:
			val, err := xVal.Int64()
			if err != nil {
				return "", err
			}
			return strconv.FormatInt(val, 10), nil
		case int64:
			return strconv.FormatInt(xVal, 10), nil
		default:
			return "", fmt.Errorf("encountered an XID %s with %s that isn't "+
				"a Int but data type in schema is Int", xidName, typeName)
		}
	case "Int64":
		switch xVal := xidVal.(type) {
		case json.Number:
			val, err := xVal.Int64()
			if err != nil {
				return "", err
			}
			return strconv.FormatInt(val, 10), nil
		case int64:
			return strconv.FormatInt(xVal, 10), nil
		// If the xid field is of type Int64, both String and Int forms are allowed.
		case string:
			return xVal, nil
		default:
			return "", fmt.Errorf("encountered an XID %s with %s that isn't "+
				"a Int64 but data type in schema is Int64", xidName, typeName)
		}
		// "ID" is given as input for the @extended type mutation.
	case "String", "ID":
		xidString, ok := xidVal.(string)
		if !ok {
			return "", fmt.Errorf("encountered an XID %s with %s that isn't "+
				"a String", xidName, typeName)
		}
		return xidString, nil
	default:
		return "", fmt.Errorf("encountered an XID %s with %s that isn't"+
			"allowed as Xid", xidName, typeName)
	}
}

// This function will return interface type and variable for existence query on interface,
// if given xid is inherited from interface, otherwise it will return nil and empty string
func interfaceVariable(typ schema.Type, varGen *VariableGenerator, xidName string,
	xidString string) (schema.Type, string) {

	interfaceType, isInherited := typ.FieldOriginatedFrom(xidName)
	fieldDef := typ.Field(xidName)
	if isInherited && fieldDef.HasInterfaceArg() {
		return interfaceType, varGen.Next(typ, "Int."+xidName, xidString, false)
	}
	return nil, ""
}

// This function returns true if there are multiple nodes present
// in a result of existence queries
func gotMultipleExistingNodes(xids []schema.FieldDefinition, obj map[string]interface{},
	typ schema.Type, varGen *VariableGenerator, idExistence map[string]string) bool {

	var existenceNodeUid string
	for _, xid := range xids {
		if xidVal, ok := obj[xid.Name()]; ok && xidVal != nil {
			xidString, _ := extractVal(xidVal, xid.Name(), xid.Type().Name())
			variable := varGen.Next(typ, xid.Name(), xidString, false)
			if uid, ok := idExistence[variable]; ok {
				if existenceNodeUid == "" {
					existenceNodeUid = uid
				} else if existenceNodeUid != uid {
					return true
				}
			}

		}

	}
	return false
}
