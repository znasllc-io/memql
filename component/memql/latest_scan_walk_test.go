package memql

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/znasllc-io/memql/component/auth"
)

// latestScanWalkSQL renders the walk latestScanWalk builds for expr, or "" for
// a read it does not take. Building a bun query opens no connection.
func latestScanWalkSQL(t *testing.T, ctx context.Context, expr ExpressionNode, asOf *time.Time, sorter *compiledSort) string {
	t.Helper()
	e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())}
	walk := e.latestScanWalk(ctx, expr, asOf, sorter)
	if walk == nil {
		return ""
	}
	return walk(50).String()
}

// THE WALK IS TAKEN ONLY FOR A READ ITS TERM DECIDES, NEWEST FIRST
// (latest_scan_walk.go). A filter that can reject what the walk finds may need
// the whole history to fill a page, and a read in another order is sorted
// after it anyway; both stay on the lookup. The db-gated
// TestWorkRunReadsDoNotScanTheOwnersHistory measures the walk itself.
func TestLatestScanWalkTakesOnlyReadsItsTermDecides(t *testing.T) {
	const owner = "v1:identity:user:owner"
	run := irConceptEq("v1:work:run")
	ownerTerm := irPayloadCmp("ownerUserId", OpEq, owner)
	clusterOwner := &ComparisonExpression{Field: irActorField("isClusterOwner"), Operator: OpEq, Value: true}
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }
	or := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalOr, Left: l, Right: r} }
	// The owner tier's injected term, as the owner-scoped reads carry it.
	feed := and(and(run, ownerTerm), or(ownerTerm, clusterOwner))
	sorted := func(field string, direction SortDirection) *compiledSort {
		sorter, err := compileSortFields([]SortField{{Field: field, Direction: direction}})
		require.NoError(t, err)
		return sorter
	}
	writer, operator := nonClusterOwnerCtx(owner), clusterOwnerCtx(owner)

	for name, tc := range map[string]struct {
		ctx    context.Context
		expr   ExpressionNode
		sorter *compiledSort
		walks  bool
	}{
		"the owner's feed, for the owner":         {writer, feed, nil, true},
		"the owner's feed, for a cluster owner":   {operator, feed, nil, true},
		"sorted newest first by name":             {writer, feed, sorted("row.createdAt", SortDirectionDesc), true},
		"beside the staged-data gate":             {writer, and(feed, &ComparisonExpression{Field: FieldReference{Raw: "concept", Parts: []string{"concept"}}, Operator: OpNe, Value: "v1:staged:thing"}), nil, true},
		"oldest first":                            {writer, feed, sorted("row.createdAt", SortDirectionAsc), false},
		"by a payload field":                      {writer, feed, sorted("startedAt", SortDirectionDesc), false},
		"a status beside the owner":               {writer, and(feed, irPayloadCmp("status", OpEq, "running")), nil, false},
		"a finer lookup beside the owner":         {writer, and(feed, irPayloadCmp("goalId", OpEq, "v1:work:goal:g")), nil, false},
		"one run by id":                           {writer, and(feed, &ComparisonExpression{Field: FieldReference{Raw: "id", Parts: []string{"id"}}, Operator: OpEq, Value: "v1:work:run:r"}), nil, false},
		"two owners":                              {writer, and(run, irPayloadCmp("ownerUserId", OpIn, []any{owner, "v1:identity:user:other"})), nil, false},
		"under a negation":                        {writer, and(feed, irNot(irPayloadCmp("automationName", OpEq, "x"))), nil, false},
		"a cluster-owner floor the caller fails":  {writer, and(feed, clusterOwner), nil, false},
		"a cluster-owner floor the caller passes": {operator, and(feed, clusterOwner), nil, true},
		"a concept with no walk index":            {writer, and(irConceptEq("v1:work:step"), irPayloadCmp("ownerUserId", OpEq, owner)), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			walk := latestScanWalkSQL(t, tc.ctx, tc.expr, nil, tc.sorter)
			if !tc.walks {
				require.Empty(t, walk, "this read must stay on the lookup")
				return
			}
			require.Contains(t, walk, `(w.payload->>'ownerUserId') = 'v1:identity:user:owner'`)
			require.Contains(t, walk, `AND CASE WHEN NOT EXISTS (SELECT 1 FROM "MemoryNodes" AS later`,
				"a version is kept only when no newer one exists, and that is asked before anything reads its payload")
			require.Contains(t, walk, `LIMIT 1 OFFSET 0) THEN COALESCE(w.payload->>'workScope','') = '' ELSE false END`,
				"the probe stays a subplan, so chunks are excluded at run time; a run is Work, and these sessions are MemQL OS's")
			require.Contains(t, walk, `ORDER BY w."createdAt" DESC, w.id ASC`+"\nLIMIT 50", "the page's limit rides inside the walk, or the planner sorts the range")
		})
	}

	// Work is kept apart by destination, and the walk cuts the page, so the
	// walk decides the destination: on a version it keeps, never on one it
	// passes (latest_scan_walk.go says what each cost).
	t.Run("a session for a deployable walks to that destination's runs", func(t *testing.T) {
		access, ok := auth.AccessFromContext(writer)
		require.True(t, ok)
		scoped := *access
		scoped.WorkScope = "site:canvas:production"
		walk := latestScanWalkSQL(t, auth.ContextWithAccessAsGiven(writer, &scoped), feed, nil, nil)
		require.Contains(t, walk, `LIMIT 1 OFFSET 0) THEN COALESCE(w.payload->>'workScope','') = 'site:canvas:production' ELSE false END`)
		require.Equal(t, 1, strings.Count(walk, "workScope"), "the destination is asked once, in the branch a kept version takes")
	})
	t.Run("a kind that is not Work is asked no destination", func(t *testing.T) {
		// No such walk is built today. One that is must not hide every row
		// from a deployable's session, whose destination no such row carries.
		const kind = "v1:test:walked"
		lookups, walks := payloadLookups, payloadWalks
		defer func() { payloadLookups, payloadWalks = lookups, walks }()
		payloadLookups = append(append([]payloadLookup(nil), lookups...),
			payloadLookup{index: "test_walked_owner_lookup_idx", field: "ownerUserId", concepts: []string{kind}, coarse: true})
		payloadWalks = append(append([]payloadWalk(nil), walks...),
			payloadWalk{index: "test_walked_owner_walk_idx", field: "ownerUserId", concepts: []string{kind}})
		access, ok := auth.AccessFromContext(writer)
		require.True(t, ok)
		scoped := *access
		scoped.WorkScope = "site:canvas:production"
		other := and(and(irConceptEq(kind), ownerTerm), or(ownerTerm, clusterOwner))
		walk := latestScanWalkSQL(t, auth.ContextWithAccessAsGiven(writer, &scoped), other, nil, nil)
		require.Contains(t, walk, `AND NOT EXISTS (SELECT 1 FROM "MemoryNodes" AS later`)
		require.NotContains(t, walk, "workScope")
	})

	t.Run("asOf bounds the walk and the newer-version probe", func(t *testing.T) {
		asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		walk := latestScanWalkSQL(t, writer, feed, &asOf, nil)
		require.Contains(t, walk, `later."createdAt" <= '2026-03-01 00:00:00+00:00'`)
		require.Contains(t, walk, `w."createdAt" <= '2026-03-01 00:00:00+00:00'`)
	})
	t.Run("a read with no limit still fences the filter out of the walk", func(t *testing.T) {
		e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())}
		walk := e.latestScanWalk(writer, feed, nil, nil)
		require.NotNil(t, walk)
		require.Contains(t, walk(0).String(), `ORDER BY w."createdAt" DESC, w.id ASC`+"\nOFFSET 0")
	})
	t.Run("a widened window does not disturb the arguments", func(t *testing.T) {
		at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())}
		walk := e.latestScanWalk(contextWithKeyset(writer, keysetPosition{createdAt: at, id: "v1:work:run:r"}), feed, &at, nil)
		require.NotNil(t, walk)
		first := walk(50).String()
		wide := walk(200).String()
		require.Contains(t, first, "\nLIMIT 50")
		require.Contains(t, wide, "\nLIMIT 200")
		require.Equal(t, strings.Replace(first, "LIMIT 50", "LIMIT 200", 1), wide, "only the limit differs between attempts")
	})
	t.Run("a cursor starts the walk where the index can begin", func(t *testing.T) {
		at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		walk := latestScanWalkSQL(t, contextWithKeyset(writer, keysetPosition{createdAt: at, id: "v1:work:run:r"}), feed, nil, nil)
		require.Contains(t, walk, `AND w."createdAt" <= '2026-03-01 00:00:00+00:00' AND (w."createdAt" < '2026-03-01 00:00:00+00:00' OR w.id > 'v1:work:run:r')`)
	})
}
