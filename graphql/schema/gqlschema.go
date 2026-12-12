/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"fmt"
	"sort"
	"strings"

	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/gqlerror"
	"github.com/dgraph-io/gqlparser/v2/parser"
)

const (
	inverseDirective    = "hasInverse"
	inverseArg          = "field"
	inverseImmutableArg = "immutable"

	searchDirective = "search"
	searchArgs      = "by"

	dgraphDirective    = "dgraph"
	dgraphTypeArg      = "type"
	dgraphPredArg      = "pred"
	embeddingDirective = "embedding"
	orderedDirective   = "ordered"

	idDirective                  = "id"
	idDirectiveInterfaceArg      = "interface"
	subscriptionDirective        = "withSubscription"
	secretDirective              = "secret"
	authDirective                = "auth"
	customDirective              = "custom"
	remoteDirective              = "remote" // types with this directive are not stored in Dgraph.
	remoteResponseDirective      = "remoteResponse"
	lambdaDirective              = "lambda"
	lambdaOnMutateDirective      = "lambdaOnMutate"
	defaultDirective             = "default"
	transformDirective           = "transform"
	validateDirective            = "validate"
	postValidateDirective        = "postValidate"
	referenceScopeDirective      = "referenceScope"
	tenantDirective              = "tenant"
	foundByDirective             = "foundBy"
	discoveryDirective           = "discovery"
	grantsDirective              = "grants"
	accessDirective              = "access"
	scopeDirective               = "scope"
	oldValueDirective            = "oldValue"
	cascadeDeleteDirective       = "cascadeDelete"
	softDeleteDirective          = "softDelete"
	restrictDeleteDirective      = "restrictDelete"
	cascadeAuthDirective         = "cascadeAuth"
	cascadeAuthPolicyDirective   = "cascadeAuthPolicy"
	authVariablesDirective       = "authVariables"
	bypassAuthDirective          = "bypassAuth"
	passiveSubscriptionDirective = "passiveSubscription"

	generateDirective       = "generate"
	generateQueryArg        = "query"
	generateGetField        = "get"
	generateQueryField      = "query"
	generatePasswordField   = "password"
	generateAggregateField  = "aggregate"
	generateMutationArg     = "mutation"
	generateAddField        = "add"
	generateUpdateField     = "update"
	generateDeleteField     = "delete"
	generateSubscriptionArg = "subscription"

	cascadeDirective = "cascade"
	cascadeArg       = "fields"

	cacheControlDirective   = "cacheControl"
	dryRunDirective         = "dryRun"
	includeDeletedDirective = "includeDeleted"
	CacheControlHeader      = "Cache-Control"

	// Directives to support Apollo Federation
	apolloKeyDirective      = "key"
	apolloKeyArg            = "fields"
	apolloExternalDirective = "external"
	apolloExtendsDirective  = "extends"
	apolloRequiresDirective = "requires"
	apolloProvidesDirective = "provides"

	// custom directive args and fields
	dqlArg      = "dql"
	httpArg     = "http"
	httpUrl     = "url"
	httpMethod  = "method"
	httpBody    = "body"
	httpGraphql = "graphql"
	mode        = "mode"
	BATCH       = "BATCH"
	SINGLE      = "SINGLE"
	SSE         = "SSE"

	// geo type names and fields
	Point        = "Point"
	Polygon      = "Polygon"
	MultiPolygon = "MultiPolygon"
	Latitude     = "latitude"
	Longitude    = "longitude"
	Points       = "points"
	Coordinates  = "coordinates"
	Polygons     = "polygons"

	deprecatedDirective = "deprecated"
	NumUid              = "numUids"
	Msg                 = "msg"

	Typename = "__typename"

	// schemaExtras is everything that gets added to an input schema to make it
	// GraphQL valid and for the completion algorithm to use to build in search
	// capability into the schema.

	// Just remove directive definitions and not the input types
	schemaInputs = `
"""
The Int64 scalar type represents a signed 64‐bit numeric non‐fractional value.
Int64 can represent values in range [-(2^63),(2^63 - 1)].
"""
scalar Int64

"""
The DateTime scalar type represents date and time as a string in RFC3339 format.
For example: "1985-04-12T23:20:50.52Z" represents 20 mins 50.52 secs after the 23rd hour of Apr 12th 1985 in UTC.
"""
scalar DateTime

input IntRange{
	min: Int!
	max: Int!
}

input FloatRange{
	min: Float!
	max: Float!
}

input Int64Range{
	min: Int64!
	max: Int64!
}

input DateTimeRange{
	min: DateTime!
	max: DateTime!
}

input StringRange{
	min: String!
	max: String!
}

enum DgraphIndex {
	int
	int64
	float
	bool
	hash
	exact
	term
	fulltext
	trigram
	regexp
	year
	month
	day
	hour
	geo
	hnsw
}

input AuthRule {
	and: [AuthRule]
	or: [AuthRule]
	not: AuthRule
	rule: String
	tenantRule: String
}

enum HTTPMethod {
	GET
	POST
	PUT
	PATCH
	DELETE
}

enum Mode {
	BATCH
	SINGLE SSE
}

input CustomHTTP {
	url: String!
	method: HTTPMethod!
	body: String
	graphql: String
	mode: Mode
	forwardHeaders: [String!]
	secretHeaders: [String!]
	introspectionHeaders: [String!]
	skipIntrospection: Boolean
}

input DgraphDefault {
	value: String
	expr: String
	evaluationOrder: Int
	"""
	When set, overrides the engine's computed isRefOnly result for the sub-object
	produced by this @default expression.
	  true  — treat the sub-object as a pure cross-reference regardless of which
	          non-@id fields the expression includes (e.g. a required email field
	          included only to satisfy the schema, not as node content).
	  false — always treat the sub-object as a full node definition.
	  null  — (default) let the engine compute isRefOnly normally.
	"""
	refOnly: Boolean
}

input DgraphTransform {
	expr: String
	evaluationOrder: Int
}

input DgraphValidate {
	rule: String
	expr: String
	reason: String
}

input DgraphPostValidate {
	expr:   String
	reason: String
}

input DgraphCascadeDelete {
	onlyIfOrphan: Boolean
	onlyIfOrphanScope: String
	filter: String
	depth: Int
}

type Point {
	longitude: Float!
	latitude: Float!
}

input PointRef {
	longitude: Float!
	latitude: Float!
}

input NearFilter {
	distance: Float!
	coordinate: PointRef!
}

input PointGeoFilter {
	near: NearFilter
	within: WithinFilter
}

type PointList {
	points: [Point!]!
}

input PointListRef {
	points: [PointRef!]!
}

type Polygon {
	coordinates: [PointList!]!
}

input PolygonRef {
	coordinates: [PointListRef!]!
}

type MultiPolygon {
	polygons: [Polygon!]!
}

input MultiPolygonRef {
	polygons: [PolygonRef!]!
}

input WithinFilter {
	polygon: PolygonRef!
}

input ContainsFilter {
	point: PointRef
	polygon: PolygonRef
}

input IntersectsFilter {
	polygon: PolygonRef
	multiPolygon: MultiPolygonRef
}

input PolygonGeoFilter {
	near: NearFilter
	within: WithinFilter
	contains: ContainsFilter
	intersects: IntersectsFilter
}

input GenerateQueryParams {
	get: Boolean
	query: Boolean
	password: Boolean
	aggregate: Boolean
}

input GenerateMutationParams {
	add: Boolean
	update: Boolean
	delete: Boolean
}
`
	directiveDefs = `
directive @hasInverse(field: String!, immutable: Boolean) on FIELD_DEFINITION
directive @search(by: [String!], strategy: LookupStrategy = DYNAMIC) on FIELD_DEFINITION
directive @embedding(provider: String, model: String, parameters: String) on FIELD_DEFINITION
directive @ordered(count: Boolean) on FIELD_DEFINITION
directive @dgraph(type: String, pred: String) on OBJECT | INTERFACE | FIELD_DEFINITION
directive @id(interface: Boolean) on FIELD_DEFINITION
directive @default(value: String, expr: String, evaluationOrder: Int, refOnly: Boolean, add: DgraphDefault, update: DgraphDefault) on FIELD_DEFINITION
directive @transform(expr: String, evaluationOrder: Int, add: DgraphTransform, update: DgraphTransform) on FIELD_DEFINITION
directive @cascadeDelete(onlyIfOrphan: Boolean, onlyIfOrphanScope: String, filter: String, depth: Int, authMode: String, soft: Boolean, refuseIf: String, refuseReason: String) on FIELD_DEFINITION
directive @softDelete(flag: String, at: String, unit: String, picked: String, required: Boolean, limit: Int, pending: String, includeClaim: String) on OBJECT | INTERFACE
directive @restrictDelete on FIELD_DEFINITION
directive @length(max: Int!) on FIELD_DEFINITION | OBJECT | INTERFACE | SCHEMA
input AuthVariable { key: String! value: [String!]! }
directive @authVariables(vars: [AuthVariable!]!) on OBJECT | INTERFACE
enum CascadeAuthVariableContext { self parent adaptive }
enum CascadeAuthOperation { query add update delete }
enum CascadeAuthStrategy { FORWARD REVERSE AUTO }
enum LookupStrategy { FORWARD REVERSE DYNAMIC }
enum AccessScope { TENANT SHARED }
enum ScopePlane { tenant control }
input FilterMetadata { lookup: LookupStrategy }
enum DateTimeGranularity { year quarter month fortnight week day hour }
type GroupByKeyValue { path: String! value: String }
input InterfaceMergePolicy { interface: String! merge: String! operations: [CascadeAuthOperation!] }
directive @cascadeAuth(operations: [CascadeAuthOperation!], depth: Int, bidirectional: Boolean, variableContext: CascadeAuthVariableContext, interfaceOnly: Boolean, strategy: CascadeAuthStrategy, rule: String, deleteAs: CascadeAuthOperation) on FIELD_DEFINITION
directive @cascadeAuthPolicy(aggregation: String, skipBidirectional: Boolean, skip: Boolean, rule: String) on OBJECT | INTERFACE
directive @bypassAuth(except: [String!], if: String) on FIELD_DEFINITION

directive @validate(rule: String, expr: String, reason: String, rules: [DgraphValidate], add: [DgraphValidate], update: [DgraphValidate], trash: [DgraphValidate], restore: [DgraphValidate]) on FIELD_DEFINITION | OBJECT | INTERFACE
directive @postValidate(expr: String, reason: String, rules: [DgraphPostValidate], add: [DgraphPostValidate], update: [DgraphPostValidate], trash: [DgraphPostValidate], restore: [DgraphPostValidate]) on OBJECT | INTERFACE
directive @referenceScope(claim: String!, path: String!) on OBJECT | INTERFACE
directive @tenant(claim: String, name: String, discovery: [String!], directive: String) on OBJECT
directive @grants on OBJECT | INTERFACE
directive @access(scope: AccessScope!) on OBJECT | INTERFACE
directive @scope(plane: ScopePlane!) on OBJECT | INTERFACE
directive @foundBy(claim: String!) on FIELD_DEFINITION
directive @discovery(query: String!, claim: String, everywhere: [String!], only: [String!]) on FIELD_DEFINITION
directive @oldValue(fields: [String!], first: Int, sort: String) on FIELD_DEFINITION
directive @withSubscription on OBJECT | INTERFACE | FIELD_DEFINITION
directive @secret(field: String!, pred: String) on OBJECT | INTERFACE
directive @auth(
	mergeInto: String
	# When true on an interface, the interface's auth rules are AND-merged into all
	# implementing concrete types AFTER Stage 3 cascade expansion (see auth.go Stage 4).
	# This ensures the check applies to every access path — both own auth and cascade
	# branches — so for OR-policy types: AND(manageable, OR(base, cascade))
	# = OR(AND(base, manageable), AND(cascade, manageable)).
	mergeAfterCascade: Boolean
	password: AuthRule
	query: AuthRule,
	add: AuthRule,
	update: AuthRule,
	delete: AuthRule,
	interfacePolicy: [InterfaceMergePolicy!]) on OBJECT | INTERFACE
directive @custom(http: CustomHTTP, dql: String) on FIELD_DEFINITION
directive @remote on OBJECT | INTERFACE | UNION | INPUT_OBJECT | ENUM
directive @remoteResponse(name: String) on FIELD_DEFINITION
directive @cascade(fields: [String]) on FIELD
directive @lambda on FIELD_DEFINITION
directive @lambdaOnMutate(add: Boolean, update: Boolean, delete: Boolean) on OBJECT | INTERFACE
directive @passiveSubscription on FIELD_DEFINITION | FIELD
directive @cacheControl(maxAge: Int!) on QUERY
directive @dryRun(enabled: Boolean = false) on MUTATION
directive @includeDeleted(enabled: Boolean = false) on QUERY | MUTATION | SUBSCRIPTION
directive @generate(
	query: GenerateQueryParams,
	mutation: GenerateMutationParams,
	subscription: Boolean) on OBJECT | INTERFACE | FIELD_DEFINITION
`
	// see: https://www.apollographql.com/docs/federation/gateway/#custom-directive-support
	// So, we should only add type system directives here.
	// Even with type system directives, there is a bug in Apollo Federation due to which the
	// directives having non-scalar args cause issues in schema stitching in gateway.
	// See: https://github.com/apollographql/apollo-server/issues/3655
	// So, such directives have to be missed too.
	apolloSupportedDirectiveDefs = `
directive @hasInverse(field: String!, immutable: Boolean) on FIELD_DEFINITION
directive @search(by: [String!], strategy: LookupStrategy = DYNAMIC) on FIELD_DEFINITION
directive @embedding(provider: String, model: String, parameters: String) on FIELD_DEFINITION
directive @ordered(count: Boolean) on FIELD_DEFINITION
directive @dgraph(type: String, pred: String) on OBJECT | INTERFACE | FIELD_DEFINITION
directive @id(interface: Boolean) on FIELD_DEFINITION
directive @default(value: String, expr: String, evaluationOrder: Int, refOnly: Boolean, add: DgraphDefault, update: DgraphDefault) on FIELD_DEFINITION
directive @transform(expr: String, add: DgraphTransform, update: DgraphTransform) on FIELD_DEFINITION
directive @cascadeDelete(onlyIfOrphan: Boolean, onlyIfOrphanScope: String, filter: String, depth: Int, soft: Boolean, refuseIf: String, refuseReason: String) on FIELD_DEFINITION
directive @softDelete(flag: String, at: String, unit: String, picked: String, required: Boolean, limit: Int, pending: String, includeClaim: String) on OBJECT | INTERFACE
directive @restrictDelete on FIELD_DEFINITION
directive @length(max: Int!) on FIELD_DEFINITION | OBJECT | INTERFACE | SCHEMA
directive @validate(rule: String, expr: String, reason: String, rules: [DgraphValidate], add: [DgraphValidate], update: [DgraphValidate], trash: [DgraphValidate], restore: [DgraphValidate]) on FIELD_DEFINITION
directive @postValidate(expr: String, reason: String, rules: [DgraphPostValidate], add: [DgraphPostValidate], update: [DgraphPostValidate], trash: [DgraphPostValidate], restore: [DgraphPostValidate]) on OBJECT | INTERFACE
directive @referenceScope(claim: String!, path: String!) on OBJECT | INTERFACE
directive @tenant(claim: String, name: String, discovery: [String!], directive: String) on OBJECT
directive @grants on OBJECT | INTERFACE
directive @access(scope: AccessScope!) on OBJECT | INTERFACE
directive @scope(plane: ScopePlane!) on OBJECT | INTERFACE
directive @foundBy(claim: String!) on FIELD_DEFINITION
directive @discovery(query: String!, claim: String, everywhere: [String!], only: [String!]) on FIELD_DEFINITION
directive @oldValue(fields: [String!], first: Int, sort: String) on FIELD_DEFINITION
directive @withSubscription on OBJECT | INTERFACE | FIELD_DEFINITION
directive @secret(field: String!, pred: String) on OBJECT | INTERFACE
directive @remote on OBJECT | INTERFACE | UNION | INPUT_OBJECT | ENUM
directive @remoteResponse(name: String) on FIELD_DEFINITION
directive @lambda on FIELD_DEFINITION
directive @lambdaOnMutate(add: Boolean, update: Boolean, delete: Boolean) on OBJECT | INTERFACE
directive @passiveSubscription on FIELD_DEFINITION | FIELD
`
	filterInputs = `
input IntFilter {
	eq: Int
	in: [Int]
	le: Int
	lt: Int
	ge: Int
	gt: Int
	between: IntRange
}

input Int64Filter {
	eq: Int64
	in: [Int64]
	le: Int64
	lt: Int64
	ge: Int64
	gt: Int64
	between: Int64Range
}

input FloatFilter {
	eq: Float
	in: [Float]
	le: Float
	lt: Float
	ge: Float
	gt: Float
	between: FloatRange
}

input DateTimeFilter {
	eq: DateTime
	in: [DateTime]
	le: DateTime
	lt: DateTime
	ge: DateTime
	gt: DateTime
	between: DateTimeRange
}

input StringTermFilter {
	allofterms: String
	anyofterms: String
}

input StringRegExpFilter {
	regexp: String
}

input StringNgramFilter {
	ngram: String
}

input StringFullTextFilter {
	alloftext: String
	anyoftext: String
}

input StringExactFilter {
	eq: String
	in: [String]
	le: String
	lt: String
	ge: String
	gt: String
	between: StringRange
}

input StringHashFilter {
	eq: String
	in: [String]
}

input SimilarToVector {
	vector: [Float!]!
	topK: Int
	distance: Float
}

input SimilarToText {
	text: String!
	topK: Int
	distance: Float
}
`

	apolloSchemaExtras = `
scalar _Any
scalar _FieldSet

type _Service {
	sdl: String
}

directive @external on FIELD_DEFINITION
directive @requires(fields: _FieldSet!) on FIELD_DEFINITION
directive @provides(fields: _FieldSet!) on FIELD_DEFINITION
directive @key(fields: _FieldSet!) on OBJECT | INTERFACE
directive @extends on OBJECT | INTERFACE
`
	apolloSchemaQueries = `
type Query {
	_entities(representations: [_Any!]!): [_Entity]!
	_service: _Service!
}
`
)

// Filters for Boolean and enum aren't needed in here schemaExtras because they are
// generated directly for the bool field / enum.  E.g. if
// `type T { b: Boolean @search }`,
// then the filter allows `filter: {b: true}`.  That's better than having
// `input BooleanFilter { eq: Boolean }`, which would require writing
// `filter: {b: {eq: true}}`.
//
// It'd be nice to be able to just write `filter: isPublished` for say a Post
// with a Boolean isPublished field, but there's no way to get that in GraphQL
// because input union types aren't yet sorted out in GraphQL.  So it's gotta
// be `filter: {isPublished: true}`

type directiveValidator func(
	sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List

type searchTypeIndex struct {
	gqlType string
	dgIndex string
}

var numUids = &ast.FieldDefinition{
	Name: NumUid,
	Type: &ast.Type{NamedType: "Int"},
}

// search arg -> supported GraphQL type
// == supported Dgraph index -> GraphQL type it applies to
var supportedSearches = map[string]searchTypeIndex{
	"int":          {"Int", "int"},
	"int64":        {"Int64", "int"},
	"float":        {"Float", "float"},
	"bool":         {"Boolean", "bool"},
	"hash":         {"String", "hash"},
	"exact":        {"String", "exact"},
	"term":         {"String", "term"},
	"fulltext":     {"String", "fulltext"},
	"trigram":      {"String", "trigram"},
	"regexp":       {"String", "trigram"},
	"ngram":        {"String", "ngram"},
	"year":         {"DateTime", "year"},
	"month":        {"DateTime", "month"},
	"day":          {"DateTime", "day"},
	"hour":         {"DateTime", "hour"},
	"point":        {"Point", "geo"},
	"polygon":      {"Polygon", "geo"},
	"multiPolygon": {"MultiPolygon", "geo"},
	"hnsw":         {"Float", "hnsw"},
}

// GraphQL scalar/object type -> default search arg
// used if the schema specifies @search without an arg
var defaultSearches = map[string]string{
	"Boolean":      "bool",
	"Int":          "int",
	"Int64":        "int64",
	"Float":        "float",
	"String":       "term",
	"DateTime":     "year",
	"Point":        "point",
	"Polygon":      "polygon",
	"MultiPolygon": "multiPolygon",
}

// graphqlSpecScalars holds all the scalar types supported by the graphql spec.
var graphqlSpecScalars = map[string]bool{
	"Int":     true,
	"Float":   true,
	"String":  true,
	"Boolean": true,
	"ID":      true,
}

// Dgraph index filters that have contains intersecting filter
// directive.
var filtersCollisions = map[string][]string{
	"StringHashFilter":  {"StringExactFilter"},
	"StringExactFilter": {"StringHashFilter"},
}

// GraphQL types that can be used for ordering in orderasc and orderdesc.
var orderable = map[string]bool{
	"Int":      true,
	"Int64":    true,
	"Float":    true,
	"String":   true,
	"DateTime": true,
}

// GraphQL types that can be summed. Types that have a well defined addition function.
var summable = map[string]bool{
	"Int":   true,
	"Int64": true,
	"Float": true,
}

// groupableScalars contains the GraphQL scalar types that produce meaningful groupby buckets.
// Enum fields (detected via schema.Types lookup) are also groupable, handled in isGroupable.
var groupableScalars = map[string]bool{
	"Int":      true,
	"Int64":    true,
	"Float":    true,
	"String":   true,
	"Boolean":  true,
	"DateTime": true,
}

var enumDirectives = map[string]bool{
	"trigram": true,
	"hash":    true,
	"exact":   true,
	"regexp":  true,
	"ngram":   true,
}

// index name -> GraphQL input filter for that index
var builtInFilters = map[string]string{
	"bool":         "Boolean",
	"int":          "IntFilter",
	"int64":        "Int64Filter",
	"float":        "FloatFilter",
	"year":         "DateTimeFilter",
	"month":        "DateTimeFilter",
	"day":          "DateTimeFilter",
	"hour":         "DateTimeFilter",
	"term":         "StringTermFilter",
	"trigram":      "StringRegExpFilter",
	"regexp":       "StringRegExpFilter",
	"ngram":        "StringNgramFilter",
	"fulltext":     "StringFullTextFilter",
	"exact":        "StringExactFilter",
	"hash":         "StringHashFilter",
	"point":        "PointGeoFilter",
	"polygon":      "PolygonGeoFilter",
	"multiPolygon": "PolygonGeoFilter",
	"hnsw":         "HNSWSearchFilter",
}

// GraphQL in-built type -> Dgraph scalar
var inbuiltTypeToDgraph = map[string]string{
	"ID":           "uid",
	"Boolean":      "bool",
	"Int":          "int",
	"Int64":        "int",
	"Float":        "float",
	"String":       "string",
	"DateTime":     "dateTime",
	"Password":     "password",
	"Point":        "geo",
	"Polygon":      "geo",
	"MultiPolygon": "geo",
}

func ValidatorNoOp(
	sch *ast.Schema,
	typ *ast.Definition,
	field *ast.FieldDefinition,
	dir *ast.Directive,
	secrets map[string]x.Sensitive) gqlerror.List {
	return nil
}

var directiveValidators = map[string]directiveValidator{
	inverseDirective:           hasInverseValidation,
	searchDirective:            searchValidation,
	embeddingDirective:         embeddingValidation,
	orderedDirective:           orderedValidation,
	dgraphDirective:            dgraphDirectiveValidation,
	idDirective:                idValidation,
	subscriptionDirective:      ValidatorNoOp,
	secretDirective:            passwordValidation,
	authDirective:              ValidatorNoOp, // Just to get it printed into generated schema
	customDirective:            customDirectiveValidation,
	remoteDirective:            ValidatorNoOp,
	deprecatedDirective:        ValidatorNoOp,
	lambdaDirective:            lambdaDirectiveValidation,
	defaultDirective:           defaultDirectiveValidation,
	transformDirective:         transformDirectiveValidation,
	validateDirective:          validateDirectiveValidation,
	referenceScopeDirective:    ValidatorNoOp, // type-level; the path is checked in referenceScopeDirectiveValidation (typeValidations)
	tenantDirective:            ValidatorNoOp, // type-level; checked across the schema in tenantDirectiveValidation
	foundByDirective:           foundByDirectiveValidation,
	discoveryDirective:         discoveryDirectiveValidation,
	grantsDirective:            ValidatorNoOp, // type-level; checked across the schema in tenantDirectiveValidation
	accessDirective:            ValidatorNoOp, // type-level; the rule it marks is checked in accessDirectiveValidation (typeValidations)
	scopeDirective:             ValidatorNoOp, // type-level; checked across the schema in scopeDirectiveValidation
	postValidateDirective:      ValidatorNoOp, // type-level; compile-time expr check in postValidateDirectiveValidation (typeValidations)
	oldValueDirective:          oldValueDirectiveValidation,
	cascadeDeleteDirective:     cascadeDeleteDirectiveValidation,
	restrictDeleteDirective:    restrictDeleteDirectiveValidation,
	softDeleteDirective:        ValidatorNoOp, // type-level; checked across the schema in softDeleteDirectiveValidation
	lengthDirective:            ValidatorNoOp, // settled and checked when the schema is loaded, in applyLengthLimits
	cascadeAuthDirective:       cascadeAuthDirectiveValidation,
	authVariablesDirective:     ValidatorNoOp,
	cascadeAuthPolicyDirective: ValidatorNoOp,
	bypassAuthDirective:        bypassAuthValidation,

	lambdaOnMutateDirective:      ValidatorNoOp,
	generateDirective:            ValidatorNoOp,
	apolloKeyDirective:           ValidatorNoOp,
	apolloExtendsDirective:       ValidatorNoOp,
	apolloExternalDirective:      apolloExternalValidation,
	apolloRequiresDirective:      apolloRequiresValidation,
	apolloProvidesDirective:      apolloProvidesValidation,
	remoteResponseDirective:      remoteResponseValidation,
	passiveSubscriptionDirective: ValidatorNoOp,
}

// directiveLocationMap stores the directives and their locations for the ones which can be
// applied at type level in the user supplied schema. It is used during validation.
var directiveLocationMap = map[string]map[ast.DefinitionKind]bool{
	inverseDirective:      nil,
	searchDirective:       nil,
	orderedDirective:      nil,
	dgraphDirective:       {ast.Object: true, ast.Interface: true},
	idDirective:           nil,
	subscriptionDirective: {ast.Object: true, ast.Interface: true},
	secretDirective:       {ast.Object: true, ast.Interface: true},
	authDirective:         {ast.Object: true, ast.Interface: true},
	customDirective:       nil,
	remoteDirective: {ast.Object: true, ast.Interface: true, ast.Union: true,
		ast.InputObject: true, ast.Enum: true},
	lambdaDirective:              nil,
	lambdaOnMutateDirective:      {ast.Object: true, ast.Interface: true},
	postValidateDirective:        {ast.Object: true, ast.Interface: true},
	referenceScopeDirective:      {ast.Object: true, ast.Interface: true},
	tenantDirective:              {ast.Object: true},
	grantsDirective:              {ast.Object: true, ast.Interface: true},
	softDeleteDirective:          {ast.Object: true, ast.Interface: true},
	lengthDirective:              {ast.Object: true, ast.Interface: true},
	accessDirective:              {ast.Object: true, ast.Interface: true},
	scopeDirective:               {ast.Object: true, ast.Interface: true},
	cascadeAuthPolicyDirective:   {ast.Object: true, ast.Interface: true},
	authVariablesDirective:       {ast.Object: true, ast.Interface: true},
	generateDirective:            {ast.Object: true, ast.Interface: true},
	apolloKeyDirective:           {ast.Object: true, ast.Interface: true},
	apolloExtendsDirective:       {ast.Object: true, ast.Interface: true},
	apolloExternalDirective:      nil,
	apolloRequiresDirective:      nil,
	apolloProvidesDirective:      nil,
	remoteResponseDirective:      nil,
	cascadeDirective:             nil,
	passiveSubscriptionDirective: nil,
}

// Struct to store parameters of @generate directive
type GenerateDirectiveParams struct {
	generateGetQuery       bool
	generateFilterQuery    bool
	generatePasswordQuery  bool
	generateAggregateQuery bool
	generateAddMutation    bool
	generateUpdateMutation bool
	generateDeleteMutation bool
	generateSubscription   bool
}

func parseGenerateDirectiveParams(defn *ast.Definition) *GenerateDirectiveParams {
	ret := &GenerateDirectiveParams{
		generateGetQuery:       true,
		generateFilterQuery:    true,
		generatePasswordQuery:  true,
		generateAggregateQuery: true,
		generateAddMutation:    true,
		generateUpdateMutation: true,
		generateDeleteMutation: true,
		generateSubscription:   false,
	}

	if dir := defn.Directives.ForName(generateDirective); dir != nil {

		if queryArg := dir.Arguments.ForName(generateQueryArg); queryArg != nil {
			if getField := queryArg.Value.Children.ForName(generateGetField); getField != nil {
				if getFieldVal, err := getField.Value(nil); err == nil {
					ret.generateGetQuery = getFieldVal.(bool)
				}
			}
			if queryField := queryArg.Value.Children.ForName(generateQueryField); queryField != nil {
				if queryFieldVal, err := queryField.Value(nil); err == nil {
					ret.generateFilterQuery = queryFieldVal.(bool)
				}
			}
			if passwordField := queryArg.Value.Children.ForName(generatePasswordField); passwordField != nil {
				if passwordFieldVal, err := passwordField.Value(nil); err == nil {
					ret.generatePasswordQuery = passwordFieldVal.(bool)
				}
			}
			if aggregateField := queryArg.Value.Children.ForName(generateAggregateField); aggregateField != nil {
				if aggregateFieldVal, err := aggregateField.Value(nil); err == nil {
					ret.generateAggregateQuery = aggregateFieldVal.(bool)
				}
			}
		}

		if mutationArg := dir.Arguments.ForName(generateMutationArg); mutationArg != nil {
			if addField := mutationArg.Value.Children.ForName(generateAddField); addField != nil {
				if addFieldVal, err := addField.Value(nil); err == nil {
					ret.generateAddMutation = addFieldVal.(bool)
				}
			}
			if updateField := mutationArg.Value.Children.ForName(generateUpdateField); updateField != nil {
				if updateFieldVal, err := updateField.Value(nil); err == nil {
					ret.generateUpdateMutation = updateFieldVal.(bool)
				}
			}
			if deleteField := mutationArg.Value.Children.ForName(generateDeleteField); deleteField != nil {
				if deleteFieldVal, err := deleteField.Value(nil); err == nil {
					ret.generateDeleteMutation = deleteFieldVal.(bool)
				}
			}
		}

		if subscriptionArg := dir.Arguments.ForName(generateSubscriptionArg); subscriptionArg != nil {
			if subscriptionVal, err := subscriptionArg.Value.Value(nil); err == nil {
				ret.generateSubscription = subscriptionVal.(bool)
			}
		}
	}

	return ret
}

var schemaDocValidations []func(schema *ast.SchemaDocument) gqlerror.List
var schemaValidations []func(schema *ast.Schema, definitions []string) gqlerror.List
var defnValidations, typeValidations []func(schema *ast.Schema, defn *ast.Definition) gqlerror.List
var fieldValidations []func(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List

func copyAstFieldDef(src *ast.FieldDefinition) *ast.FieldDefinition {
	var dirs ast.DirectiveList
	dirs = append(dirs, src.Directives...)

	// We add arguments for filters and order statements later.
	dst := &ast.FieldDefinition{
		Description:  src.Description,
		Name:         src.Name,
		DefaultValue: src.DefaultValue,
		Type:         src.Type,
		Directives:   dirs,
		Arguments:    src.Arguments,
		Position:     src.Position,
	}
	return dst
}

// expandSchema adds schemaExtras to the doc and adds any fields inherited from interfaces into
// implementing types
func expandSchema(doc *ast.SchemaDocument) *gqlerror.Error {
	schemaExtras := schemaInputs + directiveDefs + filterInputs
	docExtras, gqlErr := parser.ParseSchema(&ast.Source{Input: schemaExtras})
	if gqlErr != nil {
		x.Panic(gqlErr)
	}

	// Cache the interface definitions in a map. They could also be defined after types which
	// implement them.
	interfaces := make(map[string]*ast.Definition)
	for _, defn := range doc.Definitions {
		if defn.Kind == ast.Interface {
			interfaces[defn.Name] = defn
		}
	}

	// Walk through type definitions which implement an interface and fill in the fields from the
	// interface.
	for _, defn := range doc.Definitions {
		if defn.Kind == ast.Object && len(defn.Interfaces) > 0 {
			fieldSeen := make(map[string]string)
			// fieldSeen a map from field name to interface name in which the field was seen.
			defFields := make(map[string]int64)
			// defFields is used to keep track of fields in the defn before any inherited fields are added to it.
			for _, d := range defn.Fields {
				defFields[d.Name]++
			}
			initialDefFields := defn.Fields
			// initialDefFields store initial field definitions of the type.
			for _, implements := range defn.Interfaces {
				i, ok := interfaces[implements]
				if !ok {
					// This would fail schema validation later.
					continue
				}
				fields := make([]*ast.FieldDefinition, 0, len(i.Fields))
				for _, field := range i.Fields {
					// If field name is repeated multiple times in type then it will result in validation error later.
					if defFields[field.Name] == 1 {
						if field.Type.String() != initialDefFields.ForName(field.Name).Type.String() {
							return gqlerror.ErrorPosf(defn.Position, "For type %s to implement interface"+
								" %s the field %s must have type %s", defn.Name, i.Name, field.Name, field.Type.String())
						}
						if fieldSeen[field.Name] == "" {
							targetField := defn.Fields.ForName(field.Name)
							typeDirectives := targetField.Directives
							typeDescription := targetField.Description
							// Overwrite the existing field definition in type with the field definition of interface
							*targetField = *copyAstFieldDef(field)
							// what the type says of the field is nearer than what the interface says
							if typeDescription != "" {
								targetField.Description = typeDescription
							}
							if len(typeDirectives) > 0 {
								merged := make(ast.DirectiveList, len(typeDirectives))
								copy(merged, typeDirectives)
								for _, ifaceDir := range field.Directives {
									if merged.ForName(ifaceDir.Name) == nil {
										merged = append(merged, ifaceDir)
									}
								}
								targetField.Directives = merged
							}
						} else if field.Type.NamedType != IDType {
							// If field definition is already written,just add interface definition in type
							// It will later results in validation error because of repeated fields
							fields = append(fields, copyAstFieldDef(field))
						}
					} else if field.Type.NamedType == IDType && fieldSeen[field.Name] != "" {
						// If ID type is already seen in any other interface then we don't copy it again
						// And validator won't throw error for id types later
						if field.Type.String() != defn.Fields.ForName(field.Name).Type.String() {
							return gqlerror.ErrorPosf(defn.Position, "field %s is of type %s in interface %s"+
								" and is of type %s in interface %s",
								field.Name, field.Type.String(), i.Name, defn.Fields.ForName(field.Name).Type.String(), fieldSeen[field.Name])
						}
					} else {
						// Creating a copy here is important, otherwise arguments like filter, order
						// etc. are added multiple times if the pointer is shared.
						fields = append(fields, copyAstFieldDef(field))
					}
					fieldSeen[field.Name] = i.Name
				}
				defn.Fields = append(fields, defn.Fields...)
				passwordDirective := i.Directives.ForName("secret")
				if passwordDirective != nil {
					defn.Directives = append(defn.Directives, passwordDirective)
				}
			}
		}
	}

	doc.Definitions = append(doc.Definitions, docExtras.Definitions...)
	doc.Directives = append(doc.Directives, docExtras.Directives...)
	expandSchemaWithApolloExtras(doc)
	return nil
}

func expandSchemaWithApolloExtras(doc *ast.SchemaDocument) {
	var apolloKeyTypes []string
	for _, defn := range doc.Definitions {
		if defn.Directives.ForName(apolloKeyDirective) != nil {
			apolloKeyTypes = append(apolloKeyTypes, defn.Name)
		}
	}

	// No need to Expand with Apollo federation Extras
	if len(apolloKeyTypes) == 0 {
		return
	}

	// Form _Entity union with all the entities
	// for e.g : union _Entity = A | B
	// where A and B are object with @key directives
	entityUnionDefinition := &ast.Definition{Kind: ast.Union, Name: "_Entity", Types: apolloKeyTypes}
	doc.Definitions = append(doc.Definitions, entityUnionDefinition)

	// Parse Apollo Queries and append to the Parsed Schema
	docApolloQueries, gqlErr := parser.ParseSchema(&ast.Source{Input: apolloSchemaQueries})
	if gqlErr != nil {
		x.Panic(gqlErr)
	}

	queryDefinition := doc.Definitions.ForName("Query")
	if queryDefinition == nil {
		doc.Definitions = append(doc.Definitions, docApolloQueries.Definitions[0])
	} else {
		queryDefinition.Fields = append(queryDefinition.Fields, docApolloQueries.Definitions[0].Fields...)
	}

	docExtras, gqlErr := parser.ParseSchema(&ast.Source{Input: apolloSchemaExtras})
	if gqlErr != nil {
		x.Panic(gqlErr)
	}
	doc.Definitions = append(doc.Definitions, docExtras.Definitions...)
	doc.Directives = append(doc.Directives, docExtras.Directives...)

}

// preGQLValidation validates schema before GraphQL validation.  Validation
// before GraphQL validation means the schema only has allowed structures, and
// means we can give better errors than GrqphQL validation would give if their
// schema contains something that will fail because of the extras we inject into
// the schema.
func preGQLValidation(schema *ast.SchemaDocument) gqlerror.List {
	var errs []*gqlerror.Error

	for _, defn := range schema.Definitions {
		if defn.BuiltIn {
			// prelude definitions are built in and we don't want to validate them.
			continue
		}
		errs = append(errs, applyDefnValidations(defn, nil, defnValidations)...)
	}

	errs = append(errs, applySchemaDocValidations(schema)...)

	return errs
}

// postGQLValidation validates schema after gql validation.  Some validations
// are easier to run once we know that the schema is GraphQL valid and that validation
// has fleshed out the schema structure; we just need to check if it also satisfies
// the extra rules.
func postGQLValidation(schema *ast.Schema, definitions []string,
	secrets map[string]x.Sensitive) gqlerror.List {
	var errs []*gqlerror.Error

	for _, defn := range definitions {
		typ := schema.Types[defn]

		errs = append(errs, applyDefnValidations(typ, schema, typeValidations)...)

		for _, field := range typ.Fields {
			errs = append(errs, applyFieldValidations(typ, field)...)

			for _, dir := range field.Directives {
				if directiveValidators[dir.Name] == nil {
					continue
				}
				errs = append(errs, directiveValidators[dir.Name](schema, typ, field, dir, secrets)...)
			}
		}
	}
	errs = append(errs, applySchemaValidations(schema, definitions)...)

	return errs
}

func applySchemaDocValidations(schema *ast.SchemaDocument) gqlerror.List {
	var errs []*gqlerror.Error

	for _, rule := range schemaDocValidations {
		newErrs := rule(schema)
		for _, err := range newErrs {
			errs = appendIfNotNull(errs, err)
		}
	}

	return errs
}

func applySchemaValidations(schema *ast.Schema, definitions []string) gqlerror.List {
	var errs []*gqlerror.Error

	for _, rule := range schemaValidations {
		newErrs := rule(schema, definitions)
		for _, err := range newErrs {
			errs = appendIfNotNull(errs, err)
		}
	}

	return errs
}

func applyDefnValidations(defn *ast.Definition, schema *ast.Schema,
	rules []func(schema *ast.Schema, defn *ast.Definition) gqlerror.List) gqlerror.List {
	var errs []*gqlerror.Error
	for _, rule := range rules {
		errs = append(errs, rule(schema, defn)...)
	}
	return errs
}

func applyFieldValidations(typ *ast.Definition, field *ast.FieldDefinition) gqlerror.List {
	var errs []*gqlerror.Error

	for _, rule := range fieldValidations {
		errs = append(errs, rule(typ, field)...)
	}

	return errs
}

// completeSchema generates all the required types and fields for
// query/mutation/update for all the types mentioned in the schema.
// In case of Apollo service Query, input types from queries and mutations
// are excluded due to the limited support currently.
func completeSchema(
	sch *ast.Schema,
	definitions []string,
	providesFieldsMap map[string]map[string]bool,
	apolloServiceQuery bool,
	meta *metaInfo,
) {
	query := sch.Types["Query"]
	if query != nil {
		query.Kind = ast.Object
		sch.Query = query
	} else {
		sch.Query = &ast.Definition{
			Kind:   ast.Object,
			Name:   "Query",
			Fields: make([]*ast.FieldDefinition, 0),
		}
	}

	mutation := sch.Types["Mutation"]
	if mutation != nil {
		mutation.Kind = ast.Object
		sch.Mutation = mutation
	} else {
		sch.Mutation = &ast.Definition{
			Kind:   ast.Object,
			Name:   "Mutation",
			Fields: make([]*ast.FieldDefinition, 0),
		}
	}

	sch.Subscription = &ast.Definition{
		Kind:   ast.Object,
		Name:   "Subscription",
		Fields: make([]*ast.FieldDefinition, 0),
	}

	for _, key := range definitions {
		defn := sch.Types[key]
		if key == "Query" {
			for _, q := range defn.Fields {
				subsDir := q.Directives.ForName(subscriptionDirective)
				customDir := q.Directives.ForName(customDirective)
				if subsDir != nil && customDir != nil {
					sch.Subscription.Fields = append(sch.Subscription.Fields, q)
				}
			}
			continue
		}
		if isQueryOrMutation(key) {
			continue
		}

		if defn.Kind == ast.Union {
			// TODO: properly check the case of reverse predicates (~) with union members and clean
			// them from unionRef or unionFilter as required.
			addUnionReferenceType(sch, defn)
			addUnionFilterType(sch, defn)
			addUnionMemberTypeEnum(sch, defn)
			continue
		}

		if defn.Kind != ast.Interface && defn.Kind != ast.Object {
			continue
		}

		params := parseGenerateDirectiveParams(defn)
		providesTypeMap := providesFieldsMap[key]

		// Common types to both Interface and Object.
		addReferenceType(sch, defn, providesTypeMap)

		if params.generateUpdateMutation {
			addPatchType(sch, defn, providesTypeMap)
			addUpdateType(sch, defn)
			addUpdatePayloadType(sch, defn, providesTypeMap)
		}

		if params.generateDeleteMutation {
			addDeletePayloadType(sch, defn, providesTypeMap)
		}

		switch defn.Kind {
		case ast.Interface:
			// addInputType doesn't make sense as interface is like an abstract class and we can't
			// create objects of its type.
			if params.generateUpdateMutation {
				addUpdateMutation(sch, defn)
			}
			if params.generateDeleteMutation {
				addDeleteMutation(sch, defn)
			}

		case ast.Object:
			// types and inputs needed for mutations
			if params.generateAddMutation {
				addInputType(sch, defn, providesTypeMap)
				addAddPayloadType(sch, defn, providesTypeMap)
			}
			addMutations(sch, defn, params)
		}

		// Strip query-hidden fields after mutation inputs have been generated and before
		// query/filter/orderable types are generated.
		stripQueryHiddenFields(defn, meta)

		// types and inputs needed for query and search
		addInterfaceMemberTypesEnum(sch, defn) // must run before addFilterType
		addFilterType(sch, defn, providesTypeMap)
		addTypeOrderable(sch, defn, providesTypeMap)
		addFieldFilters(sch, defn, providesTypeMap, apolloServiceQuery)
		addAggregationResultType(sch, defn, providesTypeMap)
		// groupByXxx query and supporting types (XxxGroupByField input, XxxGroupBySpec input,
		// XxxGroupByResult type). Generated for any type that has at least one groupable field
		// or a single-valued edge leading to one.
		addGroupByFieldInput(sch, defn, providesTypeMap, make(map[string]bool))
		addGroupBySpecInput(sch, defn)
		addGroupByResultType(sch, defn, providesTypeMap)
		// Don't expose queries for the @extends type to the gateway
		// as it is resolved through `_entities` resolver.
		if !(apolloServiceQuery && hasExtends(defn)) {
			addQueries(sch, defn, providesTypeMap, params)
			addGroupByQuery(sch, defn)
		}
		addTypeHasFilter(sch, defn, providesTypeMap)
		// We need to call this at last as aggregateFields
		// should not be part of HasFilter or UpdatePayloadType etc.
		addAggregateFields(sch, defn, apolloServiceQuery)
	}
}

func cleanupInput(sch *ast.Schema, def *ast.Definition, seen map[string]bool) {
	// seen helps us avoid cycles
	if def == nil || seen[def.Name] {
		return
	}

	i := 0
	// recursively walk over fields for an input type and delete those which are themselves empty.
	for _, f := range def.Fields {
		nt := f.Type.Name()
		enum := sch.Types[nt] != nil && sch.Types[nt].Kind == "ENUM"
		// Lets skip scalar types and enums.
		if _, ok := inbuiltTypeToDgraph[nt]; ok || enum {
			def.Fields[i] = f
			i++
			continue
		}

		seen[def.Name] = true
		cleanupInput(sch, sch.Types[nt], seen)

		// If after calling cleanup on an input type, it got deleted then it doesn't need to be
		// in the fields for this type anymore.
		if sch.Types[nt] == nil {
			continue
		}
		def.Fields[i] = f
		i++
	}
	def.Fields = def.Fields[:i]

	// Delete input type which contains no fields.
	if len(def.Fields) == 0 {
		delete(sch.Types, def.Name)
	}

	// In case of UpdateTypeInput, if TypePatch gets cleaned up then it becomes
	// input UpdateTypeInput {
	//		filter: TypeFilter!
	// }
	// In this case, UpdateTypeInput should also be deleted.
	if strings.HasPrefix(def.Name, "Update") &&
		strings.HasSuffix(def.Name, "Input") &&
		len(def.Fields) == 1 {
		// Obtain T from UpdateTInput
		typeDef := sch.Types[def.Name[6:len(def.Name)-5]]
		if typeDef != nil &&
			typeDef.Directives.ForName(remoteDirective) == nil &&
			(typeDef.Kind == ast.Object || typeDef.Kind == ast.Interface) {
			// this ensures that it was Dgraph who generated the `UpdateTInput`
			// and allows users to still be able to define a type `UpdateT1Input` with a field named
			//`filter` in that input type and not get cleaned up.
			// It checks if the type T exists in schema and is an Object or Interface.
			delete(sch.Types, def.Name)
		}
	}
}

func cleanSchema(sch *ast.Schema) {
	// Let's go over inputs of the type TRef, TPatch AddTInput, UpdateTInput and delete the ones which
	// don't have field inside them.
	for k := range sch.Types {
		if strings.HasSuffix(k, "Ref") || strings.HasSuffix(k, "Patch") ||
			((strings.HasPrefix(k, "Add") || strings.HasPrefix(k, "Update")) && strings.HasSuffix(k, "Input")) {
			cleanupInput(sch, sch.Types[k], map[string]bool{})
		}
	}

	// Let's go over mutations and cleanup those which don't have AddTInput/UpdateTInput defined in the schema
	// anymore.
	i := 0 // helps us overwrite the array with valid entries.
	for _, field := range sch.Mutation.Fields {
		custom := field.Directives.ForName("custom")
		// trash{T} and restore{T} stand for an update, so they go when the update does.
		if v, ok := softVerbOf(sch, field); ok && !v.unit && sch.Types["Update"+v.typeName+"Input"] == nil {
			continue
		}
		// We would only modify add/update
		if custom != nil || !(strings.HasPrefix(field.Name, "add") || strings.HasPrefix(field.Name, "update")) {
			sch.Mutation.Fields[i] = field
			i++
			continue
		}

		// addT / updateT type mutations have an input which is AddTInput / UpdateTInput so if that doesn't exist anymore,
		// we can delete the AddTPayload / UpdateTPayload and also skip this mutation.

		var typeName, input string
		if strings.HasPrefix(field.Name, "add") {
			typeName = field.Name[3:]
			input = "Add" + typeName + "Input"
		} else if strings.HasPrefix(field.Name, "update") {
			typeName = field.Name[6:]
			input = "Update" + typeName + "Input"
		}

		if sch.Types[input] == nil {
			delete(sch.Types, input)
			continue
		}
		sch.Mutation.Fields[i] = field
		i++

	}
	sch.Mutation.Fields = sch.Mutation.Fields[:i]
}

func addUnionReferenceType(schema *ast.Schema, defn *ast.Definition) {
	refTypeName := defn.Name + "Ref"
	refType := &ast.Definition{
		Kind: ast.InputObject,
		Name: refTypeName,
	}
	for _, typName := range defn.Types {
		refType.Fields = append(refType.Fields, &ast.FieldDefinition{
			Name: CamelCase(typName) + "Ref",
			// the TRef for every member type is guaranteed to exist because member types can
			// only be objects types, and a TRef is always generated for an object type
			Type: &ast.Type{NamedType: typName + "Ref"},
		})
	}
	schema.Types[refTypeName] = refType
}

func addUnionFilterType(schema *ast.Schema, defn *ast.Definition) {
	filterName := defn.Name + "Filter"
	filter := &ast.Definition{
		Kind: ast.InputObject,
		Name: defn.Name + "Filter",
		Fields: []*ast.FieldDefinition{
			// field for selecting the union member type to report back
			{
				Name: "memberTypes",
				Type: &ast.Type{Elem: &ast.Type{NamedType: defn.Name + "Type", NonNull: true}},
			},
		},
	}
	// adding fields for specifying type filter for each union member type
	for _, typName := range defn.Types {
		filter.Fields = append(filter.Fields, &ast.FieldDefinition{
			Name: CamelCase(typName) + "Filter",
			// the TFilter for every member type is guaranteed to exist because each member type
			// will either have an ID field or some other kind of field causing it to have hasFilter
			Type: &ast.Type{NamedType: typName + "Filter"},
		})
	}
	schema.Types[filterName] = filter
}

func addUnionMemberTypeEnum(schema *ast.Schema, defn *ast.Definition) {
	enumName := defn.Name + "Type"
	enum := &ast.Definition{
		Kind: ast.Enum,
		Name: enumName,
	}
	for _, typName := range defn.Types {
		enum.EnumValues = append(enum.EnumValues, &ast.EnumValueDefinition{Name: typName})
	}
	schema.Types[enumName] = enum
}

// addInterfaceMemberTypesEnum generates an `enum XxxTypename { ImplA ImplB ... }` type
// for each interface that has at least one implementing concrete type. This enum is used
// by the `memberTypes` filter field on the interface's XxxFilter input to allow callers
// to restrict an interface query to a subset of implementing types, e.g.:
//
//	queryManageable(filter: { memberTypes: [Workspace, Group] }) { ... }
func addInterfaceMemberTypesEnum(schema *ast.Schema, defn *ast.Definition) {
	if defn.Kind != ast.Interface {
		return
	}
	implementors := schema.PossibleTypes[defn.Name]
	if len(implementors) == 0 {
		return
	}
	enumName := defn.Name + "Typename"
	enum := &ast.Definition{
		Kind: ast.Enum,
		Name: enumName,
	}
	names := make([]string, 0, len(implementors))
	for _, impl := range implementors {
		names = append(names, impl.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		enum.EnumValues = append(enum.EnumValues, &ast.EnumValueDefinition{Name: name})
	}
	schema.Types[enumName] = enum
}

// For extended Type definition, if Field with ID type is also field with @key directive then
// it should be present in the addTypeInput as it should not be generated automatically by dgraph
// but determined by the value of field in the GraphQL service where the type is defined.
func addInputType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	field := getFieldsWithoutIDType(schema, defn, providesTypeMap, true)
	if hasExtends(defn) {
		idField := getIDField(defn, providesTypeMap)
		field = append(idField, field...)
	}

	if len(field) != 0 {
		schema.Types["Add"+defn.Name+"Input"] = &ast.Definition{
			Kind:   ast.InputObject,
			Name:   "Add" + defn.Name + "Input",
			Fields: field,
		}
	}
}

func addReferenceType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	var flds ast.FieldList
	if defn.Kind == ast.Interface {
		if !hasID(defn) && !hasXID(defn) {
			return
		}
		flds = append(getIDField(defn, providesTypeMap), getXIDField(defn, providesTypeMap)...)
	} else {
		// Concrete types: uid field + all non-uid fields.
		// forRef=true tells getFieldsWithoutIDType to include @id (XID) fields
		// unconditionally, bypassing the isFieldGenerateAdd gate. XID fields are
		// identity keys — the Ref type is used to reference existing nodes, so
		// all identity fields must appear regardless of @generate(mutation:{add:false}).
		flds = append(getIDField(defn, providesTypeMap),
			getFieldsWithoutIDType(schema, defn, providesTypeMap, true, true)...)
	}

	if len(flds) == 1 && (hasID(defn) || hasXID(defn)) {
		flds[0].Type.NonNull = true
	} else {
		for _, fld := range flds {
			fld.Type.NonNull = false
		}
	}

	if len(flds) != 0 {
		schema.Types[defn.Name+"Ref"] = &ast.Definition{
			Kind:   ast.InputObject,
			Name:   defn.Name + "Ref",
			Fields: flds,
		}
	}
}

func addUpdateType(schema *ast.Schema, defn *ast.Definition) {
	if !hasFilterable(defn) {
		return
	}
	if _, ok := schema.Types[defn.Name+"Patch"]; !ok {
		return
	}

	updType := &ast.Definition{
		Kind: ast.InputObject,
		Name: "Update" + defn.Name + "Input",
		Fields: append(
			ast.FieldList{&ast.FieldDefinition{
				Name: "filter",
				Type: &ast.Type{
					NamedType: defn.Name + "Filter",
					NonNull:   true,
				},
			}},
			&ast.FieldDefinition{
				Name: "set",
				Type: &ast.Type{
					NamedType: defn.Name + "Patch",
				},
			},
			&ast.FieldDefinition{
				Name: "remove",
				Type: &ast.Type{
					NamedType: defn.Name + "Patch",
				},
			}),
	}
	schema.Types["Update"+defn.Name+"Input"] = updType
}

func addPatchType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	if !hasFilterable(defn) {
		return
	}

	nonIDFields := getPatchFields(schema, defn, providesTypeMap)
	if len(nonIDFields) == 0 {
		// The user might just have an predicate with reverse edge id field and nothing else.
		// We don't generate patch type in that case.
		return
	}

	patchDefn := &ast.Definition{
		Kind:   ast.InputObject,
		Name:   defn.Name + "Patch",
		Fields: nonIDFields,
	}
	schema.Types[defn.Name+"Patch"] = patchDefn

	for _, fld := range patchDefn.Fields {
		fld.Type.NonNull = false
	}
}

// addFieldFilters adds field arguments that allow filtering to all fields of
// defn that can be searched.  For example, if there's another type
// `type R { ... f: String @search(by: [term]) ... }`
// and defn has a field of type R, e.g. if defn is like
// `type T { ... g: R ... }`
// then a query should be able to filter on g by term search on f, like
//
//	query {
//	  getT(id: 0x123) {
//	    ...
//	    g(filter: { f: { anyofterms: "something" } }, first: 10) { ... }
//	    ...
//	  }
//	}
func addFieldFilters(
	schema *ast.Schema,
	defn *ast.Definition,
	providesTypeMap map[string]bool,
	apolloServiceQuery bool,
) {
	for _, fld := range defn.Fields {
		// Filtering and ordering for fields with @custom/@lambda directive is handled by the remote
		// endpoint.
		if hasCustomOrLambda(fld) || isMultiLangField(fld, false) {
			continue
		}

		// Don't add Filters for @extended types as they can't be filtered.
		if apolloServiceQuery && hasExtends(schema.Types[fld.Type.Name()]) {
			continue
		}

		// Filtering makes sense both for lists (= return only items that match
		// this filter) and for singletons (= only have this value in the result
		// if it satisfies this filter)
		addFilterArgument(schema, fld)

		// Ordering and pagination, however, only makes sense for fields of
		// list types (not scalar lists or enum lists).
		if isTypeList(fld) && !isEnumList(fld, schema) {
			addOrderArgument(schema, fld, providesTypeMap)

			// Pagination even makes sense when there's no orderables because
			// Dgraph will do UID order by default.
			addPaginationArguments(fld)
		}
	}
}

// addAggregateFields adds aggregate fields for fields which are of
// type list of object. eg. If defn is like
// type T {fiedldA : [A]}
// The following aggregate field is added to type T
// fieldAAggregate(filter : AFilter) : AAggregateResult
// These fields are added to support aggregate queries like count, avg, min
func addAggregateFields(schema *ast.Schema, defn *ast.Definition, apolloServiceQuery bool) {
	for _, fld := range defn.Fields {

		// Don't generate Aggregate Queries for field whose types are extended
		// in the schema.
		if apolloServiceQuery && hasExtends(schema.Types[fld.Type.Name()]) {
			continue
		}
		// Aggregate Fields only makes sense for fields of
		// list types of kind Object or Interface
		// (not scalar lists or not singleton types or lists of other kinds).
		if isTypeList(fld) && !hasCustomOrLambda(fld) &&
			(schema.Types[fld.Type.Name()].Kind == ast.Object ||
				schema.Types[fld.Type.Name()].Kind == ast.Interface) {
			aggregateField := &ast.FieldDefinition{
				Name: fld.Name + "Aggregate",
				Type: &ast.Type{
					NamedType: fld.Type.Name() + "AggregateResult",
				},
			}
			addFilterArgumentForField(schema, aggregateField, fld.Type.Name())
			defn.Fields = append(defn.Fields, aggregateField)
		}
	}
}

func addFilterArgument(schema *ast.Schema, fld *ast.FieldDefinition) {
	addFilterArgumentForField(schema, fld, fld.Type.Name())
}

func addFilterArgumentForField(schema *ast.Schema, fld *ast.FieldDefinition, fldTypeName string) {
	// Don't add filters for inbuilt types like String, Point, Polygon ...
	if _, ok := inbuiltTypeToDgraph[fldTypeName]; ok {
		return
	}

	fldType := schema.Types[fldTypeName]
	if fldType.Kind == ast.Union || hasFilterable(fldType) {
		fld.Arguments = append(fld.Arguments,
			&ast.ArgumentDefinition{
				Name: "filter",
				Type: &ast.Type{NamedType: fldTypeName + "Filter"},
			})
	}
}

// addTypeHasFilter adds `enum TypeHasFilter {...}` to the Schema
// if the object/interface has a field other than the ID field
func addTypeHasFilter(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	filterName := defn.Name + "HasFilter"
	filter := &ast.Definition{
		Kind: ast.Enum,
		Name: filterName,
	}

	for _, fld := range defn.Fields {
		if isID(fld) || hasCustomOrLambda(fld) || isMultiLangField(fld, false) {
			continue
		}
		// Ignore Fields with @external directives also excluding those which are present
		// as an argument in @key directive. If the field is an argument to `@provides` directive
		// then it can't be ignored.
		if externalAndNonKeyField(fld, defn, providesTypeMap) {
			continue
		}

		filter.EnumValues = append(filter.EnumValues,
			&ast.EnumValueDefinition{Name: fld.Name})
	}

	// Interfaces could have just ID field but Types cannot for eg:
	// interface I {
	// 	 id: ID!
	// }
	// is a valid interface but it do not have any field which can
	// be filtered using has filter

	if len(filter.EnumValues) > 0 {
		schema.Types[filterName] = filter
	}
}

func addOrderArgument(schema *ast.Schema, fld *ast.FieldDefinition, providesTypeMap map[string]bool) {
	fldType := fld.Type.Name()
	if hasOrderables(schema.Types[fldType], providesTypeMap) {
		fld.Arguments = append(fld.Arguments,
			&ast.ArgumentDefinition{
				Name: "order",
				Type: &ast.Type{NamedType: fldType + "Order"},
			})
	}
}

func addPaginationArguments(fld *ast.FieldDefinition) {
	fld.Arguments = append(fld.Arguments,
		&ast.ArgumentDefinition{Name: "first", Type: &ast.Type{NamedType: "Int"}},
		&ast.ArgumentDefinition{Name: "offset", Type: &ast.Type{NamedType: "Int"}},
	)
}

// getFilterTypes converts search arguments of a field to graphql filter types.
func getFilterTypes(schema *ast.Schema, fld *ast.FieldDefinition, filterName string) []string {

	// Return the object filter if the field is an object that is searchable.
	fldType := schema.Types[fld.Type.Name()]
	if isCustomType(schema, fld.Type) && hasFilterable(fldType) && hasSearchDirective(fld) {
		return []string{fld.Type.Name() + "Filter"}
	}

	searchArgs := getSearchArgs(fld)
	filterNames := make([]string, len(searchArgs))

	for i, search := range searchArgs {
		search = parseSearchType(search)
		filterNames[i] = builtInFilters[search]

		// For enum type, if the index is "hash" or "exact", we construct filter named
		// enumTypeName_hash/ enumTypeName_exact from StringHashFilter/StringExactFilter
		// by replacing the Argument type.
		if (search == "hash" || search == "exact") && schema.Types[fld.Type.Name()].Kind == ast.Enum {
			stringFilterName := fmt.Sprintf("String%sFilter", strings.Title(search))
			var l ast.FieldList

			for _, i := range schema.Types[stringFilterName].Fields {
				enumTypeName := fld.Type.Name()
				var typ *ast.Type

				if i.Type.Elem == nil {
					typ = &ast.Type{
						NamedType: enumTypeName,
					}
				} else {
					typ = &ast.Type{
						Elem: &ast.Type{NamedType: enumTypeName},
					}
				}

				l = append(l, &ast.FieldDefinition{
					Name:         i.Name,
					Type:         typ,
					Description:  i.Description,
					DefaultValue: i.DefaultValue,
				})
			}

			filterNames[i] = fld.Type.Name() + "_" + search
			schema.Types[filterNames[i]] = &ast.Definition{
				Kind:   ast.InputObject,
				Name:   filterNames[i],
				Fields: l,
			}
		}
	}

	return filterNames
}

// mergeAndAddFilters merges multiple filterTypes into one and adds it to the schema.
func mergeAndAddFilters(filterTypes []string, schema *ast.Schema, filterName string) {
	if len(filterTypes) <= 1 {
		// Filters only require to be merged if there are alteast 2
		return
	}

	var fieldList ast.FieldList
	for _, typeName := range filterTypes {
		fieldList = append(fieldList, schema.Types[typeName].Fields...)
	}

	schema.Types[filterName] = &ast.Definition{
		Kind:   ast.InputObject,
		Name:   filterName,
		Fields: fieldList,
	}
}

// addFilterType add a `input TFilter { ... }` type to the schema, if defn
// is a type that has fields that can be filtered on.  This type filter is used
// in constructing the corresponding query
// queryT(filter: TFilter, ... )
// and in adding search to any fields of this type, like:
//
//	type R {
//	  f(filter: TFilter, ... ): T
//	  ...
//	}
func addFilterType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	filterName := defn.Name + "Filter"
	filter := &ast.Definition{
		Kind: ast.InputObject,
		Name: filterName,
	}

	// For interfaces: prepend a memberTypes field so callers can scope the query to a
	// subset of implementing types, e.g. filter: { memberTypes: [Workspace, Group] }.
	// The backing enum (XxxTypename) was generated by addInterfaceMemberTypesEnum.
	// Skip injection if the interface itself already declares a field called memberTypes
	// to avoid generating a duplicate field in the filter input type.
	if defn.Kind == ast.Interface {
		if enumName := defn.Name + "Typename"; schema.Types[enumName] != nil &&
			defn.Fields.ForName("memberTypes") == nil {
			filter.Fields = append(filter.Fields, &ast.FieldDefinition{
				Name: "memberTypes",
				Type: &ast.Type{Elem: &ast.Type{NamedType: enumName}},
			})
		}
	}

	// Inject the dynamic metadata filter field to allow customizing lookup strategy:
	// _metadata: FilterMetadata
	filter.Fields = append(filter.Fields, &ast.FieldDefinition{
		Name: "_metadata",
		Type: &ast.Type{NamedType: "FilterMetadata"},
	})

	for _, fld := range defn.Fields {
		// Ignore Fields with @external directives also excluding those which are present
		// as an argument in @key directive. If the field is an argument to `@provides` directive
		// then it can't be ignored.
		if externalAndNonKeyField(fld, defn, providesTypeMap) {
			continue
		}

		if isID(fld) {
			filter.Fields = append(filter.Fields,
				&ast.FieldDefinition{
					Name: fld.Name,
					Type: ast.ListType(&ast.Type{
						NamedType: IDType,
						NonNull:   true,
					}, nil),
				})
			continue
		}

		if hasEmbeddingDirective(fld) {
			embeddingFilterName := defn.Name + "_" + fld.Name + "EmbeddingFilter"
			embeddingFilter := &ast.Definition{
				Kind: ast.InputObject,
				Name: embeddingFilterName,
			}
			embeddingFilter.Fields = append(embeddingFilter.Fields,
				&ast.FieldDefinition{
					Name: "similarToVector",
					Type: &ast.Type{
						NamedType: "SimilarToVector",
					},
				})

			if fld.Directives.ForName(embeddingDirective).Arguments.ForName("provider") != nil {
				embeddingFilter.Fields = append(embeddingFilter.Fields,
					&ast.FieldDefinition{
						Name: "similarToText",
						Type: &ast.Type{
							NamedType: "SimilarToText",
						},
					})
			}

			{
				similarToIdFilterName := defn.Name + "_" + "SimilarToIdFilter"

				embeddingFilter.Fields = append(embeddingFilter.Fields,
					&ast.FieldDefinition{
						Name: "similarToId",
						Type: &ast.Type{
							NamedType: similarToIdFilterName,
						},
					})

				similarToIdFilter := &ast.Definition{
					Kind: ast.InputObject,
					Name: similarToIdFilterName,
				}

				similarToIdFilter.Fields = append(similarToIdFilter.Fields,
					&ast.FieldDefinition{
						Name: "topK",
						Type: &ast.Type{
							NamedType: "Int",
						},
					})

				similarToIdFilter.Fields = append(similarToIdFilter.Fields,
					&ast.FieldDefinition{
						Name:        "distance",
						Description: "Distance threshold",
						Type: &ast.Type{
							NamedType: "Float",
						},
					})

				for _, idfld := range getIDField(defn, nil) {
					idfld.Type.NonNull = false
					similarToIdFilter.Fields = append(similarToIdFilter.Fields, idfld)
				}

				for _, xidfld := range getXIDField(defn, nil) {
					xidfld.Type.NonNull = false
					similarToIdFilter.Fields = append(similarToIdFilter.Fields, xidfld)
				}

				schema.Types[similarToIdFilterName] = similarToIdFilter
			}

			schema.Types[embeddingFilterName] = embeddingFilter
			filter.Fields = append(filter.Fields,
				&ast.FieldDefinition{
					Name: fld.Name,
					Type: &ast.Type{
						NamedType: embeddingFilterName,
					},
				})
			continue
		}

		filterTypes := getFilterTypes(schema, fld, filterName)
		if len(filterTypes) > 0 {
			filterName := strings.Join(filterTypes, "_")
			filter.Fields = append(filter.Fields,
				&ast.FieldDefinition{
					Name: fld.Name,
					Type: &ast.Type{
						NamedType: filterName,
					},
				})

			mergeAndAddFilters(filterTypes, schema, filterName)
		}
	}

	// Has filter makes sense only if there is atleast one non ID field in the defn
	if len(getFieldsWithoutIDType(schema, defn, providesTypeMap, false)) > 0 {
		filter.Fields = append(filter.Fields,
			&ast.FieldDefinition{Name: "has", Type: &ast.Type{Elem: &ast.Type{NamedType: defn.Name + "HasFilter"}}},
		)
	}

	// Not filter makes sense even if the filter has only one field. And/Or would only make sense
	// if the filter has more than one field or if it has one non-id field.
	if (len(filter.Fields) == 1 && !isID(filter.Fields[0])) || len(filter.Fields) > 1 {
		filter.Fields = append(filter.Fields,
			&ast.FieldDefinition{Name: "and", Type: &ast.Type{Elem: &ast.Type{NamedType: filterName}}},
			&ast.FieldDefinition{Name: "or", Type: &ast.Type{Elem: &ast.Type{NamedType: filterName}}},
		)
	}

	// filter must have atleast one field. So not filter should be there.
	// For eg, if defn has only one field,2 cases are possible:-
	// 1- it is of ID type : then it contains filter of id type
	// 2- it is of non-ID type :  then it will have 'has' filter
	filter.Fields = append(filter.Fields,
		&ast.FieldDefinition{Name: "not", Type: &ast.Type{NamedType: filterName}},
	)

	schema.Types[filterName] = filter
}

// hasFilterable Returns whether TypeFilter for a defn will be generated or not.
// It returns true if any field have search arguments or it is an `ID` field or
// there is atleast one non-custom filter which would be the part of the has filter.
func hasFilterable(defn *ast.Definition) bool {
	return fieldAny(defn.Fields,
		func(fld *ast.FieldDefinition) bool {
			return len(getSearchArgs(fld)) != 0 || isID(fld) ||
				!hasCustomOrLambda(fld) || !isMultiLangField(fld, false)
		})
}

// Returns if given field is a list of type
// This returns true for list of all non scalar types
func isTypeList(fld *ast.FieldDefinition) bool {
	_, scalar := inbuiltTypeToDgraph[fld.Type.Name()]
	return !scalar && fld.Type.Elem != nil
}

// Returns true if given field is a list of enum
func isEnumList(fld *ast.FieldDefinition, sch *ast.Schema) bool {
	typeDefn := sch.Types[fld.Type.Name()]
	return typeDefn.Kind == "ENUM" && fld.Type.Elem != nil
}

func hasOrderables(defn *ast.Definition, providesTypeMap map[string]bool) bool {
	return fieldAny(defn.Fields, func(fld *ast.FieldDefinition) bool {
		return isOrderable(fld, defn, providesTypeMap)
	})
}

func isOrderable(fld *ast.FieldDefinition, defn *ast.Definition,
	providesTypeMap map[string]bool) bool {
	// lists can't be ordered and NamedType will be empty for lists,
	// so it will return false for list fields
	// External field can't be ordered except when it is a @key field or
	// the field is an argument in `@provides` directive.
	// Multiple language fields(i.e. of type name@hi:en) are not orderable
	// We allow to generate aggregate fields for multi language fields
	if !hasExternal(fld) {
		return orderable[fld.Type.NamedType] && !hasCustomOrLambda(fld) &&
			!isMultiLangField(fld, false)
	}
	return isKeyField(fld, defn) || providesTypeMap[fld.Name]
}

// Returns true if the field is of type which can be summed. Eg: int, int64, float
func isSummable(fld *ast.FieldDefinition, defn *ast.Definition, providesTypeMap map[string]bool) bool {
	if externalAndNonKeyField(fld, defn, providesTypeMap) {
		return false
	}
	return summable[fld.Type.NamedType] && !hasCustomOrLambda(fld)
}

// isGroupable returns true if fld should appear in the XxxGroupableField enum.
// A field is groupable when it is:
//   - a non-list scalar (Int, Int64, Float, String, Boolean, DateTime) or an enum type
//   - not computed via @custom or @lambda
//   - not an external non-key field
//   - not of type ID (auto-generated, meaningless as a group key)
func isGroupable(fld *ast.FieldDefinition, schema *ast.Schema, defn *ast.Definition,
	providesTypeMap map[string]bool) bool {
	if fld.Type.NamedType == "" || fld.Type.NamedType == "ID" {
		return false
	}
	if hasCustomOrLambda(fld) {
		return false
	}
	if externalAndNonKeyField(fld, defn, providesTypeMap) {
		return false
	}
	if groupableScalars[fld.Type.NamedType] {
		return true
	}
	// Allow enum types as group keys (e.g. NoteStatus, JobType).
	typDef := schema.Types[fld.Type.NamedType]
	return typDef != nil && typDef.Kind == ast.Enum
}

// hasGroupables returns true if defn has at least one groupable field.
func hasGroupables(defn *ast.Definition, schema *ast.Schema, providesTypeMap map[string]bool) bool {
	for _, fld := range defn.Fields {
		if isGroupable(fld, schema, defn, providesTypeMap) {
			return true
		}
	}
	return false
}

func hasID(defn *ast.Definition) bool {
	return fieldAny(nonExternalAndKeyFields(defn), isID)
}

func hasXID(defn *ast.Definition) bool {
	return fieldAny(nonExternalAndKeyFields(defn), hasIDDirective)
}

func hasEmbedding(defn *ast.Definition) bool {
	return fieldAny(nonExternalAndKeyFields(defn), hasEmbeddingDirective)
}

// fieldAny returns true if any field in fields satisfies pred
func fieldAny(fields ast.FieldList, pred func(*ast.FieldDefinition) bool) bool {
	for _, fld := range fields {
		if pred(fld) {
			return true
		}
	}
	return false
}

// xidsCount returns count of fields which have @id directive
func xidsCount(fields ast.FieldList) int64 {
	var xidCount int64
	for _, fld := range fields {
		if hasIDDirective(fld) {
			xidCount++
		}
	}
	return xidCount
}

func addHashIfRequired(fld *ast.FieldDefinition, indexes []string) []string {
	id := fld.Directives.ForName(idDirective)
	if id != nil {
		// If @id directive is applied along with @search, we check if the search has hash as an
		// arg. If it doesn't and there is no exact arg, then we add hash in it.
		if !x.HasString(indexes, "hash") && !x.HasString(indexes, "exact") {
			indexes = append(indexes, "hash")
		}
	}
	return indexes
}

func getDefaultSearchIndex(fldName string) string {
	if search, ok := defaultSearches[fldName]; ok {
		return search
	}
	// it's an enum - always has hash index
	return "hash"

}

// getSearchArgs returns the name of the search applied to fld, or ""
// if fld doesn't have a search directive.
func getSearchArgs(fld *ast.FieldDefinition) []string {
	search := fld.Directives.ForName(searchDirective)
	id := fld.Directives.ForName(idDirective)
	fldType := fld.Type.Name()
	if search == nil {
		if id == nil {
			return nil
		}
		switch fldType {
		// If search directive wasn't supplied but id was, then hash is the only index
		// that we apply for string.
		case "String":
			return []string{"hash"}
		default:
			return []string{getDefaultSearchIndex(fldType)}
		}
	}
	if len(search.Arguments) == 0 ||
		len(search.Arguments.ForName(searchArgs).Value.Children) == 0 {
		return []string{getDefaultSearchIndex(fldType)}
	}
	val := search.Arguments.ForName(searchArgs).Value
	res := make([]string, len(val.Children))

	for i, child := range val.Children {
		res[i] = child.Value.Raw
	}

	res = addHashIfRequired(fld, res)
	sort.Strings(res)
	return res
}

// addTypeOrderable adds an input type that allows ordering in query.
// Two things are added: an enum with the names of all the orderable fields,
// for a type T that's called TOrderable; and an input type that allows saying
// order asc or desc, for type T that's called TOrder.
// TOrder's fields are TOrderable's.  So you
// might get:
// enum PostOrderable { datePublished, numLikes, ... }, and
// input PostOrder { asc : PostOrderable, desc: PostOrderable ...}
// Together they allow things like
// order: { asc: datePublished }
// and
// order: { asc: datePublished, then: { desc: title } }
//
// Dgraph allows multiple orderings `orderasc: datePublished, orderasc: title`
// to order by datePublished and then by title when dataPublished is the same.
// GraphQL doesn't allow the same field to be repeated, so
// `orderasc: datePublished, orderasc: title` wouldn't be valid.  Instead, our
// GraphQL orderings are given by the structure
// `order: { asc: datePublished, then: { asc: title } }`.
// a further `then` would be a third ordering, etc.
func addTypeOrderable(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	if !hasOrderables(defn, providesTypeMap) {
		return
	}

	orderName := defn.Name + "Order"
	orderableName := defn.Name + "Orderable"

	schema.Types[orderName] = &ast.Definition{
		Kind: ast.InputObject,
		Name: orderName,
		Fields: ast.FieldList{
			&ast.FieldDefinition{Name: "asc", Type: &ast.Type{NamedType: orderableName}},
			&ast.FieldDefinition{Name: "desc", Type: &ast.Type{NamedType: orderableName}},
			&ast.FieldDefinition{Name: "then", Type: &ast.Type{NamedType: orderName}},
		},
	}

	order := &ast.Definition{
		Kind: ast.Enum,
		Name: orderableName,
	}

	for _, fld := range defn.Fields {

		if isOrderable(fld, defn, providesTypeMap) {
			order.EnumValues = append(order.EnumValues,
				&ast.EnumValueDefinition{Name: fld.Name})
		}
	}

	schema.Types[orderableName] = order
}

func addAddPayloadType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	qry := &ast.FieldDefinition{
		Name: CamelCase(defn.Name),
		Type: ast.ListType(&ast.Type{
			NamedType: defn.Name,
		}, nil),
	}

	addFilterArgument(schema, qry)
	addOrderArgument(schema, qry, providesTypeMap)
	addPaginationArguments(qry)
	if schema.Types["Add"+defn.Name+"Input"] != nil {
		schema.Types["Add"+defn.Name+"Payload"] = &ast.Definition{
			Kind:   ast.Object,
			Name:   "Add" + defn.Name + "Payload",
			Fields: []*ast.FieldDefinition{qry, numUids},
		}
	}
}

func addUpdatePayloadType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	if !hasFilterable(defn) {
		return
	}

	if _, ok := schema.Types[defn.Name+"Patch"]; !ok {
		return
	}

	qry := &ast.FieldDefinition{
		Name: CamelCase(defn.Name),
		Type: &ast.Type{
			Elem: &ast.Type{
				NamedType: defn.Name,
			},
		},
	}

	addFilterArgument(schema, qry)
	addOrderArgument(schema, qry, providesTypeMap)
	addPaginationArguments(qry)

	schema.Types["Update"+defn.Name+"Payload"] = &ast.Definition{
		Kind: ast.Object,
		Name: "Update" + defn.Name + "Payload",
		Fields: []*ast.FieldDefinition{
			qry, numUids,
		},
	}
}

func addDeletePayloadType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	if !hasFilterable(defn) {
		return
	}

	qry := &ast.FieldDefinition{
		Name: CamelCase(defn.Name),
		Type: ast.ListType(&ast.Type{
			NamedType: defn.Name,
		}, nil),
	}

	addFilterArgument(schema, qry)
	addOrderArgument(schema, qry, providesTypeMap)
	addPaginationArguments(qry)

	msg := &ast.FieldDefinition{
		Name: "msg",
		Type: &ast.Type{NamedType: "String"},
	}

	schema.Types["Delete"+defn.Name+"Payload"] = &ast.Definition{
		Kind:   ast.Object,
		Name:   "Delete" + defn.Name + "Payload",
		Fields: []*ast.FieldDefinition{qry, msg, numUids},
	}
}

func addAggregationResultType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	aggregationResultTypeName := defn.Name + "AggregateResult"

	var aggregateFields []*ast.FieldDefinition

	countField := &ast.FieldDefinition{
		Name: "count",
		Type: &ast.Type{NamedType: "Int"},
	}

	aggregateFields = append(aggregateFields, countField)

	// Add Maximum and Minimum fields for fields which have an ordering defined
	// Maximum and Minimum fields are added for fields which are of type int, int64,
	// float, string, datetime .
	for _, fld := range defn.Fields {
		// Creating aggregateFieldType to store type of the aggregate fields like
		// max, min, avg, sum of scalar fields.
		aggregateFieldType := &ast.Type{
			NamedType: fld.Type.NamedType,
			NonNull:   false,
			// Explicitly setting NonNull to false as AggregateResultType is not used
			// as input type and the fields may not be always needed.
		}

		// Adds titleMax, titleMin fields for a field of name title.
		if isOrderable(fld, defn, providesTypeMap) || isMultiLangField(fld, false) {
			minField := &ast.FieldDefinition{
				Name: fld.Name + "Min",
				Type: aggregateFieldType,
			}
			maxField := &ast.FieldDefinition{
				Name: fld.Name + "Max",
				Type: aggregateFieldType,
			}
			aggregateFields = append(aggregateFields, minField, maxField)
		}

		// Adds scoreSum and scoreAvg field for a field of name score.
		// The type of scoreAvg is Float irrespective of the type of score.
		if isSummable(fld, defn, providesTypeMap) {
			sumField := &ast.FieldDefinition{
				Name: fld.Name + "Sum",
				Type: aggregateFieldType,
			}
			avgField := &ast.FieldDefinition{
				Name: fld.Name + "Avg",
				Type: &ast.Type{
					// Average should always be of type Float
					NamedType: "Float",
					NonNull:   false,
				},
			}
			aggregateFields = append(aggregateFields, sumField, avgField)
		}
	}

	schema.Types[aggregationResultTypeName] = &ast.Definition{
		Kind:   ast.Object,
		Name:   aggregationResultTypeName,
		Fields: aggregateFields,
	}
}

// typeHasGroupableDescendant returns true if defn or any type reachable from it through
// single-valued object edges has at least one field that addGroupByFieldInput would expose
// as a Boolean terminal selector. The exclusions here must exactly mirror those in
// addGroupByFieldInput so the two functions never disagree.
// visited prevents infinite loops on cyclic schemas.
func typeHasGroupableDescendant(defn *ast.Definition, schema *ast.Schema, visited map[string]bool) bool {
	if defn == nil || visited[defn.Name] {
		return false
	}
	visited[defn.Name] = true
	for _, fld := range defn.Fields {
		// Mirror addGroupByFieldInput exclusions exactly.
		if fld.Name == "count" {
			continue // reserved for the aggregate field in XxxGroupByResult
		}
		if hasCustomOrLambda(fld) {
			continue
		}
		if fld.Type.NamedType == "" || fld.Type.NamedType == "ID" {
			continue // list field or ID — skip
		}
		if groupableScalars[fld.Type.NamedType] {
			return true
		}
		td := schema.Types[fld.Type.NamedType]
		if td == nil {
			continue
		}
		if td.Kind == ast.Enum {
			return true
		}
		// Single-valued object edge — recurse (cap depth via visited).
		if td.Kind == ast.Object {
			if typeHasGroupableDescendant(td, schema, visited) {
				return true
			}
		}
	}
	return false
}

// addGroupByFieldInput recursively generates the XxxGroupByField input type for defn.
// The generated type has:
//   - A Boolean field for each direct groupable scalar/enum (terminal selector, set to true).
//   - A XxxGroupByField-typed field for each single-valued object edge whose target type
//     has at least one groupable descendant (navigation step).
//
// generating tracks in-progress types to avoid infinite recursion on cyclic schemas.
// GraphQL explicitly allows circular input types so the generated schema is valid.
func addGroupByFieldInput(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool, generating map[string]bool) {
	typeName := defn.Name + "GroupByField"
	if schema.Types[typeName] != nil || generating[typeName] {
		return // already generated or generation in progress (cycle)
	}
	generating[typeName] = true
	defer delete(generating, typeName)

	var fields []*ast.FieldDefinition

	for _, fld := range defn.Fields {
		if fld.Name == "count" {
			continue // reserved for the aggregate field in XxxGroupByResult
		}
		if hasCustomOrLambda(fld) {
			continue
		}
		if externalAndNonKeyField(fld, defn, providesTypeMap) {
			continue
		}

		if fld.Type.NamedType == "" {
			continue // list field — skip
		}

		if fld.Type.NamedType == "ID" {
			continue // ID fields are not useful as group keys
		}

		// Direct groupable scalar or enum → Boolean terminal.
		if groupableScalars[fld.Type.NamedType] {
			fields = append(fields, &ast.FieldDefinition{
				Name: fld.Name,
				Type: &ast.Type{NamedType: "Boolean"},
			})
			continue
		}
		td := schema.Types[fld.Type.NamedType]
		if td == nil {
			continue
		}
		if td.Kind == ast.Enum {
			fields = append(fields, &ast.FieldDefinition{
				Name: fld.Name,
				Type: &ast.Type{NamedType: "Boolean"},
			})
			continue
		}
		// Single-valued object edge — recurse if the target has groupable descendants.
		if td.Kind == ast.Object {
			if typeHasGroupableDescendant(td, schema, map[string]bool{}) {
				// Recurse: ensure the target's GroupByField type exists first.
				addGroupByFieldInput(schema, td, providesTypeMap, generating)
				// Only add the navigation field if recursion actually created the type.
				// (typeHasGroupableDescendant can be optimistic; addGroupByFieldInput may
				// still find 0 includable fields and create nothing.)
				if schema.Types[td.Name+"GroupByField"] != nil || generating[td.Name+"GroupByField"] {
					fields = append(fields, &ast.FieldDefinition{
						Name: fld.Name,
						Type: &ast.Type{NamedType: td.Name + "GroupByField"},
					})
				}
			}
		}

	}

	if len(fields) == 0 {
		return // nothing groupable reachable from this type
	}

	schema.Types[typeName] = &ast.Definition{
		Kind:   ast.InputObject,
		Name:   typeName,
		Fields: fields,
	}
}

// addGroupBySpecInput generates the XxxGroupBySpec input type:
//
//	input NoteGroupBySpec {
//	    field: NoteGroupByField!     # typed object navigation — set one Boolean to true
//	    by:    DateTimeGranularity   # only valid on DateTime leaf fields
//	    tz:    String               # IANA timezone, only valid together with `by`
//	}
func addGroupBySpecInput(schema *ast.Schema, defn *ast.Definition) {
	fieldInputName := defn.Name + "GroupByField"
	if schema.Types[fieldInputName] == nil {
		return // no groupable fields or edges on this type
	}
	inputName := defn.Name + "GroupBySpec"
	schema.Types[inputName] = &ast.Definition{
		Kind: ast.InputObject,
		Name: inputName,
		Fields: []*ast.FieldDefinition{
			{
				Name: "field",
				Type: &ast.Type{NamedType: fieldInputName, NonNull: true},
			},
			{
				Name: "by",
				Type: &ast.Type{NamedType: "DateTimeGranularity"},
			},
			{
				Name: "tz",
				Type: &ast.Type{NamedType: "String"},
			},
		},
	}
}

// addGroupByResultType generates the XxxGroupByResult type, which combines:
//   - groupKeys: [GroupByKeyValue!] — dynamic bucket key fields (path + string value)
//   - count: Int
//   - {field}Min / {field}Max for every orderable field on the root type
//   - {field}Sum / {field}Avg for every summable field on the root type
//
// Because groupBy now uses Dgraph value variables at the root level, all aggregates
// are always computed over root-type UIDs regardless of whether the groupBy key is a
// direct field or a nested path.
func addGroupByResultType(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) {
	fieldInputName := defn.Name + "GroupByField"
	if schema.Types[fieldInputName] == nil {
		return // no groupable fields or edges on this type
	}
	resultTypeName := defn.Name + "GroupByResult"
	var fields []*ast.FieldDefinition

	// Dynamic group-key field. Instead of one named field per groupable field, we use a
	// single groupKeys array. This supports direct fields, 1-hop, and N-hop nested paths
	// without combinatorial schema explosion.
	fields = append(fields, &ast.FieldDefinition{
		Name: "groupKeys",
		Type: &ast.Type{
			Elem:    &ast.Type{NamedType: "GroupByKeyValue", NonNull: true},
			NonNull: true,
		},
	})

	// Aggregate fields — always present; meaningful for all spec types because @groupby
	// runs at root level using val(__gby_N) value variables.
	fields = append(fields, &ast.FieldDefinition{
		Name: "count",
		Type: &ast.Type{NamedType: "Int"},
	})

	for _, fld := range defn.Fields {
		aggFieldType := &ast.Type{NamedType: fld.Type.NamedType, NonNull: false}
		if isOrderable(fld, defn, providesTypeMap) || isMultiLangField(fld, false) {
			fields = append(fields,
				&ast.FieldDefinition{Name: fld.Name + "Min", Type: aggFieldType},
				&ast.FieldDefinition{Name: fld.Name + "Max", Type: aggFieldType},
			)
		}
		if isSummable(fld, defn, providesTypeMap) {
			fields = append(fields,
				&ast.FieldDefinition{Name: fld.Name + "Sum", Type: aggFieldType},
				&ast.FieldDefinition{Name: fld.Name + "Avg", Type: &ast.Type{NamedType: "Float"}},
			)
		}
	}

	schema.Types[resultTypeName] = &ast.Definition{
		Kind:   ast.Object,
		Name:   resultTypeName,
		Fields: fields,
	}
}

// addGroupByQuery adds the groupByXxx root query to the Query type:
//
//	groupByNote(filter: NoteFilter, groupBy: [NoteGroupBySpec!]!): [NoteGroupByResult]
func addGroupByQuery(schema *ast.Schema, defn *ast.Definition) {
	specTypeName := defn.Name + "GroupBySpec"
	resultTypeName := defn.Name + "GroupByResult"
	if schema.Types[specTypeName] == nil || schema.Types[resultTypeName] == nil {
		return
	}

	qry := &ast.FieldDefinition{
		Name: "groupBy" + defn.Name,
		Type: ast.ListType(&ast.Type{NamedType: resultTypeName}, nil),
	}

	// Optional filter argument — same filter input used by queryXxx.
	filterName := defn.Name + "Filter"
	if schema.Types[filterName] != nil {
		qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
			Name: "filter",
			Type: &ast.Type{NamedType: filterName},
		})
	}

	// Required groupBy argument: [NoteGroupBySpec!]!
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: "groupBy",
		Type: &ast.Type{
			Elem:    &ast.Type{NamedType: specTypeName, NonNull: true},
			NonNull: true,
		},
	})

	if schema.Query == nil {
		return
	}
	schema.Query.Fields = append(schema.Query.Fields, qry)
}

func addGetQuery(schema *ast.Schema, defn *ast.Definition,
	providesTypeMap map[string]bool, generateSubscription bool) {
	hasIDField := hasID(defn)
	hasXIDField := hasXID(defn)
	xidCount := xidsCount(defn.Fields)
	if !hasIDField && !hasXIDField {
		return
	}
	qry := &ast.FieldDefinition{
		Name: "get" + defn.Name,
		Type: &ast.Type{
			NamedType: defn.Name,
		},
	}

	// If the defn, only specified one of ID/XID field, then they are mandatory. If it specified
	// both, then they are optional.
	if hasIDField {
		fields := getIDField(defn, providesTypeMap)
		qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
			Name: fields[0].Name,
			Type: &ast.Type{
				NamedType: idTypeFor(defn),
				NonNull:   !hasXIDField,
			},
		})
	}

	if hasXIDField {
		var idWithoutUniqueArgExists bool
		for _, fld := range defn.Fields {
			if hasIDDirective(fld) {
				if !hasInterfaceArg(fld) {
					idWithoutUniqueArgExists = true
				}
				qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
					Name: fld.Name,
					Type: &ast.Type{
						NamedType: fld.Type.Name(),
						NonNull:   !hasIDField && xidCount <= 1,
					},
				})
			}
		}
		if defn.Kind == "INTERFACE" && idWithoutUniqueArgExists {
			qry.Directives = append(
				qry.Directives, &ast.Directive{Name: deprecatedDirective,
					Arguments: ast.ArgumentList{&ast.Argument{Name: "reason",
						Value: &ast.Value{Raw: "@id argument for get query on interface is being" +
							" deprecated. Only those @id fields which have interface argument" +
							" set to true will be available in getQuery argument on interface" +
							" post v21.11.0, please update your schema accordingly.",
							Kind: ast.StringValue}}}})
		}
	}
	schema.Query.Fields = append(schema.Query.Fields, qry)
	subs := defn.Directives.ForName(subscriptionDirective)
	if subs != nil || generateSubscription {
		schema.Subscription.Fields = append(schema.Subscription.Fields, qry)
	}
}

// addSimilarByEmbeddingQuery adds a query to perform similarity based search on
// a specified embedding as an array of floats
// schema - the graphQL schema. The schema will be modified by this operation
// defn - The type definition for the object for which this query will be added
func addSimilarByEmbeddingQuery(schema *ast.Schema, defn *ast.Definition) {

	qry := &ast.FieldDefinition{
		Name: SimilarQueryPrefix + defn.Name + SimilarByEmbeddingQuerySuffix,
		Type: &ast.Type{
			Elem: &ast.Type{
				NamedType: defn.Name,
			},
		},
	}

	// The new field is "vector_distance". Add it to input Type
	if defn.Fields.ForName(SimilarQueryDistanceFieldName) == nil {
		defn.Fields = append(defn.Fields,
			&ast.FieldDefinition{
				Name: SimilarQueryDistanceFieldName,
				Type: &ast.Type{NamedType: "Float"}})
	}
	// Define the enum to
	//select from among all predicates with "@embedding" directives
	enumName := defn.Name + EmbeddingEnumSuffix
	enum := &ast.Definition{
		Kind: ast.Enum,
		Name: enumName,
	}

	for _, fld := range defn.Fields {
		if hasEmbeddingDirective(fld) {
			enum.EnumValues = append(enum.EnumValues,
				&ast.EnumValueDefinition{Name: fld.Name})
		}
	}
	schema.Types[enumName] = enum

	//Accept the name of embedding field
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarByArgName,
		Type: &ast.Type{NamedType: enumName, NonNull: true},
	})

	// Accept the topK, number of nearest neighbors to
	// return
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarTopKArgName,
		Type: &ast.Type{
			NamedType: "Int",
			NonNull:   true,
		},
	})

	// Accept an array of floats as the search vector
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name:        SimilarVectorArgName,
		Description: "Search vector",
		Type: &ast.Type{
			Elem: &ast.Type{
				NamedType: "Float",
				NonNull:   true,
			},
			NonNull: false,
		},
	})

	// Accept a string for generating embedding
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name:        SimilarTextArgName,
		Description: "Search text",
		Type: &ast.Type{
			NamedType: "String",
			NonNull:   false,
		},
	})

	// Accept a float as the distance threshold
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name:        "distance",
		Description: "Distance threshold",
		Type: &ast.Type{
			NamedType: "Float",
			NonNull:   false,
		},
	})

	// Accept optional ef parameter for HNSW search
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarEfArgName,
		Type: &ast.Type{
			NamedType: "Int",
			NonNull:   false,
		},
	})

	// Accept optional distance_threshold parameter for filtering results
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarDistanceThresholdArgName,
		Type: &ast.Type{
			NamedType: "Float",
			NonNull:   false,
		},
	})

	addFilterArgument(schema, qry)

	schema.Query.Fields = append(schema.Query.Fields, qry)
}

// addSimilarByIdQuery adds a query that looks up a node based on an id/xid.
// The query then performs a similarity search based on the value of the
// selected embedding field to find similar objects
// schema - The graphQL schema. New enums and result type are added to the schema
// defn - The object type for which the query is added
func addSimilarByIdQuery(schema *ast.Schema, defn *ast.Definition,
	providesTypeMap map[string]bool) {
	hasIDField := hasID(defn)
	hasXIDField := hasXID(defn)
	xidCount := xidsCount(defn.Fields)
	if !hasIDField && !hasXIDField {
		return
	}

	// create the new query, querySimilar<Type>ById
	qry := &ast.FieldDefinition{
		Name: SimilarQueryPrefix + defn.Name + SimilarByIdQuerySuffix,
		Type: &ast.Type{
			Elem: &ast.Type{
				NamedType: defn.Name,
			},
		},
	}

	// The new field is "vector_distance". Add it to input Type
	if defn.Fields.ForName(SimilarQueryDistanceFieldName) == nil {
		defn.Fields = append(defn.Fields,
			&ast.FieldDefinition{
				Name: SimilarQueryDistanceFieldName,
				Type: &ast.Type{NamedType: "Float"}})
	}
	// If the defn, only specified one of ID/XID field, then they are mandatory.
	// If it specified both, then they are optional.
	if hasIDField {
		fields := getIDField(defn, providesTypeMap)
		qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
			Name: fields[0].Name,
			Type: &ast.Type{
				NamedType: idTypeFor(defn),
				NonNull:   !hasXIDField,
			},
		})
	}

	if hasXIDField {
		var idWithoutUniqueArgExists bool
		for _, fld := range defn.Fields {
			if hasIDDirective(fld) {
				if !hasInterfaceArg(fld) {
					idWithoutUniqueArgExists = true
				}
				qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
					Name: fld.Name,
					Type: &ast.Type{
						NamedType: fld.Type.Name(),
						NonNull:   !hasIDField && xidCount <= 1,
					},
				})
			}
		}
		if defn.Kind == "INTERFACE" && idWithoutUniqueArgExists {
			qry.Directives = append(
				qry.Directives, &ast.Directive{Name: deprecatedDirective,
					Arguments: ast.ArgumentList{&ast.Argument{Name: "reason",
						Value: &ast.Value{Raw: "@id argument for get query on interface is being" +
							" deprecated. Only those @id fields which have interface argument" +
							" set to true will be available in getQuery argument on interface" +
							" post v21.11.0, please update your schema accordingly.",
							Kind: ast.StringValue}}}})
		}
	}

	// Define the enum to
	//select from among all predicates with "@embedding" directives
	enumName := defn.Name + EmbeddingEnumSuffix
	enum := &ast.Definition{
		Kind: ast.Enum,
		Name: enumName,
	}

	for _, fld := range defn.Fields {
		if hasEmbeddingDirective(fld) {
			enum.EnumValues = append(enum.EnumValues,
				&ast.EnumValueDefinition{Name: fld.Name})
		}
	}
	schema.Types[enumName] = enum

	// Accept the name of the embedding field.
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarByArgName,
		Type: &ast.Type{NamedType: enumName, NonNull: true},
	})

	// Accept the topK, number of nearest neighbors to
	// return
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarTopKArgName,
		Type: &ast.Type{
			NamedType: "Int",
			NonNull:   true,
		},
	})

	// Accept optional ef parameter for HNSW search
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarEfArgName,
		Type: &ast.Type{
			NamedType: "Int",
			NonNull:   false,
		},
	})

	// Accept optional distance_threshold parameter for filtering results
	qry.Arguments = append(qry.Arguments, &ast.ArgumentDefinition{
		Name: SimilarDistanceThresholdArgName,
		Type: &ast.Type{
			NamedType: "Float",
			NonNull:   false,
		},
	})

	addFilterArgument(schema, qry)
	schema.Query.Fields = append(schema.Query.Fields, qry)
}

func addFilterQuery(
	schema *ast.Schema,
	defn *ast.Definition,
	providesTypeMap map[string]bool,
	generateSubscription bool,
) {
	qry := &ast.FieldDefinition{
		Name: "query" + defn.Name,
		Type: &ast.Type{
			Elem: &ast.Type{
				NamedType: defn.Name,
			},
		},
	}
	addFilterArgument(schema, qry)
	addOrderArgument(schema, qry, providesTypeMap)
	addPaginationArguments(qry)

	schema.Query.Fields = append(schema.Query.Fields, qry)
	subs := defn.Directives.ForName(subscriptionDirective)
	if subs != nil || generateSubscription {
		schema.Subscription.Fields = append(schema.Subscription.Fields, qry)
	}

}

func addAggregationQuery(schema *ast.Schema,
	defn *ast.Definition, generateSubscription bool) {
	qry := &ast.FieldDefinition{
		Name: "aggregate" + defn.Name,
		Type: &ast.Type{
			NamedType: defn.Name + "AggregateResult",
		},
	}
	addFilterArgumentForField(schema, qry, defn.Name)

	schema.Query.Fields = append(schema.Query.Fields, qry)
	subs := defn.Directives.ForName(subscriptionDirective)
	if subs != nil || generateSubscription {
		schema.Subscription.Fields = append(schema.Subscription.Fields, qry)
	}

}

func addPasswordQuery(schema *ast.Schema,
	defn *ast.Definition, providesTypeMap map[string]bool) {
	hasIDField := hasID(defn)
	hasXIDField := hasXID(defn)
	if !hasIDField && !hasXIDField {
		return
	}

	idField := getIDField(defn, providesTypeMap)
	if !hasIDField {
		idField = getXIDField(defn, providesTypeMap)
	}
	passwordField := getPasswordField(defn)
	if passwordField == nil {
		return
	}

	qry := &ast.FieldDefinition{
		Name: "check" + defn.Name + "Password",
		Type: &ast.Type{
			NamedType: defn.Name,
		},
		Arguments: []*ast.ArgumentDefinition{
			{
				Name: idField[0].Name,
				Type: idField[0].Type,
			},
			{
				Name: passwordField.Name,
				Type: &ast.Type{
					NamedType: "String",
					NonNull:   true,
				},
			},
		},
	}
	schema.Query.Fields = append(schema.Query.Fields, qry)
}

func addQueries(
	schema *ast.Schema,
	defn *ast.Definition,
	providesTypeMap map[string]bool,
	params *GenerateDirectiveParams,
) {
	if params.generateGetQuery {
		addGetQuery(schema, defn, providesTypeMap, params.generateSubscription)
		if hasEmbedding(defn) {
			addSimilarByIdQuery(schema, defn, providesTypeMap)
			addSimilarByEmbeddingQuery(schema, defn)
		}
	}

	if params.generatePasswordQuery {
		addPasswordQuery(schema, defn, providesTypeMap)
	}

	if params.generateFilterQuery {
		addFilterQuery(schema, defn, providesTypeMap, params.generateSubscription)
	}

	if params.generateAggregateQuery {
		addAggregationQuery(schema, defn, params.generateSubscription)
	}
}

func addAddMutation(schema *ast.Schema, defn *ast.Definition) {
	if schema.Types["Add"+defn.Name+"Input"] == nil {
		return
	}

	add := &ast.FieldDefinition{
		Name: "add" + defn.Name,
		Type: &ast.Type{
			NamedType: "Add" + defn.Name + "Payload",
		},
		Arguments: []*ast.ArgumentDefinition{
			{
				Name: "input",
				Type: &ast.Type{
					NamedType: "[Add" + defn.Name + "Input!]",
					NonNull:   true,
				},
			},
		},
	}
	if hasXID(defn) {
		add.Arguments = append(add.Arguments,
			&ast.ArgumentDefinition{
				Name: "upsert",
				Type: &ast.Type{NamedType: "Boolean"},
			})
	}

	schema.Mutation.Fields = append(schema.Mutation.Fields, add)

}

func addUpdateMutation(schema *ast.Schema, defn *ast.Definition) {
	if !hasFilterable(defn) {
		return
	}

	if _, ok := schema.Types[defn.Name+"Patch"]; !ok {
		return
	}

	upd := &ast.FieldDefinition{
		Name: "update" + defn.Name,
		Type: &ast.Type{
			NamedType: "Update" + defn.Name + "Payload",
		},
		Arguments: []*ast.ArgumentDefinition{
			{
				Name: "input",
				Type: &ast.Type{
					NamedType: "Update" + defn.Name + "Input",
					NonNull:   true,
				},
			},
		},
	}
	schema.Mutation.Fields = append(schema.Mutation.Fields, upd)
}

func addDeleteMutation(schema *ast.Schema, defn *ast.Definition) {
	if !hasFilterable(defn) {
		return
	}

	del := &ast.FieldDefinition{
		Name: "delete" + defn.Name,
		Type: &ast.Type{
			NamedType: "Delete" + defn.Name + "Payload",
		},
		Arguments: []*ast.ArgumentDefinition{
			{
				Name: "filter",
				Type: &ast.Type{NamedType: defn.Name + "Filter", NonNull: true},
			},
		},
	}
	schema.Mutation.Fields = append(schema.Mutation.Fields, del)
}

func addMutations(schema *ast.Schema, defn *ast.Definition, params *GenerateDirectiveParams) {
	if params.generateAddMutation {
		addAddMutation(schema, defn)
	}
	if params.generateUpdateMutation {
		addUpdateMutation(schema, defn)
		addSoftDeleteMutations(schema, defn)
	}
	if params.generateDeleteMutation {
		addDeleteMutation(schema, defn)
	}
	addSoftUnitMutations(schema, defn)
}

func createField(schema *ast.Schema, fld *ast.FieldDefinition) *ast.FieldDefinition {
	fieldTypeKind := schema.Types[fld.Type.Name()].Kind
	if fieldTypeKind == ast.Object || fieldTypeKind == ast.Interface || fieldTypeKind == ast.Union {
		newDefn := &ast.FieldDefinition{
			Name: fld.Name,
		}

		newDefn.Type = &ast.Type{}
		newDefn.Type.NonNull = fld.Type.NonNull
		if fld.Type.NamedType != "" {
			newDefn.Type.NamedType = fld.Type.Name() + "Ref"
		} else {
			newDefn.Type.Elem = &ast.Type{
				NamedType: fld.Type.Name() + "Ref",
				NonNull:   fld.Type.Elem.NonNull,
			}
		}

		return newDefn
	}

	newFld := *fld
	newFldType := *fld.Type
	newFld.Type = &newFldType
	newFld.Directives = nil
	newFld.Arguments = nil
	return &newFld
}

func getPatchFields(schema *ast.Schema, defn *ast.Definition, providesTypeMap map[string]bool) ast.FieldList {
	fldList := make([]*ast.FieldDefinition, 0)
	for _, fld := range defn.Fields {
		if isIDField(defn, fld) {
			continue
		}

		// Ignore Fields with @external directives also as they shouldn't be present
		// in the Patch Type also. If the field is an argument to `@provides` directive
		// then it should be present.
		if externalAndNonKeyField(fld, defn, providesTypeMap) {
			continue
		}
		// Fields with @custom/@lambda directive should not be part of mutation input,
		// hence we skip them.
		if hasCustomOrLambda(fld) {
			continue
		}
		// We don't include fields in update patch, which corresponds to multiple language tags in dgraph
		// Example, nameHi_En:  String @dgraph(pred:"Person.name@hi:en")
		// We don't add above field in update patch because it corresponds to multiple languages
		if isMultiLangField(fld, true) {
			continue
		}
		// Remove edges which have a reverse predicate as they should only be updated through their
		// forward edge.
		fname := fieldName(fld, defn.Name)
		if strings.HasPrefix(fname, "~") || strings.HasPrefix(fname, "<~") {
			continue
		}

		// Fields with @hasInverse(immutable: true) must not appear in the patch type.
		// They are write-once: settable on creation, permanently fixed thereafter.
		// Excluding from XxxPatch covers both `set` and `remove` clauses since both use
		// the same patch type.
		//
		// Exception: list-type fields (e.g. Parent.children: [Child]) are NOT excluded
		// even when they carry immutable: true. The immutability semantics apply to the
		// scalar (child) side only — the parent list can still grow. Excluding the list
		// field from the patch type would block updateParent from triggering
		// @default/@transform re-evaluation on the parent node.
		if dir := fld.Directives.ForName(inverseDirective); dir != nil {
			if immArg := dir.Arguments.ForName(inverseImmutableArg); immArg != nil && immArg.Value.Raw == "true" {
				if fld.Type.NamedType != "" { // scalar only — skip list fields
					continue
				}
			}
		}

		// Auto-propagation: if this field is the *scalar* (one-to-one) inverse of another
		// field that carries @hasInverse(immutable: true), then this side is also
		// effectively immutable and must be excluded from the patch type.
		//
		// E.g. Owner.house: House  @hasInverse(field: "owner", immutable: true)
		//   → house is excluded from OwnerPatch (can't reassign the owner's house).
		//
		// We deliberately do NOT apply this to list-type fields. A list field like
		//   JobAd.hasPortalForm: [PortalForm]
		// whose children carry @hasInverse(field: forJobAd, immutable: true) is
		// different: the immutability means a PortalForm cannot be *reassigned* to a
		// different JobAd, but the JobAd's list can still grow (new PortalForms added).
		// Excluding it from JobAdPatch would make it impossible to trigger JobAd's
		// @default/@transform evaluation (e.g. hasAdPostRecord) via updateJobAd.
		if fld.Type.NamedType != "" { // scalar (non-list) field only
			if invDir := fld.Directives.ForName(inverseDirective); invDir != nil {
				if invField := invDir.Arguments.ForName("field"); invField != nil {
					invTypeDef := schema.Types[fld.Type.Name()]
					if invTypeDef != nil {
						if invFld := invTypeDef.Fields.ForName(invField.Value.Raw); invFld != nil {
							if invFldDir := invFld.Directives.ForName(inverseDirective); invFldDir != nil {
								if immArg := invFldDir.Arguments.ForName(inverseImmutableArg); immArg != nil && immArg.Value.Raw == "true" {
									continue
								}
							}
						}
					}
				}
			}
		}

		// Even if a field isn't referenceable with an ID or XID, it can still go into an
		// input/update type because it can be created (but not linked by reference) as
		// part of the mutation.
		//
		// But if it's an interface, that can't happen because you can't directly create
		// interfaces - only the types that implement them
		if schema.Types[fld.Type.Name()].Kind == ast.Interface &&
			(!hasID(schema.Types[fld.Type.Name()]) && !hasXID(schema.Types[fld.Type.Name()])) {
			continue
		}

		// Fields with field-level @generate(mutation: { update: false }) must not appear
		// in the patch type so clients cannot set them in update mutations.
		// Internal mechanisms (@default, @transform) still write to these fields at runtime.
		if !isFieldGenerateUpdate(fld) {
			continue
		}

		fldList = append(fldList, createField(schema, fld))
	}

	pd := getPasswordField(defn)
	if pd == nil {
		return fldList
	}
	return append(fldList, pd)
}

// getFieldsWithoutIDType returns the fields of defn that are not of ID (uid) type,
// after applying the standard exclusion filters (external, custom/lambda, reverse, etc.).
//
// isAddingInput: when true, multi-language fields are excluded (they use the lang-tagged
// variant in AddXxxInput).
//
// forRef: when true, @id (XID) fields bypass the isFieldGenerateAdd gate so they always
// appear in TypeRef. XID fields are identity keys — the Ref type is used to reference
// existing nodes, not to create them, so @generate(mutation:{add:false}) must not exclude
// them. All other callers pass forRef=false.
func getFieldsWithoutIDType(schema *ast.Schema, defn *ast.Definition,
	providesTypeMap map[string]bool, isAddingInput bool, forRef ...bool) ast.FieldList {
	isRefType := len(forRef) > 0 && forRef[0]
	fldList := make([]*ast.FieldDefinition, 0)
	for _, fld := range defn.Fields {
		if isIDField(defn, fld) {
			continue
		}

		// Ignore Fields with @external directives and excluding those which are present
		// as an argument in @key directive
		if externalAndNonKeyField(fld, defn, providesTypeMap) {
			continue
		}

		// Fields with @custom/@lambda directive should not be part of mutation input,
		// hence we skip them.
		if hasCustomOrLambda(fld) {
			continue
		}
		// see the comment in getNonIDFields as well.
		if isMultiLangField(fld, true) && isAddingInput {
			continue
		}
		// Remove edges which have a reverse predicate as they should only be updated through their
		// forward edge.
		fname := fieldName(fld, defn.Name)
		if strings.HasPrefix(fname, "~") || strings.HasPrefix(fname, "<~") {
			continue
		}

		// see also comment in getPatchFields
		if schema.Types[fld.Type.Name()].Kind == ast.Interface &&
			(!hasID(schema.Types[fld.Type.Name()]) && !hasXID(schema.Types[fld.Type.Name()])) {
			continue
		}

		// Fields with field-level @generate(mutation: { add: false }) must not appear
		// in AddXxxInput so clients cannot supply them on creation.
		// Internal mechanisms (@default, @transform) still write to these fields at runtime —
		// @default fires when obj[field] == nil, which is always true here.
		//
		// Exception: when building TypeRef (isRefType=true), @id (XID) fields are always
		// included — they are identity keys used to reference existing nodes, so
		// @generate(mutation:{add:false}) must not gate them out of the Ref type.
		if !isFieldGenerateAdd(fld) && !(isRefType && hasIDDirective(fld)) {
			continue
		}

		// if the field has a @default(add) value it is optional in add input
		// an error value also indicates that the default value is provided but might encounter a runtime error.
		var field = createField(schema, fld)
		if value, _, err := getDefaultValue(schema, fld, "add", defn.Name, nil, AuthCtx{}, nil, nil); err != nil || value != nil {
			field.Type.NonNull = false
		}

		fldList = append(fldList, field)
	}

	pd := getPasswordField(defn)
	if pd == nil {
		return fldList
	}
	return append(fldList, pd)
}

// isFieldGenerateAdd reports whether the field is allowed to appear in AddXxxInput.
// Returns false only when @generate(mutation: { add: false }) is explicitly declared on
// the field definition. Returns true when the directive is absent or add is true/omitted.
func isFieldGenerateAdd(fld *ast.FieldDefinition) bool {
	return fieldGenerateMutationFlag(fld, generateAddField)
}

// isFieldGenerateUpdate reports whether the field is allowed to appear in XxxPatch.
// Returns false only when @generate(mutation: { update: false }) is explicitly declared.
func isFieldGenerateUpdate(fld *ast.FieldDefinition) bool {
	return fieldGenerateMutationFlag(fld, generateUpdateField)
}

// fieldGenerateMutationFlag is the shared implementation for isFieldGenerateAdd /
// isFieldGenerateUpdate. It reads @generate(mutation: { <flagName>: Boolean }) from
// a field definition and returns the boolean value (default: true when absent).
func fieldGenerateMutationFlag(fld *ast.FieldDefinition, flagName string) bool {
	dir := fld.Directives.ForName(generateDirective)
	if dir == nil {
		return true
	}
	mutArg := dir.Arguments.ForName(generateMutationArg)
	if mutArg == nil {
		return true
	}
	flagFld := mutArg.Value.Children.ForName(flagName)
	if flagFld == nil {
		return true
	}
	val, err := flagFld.Value(nil)
	if err != nil {
		return true // on parse error, be permissive
	}
	boolVal, ok := val.(bool)
	if !ok {
		return true
	}
	return boolVal
}

// isFieldGenerateQuery reports whether the field is allowed to appear in query results
// (i.e., in the output type visible to GraphQL clients).
// Returns false only when @generate(query: false) is explicitly declared on the field.
// When false, the field is stripped from defn.Fields after mutation inputs are generated,
// so it becomes invisible to clients but remains writable by @default and @transform.
func isFieldGenerateQuery(fld *ast.FieldDefinition) bool {
	dir := fld.Directives.ForName(generateDirective)
	if dir == nil {
		return true
	}
	queryArg := dir.Arguments.ForName(generateQueryArg)
	if queryArg == nil {
		return true
	}
	// At field level, query: Boolean (not GenerateQueryParams) — check raw value directly.
	val, err := queryArg.Value.Value(nil)
	if err != nil {
		return true
	}
	boolVal, ok := val.(bool)
	if !ok {
		return true
	}
	return boolVal
}

// stripQueryHiddenFields removes fields with @generate(query: false) from defn.Fields.
// This is called in completeSchema after mutation input types have been generated
// (addInputType, addPatchType, addUpdateType — which all read defn.Fields), and before
// query-facing types are built (addFieldFilters, addQueries, addTypeOrderable).
// After stripping, query results, filters, and orderable enums no longer include these fields,
// making them completely invisible to GraphQL clients.
// The stripped fields are preserved in meta.queryHiddenFields so the runtime engine can
// evaluate @default, @transform, @validate, and write to Dgraph storage predicates.
func stripQueryHiddenFields(defn *ast.Definition, meta *metaInfo) {
	filtered := defn.Fields[:0]
	for _, fld := range defn.Fields {
		if isFieldGenerateQuery(fld) {
			filtered = append(filtered, fld)
		} else if meta != nil {
			if meta.queryHiddenFields == nil {
				meta.queryHiddenFields = make(map[string][]*ast.FieldDefinition)
			}
			meta.queryHiddenFields[defn.Name] = append(meta.queryHiddenFields[defn.Name], fld)
		}
	}
	defn.Fields = filtered
}

// This function check if given gql field has multiple language tags
func isMultiLangField(fld *ast.FieldDefinition, isMutationInput bool) bool {
	dgDirective := fld.Directives.ForName(dgraphDirective)
	if dgDirective == nil {
		return false
	}
	pred := dgDirective.Arguments.ForName("pred")
	if pred == nil {
		return false
	}
	if strings.Contains(pred.Value.Raw, "@") {
		langs := strings.Split(pred.Value.Raw, "@")[1]
		if isMutationInput {
			return strings.Contains(langs, ":") || langs == "."
		}
		return strings.Contains(langs, ":")
	}
	return false
}

func getIDField(defn *ast.Definition, providesTypeMap map[string]bool) ast.FieldList {
	fldList := make([]*ast.FieldDefinition, 0)
	for _, fld := range defn.Fields {
		if isIDField(defn, fld) {
			// Excluding those fields which are external and are not @key and are not
			// used as an argument in `@provides` directive.
			if externalAndNonKeyField(fld, defn, providesTypeMap) {
				continue
			}
			newFld := *fld
			newFldType := *fld.Type
			newFld.Type = &newFldType
			newFld.Directives = nil
			newFld.Arguments = nil
			fldList = append(fldList, &newFld)
			break
		}
	}
	return fldList
}

func getPasswordField(defn *ast.Definition) *ast.FieldDefinition {
	var fldList *ast.FieldDefinition
	for _, directive := range defn.Directives {
		fd := convertPasswordDirective(directive)
		if fd == nil {
			continue
		}
		fldList = fd
	}
	return fldList
}

func getXIDField(defn *ast.Definition, providesTypeMap map[string]bool) ast.FieldList {
	fldList := make([]*ast.FieldDefinition, 0)
	for _, fld := range defn.Fields {
		if hasIDDirective(fld) {
			// Excluding those fields which are external and are not @key and are not
			// used as an argument in `@provides` directive.
			if externalAndNonKeyField(fld, defn, providesTypeMap) {
				continue
			}
			newFld := *fld
			newFldType := *fld.Type
			newFld.Type = &newFldType
			newFld.Directives = nil
			newFld.Arguments = nil
			fldList = append(fldList, &newFld)
			break
		}
	}
	return fldList
}

func genArgumentsDefnString(args ast.ArgumentDefinitionList) string {
	if len(args) == 0 {
		return ""
	}

	argStrs := make([]string, len(args))
	for i, arg := range args {
		argStrs[i] = genArgumentDefnString(arg)
	}

	return fmt.Sprintf("(%s)", strings.Join(argStrs, ", "))
}

func genArgumentsString(args ast.ArgumentList) string {
	if len(args) == 0 {
		return ""
	}

	argStrs := make([]string, len(args))
	for i, arg := range args {
		argStrs[i] = genArgumentString(arg)
	}

	return fmt.Sprintf("(%s)", strings.Join(argStrs, ", "))
}

func genDirectivesString(direcs ast.DirectiveList) string {
	if len(direcs) == 0 {
		return ""
	}

	direcArgs := make([]string, len(direcs))
	idx := 0

	for _, dir := range direcs {
		if directiveValidators[dir.Name] == nil {
			continue
		}
		direcArgs[idx] = fmt.Sprintf("@%s%s", dir.Name, genArgumentsString(dir.Arguments))
		idx++
	}
	if idx == 0 {
		return ""
	}
	direcArgs = direcArgs[:idx]

	return " " + strings.Join(direcArgs, " ")
}

func genFieldsString(flds ast.FieldList) string {
	if flds == nil {
		return ""
	}

	var sch strings.Builder

	for _, fld := range flds {
		// Some extra types are generated by gqlparser for internal purpose.
		if !strings.HasPrefix(fld.Name, "__") {
			if d := generateDescription(fld.Description); d != "" {
				x.Check2(sch.WriteString(fmt.Sprintf("\t%s", d)))
			}
			x.Check2(sch.WriteString(genFieldString(fld)))
		}
	}

	return sch.String()
}

func genFieldString(fld *ast.FieldDefinition) string {
	return fmt.Sprintf(
		"\t%s%s: %s%s\n", fld.Name, genArgumentsDefnString(fld.Arguments),
		fld.Type.String(), genDirectivesString(fld.Directives))
}

func genArgumentDefnString(arg *ast.ArgumentDefinition) string {
	return fmt.Sprintf("%s: %s", arg.Name, arg.Type.String())
}

func genArgumentString(arg *ast.Argument) string {
	return fmt.Sprintf("%s: %s", arg.Name, arg.Value.String())
}

func generateInputString(typ *ast.Definition) string {
	return fmt.Sprintf("%sinput %s%s {\n%s}\n",
		generateDescription(typ.Description), typ.Name, genDirectivesString(typ.Directives),
		genFieldsString(typ.Fields))
}

func generateEnumString(typ *ast.Definition) string {
	var sch strings.Builder

	x.Check2(sch.WriteString(fmt.Sprintf("%senum %s {\n", generateDescription(typ.Description),
		typ.Name)))
	for _, val := range typ.EnumValues {
		if !strings.HasPrefix(val.Name, "__") {
			if d := generateDescription(val.Description); d != "" {
				x.Check2(sch.WriteString(fmt.Sprintf("\t%s", d)))
			}
			x.Check2(sch.WriteString(fmt.Sprintf("\t%s\n", val.Name)))
		}
	}
	x.Check2(sch.WriteString("}\n"))

	return sch.String()
}

func generateDescription(description string) string {
	if description == "" {
		return ""
	}

	return fmt.Sprintf("\"\"\"%s\"\"\"\n", description)
}

func generateInterfaceString(typ *ast.Definition) string {
	return fmt.Sprintf("%sinterface %s%s {\n%s}\n",
		generateDescription(typ.Description), typ.Name, genDirectivesString(typ.Directives),
		genFieldsString(typ.Fields))
}

func generateObjectString(typ *ast.Definition) string {
	if len(typ.Interfaces) > 0 {
		interfaces := strings.Join(typ.Interfaces, " & ")
		return fmt.Sprintf("%stype %s implements %s%s {\n%s}\n",
			generateDescription(typ.Description), typ.Name, interfaces,
			genDirectivesString(typ.Directives), genFieldsString(typ.Fields))
	}
	return fmt.Sprintf("%stype %s%s {\n%s}\n",
		generateDescription(typ.Description), typ.Name, genDirectivesString(typ.Directives),
		genFieldsString(typ.Fields))
}

func generateUnionString(typ *ast.Definition) string {
	return fmt.Sprintf("%sunion %s%s = %s\n",
		generateDescription(typ.Description), typ.Name, genDirectivesString(typ.Directives),
		strings.Join(typ.Types, " | "))
}

func hasStringifiableFields(typ *ast.Definition) bool {
	queriesToWrite := false
	for _, fld := range typ.Fields {
		if !strings.HasPrefix(fld.Name, "__") {
			queriesToWrite = true
			break
		}
	}
	return queriesToWrite
}

// Stringify the schema as a GraphQL SDL string.  It's assumed that the schema was
// built by completeSchema, and so contains an original set of definitions, the
// definitions from schemaExtras and generated types, queries and mutations.
//
// Any types in originalTypes are printed first, followed by the schemaExtras,
// and then all generated types, scalars, enums, directives, query and
// mutations all in alphabetical order.
// var "apolloServiceQuery" is used to distinguish Schema String from what should be
// returned as a result of apollo service query. In case of Apollo service query, Schema
// removes some of the directive definitions which are currently not supported at the gateway.
func Stringify(schema *ast.Schema, originalTypes []string, apolloServiceQuery bool) string {
	var sch, original, object, input, enum strings.Builder

	if schema.Types == nil {
		return ""
	}

	printed := make(map[string]bool)
	// Marked "_Service" type as printed as it will be printed in the
	// Extended Apollo Definitions
	printed["_Service"] = true
	// original defs can only be interface, type, union, enum or input.
	// print those in the same order as the original schema.
	for _, typName := range originalTypes {
		if isQueryOrMutation(typName) {
			// These would be printed later in schema.Query and schema.Mutation
			continue
		}
		typ := schema.Types[typName]
		switch typ.Kind {
		case ast.Interface:
			x.Check2(original.WriteString(generateInterfaceString(typ) + "\n"))
		case ast.Object:
			x.Check2(original.WriteString(generateObjectString(typ) + "\n"))
		case ast.Union:
			x.Check2(original.WriteString(generateUnionString(typ) + "\n"))
		case ast.Enum:
			x.Check2(original.WriteString(generateEnumString(typ) + "\n"))
		case ast.InputObject:
			x.Check2(original.WriteString(generateInputString(typ) + "\n"))
		}
		printed[typName] = true
	}

	// schemaExtras gets added to the result as a string, but we need to mark
	// off all it's contents as printed, so nothing in there gets printed with
	// the generated definitions.
	// In case of ApolloServiceQuery, schemaExtras is little different.
	// It excludes some of the directive definitions.
	schemaExtras := schemaInputs + directiveDefs + filterInputs
	if apolloServiceQuery {
		schemaExtras = schemaInputs + apolloSupportedDirectiveDefs + filterInputs
	}
	docExtras, gqlErr := parser.ParseSchema(&ast.Source{Input: schemaExtras})
	if gqlErr != nil {
		x.Panic(gqlErr)
	}
	for _, defn := range docExtras.Definitions {
		printed[defn.Name] = true
	}

	// schema.Types is all type names (types, inputs, enums, etc.).
	// The original schema defs have already been printed, and everything in
	// schemaExtras is marked as printed.  So build typeNames as anything
	// left to be printed.
	typeNames := make([]string, 0, len(schema.Types)-len(printed))
	for typName, typDef := range schema.Types {
		if isQueryOrMutation(typName) {
			// These would be printed later in schema.Query and schema.Mutation
			continue
		}
		if typDef.BuiltIn {
			// These are the types that are coming from ast.Prelude
			continue
		}
		if !printed[typName] {
			typeNames = append(typeNames, typName)
		}
	}
	sort.Strings(typeNames)

	// Now consider the types generated by completeSchema, which can only be
	// types, inputs and enums
	for _, typName := range typeNames {
		typ := schema.Types[typName]
		switch typ.Kind {
		case ast.Object:
			x.Check2(object.WriteString(generateObjectString(typ) + "\n"))
		case ast.InputObject:
			x.Check2(input.WriteString(generateInputString(typ) + "\n"))
		case ast.Enum:
			x.Check2(enum.WriteString(generateEnumString(typ) + "\n"))
		}
	}

	x.Check2(sch.WriteString(
		"#######################\n# Input Schema\n#######################\n\n"))
	x.Check2(sch.WriteString(original.String()))
	x.Check2(sch.WriteString(
		"#######################\n# Extended Definitions\n#######################\n"))
	x.Check2(sch.WriteString(schemaExtras))
	x.Check2(sch.WriteString("\n"))
	// Add Apollo Extras to the schema only when "_Entity" union is generated.
	if schema.Types["_Entity"] != nil {
		x.Check2(sch.WriteString(
			"#######################\n# Extended Apollo Definitions\n#######################\n"))
		x.Check2(sch.WriteString(generateUnionString(schema.Types["_Entity"])))
		x.Check2(sch.WriteString(apolloSchemaExtras))
		x.Check2(sch.WriteString("\n"))
	}
	if object.Len() > 0 {
		x.Check2(sch.WriteString(
			"#######################\n# Generated Types\n#######################\n\n"))
		x.Check2(sch.WriteString(object.String()))
	}
	if enum.Len() > 0 {
		x.Check2(sch.WriteString(
			"#######################\n# Generated Enums\n#######################\n\n"))
		x.Check2(sch.WriteString(enum.String()))
	}
	if input.Len() > 0 {
		x.Check2(sch.WriteString(
			"#######################\n# Generated Inputs\n#######################\n\n"))
		x.Check2(sch.WriteString(input.String()))
	}

	if hasStringifiableFields(schema.Query) {
		x.Check2(sch.WriteString(
			"#######################\n# Generated Query\n#######################\n\n"))
		x.Check2(sch.WriteString(generateObjectString(schema.Query) + "\n"))
	}

	if len(schema.Mutation.Fields) > 0 {
		x.Check2(sch.WriteString(
			"#######################\n# Generated Mutations\n#######################\n\n"))
		x.Check2(sch.WriteString(generateObjectString(schema.Mutation) + "\n"))
	}

	if schema.Subscription != nil && len(schema.Subscription.Fields) > 0 {
		x.Check2(sch.WriteString(
			"#######################\n# Generated Subscriptions\n#######################\n\n"))
		x.Check2(sch.WriteString(generateObjectString(schema.Subscription)))
	}

	return sch.String()
}

func isIDField(defn *ast.Definition, fld *ast.FieldDefinition) bool {
	return fld.Type.Name() == idTypeFor(defn)
}

func idTypeFor(defn *ast.Definition) string {
	return "ID"
}

func appendIfNotNull(errs []*gqlerror.Error, err *gqlerror.Error) gqlerror.List {
	if err != nil {
		errs = append(errs, err)
	}

	return errs
}

func isGraphqlSpecScalar(typ string) bool {
	_, ok := graphqlSpecScalars[typ]
	return ok
}

func CamelCase(x string) string {
	if x == "" {
		return ""
	}

	return strings.ToLower(x[:1]) + x[1:]
}
