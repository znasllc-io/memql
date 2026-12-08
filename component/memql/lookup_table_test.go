package memql

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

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
	keys := e.latestScanKeys(expr, asOf)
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

	for _, value := range []bool{false, true} {
		pending := latestScanKeysWith(t, on, and(irConceptEq("v1:calls:phoneRecord"), irPayloadCmp("workPending", OpEq, value)), nil)
		require.Contains(t, pending, fmt.Sprintf("(key = 39) AND (value = '%t')", value))
	}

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
	open := e.latestScanKeys(and(and(room, irPayloadCmp("mediaServerId", OpEq, "v1:calls:mediaServer:m1")), &SpecReferenceExpression{Name: "isOpen"}), nil).String()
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
