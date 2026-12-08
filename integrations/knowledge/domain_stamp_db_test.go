package knowledge

// domain_stamp_db_test.go -- the freshness stamp lands on a stored catalog
// row, through the real engine and the shipped DSL. domain_stamp_test.go
// proves the statements resolve without a database; this proves what they
// write, and what they must never write.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/id"
)

const conceptKnowledgeDomain = "v1:knowledge:knowledgeDomain"

// insertCatalogDomain writes a catalog row the way the catalog seeder of a
// product that declares createKnowledgeDomain would leave it. The engine ships
// no create mutation for this concept, so the fixture is a direct row.
func insertCatalogDomain(t *testing.T, f *seedFixture, domainId string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	_, err = f.db.ExecContext(context.Background(), `INSERT INTO "MemoryNodes" (id,concept,type,"createdBy","createdAt",payload,schema,metadata,provenance) VALUES ($1,$2,'object','test-domain-stamp',clock_timestamp(),$3::jsonb,'{"$id":"v1:knowledge:knowledgeDomain"}'::jsonb,'{}'::jsonb,'{}'::jsonb)`,
		id.BuildNodeId(conceptKnowledgeDomain, domainId), conceptKnowledgeDomain, string(raw))
	require.NoError(t, err)
}

func latestCatalogPayload(t *testing.T, f *seedFixture, domainId string) map[string]any {
	t.Helper()
	var raw []byte
	require.NoError(t, f.db.QueryRowContext(context.Background(), `SELECT payload FROM "MemoryNodes" WHERE concept=$1 AND id=$2 ORDER BY "createdAt" DESC LIMIT 1`,
		conceptKnowledgeDomain, id.BuildNodeId(conceptKnowledgeDomain, domainId)).Scan(&raw))
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// requireFreshStamp reads lastSeededAt the way the planner's refresh sweep
// does (refreshFacts, integrations/planner/refresh_cron.go): RFC3339, or the
// domain is due.
func requireFreshStamp(t *testing.T, payload map[string]any, notBefore time.Time) time.Time {
	t.Helper()
	text, _ := payload["lastSeededAt"].(string)
	stamp, err := time.Parse(time.RFC3339, text)
	require.NoError(t, err, "lastSeededAt must parse as RFC3339 or the refresh sweep reads the domain as due: %#v", payload["lastSeededAt"])
	require.False(t, stamp.Before(notBefore.Add(-time.Second)), "lastSeededAt %s predates the stamp", stamp)
	require.WithinDuration(t, time.Now(), stamp, 2*time.Minute)
	return stamp
}

func TestKnowledgeDomainStampLandsOnTheCatalogRowDB(t *testing.T) {
	f := newSeedReplicas(t)
	prefix := fmt.Sprintf("domain-stamp-%d", time.Now().UnixNano())
	seeded, refreshed, missing := prefix+"-seeded", prefix+"-refreshed", prefix+"-missing"
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept=$1 AND id LIKE $2`, conceptKnowledgeDomain, id.BuildNodeId(conceptKnowledgeDomain, prefix)+"%")
	})
	// An ordinary signed-in caller, as the seed and train workflows run.
	caller := auth.ContextWithUserActor(context.Background(), prefix)

	t.Run("TheSeederStampsTheTimeAndClearsStaleSignals", func(t *testing.T) {
		insertCatalogDomain(t, f, seeded, map[string]any{"name": "Seeded domain", "refreshCadenceDays": 90, "staleSignalCount": 4})
		before := time.Now()
		require.NoError(t, f.a.stampDomainSeeded(caller, seeded))
		row := latestCatalogPayload(t, f, seeded)
		requireFreshStamp(t, row, before)
		require.EqualValues(t, 0, row["staleSignalCount"])
		require.Equal(t, "Seeded domain", row["name"], "the stamp is a partial update; the rest of the row survives")
		require.EqualValues(t, 90, row["refreshCadenceDays"])
	})

	t.Run("TheTrainersRefreshStampsTheTimeAndClearsStaleSignals", func(t *testing.T) {
		old := time.Now().Add(-200 * 24 * time.Hour).UTC().Format(time.RFC3339)
		insertCatalogDomain(t, f, refreshed, map[string]any{"name": "Refreshed domain", "refreshCadenceDays": 90, "staleSignalCount": 5, "lastSeededAt": old})
		before := time.Now()
		f.a.resetStaleAfterRefresh(caller, refreshed)
		row := latestCatalogPayload(t, f, refreshed)
		requireFreshStamp(t, row, before)
		require.EqualValues(t, 0, row["staleSignalCount"])
	})

	t.Run("AStampNeverCreatesACatalogRow", func(t *testing.T) {
		// Creating catalog rows is the decision the knowledgeDomain header
		// keeps undeclared (createKnowledgeDomain); the update contract
		// refuses a row that does not exist.
		require.Error(t, f.a.stampDomainSeeded(caller, missing))
		var rows int
		require.NoError(t, f.db.QueryRowContext(context.Background(), `SELECT count(*) FROM "MemoryNodes" WHERE concept=$1 AND id=$2`,
			conceptKnowledgeDomain, id.BuildNodeId(conceptKnowledgeDomain, missing)).Scan(&rows))
		require.Zero(t, rows)
	})

	t.Run("AClientCannotCallTheStampDirectly", func(t *testing.T) {
		_, err := f.ea.Execute(caller, fmt.Sprintf(`mutation markKnowledgeDomainSeeded(domainId: %s)`, quoteString(seeded)))
		require.ErrorContains(t, err, "server-only")
	})
}
