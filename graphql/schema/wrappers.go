/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	texttemplate "text/template"
	"time"
	"unicode/utf8"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
	"github.com/dgraph-io/gqlparser/v2/parser"
	"github.com/expr-lang/expr" // For expression evaluation
	"github.com/expr-lang/expr/vm"
	"github.com/go-playground/validator/v10"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
	"github.com/sashabaranov/go-openai"
	"google.golang.org/genai"
)

// Wrap the github.com/dgraph-io/gqlparser/ast defintions so that the bulk of the GraphQL
// algorithm and interface is dependent on behaviours we expect from a GraphQL schema
// and validation, but not dependent the exact structure in the gqlparser.
//
// This also auto hooks up some bookkeeping that's otherwise no fun.  E.g. getting values for
// field arguments requires the variable map from the operation - so we'd need to carry vars
// through all the resolver functions.  Much nicer if they are resolved by magic here.

var (
	trueVal  = true
	falseVal = false
)

// QueryType is currently supported queries
type QueryType string

// MutationType is currently supported mutations
type MutationType string

// FieldHTTPConfig contains the config needed to resolve a field using a remote HTTP endpoint
// which could a GraphQL or a REST endpoint.
type FieldHTTPConfig struct {
	URL    string
	Method string
	// would be nil if there is no body
	Template       interface{}
	Mode           string
	ForwardHeaders http.Header
	// would be empty for non-GraphQL requests
	RemoteGqlQueryName string
	RemoteGqlQuery     string

	// For the following request
	// graphql: "query($sinput: [SchoolInput]) { schoolNames(schools: $sinput) }"
	// the GraphqlBatchModeArgument would be sinput, we use it to know the GraphQL variable that
	// we should send the data in.
	GraphqlBatchModeArgument string
}

// EntityRepresentations is the parsed form of the `representations` argument in `_entities` query
type EntityRepresentations struct {
	TypeDefn Type            // the type corresponding to __typename in the representations argument
	KeyField FieldDefinition // the definition of the @key field
	KeyVals  []interface{}   // the list of values corresponding to the key field
	// a map of key field value to the input representation for that value. The keys in this map
	// are the string formatted version of the key field value.
	KeyValToRepresentation map[string]map[string]interface{}
}

// Query/Mutation types and arg names
const (
	GetQuery                QueryType    = "get"
	DeclaredDiscoveryQuery  QueryType    = "discovery"
	SimilarByIdQuery        QueryType    = "querySimilarById"
	SimilarByEmbeddingQuery QueryType    = "querySimilarByEmbedding"
	FilterQuery             QueryType    = "query"
	AggregateQuery          QueryType    = "aggregate"
	GroupByQuery            QueryType    = "groupBy"
	SchemaQuery             QueryType    = "schema"
	EntitiesQuery           QueryType    = "entities"
	PasswordQuery           QueryType    = "checkPassword"
	HTTPQuery               QueryType    = "http"
	DQLQuery                QueryType    = "dql"
	NotSupportedQuery       QueryType    = "notsupported"
	AddMutation             MutationType = "add"
	UpdateMutation          MutationType = "update"
	DeleteMutation          MutationType = "delete"
	HTTPMutation            MutationType = "http"
	NotSupportedMutation    MutationType = "notsupported"
	// SoftSliceMutation is a generated trash{U} or restore{U} on the type of a soft
	// delete unit: one slice of work on the records the unit holds.
	SoftSliceMutation               MutationType = "softslice"
	IDType                                       = "ID"
	InputArgName                                 = "input"
	UpsertArgName                                = "upsert"
	FilterArgName                                = "filter"
	SimilarByArgName                             = "by"
	SimilarTopKArgName                           = "topK"
	SimilarVectorArgName                         = "vector"
	SimilarTextArgName                           = "text"
	SimilarEfArgName                             = "ef"
	SimilarDistanceThresholdArgName              = "distance_threshold"
	EmbeddingEnumSuffix                          = "Embedding"
	SimilarQueryPrefix                           = "querySimilar"
	SimilarByIdQuerySuffix                       = "ById"
	SimilarByEmbeddingQuerySuffix                = "ByEmbedding"
	SimilarQueryResultTypeSuffix                 = "WithDistance"
	SimilarQueryDistanceFieldName                = "vector_distance"
	SimilarSearchMetricEuclidean                 = "euclidean"
	SimilarSearchMetricDotProduct                = "dotproduct"
	SimilarSearchMetricCosine                    = "cosine"
)

// Schema represents a valid GraphQL schema
type Schema interface {
	Operation(r *Request) (Operation, error)
	Queries(t QueryType) []string
	Mutations(t MutationType) []string
	IsFederated() bool
	SetMeta(meta *metaInfo)
	Meta() *metaInfo
	// SoftDeleteIncludeClaims returns the claims the schema names as showing the
	// records a soft delete has flagged (@softDelete(includeClaim: ...)), and whether
	// any type hides flagged records at all.
	SoftDeleteIncludeClaims() (claims []string, hides bool)
	// Tenant returns the name of the type marked @tenant, the type a partition holds
	// exactly one record of, or "" if the schema marks none.
	Tenant() string
	// TenantType returns the type marked @tenant, or nil if the schema marks none.
	TenantType() Type
	// PlaneOf returns the plane the records of the named type live in: PlaneControl
	// for a type placed there with @scope, PlaneTenant for any other name.
	PlaneOf(typeName string) string
	// TenantClaim returns the claim of a request's token that names its tenant, and
	// TenantNameField the field of the tenant type that holds that name, as @tenant
	// declares them. Both are "" if the schema does not say.
	TenantClaim() string
	TenantNameField() string
	// TenantDirective returns the name of the directive an operation names a tenant
	// with (@tenant(directive: "...")), or "" if the schema declares none.
	TenantDirective() string
	// TenantDiscovery returns the values of the tenant claim that name no tenant, as
	// @tenant(discovery: [...]) declares them: a request whose claim holds one, or is
	// absent or empty, is in discovery. DiscoveryFields returns the fields a caller is
	// found by, each with the claim it is matched to (@foundBy).
	TenantDiscovery() []string
	DiscoveryFields() []DiscoveryField
	// DiscoveryQuery returns the query declared with @discovery on the field of Query
	// called name, or nil.
	DiscoveryQuery(name string) *DiscoveryQuery
	// HasTenantRules reports whether any rule of the schema is a tenantRule: one
	// asked of the caller's tenant. TenantRulesOf returns the names of those in the
	// rules of the named type and, for an interface or union, of the types under it.
	// TenantRule returns the tenant type and the rule to ask of it for one name.
	// RulePredicates returns the predicates the schema's rules read; all is true if a
	// rule cannot be read for what it touches, and any write may then matter to one.
	RulePredicates() (preds map[string]bool, all bool)
	HasTenantRules() bool
	TenantRulesOf(typeName string) []string
	TenantRule(name string) (Type, *RuleNode)
	// GrantHolders returns the names of the stored object types whose records can hold
	// a grant: those marked @grants or implementing an interface that is, in the order
	// the schema declares them.
	GrantHolders() []string
}

// An Operation is a single valid GraphQL operation.  It contains either
// Queries or Mutations, but not both.  Subscriptions are not yet supported.
type Operation interface {
	Queries() []Query
	Mutations() []Mutation
	Schema() Schema
	IsQuery() bool
	IsMutation() bool
	IsSubscription() bool
	CacheControl() string
	// TenantSelection is the tenant the operation names with the schema's tenant
	// directive, by name or by ID; "" where it names none.
	TenantSelection() string
	// IncludeDeleted is what the operation's @includeDeleted asks: whether to show the
	// records a soft delete has flagged, and whether the operation says so at all.
	IncludeDeleted() (include, said bool)
}

// A Field is one field from an Operation.
type Field interface {
	Name() string
	Alias() string
	// DgraphAlias is used as an alias in DQL while rewriting the GraphQL field.
	DgraphAlias() string
	ResponseName() string
	RemoteResponseName() string
	Arguments() map[string]interface{}
	ArgValue(name string) interface{}
	IsArgListType(name string) bool
	IDArgValue() (map[string]string, uint64, error)
	XIDArgs() map[string]string
	SetArgTo(arg string, val interface{})
	Skip() bool
	Include() bool
	// SkipField tells whether to skip this field during completion or not based on:
	//  * @skip
	//  * @include
	//  * __typename: used for skipping fields in abstract types
	//  * seenField: used for skipping when the field has already been seen at the current level
	SkipField(dgraphTypes []string, seenField map[string]bool) bool
	Cascade() []string
	// ApolloRequiredFields returns the fields names which were specified in @requires.
	ApolloRequiredFields() []string
	// CustomRequiredFields returns a map from DgraphAlias to the field definition of the fields
	// which are required to resolve this custom field.
	CustomRequiredFields() map[string]FieldDefinition
	// IsCustomHTTP tells whether this field has @custom(http: {...}) directive on it.
	IsCustomHTTP() bool
	// HasCustomHTTPChild tells whether any descendent of this field has @custom(http: {...}) on it.
	HasCustomHTTPChild() bool
	HasLambdaDirective() bool
	HasPassiveSubscriptionSchema() bool
	HasPassiveSubscriptionQuery() bool
	Type() Type
	IsExternal() bool
	SelectionSet() []Field
	SelectionSetString() string
	Location() x.Location
	DgraphPredicate() string
	Operation() Operation
	// AbstractType tells us whether this field represents a GraphQL Interface/Union.
	AbstractType() bool
	IncludeAbstractField(types []string) bool
	TypeName(dgraphTypes []string) string
	GetObjectName() string
	IsAuthQuery() bool
	CustomHTTPConfig() (*FieldHTTPConfig, error)
	EnumValues() []string
	ConstructedFor() Type
	ConstructedForDgraphPredicate() string
	DgraphPredicateForAggregateField() string
	IsAggregateField() bool
	GqlErrorf(path []interface{}, message string, args ...interface{}) *x.GqlError
	// MaxPathLength finds the max length (including list indexes) of any path in the 'query' f.
	MaxPathLength() int
	// PreAllocatePathSlice is used to pre-allocate a path buffer of the correct size before running
	// CompleteObject on the top level query - means that we aren't reallocating slices multiple
	// times during the complete* functions.
	PreAllocatePathSlice() []interface{}
	// NullValue returns the appropriate null bytes to be written as value in the JSON response for
	// this field.
	//  * If this field is a list field then it returns []byte("[]").
	//  * If it is nullable, it returns []byte("null").
	//  * Otherwise, this field is non-nullable and so it will return a nil slice to indicate that.
	NullValue() []byte
	// NullResponse returns the bytes representing a JSON object to be used for setting the Data
	// field of a Resolved, when this field resolves to a NullValue.
	//  * If this field is a list field then it returns []byte(`{"fieldAlias":[]}`).
	//  * If it is nullable, it returns []byte(`{"fieldAlias":null}`).
	//  * Otherwise, this field is non-nullable and so it will return a nil slice to indicate that.
	// This is useful only for top-level fields like a query or mutation.
	NullResponse() []byte
	// CompleteAlias applies GraphQL alias completion for field to the input buffer buf.
	CompleteAlias(buf *bytes.Buffer)
	// GetAuthMeta returns the Dgraph.Authorization meta information stored in schema
	GetAuthMeta() *authorization.AuthMeta
	BypassAuth() bool
	BypassAuthIf() string
	BypassAuthExcept() []string
	EvaluateBypassAuth(authVariables map[string]interface{}) bool
	LookupStrategy() string
}

// A Mutation is a field (from the schema's Mutation type) from an Operation
type Mutation interface {
	Field
	MutationType() MutationType
	MutatedType() Type
	QueryField() Field
	NumUidsField() Field
	HasLambdaOnMutate() bool
	IsDryRun() bool
	// SoftVerb is "trash" or "restore" for a generated trash{X} or restore{X}, else "".
	SoftVerb() string
}

// A Query is a field (from the schema's Query type) from an Operation
type Query interface {
	Field
	QueryType() QueryType
	DQLQuery() string
	Rename(newName string)
	// RepresentationsArg returns a parsed version of the `representations` argument for `_entities`
	// query
	RepresentationsArg() (*EntityRepresentations, error)
	AuthFor(jwtVars map[string]interface{}) Query
}

// A Type is a GraphQL type like: Float, T, T! and [T!]!.  If it's not a list, then
// ListType is nil.  If it's an object type then Field gets field definitions by
// name from the definition of the type; IDField gets the ID field of the type.
type Type interface {
	Field(name string) FieldDefinition
	Fields() []FieldDefinition
	FieldsInDefaultValueEvaluationOrder(action string) []FieldDefinition
	FieldsInTransformEvaluationOrder(action string) []FieldDefinition
	CascadeDeleteFields() []FieldDefinition
	// RestrictDeleteFields returns the edges marked @restrictDelete: a node of this type
	// is not deleted while one of them holds anything.
	RestrictDeleteFields() []FieldDefinition
	// SoftDelete returns what @softDelete declares for this type, on the type or on an
	// interface it implements; nil if it declares none (soft_delete.go).
	SoftDelete() *SoftDeleteConfig
	// SoftDeleteMutation is the name of the generated mutation that soft-deletes this
	// type (trash{X}), or "" where the schema has none.
	SoftDeleteMutation() string
	// SoftUnitMembers returns, for the type of a soft delete unit, the types whose
	// records it holds. nil for any other type.
	SoftUnitMembers() []Type
	// MutationFor returns the name of this type's generated mutation with the given
	// prefix, or "" where the schema has none.
	MutationFor(prefix string) string
	// SoftCascadeFields returns the fields of this type marked @cascadeDelete(soft: true):
	// the edges to the records this type owns.
	SoftCascadeFields() []FieldDefinition
	// SoftOwnerFields returns the fields of this type that point back at an owner: the
	// inverse of every @cascadeDelete(soft: true) edge into this type.
	SoftOwnerFields() []FieldDefinition
	GetOldValueFieldsForQuery() map[string]*OldValueSelection
	// PostValidateConfig returns the resolved @postValidate configuration for the
	// given mutation action ("add" or "update"). Returns nil if no @postValidate
	// directive is present on the type or if the directive has no expr for this action.
	PostValidateConfig(action string) *PostValidateConfig
	// PostValidateConfigs returns all applicable @postValidate configurations for the
	// given mutation action, combining the type's own @postValidate directive (if any)
	// with directives inherited from all interfaces the type implements.
	PostValidateConfigs(action string) []*PostValidateConfig
	// ValidateConfigs returns all applicable @validate configurations for the
	// given mutation action, combining the type's own @validate directive (if any)
	// with directives inherited from all interfaces the type implements.
	ValidateConfigs(action string) []*ValidateConfig
	// ValidateObject validates the full object data during mutation rewriting (pre-commit)
	// against type-level and inherited interface-level @validate directives.
	ValidateObject(action string, parent map[string]interface{}, auth AuthCtx, oldValue map[string]interface{}, removeValue map[string]interface{}) []error
	IDField() FieldDefinition
	XIDFields() []FieldDefinition
	InterfaceImplHasAuthRules() bool
	PasswordField() FieldDefinition
	Name() string
	DgraphName() string
	DgraphPredicate(fld string) string
	Nullable() bool
	// true if this is a union type
	IsUnion() bool
	IsInterface() bool
	// returns a list of member types for this union
	UnionMembers([]interface{}) []Type
	ListType() Type
	Interfaces() []string
	ImplementingTypes() []Type
	EnsureNonNulls(map[string]interface{}, string) error
	FieldOriginatedFrom(fieldName string) (Type, bool)
	AuthRules() *TypeAuth
	IsGeo() bool
	IsAggregateResult() bool
	IsInbuiltOrEnumType() bool
	fmt.Stringer
	// ReferenceScopes returns the @referenceScope rules a record of this type must meet
	// to be named in a mutation, and the Dgraph names of the implementing types that
	// have none. Both are nil when no rule applies to the type.
	ReferenceScopes() ([]ReferenceScope, []string)
	// IsTenant reports whether the type is marked @tenant.
	IsTenant() bool
	// HoldsGrants reports whether a record of the type can hold a grant: the type, or
	// an interface it implements, is marked @grants.
	HoldsGrants() bool
	// Tenant returns the name of the schema's @tenant type, or "".
	Tenant() string
	// TenantLevel reports whether rule is written on a type or interface that declares,
	// with @access, that its query rule is decided by the tenant and the caller alone.
	TenantLevel(rule *RuleNode) bool
	// Plane returns where the type's records live: PlaneControl for a type placed in
	// the control plane with @scope, PlaneTenant for every other.
	Plane() string
	// PlaneOfType returns the plane of the named type of the same schema.
	PlaneOfType(typeName string) string
}

// A FieldDefinition is a field as defined in some Type in the schema.  As opposed
// to a Field, which is an instance of a query or mutation asking for a field
// (which in turn must have a FieldDefinition of the right type in the schema.)
type FieldDefinition interface {
	Name() string
	DgraphAlias() string
	DgraphPredicate() string
	Type() Type
	ParentType() Type
	IsID() bool
	IsExternal() bool
	HasIDDirective() bool
	HasSearchDirective() bool
	// HasHashFilter reports whether this field's @search directive includes a 'hash' filter index.
	HasHashFilter() bool
	HasOldValueDirective() bool
	OldValueFields() []string
	// OldValueFirst returns the `first` argument of @oldValue (0 = no limit).
	OldValueFirst() int
	// OldValueSort returns the `sort` argument of @oldValue ("" = no sort).
	OldValueSort() string
	HasEmbeddingDirective() bool
	HasEmbeddingProvider() bool
	EmbeddingSearchMetric() string
	HasOrderedDirective() bool
	HasInterfaceArg() bool
	// GetDefaultValue evaluates the @default directive for this field and returns
	// the computed value and an optional refOnly override.
	//
	// refOnly is non-nil only when the @default action arg contains refOnly: true/false.
	// When non-nil it overrides the engine's computed isRefOnly result for any
	// sub-object produced by this expression.
	GetDefaultValue(action string, parentTypeName string, parent map[string]interface{}, auth AuthCtx, oldValue map[string]interface{}, removeValue map[string]interface{}) (interface{}, *bool, error)
	// HasDefault reports whether @default gives the field a value for the action
	// ("add" or "update").
	HasDefault(action string) bool
	ValidateValue(action string, parentTypeName string, parent map[string]interface{}, auth AuthCtx, oldValue map[string]interface{}, removeValue map[string]interface{}) []error
	// MaxLength is the most characters the field's value (or each item of a list) may hold,
	// settled from @length when the schema is loaded; 0 when it has no limit.
	MaxLength() int
	TransformValue(action string, parentTypeName string, parent map[string]interface{}, auth AuthCtx, oldValue map[string]interface{}, removeValue map[string]interface{}) (interface{}, error)
	CascadeDeleteConfig() *CascadeDeleteFieldConfig
	GenerateEmbedding(textToEmbed string) ([]float32, error)
	Inverse() FieldDefinition
	// IsImmutableInverse returns true if this field has @hasInverse(immutable: true),
	// meaning the edge pair is write-once: settable on creation, never reassignable after.
	IsImmutableInverse() bool
	// IsGenerateAdd returns false when @generate(mutation: { add: false }) is declared on
	// this field, hiding it from AddXxxInput. Internal mechanisms (@default, @transform)
	// still write the field during mutation rewriting.
	IsGenerateAdd() bool
	// IsGenerateUpdate returns false when @generate(mutation: { update: false }) is declared
	// on this field, hiding it from XxxPatch.
	IsGenerateUpdate() bool
	WithMemberType(string) FieldDefinition
	// TODO - It might be possible to get rid of ForwardEdge and just use Inverse() always.
	ForwardEdge() FieldDefinition
	// GetAuthMeta returns the Dgraph.Authorization meta information stored in schema
	GetAuthMeta() *authorization.AuthMeta
	LookupStrategy() string
	BypassAuth() bool
	BypassAuthIf() string
	BypassAuthExcept() []string
	EvaluateBypassAuth(authVariables map[string]interface{}) bool
}

type astType struct {
	typ             *ast.Type
	inSchema        *schema
	dgraphPredicate map[string]map[string]string
}

type schema struct {
	schema *ast.Schema
	// tenantLevel holds the text of the rules written under @access, read once.
	tenantLevel     map[string]bool
	tenantLevelOnce sync.Once
	// tenantRules holds each rule written as a tenantRule, by the name its answer
	// is supplied under (see tenant_rule.go); tenantRulesByType, read once, the
	// names of those in the rules of each type.
	tenantRules       map[string]*RuleNode
	tenantRulesByType map[string][]string
	tenantRulesOnce   sync.Once
	// rulePreds holds the predicates the rules read, worked out once (rule_predicates.go).
	rulePreds     map[string]bool
	rulePredsAll  bool
	rulePredsOnce sync.Once
	// softOwners holds, by the name of a type, the @cascadeDelete(soft: true) edges that
	// point at it, worked out once (soft_delete.go).
	softOwners     map[string][]softOwnerRef
	softOwnersOnce sync.Once
	// softVerbs holds, by name, the generated trash{X} and restore{X} mutations.
	softVerbs map[string]softVerb
	// discoveryQueries holds the queries declared with @discovery, by the name of
	// their field of Query (discovery_query.go).
	discoveryQueries map[string]*DiscoveryQuery
	// dgraphPredicate gives us the dgraph predicate corresponding to a typeName + fieldName.
	// It is pre-computed so that runtime queries and mutations can look it
	// up quickly.
	// The key for the first map are the type names. The second map has a mapping of the
	// fieldName => dgraphPredicate.
	dgraphPredicate map[string]map[string]string
	// Map of mutation field name to mutated type.
	mutatedType map[string]*astType
	// Map from typename to ast.Definition
	typeNameAst map[string][]*ast.Definition
	// customDirectives stores the mapping of typeName -> fieldName -> @custom definition.
	// It is read-only.
	// The outer map will contain typeName key only if one of the fields on that type has @custom.
	// The inner map will contain fieldName key only if that field has @custom.
	// It is pre-computed so that runtime queries and mutations can look it up quickly, and not do
	// something like field.Directives.ForName("custom"), which results in iterating over all the
	// directives of the field.
	customDirectives map[string]map[string]*ast.Directive
	// lambdaDirectives stores the mapping of typeName->fieldName->true, if the field has @lambda.
	// It is read-only.
	lambdaDirectives map[string]map[string]bool
	// lambdaOnMutate stores the mapping of mutationName -> true, if the config of @lambdaOnMutate
	// enables lambdas for that mutation.
	// It is read-only.
	lambdaOnMutate map[string]bool
	// requiresDirectives stores the mapping of typeName->fieldName->list of fields given in
	// @requires. It is read-only.
	requiresDirectives map[string]map[string][]string
	// remoteResponse stores the mapping of typeName->fieldName->responseName which will be used in result
	// completion step.
	remoteResponse map[string]map[string]string
	// Map from typename to auth rules
	authRules map[string]*TypeAuth
	// meta is the meta information extracted from input schema
	meta *metaInfo
}

type operation struct {
	op     *ast.OperationDefinition
	vars   map[string]interface{}
	header http.Header
	// interfaceImplFragFields stores a mapping from a field collected from a fragment inside an
	// interface to its typeCondition. It is used during completion to find out if a field should
	// be included in GraphQL response or not.
	interfaceImplFragFields map[*ast.Field]string

	// The fields below are used by schema introspection queries.
	query    string
	doc      *ast.QueryDocument
	inSchema *schema
}

type field struct {
	field *ast.Field
	op    *operation
	sel   ast.Selection
	// arguments contains the computed values for arguments taking into account the values
	// for the GraphQL variables supplied in the query.
	arguments map[string]interface{}
	// hasCustomHTTPChild is used to cache whether any of the descendents of this field have a
	// @custom(http: {...}) on them. Its type is purposefully set to *bool to find out whether
	// this flag has already been calculated or not. If not calculated, it would be nil.
	// Otherwise, it would always contain a boolean value.
	hasCustomHTTPChild *bool
}

type fieldDefinition struct {
	fieldDef        *ast.FieldDefinition
	parentType      Type
	inSchema        *schema
	dgraphPredicate map[string]map[string]string
}

type mutation field
type query field

func (s *schema) Queries(t QueryType) []string {
	if s.schema.Query == nil {
		return nil
	}
	var result []string
	for _, q := range s.schema.Query.Fields {
		if s.queryTypeOf(q.Name) == t {
			result = append(result, q.Name)
		}
	}
	return result
}

func (s *schema) Mutations(t MutationType) []string {
	if s.schema.Mutation == nil {
		return nil
	}
	var result []string
	for _, m := range s.schema.Mutation.Fields {
		if s.mutationTypeOf(m.Name) == t {
			result = append(result, m.Name)
		}
	}
	return result
}

func (s *schema) IsFederated() bool {
	return s.schema.Types["_Entity"] != nil
}

func (s *schema) SetMeta(meta *metaInfo) {
	s.meta = meta
	if meta != nil && meta.queryHiddenFields != nil {
		for typName, fields := range meta.queryHiddenFields {
			if s.dgraphPredicate[typName] == nil {
				s.dgraphPredicate[typName] = make(map[string]string)
			}
			for _, fld := range fields {
				s.dgraphPredicate[typName][fld.Name] = fieldName(fld, typName)
			}
		}
	}
}

func (s *schema) Meta() *metaInfo {
	return s.meta
}

func (o *operation) IsQuery() bool {
	return o.op.Operation == ast.Query
}

func (o *operation) IsMutation() bool {
	return o.op.Operation == ast.Mutation
}

func (o *operation) IsSubscription() bool {
	return o.op.Operation == ast.Subscription
}

func (o *operation) Schema() Schema {
	return o.inSchema
}

func (o *operation) Queries() (qs []Query) {
	if o.IsMutation() {
		return
	}

	for _, s := range o.op.SelectionSet {
		if f, ok := s.(*ast.Field); ok {
			qs = append(qs, &query{field: f, op: o, sel: s})
		}
	}

	return
}

func (o *operation) Mutations() (ms []Mutation) {
	if !o.IsMutation() {
		return
	}

	for _, s := range o.op.SelectionSet {
		if f, ok := s.(*ast.Field); ok {
			ms = append(ms, &mutation{field: f, op: o})
		}
	}

	return
}

// TenantSelection reads the schema's tenant directive off the operation. A value that
// is null or empty (a variable the caller left out) names no tenant.
func (o *operation) TenantSelection() string {
	if o == nil || o.op == nil || o.inSchema == nil {
		return ""
	}
	name := o.inSchema.TenantDirective()
	if name == "" {
		return ""
	}
	dir := o.op.Directives.ForName(name)
	if dir == nil {
		return ""
	}
	arg := dir.Arguments.ForName(TenantSelectionArg)
	if arg == nil || arg.Value == nil {
		return ""
	}
	if arg.Value.Kind == ast.Variable {
		v, _ := o.vars[arg.Value.Raw].(string)
		return strings.TrimSpace(v)
	}
	if arg.Value.Kind == ast.StringValue || arg.Value.Kind == ast.BlockValue {
		return strings.TrimSpace(arg.Value.Raw)
	}
	return ""
}

// IncludeDeleted reads @includeDeleted off the operation. Written with no argument it
// asks for the flagged records, as @dryRun written with none asks for a dry run; with
// a variable that was left out it says nothing.
func (o *operation) IncludeDeleted() (include, said bool) {
	if o == nil || o.op == nil {
		return false, false
	}
	dir := o.op.Directives.ForName(includeDeletedDirective)
	if dir == nil {
		return false, false
	}
	// A variable the caller left out, or sent as null, says nothing: an operation
	// written once for callers who may or may not ask (`enabled: $includeDeleted`)
	// leaves the choice to the token when they do not.
	if arg := dir.Arguments.ForName("enabled"); arg != nil && arg.Value != nil && arg.Value.Kind == ast.Variable {
		if v, sent := o.vars[arg.Value.Raw]; !sent || v == nil {
			return false, false
		}
	}
	return boolDirectiveArg(dir, "enabled", o.vars), true
}

// boolDirectiveArg is the value of a Boolean argument of a directive on an operation:
// true when the directive is written without it, the variable's value when it names one.
func boolDirectiveArg(dir *ast.Directive, name string, vars map[string]interface{}) bool {
	arg := dir.Arguments.ForName(name)
	if arg == nil {
		return true
	}
	if arg.Value != nil && arg.Value.Kind == ast.Variable {
		if val, ok := vars[arg.Value.Raw]; ok {
			if b, ok := val.(bool); ok {
				return b
			}
		}
	}
	if dir.Definition != nil {
		if val, ok := dir.ArgumentMap(vars)[name]; ok {
			if b, ok := val.(bool); ok {
				return b
			}
		}
	} else if arg.Value != nil {
		return arg.Value.Raw == "true"
	}
	return false
}

func (o *operation) CacheControl() string {
	if o.op.Directives.ForName(cacheControlDirective) == nil {
		return ""
	}
	return "public,max-age=" + o.op.Directives.ForName(cacheControlDirective).Arguments[0].Value.Raw
}

// parentInterface returns the name of an interface that a field belonging to a type definition
// typDef inherited from. If there is no such interface, then it returns an empty string.
//
// Given the following schema
//
//	interface A {
//	  name: String
//	}
//
//	type B implements A {
//		 name: String
//	  age: Int
//	}
//
// calling parentInterface on the fieldName name with type definition for B, would return A.
func parentInterface(sch *ast.Schema, typDef *ast.Definition, fieldName string) *ast.Definition {
	if len(typDef.Interfaces) == 0 {
		return nil
	}

	for _, iface := range typDef.Interfaces {
		interfaceDef := sch.Types[iface]
		for _, interfaceField := range interfaceDef.Fields {
			if fieldName == interfaceField.Name {
				return interfaceDef
			}
		}
	}
	return nil
}

func parentInterfaceForPwdField(sch *ast.Schema, typDef *ast.Definition,
	fieldName string) *ast.Definition {
	if len(typDef.Interfaces) == 0 {
		return nil
	}

	for _, iface := range typDef.Interfaces {
		interfaceDef := sch.Types[iface]
		pwdField := getPasswordField(interfaceDef)
		if pwdField != nil && fieldName == pwdField.Name {
			return interfaceDef
		}
	}
	return nil
}

func convertPasswordDirective(dir *ast.Directive) *ast.FieldDefinition {
	if dir.Name != "secret" {
		return nil
	}

	name := dir.Arguments.ForName("field").Value.Raw
	pred := dir.Arguments.ForName("pred")
	dirs := ast.DirectiveList{}

	if pred != nil {
		dirs = ast.DirectiveList{{
			Name: "dgraph",
			Arguments: ast.ArgumentList{{
				Name: "pred",
				Value: &ast.Value{
					Raw:  pred.Value.Raw,
					Kind: ast.StringValue,
				},
			}},
			Position: dir.Position,
		}}
	}

	fd := &ast.FieldDefinition{
		Name: name,
		Type: &ast.Type{
			NamedType: "String",
			NonNull:   true,
			Position:  dir.Position,
		},
		Directives: dirs,
		Position:   dir.Position,
	}

	return fd
}

func dgraphMapping(sch *ast.Schema) map[string]map[string]string {
	const (
		add     = "Add"
		update  = "Update"
		del     = "Delete"
		payload = "Payload"
	)

	dgraphPredicate := make(map[string]map[string]string)
	for _, inputTyp := range sch.Types {
		// We only want to consider input types (object and interface) defined by the user as part
		// of the schema hence we ignore BuiltIn, query and mutation types and Geo types.
		isInputTypeGeo := func(typName string) bool {
			return typName == "Point" || typName == "PointList" || typName == "Polygon" || typName == "MultiPolygon"
		}
		if inputTyp.BuiltIn || isQueryOrMutationType(inputTyp) || inputTyp.Name == "Subscription" ||
			(inputTyp.Kind != ast.Object && inputTyp.Kind != ast.Interface) || isInputTypeGeo(inputTyp.Name) {
			continue
		}

		originalTyp := inputTyp
		inputTypeName := inputTyp.Name
		if strings.HasPrefix(inputTypeName, add) && strings.HasSuffix(inputTypeName, payload) {
			continue
		}

		dgraphPredicate[originalTyp.Name] = make(map[string]string)

		if (strings.HasPrefix(inputTypeName, update) || strings.HasPrefix(inputTypeName, del)) &&
			strings.HasSuffix(inputTypeName, payload) {
			// For UpdateTypePayload and DeleteTypePayload, inputTyp should be Type.
			if strings.HasPrefix(inputTypeName, update) {
				inputTypeName = strings.TrimSuffix(strings.TrimPrefix(inputTypeName, update),
					payload)
			} else if strings.HasPrefix(inputTypeName, del) {
				inputTypeName = strings.TrimSuffix(strings.TrimPrefix(inputTypeName, del), payload)
			}
			inputTyp = sch.Types[inputTypeName]
		}

		// We add password field to the cached type information to be used while opening
		// resolving and rewriting queries to be sent to dgraph. Otherwise, rewriter won't
		// know what the password field in AddInputType/ TypePatch/ TypeRef is.
		var fields ast.FieldList
		fields = append(fields, inputTyp.Fields...)
		for _, directive := range inputTyp.Directives {
			fd := convertPasswordDirective(directive)
			if fd == nil {
				continue
			}
			fields = append(fields, fd)
		}

		for _, fld := range fields {
			// If key field is of ID type but it is an external field,
			// then it is stored in Dgraph as string type with Hash index.
			// So we need the predicate mapping in this case.
			if isID(fld) && !hasExternal(fld) {
				// We don't need a mapping for the field, as we the dgraph predicate for them is
				// fixed i.e. uid.
				continue
			}
			typName := typeName(inputTyp)
			parentInt := parentInterface(sch, inputTyp, fld.Name)
			if parentInt != nil {
				typName = typeName(parentInt)
			}
			// 1. For fields that have @dgraph(pred: xxxName) directive, field name would be
			//    xxxName.
			// 2. For fields where the type (or underlying interface) has a @dgraph(type: xxxName)
			//    directive, field name would be xxxName.fldName.
			//
			// The cases below cover the cases where neither the type or field have @dgraph
			// directive.
			// 3. For types which don't inherit from an interface the keys, value would be.
			//    typName,fldName => typName.fldName
			// 4. For types which inherit fields from an interface
			//    typName,fldName => interfaceName.fldName
			// 5. For DeleteTypePayload type
			//    DeleteTypePayload,fldName => typName.fldName

			fname := fieldName(fld, typName)
			dgraphPredicate[originalTyp.Name][fld.Name] = fname
		}
	}
	return dgraphPredicate
}

func mutatedTypeMapping(s *schema,
	dgraphPredicate map[string]map[string]string) map[string]*astType {
	if s.schema.Mutation == nil {
		return nil
	}

	m := make(map[string]*astType, len(s.schema.Mutation.Fields))
	for _, field := range s.schema.Mutation.Fields {
		var mutatedTypeName string
		verb, isSoftVerb := s.softVerbs[field.Name]
		switch {
		case isSoftVerb:
			mutatedTypeName = verb.typeName
		case strings.HasPrefix(field.Name, "add"):
			mutatedTypeName = strings.TrimPrefix(field.Name, "add")
		case strings.HasPrefix(field.Name, "update"):
			mutatedTypeName = strings.TrimPrefix(field.Name, "update")
		case strings.HasPrefix(field.Name, "delete"):
			mutatedTypeName = strings.TrimPrefix(field.Name, "delete")
		default:
			continue // custom mutation — no mutated type
		}

		// Verify the type is a real schema type before registering it.
		// Custom mutations (e.g. HTTP/lambda fields) won't have a matching
		// type after prefix-stripping and must be skipped.
		if s.schema.Types[mutatedTypeName] == nil {
			continue
		}

		// Build astType directly from the name — no payload indirection needed.
		// The original code reached for AddTPayload/DeleteTPayload to obtain an
		// *ast.Type, but &ast.Type{NamedType: mutatedTypeName} is identical and
		// works regardless of which mutation operations are @generate-enabled.
		m[field.Name] = &astType{
			typ:             &ast.Type{NamedType: mutatedTypeName},
			inSchema:        s,
			dgraphPredicate: dgraphPredicate,
		}
	}
	return m
}

func typeMappings(s *ast.Schema) map[string][]*ast.Definition {
	typeNameAst := make(map[string][]*ast.Definition)

	for _, typ := range s.Types {
		name := typeName(typ)
		typeNameAst[name] = append(typeNameAst[name], typ)
	}

	return typeNameAst
}

// customAndLambdaMappings does following things:
//   - If there is @custom on any field, it removes the directive from the list of directives on
//     that field. Instead, it puts it in a map of typeName->fieldName->custom directive definition.
//     This mapping is returned as the first return value, which is later used to determine if some
//     field has custom directive or not, and accordingly construct the HTTP request for the field.
//   - If there is @lambda on any field, it removes the directive from the list of directives on
//     that field. Instead, it puts it in a map of typeName->fieldName->bool. This mapping is returned
//     as the second return value, which is later used to determine if some field has lambda directive
//     or not. An appropriate @custom directive is also constructed for the field with @lambda and
//     put into the first mapping. Both of these mappings together are used to construct the HTTP
//     request for @lambda field. Internally, @lambda is just @custom(http: {
//     url: "<graphql_lambda_url: a-fixed-pre-defined-url>",
//     method: POST,
//     body: "<all-the-args-for-a-query-or-mutation>/<all-the-scalar-fields-from-parent-type-for-a
//     -@lambda-on-field>"
//     mode: BATCH (set only if @lambda was on a non query/mutation field)
//     })
//     So, by constructing an appropriate custom directive for @lambda fields,
//     we just reuse logic from @custom.
func customAndLambdaMappings(s *ast.Schema, ns uint64) (map[string]map[string]*ast.Directive,
	map[string]map[string]bool) {
	customDirectives := make(map[string]map[string]*ast.Directive)
	lambdaDirectives := make(map[string]map[string]bool)

	for _, typ := range s.Types {
		for _, field := range typ.Fields {
			for i, dir := range field.Directives {
				if dir.Name == customDirective || dir.Name == lambdaDirective {
					// remove @custom/@lambda directive from s
					lastIndex := len(field.Directives) - 1
					field.Directives[i] = field.Directives[lastIndex]
					field.Directives = field.Directives[:lastIndex]
					// get the @custom mapping for this type
					var customFieldMap map[string]*ast.Directive
					if existingCustomFieldMap, ok := customDirectives[typ.Name]; ok {
						customFieldMap = existingCustomFieldMap
					} else {
						customFieldMap = make(map[string]*ast.Directive)
					}

					if dir.Name == customDirective {
						// if it was @custom, put the directive at the @custom mapping for the field
						customFieldMap[field.Name] = dir
					} else {
						// for lambda, first update the lambda directives map
						var lambdaFieldMap map[string]bool
						if existingLambdaFieldMap, ok := lambdaDirectives[typ.Name]; ok {
							lambdaFieldMap = existingLambdaFieldMap
						} else {
							lambdaFieldMap = make(map[string]bool)
						}
						lambdaFieldMap[field.Name] = true
						lambdaDirectives[typ.Name] = lambdaFieldMap
						// then, build a custom directive with correct semantics to be put
						// into custom directives map at this field
						customFieldMap[field.Name] = buildCustomDirectiveForLambda(typ, field,
							dir, ns, func(f *ast.FieldDefinition) bool {
								// Need to skip the fields which have a @custom/@lambda from
								// going in body template. The field itself may not have the
								// directive anymore because the directive may have been removed by
								// this function already. So, using these maps to find the same.
								return lambdaFieldMap[f.Name] || customFieldMap[f.Name] != nil
							})
					}
					// finally, update the custom directives map for this type
					customDirectives[typ.Name] = customFieldMap
					// break, as there can only be one @custom/@lambda
					break
				}
			}
		}
	}

	return customDirectives, lambdaDirectives
}

func requiresMappings(s *ast.Schema) map[string]map[string][]string {
	requiresDirectives := make(map[string]map[string][]string)

	for _, typ := range s.Types {
		for _, f := range typ.Fields {
			for i, dir := range f.Directives {
				if dir.Name != apolloRequiresDirective {
					continue
				}
				lastIndex := len(f.Directives) - 1
				f.Directives[i] = f.Directives[lastIndex]
				f.Directives = f.Directives[:lastIndex]

				var fieldMap map[string][]string
				if existingFieldMap, ok := requiresDirectives[typ.Name]; ok {
					fieldMap = existingFieldMap
				} else {
					fieldMap = make(map[string][]string)
				}

				fieldMap[f.Name] = strings.Fields(dir.Arguments[0].Value.Raw)
				requiresDirectives[typ.Name] = fieldMap

				break
			}
		}
	}
	return requiresDirectives
}

func remoteResponseMapping(s *ast.Schema) map[string]map[string]string {
	remoteResponse := make(map[string]map[string]string)
	for _, typ := range s.Types {
		for _, field := range typ.Fields {
			for i, dir := range field.Directives {
				if dir.Name != remoteResponseDirective {
					continue
				}
				lastIndex := len(field.Directives) - 1
				field.Directives[i] = field.Directives[lastIndex]
				field.Directives = field.Directives[:lastIndex]

				var remoteFieldMap map[string]string
				if existingRemoteFieldMap, ok := remoteResponse[typ.Name]; ok {
					remoteFieldMap = existingRemoteFieldMap
				} else {
					remoteFieldMap = make(map[string]string)
				}

				remoteFieldMap[field.Name] = dir.Arguments[0].Value.Raw
				remoteResponse[typ.Name] = remoteFieldMap

				break
			}
		}
	}
	return remoteResponse
}

func hasExtends(def *ast.Definition) bool {
	return def.Directives.ForName(apolloExtendsDirective) != nil
}

func hasExternal(f *ast.FieldDefinition) bool {
	return f.Directives.ForName(apolloExternalDirective) != nil
}

func (f *field) IsExternal() bool {
	return hasExternal(f.field.Definition)
}

func (q *query) IsExternal() bool {
	return (*field)(q).IsExternal()
}

func (m *mutation) IsExternal() bool {
	return (*field)(m).IsExternal()
}

func (fd *fieldDefinition) IsExternal() bool {
	return hasExternal(fd.fieldDef)
}

func hasCustomOrLambda(f *ast.FieldDefinition) bool {
	for _, dir := range f.Directives {
		if dir.Name == customDirective || dir.Name == lambdaDirective {
			return true
		}
	}
	return false
}

func isKeyField(f *ast.FieldDefinition, typ *ast.Definition) bool {
	keyDirective := typ.Directives.ForName(apolloKeyDirective)
	if keyDirective == nil {
		return false
	}
	return f.Name == keyDirective.Arguments[0].Value.Raw
}

// Filter out those fields which have @external directive and are not @key fields
// in a definition.
func nonExternalAndKeyFields(defn *ast.Definition) ast.FieldList {
	fldList := make([]*ast.FieldDefinition, 0)
	for _, fld := range defn.Fields {
		if hasExternal(fld) && !isKeyField(fld, defn) {
			continue
		}
		fldList = append(fldList, fld)
	}
	return fldList
}

// externalAndNonKeyField returns true for those fields which have @external directive and
// are not @key fields and are not an argument to the @provides directive.
func externalAndNonKeyField(fld *ast.FieldDefinition, defn *ast.Definition, providesTypeMap map[string]bool) bool {
	return hasExternal(fld) && !isKeyField(fld, defn) && !providesTypeMap[fld.Name]
}

// buildCustomDirectiveForLambda returns custom directive for the given field to be used for @lambda
// The constructed @custom looks like this:
//
//	@custom(http: {
//	   url: "<graphql_lambda_url: a-fixed-pre-defined-url>",
//	   method: POST,
//	   body: "<all-the-args-for-a-query-or-mutation>/<all-the-scalar-fields-from-parent-type-for-a
//	   -@lambda-on-field>"
//	   mode: BATCH (set only if @lambda was on a non query/mutation field)
//	})
func buildCustomDirectiveForLambda(defn *ast.Definition, field *ast.FieldDefinition,
	lambdaDir *ast.Directive, ns uint64, skipInBodyTemplate func(f *ast.FieldDefinition) bool) *ast.
	Directive {
	comma := ""
	var bodyTemplate strings.Builder

	// this function appends a variable to the body template for @custom
	appendToBodyTemplate := func(varName string) {
		bodyTemplate.WriteString(comma)
		bodyTemplate.WriteString(varName)
		bodyTemplate.WriteString(": $")
		bodyTemplate.WriteString(varName)
		comma = ", "
	}

	// first let's construct the body template for the custom directive
	bodyTemplate.WriteString("{")
	if isQueryOrMutationType(defn) {
		// for queries and mutations we need to put their arguments in the body template
		for _, arg := range field.Arguments {
			appendToBodyTemplate(arg.Name)
		}
	} else {
		// For fields in other types, skip the ones in body template which have a @lambda or @custom
		// or are not scalar. The skipInBodyTemplate function is also used to check these
		// conditions, in case the field can't tell by itself.
		for _, f := range defn.Fields {
			if hasCustomOrLambda(f) || !isScalar(f.Type.Name()) || skipInBodyTemplate(f) {
				continue
			}
			appendToBodyTemplate(f.Name)
		}
	}
	bodyTemplate.WriteString("}")

	// build the children for http argument
	httpArgChildrens := []*ast.ChildValue{
		getChildValue(httpUrl, x.LambdaUrl(ns), ast.StringValue, lambdaDir.Position),
		getChildValue(httpMethod, http.MethodPost, ast.EnumValue, lambdaDir.Position),
		getChildValue(httpBody, bodyTemplate.String(), ast.StringValue, lambdaDir.Position),
	}
	if !isQueryOrMutationType(defn) {
		httpArgChildrens = append(httpArgChildrens,
			getChildValue(mode, BATCH, ast.EnumValue, lambdaDir.Position))
	}

	// build the custom directive
	return &ast.Directive{
		Name: customDirective,
		Arguments: []*ast.Argument{{
			Name: httpArg,
			Value: &ast.Value{
				Kind:     ast.ObjectValue,
				Children: httpArgChildrens,
				Position: lambdaDir.Position,
			},
			Position: lambdaDir.Position,
		}},
		Position: lambdaDir.Position,
	}
}

func getChildValue(name, raw string, kind ast.ValueKind, position *ast.Position) *ast.ChildValue {
	return &ast.ChildValue{
		Name:     name,
		Value:    &ast.Value{Raw: raw, Kind: kind, Position: position},
		Position: position,
	}
}

func lambdaOnMutateMappings(s *ast.Schema) map[string]bool {
	result := make(map[string]bool)
	for _, typ := range s.Types {
		dir := typ.Directives.ForName(lambdaOnMutateDirective)
		if dir == nil {
			continue
		}

		for _, arg := range dir.Arguments {
			value, _ := arg.Value.Value(nil)
			if val, ok := value.(bool); ok && val {
				result[arg.Name+typ.Name] = true
			}
		}
	}
	return result
}

// AsSchema wraps a github.com/dgraph-io/gqlparser/ast.Schema.
func AsSchema(s *ast.Schema, ns uint64) (Schema, error) {
	defineTenantDirective(s)
	customDirs, lambdaDirs := customAndLambdaMappings(s, ns)
	dgraphPredicate := dgraphMapping(s)
	sch := &schema{
		schema:             s,
		dgraphPredicate:    dgraphPredicate,
		typeNameAst:        typeMappings(s),
		customDirectives:   customDirs,
		lambdaDirectives:   lambdaDirs,
		lambdaOnMutate:     lambdaOnMutateMappings(s),
		requiresDirectives: requiresMappings(s),
		remoteResponse:     remoteResponseMapping(s),
		meta:               &metaInfo{}, // initialize with an empty metaInfo
	}
	sch.softVerbs = softVerbMapping(s)
	// A generated trash{X} or restore{X} is the update of the flag, and is told to the
	// same webhook as that update, as an update of the type: what listens for a record
	// going to the Trash (its history, the events built on it) hears of it whichever
	// way it was sent.
	for name, verb := range sch.softVerbs {
		if !verb.unit && sch.lambdaOnMutate["update"+verb.typeName] {
			sch.lambdaOnMutate[name] = true
		}
	}
	sch.mutatedType = mutatedTypeMapping(sch, dgraphPredicate)
	// Auth rules can't be effectively validated as part of the normal rules -
	// because they need the fully generated schema to be checked against.
	var err error
	if sch.discoveryQueries, err = discoveryQueries(sch); err != nil {
		return nil, err
	}
	sch.authRules, err = authRules(sch)
	if err != nil {
		return nil, err
	}

	return sch, nil
}

func responseName(f *ast.Field) string {
	if f.Alias == "" {
		return f.Name
	}
	return f.Alias
}

func (f *field) Name() string {
	return f.field.Name
}

func (f *field) Alias() string {
	return f.field.Alias
}

func (f *field) DgraphAlias() string {
	return f.field.ObjectDefinition.Name + "." + f.field.Alias
}

func (f *field) ResponseName() string {
	return responseName(f.field)
}

func (f *field) RemoteResponseName() string {
	remoteResponse := f.op.inSchema.remoteResponse[f.GetObjectName()][f.Name()]
	if remoteResponse == "" {
		return f.Name()
	}
	return remoteResponse
}

func (f *field) SetArgTo(arg string, val interface{}) {
	if f.arguments == nil {
		f.arguments = make(map[string]interface{})
	}
	f.arguments[arg] = val

	// If the argument doesn't exist, add it to the list. It is used later on to get
	// parameters. Value isn't required because it's fetched using the arguments map.
	argument := f.field.Arguments.ForName(arg)
	if argument == nil {
		f.field.Arguments = append(f.field.Arguments, &ast.Argument{Name: arg})
	}
}

func (f *field) IsAuthQuery() bool {
	return f.field.Arguments.ForName("dgraph.uid") != nil
}

func (f *field) IsAggregateField() bool {
	return strings.HasSuffix(f.Name(), "Aggregate") && f.Type().IsAggregateResult()
}

func (f *field) GqlErrorf(path []interface{}, message string, args ...interface{}) *x.GqlError {
	pathCopy := make([]interface{}, len(path))
	copy(pathCopy, path)
	return &x.GqlError{
		Message:   fmt.Sprintf(message, args...),
		Locations: []x.Location{f.Location()},
		Path:      pathCopy,
	}
}

func (f *field) MaxPathLength() int {
	childMax := 0
	for _, child := range f.SelectionSet() {
		d := child.MaxPathLength()
		if d > childMax {
			childMax = d
		}
	}
	if f.Type().ListType() != nil {
		// It's f: [...], so add a space for field name and
		// a space for the index into the list
		return 2 + childMax
	}

	return 1 + childMax
}

func (f *field) PreAllocatePathSlice() []interface{} {
	return make([]interface{}, 0, f.MaxPathLength())
}

func (f *field) NullValue() []byte {
	typ := f.Type()
	if typ.ListType() != nil {
		// We could choose to set this to null.  This is our decision, not
		// anything required by the GraphQL spec.
		//
		// However, if we query, for example, for a person's friends with
		// some restrictions, and there aren't any, is that really a case to
		// set this at null and error if the list is required?  What
		// about if a person has just been added and doesn't have any friends?
		// Doesn't seem right to add null and cause error propagation.
		//
		// Seems best if we pick [], rather than null, as the list value if
		// there's nothing in the Dgraph result.
		return JsonEmptyList
	}

	if typ.Nullable() {
		return JsonNull
	}

	// this is a non-nullable field, so return a nil slice to indicate that.
	return nil
}

func (f *field) NullResponse() []byte {
	val := f.NullValue()
	if val == nil {
		// this is a non-nullable field, so return a nil slice to indicate that.
		return nil
	}

	key := []byte(f.ResponseName())

	buf := make([]byte, 0, 5+len(key)+len(val)) // 5 = 2 + 2 + 1
	buf = append(buf, '{', '"')
	buf = append(buf, key...)
	buf = append(buf, '"', ':')
	buf = append(buf, val...)
	buf = append(buf, '}')

	// finally return a JSON like: {"fieldAlias":null}
	return buf
}

func (f *field) CompleteAlias(buf *bytes.Buffer) {
	x.Check2(buf.WriteRune('"'))
	x.Check2(buf.WriteString(f.ResponseName()))
	x.Check2(buf.WriteString(`":`))
}

func (f *field) GetAuthMeta() *authorization.AuthMeta {
	return f.op.inSchema.meta.authMeta
}

func (f *field) BypassAuth() bool {
	if f.field == nil || f.field.Definition == nil {
		return false
	}
	return f.field.Definition.Directives.ForName(bypassAuthDirective) != nil
}

func (f *field) BypassAuthIf() string {
	if f.field == nil || f.field.Definition == nil {
		return ""
	}
	dir := f.field.Definition.Directives.ForName(bypassAuthDirective)
	if dir == nil {
		return ""
	}
	if v := dir.Arguments.ForName("if"); v != nil && v.Value != nil {
		return strings.TrimSpace(v.Value.Raw)
	}
	return ""
}

func (f *field) BypassAuthExcept() []string {
	if f.field == nil || f.field.Definition == nil {
		return nil
	}
	dir := f.field.Definition.Directives.ForName(bypassAuthDirective)
	if dir == nil {
		return nil
	}
	v := dir.Arguments.ForName("except")
	if v == nil {
		return nil
	}
	var except []string
	for _, item := range v.Value.Children {
		except = append(except, item.Value.Raw)
	}
	return except
}

var bypassAuthPrograms sync.Map // map[string]*vm.Program

func evaluateBypassAuthCondition(targetTypeName string, exprStr string, authVariables map[string]interface{}) (res bool) {
	if exprStr == "" {
		return true
	}
	defer func() {
		if r := recover(); r != nil {
			res = false
		}
	}()

	var prog *vm.Program
	if cached, ok := bypassAuthPrograms.Load(exprStr); ok {
		prog = cached.(*vm.Program)
	} else {
		env := NewExprEvaluationContext(targetTypeName, map[string]interface{}{}, nil, nil, AuthCtx{}, "query")
		compiled, err := expr.Compile(exprStr, expr.Env(env.As()))
		if err != nil {
			return false
		}
		prog = compiled
		bypassAuthPrograms.Store(exprStr, prog)
	}

	authCtx := AuthCtx{
		AuthVariables: authVariables,
	}
	env := NewExprEvaluationContext(targetTypeName, nil, nil, nil, authCtx, "query")
	result, err := expr.Run(prog, env.As())
	if err != nil {
		return false
	}
	if b, ok := result.(bool); ok {
		return b
	}
	if result == nil {
		return false
	}
	return true
}

func (f *field) EvaluateBypassAuth(authVariables map[string]interface{}) bool {
	if f.field == nil || f.field.Definition == nil {
		return false
	}
	dir := f.field.Definition.Directives.ForName(bypassAuthDirective)
	if dir == nil {
		return false
	}
	cond := f.BypassAuthIf()
	if cond == "" {
		return true
	}
	targetTypeName := ""
	if f.Type() != nil {
		targetTypeName = f.Type().Name()
	}
	return evaluateBypassAuthCondition(targetTypeName, cond, authVariables)
}

func (f *field) LookupStrategy() string {
	if f.field == nil || f.field.Definition == nil {
		return ""
	}
	dir := f.field.Definition.Directives.ForName("search")
	if dir == nil {
		return ""
	}
	arg := dir.Arguments.ForName("strategy")
	if arg == nil || arg.Value == nil {
		return ""
	}
	return arg.Value.Raw
}

func (f *field) Arguments() map[string]interface{} {
	if f.arguments == nil {
		// Compute and cache the map first time this function is called for a field.
		f.arguments = f.field.ArgumentMap(f.op.vars)
		// use a deep-copy only if the request uses variables, as a variable could be shared by
		// multiple queries in a single request and internally in our code we may overwrite field
		// arguments which may result in the shared value being overwritten for all queries in a
		// request.
		if f.op.vars != nil {
			f.arguments = x.DeepCopyJsonMap(f.arguments)
		}
	}
	return f.arguments
}

func (f *field) ArgValue(name string) interface{} {
	return f.Arguments()[name]
}

func (f *field) IsArgListType(name string) bool {
	arg := f.field.Arguments.ForName(name)
	if arg == nil {
		return false
	}

	return arg.Value.ExpectedType.Elem != nil
}

func (f *field) Skip() bool {
	dir := f.field.Directives.ForName("skip")
	if dir == nil {
		return false
	}
	return dir.ArgumentMap(f.op.vars)["if"].(bool)
}

func (f *field) Include() bool {
	dir := f.field.Directives.ForName("include")
	if dir == nil {
		return true
	}
	return dir.ArgumentMap(f.op.vars)["if"].(bool)
}

func (f *field) SkipField(dgraphTypes []string, seenField map[string]bool) bool {
	if f.Skip() || !f.Include() {
		return true
	}
	// If typ is an abstract type, and typename is a concrete type, then we ignore fields which
	// aren't part of that concrete type. This would happen when multiple fragments (belonging
	// to different concrete types) are requested within a query for an abstract type.
	if !f.IncludeAbstractField(dgraphTypes) {
		return true
	}
	// if the field has already been seen at the current level, then we need to skip it.
	// Otherwise, mark it seen.
	if seenField[f.ResponseName()] {
		return true
	}
	seenField[f.ResponseName()] = true
	return false
}

func (f *field) Cascade() []string {
	dir := f.field.Directives.ForName(cascadeDirective)
	if dir == nil {
		return nil
	}
	fieldsVal, _ := dir.ArgumentMap(f.op.vars)[cascadeArg].([]interface{})
	if len(fieldsVal) == 0 {
		return []string{"__all__"}
	}

	fields := make([]string, 0)
	typ := f.Type()
	idField := typ.IDField()

	for _, value := range fieldsVal {
		if idField != nil && idField.Name() == value {
			fields = append(fields, "uid")
		} else {
			fields = append(fields, typ.DgraphPredicate(value.(string)))
		}

	}
	return fields
}

func toRequiredFieldDefs(requiredFieldNames map[string]bool, sibling *field) map[string]FieldDefinition {
	res := make(map[string]FieldDefinition, len(requiredFieldNames))
	parentType := &astType{
		typ:             &ast.Type{NamedType: sibling.field.ObjectDefinition.Name},
		inSchema:        sibling.op.inSchema,
		dgraphPredicate: sibling.op.inSchema.dgraphPredicate,
	}
	for rfName := range requiredFieldNames {
		fieldDef := parentType.Field(rfName)
		res[fieldDef.DgraphAlias()] = fieldDef
	}
	return res
}

func (f *field) ApolloRequiredFields() []string {
	return f.op.inSchema.requiresDirectives[f.GetObjectName()][f.Name()]
}

func (f *field) CustomRequiredFields() map[string]FieldDefinition {
	custom := f.op.inSchema.customDirectives[f.GetObjectName()][f.Name()]
	if custom == nil {
		return nil
	}

	httpArg := custom.Arguments.ForName(httpArg)
	if httpArg == nil {
		return nil
	}

	var rf map[string]bool
	bodyArg := httpArg.Value.Children.ForName(httpBody)
	graphqlArg := httpArg.Value.Children.ForName(httpGraphql)
	if bodyArg != nil {
		bodyTemplate := bodyArg.Raw
		_, rf, _ = parseBodyTemplate(bodyTemplate, graphqlArg == nil)
	}

	if rf == nil {
		rf = make(map[string]bool)
	}
	rawURL := httpArg.Value.Children.ForName(httpUrl).Raw
	// Error here should be nil as we should have parsed and validated the URL
	// already.
	u, _ := url.Parse(rawURL)
	// Parse variables from the path and query params.
	elems := strings.Split(u.Path, "/")
	for _, elem := range elems {
		if strings.HasPrefix(elem, "$") {
			rf[elem[1:]] = true
		}
	}
	for k := range u.Query() {
		val := u.Query().Get(k)
		if strings.HasPrefix(val, "$") {
			rf[val[1:]] = true
		}
	}

	if graphqlArg == nil {
		return toRequiredFieldDefs(rf, f)
	}
	modeVal := SINGLE
	modeArg := httpArg.Value.Children.ForName(mode)
	if modeArg != nil {
		modeVal = modeArg.Raw
	}

	if modeVal == SINGLE {
		// For BATCH mode, required args would have been parsed from the body above.
		var err error
		rf, err = parseRequiredArgsFromGQLRequest(graphqlArg.Raw)
		// This should not be returning an error since we should have validated this during schema
		// update.
		if err != nil {
			return nil
		}
	}
	return toRequiredFieldDefs(rf, f)
}

func (f *field) IsCustomHTTP() bool {
	custom := f.op.inSchema.customDirectives[f.GetObjectName()][f.Name()]
	if custom == nil {
		return false
	}

	return custom.Arguments.ForName(httpArg) != nil
}

func (f *field) HasPassiveSubscriptionSchema() bool {
	if f.op == nil || f.op.inSchema == nil || f.op.inSchema.schema == nil {
		return false
	}
	typ, ok := f.op.inSchema.schema.Types[f.GetObjectName()]
	if !ok {
		return false
	}
	fld := typ.Fields.ForName(f.Name())
	if fld == nil {
		return false
	}
	return fld.Directives.ForName("passiveSubscription") != nil
}

func (f *field) HasPassiveSubscriptionQuery() bool {
	if f.field == nil {
		return false
	}
	return f.field.Directives.ForName("passiveSubscription") != nil
}

func (f *field) HasCustomHTTPChild() bool {
	// let's see if we have already calculated whether this field has any custom http children
	if f.hasCustomHTTPChild != nil {
		return *(f.hasCustomHTTPChild)
	}
	// otherwise, we need to find out whether any descendents of this field have custom http
	selSet := f.SelectionSet()
	// this is a scalar field, so it can't even have a child => return false
	if len(selSet) == 0 {
		return false
	}
	// lets find if any direct child of this field has a @custom on it
	for _, fld := range selSet {
		if f.op.inSchema.customDirectives[fld.GetObjectName()][fld.Name()] != nil {
			f.hasCustomHTTPChild = &trueVal
			return true
		}
	}
	// if none of the direct child of this field have a @custom,
	// then lets see if any further descendents have @custom.
	for _, fld := range selSet {
		if fld.HasCustomHTTPChild() {
			f.hasCustomHTTPChild = &trueVal
			return true
		}
	}
	// if none of the descendents of this field have a @custom, return false
	f.hasCustomHTTPChild = &falseVal
	return false
}

func (f *field) HasLambdaDirective() bool {
	return f.op.inSchema.lambdaDirectives[f.GetObjectName()][f.Name()]
}

func (f *field) XIDArgs() map[string]string {
	xidToDgraphPredicate := make(map[string]string)
	passwordField := f.Type().PasswordField()

	args := f.field.Definition.Arguments
	if len(f.field.Definition.Arguments) == 0 {
		// For acl endpoints like getCurrentUser which redirects to getUser resolver, the field
		// definition doesn't change and hence we can't find the arguments for getUser. As a
		// fallback, we get the args from the query field arguments in that case.
		args = f.op.inSchema.schema.Query.Fields.ForName(f.Name()).Arguments
	}

	for _, arg := range args {
		if arg.Type.Name() != IDType && (passwordField == nil ||
			arg.Name != passwordField.Name()) {
			xidToDgraphPredicate[arg.Name] = f.Type().DgraphPredicate(arg.Name)
		}
	}
	return xidToDgraphPredicate
}

func (f *field) IDArgValue() (xids map[string]string, uid uint64, err error) {
	idField := f.Type().IDField()
	passwordField := f.Type().PasswordField()
	xidArgName := ""
	xids = make(map[string]string)
	// This method is only called for Get queries and check. These queries can accept ID, XID
	// or Password. Therefore the non ID and Password field is an XID.
	// TODO maybe there is a better way to do this.
	for _, arg := range f.field.Arguments {
		xidArgName = ""
		if (idField == nil || arg.Name != idField.Name()) &&
			(passwordField == nil || arg.Name != passwordField.Name()) &&
			(queryType(f.field.Name, nil) != SimilarByIdQuery ||
				(arg.Name != SimilarTopKArgName && arg.Name != SimilarByArgName &&
					arg.Name != SimilarEfArgName && arg.Name != SimilarDistanceThresholdArgName &&
					arg.Name != "filter")) {
			xidArgName = arg.Name
		}

		if xidArgName != "" {
			var ok bool
			var xidArgVal string
			switch v := f.ArgValue(xidArgName).(type) {
			case int64:
				xidArgVal = strconv.FormatInt(v, 10)
			case string:
				xidArgVal = v
			default:
				pos := f.field.GetPosition()
				if !ok {
					err = x.GqlErrorf("Argument (%s) of %s was not able to be parsed as a string",
						xidArgName, f.Name()).WithLocations(x.Location{Line: pos.Line, Column: pos.Column})
					return
				}
			}
			xids[xidArgName] = xidArgVal
		}
	}
	if idField == nil {
		return
	}

	idArg := f.ArgValue(idField.Name())
	if idArg != nil {
		id, ok := idArg.(string)
		var ierr error
		uid, ierr = strconv.ParseUint(id, 0, 64)

		if !ok || ierr != nil {
			pos := f.field.GetPosition()
			err = x.GqlErrorf("ID argument (%s) of %s was not able to be parsed", id, f.Name()).
				WithLocations(x.Location{Line: pos.Line, Column: pos.Column})
			return
		}
	}

	return
}

func (f *field) Type() Type {
	var t *ast.Type
	if f.field != nil && f.field.Definition != nil {
		t = f.field.Definition.Type
	} else {
		// If f is a field that isn't defined in the schema, then it would have nil definition.
		// This can happen in case if the incoming request contains a query/mutation that isn't
		// defined in the schema being served. Resolving such a query would report that no
		// suitable resolver was found.
		// TODO: Ideally, this case shouldn't happen as the query isn't defined in the schema,
		// so it should be rejected by query validation itself. But, somehow that is not happening.

		// In this case we are returning a nullable type named "__Undefined__" from here, instead
		// of returning nil, so that the rest of the code can continue to work. The type is
		// nullable so that if the request contained other valid queries, they should still get a
		// data response.
		t = &ast.Type{NamedType: "__Undefined__", NonNull: false}
	}

	return &astType{
		typ:             t,
		inSchema:        f.op.inSchema,
		dgraphPredicate: f.op.inSchema.dgraphPredicate,
	}
}

func isAbstractKind(kind ast.DefinitionKind) bool {
	return kind == ast.Interface || kind == ast.Union
}

func (f *field) AbstractType() bool {
	return isAbstractKind(f.op.inSchema.schema.Types[f.field.Definition.Type.Name()].Kind)
}

func (f *field) GetObjectName() string {
	return f.field.ObjectDefinition.Name
}

func (t *astType) IsInbuiltOrEnumType() bool {
	_, ok := inbuiltTypeToDgraph[t.Name()]
	return ok || (t.inSchema.schema.Types[t.Name()].Kind == ast.Enum)
}

func getCustomHTTPConfig(f *field, isQueryOrMutation bool) (*FieldHTTPConfig, error) {
	custom := f.op.inSchema.customDirectives[f.GetObjectName()][f.Name()]
	httpArg := custom.Arguments.ForName(httpArg)
	fconf := &FieldHTTPConfig{
		URL:    httpArg.Value.Children.ForName(httpUrl).Raw,
		Method: httpArg.Value.Children.ForName(httpMethod).Raw,
	}

	fconf.Mode = SINGLE
	op := httpArg.Value.Children.ForName(mode)
	if op != nil {
		fconf.Mode = op.Raw
	}

	// both body and graphql can't be present together
	bodyArg := httpArg.Value.Children.ForName(httpBody)
	graphqlArg := httpArg.Value.Children.ForName(httpGraphql)
	var bodyTemplate string
	if bodyArg != nil {
		bodyTemplate = bodyArg.Raw
	} else if graphqlArg != nil {
		bodyTemplate = `{ query: $query, variables: $variables }`
	}
	// bodyTemplate will be empty if there was no body or graphql, like the case of a simple GET req
	if bodyTemplate != "" {
		bt, _, err := parseBodyTemplate(bodyTemplate, true)
		if err != nil {
			return nil, err
		}
		fconf.Template = bt
	}

	fconf.ForwardHeaders = http.Header{}
	// set application/json as the default Content-Type
	fconf.ForwardHeaders.Set("Content-Type", "application/json")
	secretHeaders := httpArg.Value.Children.ForName("secretHeaders")
	if secretHeaders != nil {
		for _, h := range secretHeaders.Children {
			key := strings.Split(h.Value.Raw, ":")
			if len(key) == 1 {
				key = []string{h.Value.Raw, h.Value.Raw}
			}
			val := string(f.op.inSchema.meta.secrets[key[1]])
			fconf.ForwardHeaders.Set(key[0], val)
		}
	}

	forwardHeaders := httpArg.Value.Children.ForName("forwardHeaders")
	if forwardHeaders != nil {
		for _, h := range forwardHeaders.Children {
			key := strings.Split(h.Value.Raw, ":")
			if len(key) == 1 {
				key = []string{h.Value.Raw, h.Value.Raw}
			}
			reqHeaderVal := f.op.header.Get(key[1])
			fconf.ForwardHeaders.Set(key[0], reqHeaderVal)
		}
	}

	if graphqlArg != nil {
		queryDoc, gqlErr := parser.ParseQuery(&ast.Source{Input: graphqlArg.Raw})
		if gqlErr != nil {
			return nil, gqlErr
		}
		// queryDoc will always have only one operation with only one field
		qfield := queryDoc.Operations[0].SelectionSet[0].(*ast.Field)
		if fconf.Mode == BATCH {
			fconf.GraphqlBatchModeArgument = queryDoc.Operations[0].VariableDefinitions[0].Variable
		}
		fconf.RemoteGqlQueryName = qfield.Name
		buf := &bytes.Buffer{}
		buildGraphqlRequestFields(buf, f.field)
		remoteQuery := graphqlArg.Raw
		remoteQuery = remoteQuery[:strings.LastIndex(remoteQuery, "}")]
		remoteQuery = fmt.Sprintf("%s%s}", remoteQuery, buf.String())
		fconf.RemoteGqlQuery = remoteQuery
	}

	// if it is a query or mutation, substitute the vars in URL and Body here itself
	if isQueryOrMutation {
		var err error
		argMap := f.field.ArgumentMap(f.op.vars)
		var bodyVars map[string]interface{}
		// url params can exist only with body, and not with graphql
		if graphqlArg == nil {
			fconf.URL, err = SubstituteVarsInURL(fconf.URL, argMap)
			if err != nil {
				return nil, errors.Wrapf(err, "while substituting vars in URL")
			}
			bodyVars = argMap
		} else {
			bodyVars = make(map[string]interface{})
			bodyVars["query"] = fconf.RemoteGqlQuery
			bodyVars["variables"] = argMap
		}
		fconf.Template = SubstituteVarsInBody(fconf.Template, bodyVars)
	}
	return fconf, nil
}

func (f *field) CustomHTTPConfig() (*FieldHTTPConfig, error) {
	return getCustomHTTPConfig(f, false)
}

func (f *field) EnumValues() []string {
	typ := f.Type()
	def := f.op.inSchema.schema.Types[typ.Name()]
	res := make([]string, 0, len(def.EnumValues))
	for _, e := range def.EnumValues {
		res = append(res, e.Name)
	}
	return res
}

func (f *field) SelectionSet() (flds []Field) {
	for _, s := range f.field.SelectionSet {
		if fld, ok := s.(*ast.Field); ok {
			flds = append(flds, &field{
				field: fld,
				op:    f.op,
			})
		}
	}

	return
}

func (f *field) SelectionSetString() string {
	if f == nil || f.field == nil {
		return ""
	}
	var vars map[string]interface{}
	if f.op != nil {
		vars = f.op.vars
	}
	return formatSelectionSet(f.field.SelectionSet, vars)
}

func formatSelectionSet(selSet ast.SelectionSet, vars map[string]interface{}) string {
	if len(selSet) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("{\n")
	formatSelections(&sb, selSet, vars, 1)
	sb.WriteString("}")
	return sb.String()
}

func formatSelections(sb *strings.Builder, selSet ast.SelectionSet, vars map[string]interface{}, indent int) {
	indentStr := strings.Repeat("  ", indent)
	for _, s := range selSet {
		switch f := s.(type) {
		case *ast.Field:
			sb.WriteString(indentStr)
			if f.Alias != "" && f.Alias != f.Name {
				sb.WriteString(f.Alias)
				sb.WriteString(": ")
			}
			sb.WriteString(f.Name)
			if len(f.Arguments) > 0 {
				sb.WriteString("(")
				for i, arg := range f.Arguments {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString(arg.Name)
					sb.WriteString(": ")
					sb.WriteString(formatASTValue(arg.Value, vars))
				}
				sb.WriteString(")")
			}
			if len(f.SelectionSet) > 0 {
				sb.WriteString(" {\n")
				formatSelections(sb, f.SelectionSet, vars, indent+1)
				sb.WriteString(indentStr)
				sb.WriteString("}")
			}
			sb.WriteString("\n")
		case *ast.InlineFragment:
			sb.WriteString(indentStr)
			sb.WriteString("... on ")
			sb.WriteString(f.TypeCondition)
			sb.WriteString(" {\n")
			formatSelections(sb, f.SelectionSet, vars, indent+1)
			sb.WriteString(indentStr)
			sb.WriteString("}\n")
		case *ast.FragmentSpread:
			sb.WriteString(indentStr)
			sb.WriteString("...")
			sb.WriteString(f.Name)
			sb.WriteString("\n")
		}
	}
}

func formatASTValue(val *ast.Value, vars map[string]interface{}) string {
	if val == nil {
		return "null"
	}
	if !hasASTVariable(val) {
		return val.String()
	}
	if vars != nil {
		if evaluated, err := val.Value(vars); err == nil {
			return formatGoValueAsGraphQL(evaluated)
		}
	}
	return val.String()
}

func hasASTVariable(val *ast.Value) bool {
	if val == nil {
		return false
	}
	if val.Kind == ast.Variable {
		return true
	}
	for _, child := range val.Children {
		if hasASTVariable(child.Value) {
			return true
		}
	}
	return false
}

func formatGoValueAsGraphQL(v interface{}) string {
	if v == nil {
		return "null"
	}
	switch val := v.(type) {
	case string:
		b, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprintf("%q", val)
		}
		return string(b)
	case bool:
		if val {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(val)
	case int8, int16, int32, int64:
		return fmt.Sprintf("%d", val)
	case uint, uint8, uint16, uint32, uint64:
		return fmt.Sprintf("%d", val)
	case float32, float64:
		return fmt.Sprintf("%v", val)
	case map[string]interface{}:
		var sb strings.Builder
		sb.WriteString("{")
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(k)
			sb.WriteString(": ")
			sb.WriteString(formatGoValueAsGraphQL(val[k]))
		}
		sb.WriteString("}")
		return sb.String()
	case []interface{}:
		var sb strings.Builder
		sb.WriteString("[")
		for i, item := range val {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(formatGoValueAsGraphQL(item))
		}
		sb.WriteString("]")
		return sb.String()
	default:
		return fmt.Sprintf("%v", val)
	}
}

func (f *field) Location() x.Location {
	return x.Location{
		Line:   f.field.Position.Line,
		Column: f.field.Position.Column}
}

func (f *field) Operation() Operation {
	return f.op
}

func (f *field) DgraphPredicate() string {
	return f.op.inSchema.dgraphPredicate[f.field.ObjectDefinition.Name][f.Name()]
}

func (f *field) TypeName(dgraphTypes []string) string {
	for _, typ := range dgraphTypes {
		for _, origTyp := range f.op.inSchema.typeNameAst[typ] {
			if origTyp.Kind != ast.Object {
				continue
			}
			return origTyp.Name
		}

	}
	return f.GetObjectName()
}

func (f *field) IncludeAbstractField(dgraphTypes []string) bool {
	if len(dgraphTypes) == 0 {
		// dgraph.type is returned only for fields on abstract types, so if there is no dgraph.type
		// information, then it means this ia a field on a concrete object type
		return true
	}
	// Given a list of dgraph types, we query the schema and find the one which is an ast.Object
	// and not an Interface object.
	for _, typ := range dgraphTypes {
		for _, origTyp := range f.op.inSchema.typeNameAst[typ] {
			if origTyp.Kind == ast.Object {
				// For fields coming from fragments inside an abstract type, there are two cases:
				// * If the field is from an interface implemented by this object, and was fetched
				//	 not because of a fragment on this object, but because of a fragment on some
				//	 other object, then we don't need to include it.
				// * If the field was fetched because of a fragment on an interface, and that
				//	 interface is not one of the interfaces implemented by this object, then we
				//	 don't need to include it.
				fragType, ok := f.op.interfaceImplFragFields[f.field]
				if ok && fragType != origTyp.Name && !x.HasString(origTyp.Interfaces, fragType) {
					return false
				}

				// We include the field in response only if any of the following conditions hold:
				// * Field is __typename
				// * The field is of ID type: As ID maps to uid in dgraph, so it is not stored as an
				//	 edge, hence does not appear in f.op.inSchema.dgraphPredicate map. So, always
				//	 include the queried field if it is of ID type.
				// * If the field exists in the map corresponding to the object type
				_, ok = f.op.inSchema.dgraphPredicate[origTyp.Name][f.Name()]
				return ok || f.Type().Name() == IDType || f.Name() == Typename
			}
		}

	}
	return false
}

func (q *query) IsAuthQuery() bool {
	return (*field)(q).field.Arguments.ForName("dgraph.uid") != nil
}

func (q *query) IsAggregateField() bool {
	return (*field)(q).IsAggregateField()
}

func (q *query) GqlErrorf(path []interface{}, message string, args ...interface{}) *x.GqlError {
	return (*field)(q).GqlErrorf(path, message, args...)
}

func (q *query) MaxPathLength() int {
	return (*field)(q).MaxPathLength()
}

func (q *query) PreAllocatePathSlice() []interface{} {
	return (*field)(q).PreAllocatePathSlice()
}

func (q *query) NullValue() []byte {
	return (*field)(q).NullValue()
}

func (q *query) NullResponse() []byte {
	return (*field)(q).NullResponse()
}

func (q *query) CompleteAlias(buf *bytes.Buffer) {
	(*field)(q).CompleteAlias(buf)
}

func (q *query) GetAuthMeta() *authorization.AuthMeta {
	return (*field)(q).GetAuthMeta()
}

func (q *query) BypassAuth() bool {
	return (*field)(q).BypassAuth()
}

func (q *query) BypassAuthIf() string {
	return (*field)(q).BypassAuthIf()
}

func (q *query) BypassAuthExcept() []string {
	return (*field)(q).BypassAuthExcept()
}

func (q *query) EvaluateBypassAuth(authVariables map[string]interface{}) bool {
	return (*field)(q).EvaluateBypassAuth(authVariables)
}

func (q *query) LookupStrategy() string {
	return (*field)(q).LookupStrategy()
}

func (q *query) RepresentationsArg() (*EntityRepresentations, error) {
	representations, ok := q.ArgValue("representations").([]interface{})
	if !ok {
		return nil, fmt.Errorf("error parsing `representations` argument")
	}
	if len(representations) == 0 {
		return nil, fmt.Errorf("expecting at least one item in `representations` argument")
	}
	representation, ok := representations[0].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("error parsing %dth item in the `_representations` argument", 0)
	}
	typename, ok := representation[Typename].(string)
	if !ok {
		return nil, fmt.Errorf("unable to extract __typename from %dth item in the"+
			" `_representations` argument", 0)
	}
	typ := q.op.inSchema.schema.Types[typename]
	if typ == nil {
		return nil, fmt.Errorf("type %s not found in the schema", typename)
	}
	keyDir := typ.Directives.ForName(apolloKeyDirective)
	if keyDir == nil {
		return nil, fmt.Errorf("type %s doesn't have a key Directive", typename)
	}
	keyFldName := keyDir.Arguments[0].Value.Raw

	// initialize the struct to return
	entityReprs := &EntityRepresentations{
		TypeDefn: &astType{
			typ:             &ast.Type{NamedType: typename},
			inSchema:        q.op.inSchema,
			dgraphPredicate: q.op.inSchema.dgraphPredicate,
		},
		KeyVals:                make([]interface{}, 0, len(representations)),
		KeyValToRepresentation: make(map[string]map[string]interface{}),
	}
	entityReprs.KeyField = entityReprs.TypeDefn.Field(keyFldName)

	// iterate over all the representations and parse
	for i, rep := range representations {
		representation, ok = rep.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("error parsing %dth item in the `_representations` argument", i)
		}

		typename, ok = representation[Typename].(string)
		if !ok {
			return nil, fmt.Errorf("unable to extract __typename from %dth item in the"+
				" `_representations` argument", i)
		}
		if typename != entityReprs.TypeDefn.Name() {
			return nil, fmt.Errorf("expected only one unique typename in `_representations`"+
				" argument, got: [%s, %s]", entityReprs.TypeDefn.Name(), typename)
		}

		keyVal, ok := representation[keyFldName]
		if !ok {
			return nil, fmt.Errorf("unable to extract value for key field `%s` from %dth item in"+
				" the `_representations` argument", keyFldName, i)
		}
		entityReprs.KeyVals = append(entityReprs.KeyVals, keyVal)
		entityReprs.KeyValToRepresentation[fmt.Sprint(keyVal)] = representation
	}

	return entityReprs, nil
}

func (q *query) AuthFor(jwtVars map[string]interface{}) Query {
	// copy the template, so that multiple queries can run rewriting for the rule.
	return &query{
		field: (*field)(q).field,
		op: &operation{op: q.op.op,
			query:    q.op.query,
			doc:      q.op.doc,
			inSchema: q.op.inSchema,
			vars:     jwtVars,
		},
		sel: q.sel}
}

func (q *query) Rename(newName string) {
	q.field.Name = newName
}

func (q *query) Name() string {
	return (*field)(q).Name()
}

func (q *query) RemoteResponseName() string {
	return (*field)(q).RemoteResponseName()
}

func (q *query) Alias() string {
	return (*field)(q).Alias()
}

func (q *query) DgraphAlias() string {
	return q.Name()
}

func (q *query) SetArgTo(arg string, val interface{}) {
	(*field)(q).SetArgTo(arg, val)
}

// AsUnresolved returns q as a query that has not been resolved yet. A query computes
// its arguments once and keeps them, and the rewriter writes into what is kept (it takes
// the IDs and the memberTypes out of a filter as it uses them). So a query object is good
// for one resolution: resolved a second time it has lost part of its filter, and resolved
// twice at once the two writers meet in one map. A request that is answered from several
// namespaces resolves the same query in each, and gives each its own copy with this.
func AsUnresolved(q Query) Query {
	orig, ok := q.(*query)
	if !ok {
		return q
	}
	fresh := *orig
	fresh.arguments = nil
	fresh.hasCustomHTTPChild = nil
	return &fresh
}

func (q *query) Arguments() map[string]interface{} {
	return (*field)(q).Arguments()
}

func (q *query) ArgValue(name string) interface{} {
	return (*field)(q).ArgValue(name)
}

func (q *query) IsArgListType(name string) bool {
	return (*field)(q).IsArgListType(name)
}

func (q *query) Skip() bool {
	return false
}

func (q *query) Include() bool {
	return true
}

func (q *query) SkipField(dgraphTypes []string, seenField map[string]bool) bool {
	return (*field)(q).SkipField(dgraphTypes, seenField)
}

func (q *query) Cascade() []string {
	return (*field)(q).Cascade()
}

func (q *query) ApolloRequiredFields() []string {
	return (*field)(q).ApolloRequiredFields()
}

func (q *query) CustomRequiredFields() map[string]FieldDefinition {
	return (*field)(q).CustomRequiredFields()
}

func (q *query) IsCustomHTTP() bool {
	return (*field)(q).IsCustomHTTP()
}

func (q *query) HasCustomHTTPChild() bool {
	return (*field)(q).HasCustomHTTPChild()
}

func (q *query) HasLambdaDirective() bool {
	return (*field)(q).HasLambdaDirective()
}

func (q *query) HasPassiveSubscriptionSchema() bool {
	return (*field)(q).HasPassiveSubscriptionSchema()
}

func (q *query) HasPassiveSubscriptionQuery() bool {
	return (*field)(q).HasPassiveSubscriptionQuery()
}

func (q *query) IDArgValue() (map[string]string, uint64, error) {
	return (*field)(q).IDArgValue()
}

func (q *query) XIDArgs() map[string]string {
	return (*field)(q).XIDArgs()
}

func (q *query) Type() Type {
	return (*field)(q).Type()
}

func (q *query) SelectionSet() []Field {
	return (*field)(q).SelectionSet()
}

func (q *query) SelectionSetString() string {
	return (*field)(q).SelectionSetString()
}

func (q *query) Location() x.Location {
	return (*field)(q).Location()
}

func (q *query) ResponseName() string {
	return (*field)(q).ResponseName()
}

func (q *query) GetObjectName() string {
	return q.field.ObjectDefinition.Name
}

func (q *query) CustomHTTPConfig() (*FieldHTTPConfig, error) {
	return getCustomHTTPConfig((*field)(q), true)
}

func (q *query) EnumValues() []string {
	return nil
}

func (m *mutation) ConstructedFor() Type {
	return (*field)(m).ConstructedFor()
}

// In case the field f is of type <Type>Aggregate, the Type is retunred.
// In all other case the function returns the type of field f.
func (f *field) ConstructedFor() Type {
	if !f.IsAggregateField() {
		return f.Type()
	}

	// f has type of the form <SomeTypeName>AggregateResult
	fieldName := f.Type().Name()
	typeName := fieldName[:len(fieldName)-15]
	return &astType{
		typ: &ast.Type{
			NamedType: typeName,
		},
		inSchema:        f.op.inSchema,
		dgraphPredicate: f.op.inSchema.dgraphPredicate,
	}
}

func (q *query) ConstructedFor() Type {
	switch q.QueryType() {
	case AggregateQuery:
		// Return the concrete type by stripping the 15-character "AggregateResult" suffix.
		fieldName := q.Type().Name()
		typeName := fieldName[:len(fieldName)-15]
		return &astType{
			typ:             &ast.Type{NamedType: typeName},
			inSchema:        q.op.inSchema,
			dgraphPredicate: q.op.inSchema.dgraphPredicate,
		}
	case GroupByQuery:
		// Return the concrete type by stripping the 13-character "GroupByResult" suffix.
		fieldName := q.Type().Name()
		typeName := fieldName[:len(fieldName)-13]
		return &astType{
			typ:             &ast.Type{NamedType: typeName},
			inSchema:        q.op.inSchema,
			dgraphPredicate: q.op.inSchema.dgraphPredicate,
		}
	default:
		return q.Type()
	}
}

func (m *mutation) ConstructedForDgraphPredicate() string {
	return (*field)(m).ConstructedForDgraphPredicate()
}

func (q *query) ConstructedForDgraphPredicate() string {
	return (*field)(q).ConstructedForDgraphPredicate()
}

// In case, the field f is of type <Type>Aggregate it returns dgraph predicate of the Type.
// In all other cases it returns dgraph predicate of the field.
func (f *field) ConstructedForDgraphPredicate() string {
	if !f.IsAggregateField() {
		return f.DgraphPredicate()
	}
	// Remove last 9 characters of the field name.
	// Eg. to get "FieldName" from "FieldNameAggregate"
	fldName := f.Name()
	return f.op.inSchema.dgraphPredicate[f.field.ObjectDefinition.Name][fldName[:len(fldName)-9]]
}

func (m *mutation) DgraphPredicateForAggregateField() string {
	return (*field)(m).DgraphPredicateForAggregateField()
}

func (q *query) DgraphPredicateForAggregateField() string {
	return (*field)(q).DgraphPredicateForAggregateField()
}

// In case, the field f is of name <Name>Max / <Name>Min / <Name>Sum / <Name>Avg ,
// it returns corresponding dgraph predicate name.
// In all other cases it returns dgraph predicate of the field.
func (f *field) DgraphPredicateForAggregateField() string {
	aggregateFunctions := []string{"Max", "Min", "Sum", "Avg"}

	fldName := f.Name()
	var isAggregateFunction bool = false
	for _, function := range aggregateFunctions {
		if strings.HasSuffix(fldName, function) {
			isAggregateFunction = true
		}
	}
	if !isAggregateFunction {
		return f.DgraphPredicate()
	}
	// aggregateResultTypeName contains name of the type in which the aggregate field is defined.
	// It will be of the form <Type>AggregateResult or <Type>GroupByResult.
	// We need to obtain the base type name from either suffix.
	aggregateResultTypeName := f.field.ObjectDefinition.Name

	var mainTypeName string
	switch {
	case strings.HasSuffix(aggregateResultTypeName, "AggregateResult"):
		// Strip 15-character "AggregateResult" suffix.
		mainTypeName = aggregateResultTypeName[:len(aggregateResultTypeName)-15]
	case strings.HasSuffix(aggregateResultTypeName, "GroupByResult"):
		// Strip 13-character "GroupByResult" suffix.
		mainTypeName = aggregateResultTypeName[:len(aggregateResultTypeName)-13]
	default:
		// This is an extra precaution; the code should not normally reach here.
		return f.DgraphPredicate()
	}
	// Remove last 3 characters of the field name (all aggregate function suffixes have length 3).
	// Eg. to get "fieldName" from "fieldNameMax".
	return f.op.inSchema.dgraphPredicate[mainTypeName][fldName[:len(fldName)-3]]
}

func (q *query) QueryType() QueryType {
	return q.op.inSchema.queryTypeOf(q.Name())
}

func (q *query) DQLQuery() string {
	if customDir := q.op.inSchema.customDirectives["Query"][q.Name()]; customDir != nil {
		if dqlArgument := customDir.Arguments.ForName(dqlArg); dqlArgument != nil {
			return dqlArgument.Value.Raw
		}
	}
	return ""
}

// queryTypeOf returns the kind of the Query field name: a declared discovery query,
// or what its name and its @custom directive make it.
func (s *schema) queryTypeOf(name string) QueryType {
	if s.discoveryQueries[name] != nil {
		return DeclaredDiscoveryQuery
	}
	return queryType(name, s.customDirectives["Query"][name])
}

func queryType(name string, custom *ast.Directive) QueryType {
	switch {
	case custom != nil:
		if custom.Arguments.ForName(dqlArg) != nil {
			return DQLQuery
		}
		return HTTPQuery
	case name == "_entities":
		return EntitiesQuery
	case strings.HasPrefix(name, "get"):
		return GetQuery
	case name == "__schema" || name == "__type" || name == "__typename":
		return SchemaQuery
	case strings.HasPrefix(name, SimilarQueryPrefix) && strings.HasSuffix(name, SimilarByIdQuerySuffix):
		return SimilarByIdQuery
	case strings.HasPrefix(name, SimilarQueryPrefix) && strings.HasSuffix(name, SimilarByEmbeddingQuerySuffix):
		return SimilarByEmbeddingQuery
	case strings.HasPrefix(name, "query"):
		return FilterQuery
	case strings.HasPrefix(name, "check"):
		return PasswordQuery
	case strings.HasPrefix(name, "aggregate"):
		return AggregateQuery
	case strings.HasPrefix(name, "groupBy"):
		return GroupByQuery
	default:
		return NotSupportedQuery
	}
}

func (q *query) Operation() Operation {
	return (*field)(q).Operation()
}

func (q *query) DgraphPredicate() string {
	return (*field)(q).DgraphPredicate()
}

func (q *query) AbstractType() bool {
	return (*field)(q).AbstractType()
}

func (q *query) TypeName(dgraphTypes []string) string {
	return (*field)(q).TypeName(dgraphTypes)
}

func (q *query) IncludeAbstractField(dgraphTypes []string) bool {
	return (*field)(q).IncludeAbstractField(dgraphTypes)
}

func (m *mutation) Name() string {
	return (*field)(m).Name()
}

func (m *mutation) RemoteResponseName() string {
	return (*field)(m).RemoteResponseName()
}

func (m *mutation) Alias() string {
	return (*field)(m).Alias()
}

func (m *mutation) DgraphAlias() string {
	return m.Name()
}

func (m *mutation) SetArgTo(arg string, val interface{}) {
	(*field)(m).SetArgTo(arg, val)
}

func (m *mutation) IsArgListType(name string) bool {
	return (*field)(m).IsArgListType(name)
}

func (m *mutation) Arguments() map[string]interface{} {
	return (*field)(m).Arguments()
}

func (m *mutation) ArgValue(name string) interface{} {
	f := (*field)(m)
	if name == InputArgName {
		if v, ok := m.op.inSchema.softVerbs[m.Name()]; ok && !v.unit {
			return m.softVerbInput(v)
		}
	}
	return f.ArgValue(name)
}

// softVerbInput gives a trash{X} or restore{X} the input of the update it stands for:
// its filter, and a set of the flag. It is made once and kept with the mutation's
// arguments, so what the update pipeline writes into it (defaults, transforms) is seen
// by every later reader.
func (m *mutation) softVerbInput(v softVerb) map[string]interface{} {
	f := (*field)(m)
	args := f.Arguments()
	if inp, ok := args[InputArgName].(map[string]interface{}); ok {
		return inp
	}
	set := map[string]interface{}{}
	inp := map[string]interface{}{"set": set}
	if filter, ok := args["filter"]; ok {
		inp["filter"] = filter
	}
	if typ := m.MutatedType(); typ != nil {
		if cfg := typ.SoftDelete(); cfg != nil {
			set[cfg.Flag] = v.set
			if id, given := args[cfg.Unit]; v.set && cfg.Unit != "" && given && id != nil {
				if unit := typ.Field(cfg.Unit); unit != nil && unit.Type().IDField() != nil {
					set[cfg.Unit] = map[string]interface{}{unit.Type().IDField().Name(): id}
				}
			}
		}
	}
	args[InputArgName] = inp
	return inp
}

func (m *mutation) Skip() bool {
	return false
}

func (m *mutation) Include() bool {
	return true
}

func (m *mutation) SkipField(dgraphTypes []string, seenField map[string]bool) bool {
	return (*field)(m).SkipField(dgraphTypes, seenField)
}

func (m *mutation) Cascade() []string {
	return (*field)(m).Cascade()
}

func (m *mutation) ApolloRequiredFields() []string {
	return (*field)(m).ApolloRequiredFields()
}

func (m *mutation) CustomRequiredFields() map[string]FieldDefinition {
	return (*field)(m).CustomRequiredFields()
}

func (m *mutation) IsCustomHTTP() bool {
	return (*field)(m).IsCustomHTTP()
}

func (m *mutation) HasCustomHTTPChild() bool {
	return (*field)(m).HasCustomHTTPChild()
}

func (m *mutation) HasLambdaDirective() bool {
	return (*field)(m).HasLambdaDirective()
}

func (m *mutation) HasPassiveSubscriptionSchema() bool {
	return (*field)(m).HasPassiveSubscriptionSchema()
}

func (m *mutation) HasPassiveSubscriptionQuery() bool {
	return (*field)(m).HasPassiveSubscriptionQuery()
}

func (m *mutation) Type() Type {
	return (*field)(m).Type()
}

func (m *mutation) AbstractType() bool {
	return (*field)(m).AbstractType()
}

func (m *mutation) XIDArgs() map[string]string {
	return (*field)(m).XIDArgs()
}

func (m *mutation) IDArgValue() (map[string]string, uint64, error) {
	return (*field)(m).IDArgValue()
}

func (m *mutation) SelectionSet() []Field {
	return (*field)(m).SelectionSet()
}

func (m *mutation) SelectionSetString() string {
	return (*field)(m).SelectionSetString()
}

func (m *mutation) QueryField() Field {
	for _, f := range m.SelectionSet() {
		if f.Name() == NumUid || f.Name() == Typename || f.Name() == Msg {
			continue
		}
		// if @cascade was given on mutation itself, then it should get applied for the query which
		// gets executed to fetch the results of that mutation, so propagating it to the QueryField.
		if len(m.Cascade()) != 0 && len(f.Cascade()) == 0 {
			field := f.(*field).field
			field.Directives = append(
				field.Directives,
				&ast.Directive{Name: cascadeDirective, Definition: m.op.inSchema.schema.Directives[cascadeDirective]},
			)
		}
		return f
	}
	return nil
}

func (m *mutation) NumUidsField() Field {
	for _, f := range m.SelectionSet() {
		if f.Name() == NumUid {
			return f
		}
	}
	return nil
}

func (m *mutation) HasLambdaOnMutate() bool {
	return m.op.inSchema.lambdaOnMutate[m.Name()]
}

func (m *mutation) IsDryRun() bool {
	if m == nil || m.op == nil || m.op.op == nil {
		return false
	}
	dir := m.op.op.Directives.ForName(dryRunDirective)
	if dir == nil {
		return false
	}
	arg := dir.Arguments.ForName("enabled")
	if arg == nil {
		// When @dryRun is specified without arguments, enabled defaults to true
		// (explicit presence indicates the intent to dry run).
		return true
	}
	// Check variable reference if arg value is a variable
	if arg.Value != nil && arg.Value.Kind == ast.Variable {
		if val, ok := m.op.vars[arg.Value.Raw]; ok {
			if b, ok := val.(bool); ok {
				return b
			}
		}
	}
	if dir.Definition != nil {
		argMap := dir.ArgumentMap(m.op.vars)
		if val, ok := argMap["enabled"]; ok {
			if b, ok := val.(bool); ok {
				return b
			}
		}
	} else if arg.Value != nil {
		if arg.Value.Raw == "true" {
			return true
		}
		if arg.Value.Raw == "false" {
			return false
		}
	}
	return false
}

func (m *mutation) Location() x.Location {
	return (*field)(m).Location()
}

func (m *mutation) ResponseName() string {
	return (*field)(m).ResponseName()
}

// MutatedType returns the underlying type that gets mutated by m.
//
// It's not the same as the response type of m because mutations don't directly
// return what they mutate.  Mutations return a payload package that includes
// the actual node mutated as a field.
func (m *mutation) MutatedType() Type {
	// ATM there's a single field in the mutation payload.
	return m.op.inSchema.mutatedType[m.Name()]
}

func (m *mutation) CustomHTTPConfig() (*FieldHTTPConfig, error) {
	return getCustomHTTPConfig((*field)(m), true)
}

func (m *mutation) EnumValues() []string {
	return nil
}

func (m *mutation) GetObjectName() string {
	return m.field.ObjectDefinition.Name
}

func (m *mutation) MutationType() MutationType {
	return m.op.inSchema.mutationTypeOf(m.Name())
}

// mutationTypeOf gives the kind of a Mutation field of this schema. A generated trash{X}
// or restore{X} is an update.
func (s *schema) mutationTypeOf(name string) MutationType {
	if v, ok := s.softVerbs[name]; ok {
		if v.unit {
			return SoftSliceMutation
		}
		return UpdateMutation
	}
	return mutationType(name, s.customDirectives["Mutation"][name])
}

func mutationType(name string, custom *ast.Directive) MutationType {
	switch {
	case custom != nil:
		return HTTPMutation
	case strings.HasPrefix(name, "add"):
		return AddMutation
	case strings.HasPrefix(name, "update"):
		return UpdateMutation
	case strings.HasPrefix(name, "delete"):
		return DeleteMutation
	default:
		return NotSupportedMutation
	}
}

func (m *mutation) Operation() Operation {
	return (*field)(m).Operation()
}

func (m *mutation) DgraphPredicate() string {
	return (*field)(m).DgraphPredicate()
}

func (m *mutation) TypeName(dgraphTypes []string) string {
	return (*field)(m).TypeName(dgraphTypes)
}

func (m *mutation) IncludeAbstractField(dgraphTypes []string) bool {
	return (*field)(m).IncludeAbstractField(dgraphTypes)
}

func (m *mutation) IsAuthQuery() bool {
	return (*field)(m).field.Arguments.ForName("dgraph.uid") != nil
}

func (m *mutation) IsAggregateField() bool {
	return (*field)(m).IsAggregateField()
}

func (m *mutation) GqlErrorf(path []interface{}, message string, args ...interface{}) *x.GqlError {
	return (*field)(m).GqlErrorf(path, message, args...)
}

func (m *mutation) MaxPathLength() int {
	return (*field)(m).MaxPathLength()
}

func (m *mutation) PreAllocatePathSlice() []interface{} {
	return (*field)(m).PreAllocatePathSlice()
}

func (m *mutation) NullValue() []byte {
	return (*field)(m).NullValue()
}

func (m *mutation) NullResponse() []byte {
	return (*field)(m).NullResponse()
}

func (m *mutation) CompleteAlias(buf *bytes.Buffer) {
	(*field)(m).CompleteAlias(buf)
}

func (m *mutation) GetAuthMeta() *authorization.AuthMeta {
	return (*field)(m).GetAuthMeta()
}

func (m *mutation) BypassAuth() bool {
	return (*field)(m).BypassAuth()
}

func (m *mutation) BypassAuthIf() string {
	return (*field)(m).BypassAuthIf()
}

func (m *mutation) BypassAuthExcept() []string {
	return (*field)(m).BypassAuthExcept()
}

func (m *mutation) EvaluateBypassAuth(authVariables map[string]interface{}) bool {
	return (*field)(m).EvaluateBypassAuth(authVariables)
}

func (m *mutation) LookupStrategy() string {
	return (*field)(m).LookupStrategy()
}

func (t *astType) AuthRules() *TypeAuth {
	return t.inSchema.authRules[t.DgraphName()]
}

func (t *astType) IsGeo() bool {
	return t.Name() == "Point" || t.Name() == "Polygon" || t.Name() == "MultiPolygon"
}

func (t *astType) IsAggregateResult() bool {
	return strings.HasSuffix(t.Name(), "AggregateResult")
}

func (t *astType) Field(name string) FieldDefinition {
	def := t.inSchema.schema.Types[t.Name()]
	if def == nil {
		return nil
	}
	fieldDef := def.Fields.ForName(name)
	if fieldDef == nil && t.inSchema != nil && t.inSchema.meta != nil {
		fieldDef = t.inSchema.meta.QueryHiddenField(t.Name(), name)
	}
	if fieldDef == nil {
		return nil
	}
	return &fieldDefinition{
		fieldDef:        fieldDef,
		inSchema:        t.inSchema,
		dgraphPredicate: t.dgraphPredicate,
		parentType:      t,
	}
}

// implementorField returns a field that this interface does not declare but at
// least one type that implements it does. Used by @oldValue paths. Every such
// type must store the field under the same predicate and named type.
func (t *astType) implementorField(name string) FieldDefinition {
	def := t.inSchema.schema.Types[t.Name()]
	if def == nil || def.Kind != ast.Interface {
		return nil
	}
	var found FieldDefinition
	for _, impl := range t.inSchema.schema.PossibleTypes[t.Name()] {
		implType := &astType{
			inSchema:        t.inSchema,
			dgraphPredicate: t.dgraphPredicate,
			typ:             &ast.Type{NamedType: impl.Name},
		}
		fd := implType.Field(name)
		if fd == nil {
			continue
		}
		if found == nil {
			found = fd
			continue
		}
		if fd.DgraphPredicate() != found.DgraphPredicate() || fd.Type().Name() != found.Type().Name() {
			return nil
		}
	}
	return found
}

func (t *astType) Fields() []FieldDefinition {
	var result []FieldDefinition

	for _, fld := range t.inSchema.schema.Types[t.Name()].Fields {
		result = append(result,
			&fieldDefinition{
				fieldDef:        fld,
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
				parentType:      t,
			})
	}
	if t.inSchema != nil && t.inSchema.meta != nil {
		for _, fld := range t.inSchema.meta.QueryHiddenFields(t.Name()) {
			result = append(result,
				&fieldDefinition{
					fieldDef:        fld,
					inSchema:        t.inSchema,
					dgraphPredicate: t.dgraphPredicate,
					parentType:      t,
				})
		}
	}

	return result
}

// Sort the fields by their default evaluation order.
// This is useful for managing dependent fields while evaluating the default expressions.
func (t *astType) FieldsInDefaultValueEvaluationOrder(action string) []FieldDefinition {
	var defs []*fieldDefinition

	for _, fld := range t.inSchema.schema.Types[t.Name()].Fields {
		defs = append(defs,
			&fieldDefinition{
				fieldDef:        fld,
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
				parentType:      t,
			})
	}
	if t.inSchema != nil && t.inSchema.meta != nil {
		for _, fld := range t.inSchema.meta.QueryHiddenFields(t.Name()) {
			defs = append(defs,
				&fieldDefinition{
					fieldDef:        fld,
					inSchema:        t.inSchema,
					dgraphPredicate: t.dgraphPredicate,
					parentType:      t,
				})
		}
	}

	// It returns true if the element at index i should come before the element at index j.
	sort.Slice(defs, func(i, j int) bool {
		return defs[i].getDefaultValueEvaluationOrder(action) < defs[j].getDefaultValueEvaluationOrder(action)
	})

	var result []FieldDefinition
	for _, d := range defs {
		result = append(result, d)
	}

	return result
}

// Sort the fields by their transform evaluation order.
// This is useful for managing dependent fields while evaluating the transform expressions
// (e.g. field B's transform reads the already-transformed value of field A).
func (t *astType) FieldsInTransformEvaluationOrder(action string) []FieldDefinition {
	var defs []*fieldDefinition

	for _, fld := range t.inSchema.schema.Types[t.Name()].Fields {
		defs = append(defs,
			&fieldDefinition{
				fieldDef:        fld,
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
				parentType:      t,
			})
	}
	if t.inSchema != nil && t.inSchema.meta != nil {
		for _, fld := range t.inSchema.meta.QueryHiddenFields(t.Name()) {
			defs = append(defs,
				&fieldDefinition{
					fieldDef:        fld,
					inSchema:        t.inSchema,
					dgraphPredicate: t.dgraphPredicate,
					parentType:      t,
				})
		}
	}

	// It returns true if the element at index i should come before the element at index j.
	sort.Slice(defs, func(i, j int) bool {
		return defs[i].getTransformValueEvaluationOrder(action) < defs[j].getTransformValueEvaluationOrder(action)
	})

	var result []FieldDefinition
	for _, d := range defs {
		result = append(result, d)
	}

	return result
}

// OldValueSelection describes a field (and optionally its sub-fields) that must be
// pre-fetched before a mutation to capture the "old value". SubFields is non-nil
// when this is an edge field with a nested selection specified via the `fields`
// argument of @oldValue.
// First and Sort, when set, are applied to the DQL query node for this edge
// so that only the first N entries (optionally ordered) are pre-fetched.
// IsUID is true when the field is an ID (type: ID!) field, which maps to Dgraph's
// uid rather than a stored predicate. The DQL generator emits `id : uid` so that
// the result is keyed by the GraphQL field name instead of the internal "uid" key.
type OldValueSelection struct {
	DgraphPredicate string
	SubFields       map[string]*OldValueSelection
	First           int    // 0 = no limit
	Sort            string // Dgraph predicate to order by; prefix with "-" for descending
	// IsUID is true for ID (type: ID!) fields, which map to Dgraph's uid.
	IsUID bool
}

// GetOldValueFieldsForQuery returns a tree of OldValueSelection descriptors for
// all fields on this type that carry @oldValue. Scalar fields produce a leaf
// entry; edge fields with @oldValue(fields:[...]) produce a nested tree built
// from the dot-separated path list via buildSelectionTree.
// CascadeDeleteFieldConfig holds the resolved configuration from a @cascadeDelete directive.
type CascadeDeleteFieldConfig struct {
	Enabled           bool
	OnlyIfOrphan      bool
	OnlyIfOrphanScope string // "type" (default) or "all"
	Filter            string // CEL expression
	Depth             int    // -1 = unlimited
	AuthMode          string // "skip" (default), "enforce", or "filter"
	// Soft marks the edge as ownership for soft delete: the child is flagged with
	// its owner (soft_delete.go). A delete of the owner still cascades as usual.
	Soft bool
	// RefuseIf is a filter on the child, for an owned edge: a soft delete of the owner
	// is refused while a live child matches it. RefuseReason is what the caller is told.
	RefuseIf     map[string]interface{}
	RefuseReason string
}

// CascadeDeleteConfig returns the parsed @cascadeDelete directive config for this field,
// or nil if the field does not have @cascadeDelete (checked on the field itself and,
// if absent, on any interface the parent type implements).
func (fd *fieldDefinition) CascadeDeleteConfig() *CascadeDeleteFieldConfig {
	if fd.fieldDef == nil {
		return nil
	}
	dir := fd.fieldDef.Directives.ForName(cascadeDeleteDirective)
	// If the field's own definition doesn't carry the directive, look for it on
	// any interface that the parent type implements.
	if dir == nil && fd.parentType != nil {
		for _, ifaceName := range fd.parentType.Interfaces() {
			ifaceDef := fd.inSchema.schema.Types[ifaceName]
			if ifaceDef == nil {
				continue
			}
			ifaceField := ifaceDef.Fields.ForName(fd.fieldDef.Name)
			if ifaceField != nil {
				if ifaceDir := ifaceField.Directives.ForName(cascadeDeleteDirective); ifaceDir != nil {
					dir = ifaceDir
					break
				}
			}
		}
	}
	if dir == nil {
		return nil
	}
	cfg := &CascadeDeleteFieldConfig{Enabled: true, Depth: -1}

	if arg := dir.Arguments.ForName("onlyIfOrphan"); arg != nil && arg.Value.Raw == "true" {
		cfg.OnlyIfOrphan = true
	}
	if arg := dir.Arguments.ForName("onlyIfOrphanScope"); arg != nil && arg.Value.Raw != "" {
		cfg.OnlyIfOrphanScope = arg.Value.Raw
	} else {
		cfg.OnlyIfOrphanScope = "type"
	}
	if arg := dir.Arguments.ForName("filter"); arg != nil && arg.Value.Raw != "" {
		cfg.Filter = arg.Value.Raw
	}
	if arg := dir.Arguments.ForName("depth"); arg != nil && arg.Value.Raw != "" {
		d, err := strconv.Atoi(arg.Value.Raw)
		if err == nil {
			cfg.Depth = d
		}
	}
	if arg := dir.Arguments.ForName("authMode"); arg != nil && arg.Value.Raw != "" {
		cfg.AuthMode = arg.Value.Raw
	} else {
		cfg.AuthMode = "skip"
	}
	if arg := dir.Arguments.ForName("soft"); arg != nil && arg.Value.Raw == "true" {
		cfg.Soft = true
	}
	if arg := dir.Arguments.ForName("refuseIf"); arg != nil && arg.Value.Raw != "" {
		// checked when the schema is loaded (softCascadeFieldErrors)
		cfg.RefuseIf, _ = parseFilterLiteral(arg.Value.Raw)
	}
	if arg := dir.Arguments.ForName("refuseReason"); arg != nil {
		cfg.RefuseReason = arg.Value.Raw
	}
	return cfg
}

// CascadeDeleteFields returns all fields on this type that carry @cascadeDelete,
// including fields inherited from implemented interfaces.
//
// Note: t.Fields() returns ALL fields including interface-inherited ones — expandSchema()
// in gqlschema.go copies interface fields into each implementing type's defn.Fields at
// schema-load time. The explicit interface walk below is therefore a safety net for any
// field whose @cascadeDelete directive lives only on the interface definition and was not
// overridden on the concrete type (preserving correct DgraphAlias resolution).
//
// Interface-sourced fields use the INTERFACE's fieldDefinition as parentType so
// DgraphAlias() produces "InterfaceName.fieldName", matching the Dgraph predicate.
func (t *astType) CascadeDeleteFields() []FieldDefinition {
	var result []FieldDefinition
	seen := make(map[string]bool)
	typeDef := t.inSchema.schema.Types[t.Name()]
	if typeDef == nil {
		return result
	}

	// 1. Explicitly declared fields on the concrete type (includes interface-inherited
	// fields copied in by expandSchema).
	for _, fd := range typeDef.Fields {
		if fd.Directives.ForName(cascadeDeleteDirective) != nil {
			seen[fd.Name] = true
			result = append(result, &fieldDefinition{
				fieldDef:        fd,
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
				parentType:      t,
			})
		}
	}

	// 2. Safety net: walk each interface's own field list in case the directive is
	// only on the interface definition and the copy in step 1 didn't carry it.
	for _, ifaceName := range typeDef.Interfaces {
		ifaceDef := t.inSchema.schema.Types[ifaceName]
		if ifaceDef == nil {
			continue
		}
		for _, ifaceField := range ifaceDef.Fields {
			if seen[ifaceField.Name] {
				continue
			}
			if ifaceField.Directives.ForName(cascadeDeleteDirective) != nil {
				seen[ifaceField.Name] = true
				ifaceType := &astType{
					typ:             &ast.Type{NamedType: ifaceName},
					inSchema:        t.inSchema,
					dgraphPredicate: t.dgraphPredicate,
				}
				result = append(result, &fieldDefinition{
					fieldDef:        ifaceField,
					inSchema:        t.inSchema,
					dgraphPredicate: t.dgraphPredicate,
					parentType:      ifaceType,
				})
			}
		}
	}

	return result
}

// PostValidateConfig holds the resolved configuration from a type-level @postValidate
// directive for a specific mutation action ("add" or "update").
type PostValidateConfig struct {
	// Expr is the CEL expression to evaluate. The expression receives the variables:
	//   nodes  - list of {uid, before, after} maps for the mutated nodes
	//   auth   - JWT auth variables
	//   action - "add" or "update"
	Expr string
	// Reason is the error message to surface when the expression evaluates to false.
	Reason string
}

func (t *astType) GetOldValueFieldsForQuery() map[string]*OldValueSelection {
	result := make(map[string]*OldValueSelection)
	for _, field := range t.Fields() {
		if !field.HasOldValueDirective() {
			continue
		}
		// ID fields (type: ID!) map to Dgraph's uid, which has no stored predicate
		// entry in the dgraphPredicate map (the map entry is intentionally absent).
		// Emit IsUID:true so the DQL generator produces `id : uid` — aliasing the
		// built-in uid to the GraphQL field name, making before.owner.id accessible.
		if field.IsID() {
			result[field.Name()] = &OldValueSelection{IsUID: true}
			continue
		}
		sel := &OldValueSelection{
			DgraphPredicate: field.DgraphPredicate(),
			First:           field.OldValueFirst(),
			Sort:            field.OldValueSort(),
		}
		paths := field.OldValueFields()
		if len(paths) > 0 {
			sel.SubFields = buildSelectionTree(field.Type(), paths)
		}
		result[field.Name()] = sel
	}
	return result
}

// parsePostValidateObject extracts a PostValidateConfig from an ObjectValue node.
// If the object does not specify a reason, defaultReason is used.
func parsePostValidateObject(val *ast.Value, defaultReason string) *PostValidateConfig {
	if val == nil || val.Kind != ast.ObjectValue {
		return nil
	}
	exprChild := val.Children.ForName("expr")
	if exprChild == nil || exprChild.Raw == "" {
		return nil
	}
	reason := defaultReason
	if reasonChild := val.Children.ForName("reason"); reasonChild != nil && reasonChild.Raw != "" {
		reason = reasonChild.Raw
	}
	return &PostValidateConfig{
		Expr:   exprChild.Raw,
		Reason: reason,
	}
}

// parsePostValidateListOrObject extracts configs from an argument that may be either
// a ListValue (e.g. [{ expr: ... }, ...]) or an ObjectValue (e.g. { expr: ... }).
func parsePostValidateListOrObject(arg *ast.Argument, defaultReason string) []*PostValidateConfig {
	if arg == nil || arg.Value == nil {
		return nil
	}
	var configs []*PostValidateConfig
	switch arg.Value.Kind {
	case ast.ListValue:
		for _, child := range arg.Value.Children {
			if child.Value != nil {
				if cfg := parsePostValidateObject(child.Value, defaultReason); cfg != nil {
					configs = append(configs, cfg)
				}
			}
		}
	case ast.ObjectValue:
		if cfg := parsePostValidateObject(arg.Value, defaultReason); cfg != nil {
			configs = append(configs, cfg)
		}
	}
	return configs
}

// parsePostValidateDirective extracts all applicable @postValidate configurations
// for the given mutation action ("add" or "update"). Operation-specific arguments
// (add or update) take precedence over root-level arguments (rules or expr).
func parsePostValidateDirective(dir *ast.Directive, action string) []*PostValidateConfig {
	if dir == nil {
		return nil
	}

	defaultReason := ""
	if rootReason := dir.Arguments.ForName("reason"); rootReason != nil && rootReason.Value.Raw != "" {
		defaultReason = rootReason.Value.Raw
	}

	// 1. Operation-specific argument ("add" or "update") takes precedence.
	if opArg := dir.Arguments.ForName(action); opArg != nil {
		if opConfigs := parsePostValidateListOrObject(opArg, defaultReason); len(opConfigs) > 0 {
			return opConfigs
		}
	}
	// A trash or a restore is held only to the rules declared for it (soft_delete.go).
	if isSoftVerbAction(action) {
		return nil
	}

	// 2. Root-level arguments apply if no operation-specific config was found.
	var configs []*PostValidateConfig
	seenExprs := make(map[string]bool)

	// 2a. root rules: [DgraphPostValidate]
	if rulesArg := dir.Arguments.ForName("rules"); rulesArg != nil {
		for _, cfg := range parsePostValidateListOrObject(rulesArg, defaultReason) {
			if !seenExprs[cfg.Expr] {
				configs = append(configs, cfg)
				seenExprs[cfg.Expr] = true
			}
		}
	}

	// 2b. root expr: String
	if rootExpr := dir.Arguments.ForName("expr"); rootExpr != nil && rootExpr.Value.Raw != "" {
		if !seenExprs[rootExpr.Value.Raw] {
			configs = append(configs, &PostValidateConfig{
				Expr:   rootExpr.Value.Raw,
				Reason: defaultReason,
			})
			seenExprs[rootExpr.Value.Raw] = true
		}
	}

	return configs
}

// PostValidateConfigs returns all applicable @postValidate configurations for the
// given mutation action ("add" or "update"). It checks the type's own @postValidate
// directive first, followed by any @postValidate directives declared on interfaces
// that the type implements.
func (t *astType) PostValidateConfigs(action string) []*PostValidateConfig {
	typeDef := t.inSchema.schema.Types[t.Name()]
	if typeDef == nil {
		return nil
	}

	var configs []*PostValidateConfig
	seenExprs := make(map[string]bool)

	// 1. Direct type directive
	for _, cfg := range parsePostValidateDirective(typeDef.Directives.ForName(postValidateDirective), action) {
		if !seenExprs[cfg.Expr] {
			configs = append(configs, cfg)
			seenExprs[cfg.Expr] = true
		}
	}

	// 2. Directives inherited from implemented interfaces
	for _, ifaceName := range typeDef.Interfaces {
		if ifaceDef := t.inSchema.schema.Types[ifaceName]; ifaceDef != nil {
			for _, cfg := range parsePostValidateDirective(ifaceDef.Directives.ForName(postValidateDirective), action) {
				if !seenExprs[cfg.Expr] {
					configs = append(configs, cfg)
					seenExprs[cfg.Expr] = true
				}
			}
		}
	}

	return configs
}

// ReferenceScope is one @referenceScope rule, resolved to Dgraph predicates: walking
// Edges from a record and reading Value must give the caller's Claim.
type ReferenceScope struct {
	Claim string
	Edges []string
	Value string
}

// tenantOf returns the name of the type marked @tenant in sch, or "".
func tenantOf(sch *ast.Schema) string {
	if sch == nil {
		return ""
	}
	name := ""
	for _, def := range sch.Types {
		if def.Kind == ast.Object && def.Directives.ForName(tenantDirective) != nil &&
			(name == "" || def.Name < name) {
			// validation allows one; the least name keeps this stable if it is ever bypassed
			name = def.Name
		}
	}
	return name
}

// holdsGrants reports whether def, or an interface it implements, is marked @grants.
func holdsGrants(sch *ast.Schema, def *ast.Definition) bool {
	if sch == nil || def == nil {
		return false
	}
	if def.Directives.ForName(grantsDirective) != nil {
		return true
	}
	for _, name := range def.Interfaces {
		if i := sch.Types[name]; i != nil && i.Directives.ForName(grantsDirective) != nil {
			return true
		}
	}
	return false
}

func (s *schema) Tenant() string {
	if s == nil {
		return ""
	}
	return tenantOf(s.schema)
}

func (s *schema) TenantType() Type {
	name := s.Tenant()
	if name == "" {
		return nil
	}
	return &astType{
		typ:             &ast.Type{NamedType: name},
		inSchema:        s,
		dgraphPredicate: s.dgraphPredicate,
	}
}

func (s *schema) tenantArg(name string) string {
	if s == nil || s.schema == nil {
		return ""
	}
	def := s.schema.Types[tenantOf(s.schema)]
	if def == nil {
		return ""
	}
	return tenantArg(def.Directives.ForName(tenantDirective), name)
}

func (s *schema) PlaneOf(typeName string) string {
	if s == nil || s.schema == nil {
		return PlaneTenant
	}
	return planeOf(s.schema, s.schema.Types[typeName])
}

func (s *schema) TenantClaim() string { return s.tenantArg("claim") }

func (s *schema) TenantNameField() string { return s.tenantArg("name") }

func (s *schema) TenantDirective() string { return s.tenantArg("directive") }

// TenantSelectionArg is the one argument of the directive an operation names a tenant
// with: the tenant's name, or its ID.
const TenantSelectionArg = "id"

// defineTenantDirective gives the schema the directive its tenant type names
// (@tenant(directive: "...")): one for an operation, with the one argument. It is
// defined as the schema is loaded, so its name is the schema's and not the engine's.
func defineTenantDirective(s *ast.Schema) {
	def := s.Types[tenantOf(s)]
	if def == nil {
		return
	}
	name := tenantArg(def.Directives.ForName(tenantDirective), "directive")
	if name == "" || s.Directives[name] != nil {
		return
	}
	s.Directives[name] = &ast.DirectiveDefinition{
		Name: name,
		Description: "Names the " + def.Name + " the operation acts in, by its name or by its ID. " +
			"It stands where the token names none, and must agree with a token that names one.",
		Arguments: ast.ArgumentDefinitionList{{
			Name: TenantSelectionArg,
			Type: ast.NamedType("String", nil),
		}},
		Locations: []ast.DirectiveLocation{ast.LocationQuery, ast.LocationMutation, ast.LocationSubscription},
	}
}

func (s *schema) TenantDiscovery() []string {
	if s == nil || s.schema == nil {
		return nil
	}
	def := s.schema.Types[tenantOf(s.schema)]
	if def == nil {
		return nil
	}
	return tenantDiscovery(def.Directives.ForName(tenantDirective))
}

// DiscoveryField is a field marked @foundBy: a caller whose token carries Claim is
// found in the tenants that hold a record with that value under Predicate.
type DiscoveryField struct {
	Type, Field, Predicate, Claim string
}

func (s *schema) DiscoveryFields() []DiscoveryField {
	if s == nil || s.schema == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []DiscoveryField
	for _, def := range s.schema.Types {
		if def.BuiltIn || (def.Kind != ast.Object && def.Kind != ast.Interface) {
			continue
		}
		for _, f := range def.Fields {
			dir := f.Directives.ForName(foundByDirective)
			if dir == nil {
				continue
			}
			claim := ""
			if a := dir.Arguments.ForName("claim"); a != nil && a.Value != nil {
				claim = a.Value.Raw
			}
			pred := s.dgraphPredicate[def.Name][f.Name]
			if claim == "" || pred == "" || seen[pred+"\x00"+claim] {
				continue // a field an implementing type inherits is the interface's predicate
			}
			seen[pred+"\x00"+claim] = true
			// the type that declares the field is the one its predicate is named for:
			// the interface, for a field its implementing types inherit
			owner := def.Name
			if i := strings.Index(pred, "."); i > 0 && s.schema.Types[pred[:i]] != nil {
				owner = pred[:i]
			}
			out = append(out, DiscoveryField{Type: owner, Field: f.Name, Predicate: pred, Claim: claim})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Predicate != out[j].Predicate {
			return out[i].Predicate < out[j].Predicate
		}
		return out[i].Claim < out[j].Claim
	})
	return out
}

func (s *schema) GrantHolders() []string {
	if s == nil || s.schema == nil {
		return nil
	}
	var defs []*ast.Definition
	for _, def := range s.schema.Types {
		if def.Kind == ast.Object && !def.BuiltIn && holdsGrants(s.schema, def) {
			defs = append(defs, def)
		}
	}
	line := func(d *ast.Definition) int {
		if d.Position == nil {
			return 0
		}
		return d.Position.Line
	}
	sort.Slice(defs, func(i, j int) bool {
		if line(defs[i]) != line(defs[j]) {
			return line(defs[i]) < line(defs[j])
		}
		return defs[i].Name < defs[j].Name
	})
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		names = append(names, def.Name)
	}
	return names
}

func (t *astType) definition() (*ast.Schema, *ast.Definition) {
	if t == nil || t.typ == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return nil, nil
	}
	return t.inSchema.schema, t.inSchema.schema.Types[t.typ.Name()]
}

// tenantLevelRules returns the text of every rule written under @access in sch.
func tenantLevelRules(sch *ast.Schema) map[string]bool {
	out := make(map[string]bool)
	if sch == nil {
		return out
	}
	for _, def := range sch.Types {
		if def.Directives.ForName(accessDirective) == nil {
			continue
		}
		for _, rule := range accessRuleTexts(def) {
			out[rule] = true
		}
	}
	return out
}

func (t *astType) TenantLevel(rule *RuleNode) bool {
	if t == nil || t.inSchema == nil || rule == nil || rule.RuleTemplate == "" {
		return false
	}
	s := t.inSchema
	s.tenantLevelOnce.Do(func() { s.tenantLevel = tenantLevelRules(s.schema) })
	return s.tenantLevel[rule.RuleTemplate]
}

func (t *astType) Plane() string {
	sch, def := t.definition()
	return planeOf(sch, def)
}

func (t *astType) PlaneOfType(typeName string) string {
	sch, _ := t.definition()
	if sch == nil {
		return PlaneTenant
	}
	return planeOf(sch, sch.Types[typeName])
}

func (t *astType) IsTenant() bool {
	_, def := t.definition()
	return def != nil && def.Kind == ast.Object && def.Directives.ForName(tenantDirective) != nil
}

func (t *astType) HoldsGrants() bool {
	sch, def := t.definition()
	return holdsGrants(sch, def)
}

func (t *astType) Tenant() string {
	sch, _ := t.definition()
	return tenantOf(sch)
}

// ReferenceScopes returns the @referenceScope rules that apply to t. A type takes its
// own rule and those of the interfaces it implements, and a record meets them when it
// meets any one. An interface or a union takes the rules of every type it can be; the
// types that have none are returned by name, so that their records are let through.
func (t *astType) ReferenceScopes() ([]ReferenceScope, []string) {
	if t == nil || t.typ == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return nil, nil
	}
	sch := t.inSchema.schema
	def := sch.Types[t.typ.Name()]
	if def == nil {
		return nil, nil
	}
	defs := []*ast.Definition{def}
	if def.Kind == ast.Interface || def.Kind == ast.Union {
		defs = sch.PossibleTypes[def.Name]
	}
	var scopes []ReferenceScope
	var unscoped []string
	seen := make(map[string]bool)
	for _, d := range defs {
		found := false
		for _, name := range append([]string{d.Name}, d.Interfaces...) {
			holder := sch.Types[name]
			if holder == nil {
				continue
			}
			dir := holder.Directives.ForName(referenceScopeDirective)
			if dir == nil {
				continue
			}
			scope, ok := t.resolveReferenceScope(holder, dir)
			if !ok {
				continue
			}
			found = true
			key := scope.Claim + "\x00" + strings.Join(scope.Edges, "\x00") + "\x00" + scope.Value
			if !seen[key] {
				seen[key] = true
				scopes = append(scopes, scope)
			}
		}
		if !found {
			name := typeName(d)
			if name == "" {
				name = d.Name
			}
			unscoped = append(unscoped, name)
		}
	}
	if len(scopes) == 0 {
		return nil, nil
	}
	return scopes, unscoped
}

func (t *astType) resolveReferenceScope(holder *ast.Definition, dir *ast.Directive) (ReferenceScope, bool) {
	var scope ReferenceScope
	claim, path := dir.Arguments.ForName("claim"), dir.Arguments.ForName("path")
	if claim == nil || path == nil || claim.Value == nil || path.Value == nil {
		return scope, false
	}
	scope.Claim = claim.Value.Raw
	cur := holder
	segments := strings.Split(path.Value.Raw, ".")
	for i, seg := range segments {
		fd := cur.Fields.ForName(seg)
		if fd == nil {
			return scope, false
		}
		pred := (&astType{typ: &ast.Type{NamedType: cur.Name}, inSchema: t.inSchema,
			dgraphPredicate: t.dgraphPredicate}).DgraphPredicate(seg)
		if pred == "" {
			return scope, false
		}
		if i == len(segments)-1 {
			scope.Value = pred
			return scope, scope.Claim != ""
		}
		scope.Edges = append(scope.Edges, pred)
		if cur = t.inSchema.schema.Types[fd.Type.Name()]; cur == nil {
			return scope, false
		}
	}
	return scope, false
}

func (t *astType) PostValidateConfig(action string) *PostValidateConfig {
	cfgs := t.PostValidateConfigs(action)
	if len(cfgs) == 0 {
		return nil
	}
	return cfgs[0]
}

// ValidateConfigs returns all applicable @validate configurations for the
// given mutation action ("add" or "update"). It checks the type's own @validate
// directive first, followed by any @validate directives declared on interfaces
// that the type implements.
func (t *astType) ValidateConfigs(action string) []*ValidateConfig {
	typeDef := t.inSchema.schema.Types[t.Name()]
	if typeDef == nil {
		return nil
	}

	var configs []*ValidateConfig
	seenKeys := make(map[string]bool)

	// 1. Direct type directive
	for _, cfg := range parseValidateDirective(typeDef.Directives.ForName(validateDirective), action) {
		key := cfg.Rule + "\x00" + cfg.Expr
		if !seenKeys[key] {
			configs = append(configs, cfg)
			seenKeys[key] = true
		}
	}

	// 2. Directives inherited from implemented interfaces
	for _, ifaceName := range typeDef.Interfaces {
		if ifaceDef := t.inSchema.schema.Types[ifaceName]; ifaceDef != nil {
			for _, cfg := range parseValidateDirective(ifaceDef.Directives.ForName(validateDirective), action) {
				key := cfg.Rule + "\x00" + cfg.Expr
				if !seenKeys[key] {
					configs = append(configs, cfg)
					seenKeys[key] = true
				}
			}
		}
	}

	return configs
}

func (t *astType) ValidateObject(
	action string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{}) (errs []error) {

	configs := t.ValidateConfigs(action)
	if len(configs) == 0 {
		return nil
	}

	eev := NewExprEvaluationContext(t.Name(), parent, oldValue, removeValue, auth, action)
	eev.FieldValue = eev.After

	for _, cfg := range configs {
		var validationTags []string
		if cfg.Rule != "" {
			validationTags = append(validationTags, cfg.Rule)
		}

		validate := validator.New(validator.WithRequiredStructEnabled())

		if cfg.Expr != "" {
			validationTags = append(validationTags, "expr")
			validate.RegisterValidation("expr", eev.validateExpr(cfg.Expr), true)
		}

		if len(validationTags) == 0 {
			continue
		}

		ruleString := strings.Join(validationTags, ",")

		cfgErrs, panicErr := runValidation(validate, &eev, ruleString, cfg.Reason, t.Name())
		if panicErr != nil {
			return []error{panicErr}
		}
		if len(cfgErrs) > 0 {
			errs = append(errs, cfgErrs...)
		}
	}

	return errs
}

// buildSelectionTree converts a list of dot-separated field paths into a nested
// OldValueSelection tree. For example, ["name", "address.city", "address.country.code"]
// becomes {name:{pred}, address:{pred, SubFields:{city:{pred}, country:{pred, SubFields:{code:{pred}}}}}}
func buildSelectionTree(t Type, paths []string) map[string]*OldValueSelection {
	// Group paths by the first segment.
	grouped := make(map[string][]string)
	for _, p := range paths {
		idx := strings.IndexByte(p, '.')
		if idx < 0 {
			// Leaf — no further nesting.
			grouped[p] = append(grouped[p], "")
		} else {
			head, tail := p[:idx], p[idx+1:]
			grouped[head] = append(grouped[head], tail)
		}
	}
	result := make(map[string]*OldValueSelection, len(grouped))
	for head, tails := range grouped {
		fd := t.Field(head)
		if fd == nil {
			// The path names a field only some implementors of an interface have.
			if at, ok := t.(*astType); ok {
				fd = at.implementorField(head)
			}
		}
		if fd == nil {
			// Caught by validation — skip gracefully at runtime.
			continue
		}
		// ID fields (type: ID!) map to Dgraph's uid, which has no stored predicate
		// entry in the dgraphPredicate map (the map entry is intentionally absent).
		// Emit IsUID:true so the DQL generator produces `id : uid` — aliasing the
		// built-in uid to the GraphQL field name, making before.owner.id accessible.
		if fd.IsID() {
			result[head] = &OldValueSelection{IsUID: true}
			continue
		}
		sel := &OldValueSelection{
			DgraphPredicate: fd.DgraphPredicate(),
		}
		// Collect non-empty tails to recurse.
		var subPaths []string
		for _, tail := range tails {
			if tail != "" {
				subPaths = append(subPaths, tail)
			}
		}
		if len(subPaths) > 0 {
			sel.SubFields = buildSelectionTree(fd.Type(), subPaths)
		}
		result[head] = sel
	}
	return result
}

func (fd *fieldDefinition) Name() string {
	return fd.fieldDef.Name
}

func (fd *fieldDefinition) DgraphAlias() string {
	return fd.parentType.Name() + "." + fd.fieldDef.Name
}

func (fd *fieldDefinition) DgraphPredicate() string {
	return fd.dgraphPredicate[fd.parentType.Name()][fd.Name()]
}

func (fd *fieldDefinition) IsID() bool {
	return isID(fd.fieldDef)
}

func (fd *fieldDefinition) HasDefault(action string) bool {
	if fd == nil || fd.fieldDef == nil {
		return false
	}
	dir := fd.fieldDef.Directives.ForName(defaultDirective)
	return dir != nil && dir.Arguments.ForName(action) != nil
}

func (fd *fieldDefinition) getDefaultValueEvaluationOrder(action string) int {
	if fd.fieldDef == nil {
		return -1
	}

	dir := fd.fieldDef.Directives.ForName(defaultDirective)
	if dir == nil {
		return -1
	}

	// 1. Operation-specific evaluationOrder (inside add/update) takes highest precedence.
	if arg := dir.Arguments.ForName(action); arg != nil {
		if value := arg.Value.Children.ForName("evaluationOrder"); value != nil {
			evaluationOrder, _ := strconv.Atoi(value.Raw)
			return evaluationOrder
		}
	}

	// 2. Root-level evaluationOrder applies to both add and update when no operation-specific value exists.
	if rootOrder := dir.Arguments.ForName("evaluationOrder"); rootOrder != nil && rootOrder.Value.Raw != "" {
		evaluationOrder, _ := strconv.Atoi(rootOrder.Value.Raw)
		return evaluationOrder
	}

	// 3. No evaluationOrder specified; field sorts last.
	return -1
}

func (fd *fieldDefinition) getTransformValueEvaluationOrder(action string) int {
	if fd.fieldDef == nil {
		return -1
	}

	dir := fd.fieldDef.Directives.ForName(transformDirective)
	if dir == nil {
		return -1
	}

	// 1. Operation-specific evaluationOrder (inside add/update) takes highest precedence.
	if arg := dir.Arguments.ForName(action); arg != nil {
		if value := arg.Value.Children.ForName("evaluationOrder"); value != nil {
			evaluationOrder, _ := strconv.Atoi(value.Raw)
			return evaluationOrder
		}
	}

	// 2. Root-level evaluationOrder applies to both add and update when no operation-specific value exists.
	if rootOrder := dir.Arguments.ForName("evaluationOrder"); rootOrder != nil && rootOrder.Value.Raw != "" {
		evaluationOrder, _ := strconv.Atoi(rootOrder.Value.Raw)
		return evaluationOrder
	}

	// 3. No evaluationOrder specified; field sorts last.
	return -1
}

func (fd *fieldDefinition) GetDefaultValue(
	action string,
	parentTypeName string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{}) (interface{}, *bool, error) {
	if fd.fieldDef == nil {
		return nil, nil, nil
	}
	return getDefaultValue(fd.inSchema.schema, fd.fieldDef, action, parentTypeName, parent, auth, oldValue, removeValue)
}

// defaultTimeLayout is how a time the engine fills in itself is written: the current
// time of a @default ($now, now()) and a time a @transform produces. RFC 3339 to the
// millisecond.
//
// It was to the second. Two records made in the same second then carried the same time,
// and a time a client sends (which has a fraction) could not be told from the time of a
// record made just after it in that second: "the messages since I last read" missed any
// message of the second the reading was in. The value is stored as a time either way,
// so records written to the second compare correctly with these.
const defaultTimeLayout = "2006-01-02T15:04:05.000Z07:00"

func getDefaultValue(sch *ast.Schema, fd *ast.FieldDefinition,
	action string,
	parentTypeName string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{}) (interface{}, *bool, error) {
	dir := fd.Directives.ForName(defaultDirective)
	if dir == nil {
		return nil, nil, nil
	}

	// resolveDefaultExpr evaluates an expr string in the standard mutation context.
	// For DateTime fields, any time.Time result is immediately normalised to an
	// RFC3339 string so that the returned value is always the same Go type as
	// the value:"$now" path — preventing a type mismatch in obj[fieldName] when
	// subsequent @validate or @transform expressions read the same field.
	resolveExpr := func(exprRaw string) (interface{}, error) {
		env := NewExprEvaluationContext(parentTypeName, parent, oldValue, removeValue, auth, action)
		program, err := expr.Compile(exprRaw, expr.Env(env.As()))
		if err != nil {
			return nil, &CompileError{Err: errors.Wrapf(err, "field %s expression compilation failed for default value", fd.Name)}
		}
		expResult, err := expr.Run(program, env.As())
		if err != nil {
			return nil, errors.Wrapf(err, "field %s expression evaluation failed for default value", fd.Name)
		}
		// Normalise time.Time → RFC3339 string for DateTime fields.
		// expr-lang's built-in now() returns time.Time; value:"$now" returns a
		// string. Normalise here so both paths leave obj[fieldName] as a string,
		// matching Dgraph's wire format and keeping @validate/@transform consistent.
		if fd.Type.Name() == "DateTime" {
			if t, ok := expResult.(time.Time); ok {
				return t.Format(defaultTimeLayout), nil
			}
		}
		return expResult, nil
	}

	// resolveDefaultNow returns the current time (or a fixed value in tests) for $now.
	resolveNow := func() interface{} {
		if flag.Lookup("test.v") == nil {
			return time.Now().Format(defaultTimeLayout)
		}
		return "2000-01-01T00:00:00.00Z"
	}

	var defaultValue interface{}
	found := false
	// refOnly is extracted from the matched action arg (or root-level arg as fallback).
	// It follows the same resolution priority as value/expr.
	var refOnly *bool

	// resolveRefOnly reads the refOnly child from an @default argument's value children.
	resolveRefOnly := func(arg *ast.Argument) *bool {
		if ro := arg.Value.Children.ForName("refOnly"); ro != nil && ro.Raw != "" {
			b := ro.Raw == "true"
			return &b
		}
		return nil
	}

	// 1. Operation-specific arg (add/update) takes highest precedence.
	if arg := dir.Arguments.ForName(action); arg != nil {
		if value := arg.Value.Children.ForName("value"); value != nil {
			if value.Raw == "$now" {
				return resolveNow(), resolveRefOnly(arg), nil
			}
			defaultValue = value.Raw
			found = true
		} else if exp := arg.Value.Children.ForName("expr"); exp != nil {
			var err error
			defaultValue, err = resolveExpr(exp.Raw)
			if err != nil {
				return nil, nil, err
			}
			// Normalise typed-nil interface values to untyped nil.
			// If the expr returns a typed nil (e.g. []float32(nil) from
			// generateEmbedding when the API fails), defaultValue holds a
			// non-nil interface wrapping a nil pointer/slice. The caller
			// checks `value != nil` before writing to obj, so a typed nil
			// would be incorrectly treated as a real value and written as
			// JSON null, causing Dgraph to reject the mutation.
			if defaultValue != nil {
				rv := reflect.ValueOf(defaultValue)
				if rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Slice ||
					rv.Kind() == reflect.Map || rv.Kind() == reflect.Chan ||
					rv.Kind() == reflect.Func || rv.Kind() == reflect.Interface {
					if rv.IsNil() {
						defaultValue = nil
					}
				}
			}
			found = true
		}
		if found {
			refOnly = resolveRefOnly(arg)
		}
	}

	// 2. Root-level value/expr apply to both add and update when no operation-specific arg matched.
	if !found {
		if valueArg := dir.Arguments.ForName("value"); valueArg != nil && valueArg.Value.Raw != "" {
			if valueArg.Value.Raw == "$now" {
				return resolveNow(), nil, nil
			}
			defaultValue = valueArg.Value.Raw
			found = true
		} else if exprArg := dir.Arguments.ForName("expr"); exprArg != nil && exprArg.Value.Raw != "" {
			var err error
			defaultValue, err = resolveExpr(exprArg.Value.Raw)
			if err != nil {
				return nil, nil, err
			}
			// Normalise typed-nil — same reasoning as the action-scoped branch above.
			if defaultValue != nil {
				rv := reflect.ValueOf(defaultValue)
				if rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Slice ||
					rv.Kind() == reflect.Map || rv.Kind() == reflect.Chan ||
					rv.Kind() == reflect.Func || rv.Kind() == reflect.Interface {
					if rv.IsNil() {
						defaultValue = nil
					}
				}
			}
			found = true
		}
		// Root-level refOnly applies to both add and update when no
		// operation-specific arg set it, mirroring how value/expr work.
		if roArg := dir.Arguments.ForName("refOnly"); roArg != nil && roArg.Value.Raw != "" {
			b := roArg.Value.Raw == "true"
			refOnly = &b
		}
	}

	if !found {
		return nil, nil, nil
	}

	// parse value for non-scalar fields
	if !isScalar(fd.Type.Name()) && sch.Types[fd.Type.Name()].Kind != ast.Enum && defaultValue != nil {
		switch defaultValue.(type) {
		case map[string]interface{}, []interface{}:
		default:
			return nil, nil, errors.Errorf("non-scalar field %s failed to parse default value: %v", fd.Name, defaultValue)
		}
	}

	return defaultValue, refOnly, nil
}

func hashSHA256(input string) string {
	hash := sha256.Sum256([]byte(input))
	return hex.EncodeToString(hash[:])
}

// GenerateEmbedding creates an embedding vector for the given text using the specified provider and model.
//
// It abstracts the process of calling different embedding APIs.
//
// Parameters:
//
//	provider: The service provider (e.g., OpenAIProvider, GeminiProvider).
//	modelName: The specific model identifier for the chosen provider (e.g., "text-embedding-ada-002").
//	textToEmbed: The input text to be vectorized.
//
// Returns:
//
//	A slice of float32 representing the embedding vector.
//	An error if the provider is unsupported, the API call fails, or data is malformed.
//
// Note: This function assumes necessary API keys are set as environment variables
// (e.g., OPENAI_API_KEY, GOOGLE_API_KEY). Specific environment variables depend on
// the provider's SDK.
func generateEmbedding(provider string, modelName string, textToEmbed string, parameters map[string]any) ([]float32, error) {
	// Use a context with a timeout to prevent long-running requests.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel() // Ensure context resources are released.

	switch provider {
	case "openai":
		return generateOpenAIEmbedding(ctx, modelName, textToEmbed, parameters)
	case "gemini":
		return generateGeminiEmbedding(ctx, modelName, textToEmbed, parameters)
	default:
		return nil, fmt.Errorf("unsupported embedding provider: '%s'", provider)
	}
}

// --- Provider-Specific Implementations ---

// generateOpenAIEmbedding generates an embedding vector for the provided text using an OpenAI model.
// It handles the OpenAI API interaction.
func generateOpenAIEmbedding(ctx context.Context, modelName string, textToEmbed string, parameters map[string]any) ([]float32, error) {
	// Initialize OpenAI client. It's best to manage client lifecycle (e.g.,
	// initialize once and pass it around) in a larger application.
	// For this example, we re-initialize it.
	client := openai.NewClient(os.Getenv("OPENAI_API_KEY"))

	resp, err := client.CreateEmbeddings(ctx, openai.EmbeddingRequest{
		Model:     openai.EmbeddingModel(modelName),
		Input:     []string{textToEmbed}, // API expects a slice of strings.
		ExtraBody: parameters,
	})
	if err != nil {
		// Include model name in error for better debugging.
		return nil, fmt.Errorf("OpenAI embedding API error for model '%s': %w", modelName, err)
	}

	// Ensure we received data before accessing it.
	if len(resp.Data) == 0 {
		return nil, fmt.Errorf("OpenAI API returned no embedding data for model '%s'", modelName)
	}

	// Extract the embedding vector. The API returns a slice of embeddings,
	// one for each string in the input slice. Since we have one input string,
	// we take the first element.
	return resp.Data[0].Embedding, nil
}

// generateGeminiEmbedding generates an embedding vector for the provided text using a Google Gemini embedding model.
// It authenticates using either an API key (GOOGLE_API_KEY) or Application Default Credentials (ADC)
// for Vertex AI (GOOGLE_GENAI_USE_VERTEXAI, GOOGLE_CLOUD_PROJECT, GOOGLE_CLOUD_LOCATION).
func generateGeminiEmbedding(ctx context.Context, modelName string, textToEmbed string, parameters map[string]any) ([]float32, error) {
	// Initialize the Gemini client.
	client, err := genai.NewClient(ctx, &genai.ClientConfig{})
	if err != nil {
		return nil, fmt.Errorf("failed to create Gemini client: %w", err)
	}

	// Decode any additional parameters for the embedding request.
	config := &genai.EmbedContentConfig{}
	mapstructure.Decode(parameters, config)

	// Generate the embedding for the given text.
	resp, err := client.Models.EmbedContent(ctx, modelName, genai.Text(textToEmbed), config)
	if err != nil {
		return nil, fmt.Errorf("gemini embedding generation failed for model '%s': %w", modelName, err)
	}

	// Extract the embedding vector from the response.
	if resp != nil && len(resp.Embeddings) > 0 && resp.Embeddings[0] != nil {
		return resp.Embeddings[0].Values, nil
	}

	return nil, fmt.Errorf("gemini embedding response was nil or empty for model '%s'", modelName)
}

func (fd *fieldDefinition) GenerateEmbedding(textToEmbed string) ([]float32, error) {
	if fd.fieldDef == nil {
		return nil, nil
	}
	return generateFieldEmbedding(fd.fieldDef, textToEmbed)
}

func generateFieldEmbedding(fd *ast.FieldDefinition, textToEmbed string) ([]float32, error) {
	dir := fd.Directives.ForName(embeddingDirective)
	if dir == nil {
		return nil, nil
	}

	providerArg := dir.Arguments.ForName("provider")
	if providerArg == nil {
		return nil, nil
	}
	modelArg := dir.Arguments.ForName("model")
	if modelArg == nil {
		return nil, nil
	}

	provider, err := strconv.Unquote(providerArg.Value.Raw)
	if err != nil {
		provider = providerArg.Value.Raw
	}
	model, err := strconv.Unquote(modelArg.Value.Raw)
	if err != nil {
		model = modelArg.Value.Raw
	}

	parametersArg := dir.Arguments.ForName("parameters")
	var parameters map[string]interface{}
	if parametersArg != nil {
		if err := json.Unmarshal([]byte(parametersArg.Value.Raw), &parameters); err != nil {
			return nil, err
		}
	}

	return generateEmbedding(provider, model, textToEmbed, parameters)
}

func (fd *fieldDefinition) ValidateValue(
	action string,
	parentTypeName string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{}) []error {
	if fd.fieldDef == nil {
		return nil
	}
	return validateValue(fd.inSchema.schema, fd.fieldDef, action, parentTypeName, parent, auth, oldValue, removeValue)
}

func (fd *fieldDefinition) TransformValue(
	action string,
	parentTypeName string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{}) (interface{}, error) {
	if fd.fieldDef == nil {
		return nil, nil
	}
	return transformValue(fd.inSchema.schema, fd.fieldDef, action, parentTypeName, parent, auth, oldValue, removeValue)
}

// transformValue evaluates the @transform directive for a field and returns the transformed value.
// Resolution order (highest precedence first):
//  1. Operation-specific expr inside add/update argument
//  2. Top-level expr argument (applies to both add and update)
//  3. nil if no applicable expr is found (field is left unchanged)
//
// The expr string receives the same evaluation environment as @default and @validate.
func transformValue(
	sch *ast.Schema,
	fd *ast.FieldDefinition,
	action string,
	parentTypeName string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{}) (interface{}, error) {
	dir := fd.Directives.ForName(transformDirective)
	if dir == nil {
		return nil, nil
	}

	// Resolve the expr string: operation-specific takes precedence over top-level.
	var exprStr string
	if opArg := dir.Arguments.ForName(action); opArg != nil {
		if exprVal := opArg.Value.Children.ForName("expr"); exprVal != nil && exprVal.Raw != "" {
			exprStr = exprVal.Raw
		}
	}
	if exprStr == "" {
		if topExpr := dir.Arguments.ForName("expr"); topExpr != nil && topExpr.Value.Raw != "" {
			exprStr = topExpr.Value.Raw
		}
	}
	if exprStr == "" {
		return nil, nil
	}

	return getTransformValue(sch, fd, action, parentTypeName, parent, auth, oldValue, removeValue, exprStr)
}

// getTransformValue compiles and evaluates a single CEL expression string in the standard
// mutation evaluation context and returns the result. This is intentionally kept as a
// separate function so that transformDirectiveValidation can call it for compile-time checks.
func getTransformValue(
	sch *ast.Schema,
	fd *ast.FieldDefinition,
	action string,
	parentTypeName string,
	parent map[string]interface{},
	auth AuthCtx,
	oldValue map[string]interface{},
	removeValue map[string]interface{},
	exprStr string) (interface{}, error) {
	env := NewExprEvaluationContext(parentTypeName, parent, oldValue, removeValue, auth, action).
		WithValueField(fd.Name)
	program, err := expr.Compile(exprStr, expr.Env(env.As()))
	if err != nil {
		return nil, &CompileError{Err: errors.Wrapf(err, "field %s expression compilation failed for transform", fd.Name)}
	}
	result, err := expr.Run(program, env.As())
	if err != nil {
		return nil, errors.Wrapf(err, "field %s expression evaluation failed for transform", fd.Name)
	}
	// Normalise time.Time → RFC3339 string for DateTime fields, matching the
	// value:"$now" path and keeping obj[fieldName] consistently typed so that
	// subsequent @validate expressions always see strings for DateTime fields.
	if fd.Type.Name() == "DateTime" {
		if t, ok := result.(time.Time); ok {
			return t.Format(defaultTimeLayout), nil
		}
	}
	return result, nil
}

// The environment for the 'expr' evaluation. This map makes various contexts
// and utility functions available within the validation expression.
//
// Available variables include:
//   - `value`: The value of the specific field being validated. For example, when validating
//     `User.email`, `value` refers to the email string being provided.
//   - `input`: The partial object containing the fields explicitly provided by the client
//     in the primary mutation argument. `input` reflects the data provided
//     for the current operation (e.g., `input.name` for an update, or `input.email`
//     even if `email` is the field `value` is referencing).
//   - `before`: The full state of the object as it exists in the database *before* this
//     mutation is applied. Use `before.fieldName` to access its old value.
//   - `after`: The hypothetical state of the object *if* this mutation were to succeed.
//     This is a combined view, merging `before`, and `input`.
//     operations. Use `after.fieldName` to see the final value.
//   - `new`: The hypothetical state of the object *if* this mutation were to succeed.
//     This is a combined view, merging `before`, and `input`.
//     operations. Use `new.fieldName` to see the final value that has changed.
//   - `auth`: The authentication context (e.g., JWT claims) of the user making the request.
//     Access claims like `auth.sub`, `auth.email`, or `auth.roles`.
//   - `action`: The type of mutation being performed (`ADD` or `UPDATE`).
//   - `remove`: A representation of fields or relationships explicitly marked for removal
//     in the current mutation. The exact structure depends on how your GraphQL
//     schema handles removals (e.g., `remove.tags` for removing tags from a list).
//   - `uuid()`: A function that generates a new UUID string.
//   - `sha256(s)`: A function that computes the SHA256 hash of a given string.
//   - `number(v)`: The number a value of the input stands for. A number sent in a
//     request's variables reaches an expression as it was written (json.Number), which
//     expr-lang will not compare with a number: `rawInput.size >= 0` fails on it.
//     `number(rawInput.size) >= 0` compares it whichever way it was sent.
//
// ExprFuncs holds the built-in helper functions shared across all expression directives
// (@default, @transform, @validate, @cascadeDelete, @postValidate). Embed this struct
// in any expr.Env struct to expose the full function set in expressions.
// The constructor NewExprFuncs wires each function to the caller's auth context.
type ExprFuncs struct {
	UUID              func() string                                                                        `expr:"uuid"`
	Sha256            func(string) string                                                                  `expr:"sha256"`
	Number            func(interface{}) (float64, error)                                                   `expr:"number"`
	GenerateEmbedding func(string, string, string, map[string]any) []float32                               `expr:"generateEmbedding"`
	CallLambda        func(string, map[string]interface{}) (interface{}, error)                            `expr:"callLambda"`
	MapDiff           func(map[string]interface{}, map[string]interface{}) (map[string]interface{}, error) `expr:"mapDiff"`
	MapWithoutKeys    func(map[string]interface{}, []interface{}) map[string]interface{}                   `expr:"mapWithoutKeys"`
	MapInsert         func(map[string]any, map[string]any) map[string]any                                  `expr:"mapInsert"`
	TruncateStrings   func(interface{}, int) interface{}                                                   `expr:"truncateStrings"`
	Log               func(string, ...interface{}) interface{}                                             `expr:"log"`
	Error             func(interface{}) (interface{}, error)                                               `expr:"error"`
}

// ExprErrors is the typed error returned by the error() built-in function in
// expressions. Using a named type lets callers use errors.As to extract the
// original errors or message without parsing expr-lang's runtime error annotation format.
type ExprErrors struct {
	Message string
	Errors  []gqlerror.Error
}

func (e *ExprErrors) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Errors) == 0 {
		if e.Message != "" {
			return e.Message
		}
		return "expression error"
	}
	if len(e.Errors) == 1 {
		return e.Errors[0].Message
	}
	msgs := make([]string, len(e.Errors))
	for i, err := range e.Errors {
		msgs[i] = err.Message
	}
	return strings.Join(msgs, "; ")
}

// ExprError is retained as a type alias for backward compatibility.
type ExprError = ExprErrors

// exprNumber is number(v) of the expressions: the number v stands for, however the
// request carried it. A number in a request's variables is decoded as json.Number, one
// written in the request's text as an integer or a float, and expr-lang compares only
// the last two with a number. Anything that is not a number is an error, so a check
// written with it fails closed.
func exprNumber(v interface{}) (float64, error) {
	switch n := v.(type) {
	case json.Number:
		return n.Float64()
	case float64:
		return n, nil
	case float32:
		return float64(n), nil
	case int:
		return float64(n), nil
	case int32:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case uint:
		return float64(n), nil
	case uint32:
		return float64(n), nil
	case uint64:
		return float64(n), nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(n), 64)
	}
	return 0, fmt.Errorf("number(): %T is not a number", v)
}

// NewExprFuncs returns the built-in helper function set wired to the given auth context.
// Pass the returned value as the ExprFuncs embedded field when constructing any
// expression environment struct (exprEvaluationContext, postValidateEnv, etc.).
func NewExprFuncs(auth AuthCtx) ExprFuncs {
	return ExprFuncs{
		UUID:   uuid.NewString,
		Sha256: hashSHA256,
		Number: exprNumber,
		GenerateEmbedding: func(provider string, modelName string, textToEmbed string, parameters map[string]any) (vector []float32) {
			vector, _ = generateEmbedding(provider, modelName, textToEmbed, parameters)
			return
		},
		CallLambda: func(lambdaName string, payload map[string]interface{}) (interface{}, error) {
			return callLambda(x.RootNamespace, lambdaName, payload, auth.AccessJWT, auth.AuthHeaderKey, auth.AuthHeaderValue, auth.TxnCollector)
		},
		MapDiff:         diffMapInterface,
		MapWithoutKeys:  mapWithoutKeys,
		TruncateStrings: truncateStrings,
		MapInsert:       mapInsert[string, any],
		Log: func(format string, args ...interface{}) interface{} {
			glog.V(2).Infof("[expr log] "+format, args...)
			return nil
		},
		Error: func(v interface{}) (interface{}, error) {
			switch val := v.(type) {
			case string:
				return nil, &ExprErrors{Message: val, Errors: []gqlerror.Error{{Message: val}}}
			case []string:
				var errs []gqlerror.Error
				for _, s := range val {
					errs = append(errs, gqlerror.Error{Message: s})
				}
				return nil, &ExprErrors{Message: strings.Join(val, "; "), Errors: errs}
			case []interface{}:
				// Support rich objects: [{ message: "...", code: "...", extensions: { ... } }]
				var errs []gqlerror.Error
				var msgs []string
				for _, item := range val {
					if m, ok := item.(map[string]interface{}); ok {
						msg, _ := m["message"].(string)
						err := gqlerror.Error{Message: msg, Extensions: m}
						errs = append(errs, err)
						msgs = append(msgs, msg)
					} else {
						str := fmt.Sprint(item)
						errs = append(errs, gqlerror.Error{Message: str})
						msgs = append(msgs, str)
					}
				}
				return nil, &ExprErrors{Message: strings.Join(msgs, "; "), Errors: errs}
			case map[string]interface{}:
				msg, _ := val["message"].(string)
				return nil, &ExprErrors{Message: msg, Errors: []gqlerror.Error{{Message: msg, Extensions: val}}}
			case gqlerror.Error:
				return nil, &ExprErrors{Message: val.Message, Errors: []gqlerror.Error{val}}
			case []gqlerror.Error:
				msgs := make([]string, len(val))
				for i, e := range val {
					msgs[i] = e.Message
				}
				return nil, &ExprErrors{Message: strings.Join(msgs, "; "), Errors: val}
			default:
				str := fmt.Sprint(v)
				return nil, &ExprErrors{Message: str, Errors: []gqlerror.Error{{Message: str}}}
			}
		},
	}
}

// exprEvaluationContext is the typed environment passed to expr.Compile and expr.Run
// for @default, @transform, @validate, and @cascadeDelete(filter:) expressions.
// Go fields are capitalized (exported for reflection); expr: tags define the lowercase/
// camelCase identifiers visible inside expressions. Built-in functions are provided
// via ExprFuncs embedding so the same set is shared with postValidateEnv.
type exprEvaluationContext struct {
	// Data fields
	Typename   string                 `expr:"__typename"`
	Input      map[string]interface{} `expr:"input"`
	RawInput   map[string]interface{} `expr:"rawInput"`
	Before     map[string]interface{} `expr:"before"`
	After      map[string]interface{} `expr:"after"`
	New        map[string]interface{} `expr:"new"`
	Remove     map[string]interface{} `expr:"remove"`
	Auth       map[string]interface{} `expr:"auth"`
	Action     string                 `expr:"action"`
	FieldValue interface{}            `expr:"value"` // set by WithValueField for @validate/@transform
	IsDryRun   bool                   `expr:"isDryRun"`
	// Shared built-in functions.
	ExprFuncs
	// Internal fields — not exposed to expr-lang (no expr: tag).
	// exprErrorMsg holds the message from an error() call in a @validate expr expression.
	// Set by validateExpr when errors.As(runErr, &ExprError) succeeds; used by
	// renderValidateReason to populate {{.error}} in the reason template.
	exprErrorMsg string
	// FieldName is the GraphQL field name; used as {{.field}} in reason templates.
	FieldName string
}

// TxnCollector collects transaction keys and predicates modified during in-flight lambda calls.
type TxnCollector struct {
	sync.Mutex
	Keys  []string
	Preds []string
}

func (tc *TxnCollector) Add(keys []string, preds []string) {
	if tc == nil {
		return
	}
	tc.Lock()
	defer tc.Unlock()
	tc.Keys = append(tc.Keys, keys...)
	tc.Preds = append(tc.Preds, preds...)
}

func extractTxnDelta(resMap map[string]interface{}, collector *TxnCollector) {
	if collector == nil || resMap == nil {
		return
	}
	var txnObj map[string]interface{}
	if t, ok := resMap["txn"].(map[string]interface{}); ok {
		txnObj = t
	} else if ext, ok := resMap["extensions"].(map[string]interface{}); ok {
		if t, ok := ext["txn"].(map[string]interface{}); ok {
			txnObj = t
		}
	}
	if txnObj == nil {
		return
	}

	var keys []string
	if rawKeys, ok := txnObj["keys"].([]interface{}); ok {
		for _, k := range rawKeys {
			if s, ok := k.(string); ok && s != "" {
				keys = append(keys, s)
			}
		}
	} else if strKeys, ok := txnObj["keys"].([]string); ok {
		keys = append(keys, strKeys...)
	}

	var preds []string
	if rawPreds, ok := txnObj["preds"].([]interface{}); ok {
		for _, p := range rawPreds {
			if s, ok := p.(string); ok && s != "" {
				preds = append(preds, s)
			}
		}
	} else if strPreds, ok := txnObj["preds"].([]string); ok {
		preds = append(preds, strPreds...)
	}

	if len(keys) > 0 || len(preds) > 0 {
		collector.Add(keys, preds)
	}
}

func callLambda(ns uint64, lambdaName string, payload map[string]interface{}, accessJWT string, authHeaderKey string, authHeaderValue string, collector *TxnCollector) (interface{}, error) {
	lambdaURL := x.LambdaUrl(ns)
	if lambdaURL == "" {
		return nil, errors.Errorf("lambda-url not configured")
	}

	payload["resolver"] = lambdaName
	payload["X-Dgraph-AccessToken"] = accessJWT
	payload["authHeader"] = map[string]interface{}{
		"key":   authHeaderKey,
		"value": authHeaderValue,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to marshal payload for lambda %s", lambdaName)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, lambdaURL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create request for lambda %s", lambdaName)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to call lambda %s", lambdaName)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, errors.Errorf("lambda %s returned non-200 status: %s, body: %s", lambdaName, resp.Status, string(respBody))
	}

	var result interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, errors.Wrapf(err, "failed to unmarshal response from lambda %s", lambdaName)
	}

	if collector != nil {
		if resMap, ok := result.(map[string]interface{}); ok {
			extractTxnDelta(resMap, collector)
		}
	}

	return result, nil
}

type AuthCtx struct {
	AuthVariables   map[string]interface{}
	AccessJWT       string
	AuthHeaderKey   string
	AuthHeaderValue string
	// RawInput holds the original user-provided mutation input fields before
	// any @default expressions are evaluated. This is used to expose the
	// true client input via `input` in @validate expressions.
	RawInput     map[string]interface{}
	IsDryRun     bool
	TxnCollector *TxnCollector
}

func NewExprEvaluationContext(
	typename string,
	input map[string]interface{},
	before map[string]interface{},
	remove map[string]interface{},
	auth AuthCtx,
	action string) exprEvaluationContext {

	after := map[string]interface{}{}
	maps.Copy(after, before)
	maps.Copy(after, input)

	// Rename to avoid shadowing Go's new() builtin.
	newFields, _ := diffMapInterface(before, input)

	// rawInput holds the pre-default raw user input for use in @validate
	// expressions (e.g. `rawInput?.search == nil`). Keep `input` pointing at
	// the partially-defaulted parent map so that `after` is computed correctly
	// and existing @default expressions that rely on `input` are unaffected.
	rawInput := auth.RawInput
	if rawInput == nil {
		rawInput = input
	}

	return exprEvaluationContext{
		Typename:  typename,
		Input:     input,
		RawInput:  rawInput,
		Before:    before,
		After:     after,
		New:       newFields,
		Remove:    remove,
		Auth:      auth.AuthVariables,
		Action:    action,
		IsDryRun:  auth.IsDryRun,
		ExprFuncs: NewExprFuncs(auth),
	}
}

// mapInsert inserts the key-value pairs from the sequence into the map.
// mapInsert safely clones the map first so expr-lang won't lose existing fields.
func mapInsert[K comparable, V any](m map[K]V, seq map[K]V) map[K]V {
	cloned := maps.Clone(m)
	maps.Insert(cloned, maps.All(seq))
	return cloned
}

// truncateStrings returns a copy of value (a string, or maps and lists holding strings) in which
// every string longer than max characters is cut to its first max characters followed by "…".
// Characters are Unicode code points, so a character is never split. A history copy of a write
// uses it so that one long value is not stored twice in full.
func truncateStrings(value interface{}, max int) interface{} {
	if max < 1 {
		return value
	}
	switch v := value.(type) {
	case string:
		if len(v) <= max || utf8.RuneCountInString(v) <= max {
			return v
		}
		n := 0
		for i := range v {
			if n == max {
				return v[:i] + "…"
			}
			n++
		}
		return v
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for k, item := range v {
			out[k] = truncateStrings(item, max)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = truncateStrings(item, max)
		}
		return out
	}
	return value
}

// mapWithoutKeys returns a new map with the specified keys removed.
// It accepts keys as a variadic list of strings (e.g., "key1", "key2", ...).
// The original map is not modified.
func mapWithoutKeys(originalMap map[string]interface{}, keysToRemove []interface{}) map[string]interface{} {
	// 1. Create a set for efficient lookup of keys to remove.
	// Inside the function, `keysToRemove` is treated as a slice: []string
	keysToRemoveSet := make(map[string]struct{}, len(keysToRemove))
	for _, key := range keysToRemove {
		if k, ok := key.(string); ok {
			keysToRemoveSet[k] = struct{}{}
		}
	}

	// 2. Create a new map to store the result.
	newMap := make(map[string]interface{}, len(originalMap))

	// 3. Iterate over the original map.
	for key, value := range originalMap {
		// 4. If the key is NOT in the removal set, add it to the new map.
		if _, found := keysToRemoveSet[key]; !found {
			newMap[key] = value
		}
	}
	return newMap
}

// DiffMapInterface computes the differences between two map[string]interface{} objects.
// It returns a map containing only the keys that have changed in 'updateMap'.
// The values in the returned map are the new values from 'updateMap'.
func diffMapInterface(obj1, obj2 map[string]interface{}) (map[string]interface{}, error) {
	diffMap := make(map[string]interface{})

	// Handle nil inputs gracefully
	if obj1 == nil && obj2 == nil {
		return diffMap, nil // Both are nil, no diff
	}
	if obj1 == nil {
		// If obj1 is nil, all entries in obj2 are considered "new".
		// Use maps.Clone for a safe copy (Go 1.21+).
		// For older Go versions, a manual copy is needed.
		return maps.Clone(obj2), nil
	}
	if obj2 == nil {
		// If obj2 is nil, no values have changed in the update object.
		return diffMap, nil
	}

	// Get all unique keys. Using maps.Keys is cleaner in Go 1.21+.
	keys1 := maps.Keys(obj1)
	keys2 := maps.Keys(obj2)

	// Combine and find unique keys.
	uniqueKeysSet := make(map[string]struct{})
	for k := range keys1 {
		uniqueKeysSet[k] = struct{}{}
	}
	for k := range keys2 {
		uniqueKeysSet[k] = struct{}{}
	}

	// Collect sorted unique keys.
	sortedKeys := make([]string, 0, len(uniqueKeysSet))
	for k := range uniqueKeysSet {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys) // Ensure consistent order

	// Compare values for each key
	for _, key := range sortedKeys {
		val1, ok1 := obj1[key]
		val2, ok2 := obj2[key]

		if ok1 && ok2 {
			// Key exists in both maps, compare values

			// Try to recursively diff if both values are maps
			nestedMap1, isMap1 := val1.(map[string]interface{})
			nestedMap2, isMap2 := val2.(map[string]interface{})

			if isMap1 && isMap2 {
				// Both are maps, recurse
				nestedDiff, err := diffMapInterface(nestedMap1, nestedMap2)
				if err != nil {
					return nil, fmt.Errorf("error diffing nested map key '%s': %w", key, err)
				}
				if len(nestedDiff) > 0 {
					// If there are differences in the nested map, add them with a prefix.
					// Iterate over nestedDiff and add to diffMap.
					for subKey, subVal := range nestedDiff {
						diffMap[key+"."+subKey] = subVal
					}
				}
			} else if !reflect.DeepEqual(val1, val2) {
				// Not both maps, or one is a map and the other isn't.
				// Compare them directly. If different, add the new value from obj2.
				diffMap[key] = val2
			}
		} else if ok2 {
			// Key exists only in obj2 (added field)
			diffMap[key] = val2
		}
		// If key exists only in obj1 (removed field), we do not add it to diffMap
		// as we are only interested in changes in obj2.
	}

	return diffMap, nil
}

func (e exprEvaluationContext) WithValueField(fld string) exprEvaluationContext {
	e.FieldValue = e.After[fld]
	e.FieldName = fld
	return e
}

func (e exprEvaluationContext) Value() interface{} {
	return e.FieldValue
}

// As returns the struct itself for use with expr.Compile and expr.Run.
// Callers pass env.As() so that the expression engine receives the typed struct
// (enabling compile-time type checking) rather than a map[string]interface{}.
func (e exprEvaluationContext) As() exprEvaluationContext {
	return e
}

// PanicWrappedError is a custom error type used to wrap errors that originated from a panic
// within a deeper function call, helping to differentiate them from regular errors.
type CompileError struct {
	Err error // The original error that was wrapped, typically from a recovered panic.
}

// Error implements the error interface.
func (pwe *CompileError) Error() string {
	if pwe.Err != nil {
		return pwe.Err.Error()
	}
	return "compile error"
}

// Unwrap allows using errors.Is and errors.As with the wrapped error, to get to the original error.
func (pwe *CompileError) Unwrap() error {
	return pwe.Err
}

// validateExpr is the custom `go-playground/validator` function for the "expr" tag.
// It is registered dynamically within ValidateValue.
//
// fl: `FieldLevel` provides access to the field's value being validated (`fl.Field().Interface()`)
//
//	and other field-related metadata.
//
// It evaluates the `exprString` from the `exprValidationContext` using the provided environment.
// Returns `true` if the expression evaluates to a truthy value (e.g., boolean true, non-zero number, non-empty string).
// Returns `false` if the expression evaluates to a falsy value (e.g., boolean false, 0, empty string, nil).
// Designed to cause a panic if expression compilation or evaluation results in a critical error,
// which is then caught by the `ValidateValue`'s defer function.
//
// IMPORTANT: this method must use a POINTER receiver so that the assignment
//
//	eec.exprErrorMsg = exprErr.Message
//
// writes through to the original exprEvaluationContext held by validateValue.
// With a value receiver Go copies the struct into the method, so the write
// is discarded and {{.error}} in the reason template always renders as "".
func (eec *exprEvaluationContext) validateExpr(exprString string) func(fl validator.FieldLevel) bool {
	return func(fl validator.FieldLevel) bool {
		// Compile the expression. If this fails, it indicates a syntactically invalid expression
		// in the schema (a developer error), which should ideally be caught at schema definition time.
		// We panic to ensure this error is propagated and caught by ValidateValue's defer.
		program, err := expr.Compile(exprString, expr.Env(eec.As()))
		if err != nil {
			panic(fmt.Errorf("expression compilation failed for field '%s' with rule '%s': %w", fl.FieldName(), exprString, err))
		}

		// Run the compiled expression.
		expResult, runErr := expr.Run(program, eec.As())
		if runErr != nil {
			// error() built-in returns &ExprError — extract the clean message and store
			// it so ValidateValue can surface it via {{.error}} in the reason template.
			// Other runtime errors (e.g. nil dereference) are panicked as before.
			var exprErr *ExprErrors
			if errors.As(runErr, &exprErr) {
				eec.exprErrorMsg = exprErr.Error() // writes to original eev via pointer
				return false
			}
			panic(fmt.Errorf("expression execution failed for field '%s' with rule '%s': %w", fl.FieldName(), exprString, runErr))
		}
		if errResult, ok := expResult.(error); ok {
			panic(fmt.Errorf("expression execution failed: %w", errResult))
		}

		// Interpret the expression result as a boolean for validation purposes.
		// `expr` uses truthiness rules: `true` for non-zero numbers, non-empty strings, non-nil values;
		// `false` for zero, empty strings, nil. If the expression explicitly returns a bool, use it.
		if b, ok := expResult.(bool); ok {
			return b
		}
		// For other types, apply common truthiness rules:
		// A nil result is falsy.
		if expResult == nil {
			return false
		}
		// All other non-nil, non-explicitly-false values are considered truthy.
		return true
	}
}

// ValidateValue checks if a specific field's value within a parent object
// conforms to its @validate directive from a GraphQL schema.
//
// It supports both standard `go-playground/validator` rules (via 'rule' argument)
// and custom `expr` rules (via 'expr' argument).
// It safely handles syntactically invalid validation rules or expressions by catching panics
// from the `go-playground/validator` library or from `expr` evaluation failures.
//
// sch: The parsed GraphQL schema.
// fd: The FieldDefinition of the field to validate, defining its name and directives.
// parent: The map containing the full input data for the parent object. This is passed as context
//
//	to 'expr' evaluations.
//
// auth: Auth context, also passed as context for 'expr' evaluations.
//
// Returns `nil` if validation succeeds or if no '@validate' directive is present on the field.
// Returns a slice of `error` if validation fails. Errors originating from panics are wrapped in `PanicWrappedError`.
// ValidateConfig holds the resolved configuration for a single @validate rule.
type ValidateConfig struct {
	Rule   string
	Expr   string
	Reason string
}

// parseValidateObject extracts a ValidateConfig from an ObjectValue node.
// If the object does not specify a reason, defaultReason is used.
func parseValidateObject(val *ast.Value, defaultReason string) *ValidateConfig {
	if val == nil || val.Kind != ast.ObjectValue {
		return nil
	}
	var rule, expr string
	if ruleChild := val.Children.ForName("rule"); ruleChild != nil && ruleChild.Raw != "" {
		rule = ruleChild.Raw
	}
	if exprChild := val.Children.ForName("expr"); exprChild != nil && exprChild.Raw != "" {
		expr = exprChild.Raw
	}
	if rule == "" && expr == "" {
		return nil
	}
	reason := defaultReason
	if reasonChild := val.Children.ForName("reason"); reasonChild != nil && reasonChild.Raw != "" {
		reason = reasonChild.Raw
	}
	return &ValidateConfig{
		Rule:   rule,
		Expr:   expr,
		Reason: reason,
	}
}

// parseValidateListOrObject extracts configs from an argument that may be either
// a ListValue (e.g. [{ rule: ... }, ...]) or an ObjectValue (e.g. { rule: ... }).
func parseValidateListOrObject(arg *ast.Argument, defaultReason string) []*ValidateConfig {
	if arg == nil || arg.Value == nil {
		return nil
	}
	var configs []*ValidateConfig
	switch arg.Value.Kind {
	case ast.ListValue:
		for _, child := range arg.Value.Children {
			if child.Value != nil {
				if cfg := parseValidateObject(child.Value, defaultReason); cfg != nil {
					configs = append(configs, cfg)
				}
			}
		}
	case ast.ObjectValue:
		if cfg := parseValidateObject(arg.Value, defaultReason); cfg != nil {
			configs = append(configs, cfg)
		}
	}
	return configs
}

// parseValidateDirective extracts all applicable @validate configurations
// for the given mutation action ("add" or "update"). Operation-specific arguments
// (add or update) take precedence over root-level arguments (rules or rule/expr).
func parseValidateDirective(dir *ast.Directive, action string) []*ValidateConfig {
	if dir == nil {
		return nil
	}

	defaultReason := ""
	if rootReason := dir.Arguments.ForName("reason"); rootReason != nil && rootReason.Value.Raw != "" {
		defaultReason = rootReason.Value.Raw
	}

	// 1. Operation-specific argument ("add" or "update") takes precedence.
	if opArg := dir.Arguments.ForName(action); opArg != nil {
		if opConfigs := parseValidateListOrObject(opArg, defaultReason); len(opConfigs) > 0 {
			return opConfigs
		}
	}
	// A trash or a restore is held only to the rules declared for it (soft_delete.go).
	if isSoftVerbAction(action) {
		return nil
	}

	// 2. Root-level arguments apply if no operation-specific config was found.
	var configs []*ValidateConfig
	seenKeys := make(map[string]bool)

	// 2a. root rules: [DgraphValidate]
	if rulesArg := dir.Arguments.ForName("rules"); rulesArg != nil {
		for _, cfg := range parseValidateListOrObject(rulesArg, defaultReason) {
			key := cfg.Rule + "\x00" + cfg.Expr
			if !seenKeys[key] {
				configs = append(configs, cfg)
				seenKeys[key] = true
			}
		}
	}

	// 2b. root rule: String / expr: String
	var rootRule, rootExpr string
	if rArg := dir.Arguments.ForName("rule"); rArg != nil && rArg.Value.Raw != "" {
		rootRule = rArg.Value.Raw
	}
	if eArg := dir.Arguments.ForName("expr"); eArg != nil && eArg.Value.Raw != "" {
		rootExpr = eArg.Value.Raw
	}
	if rootRule != "" || rootExpr != "" {
		key := rootRule + "\x00" + rootExpr
		if !seenKeys[key] {
			configs = append(configs, &ValidateConfig{
				Rule:   rootRule,
				Expr:   rootExpr,
				Reason: defaultReason,
			})
			seenKeys[key] = true
		}
	}

	return configs
}

func collectValidateConfigs(sch *ast.Schema, fd *ast.FieldDefinition, parentTypeName string, action string) []*ValidateConfig {
	var configs []*ValidateConfig
	seenKeys := make(map[string]bool)

	addConfigs := func(cfgs []*ValidateConfig) {
		for _, cfg := range cfgs {
			key := cfg.Rule + "\x00" + cfg.Expr
			if !seenKeys[key] {
				configs = append(configs, cfg)
				seenKeys[key] = true
			}
		}
	}

	// 1. Directives on the field itself
	if dir := fd.Directives.ForName(validateDirective); dir != nil {
		addConfigs(parseValidateDirective(dir, action))
	}

	// 2. Directives inherited from implemented interfaces
	if sch != nil && parentTypeName != "" {
		if parentType := sch.Types[parentTypeName]; parentType != nil {
			for _, ifaceName := range parentType.Interfaces {
				if iface := sch.Types[ifaceName]; iface != nil {
					for _, ifaceField := range iface.Fields {
						if ifaceField.Name == fd.Name {
							if dir := ifaceField.Directives.ForName(validateDirective); dir != nil {
								addConfigs(parseValidateDirective(dir, action))
							}
						}
					}
				}
			}
		}
	}

	return configs
}

func runValidation(validate *validator.Validate, eev *exprEvaluationContext, ruleString string, reason string, targetName string) (errs []error, panicErr error) {
	eev.exprErrorMsg = ""

	defer func() {
		if r := recover(); r != nil {
			var panicMsg error
			if targetName == eev.Typename {
				panicMsg = fmt.Errorf("validation for type '%s' with rule '%s' caused a panic: %v", targetName, ruleString, r)
			} else {
				panicMsg = fmt.Errorf("validation for field '%s' with rule '%s' caused a panic: %v", targetName, ruleString, r)
			}
			panicErr = &CompileError{Err: panicMsg}
		}
	}()

	validationErr := validate.Var(eev.Value(), ruleString)
	if validationErr != nil {
		if valErrs, ok := validationErr.(validator.ValidationErrors); ok {
			for _, e := range valErrs {
				var msg string
				if reason != "" {
					if rendered, tmplErr := renderValidateReason(reason, *eev, e.ActualTag()); tmplErr == nil {
						msg = rendered
					} else {
						msg = reason
					}
				} else if eev.exprErrorMsg != "" {
					msg = eev.exprErrorMsg
				} else if targetName == eev.Typename {
					msg = fmt.Sprintf("failed validation on %s", e.ActualTag())
				} else {
					msg = fmt.Sprintf("Field %s failed validation on %s", targetName, e.ActualTag())
				}
				errs = append(errs, errors.New(msg))
			}
		} else {
			errs = append(errs, validationErr)
		}
	}
	return errs, nil
}

func validateValue(sch *ast.Schema, fd *ast.FieldDefinition, action string, parentTypeName string, parent map[string]interface{}, auth AuthCtx, oldValue map[string]interface{}, removeValue map[string]interface{}) (errs []error) {
	// 1. Validate argument literal kinds if directive is present on the field
	if dir := fd.Directives.ForName(validateDirective); dir != nil {
		for _, argName := range []string{"reason", "rule", "expr"} {
			if arg := dir.Arguments.ForName(argName); arg != nil && arg.Value != nil {
				if arg.Value.Kind != ast.StringValue && arg.Value.Kind != ast.BlockValue && arg.Value.Kind != 0 {
					return []error{&CompileError{Err: errors.Errorf("%s argument for @validate directive on field '%s' must be a string literal, got %v", argName, fd.Name, arg.Value.Kind)}}
				}
			}
		}
	}

	configs := collectValidateConfigs(sch, fd, parentTypeName, action)
	if len(configs) == 0 {
		return nil
	}

	// Initialize the expr evaluation context
	eev := NewExprEvaluationContext(parentTypeName, parent, oldValue, removeValue, auth, action).
		WithValueField(fd.Name)

	for _, cfg := range configs {
		var validationTags []string
		if cfg.Rule != "" {
			validationTags = append(validationTags, cfg.Rule)
		}

		validate := validator.New(validator.WithRequiredStructEnabled())

		// Process 'expr' argument only if the field value is not nil.
		// If 'value' is nil, 'expr' validation will be skipped.
		if cfg.Expr != "" && eev.Value() != nil {
			validationTags = append(validationTags, "expr")
			validate.RegisterValidation("expr", eev.validateExpr(cfg.Expr), true)
		}

		if len(validationTags) == 0 {
			continue
		}

		ruleString := strings.Join(validationTags, ",")

		cfgErrs, panicErr := runValidation(validate, &eev, ruleString, cfg.Reason, fd.Name)
		if panicErr != nil {
			return []error{panicErr}
		}
		if len(cfgErrs) > 0 {
			errs = append(errs, cfgErrs...)
		}
	}

	return errs
}

// renderValidateReason renders a @validate reason string as a Go text/template.
// Plain strings (no "{{" present) are returned immediately with zero overhead.
//
// Template variables:
//
//	{{.value}}  — the field value being validated
//	{{.field}}  — the field name (from exprEvaluationContext)
//	{{.action}} — "add" or "update"
//	{{.auth}}   — JWT claim map
//	{{.error}}  — message from error() call; empty string when expr returned false
//	{{.tag}}    — the failing validation tag (e.g. "max", "expr")
func renderValidateReason(reason string, eev exprEvaluationContext, tag string) (string, error) {
	if !strings.Contains(reason, "{{") {
		return reason, nil
	}
	tmpl, err := texttemplate.New("reason").Parse(reason)
	if err != nil {
		return "", err
	}
	data := map[string]interface{}{
		"value":  eev.Value(),
		"field":  eev.FieldName,
		"type":   eev.Typename,
		"action": eev.Action,
		"auth":   eev.Auth,
		"error":  eev.exprErrorMsg,
		"tag":    tag,
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (fd *fieldDefinition) HasIDDirective() bool {
	if fd.fieldDef == nil {
		return false
	}
	return hasIDDirective(fd.fieldDef)
}

func hasIDDirective(fd *ast.FieldDefinition) bool {
	id := fd.Directives.ForName(idDirective)
	return id != nil
}

func (fd *fieldDefinition) HasEmbeddingDirective() bool {
	if fd.fieldDef == nil {
		return false
	}
	return hasEmbeddingDirective(fd.fieldDef)
}

func (fd *fieldDefinition) HasEmbeddingProvider() bool {
	dir := fd.fieldDef.Directives.ForName("embedding")
	if dir == nil {
		return false
	}
	arg := dir.Arguments.ForName("provider")
	return arg != nil
}

func (fd *fieldDefinition) EmbeddingSearchMetric() string {
	if fd.fieldDef == nil || !hasEmbeddingDirective(fd.fieldDef) ||
		fd.fieldDef.Directives.ForName(searchDirective) == nil {
		return ""
	}

	searchArg := getSearchArgs(fd.fieldDef)[0]
	kvMap, _ := parseSearchOptions(searchArg)

	return kvMap["metric"]
}

func hasEmbeddingDirective(fd *ast.FieldDefinition) bool {
	id := fd.Directives.ForName(embeddingDirective)
	return id != nil
}

func (fd *fieldDefinition) HasOrderedDirective() bool {
	if fd.fieldDef == nil {
		return false
	}
	return fd.fieldDef.Directives.ForName(orderedDirective) != nil
}

func (fd *fieldDefinition) HasSearchDirective() bool {
	if fd.fieldDef == nil {
		return false
	}
	return hasSearchDirective(fd.fieldDef)
}

// HasHashFilter reports whether this field definition is marked with a 'hash' search index.
func (fd *fieldDefinition) HasHashFilter() bool {
	if fd.fieldDef == nil {
		return false
	}
	for _, arg := range getSearchArgs(fd.fieldDef) {
		if arg == "hash" {
			return true
		}
	}
	return false
}

func hasSearchDirective(fd *ast.FieldDefinition) bool {
	id := fd.Directives.ForName(searchDirective)
	return id != nil
}

func (fd *fieldDefinition) HasInterfaceArg() bool {
	if fd.fieldDef == nil {
		return false
	}
	return hasInterfaceArg(fd.fieldDef)
}

func hasInterfaceArg(fd *ast.FieldDefinition) bool {
	if !hasIDDirective(fd) {
		return false
	}
	interfaceArg := fd.Directives.ForName(idDirective).Arguments.ForName(idDirectiveInterfaceArg)
	if interfaceArg == nil {
		return false
	}

	value, _ := interfaceArg.Value.Value(nil)
	if val, ok := value.(bool); ok && val {
		return true
	}

	return false
}

// hasInverse checks if an inverse predicate is configured for an object.
func hasInverse(sch *ast.Schema, typ *ast.Definition, fd *ast.FieldDefinition) bool {
	// check that the @hasInverse directive is provided
	id := fd.Directives.ForName(inverseDirective)
	if id != nil {
		return true
	}

	// also check the reference type.
	refType := sch.Types[fd.Type.Name()]
	for _, refField := range refType.Fields {

		refFieldType := sch.Types[refField.Type.Name()]
		if refField.Type.Name() != typ.Name && !typ.OneOf(refFieldType.Interfaces...) {
			continue
		}

		refFieldDir := refField.Directives.ForName(inverseDirective)
		if refFieldDir == nil {
			continue
		}

		invField := refFieldDir.Arguments.ForName("field")
		if invField == nil {
			continue
		}

		invFieldName := invField.Value.Raw
		if invFieldName == fd.Name {
			return true
		}
	}
	return false
}

func isCustomType(sch *ast.Schema, t *ast.Type) bool {
	_, ok := inbuiltTypeToDgraph[t.Name()]
	return !ok && (sch.Types[t.Name()].Kind == ast.Object ||
		sch.Types[t.Name()].Kind == ast.Interface)
}

func isID(fd *ast.FieldDefinition) bool {
	return fd.Type.Name() == "ID"
}

func hasDefault(fd *ast.FieldDefinition) bool {
	return fd.Directives.ForName(defaultDirective) != nil
}

func (fd *fieldDefinition) HasOldValueDirective() bool {
	if fd.fieldDef == nil {
		return false
	}
	return hasOldValueDirective(fd.fieldDef)
}

func hasOldValueDirective(fd *ast.FieldDefinition) bool {
	id := fd.Directives.ForName(oldValueDirective)
	return id != nil
}

// OldValueFields returns the list of dot-separated field paths declared in
// the `fields` argument of @oldValue. Returns nil for the no-argument (scalar) form.
func (fd *fieldDefinition) OldValueFields() []string {
	if fd.fieldDef == nil {
		return nil
	}
	dir := fd.fieldDef.Directives.ForName(oldValueDirective)
	if dir == nil {
		return nil
	}
	fieldsArg := dir.Arguments.ForName("fields")
	if fieldsArg == nil {
		return nil
	}
	var paths []string
	for _, child := range fieldsArg.Value.Children {
		paths = append(paths, child.Value.Raw)
	}
	return paths
}

// OldValueFirst returns the `first` argument of the @oldValue directive on this field.
// Returns 0 when the argument is absent or non-positive (no limit).
func (fd *fieldDefinition) OldValueFirst() int {
	if fd.fieldDef == nil {
		return 0
	}
	dir := fd.fieldDef.Directives.ForName(oldValueDirective)
	if dir == nil {
		return 0
	}
	arg := dir.Arguments.ForName("first")
	if arg == nil || arg.Value.Raw == "" {
		return 0
	}
	n, err := strconv.Atoi(arg.Value.Raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// OldValueSort returns the `sort` argument of the @oldValue directive on this field.
// Returns "" when the argument is absent.
func (fd *fieldDefinition) OldValueSort() string {
	if fd.fieldDef == nil {
		return ""
	}
	dir := fd.fieldDef.Directives.ForName(oldValueDirective)
	if dir == nil {
		return ""
	}
	arg := dir.Arguments.ForName("sort")
	if arg == nil {
		return ""
	}
	return arg.Value.Raw
}

func (fd *fieldDefinition) Type() Type {
	if fd.fieldDef == nil {
		return nil
	}
	return &astType{
		typ:             fd.fieldDef.Type,
		inSchema:        fd.inSchema,
		dgraphPredicate: fd.dgraphPredicate,
	}
}

func (fd *fieldDefinition) ParentType() Type {
	return fd.parentType
}

// IsImmutableInverse returns true when this field (or its inverse peer) has
// @hasInverse(immutable: true). The edge is write-once: can be set on creation
// but cannot be reassigned or removed via a GraphQL mutation after that.
// Node-deletion cascade still clears the edge (existing Dgraph behaviour).
//
// We check both directions because immutable:true is often declared only on
// the scalar (child) side — e.g. PortalForm.forJobAd has immutable:true but
// JobAd.hasPortalForm has no @hasInverse at all. Without the peer check,
// srcField.IsImmutableInverse() would return false for JobAd.hasPortalForm
// and the rewriteObject enforcement block would be silently skipped.
func (fd *fieldDefinition) IsImmutableInverse() bool {
	if fd.fieldDef == nil {
		return false
	}
	// Direct check: this field itself carries @hasInverse(immutable: true).
	dir := fd.fieldDef.Directives.ForName(inverseDirective)
	if dir != nil {
		if immArg := dir.Arguments.ForName(inverseImmutableArg); immArg != nil && immArg.Value.Raw == "true" {
			return true
		}
	}
	// Peer check: the inverse field on the other side declares immutable: true.
	// This handles the canonical one-to-many pattern where only the scalar child
	// side (e.g. PortalForm.forJobAd) carries immutable:true.
	if inv := fd.Inverse(); inv != nil {
		if invFd, ok := inv.(*fieldDefinition); ok {
			invDir := invFd.fieldDef.Directives.ForName(inverseDirective)
			if invDir != nil {
				if immArg := invDir.Arguments.ForName(inverseImmutableArg); immArg != nil && immArg.Value.Raw == "true" {
					return true
				}
			}
		}
	}
	return false
}

// IsGenerateAdd returns false when this field has @generate(mutation: { add: false }),
// meaning it is hidden from AddXxxInput. Clients cannot supply the value on creation;
// @default and @transform still inject values during mutation rewriting.
func (fd *fieldDefinition) IsGenerateAdd() bool {
	if fd.fieldDef == nil {
		return true
	}
	return isFieldGenerateAdd(fd.fieldDef)
}

// IsGenerateUpdate returns false when this field has @generate(mutation: { update: false }),
// meaning it is hidden from XxxPatch. Clients cannot set it via update mutations;
// @default and @transform still inject values during mutation rewriting.
func (fd *fieldDefinition) IsGenerateUpdate() bool {
	if fd.fieldDef == nil {
		return true
	}
	return isFieldGenerateUpdate(fd.fieldDef)
}

func (fd *fieldDefinition) Inverse() FieldDefinition {
	if fd.fieldDef == nil {
		return nil
	}

	invDirective := fd.fieldDef.Directives.ForName(inverseDirective)
	if invDirective != nil {

		invFieldArg := invDirective.Arguments.ForName(inverseArg)
		if invFieldArg == nil {
			return nil // really not possible
		}

		typeWrapper := fd.Type()
		// typ must exist if the schema passed GQL validation
		typ := fd.inSchema.schema.Types[typeWrapper.Name()]

		// fld must exist if the schema passed our validation
		fld := typ.Fields.ForName(invFieldArg.Value.Raw)

		return &fieldDefinition{
			fieldDef:        fld,
			inSchema:        fd.inSchema,
			dgraphPredicate: fd.dgraphPredicate,
			parentType:      typeWrapper,
		}
	} else {
		// also check the inverse type especially when querying from an interface
		// and not the implemented type. In this case the interface won't have the
		// inverse field.
		typeWrapper := fd.Type()
		// typ must exist if the schema passed GQL validation
		typ := fd.inSchema.schema.Types[typeWrapper.Name()]

		for _, refField := range typ.Fields {

			refFieldType := fd.inSchema.schema.Types[refField.Type.Name()]
			if refField.Type.Name() != typ.Name &&
				!fd.inSchema.schema.Types[fd.ParentType().Name()].OneOf(refFieldType.Interfaces...) {
				continue
			}

			refFieldDir := refField.Directives.ForName(inverseDirective)
			if refFieldDir == nil {
				continue
			}

			invField := refFieldDir.Arguments.ForName("field")
			if invField == nil {
				continue
			}

			invFieldName := invField.Value.Raw
			if invFieldName == fd.Name() {
				return &fieldDefinition{
					fieldDef:        refField,
					inSchema:        fd.inSchema,
					dgraphPredicate: fd.dgraphPredicate,
					parentType:      typeWrapper,
				}
			}
		}
	}
	return nil
}

func (fd *fieldDefinition) WithMemberType(memberType string) FieldDefinition {
	// just need to return a copy of this fieldDefinition with type set to memberType
	return &fieldDefinition{
		fieldDef: &ast.FieldDefinition{
			Name:         fd.fieldDef.Name,
			Arguments:    fd.fieldDef.Arguments,
			DefaultValue: fd.fieldDef.DefaultValue,
			Type:         &ast.Type{NamedType: memberType},
			Directives:   fd.fieldDef.Directives,
			Position:     fd.fieldDef.Position,
		},
		inSchema:        fd.inSchema,
		dgraphPredicate: fd.dgraphPredicate,
		parentType:      fd.parentType,
	}
}

// ForwardEdge gets the field definition for a forward edge if this field is a reverse edge
// i.e. if it has a dgraph directive like
// @dgraph(name: "~movies")
func (fd *fieldDefinition) ForwardEdge() FieldDefinition {
	dd := fd.fieldDef.Directives.ForName(dgraphDirective)
	if dd == nil {
		return nil
	}

	arg := dd.Arguments.ForName(dgraphPredArg)
	if arg == nil {
		return nil // really not possible
	}
	name := arg.Value.Raw

	if !strings.HasPrefix(name, "~") && !strings.HasPrefix(name, "<~") {
		return nil
	}

	fedge := strings.Trim(name, "<~>")
	typeWrapper := fd.Type()
	// typ must exist if the schema passed GQL validation
	typ := fd.inSchema.schema.Types[typeWrapper.Name()]

	var fld *ast.FieldDefinition
	// Have to range through all the fields and find the correct forward edge. This would be
	// expensive and should ideally be cached on schema update.
	for _, field := range typ.Fields {
		dir := field.Directives.ForName(dgraphDirective)
		if dir == nil {
			continue
		}
		predArg := dir.Arguments.ForName(dgraphPredArg)
		if predArg == nil || predArg.Value.Raw == "" {
			continue
		}
		if predArg.Value.Raw == fedge {
			fld = field
			break
		}
	}

	return &fieldDefinition{
		fieldDef:        fld,
		inSchema:        fd.inSchema,
		dgraphPredicate: fd.dgraphPredicate,
		parentType:      typeWrapper,
	}
}

func (fd *fieldDefinition) GetAuthMeta() *authorization.AuthMeta {
	return fd.inSchema.meta.authMeta
}

func (fd *fieldDefinition) LookupStrategy() string {
	if fd.fieldDef == nil {
		return ""
	}
	dir := fd.fieldDef.Directives.ForName("search")
	if dir == nil {
		return ""
	}
	arg := dir.Arguments.ForName("strategy")
	if arg == nil || arg.Value == nil {
		return ""
	}
	return arg.Value.Raw
}

func (fd *fieldDefinition) BypassAuth() bool {
	if fd == nil || fd.fieldDef == nil {
		return false
	}
	return fd.fieldDef.Directives.ForName(bypassAuthDirective) != nil
}

func (fd *fieldDefinition) BypassAuthIf() string {
	if fd == nil || fd.fieldDef == nil {
		return ""
	}
	dir := fd.fieldDef.Directives.ForName(bypassAuthDirective)
	if dir == nil {
		return ""
	}
	if v := dir.Arguments.ForName("if"); v != nil && v.Value != nil {
		return strings.TrimSpace(v.Value.Raw)
	}
	return ""
}

func (fd *fieldDefinition) BypassAuthExcept() []string {
	if fd == nil || fd.fieldDef == nil {
		return nil
	}
	dir := fd.fieldDef.Directives.ForName(bypassAuthDirective)
	if dir == nil {
		return nil
	}
	v := dir.Arguments.ForName("except")
	if v == nil {
		return nil
	}
	var except []string
	for _, item := range v.Value.Children {
		except = append(except, item.Value.Raw)
	}
	return except
}

func (fd *fieldDefinition) EvaluateBypassAuth(authVariables map[string]interface{}) bool {
	if fd == nil || fd.fieldDef == nil {
		return false
	}
	dir := fd.fieldDef.Directives.ForName(bypassAuthDirective)
	if dir == nil {
		return false
	}
	cond := fd.BypassAuthIf()
	if cond == "" {
		return true
	}
	targetTypeName := ""
	if fd.Type() != nil {
		targetTypeName = fd.Type().Name()
	}
	return evaluateBypassAuthCondition(targetTypeName, cond, authVariables)
}

func (t *astType) Name() string {
	if t == nil || t.typ == nil {
		return ""
	}
	if t.typ.NamedType == "" {
		if t.typ.Elem == nil {
			return ""
		}
		return t.typ.Elem.NamedType
	}
	return t.typ.NamedType
}

func (t *astType) DgraphName() string {
	if t == nil || t.typ == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return ""
	}
	typeDef := t.inSchema.schema.Types[t.typ.Name()]
	name := typeName(typeDef)
	if name != "" {
		return name
	}
	return t.Name()
}

func (t *astType) Nullable() bool {
	if t == nil || t.typ == nil {
		return true
	}
	return !t.typ.NonNull
}

func (t *astType) IsInterface() bool {
	if t == nil || t.typ == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return false
	}
	typeDef := t.inSchema.schema.Types[t.typ.Name()]
	if typeDef == nil {
		return false
	}
	return typeDef.Kind == ast.Interface
}

func (t *astType) IsUnion() bool {
	if t == nil || t.typ == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return false
	}
	typeDef := t.inSchema.schema.Types[t.typ.Name()]
	if typeDef == nil {
		return false
	}
	return typeDef.Kind == ast.Union
}

func (t *astType) UnionMembers(memberTypesList []interface{}) []Type {
	if t == nil || t.typ == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return nil
	}
	typeDef := t.inSchema.schema.Types[t.typ.Name()]
	if typeDef == nil {
		return nil
	}
	var memberTypes []Type
	if (memberTypesList) == nil {
		// if no specific members were requested, find out all the members of this union
		for _, typName := range typeDef.Types {
			memberTypes = append(memberTypes, &astType{
				typ:             &ast.Type{NamedType: typName},
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
			})
		}
	} else {
		// else return wrapper for only the members which were requested
		for _, typName := range memberTypesList {
			memberTypes = append(memberTypes, &astType{
				typ:             &ast.Type{NamedType: typName.(string)},
				inSchema:        t.inSchema,
				dgraphPredicate: t.dgraphPredicate,
			})
		}
	}
	return memberTypes
}

func (t *astType) ListType() Type {
	if t == nil || t.typ == nil || t.typ.Elem == nil {
		return nil
	}
	return &astType{
		typ:             t.typ.Elem,
		inSchema:        t.inSchema,
		dgraphPredicate: t.dgraphPredicate}
}

// DgraphPredicate returns the name of the predicate in Dgraph that represents this
// type's field fld.  Mostly this will be type_name.field_name,.
func (t *astType) DgraphPredicate(fld string) string {
	if t == nil || t.dgraphPredicate == nil {
		return ""
	}
	return t.dgraphPredicate[t.Name()][fld]
}

func (t *astType) String() string {
	if t == nil {
		return ""
	}

	var sb strings.Builder
	// give it enough space in case it happens to be `[t.Name()!]!`
	sb.Grow(len(t.Name()) + 4)

	if t.ListType() == nil {
		x.Check2(sb.WriteString(t.Name()))
	} else {
		// There's no lists of lists, so this needn't be recursive
		x.Check2(sb.WriteRune('['))
		x.Check2(sb.WriteString(t.Name()))
		if !t.ListType().Nullable() {
			x.Check2(sb.WriteRune('!'))
		}
		x.Check2(sb.WriteRune(']'))
	}

	if !t.Nullable() {
		x.Check2(sb.WriteRune('!'))
	}

	return sb.String()
}

func (t *astType) IDField() FieldDefinition {
	if t == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return nil
	}
	def := t.inSchema.schema.Types[t.Name()]
	if def == nil {
		return nil
	}
	// If the field is of ID type but it is an external field,
	// then it is stored in Dgraph as string type with Hash index.
	// So the this field is actually not stored as ID type.
	if (def.Kind != ast.Object && def.Kind != ast.Interface) || hasExtends(def) {
		return nil
	}

	for _, fd := range def.Fields {
		if isID(fd) {
			return &fieldDefinition{
				fieldDef:   fd,
				inSchema:   t.inSchema,
				parentType: t,
			}
		}
	}

	return nil
}

func (t *astType) PasswordField() FieldDefinition {
	if t == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return nil
	}
	def := t.inSchema.schema.Types[t.Name()]
	if def == nil {
		return nil
	}
	if def.Kind != ast.Object && def.Kind != ast.Interface {
		return nil
	}

	fd := getPasswordField(def)
	if fd == nil {
		return nil
	}

	return &fieldDefinition{
		fieldDef:   fd,
		inSchema:   t.inSchema,
		parentType: t,
	}
}

func (t *astType) XIDFields() []FieldDefinition {
	if t == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return nil
	}
	def := t.inSchema.schema.Types[t.Name()]
	if def == nil {
		return nil
	}
	if def.Kind != ast.Object && def.Kind != ast.Interface {
		return nil
	}

	// If field is of ID type but it is an external field,
	// then it is stored in Dgraph as string type with Hash index.
	// So it should be returned as an XID Field.
	var xids []FieldDefinition
	for _, fd := range def.Fields {
		if hasIDDirective(fd) || (hasExternal(fd) && isID(fd)) {
			xids = append(xids, &fieldDefinition{
				fieldDef:   fd,
				inSchema:   t.inSchema,
				parentType: t,
			})
		}
	}
	// XIDs are sorted by name to ensure consistency.
	sort.Slice(xids, func(i, j int) bool { return xids[i].Name() < xids[j].Name() })
	return xids
}

// InterfaceImplHasAuthRules checks if an interface's implementation has auth rules.
func (t *astType) InterfaceImplHasAuthRules() bool {
	if t == nil || t.inSchema == nil || t.inSchema.schema == nil {
		return false
	}
	schema := t.inSchema.schema
	types := schema.Types
	if typ, ok := types[t.Name()]; !ok || typ.Kind != ast.Interface {
		return false
	}

	for implName, implements := range schema.Implements {
		for _, intrface := range implements {
			if intrface.Name != t.Name() {
				continue
			}
			if val, ok := t.inSchema.authRules[implName]; ok && val.Rules != nil {
				return true
			}
		}
	}
	return false
}

func (t *astType) Interfaces() []string {
	interfaces := t.inSchema.schema.Types[t.typ.Name()].Interfaces
	if len(interfaces) == 0 {
		return nil
	}

	// Look up the interface types in the schema and find their typeName which could have been
	// overwritten using @dgraph(type: ...)
	names := make([]string, 0, len(interfaces))
	for _, intr := range interfaces {
		i := t.inSchema.schema.Types[intr]
		name := intr
		if n := typeName(i); n != "" {
			name = n
		}
		names = append(names, name)
	}
	return names
}

func (t *astType) ImplementingTypes() []Type {
	objects := t.inSchema.schema.PossibleTypes[t.typ.Name()]
	if len(objects) == 0 {
		return nil
	}
	types := make([]Type, 0, len(objects))
	for _, typ := range objects {
		types = append(types, &astType{
			typ:             &ast.Type{NamedType: typ.Name},
			inSchema:        t.inSchema,
			dgraphPredicate: t.dgraphPredicate,
		})
	}
	return types
}

// CheckNonNulls checks that any non nullables in t are present in obj.
// Fields of type ID are not checked, nor is any exclusion.
//
// For our reference types for adding/linking objects, we'd like to have something like
//
//	input PostRef {
//		id: ID!
//	}
//
//	input PostNew {
//		title: String!
//		text: String
//		author: AuthorRef!
//	}
//
// and then have something like this
//
// input PostNewOrReference = PostRef | PostNew
//
//	input AuthorNew {
//	  ...
//	  posts: [PostNewOrReference]
//	}
//
// but GraphQL doesn't allow union types in input, so best we can do is
//
//	input PostRef {
//		id: ID
//		title: String
//		text: String
//		author: AuthorRef
//	}
//
// and then check ourselves that either there's an ID, or there's all the bits to
// satisfy a valid post.
func (t *astType) EnsureNonNulls(obj map[string]interface{}, exclusion string) error {
	for _, fld := range t.inSchema.schema.Types[t.Name()].Fields {
		if fld.Type.NonNull && !isID(fld) && !hasDefault(fld) && fld.Name != exclusion &&
			t.inSchema.customDirectives[t.Name()][fld.Name] == nil {
			if val, ok := obj[fld.Name]; !ok || val == nil {
				return errors.Errorf(
					"type %s requires a value for field %s, but no value present",
					t.Name(), fld.Name)
			}
		}
	}
	return nil
}

func getAsPathParamValue(val interface{}) string {
	switch v := val.(type) {
	case json.RawMessage:
		var temp interface{}
		_ = Unmarshal(v, &temp) // this can't error, as it was marshalled earlier
		return getAsPathParamValue(temp)
	case string:
		return v
	case []interface{}:
		return getAsInterfaceSliceInPath(v)
	case map[string]interface{}:
		return getAsMapInPath(v)
	default:
		return fmt.Sprintf("%v", val)
	}
}

func getAsInterfaceSliceInPath(slice []interface{}) string {
	var b strings.Builder
	size := len(slice)
	for i := range size {
		b.WriteString(getAsPathParamValue(slice[i]))
		if i != size-1 {
			b.WriteString(",")
		}
	}
	return b.String()
}

func getAsMapInPath(object map[string]interface{}) string {
	var b strings.Builder
	size := len(object)
	i := 1

	keys := make([]string, 0, size)
	for k := range object {
		keys = append(keys, k)
	}
	// ensure fixed order in output
	sort.Strings(keys)

	for _, k := range keys {
		b.WriteString(k)
		b.WriteString(",")
		b.WriteString(getAsPathParamValue(object[k]))
		if i != size {
			b.WriteString(",")
		}
		i++
	}
	return b.String()
}

func setQueryParamValue(queryParams url.Values, key string, val interface{}) {
	switch v := val.(type) {
	case json.RawMessage:
		var temp interface{}
		_ = Unmarshal(v, &temp) // this can't error, as it was marshalled earlier
		setQueryParamValue(queryParams, key, temp)
	case string:
		queryParams.Add(key, v)
	case []interface{}:
		setInterfaceSliceInQuery(queryParams, key, v)
	case map[string]interface{}:
		setMapInQuery(queryParams, key, v)
	default:
		queryParams.Add(key, fmt.Sprintf("%v", val))
	}
}

func setInterfaceSliceInQuery(queryParams url.Values, key string, slice []interface{}) {
	for _, val := range slice {
		setQueryParamValue(queryParams, key, val)
	}
}

func setMapInQuery(queryParams url.Values, key string, object map[string]interface{}) {
	for k, v := range object {
		k = fmt.Sprintf("%s[%s]", key, k)
		setQueryParamValue(queryParams, k, v)
	}
}

func SubstituteVarsInURL(rawURL string, vars map[string]interface{}) (string,
	error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}

	// Parse variables from path params.
	elems := strings.Split(u.Path, "/")
	rawPathSegments := make([]string, len(elems))
	for idx, elem := range elems {
		if strings.HasPrefix(elem, "$") {
			// see https://swagger.io/docs/specification/serialization/ to refer how different
			// kinds of parameters get serialized when they appear in path
			elems[idx] = getAsPathParamValue(vars[elem[1:]])
			rawPathSegments[idx] = url.PathEscape(elems[idx])
		} else {
			rawPathSegments[idx] = elem
		}
	}
	// we need both of them to make sure u.String() works correctly
	u.Path = strings.Join(elems, "/")
	u.RawPath = strings.Join(rawPathSegments, "/")

	// Parse variables from query params.
	q := u.Query()
	for k := range q {
		val := q.Get(k)
		if strings.HasPrefix(val, "$") {
			qv, ok := vars[val[1:]]
			if !ok {
				q.Del(k)
				continue
			}
			if qv == nil {
				qv = ""
			}
			// this ensures that any values added for this key by us are preserved,
			// while the value with $ is removed, as that will be the first value in list
			q[k] = q[k][1:]
			// see https://swagger.io/docs/specification/serialization/ to refer how different
			// kinds of parameters get serialized when they appear in query
			setQueryParamValue(q, k, qv)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func parseAsGraphQLArg(bodyTemplate string) (*ast.Value, error) {
	// bodyTemplate is always formed like { k1: 3.4, k2: $var, k3: "string", ...},
	// so the `input` arg here will have an object value after parsing
	doc, err := parser.ParseQuery(&ast.Source{Input: `query { dummy(input:` + bodyTemplate + `) }`})
	if err != nil {
		return nil, err
	}
	return doc.Operations[0].SelectionSet[0].(*ast.Field).Arguments[0].Value, nil
}

func parseAsJSONTemplate(value *ast.Value, vars map[string]bool, strictJSON bool) (interface{}, error) {
	switch value.Kind {
	case ast.ObjectValue:
		m := make(map[string]interface{})
		for _, elem := range value.Children {
			elemVal, err := parseAsJSONTemplate(elem.Value, vars, strictJSON)
			if err != nil {
				return nil, err
			}
			m[elem.Name] = elemVal
		}
		return m, nil
	case ast.ListValue:
		var l []interface{}
		for _, elem := range value.Children {
			elemVal, err := parseAsJSONTemplate(elem.Value, vars, strictJSON)
			if err != nil {
				return nil, err
			}
			l = append(l, elemVal)
		}
		return l, nil
	case ast.Variable:
		vars[value.Raw] = true
		return value.String(), nil
	case ast.IntValue:
		return strconv.ParseInt(value.Raw, 10, 64)
	case ast.FloatValue:
		return strconv.ParseFloat(value.Raw, 64)
	case ast.BooleanValue:
		return strconv.ParseBool(value.Raw)
	case ast.StringValue:
		return value.Raw, nil
	case ast.BlockValue, ast.EnumValue:
		if strictJSON {
			return nil, fmt.Errorf("found unexpected value: %s", value.String())
		}
		return value.Raw, nil
	case ast.NullValue:
		return nil, nil
	default:
		return nil, fmt.Errorf("unknown value kind: %d, for value: %s", value.Kind, value.String())
	}
}

// Given a template for a body with variables defined, this function parses the body
// and converts it into a JSON representation and returns that. It also returns a list of the
// variable names that are required by this template.
// for e.g.
// { author: $id, post: { id: $postID }}
// would return
// { "author" : "$id", "post": { "id": "$postID" }} and { "id": true, "postID": true}
// If the final result is not a valid JSON, then an error is returned.
//
// In strictJSON mode block strings and enums are invalid and throw an error.
// strictJSON should be false when the body template is being used for custom graphql arg parsing,
// otherwise it should be true.
func parseBodyTemplate(body string, strictJSON bool) (interface{}, map[string]bool, error) {
	if strings.TrimSpace(body) == "" {
		return nil, nil, nil
	}

	parsedBodyTemplate, err := parseAsGraphQLArg(body)
	if err != nil {
		return nil, nil, err
	}

	requiredVariables := make(map[string]bool)
	jsonTemplate, err := parseAsJSONTemplate(parsedBodyTemplate, requiredVariables, strictJSON)
	if err != nil {
		return nil, nil, err
	}

	return jsonTemplate, requiredVariables, nil
}

func isVar(key string) bool {
	return strings.HasPrefix(key, "$")
}

func substituteVarInMapInBody(object, variables map[string]interface{}) map[string]interface{} {
	objCopy := make(map[string]interface{}, len(object))
	for k, v := range object {
		switch val := v.(type) {
		case string:
			if isVar(val) {
				if vval, ok := variables[val[1:]]; ok {
					objCopy[k] = vval
				}
			} else {
				objCopy[k] = val
			}
		case map[string]interface{}:
			objCopy[k] = substituteVarInMapInBody(val, variables)
		case []interface{}:
			objCopy[k] = substituteVarInSliceInBody(val, variables)
		default:
			objCopy[k] = val
		}
	}
	return objCopy
}

func substituteVarInSliceInBody(slice []interface{}, variables map[string]interface{}) []interface{} {
	sliceCopy := make([]interface{}, len(slice))
	for k, v := range slice {
		switch val := v.(type) {
		case string:
			if isVar(val) {
				sliceCopy[k] = variables[val[1:]]
			} else {
				sliceCopy[k] = val
			}
		case map[string]interface{}:
			sliceCopy[k] = substituteVarInMapInBody(val, variables)
		case []interface{}:
			sliceCopy[k] = substituteVarInSliceInBody(val, variables)
		default:
			sliceCopy[k] = val
		}
	}
	return sliceCopy
}

// Given a JSON representation for a body with variables defined, this function substitutes
// the variables and returns the final JSON.
// for e.g.
//
//	{
//			"author" : "$id",
//			"name" : "Jerry",
//			"age" : 23,
//			"post": {
//				"id": "$postID"
//			}
//	}
//
// with variables {"id": "0x3",	postID: "0x9"}
// should return
//
//	{
//			"author" : "0x3",
//			"name" : "Jerry",
//			"age" : 23,
//			"post": {
//				"id": "0x9"
//			}
//	}
func SubstituteVarsInBody(jsonTemplate interface{}, variables map[string]interface{}) interface{} {
	if jsonTemplate == nil {
		return nil
	}

	switch val := jsonTemplate.(type) {
	case string:
		if isVar(val) {
			return variables[val[1:]]
		}
	case map[string]interface{}:
		return substituteVarInMapInBody(val, variables)
	case []interface{}:
		return substituteVarInSliceInBody(val, variables)
	}

	// this must be a hard-coded scalar, so just return as it is
	return jsonTemplate
}

// FieldOriginatedFrom returns the interface from which given field was inherited.
// If the field wasn't inherited, but belonged to this type,then type is returned.
// Otherwise, nil is returned. Along with type definition we return boolean flag true if field
// is inherited from interface.
func (t *astType) FieldOriginatedFrom(fieldName string) (Type, bool) {

	astTyp := &astType{
		inSchema:        t.inSchema,
		dgraphPredicate: t.dgraphPredicate,
	}

	for _, implements := range t.inSchema.schema.Implements[t.Name()] {
		if implements.Fields.ForName(fieldName) != nil {
			astTyp.typ = &ast.Type{
				NamedType: implements.Name,
			}
			return astTyp, true
		}
	}

	if t.inSchema.schema.Types[t.Name()].Fields.ForName(fieldName) != nil {
		astTyp.typ = &ast.Type{
			NamedType: t.inSchema.schema.Types[t.Name()].Name,
		}
		return astTyp, false
	}

	return nil, false
}

// buildGraphqlRequestFields will build graphql request body from ast.
// for eg:
//
//	Hello{
//		name {
//			age
//		}
//		friend
//	}
//
// will return
//
//	{
//		name {
//			age
//		}
//		friend
//	}
func buildGraphqlRequestFields(writer *bytes.Buffer, field *ast.Field) {
	// Add beginning curly braces
	if len(field.SelectionSet) == 0 {
		return
	}
	writer.WriteString("{\n")
	for i := range field.SelectionSet {
		castedField := field.SelectionSet[i].(*ast.Field)
		writer.WriteString(castedField.Name)

		if len(castedField.Arguments) > 0 {
			writer.WriteString("(")
			for idx, arg := range castedField.Arguments {
				if idx != 0 {
					writer.WriteString(", ")
				}
				writer.WriteString(arg.Name)
				writer.WriteString(": ")
				writer.WriteString(arg.Value.String())
			}
			writer.WriteString(")")
		}

		if len(castedField.SelectionSet) > 0 {
			// recursively add fields.
			buildGraphqlRequestFields(writer, castedField)
		}
		writer.WriteString("\n")
	}
	// Add ending curly braces
	writer.WriteString("}")
}

// parseRequiredArgsFromGQLRequest parses a GraphQL request and gets the arguments required by it.
func parseRequiredArgsFromGQLRequest(req string) (map[string]bool, error) {
	// Single request would be of the form query($id: ID!) { userName(id: $id)}
	// There are two ( here, one for defining the variables and other for the query arguments.
	// We need to fetch the query arguments here.

	// The request can contain nested arguments/variables as well, so we get the args here and
	// then wrap them with { } to pass to parseBodyTemplate to get the required fields.

	bracket := strings.Index(req, "{")
	req = req[bracket:]
	args := req[strings.Index(req, "(")+1 : strings.LastIndex(req, ")")]
	_, rf, err := parseBodyTemplate("{"+args+"}", false)
	return rf, err
}
