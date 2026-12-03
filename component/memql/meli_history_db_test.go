package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

func TestMeliHistoryReportsExistingWorkWithoutCreatingASession(t *testing.T) {
	e := boundaryCast(t)
	db := e.database()
	ctx := clusterOwnerCtx("primary-owner")
	// This fixture shadows MemoryNodes in its own schema. Install the actual
	// projection and triggers there so its invalidated and ready paths both run.
	migration, err := os.ReadFile("../database/memory-nodes/migrations/20260926020000_work_run_heads.up.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	start := time.Date(2025, 1, 2, 6, 45, 0, 0, time.UTC) // Jan 1 in Phoenix
	stored := func(kind, id string, at time.Time, p map[string]any) {
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		n := memorynodes.MemoryNode{ID: kind + ":" + id, Concept: kind, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "history-fixture", Payload: raw, Schema: json.RawMessage("{}")}
		_, err = db.NewInsert().Model(&n).Exec(ctx)
		require.NoError(t, err)
	}
	for i := 0; i < 28; i++ {
		stored("v1:work:run", fmt.Sprintf("e%02d", i), start.Add(time.Hour), map[string]any{"automationName": "index", "triggeredBy": "schedule:clock", "status": "succeeded", "startedAt": start.Format(time.RFC3339Nano)})
	}
	stored("v1:work:run", "manual", start, map[string]any{"automationName": "manual", "triggeredBy": "manual:unknown", "status": "failed"})
	stored("v1:work:run", "foreign", start, map[string]any{"ownerUserId": userRef("primary-developer"), "status": "running"})
	stored("v1:work:run", "linked", start, map[string]any{"ownerUserId": userRef("primary-owner"), "status": "succeeded"})
	stored("v1:pipelines:run", "release", start, map[string]any{"ownerUserId": "primary-owner", "workRunId": "linked", "title": "Release", "queuedAt": start.Format(time.RFC3339Nano), "status": "completed"})
	stored("v1:work:goal", "old-goal", start, map[string]any{"ownerUserId": userRef("primary-owner"), "statement": "Review", "status": "open"})
	stored("v1:worker:activity", "receipt", start, map[string]any{"ownerUserId": userRef("primary-owner"), "label": "Machine work", "status": "running", "startedAt": "broken legacy value"})
	stored("v1:worker:activity", "moved", start, map[string]any{"ownerUserId": userRef("primary-owner"), "label": "Formerly mine"})
	stored("v1:worker:activity", "moved", start.Add(time.Minute), map[string]any{"ownerUserId": userRef("primary-developer"), "label": "Now belongs elsewhere"})
	stored("v1:os:askConversation", "ask", start, map[string]any{"ownerUserId": userRef("primary-owner"), "title": "Earlier Ask"})
	stored("v1:os:askConversation", "ask", start.AddDate(0, 1, 0), map[string]any{"ownerUserId": userRef("primary-owner"), "title": "Earlier Ask"})
	const zone = "America/Phoenix"
	page, err := e.ReadMeliHistory(ctx, zone, "2025/01/01", false, "")
	require.NoError(t, err)
	require.Len(t, page.Rows, 25)
	require.NotEmpty(t, page.Cursor)
	first := page
	page, err = e.ReadMeliHistory(ctx, zone, "2025/01/01", false, first.Cursor)
	require.NoError(t, err)
	require.Len(t, page.Rows, 7)
	require.Empty(t, page.Cursor)
	byKind := map[string]int{}
	seen := map[string]bool{}
	for _, row := range append(first.Rows, page.Rows...) {
		require.False(t, seen[row.ID])
		seen[row.ID] = true
		byKind[row.Kind]++
		if row.Kind == "platform" {
			require.Equal(t, "Cluster activity", row.Context)
			require.Empty(t, row.Run)
			require.Empty(t, row.Session)
		}
	}
	require.Equal(t, map[string]int{"platform": 28, "ask": 1, "worker": 1, "pipeline": 1, "goal": 1}, byKind)
	hours, err := e.ReadMeliHistory(ctx, zone, "2025/01/01", true, "")
	require.NoError(t, err)
	require.Equal(t, []MeliHistoryBucket{{Key: "23", Count: 32, Status: 1}}, hours.Buckets)
	years, err := e.ReadMeliHistory(ctx, zone, "", false, "")
	require.NoError(t, err)
	require.Contains(t, years.Buckets, MeliHistoryBucket{Key: "2025", Count: 32, Status: 1})
	_, err = e.ReadMeliHistory(ctx, "UTC", "2025/01/01", false, first.Cursor)
	require.ErrorIs(t, err, ErrMeliHistorySelection)
	_, err = e.ReadMeliHistory(ctx, zone, "2025/02/31", false, "")
	require.ErrorIs(t, err, ErrMeliHistorySelection)
	_, err = e.ReadMeliHistory(context.Background(), zone, "", false, "")
	require.ErrorIs(t, err, ErrMeliHistoryAccess)
	dev := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "primary-developer", Role: auth.RoleDeveloper})
	var progress map[string]any
	for i := 0; i < 5; i++ {
		var data []byte
		require.NoError(t, db.QueryRowContext(ctx, "SELECT refresh_work_run_heads(1000)").Scan(&data))
		require.NoError(t, json.Unmarshal(data, &progress))
		if progress["ready"] == true {
			break
		}
	}
	require.Equal(t, true, progress["ready"])
	indexed, err := e.ReadMeliHistory(ctx, zone, "2025/01/01", true, "")
	require.NoError(t, err)
	require.Equal(t, hours, indexed)
	other, err := e.ReadMeliHistory(dev, zone, "2025/01/01", false, "")
	require.NoError(t, err)
	for _, row := range other.Rows {
		require.NotEqual(t, "platform", row.Kind)
		require.NotContains(t, seen, row.ID)
	}
	_, err = e.ReadMeliHistory(dev, zone, "2025/01/01", false, first.Cursor)
	require.ErrorIs(t, err, ErrMeliHistorySelection)
}
