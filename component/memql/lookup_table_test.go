package memql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// EVERY LOOKUP IS AN INDEX OR A KEY FOR EACH OF ITS CONCEPTS, NEVER HALF OF
// EACH, AND EVERY KEY IS A LOOKUP. lookupPlace decides one place per read from
// the lookups its drivers name, so a concept served both ways would have no
// place; and a key no lookup names is a table the planner never reads.
func TestEveryLookupIsAnIndexOrKeysForEachConcept(t *testing.T) {
	indexed := map[string]bool{}
	keyed := map[string]bool{}
	named := map[int16]bool{}
	var indexOnly []string
	for _, lookup := range payloadLookups {
		withKey := 0
		for _, concept := range lookup.concepts {
			if key, ok := memorynodes.LookupKeyFor(concept, lookup.field, lookupEqualities(lookup.partial)); ok {
				withKey++
				named[key] = true
				keyed[concept] = true
			} else {
				indexed[concept] = true
			}
		}
		switch withKey {
		case 0:
			indexOnly = append(indexOnly, lookup.index)
		case len(lookup.concepts):
		default:
			t.Errorf("lookup %s has a key for %d of its %d concepts: a lookup is an index or keys, never both", lookup.index, withKey, len(lookup.concepts))
		}
	}
	require.ElementsMatch(t, []string{"memory_nodes_work_journal_lookup_idx", "memory_nodes_auth_session_hash_lookup_idx"}, indexOnly,
		"exactly the two lookups whose readers need an exact answer stay indexes")
	for concept := range indexed {
		require.False(t, keyed[concept], "%s is served by an index and by keys", concept)
	}
	for _, k := range memorynodes.LookupKeys {
		require.True(t, named[k.Key], "key %d (%s) serves no lookup of payloadLookups", k.Key, k.Name)
	}
}

// latestScanKeysWith renders latestScanKeys for expr on an engine whose copy of
// the lookup table's switch is state.
func latestScanKeysWith(t *testing.T, state *memorynodes.LookupTableState, expr ExpressionNode, asOf *time.Time) string {
	t.Helper()
	e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())}
	e.SetLookupTableState(state)
	keys := e.latestScanKeys(context.Background(), expr, asOf)
	require.NotNil(t, keys, "a concept-bound read still enumerates its latest keys")
	return keys.String()
}

// WHERE A LOOKUP READS, ON EACH SIDE OF THE SWITCH. Before it, the index, as
// before the table existed. After it, the table for a ready key, one range of
// (key, value) per term, intersected when two terms of the finest grain are
// served; and nowhere for a key being refilled. The two lookups that stay
// indexes read them on both sides.
func TestLatestScanKeysReadTheTableOnceTheSwitchIsOn(t *testing.T) {
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }
	recipient := and(irConceptEq("v1:campaigns:recipient"), irPayloadCmp("emailDigest", OpEq, "d1"))
	on := allLookupKeysReady()

	before := latestScanKeysWith(t, nil, recipient, nil)
	require.Contains(t, before, `((payload->>'emailDigest') = 'd1')`, "before the switch a lookup reads its index")
	require.NotContains(t, before, "memory_lookup")

	after := latestScanKeysWith(t, on, recipient, nil)
	require.Contains(t, after, `SELECT DISTINCT "id" FROM memory_lookup WHERE (key = 8) AND (value = 'd1')`)
	require.NotContains(t, after, "(payload->>", "with the switch on no lookup reads an index")
	require.Contains(t, after, `CROSS JOIN LATERAL (SELECT id, "createdAt" FROM "MemoryNodes" WHERE concept = 'v1:campaigns:recipient' AND id = lookup.id`,
		"each candidate is read again at its latest version, as through the index")

	members := latestScanKeysWith(t, on, and(irConceptEq("v1:campaigns:recipient"), irPayloadCmp("emailDigest", OpIn, []any{"d1", "d2"})), nil)
	require.Contains(t, members, `(value IN ('d1', 'd2'))`)

	asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	historical := latestScanKeysWith(t, on, recipient, &asOf)
	require.Contains(t, historical, `(created_at <= '2026-03-01 00:00:00+00:00')`, "the table's range stops at asOf")
	require.Contains(t, historical, `AND "createdAt" <= '2026-03-01 00:00:00+00:00'`, "and so does the latest-version probe")

	room := irConceptEq("v1:calls:room")
	both := latestScanKeysWith(t, on, and(and(room, irPayloadCmp("keyId", OpEq, "v1:calls:key:k")), irPayloadCmp("guestDigest", OpEq, "g")), nil)
	require.Contains(t, both, `(key = 28) AND (value = 'v1:calls:key:k')`)
	require.Contains(t, both, `INTERSECT`)
	require.Contains(t, both, `(key = 22) AND (value = 'g')`)

	// A key's condition is part of the key: the open rooms of a server read
	// key 30 and spell out no status.
	specs := newSpecRegistry()
	require.NoError(t, specs.add(&Spec{Name: "isOpen", Kind: SpecKindRow, Expr: irPayloadCmp("status", OpEq, "open")}))
	e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New()), specs: specs}
	e.SetLookupTableState(on)
	open := e.latestScanKeys(context.Background(), and(and(room, irPayloadCmp("mediaServerId", OpEq, "v1:calls:mediaServer:m1")), &SpecReferenceExpression{Name: "isOpen"}), nil).String()
	require.Contains(t, open, `(key = 30) AND (value = 'v1:calls:mediaServer:m1')`)
	require.NotContains(t, open, `'open'`)

	refilling := allLookupKeysReady()
	refilling.Ready[8] = false
	nowhere := latestScanKeysWith(t, refilling, recipient, nil)
	require.NotContains(t, nowhere, "memory_lookup", "a key being refilled is not read")
	require.NotContains(t, nowhere, "payload", "and its index, which may be gone, is not read either: the read enumerates the concept")

	journal := and(irConceptEq("v1:work:step"), irPayloadCmp("runId", OpEq, "v1:work:run:r"))
	for _, state := range []*memorynodes.LookupTableState{nil, on} {
		keys := latestScanKeysWith(t, state, journal, nil)
		require.Contains(t, keys, `((payload->>'runId') = 'v1:work:run:r')`, "the work journal reads its index on both sides of the switch")
		require.False(t, strings.Contains(keys, "memory_lookup"))
	}
}

// A DEPLOYABLE'S WORK READ STARTS FROM ITS DESTINATION WHEN NOTHING FINER DOES,
// AND ONLY THROUGH A READY KEY (scanDrivers, workScopeDriver). The run owner is
// a coarse term, so past the switch a deployable's run feed starts from the
// destination's key and is not walked. Before the switch, while the key fills,
// and in MemQL OS, the read keeps the plan it had; a fine term keeps the read,
// and the destination is decided on what it finds. The db-gated
// TestWorkRunReadsDoNotScanTheOwnersHistory measures the rows and the cost.
func TestADeployablesWorkReadStartsFromItsDestination(t *testing.T) {
	const owner = "v1:identity:user:owner"
	const destination = "site:canvas:production"
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }
	or := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalOr, Left: l, Right: r} }
	ownerTerm := irPayloadCmp("ownerUserId", OpEq, owner)
	clusterOwner := &ComparisonExpression{Field: irActorField("isClusterOwner"), Operator: OpEq, Value: true}
	// The owner tier's injected term, as the owner-scoped reads carry it.
	feed := and(and(irConceptEq("v1:work:run"), ownerTerm), or(ownerTerm, clusterOwner))
	memqlOS := nonClusterOwnerCtx(owner)
	access, ok := auth.AccessFromContext(memqlOS)
	require.True(t, ok)
	scoped := *access
	scoped.WorkScope = destination
	deployable := auth.ContextWithAccessAsGiven(memqlOS, &scoped)

	scopeKey, ok := memorynodes.LookupKeyFor("v1:work:run", "workScope", nil)
	require.True(t, ok, "a run's destination is a key of the lookup table")
	ownerKey, ok := memorynodes.LookupKeyFor("v1:work:run", "ownerUserId", nil)
	require.True(t, ok)
	goalKey, ok := memorynodes.LookupKeyFor("v1:work:run", "goalId", nil)
	require.True(t, ok)
	fromDestination := fmt.Sprintf(`SELECT DISTINCT "id" FROM memory_lookup WHERE (key = %d) AND (value = '%s')`, scopeKey, destination)
	destinationKey := fmt.Sprintf("(key = %d)", scopeKey)
	filling := allLookupKeysReady()
	filling.Ready[scopeKey] = false

	// plan reports whether the read is walked and renders its latest-key scan,
	// on an engine whose copy of the lookup table's state is state.
	plan := func(t *testing.T, state *memorynodes.LookupTableState, ctx context.Context, expr ExpressionNode) (bool, string) {
		t.Helper()
		e := &MemQLEngine{db: bun.NewDB(sql.OpenDB(pgdriver.NewConnector()), pgdialect.New())}
		e.SetLookupTableState(state)
		scan := e.latestScanKeys(ctx, expr, nil)
		require.NotNil(t, scan, "a concept-bound read still enumerates its latest keys")
		return e.latestScanWalk(ctx, expr, nil, nil) != nil, scan.String()
	}

	t.Run("past the switch a deployable's feed starts from its destination", func(t *testing.T) {
		walks, keys := plan(t, allLookupKeysReady(), deployable, feed)
		require.False(t, walks, "the walk passes the owner's versions in every destination")
		require.Contains(t, keys, fromDestination)
		require.NotContains(t, keys, fmt.Sprintf("(key = %d)", ownerKey), "the owner, a coarse term, is not read beside the destination")
		require.NotContains(t, keys, "(payload->>", "nothing reads an index")
	})
	t.Run("while the key fills the feed walks as it did", func(t *testing.T) {
		walks, keys := plan(t, filling, deployable, feed)
		require.True(t, walks)
		require.NotContains(t, keys, destinationKey)
	})
	t.Run("before the switch the feed walks as it did", func(t *testing.T) {
		walks, keys := plan(t, nil, deployable, feed)
		require.True(t, walks)
		require.NotContains(t, keys, "memory_lookup", "the key has no index, and its index form would read every version's payload")
	})
	t.Run("MemQL OS writes no destination and starts from none", func(t *testing.T) {
		walks, keys := plan(t, allLookupKeysReady(), memqlOS, feed)
		require.True(t, walks)
		require.NotContains(t, keys, destinationKey)
	})
	t.Run("a finer term starts the read and the destination is decided on what it finds", func(t *testing.T) {
		walks, keys := plan(t, allLookupKeysReady(), deployable, and(feed, irPayloadCmp("goalId", OpEq, "v1:work:goal:g")))
		require.False(t, walks)
		require.Contains(t, keys, fmt.Sprintf("(key = %d) AND (value = 'v1:work:goal:g')", goalKey))
		require.NotContains(t, keys, destinationKey, "intersected beside a goal, the destination's range would be read in full")
	})
	t.Run("a kind whose destination is no key keeps its plan", func(t *testing.T) {
		walks, keys := plan(t, allLookupKeysReady(), deployable, and(irConceptEq("v1:work:step"), irPayloadCmp("runId", OpEq, "v1:work:run:r")))
		require.False(t, walks)
		require.Contains(t, keys, `((payload->>'runId') = 'v1:work:run:r')`, "the work journal reads its index")
		require.NotContains(t, keys, "memory_lookup")
		_, keys = plan(t, allLookupKeysReady(), deployable, and(irConceptEq("v1:work:goal"), ownerTerm))
		require.NotContains(t, keys, "memory_lookup", "a goal read by its owner enumerates the concept, as in MemQL OS")
	})
}
