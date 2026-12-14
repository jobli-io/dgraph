/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	exprlib "github.com/expr-lang/expr"
)

// CascadeDeleteCollector pre-queries and collects all nodes that must be deleted
// as part of a @cascadeDelete chain rooted at the given UIDs. It runs before the
// main Dgraph delete mutation and appends additional {uid: ...} entries to the
// caller-provided deletes slice so everything is removed in one transaction.
//
// authVariables comes from the request JWT and is used to enforce authMode on
// each cascaded child type.
func CascadeDeleteCollector(
	ctx context.Context,
	executor DgraphExecutor,
	auth schema.AuthCtx,
	mutatedType schema.Type,
	rootUIDs []string,
	deletes []interface{},
) ([]interface{}, error) {
	if len(rootUIDs) == 0 {
		return deletes, nil
	}

	// visited tracks UIDs already scheduled for deletion to prevent duplicates / cycles.
	visited := make(map[string]bool, len(rootUIDs))
	for _, uid := range rootUIDs {
		visited[uid] = true
	}

	// taken holds the records the cascade removes, by the type of the edge that reached
	// them. A record is tied to more than what it was reached from (a score to its
	// assessment as well as its criterion), so what points at each is untied once the
	// whole set is known (removeReferencesInto).
	taken := map[string][]string{}
	takenTypes := map[string]schema.Type{}
	// ownedTaken counts the owned records, of types with a Trash, the delete takes.
	ownedTaken := 0

	// held says whether the records being walked were reached from the root over owned
	// edges only. While that holds, a live owned record stops the delete. Once the walk
	// has crossed a plain @cascadeDelete edge, a container (a workspace, a group) is
	// being removed with all it holds, and what its records own goes with them, live or
	// not.
	var collect func(typ schema.Type, uids []string, remainingDepth int, held bool) error
	collect = func(typ schema.Type, uids []string, remainingDepth int, held bool) error {
		if len(uids) == 0 || remainingDepth == 0 {
			return nil
		}

		fields := typ.CascadeDeleteFields()
		if len(fields) == 0 {
			return nil
		}

		// Build a DQL query to fetch linked UIDs for each @cascadeDelete field.
		// Use DgraphPredicate() (not DgraphAlias()) because the predicate stored in
		// Dgraph for interface-inherited fields uses the interface name as prefix
		// (e.g. "Recordable.hasCreateRecord"), while DgraphAlias() naively uses
		// the concrete type name ("Note.hasCreateRecord") which yields no results.
		fieldSelects := make([]string, 0, len(fields))
		for _, f := range fields {
			selection := "uid"
			if cfg := f.CascadeDeleteConfig(); cfg != nil && cfg.Soft {
				if child := f.Type().SoftDelete(); child != nil {
					selection = fmt.Sprintf("uid %s: %s", softFlagAlias, child.FlagPred)
				}
			}
			fieldSelects = append(fieldSelects, fmt.Sprintf("%s { %s }", f.DgraphPredicate(), selection))
		}
		query := fmt.Sprintf("{ q(func: uid(%s)) { uid %s } }",
			strings.Join(uids, ", "),
			strings.Join(fieldSelects, " "))

		resp, err := executor.Execute(ctx, &dgoapi.Request{Query: query, ReadOnly: true}, nil)
		if err != nil {
			return fmt.Errorf("cascadeDelete pre-query failed: %w", err)
		}

		var raw struct {
			Q []map[string]interface{} `json:"q"`
		}
		if err := json.Unmarshal(resp.GetJson(), &raw); err != nil {
			return fmt.Errorf("cascadeDelete pre-query unmarshal: %w", err)
		}

		for _, f := range fields {
			cfg := f.CascadeDeleteConfig()
			if cfg == nil {
				continue
			}

			// Per-field depth: the min of the field's own depth limit and the remaining budget.
			nextDepth := remainingDepth
			if cfg.Depth > 0 && (nextDepth < 0 || cfg.Depth < nextDepth) {
				nextDepth = cfg.Depth
			}
			if nextDepth > 0 {
				nextDepth--
			}

			// Collect candidate UIDs from the query result for this field. A record held
			// by two of the parents is a candidate once.
			var candidateUIDs []string
			seen := map[string]bool{}
			// liveItems: the candidates of an item edge that are not in the Trash
			liveItems := map[string]bool{}
			dgPred := f.DgraphPredicate() // e.g. "NoteOwner.hasNote" or "Group.hasCandidate"

			// The orphan-check scope must be the type that DECLARES the predicate
			// (the interface or concrete type whose name prefixes the DQL predicate),
			// NOT the concrete type currently being iterated.  Using typ.Name() here
			// would give "Candidate" for an interface-inherited "NoteOwner.hasNote"
			// predicate, causing type(Candidate) to miss Company and other NoteOwner
			// implementors.  Extracting from dgPred gives the correct "NoteOwner".
			orphanCheckType := strings.SplitN(dgPred, ".", 2)[0]

			for _, parentNode := range raw.Q {
				// The DQL response for a singular edge (e.g. hasCreateRecord: CreateRecord)
				// is a plain map[string]interface{}, NOT []interface{}.
				// Normalise both cases so the loop below handles them uniformly.
				var arr []interface{}
				switch v := parentNode[dgPred].(type) {
				case []interface{}:
					arr = v
				case map[string]interface{}:
					arr = []interface{}{v}
				}
				for _, item := range arr {
					child, ok := item.(map[string]interface{})
					if !ok {
						continue
					}
					uid, _ := child["uid"].(string)
					if uid == "" || visited[uid] || seen[uid] {
						continue
					}

					// An owned record goes for good only once it is flagged: a delete
					// of its owner does not take a live record with it. An item is asked
					// once it is known which items go at all (below): a live one that
					// another record holds stays, and is no reason to refuse.
					if held && cfg.Soft && f.Type().SoftDelete() != nil && cfg.OnlyIfOrphan {
						if isFlagged, _ := child[softFlagAlias].(bool); !isFlagged {
							liveItems[uid] = true
						}
					} else if held && cfg.Soft && f.Type().SoftDelete() != nil {
						if isFlagged, _ := child[softFlagAlias].(bool); !isFlagged {
							// neither record is named: they are owned by what the caller named,
							// and the caller may not be one who reads them
							return fmt.Errorf(
								"%s cannot be deleted for good while a %s it owns, or that something it owns owns, is not deleted",
								mutatedType.Name(), f.Type().Name())
						}
					}

					// Apply CEL filter if configured.
					if cfg.Filter != "" {
						env := schema.NewExprEvaluationContext(f.Type().Name(), child, nil, nil, auth, "delete")
						prog, err := exprlib.Compile(cfg.Filter, exprlib.Env(env.As()))
						if err == nil {
							result, err := exprlib.Run(prog, env.As())
							if err == nil {
								if b, ok := result.(bool); ok && !b {
									continue // filter returned false — skip this child
								}
							}
						}
					}

					seen[uid] = true
					candidateUIDs = append(candidateUIDs, uid)
				}
			}

			// Apply the orphan check if configured: asked once for all the candidates of
			// the field, not once a candidate.
			if cfg.OnlyIfOrphan && len(candidateUIDs) > 0 {
				candidateUIDs, err = orphansAmong(ctx, executor, f, orphanCheckType, candidateUIDs, uids, visited,
					cfg.OnlyIfOrphanScope)
				if err != nil {
					return err
				}
			}

			// An item that nothing else holds, and is not in the Trash, under a record that
			// is being deleted for good from it: it was tied to the record after the record
			// went to the Trash. It is not taken with it.
			for _, uid := range candidateUIDs {
				if liveItems[uid] {
					return fmt.Errorf(
						"%s cannot be deleted for good while a %s only it holds is not deleted",
						mutatedType.Name(), f.Type().Name())
				}
			}

			if len(candidateUIDs) == 0 {
				continue
			}

			// Apply auth mode to determine which UIDs are actually deletable.
			authorizedUIDs, err := applyAuthMode(ctx, executor, auth, f.Type(), candidateUIDs, cfg.AuthMode,
				deleteAuthSelector, "delete")
			if err != nil {
				return fmt.Errorf("authMode %q check failed for %s: %w", cfg.AuthMode, f.Type().Name(), err)
			}

			// The records a record owns go with it in the one transaction, so they are held
			// to the deployment's limit on what one mutation takes, counted together.
			// Past it the delete is refused before anything is written: what is in the
			// Trash under one record that large is removed through its unit, in slices.
			// Parts are not counted: they are a record's own, and go with it whatever
			// their number.
			if held && cfg.Soft && f.Type().SoftDelete() != nil {
				ownedTaken += len(authorizedUIDs)
				if limit := recordLimit(ctx); limit > 0 && ownedTaken > limit {
					return fmt.Errorf("%s cannot be deleted for good in one call: it owns more than %d records "+
						"in the Trash. Delete what its deletion holds in slices (`%s`), and it goes with them",
						mutatedType.Name(), limit, schema.SoftSliceArg)
				}
			}
			for _, uid := range authorizedUIDs {
				visited[uid] = true
				deletes = append(deletes, map[string]interface{}{"uid": uid})
			}
			if len(authorizedUIDs) > 0 {
				taken[f.Type().Name()] = append(taken[f.Type().Name()], authorizedUIDs...)
				takenTypes[f.Type().Name()] = f.Type()
			}

			// Recurse into the child type.
			if len(authorizedUIDs) > 0 {
				if err := collect(f.Type(), authorizedUIDs, nextDepth, held && cfg.Soft); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := collect(mutatedType, rootUIDs, -1, true); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(taken))
	for name := range taken {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		untie, err := removeReferencesInto(ctx, executor, takenTypes[name], taken[name], visited)
		if err != nil {
			return nil, err
		}
		deletes = append(deletes, untie...)
	}

	return deletes, nil
}

// startTsExecutor runs every read it is given inside the transaction that started at ts.
type startTsExecutor struct {
	DgraphExecutor
	ts uint64
}

// atStartTs returns an executor whose reads are made at ts, as part of the transaction
// that started there, whatever the request says: a read marked read-only would be given
// a time of its own.
func atStartTs(executor DgraphExecutor, ts uint64) DgraphExecutor {
	return &startTsExecutor{DgraphExecutor: executor, ts: ts}
}

func (e *startTsExecutor) Execute(ctx context.Context, req *dgoapi.Request, field schema.Field) (
	*dgoapi.Response, error) {
	if req != nil && len(req.Mutations) == 0 && req.StartTs == 0 {
		req = &dgoapi.Request{Query: req.Query, Vars: req.Vars, RespFormat: req.RespFormat, StartTs: e.ts}
	}
	return e.DgraphExecutor.Execute(ctx, req, field)
}

// softFlagAlias is the name an owned record's flag is read under in the pre-query.
const softFlagAlias = "softDeleteFlag"

// referenceBatch is how many records one query is asked for the references into.
const referenceBatch = 1000

// removeReferencesInto returns the deletes that untie records reached over an edge to
// typ, removed by a cascade, from what points at them: for each field of typ with an inverse, the inverse
// edge on the record at the other end. It is what removeNodeReference does for the
// records a delete names, done for records found by UID. A record at the other end that
// is itself being removed (removed) is left alone.
func removeReferencesInto(
	ctx context.Context,
	executor DgraphExecutor,
	typ schema.Type,
	uids []string,
	removed map[string]bool,
) ([]interface{}, error) {
	type reference struct {
		alias, inversePred string
		list               bool
	}
	var refs []reference
	var selects []string
	// An edge to an interface reaches records of the types that implement it, each with
	// fields of its own: the fields of all of them are asked for, each predicate once. A
	// record has no value for a predicate of another type.
	asked := map[string]bool{}
	for _, t := range append([]schema.Type{typ}, typ.ImplementingTypes()...) {
		for _, fld := range t.Fields() {
			inv := fld.Inverse()
			if inv == nil {
				if inv = fld.ForwardEdge(); inv == nil {
					continue
				}
			}
			pred := inv.Type().DgraphPredicate(fld.Name())
			inversePred := fld.Type().DgraphPredicate(inv.Name())
			if pred == "" || inversePred == "" || asked[pred+">"+inversePred] {
				continue
			}
			asked[pred+">"+inversePred] = true
			ref := reference{
				alias:       fmt.Sprintf("r%d", len(refs)),
				inversePred: inversePred,
				list:        inv.Type().ListType() != nil,
			}
			refs = append(refs, ref)
			selects = append(selects, fmt.Sprintf("%s: %s { uid }", ref.alias, pred))
		}
	}
	if len(refs) == 0 || len(uids) == 0 {
		return nil, nil
	}

	var deletes []interface{}
	for start := 0; start < len(uids); start += referenceBatch {
		end := start + referenceBatch
		if end > len(uids) {
			end = len(uids)
		}
		query := fmt.Sprintf("{ q(func: uid(%s)) { uid %s } }",
			strings.Join(uids[start:end], ", "), strings.Join(selects, " "))
		resp, err := executor.Execute(ctx, &dgoapi.Request{Query: query, ReadOnly: true}, nil)
		if err != nil {
			return nil, fmt.Errorf("cascadeDelete reference query failed: %w", err)
		}
		var raw struct {
			Q []map[string]interface{} `json:"q"`
		}
		if err := json.Unmarshal(resp.GetJson(), &raw); err != nil {
			return nil, fmt.Errorf("cascadeDelete reference query unmarshal: %w", err)
		}
		for _, node := range raw.Q {
			uid, _ := node["uid"].(string)
			if uid == "" {
				continue
			}
			for _, ref := range refs {
				var others []interface{}
				switch v := node[ref.alias].(type) {
				case []interface{}:
					others = v
				case map[string]interface{}:
					others = []interface{}{v}
				}
				for _, o := range others {
					other, _ := o.(map[string]interface{})
					otherUID, _ := other["uid"].(string)
					if otherUID == "" || removed[otherUID] {
						continue
					}
					var held interface{} = map[string]interface{}{"uid": uid}
					if ref.list {
						held = []interface{}{held}
					}
					deletes = append(deletes, map[string]interface{}{"uid": otherUID, ref.inversePred: held})
				}
			}
		}
	}
	return deletes, nil
}

// deleteRuleCanRefuse reports whether typ has a delete rule that could refuse a record
// to this caller. A token that cannot be read counts as one that can be refused.
func deleteRuleCanRefuse(ctx context.Context, mutation schema.Mutation, typ schema.Type) bool {
	rule := deleteAuthSelector(typ)
	if rule == nil {
		return false
	}
	claims, err := mutation.GetAuthMeta().ExtractCustomClaims(ctx)
	if err != nil {
		return true
	}
	return ruleCanRefuse(rule, claims.AuthVariables)
}

// ruleCanRefuse reports whether rule could refuse a record to a caller with claims:
// true of any rule the claims alone do not settle as passed.
func ruleCanRefuse(rule *schema.RuleNode, claims map[string]interface{}) bool {
	return rule != nil && rule.EvaluateStatic(claims) != schema.Positive
}

// applyAuthMode filters candidateUIDs according to the configured authMode:
//   - "skip"    → return all UIDs unchanged (no auth check)
//   - "enforce" → check auth; return error if any UID fails
//   - "filter"  → return only UIDs the caller is authorized to delete
//
// selector picks the rule the records are held to: the type's delete rule for a cascade
// of a delete, its update rule for the records flagged with a soft-deleted owner. verb
// names that operation in a refusal.
func applyAuthMode(
	ctx context.Context,
	executor DgraphExecutor,
	auth schema.AuthCtx,
	typ schema.Type,
	candidateUIDs []string,
	authMode string,
	selector func(schema.Type) *schema.RuleNode,
	verb string,
) ([]string, error) {
	if authMode == "skip" || authMode == "" {
		return candidateUIDs, nil
	}

	authRw := &authRewriter{
		authVariables: auth.AuthVariables,
		varGen:        NewVariableGenerator(),
		selector:      selector,
		parentVarName: typ.Name() + "Root",
		hasAuthRules:  true,
		forceForward:  true,
		// What the caller holds in the partition, as a mutation of typ by the caller is
		// given it (mutation_rewriter.go). Without it the rule is read as for a caller who
		// holds nothing, and a record the caller may write itself is refused here.
		grants: mutationGrants(ctx, auth.AuthVariables, typ, selector, true),
	}

	// Static RBAC evaluation — no Dgraph query needed.
	rn := authRw.selector(typ)
	if rn == nil {
		// No @auth(delete:...) on this type — all UIDs pass.
		return candidateUIDs, nil
	}
	rbac := rn.EvaluateStatic(auth.AuthVariables)
	if rbac == schema.Positive {
		return candidateUIDs, nil
	}
	if rbac == schema.Negative {
		if authMode == "enforce" {
			return nil, fmt.Errorf("not authorized to %s %s nodes", verb, typ.Name())
		}
		return nil, nil // "filter" mode: skip all
	}

	// Dynamic auth — query Dgraph.
	authorizedUIDs, err := queryAuthorizedUIDs(ctx, executor, authRw, typ, candidateUIDs)
	if err != nil {
		return nil, err
	}

	if authMode == "enforce" && len(authorizedUIDs) < len(candidateUIDs) {
		return nil, fmt.Errorf(
			"not authorized to %s all %s nodes: %d of %d passed auth rules",
			verb, typ.Name(), len(authorizedUIDs), len(candidateUIDs))
	}

	return authorizedUIDs, nil
}

// queryAuthorizedUIDs runs a Dgraph auth query to find which of the given UIDs
// the current identity is authorized to delete, using the type's @auth(delete:...)
// rules via the delete auth selector.
func queryAuthorizedUIDs(
	ctx context.Context,
	executor DgraphExecutor,
	authRw *authRewriter,
	typ schema.Type,
	candidateUIDs []string,
) ([]string, error) {
	varName := authRw.varGen.Next(typ, "", "", false)
	authRw.varName = varName

	authQueries, authFilter := authRw.rewriteAuthQueries(typ)
	if len(authQueries) == 0 && authFilter == nil {
		return candidateUIDs, nil
	}

	// Parse UIDs to uint64 for the DQL query builder.
	uidNums := make([]uint64, 0, len(candidateUIDs))
	for _, u := range candidateUIDs {
		parsed, err := strconv.ParseUint(strings.TrimPrefix(u, "0x"), 16, 64)
		if err != nil {
			// Try decimal.
			parsed, err = strconv.ParseUint(u, 10, 64)
			if err != nil {
				continue
			}
		}
		uidNums = append(uidNums, parsed)
	}

	if len(uidNums) == 0 {
		return nil, nil
	}

	// Build the auth-filtered query:
	// TypeName(func: uid(candidates)) @filter(uid(AuthVar1) AND uid(AuthVar2)) { uid }
	// AuthVar1 as var(func: uid(candidates)) @cascade { ...auth query 1... }
	mainQry := &dql.GraphQuery{
		Attr: typ.Name(),
		Func: &dql.Function{
			Name: "uid",
			UID:  uidNums,
		},
		Filter:   authFilter,
		Children: []*dql.GraphQuery{{Attr: "uid"}},
	}
	varQry := &dql.GraphQuery{
		Var:  varName,
		Attr: "var",
		Func: &dql.Function{Name: "uid", UID: uidNums},
	}

	allQrys := append([]*dql.GraphQuery{mainQry, varQry}, authQueries...)
	queryStr := dgraph.AsString(allQrys)

	resp, err := executor.Execute(ctx, &dgoapi.Request{Query: queryStr, ReadOnly: true}, nil)
	if err != nil {
		return nil, fmt.Errorf("auth query for cascade delete failed: %w", err)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(resp.GetJson(), &result); err != nil {
		return nil, err
	}

	// Collect the UIDs returned by the auth-filtered query.
	var authorized []string
	arr, _ := result[typ.Name()].([]interface{})
	for _, item := range arr {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if uid, ok := m["uid"].(string); ok && uid != "" {
			authorized = append(authorized, uid)
		}
	}
	return authorized, nil
}

// BuildCascadePreQuery takes the upsert query blocks produced by deleteRewriter and
// returns an augmented slice that can be executed read-only to resolve the concrete
// root UIDs before the delete runs.
//
// The delete rewriter assigns variables at two levels:
//
//	x as deleteNote(func: type(Note)) @filter(...) {    ← root var "x"
//	    uid
//	    ClientData_6 as ClientDataOwner.hasClientData   ← child var
//	    Tag_7        as Tagable.hasTag                  ← child var
//	}
//
// Running this standalone fails with "variable x defined but not used" because
// uid(x) only appears in the mutation JSON. We fix this by adding a SINGLE
// "cascadeRoots" consumer block that references ALL defined variables in its uid()
// function argument list, while a @filter(type(rootTypeName)) ensures only the
// root-type UIDs are returned. Child vars (ClientData_6, Tag_7, …) hold non-Note
// UIDs so the type filter weeds them out automatically.
//
//	cascadeRoots(func: uid(x, NoteRoot, ClientData_6, …)) @filter(type(Note)) { uid }
//
// The type filter alone does not tell the root from a child var of the root's own type:
// the delete names a step's next and previous steps (to untie them) in child vars of type
// AutomationStep, and those steps were taken as roots of the cascade, losing their
// actions while they stayed. So the block also keeps only what is in rootVar:
//
//	cascadeRoots(func: uid(x, …)) @filter(type(Note) AND uid(x)) { uid }
//
// rootVar is the DQL variable name for the delete block (MutationQueryVar = "x").
// rootTypeName is the GraphQL type being deleted (e.g. "Note").
func BuildCascadePreQuery(queryBlocks []*dql.GraphQuery, rootVar, rootTypeName string) []*dql.GraphQuery {
	// Collect ALL variable names defined anywhere in the query tree.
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
	// Collect variable names defined in the ROOT block and its children only.
	// Additional blocks in queryBlocks (e.g. auth var blocks like Root_Auth4) must NOT
	// be included — their vars are scoped to the auth filter and would pollute the
	// cascadeRoots uid() argument with non-root-type UIDs.
	if len(queryBlocks) > 0 {
		collectVars([]*dql.GraphQuery{queryBlocks[0]})
	}

	if len(allVars) == 0 {
		return queryBlocks
	}

	// Build ONE consumer block that references all vars in uid(…) and filters
	// to the root type so only root UIDs are returned.
	consumerFunc := &dql.Function{Name: "uid"}
	for _, varName := range allVars {
		consumerFunc.Args = append(consumerFunc.Args, dql.Arg{Value: varName, IsDQLVar: true})
		consumerFunc.NeedsVar = append(consumerFunc.NeedsVar, dql.VarContext{Name: varName, Typ: dql.UidVar})
	}
	filter := &dql.FilterTree{
		Func: &dql.Function{
			Name: "type",
			Args: []dql.Arg{{Value: rootTypeName}},
		},
	}
	for _, v := range allVars {
		if v == rootVar {
			filter = &dql.FilterTree{Op: "and", Child: []*dql.FilterTree{filter, {
				Func: &dql.Function{Name: "uid", Args: []dql.Arg{{Value: rootVar, IsDQLVar: true}},
					NeedsVar: []dql.VarContext{{Name: rootVar, Typ: dql.UidVar}}},
			}}}
			break
		}
	}
	cascadeBlock := &dql.GraphQuery{
		Attr:     "cascadeRoots",
		Func:     consumerFunc,
		Filter:   filter,
		Children: []*dql.GraphQuery{{Attr: "uid"}},
	}

	return append(queryBlocks, cascadeBlock)
}

// orphanBatch is how many records one query is asked about.
const orphanBatch = 1000

// orphansAmong returns, in their order, the children that nothing which stays still holds
// through f: every record that holds one is itself being removed.
//
// Where f has an inverse the answer is read from the children: one query a batch gives
// each child's holders, and a child is an orphan when all of them are in removed. That
// is every record the delete has taken so far, so a record held by two of the records
// being deleted goes with them, and is not left held by neither.
//
// Where f has no inverse the holders can only be found from their side: one query a
// batch walks the records of declaringType (scope "type", the default) or every record
// that has the predicate (scope "all"), leaves out the parents being walked, and keeps
// the children any other still holds.
func orphansAmong(
	ctx context.Context,
	executor DgraphExecutor,
	f schema.FieldDefinition,
	declaringType string,
	children, parents []string,
	removed map[string]bool,
	scope string,
) ([]string, error) {
	pred := f.DgraphPredicate()
	inversePred := ""
	if inv := f.Inverse(); inv != nil {
		inversePred = f.Type().DgraphPredicate(inv.Name())
	}

	held := map[string]bool{}
	for start := 0; start < len(children); start += orphanBatch {
		end := start + orphanBatch
		if end > len(children) {
			end = len(children)
		}
		batch := strings.Join(children[start:end], ", ")

		var query string
		switch {
		case inversePred != "":
			query = fmt.Sprintf("{ q(func: uid(%s)) { uid holder: %s { uid } } }", batch, inversePred)
		case scope == "all":
			query = fmt.Sprintf(
				"{ var(func: has(%s)) @filter(NOT uid(%s)) { held as %s @filter(uid(%s)) } q(func: uid(held)) { uid } }",
				pred, strings.Join(parents, ", "), pred, batch)
		default:
			query = fmt.Sprintf(
				"{ var(func: type(%s)) @filter(NOT uid(%s)) { held as %s @filter(uid(%s)) } q(func: uid(held)) { uid } }",
				declaringType, strings.Join(parents, ", "), pred, batch)
		}

		resp, err := executor.Execute(ctx, &dgoapi.Request{Query: query, ReadOnly: true}, nil)
		if err != nil {
			return nil, fmt.Errorf("orphan check query failed: %w", err)
		}
		var raw struct {
			Q []map[string]interface{} `json:"q"`
		}
		if err := json.Unmarshal(resp.GetJson(), &raw); err != nil {
			return nil, fmt.Errorf("orphan check query unmarshal: %w", err)
		}

		for _, node := range raw.Q {
			uid, _ := node["uid"].(string)
			if uid == "" {
				continue
			}
			if inversePred == "" {
				held[uid] = true
				continue
			}
			var holders []interface{}
			switch v := node["holder"].(type) {
			case []interface{}:
				holders = v
			case map[string]interface{}:
				holders = []interface{}{v}
			}
			for _, h := range holders {
				holder, _ := h.(map[string]interface{})
				if holderUID, _ := holder["uid"].(string); holderUID != "" && !removed[holderUID] {
					held[uid] = true
					break
				}
			}
		}
	}

	orphans := make([]string, 0, len(children))
	for _, uid := range children {
		if !held[uid] {
			orphans = append(orphans, uid)
		}
	}
	return orphans, nil
}
