package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

type builtinExecutorHandler func(ctx context.Context, args map[string]any, target int) ([]memorynodes.MemoryNode, error)

type (
	// valueKind identifies the type of a scalar value.
	valueKind int

	// compiledExpression represents a SQL expression and its associated arguments.
	compiledExpression struct {
		sql  string
		args []any
	}

	// normalizedCollection represents a collection of scalar values of the same type.
	normalizedCollection struct {
		kind    valueKind
		strings []string
		numbers []float64
		bools   []bool
	}
)

const (
	// valueKindString represents a string value.
	valueKindString valueKind = iota
	// valueKindNumber represents a number value.
	valueKindNumber
	// valueKindBool represents a boolean value.
	valueKindBool
)

func mutationActor(ctx context.Context) (string, error) {
	actor := strings.TrimSpace(auth.ActorFromContext(ctx))
	if actor == "" {
		return "", fmt.Errorf("no actor found in context")
	}
	return actor, nil
}

// bunStore adapts the engine's database handle to the memory-nodes Store
// interface.
//
// The field is bun.IDB rather than *bun.DB so the SAME store can be
// bound to a TRANSACTION (epic memql#4378). A write to an ORIGIN concept
// has to append its outbox entries atomically with the row itself --
// otherwise a process that dies between the two statements leaves either
// a committed change nothing will ever propagate, or a queued delivery of
// something that rolled back. bun.Tx and *bun.DB both satisfy bun.IDB and
// the two methods below use only that surface, so the transactional path
// reuses this adapter instead of growing a second one that could drift
// from it. See component/memql/outbox_append.go.
type bunStore struct {
	db       bun.IDB
	onInsert func(concept string, appended bool)
}

// newBunStore wraps the engine's database handle.
//
// It exists because of a TYPED NIL. The field above is an interface, and
// assigning a nil *bun.DB to an interface produces a value that is NOT
// nil -- so `s.db == nil` stops catching an unconfigured engine the
// moment the field stops being a concrete pointer, and the guards below
// fall through into a nil-pointer panic inside bun instead of returning
// "database not configured".
//
// That is not hypothetical: it is what happened when the field widened
// to bun.IDB for the transactional outbox append, and
// TestRePromoteConcept_UnRetiresAndWritesResume caught it. Storing
// nothing rather than a typed nil restores the guard, and every
// construction goes through here so no call site can reintroduce it.
func newBunStore(db *bun.DB) *bunStore {
	if db == nil {
		return &bunStore{}
	}
	return &bunStore{db: db}
}

func (s *bunStore) InsertMemoryNode(ctx context.Context, node *memorynodes.MemoryNode) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("memory engine database not configured")
	}
	if node == nil {
		return fmt.Errorf("memory node is nil")
	}

	if strings.TrimSpace(node.ID) == "" {
		return fmt.Errorf("memory node id is required")
	}
	if strings.TrimSpace(node.Concept) == "" {
		return fmt.Errorf("memory node concept is required")
	}

	if accountAuthorityConcept(node.Concept) {
		return s.insertAuthorityNode(ctx, node)
	}
	return s.insertMemoryNodeRow(ctx, node)
}

func (s *bunStore) insertMemoryNodeRow(ctx context.Context, node *memorynodes.MemoryNode) error {
	// ON CONFLICT DO NOTHING on the (id, "createdAt") PK.
	// Two simultaneous mutations with the same deterministic id can
	// land at the same microsecond -- React StrictMode in dev fires
	// effects twice, and concurrent autoJoin / dailySpace ensure
	// flows can race. Both inserts compute the same id (MemQL
	// mutation ids are content-addressed) and the engine stamps the
	// same `time.Now()` if the second call arrives within the same
	// microsecond bucket. Without ON CONFLICT, the second insert
	// fails with SQLSTATE 23505 ("duplicate key value violates
	// unique constraint") and the user sees a mutation error in the
	// UI even though the row is already there. Append-only
	// semantics are preserved: distinct versions still get distinct
	// createdAt timestamps in the common case; only the
	// pathological "same row, same microsecond" case dedups, which
	// is the right behavior anyway.
	res, err := s.db.NewInsert().
		Model(node).
		On("CONFLICT (id, \"createdAt\") DO NOTHING").
		Exec(ctx)
	if err == nil && s.onInsert != nil {
		n, countErr := res.RowsAffected()
		if countErr != nil {
			return countErr
		}
		s.onInsert(node.Concept, n > 0)
	}
	return err
}

// staged-data: MUST-NOT-GATE -- this store backs loadPriorPayload, and gating
// it turns a PARTIAL UPDATE into a silent CREATE (epic memql#3974, task
// memql#3984).
//
// loadPriorPayload reads the latest stored version of (concept, id) through
// this call and reports exists=false when nothing comes back. On that answer
// the mutation path takes the create branch, so every field the caller did not
// restate is dropped -- from a write the user believes is a partial update, on
// a row that is still sitting in the table. Withholding a row from a
// READ-MERGE does not hide it; it overwrites it with less.
//
// Note the direction: the rows this returns never leave the process here. They
// are an input to a merge, not an answer to a reader.
func (s *bunStore) QueryMemoryNodes(ctx context.Context, params memorynodes.QueryParams) ([]memorynodes.MemoryNode, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("memory engine database not configured")
	}

	var nodes []memorynodes.MemoryNode
	query := s.db.NewSelect().Model(&nodes).ModelTableExpr(memorynodes.ObservedRowsSQL + " AS mn")

	if len(params.IDs) > 1 {
		query = query.Where("id IN (?)", bun.In(params.IDs))
	}

	if concept := strings.TrimSpace(params.Concept); concept != "" {
		query = query.Where("concept = ?", concept)
	}

	if createdBy := strings.TrimSpace(params.CreatedBy); createdBy != "" {
		query = query.Where(`"createdBy" = ?`, createdBy)
	}

	ascending := params.Order == memorynodes.QueryOrderCreatedAtAsc
	switch {
	case len(params.IDs) == 1:
		query = versionsOfOneID(query, params.IDs[0], ascending)
	case ascending:
		query = query.OrderExpr(`"createdAt" ASC`)
	default:
		query = query.OrderExpr(`"createdAt" DESC`)
	}

	if params.Limit > 0 {
		query = query.Limit(int64(params.Limit))
	}

	if err := query.Scan(ctx); err != nil {
		return nil, err
	}

	if err := memorynodes.HydrateSchemas(ctx, s.db, nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

// versionsOfOneID narrows q, a select over memorynodes.ObservedRowsSQL, to the
// versions of one id, newest first (oldest first when ascending), for a read
// that takes the first of them.
//
// The id leads the sort. With "createdAt" alone in the ORDER BY of a LIMIT,
// TimescaleDB's ordered append walks the chunks in time order and costs the
// walk by its first chunk, so the planner may give an older chunk a scan of
// its createdAt index that filters on the id: the cheapest scan to start, and
// a read of the whole chunk when the id has no version there, as for a row
// about to be created. On an installation that read ran past the statement
// timeout and no pipeline run could be created. Sorting by the id first rules
// ordered append out, since it needs the time column first, so every chunk is
// read through an index the id leads and only the id's own versions are read.
// The id is matched with = ANY because an equality makes it a constant, which
// PostgreSQL drops from the sort. For one id the order is the same.
func versionsOfOneID(q *bun.SelectQuery, id string, ascending bool) *bun.SelectQuery {
	q = q.Where("id = ANY(?::text[])", pq.Array([]string{id}))
	if ascending {
		return q.OrderExpr(`id ASC, "createdAt" ASC`)
	}
	return q.OrderExpr(`id DESC, "createdAt" DESC`)
}

func (e *MemQLEngine) evaluateExpression(ctx context.Context, expr ExpressionNode, timestamp *time.Time, limit int, sorter *compiledSort) ([]memorynodes.MemoryNode, error) {
	if expr == nil {
		return nil, nil
	}

	// First page bounds via SQL LIMIT directly (no in-memory offset
	// slice): fetchTarget pushes `limit` down as the query LIMIT.
	// Continuation is the keyset cursor (5.12), not an offset skip.
	target := e.fetchTarget(limit)
	if sorter != nil && sorter.needsFullScan() {
		target = e.config.MaxWindow
	}

	set, err := e.evaluateExpressionSet(ctx, expr, timestamp, target, sorter)
	if err != nil {
		return nil, err
	}

	nodes, err := mapToSortedSlice(set, sorter)
	if err != nil {
		return nil, err
	}

	effectiveLimit := limit
	if effectiveLimit <= 0 || effectiveLimit > e.config.MaxResults {
		effectiveLimit = e.config.MaxResults
	}

	if effectiveLimit > 0 && len(nodes) > effectiveLimit {
		nodes = nodes[:effectiveLimit]
	}

	return nodes, nil
}

func (e *MemQLEngine) evaluateExpressionSet(ctx context.Context, expr ExpressionNode, timestamp *time.Time, target int, sorter *compiledSort) (map[string]memorynodes.MemoryNode, error) {
	// Row-authz SHADOW MODE (memql#2921). Off unless
	// MEMQL_ROWAUTHZ_SHADOW is set; it records what a declared tier
	// WOULD do to this read and injects nothing.
	//
	// Placed here, and specifically BEFORE resolveActorReferences, for
	// two reasons:
	//
	//   - This function is the single seam every filter-bearing read
	//     passes through -- named queries, inline DSL, the tool loop
	//     and automations all reach it -- so one hook covers the read
	//     paths #2921 enumerates instead of one per caller.
	//   - resolveActorReferences substitutes `actor.userId` with the
	//     caller's concrete id. Measuring the resolved form would see
	//     `ownerUserId=="u_123"` where the author wrote
	//     `ownerUserId==actor.userId`, and report would-narrow for
	//     every construct that already carries the term -- inverting
	//     the measurement this phase exists to produce.
	if ShadowEnabled() {
		recordShadow("", extractConceptFromExpression(expr), ShadowPathFilter, expr)
	}

	// Resolve any caller.X references using the AccessContext on ctx
	// before we start compiling SQL. This substitutes *ActorReference
	// comparison values with concrete values (or the owner-wildcard
	// sentinel for owners); subsequent compile stages never see the
	// reference type.
	resolved, err := resolveActorReferences(ctx, expr)
	if err != nil {
		return nil, err
	}
	// Resolve any inlined canonicalId(...) comparison RHS values to their
	// canonical-id string before compile/eval. A typed *ast.CanonicalIdExpr
	// left in a comparison RHS otherwise reaches the literal evaluator,
	// which has no case for it and fails the query with "unsupported
	// literal type *ast.CanonicalIdExpr" (#1109).
	resolved = e.resolveCanonicalIdComparisons(ctx, resolved)
	// Extract concept context from the entire expression tree once at the top level.
	// This allows short IDs to be resolved when concept is specified anywhere in the query.
	conceptContext := extractConceptFromExpression(resolved)
	// Auto-canonicalize payload.<fk-field> RHS values so queries with
	// bare-slug input still match canonical-stored rows. Mirrors the
	// insert-side auto-canon: inserts store canonical, queries compare
	// canonical, the engine handles both transparently per the
	// concept's @relationship metadata.
	resolved = e.canonicalizeRelationshipComparisons(ctx, resolved, conceptContext)
	set, err := e.evaluateExpressionSetWithContext(ctx, resolved, timestamp, target, sorter, conceptContext)
	if err != nil {
		return nil, err
	}
	// Row-authz ENFORCEMENT, the per-row half (memql#3172).
	//
	// The filter injected upstream is resolved from the construct's
	// DECLARED BINDING, so a read that has no binding to resolve from --
	// a raw client-supplied query string, which handleExecuteQuery passes
	// straight through -- carries no injected term. This gate covers
	// those, from the concept each ROW declares, and it is therefore
	// immune to how the filter was spelled: naming a row by id, a
	// top-level `||` and a negated concept all reach it identically.
	// That is memql#3172 finding 1, closed from the side no filter-text
	// detector can reach.
	//
	// It is a near-total no-op today by measurement rather than by hope:
	// every one of the 33 constructs over a declared concept already
	// carries the tier's term as a top-level conjunct (the land-time
	// gate in rowauthz_enforce_gate_test.go re-derives that at PR head),
	// so the only rows it can drop are ones an unbound read reached
	// around the declaration.
	//
	// Staged-DATA enforcement rides immediately after it (memql#3983). The two
	// gates answer different questions about the same row -- row-authz asks
	// "may THIS CALLER see it", staging asks "is it visible to ANYONE yet" --
	// and staging is the outer one: a staged row is withheld from every
	// caller, so no authz answer can readmit it.
	return e.filterStagedSet(ctx, filterRowAuthzSet(ctx, set)), nil
}

func (e *MemQLEngine) evaluateExpressionSetWithContext(ctx context.Context, expr ExpressionNode, timestamp *time.Time, target int, sorter *compiledSort, conceptContext string) (result map[string]memorynodes.MemoryNode, resultErr error) {
	defer func() {
		if resultErr == nil {
			noteCountWindow(ctx, len(result), target)
		}
	}()
	// RANK LOWERING (epic memql#4832, D2), and the POSITION is the design.
	//
	// A rank term is symbolic in the plan -- it names the rule, not the
	// ids -- because the plan is cached and shared. It is resolved HERE,
	// at the one point where the SQL half (tryCompileCombinedFilter, just
	// below) and the post-filter half (resolveExpressionForExecution and
	// everything it feeds) still read the SAME tree. Lowering once, above
	// that fork, is what makes "the two halves cannot disagree about a
	// row" a structural property rather than a convention two functions
	// are each asked to remember.
	//
	// The memo is installed first so a nested evaluation -- a logical
	// branch recursing back into this function -- reuses one resolution
	// instead of re-reading the principal table per subtree.
	if treeHasRankScope(expr) {
		ctx = contextWithRankScopeMemo(ctx, e)
		expr = e.lowerRankScope(ctx, expr)
	}
	// The account grant, lowered on the same terms and for the same reason
	// (epic memql#5165): one resolution per request, installed before the
	// walk so a nested evaluation reuses it rather than re-reading the
	// membership rows per subtree. The client boundary's node
	// (AccountScopeExpression.ContentConcept) is lowered by the same walk and
	// must be: treeHasAccountScope leaves it out so the account grant's cache
	// terms are not paid for it, and a symbolic node that reached the SQL
	// compiler would refuse the read. So is the rule's node for rows with no
	// account (AccountScopeExpression.UnplacedConcept, unplaced_rows.go), the
	// shared calendar's (AccountScopeExpression.CalendarConcept,
	// account_calendar.go) and the cluster-owner arm's condition
	// (AccountScopeExpression.ClusterOwnerConcept,
	// client_boundary_cluster_owner.go), for the same two reasons.
	if treeHasAccountScope(expr) || treeHasClientBoundary(expr) || treeHasUnplacedRule(expr) || treeHasCalendarRule(expr) || treeHasClusterOwnerArm(expr) {
		ctx = contextWithAccountScopeMemo(ctx, e)
		expr = e.lowerAccountScope(ctx, expr)
	}
	// Optimization: Try to compile the entire expression tree into a single SQL query.
	// This is much more efficient than running separate queries and intersecting/unioning results.
	if combined, ok := e.tryCompileCombinedFilter(ctx, expr, conceptContext); ok {
		resolvedExpr, err := resolveExpressionForExecution(expr, conceptContext)
		if err != nil {
			return nil, err
		}
		nodes, err := e.executeCombinedFilterQuery(ctx, resolvedExpr, combined, timestamp, target, sorter)
		if err != nil {
			return nil, err
		}
		return nodesToMap(nodes), nil
	}

	switch node := expr.(type) {
	case *LogicalExpression:
		leftSet, err := e.evaluateExpressionSetWithContext(ctx, node.Left, timestamp, target, sorter, conceptContext)
		if err != nil {
			return nil, err
		}
		rightSet, err := e.evaluateExpressionSetWithContext(ctx, node.Right, timestamp, target, sorter, conceptContext)
		if err != nil {
			return nil, err
		}

		switch node.Op {
		case LogicalAnd:
			return intersectNodeSets(leftSet, rightSet), nil
		case LogicalOr:
			return unionNodeSets(leftSet, rightSet), nil
		default:
			return nil, fmt.Errorf("unsupported logical operator %q", node.Op)
		}
	case *ComparisonExpression:
		filter, err := e.compileComparisonExpressionWithContext(node, conceptContext)
		if err != nil {
			return nil, err
		}
		// Resolve short IDs to full IDs for post-filter comparison.
		// This ensures all internal operations use full IDs while short IDs
		// remain syntactic sugar at the query boundary.
		resolvedNode, err := resolveComparisonForExecution(node, conceptContext)
		if err != nil {
			return nil, err
		}
		nodes, err := e.executeFilterQuery(ctx, resolvedNode, filter, timestamp, target, sorter)
		if err != nil {
			return nil, err
		}
		return nodesToMap(nodes), nil
	case *RelationshipExpression:
		nodes, err := e.evaluateRelationshipExpression(ctx, node, timestamp, target)
		if err != nil {
			return nil, err
		}
		return nodesToMap(nodes), nil
	case *BuiltinFunctionExpression:
		nodes, err := e.evaluateBuiltinFunctionExpression(ctx, node, target)
		if err != nil {
			return nil, err
		}
		return nodesToMap(nodes), nil
	case *SpecReferenceExpression:
		// Look up the spec in the registry
		spec, err := e.specs.Get(node.Name)
		if err != nil {
			return nil, fmt.Errorf("spec reference %q: %w", node.Name, err)
		}
		// Evaluate the spec's expression inline
		return e.evaluateExpressionSetWithContext(ctx, spec.Expr, timestamp, target, sorter, conceptContext)
	case *AIExpression:
		return nil, fmt.Errorf("ai() cannot be evaluated in this context; use it only in projection expressions")
	case *FunctionCallExpression:
		// Functions should be expanded during parsing; if we reach here, something went wrong
		return nil, fmt.Errorf("function %q was not expanded during parsing; this is a bug", node.Name)
	case *ErrorExpression:
		return nil, fmt.Errorf("error() cannot be evaluated in query context; it is only valid in automation control flow")
	case *NotExpression:
		// Reached only when the combined compiler refused THIS subtree -- a
		// NOT over a compilable operand compiles, at the top of this call or
		// of a recursive one. What is left is a negated set, and set
		// complement is deliberately unsupported: see expr_not.go.
		return nil, e.notDoesNotLowerError(node.Target)
	case *ArrayPredicateExpression:
		// Every collection predicate over a row array compiles; one that did
		// not names a shape the lowering refuses (an array rooted outside the
		// payload, an element predicate that does not compile). Compile it
		// again to surface WHY rather than report an unsupported node.
		if _, err := e.compileArrayPredicate(ctx, node, conceptContext, nil); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("collection predicate %s compiled but was not combined; this is a bug", canonicalExpression(node))
	case *PlanConstExpression:
		return nil, errPlanConstantUnevaluated(node)
	case *LiteralValueNode:
		// A bare literal is a scalar value, not a node-set filter. It only
		// reaches here if a literal-valued expression is used where a row
		// filter is expected (e.g. a logic body that returns a literal but
		// is consumed as a query). Execute() intercepts a literal at
		// plan.Root and returns it as a scalar BEFORE evaluateExpression
		// runs, so this branch is the explicit, descriptive guard for the
		// misuse case rather than the generic "unsupported expression node"
		// default (#1705).
		return nil, fmt.Errorf("a literal value (%v) cannot be used as a row filter; literals are valid as comparison values or as a logic return, not as a node-set expression", node.Value)
	case nil:
		return map[string]memorynodes.MemoryNode{}, nil
	default:
		return nil, fmt.Errorf("unsupported expression node %T", expr)
	}
}

// ownerWildcardSentinel is a marker value used by the actor-reference
// resolver to signal that the comparison should match every row. It is
// recognised by compilePayloadComparison and friends, which emit `TRUE`
// as their SQL fragment when the value is of this type. Currently
// unused on the live actor surface (the partition-aware paths that
// produced it were retired in #56); kept around for callers that may
// reintroduce wildcard semantics for a future scalar path.
type ownerWildcardSentinel struct{}

// resolveActorReferences walks an expression tree and substitutes every
// *ActorReference comparison value with a concrete value pulled from
// the AccessContext on ctx.
//
// Supported paths:
//
//	caller.userId       -> string
//	caller.identityId   -> string
//	caller.role         -> string (owner/admin/developer/writer/reader)
//	caller.primaryEmail -> string
//	caller.isOwner      -> bool
func resolveActorReferences(ctx context.Context, expr ExpressionNode) (ExpressionNode, error) {
	if expr == nil {
		return nil, nil
	}
	switch node := expr.(type) {
	case *ComparisonExpression:
		ref, ok := node.Value.(*ActorReference)
		if !ok {
			return expr, nil
		}
		value, err := resolveActorPath(ctx, ref.Path, node.Operator)
		if err != nil {
			return nil, err
		}
		resolved := *node
		resolved.Value = value
		return &resolved, nil
	case *LogicalExpression:
		left, err := resolveActorReferences(ctx, node.Left)
		if err != nil {
			return nil, err
		}
		right, err := resolveActorReferences(ctx, node.Right)
		if err != nil {
			return nil, err
		}
		return &LogicalExpression{Op: node.Op, Left: left, Right: right}, nil
	case *RelationshipExpression:
		target, err := resolveActorReferences(ctx, node.Target)
		if err != nil {
			return nil, err
		}
		return &RelationshipExpression{Function: node.Function, Target: target, Label: node.Label}, nil
	case *NotExpression:
		target, err := resolveActorReferences(ctx, node.Target)
		if err != nil {
			return nil, err
		}
		return &NotExpression{Target: target}, nil
	case *ArrayPredicateExpression:
		// `row.members.any(m => m == actor.userId)`: the actor value sits on
		// an ELEMENT comparison, and both halves need it resolved exactly as
		// they need it on a field comparison.
		pred, err := resolveActorReferences(ctx, node.Pred)
		if err != nil {
			return nil, err
		}
		copied := *node
		copied.Pred = pred
		return &copied, nil
	default:
		return expr, nil
	}
}

// resolveActorPath translates a dotted caller.X path into the scalar
// value that the comparison evaluator expects.
//
// `actor.userId` against a context carrying no caller REFUSES rather
// than binding "" (memql#3620). The term this feeds is the whole
// ownership gate on 71 owned-tier reads: `ownerUserId == actor.userId`
// compiles to a bound `payload #>> '{ownerUserId}' = ?` and nothing
// else narrows the query, so an empty binding is not an empty result --
// it is every row whose owner is the empty string, returned to a caller
// who never authenticated. The row gate two layers down already treats
// the same emptiness as DENY (rowauthz_enforce.go), and a filter that
// silently matches while the gate refuses is the asymmetry this closes.
func resolveActorPath(ctx context.Context, path string, op ComparisonOperator) (any, error) {
	_ = op
	ac, _ := auth.AccessFromContext(ctx)
	// The canonical envelope lives in ONE table (#2623):
	// auth.ActorEnvelopeFields drives resolution, the alias mapping,
	// and this error's accepted-path list, so the four runtime
	// surfaces and the dslspec editor table cannot drift.
	v, known, err := auth.ActorEnvelopeBind(ac, path)
	if err != nil {
		return nil, fmt.Errorf(
			"actor.%s cannot be bound into a filter: %w. An ownership term compared against "+
				"nobody is not a narrower read, it is a read of every row whose owner is the "+
				"empty string. Refused (memql#3620). Authenticate the call, or run the query "+
				"from a context carrying an AccessContext",
			path, err)
	}
	if known {
		return v, nil
	}
	return nil, fmt.Errorf("unsupported actor reference path %q (valid: %s)", path, auth.ActorEnvelopeValidNames())
}

// resolveExpressionForExecution creates a copy of an expression tree with any short IDs resolved to
// full IDs. This ensures that post-filter comparisons operate on the canonical storage IDs.
func resolveExpressionForExecution(expr ExpressionNode, conceptContext string) (ExpressionNode, error) {
	if expr == nil {
		return nil, nil
	}
	switch node := expr.(type) {
	case *ComparisonExpression:
		return resolveComparisonForExecution(node, conceptContext)
	case *LogicalExpression:
		left, err := resolveExpressionForExecution(node.Left, conceptContext)
		if err != nil {
			return nil, err
		}
		right, err := resolveExpressionForExecution(node.Right, conceptContext)
		if err != nil {
			return nil, err
		}
		return &LogicalExpression{
			Op:    node.Op,
			Left:  left,
			Right: right,
		}, nil
	case *NotExpression:
		// A short id under a NOT is expanded by the SQL compiler exactly as
		// one outside it is (compileIdComparison), so the in-process twin
		// needs the full id here too -- or `!(row.id == "abc")` would keep in
		// process the very row the SQL excluded.
		target, err := resolveExpressionForExecution(node.Target, conceptContext)
		if err != nil {
			return nil, err
		}
		return &NotExpression{Target: target}, nil
	case *ArrayPredicateExpression:
		pred, err := resolveExpressionForExecution(node.Pred, conceptContext)
		if err != nil {
			return nil, err
		}
		copied := *node
		copied.Pred = pred
		return &copied, nil
	default:
		// Relationship expressions and other nodes are not part of the combined filter fast-path.
		return expr, nil
	}
}

// expandSpecReferences recursively expands all SpecReferenceExpression nodes in an expression tree.
// This is necessary before passing expressions to functions that don't have access to the specs registry.
func (e *MemQLEngine) expandSpecReferences(expr ExpressionNode) (ExpressionNode, error) {
	if expr == nil {
		return nil, nil
	}
	switch node := expr.(type) {
	case *SpecReferenceExpression:
		spec, err := e.specs.Get(node.Name)
		if err != nil {
			return nil, fmt.Errorf("spec reference %q: %w", node.Name, err)
		}
		if spec.Expr == nil {
			// An edition-2026 body that did not lower at load (possible only
			// under MEMQL_DSL_ALLOW_SKIPS, since strict boot refuses it). An
			// absent body inlined as nothing would change what the filter
			// selects, silently, so the reference is refused by name.
			return nil, fmt.Errorf("spec reference %q: %s has no lowered body (it was refused at load)", node.Name, specKeyword(spec))
		}
		// Recursively expand in case the spec itself contains spec references
		return e.expandSpecReferences(spec.Expr)
	case *LogicalExpression:
		left, err := e.expandSpecReferences(node.Left)
		if err != nil {
			return nil, err
		}
		right, err := e.expandSpecReferences(node.Right)
		if err != nil {
			return nil, err
		}
		return &LogicalExpression{
			Op:    node.Op,
			Left:  left,
			Right: right,
		}, nil
	case *RelationshipExpression:
		target, err := e.expandSpecReferences(node.Target)
		if err != nil {
			return nil, err
		}
		return &RelationshipExpression{
			Function: node.Function,
			Target:   target,
			Label:    node.Label,
		}, nil
	case *NotExpression:
		// `!isArchived(row)` lowers to a NOT over a spec reference; the SQL
		// half inlines the spec on its own (tryCompileCombinedFilterIn's spec
		// arm), and the in-process half has no registry, so it must be
		// inlined here or the post-filter fails the read on the first row.
		target, err := e.expandSpecReferences(node.Target)
		if err != nil {
			return nil, err
		}
		return &NotExpression{Target: target}, nil
	case *ArrayPredicateExpression:
		pred, err := e.expandSpecReferences(node.Pred)
		if err != nil {
			return nil, err
		}
		copied := *node
		copied.Pred = pred
		return &copied, nil
	default:
		// Other expression types don't contain nested expressions that need expansion
		return expr, nil
	}
}

// nodeMatchesExpression evaluates a MemQL expression tree against a single node. This is used to
// validate matches against the latest version of a node after a candidate scan.
func unionNodeSets(a, b map[string]memorynodes.MemoryNode) map[string]memorynodes.MemoryNode {
	if len(a) == 0 && len(b) == 0 {
		return map[string]memorynodes.MemoryNode{}
	}

	result := make(map[string]memorynodes.MemoryNode, len(a)+len(b))
	for id, node := range a {
		result[id] = node
	}
	for id, node := range b {
		if existing, ok := result[id]; ok {
			result[id] = moreRecentNode(existing, node)
		} else {
			result[id] = node
		}
	}
	return result
}

func intersectNodeSets(a, b map[string]memorynodes.MemoryNode) map[string]memorynodes.MemoryNode {
	if len(a) == 0 || len(b) == 0 {
		return map[string]memorynodes.MemoryNode{}
	}

	// Iterate over the smaller map to reduce lookups.
	if len(a) > len(b) {
		a, b = b, a
	}

	result := make(map[string]memorynodes.MemoryNode)
	for id, node := range a {
		if other, ok := b[id]; ok {
			result[id] = moreRecentNode(node, other)
		}
	}
	return result
}

func nodesToMap(nodes []memorynodes.MemoryNode) map[string]memorynodes.MemoryNode {
	result := make(map[string]memorynodes.MemoryNode, len(nodes))
	for _, node := range nodes {
		id := strings.TrimSpace(node.ID)
		if id == "" {
			continue
		}
		if existing, ok := result[id]; !ok || node.CreatedAt.After(existing.CreatedAt) {
			result[id] = node
		}
	}
	return result
}

func mapToSortedSlice(nodes map[string]memorynodes.MemoryNode, sorter *compiledSort) ([]memorynodes.MemoryNode, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	result := make([]memorynodes.MemoryNode, 0, len(nodes))
	for _, node := range nodes {
		result = append(result, node)
	}
	if sorter == nil {
		sort.Slice(result, func(i, j int) bool {
			return result[i].CreatedAt.After(result[j].CreatedAt)
		})
		return result, nil
	}
	if err := sorter.sortNodes(result); err != nil {
		return nil, err
	}
	return result, nil
}

func moreRecentNode(a, b memorynodes.MemoryNode) memorynodes.MemoryNode {
	if a.CreatedAt.After(b.CreatedAt) {
		return a
	}
	return b
}

func normalizeIntrinsicFieldName(field string) string {
	trimmed := strings.TrimSpace(field)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(strings.ReplaceAll(trimmed, "_", ""))
}

func nodeFieldValue(node memorynodes.MemoryNode, field string) (string, error) {
	switch normalizeIntrinsicFieldName(field) {
	case "createdby":
		return strings.TrimSpace(node.CreatedBy), nil
	default:
		return "", fmt.Errorf("node field %q is not supported for relationships", field)
	}
}

func mapNodeFieldToColumn(field string) (string, error) {
	switch normalizeIntrinsicFieldName(field) {
	case "createdby":
		return `"createdBy"`, nil
	default:
		return "", fmt.Errorf("node field %q is not supported for relationship queries", field)
	}
}

func trimNodeResults(nodes []memorynodes.MemoryNode, max int) []memorynodes.MemoryNode {
	if max <= 0 || len(nodes) <= max {
		return nodes
	}
	return nodes[:max]
}

func (e *MemQLEngine) conceptForNode(node memorynodes.MemoryNode) (*memorynodes.Concept, error) {
	if e.concepts == nil {
		return nil, fmt.Errorf("concept registry is not initialized")
	}

	name := strings.TrimSpace(node.Concept)
	if name == "" {
		return nil, fmt.Errorf("memory node %q has empty concept", node.ID)
	}

	conceptMeta, err := e.concepts.Get(name)
	if err == nil {
		return conceptMeta, nil
	}

	if builtin := builtinConceptMetadata(name); builtin != nil {
		return builtin, nil
	}

	for _, candidate := range e.concepts.List() {
		if candidate == nil {
			continue
		}
		if strings.EqualFold(candidate.Name, name) {
			return candidate, nil
		}
	}

	// Integration capabilities frequently return synthetic memory
	// nodes with concept names like "integration:auth:user" or
	// "integration:knowledge:augmentAnalyze" -- not real registered
	// concepts, just envelope tags so the WS bridge can deliver the
	// payload back to the caller. The default graph-expand pass
	// (depth=1) would otherwise reject them here. Treat the
	// namespace as transient: return a stub Concept with no
	// relationships, so expandGraph's per-relationship pass sees an
	// empty definitions list and short-circuits cleanly. The WS
	// payload still carries the full node + payload through to the
	// caller. Without this stub the auth / database / embedding /
	// knowledge integrations all fail the moment a frontend calls
	// them via executeQuery (their handlers run, then the engine
	// chokes on the result).
	if strings.HasPrefix(strings.ToLower(name), "integration:") {
		return &memorynodes.Concept{
			Name:        name,
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Transient integration-capability result; no relationships.",
		}, nil
	}

	return nil, fmt.Errorf("unable to resolve concept %q", name)
}

func builtinConceptMetadata(name string) *memorynodes.Concept {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "memql:concept":
		return &memorynodes.Concept{
			Name:        "memql:concept",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Concept metadata exposed via concepts().",
		}
	case "memql:concepts":
		return &memorynodes.Concept{
			Name:        "memql:concepts",
			NodeType:    memorynodes.NodeTypeCollection,
			Description: "Concept listing metadata exposed via concepts().",
		}
	case "memql:docs":
		return &memorynodes.Concept{
			Name:        "memql:docs",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Embedded MemQL reference documentation.",
		}
	case "memql:functions":
		return &memorynodes.Concept{
			Name:        "memql:functions",
			NodeType:    memorynodes.NodeTypeCollection,
			Description: "Named function metadata exposed via functions().",
		}
	case "memql:tools":
		return &memorynodes.Concept{
			Name:        "memql:tools",
			NodeType:    memorynodes.NodeTypeCollection,
			Description: "UTCP-compatible tool metadata exposed via tools().",
		}
	case "memql:help":
		return &memorynodes.Concept{
			Name:        "memql:help",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Help/introspection payload exposed via help().",
		}
	case "memql:validate":
		return &memorynodes.Concept{
			Name:        "memql:validate",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Validation result payload exposed via validate().",
		}
	case "memql:shapetemplates":
		return &memorynodes.Concept{
			Name:        "memql:shapeTemplates",
			NodeType:    memorynodes.NodeTypeCollection,
			Description: "Shape template metadata exposed via shapeTemplates().",
		}
	case "memql:shapehelp":
		return &memorynodes.Concept{
			Name:        "memql:shapeHelp",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Shape template details exposed via shapeHelp().",
		}
	case "memql:contentid":
		return &memorynodes.Concept{
			Name:        "memql:contentId",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Content-addressed ID preview exposed via contentId().",
		}
	case "memql:previewinsert":
		return &memorynodes.Concept{
			Name:        "memql:previewInsert",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Insert preview and validation result exposed via previewInsert().",
		}
	case "memql:preflight":
		return &memorynodes.Concept{
			Name:        "memql:preflight",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Preflight validation result exposed via contentId() and previewInsert().",
		}
	case "memql:version":
		return &memorynodes.Concept{
			Name:        "memql:version",
			NodeType:    memorynodes.NodeTypeObject,
			Description: "Service version information exposed via memqlVersion().",
		}
	case LanguageStatusConcept:
		return &memorynodes.Concept{
			Name:        LanguageStatusConcept,
			NodeType:    memorynodes.NodeTypeObject,
			Description: "The MemQL line, edition, edition status and deprecated forms exposed via languageStatus().",
		}
	default:
		return nil
	}
}

func payloadToMap(payload json.RawMessage) (map[string]any, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("payload is empty")
	}
	var data map[string]any
	if err := json.Unmarshal(payload, &data); err != nil {
		return nil, err
	}
	return data, nil
}

func extractStringFromMap(data map[string]any, path []string) (string, error) {
	if len(path) == 0 {
		return "", fmt.Errorf("payload path is empty")
	}

	var current any = data
	for _, key := range path {
		next, ok := current.(map[string]any)
		if !ok {
			return "", fmt.Errorf("payload path %s is missing", strings.Join(path, "."))
		}
		value, ok := next[key]
		if !ok {
			return "", fmt.Errorf("payload path %s is missing", strings.Join(path, "."))
		}
		current = value
	}

	if current == nil {
		return "", fmt.Errorf("payload path %s is null", strings.Join(path, "."))
	}

	switch v := current.(type) {
	case string:
		return strings.TrimSpace(v), nil
	case float64, float32, int, int64, int32, int16, int8:
		return strings.TrimSpace(fmt.Sprintf("%v", v)), nil
	case bool:
		if v {
			return "true", nil
		}
		return "false", nil
	default:
		return "", fmt.Errorf("payload path %s must be a string-compatible value", strings.Join(path, "."))
	}
}

func valueAtPath(data map[string]any, path []string) (any, bool) {
	current := any(data)
	for _, segment := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		value, ok := m[segment]
		if !ok {
			return nil, false
		}
		current = value
	}
	return current, true
}

func extractStringArrayFromMap(data map[string]any, path []string) ([]string, bool, error) {
	value, ok := valueAtPath(data, path)
	if !ok {
		return nil, false, nil
	}

	array, ok := value.([]any)
	if !ok {
		return nil, false, fmt.Errorf("payload path %s must be an array of strings", strings.Join(path, "."))
	}

	result := make([]string, 0, len(array))
	for idx, item := range array {
		str, ok := item.(string)
		if !ok {
			return nil, false, fmt.Errorf("payload path %s array index %d must be a string", strings.Join(path, "."), idx)
		}
		trimmed := strings.TrimSpace(str)
		if trimmed == "" {
			return nil, false, fmt.Errorf("payload path %s array index %d must not be empty", strings.Join(path, "."), idx)
		}
		result = append(result, trimmed)
	}

	return result, true, nil
}

func extractStringValueOrArrayFromMap(data map[string]any, path []string) ([]string, bool, error) {
	value, ok := valueAtPath(data, path)
	if !ok {
		return nil, false, nil
	}

	switch v := value.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, false, fmt.Errorf("payload path %s must not be empty", strings.Join(path, "."))
		}
		return []string{trimmed}, true, nil
	case []any:
		result := make([]string, 0, len(v))
		for idx, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, false, fmt.Errorf("payload path %s array index %d must be a string", strings.Join(path, "."), idx)
			}
			trimmed := strings.TrimSpace(str)
			if trimmed == "" {
				return nil, false, fmt.Errorf("payload path %s array index %d must not be empty", strings.Join(path, "."), idx)
			}
			result = append(result, trimmed)
		}
		return result, true, nil
	default:
		return nil, false, fmt.Errorf("payload path %s must be a string or array of strings", strings.Join(path, "."))
	}
}

func setPayloadValue(payload map[string]any, field string, value string) error {
	path, err := splitRelationshipField(field)
	if err != nil {
		return err
	}

	current := payload
	for i, segment := range path {
		if i == len(path)-1 {
			current[segment] = value
			return nil
		}

		nextVal, exists := current[segment]
		if !exists || nextVal == nil {
			nextMap := make(map[string]any)
			current[segment] = nextMap
			current = nextMap
			continue
		}

		nextMap, ok := nextVal.(map[string]any)
		if !ok {
			return fmt.Errorf("payload path %s conflicts with existing non-object value", strings.Join(path[:i+1], "."))
		}
		current = nextMap
	}

	return nil
}

func addAllowedConcept(m map[string]map[string]struct{}, id, conceptName string) {
	id = strings.TrimSpace(id)
	conceptName = strings.TrimSpace(conceptName)
	if id == "" || conceptName == "" {
		return
	}
	set, ok := m[id]
	if !ok {
		set = make(map[string]struct{})
		m[id] = set
	}
	set[conceptName] = struct{}{}
}

func keys(m map[string]map[string]struct{}) []string {
	result := make([]string, 0, len(m))
	for key := range m {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := set[key]; ok {
			continue
		}
		set[key] = struct{}{}
		result = append(result, trimmed)
	}
	sort.Strings(result)
	return result
}

// executeMutation dispatches an insert() or update() mutation to the
// right path based on the parsed Kind. Empty Kind defaults to insert
// for backwards compatibility -- mutation templates compiled before
// update() landed don't carry the field.
func (e *MemQLEngine) buildGraphBundle(ctx context.Context, nodes []memorynodes.MemoryNode, depth int, timestamp *time.Time) (*memqlv1.GraphBundle, error) {
	builder := newGraphBundleBuilder()
	if len(nodes) == 0 {
		return builder.toBundle(), nil
	}
	if err := memorynodes.HydrateSchemas(ctx, e.database(), nodes); err != nil {
		return nil, err
	}

	for _, node := range nodes {
		builder.addRoot(node.ID)
		visited := make(map[string]struct{})
		if err := e.expandGraph(ctx, node, depth, timestamp, visited, builder, 0); err != nil {
			return nil, err
		}
	}

	return builder.toBundle(), nil
}

func (e *MemQLEngine) expandGraph(ctx context.Context, node memorynodes.MemoryNode, depth int, timestamp *time.Time, visited map[string]struct{}, builder *graphBundleBuilder, currentDepth int) error {
	id := strings.TrimSpace(node.ID)
	if id != "" {
		if _, ok := visited[id]; ok {
			return nil
		}
		visited[id] = struct{}{}
	}

	// Roots were hydrated in a batch; relationship reads may carry references.
	schemaRows := []memorynodes.MemoryNode{node}
	if err := memorynodes.HydrateSchemas(ctx, e.database(), schemaRows); err != nil {
		return err
	}
	node = schemaRows[0]
	apiNode, err := toAPIMemoryNode(&node)
	if err != nil {
		return err
	}

	// Row-authz SHADOW MODE, graph-expansion path (memql#2921).
	//
	// This is the path #2803 design decision 3 warns gets missed, and
	// it needs its own hook because traversal never reaches
	// evaluateExpressionSet -- it walks relationship definitions from a
	// row the caller already has.
	//
	// PLACED BEFORE the `depth == 0` return, and that placement is the
	// whole point. The default expansion depth is 1, so a child is
	// visited with depth 0 and returns immediately below. A hook after
	// that return therefore only ever sees the ROOT -- the row the
	// filter path already measured -- and never a row traversal walked
	// INTO, which is the only thing this hook exists to observe.
	//
	// The expression passed is nil, and that is the finding rather than
	// a gap in the instrumentation: an expansion has NO filter, so it
	// cannot imply any narrowing predicate. A traversal from a visible
	// row into a row of an owned/clusterOwner/granted concept reaches a
	// row the tier would exclude.
	if ShadowEnabled() {
		if conceptMeta, cErr := e.conceptForNode(node); cErr == nil && conceptMeta != nil {
			recordShadow("", conceptMeta.Name, ShadowPathGraphExpansion, nil)
		}
	}

	// Row-authz ENFORCEMENT, graph-expansion path (memql#3172, DoD item
	// covering the path #2803 design decision 3 warns gets missed).
	//
	// Traversal walks relationship definitions from a row the caller
	// already has; it never enters evaluateExpressionSet, so filter
	// injection is structurally unreachable here. What is reachable is
	// the ROW, and the row names its own concept -- so the tier is
	// resolved exactly as it is everywhere else in this change, from a
	// declaration rather than from a filter that does not exist.
	//
	// Placed BEFORE addNode, so a denied row is not added to the bundle,
	// and before the recursion, so traversal does not continue THROUGH a
	// row the caller may not see. `granted` fails closed on this path
	// alone: its predicate is a relationship spec, and with no filter
	// having run there is nothing to defer the join to.
	if !admitRowAuthzTraversal(ctx, node) {
		return nil
	}

	// Staged-DATA enforcement, graph-expansion path (memql#3983). Same
	// argument as the row-authz gate directly above, and it is the argument
	// this epic leans on hardest: traversal never enters
	// evaluateExpressionSet, so the injected conjunct is structurally
	// unreachable here and the ROW is all there is. The row names its concept
	// and staging is a pure function of the concept, so the gate is exact.
	//
	// Placed before addNode and before the recursion, so a staged row neither
	// lands in the bundle nor is traversed THROUGH.
	//
	// The scope is resolved per expanded node (memql#4040) rather than threaded
	// through this recursion. On the fast path -- no scope declared, which is
	// every read on every installation not actively inspecting staged data --
	// stagedScopeFor is a single ctx.Value lookup that returns before touching
	// the actor envelope.
	if !e.admitStagedRow(e.stagedScopeFor(ctx), node) {
		return nil
	}

	builder.addNode(apiNode)

	if depth == 0 {
		return nil
	}

	nextDepth := depth
	if depth > 0 {
		nextDepth = depth - 1
	}

	conceptMeta, err := e.conceptForNode(node)
	if err != nil {
		return err
	}

	defs := e.relationshipDefinitionsForConcept(conceptMeta.Name)
	if len(defs) == 0 {
		return nil
	}

	childDefs := filterRelationshipDefinitions(defs, relationshipTypeParent, []string{relationshipDirectionIncoming}, nil)
	for _, asLabel := range relationshipLabelsPresent(childDefs) {
		children, err := e.resolveChildOf(ctx, []memorynodes.MemoryNode{node}, timestamp, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		children = trimNodeResults(children, e.config.MaxResults)
		for _, child := range children {
			childId := strings.TrimSpace(child.ID)
			if childId == "" {
				continue
			}
			builder.addEdge(id, childId, GraphEdgeLabelChild, asLabel, currentDepth+1)
			if _, ok := visited[childId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, child, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	aliasDefs := filterRelationshipDefinitions(defs, relationshipTypeAlias, nil, nil)
	for _, asLabel := range relationshipLabelsPresent(aliasDefs) {
		aliases, err := e.resolveAliasOrEquals(ctx, []memorynodes.MemoryNode{node}, timestamp, relationshipTypeAlias, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		aliases = trimNodeResults(aliases, e.config.MaxResults)
		for _, alias := range aliases {
			aliasId := strings.TrimSpace(alias.ID)
			if aliasId == "" || strings.EqualFold(aliasId, id) {
				continue
			}
			builder.addEdge(id, aliasId, GraphEdgeLabelAlias, asLabel, currentDepth+1)
			if _, ok := visited[aliasId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, alias, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	equalsDefs := filterRelationshipDefinitions(defs, relationshipTypeEquals, nil, nil)
	for _, asLabel := range relationshipLabelsPresent(equalsDefs) {
		equalNodes, err := e.resolveAliasOrEquals(ctx, []memorynodes.MemoryNode{node}, timestamp, relationshipTypeEquals, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		equalNodes = trimNodeResults(equalNodes, e.config.MaxResults)
		for _, eq := range equalNodes {
			eqId := strings.TrimSpace(eq.ID)
			if eqId == "" || strings.EqualFold(eqId, id) {
				continue
			}
			builder.addEdge(id, eqId, GraphEdgeLabelEquals, asLabel, currentDepth+1)
			if _, ok := visited[eqId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, eq, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	interactionDefs := filterRelationshipDefinitions(defs, relationshipTypeReferences, nil, nil)
	for _, asLabel := range relationshipLabelsPresent(interactionDefs) {
		related, err := e.resolveReferences(ctx, []memorynodes.MemoryNode{node}, timestamp, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		related = trimNodeResults(related, e.config.MaxResults)
		for _, interaction := range related {
			interactionId := strings.TrimSpace(interaction.ID)
			if interactionId == "" || strings.EqualFold(interactionId, id) {
				continue
			}
			builder.addEdge(id, interactionId, GraphEdgeLabelReferences, asLabel, currentDepth+1)
			if _, ok := visited[interactionId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, interaction, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	createdByDefs := filterRelationshipDefinitions(defs, relationshipTypeCreatedBy, nil, nil)
	for _, asLabel := range relationshipLabelsPresent(createdByDefs) {
		related, err := e.resolveCreatedBy(ctx, []memorynodes.MemoryNode{node}, timestamp, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		related = trimNodeResults(related, e.config.MaxResults)
		for _, creator := range related {
			creatorId := strings.TrimSpace(creator.ID)
			if creatorId == "" || strings.EqualFold(creatorId, id) {
				continue
			}
			builder.addEdge(id, creatorId, GraphEdgeLabelCreatedBy, asLabel, currentDepth+1)
			if _, ok := visited[creatorId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, creator, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	containsDefs := filterRelationshipDefinitions(defs, relationshipTypeContains, []string{relationshipDirectionOutgoing}, nil)
	for _, asLabel := range relationshipLabelsPresent(containsDefs) {
		contained, err := e.resolveContains(ctx, []memorynodes.MemoryNode{node}, timestamp, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		contained = trimNodeResults(contained, e.config.MaxResults)
		for _, child := range contained {
			childId := strings.TrimSpace(child.ID)
			if childId == "" || strings.EqualFold(childId, id) {
				continue
			}
			builder.addEdge(id, childId, GraphEdgeLabelContains, asLabel, currentDepth+1)
			if _, ok := visited[childId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, child, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	ownsDefs := filterRelationshipDefinitions(defs, relationshipTypeOwns, nil, nil)
	for _, asLabel := range relationshipLabelsPresent(ownsDefs) {
		owned, err := e.resolveOwns(ctx, []memorynodes.MemoryNode{node}, timestamp, []string{asLabel}, e.config.MaxResults)
		if err != nil {
			return err
		}
		owned = trimNodeResults(owned, e.config.MaxResults)
		for _, ownedNode := range owned {
			ownedId := strings.TrimSpace(ownedNode.ID)
			if ownedId == "" || strings.EqualFold(ownedId, id) {
				continue
			}
			builder.addEdge(id, ownedId, GraphEdgeLabelOwns, asLabel, currentDepth+1)
			if _, ok := visited[ownedId]; ok {
				continue
			}
			if err := e.expandGraph(ctx, ownedNode, nextDepth, timestamp, visited, builder, currentDepth+1); err != nil {
				return err
			}
		}
	}

	return nil
}
