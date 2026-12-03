package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

func TestMeliHistoryFollowsTheGoalAcrossItsRunsAndVersions(t *testing.T) {
	e := boundaryCast(t)
	db := e.database()
	ctx := clusterOwnerCtx("primary-owner")
	const zone = "America/Phoenix"
	owner, other := userRef("primary-owner"), userRef("primary-developer")
	start := time.Date(2025, 1, 2, 6, 45, 0, 0, time.UTC) // Jan 1 in Phoenix
	const day = "2025/01/01"
	stored := func(kind, id string, at time.Time, p map[string]any) {
		t.Helper()
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		n := memorynodes.MemoryNode{ID: kind + ":" + id, Concept: kind, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "history-fixture", Payload: raw, Schema: json.RawMessage("{}")}
		_, err = db.NewInsert().Model(&n).Exec(ctx)
		require.NoError(t, err)
	}
	goal := func(id, statement, origin, via, state, who string, at time.Time, fields map[string]any) {
		p := map[string]any{"ownerUserId": who, "statement": statement, "requestedVia": via, "origin": origin, "status": state}
		for k, v := range fields {
			p[k] = v
		}
		stored("v1:work:goal", id, at, p)
	}
	run := func(id, goalID, state, who string, at time.Time, fields map[string]any) {
		p := map[string]any{"ownerUserId": who, "goalId": goalID, "status": state}
		for k, v := range fields {
			p[k] = v
		}
		stored("v1:work:run", id, at, p)
	}
	read := func(path string, hours bool, cursor string) MeliHistoryPage {
		t.Helper()
		p, err := e.ReadMeliHistory(ctx, zone, path, hours, cursor)
		require.NoError(t, err)
		require.Equal(t, "goal", p.Unit)
		return p
	}
	goals := func() map[string]MeliHistoryRow {
		t.Helper()
		result := map[string]MeliHistoryRow{}
		for _, r := range read(day, false, "").Rows {
			require.Equal(t, "goal", r.Kind)
			require.NotContains(t, result, r.ID)
			result[BareShortId(r.ID)] = r
		}
		return result
	}

	// Source and linkage matter more than labels. These are all real stored
	// records, including internal work-goal rows written as the human owner.
	for _, kind := range []string{"v1:os:askConversation", "v1:work:step", "v1:work:approval", "v1:work:modelCall", "v1:worker:activity", "v1:pipelines:run"} {
		stored(kind, "receipt", start, map[string]any{"ownerUserId": owner, "status": "failed", "goalId": "release"})
	}
	run("maintenance", "", "failed", "", start, map[string]any{"triggeredBy": "schedule:clock"})
	run("personal-orphan", "", "running", owner, start, nil)
	goal("visitor", "Borrowed work", "user", "api", "open", owner, start, map[string]any{"routing": map[string]any{"forVisitor": true}})
	goal("delegated", "Pending child", "user", "ask", "open", owner, start, map[string]any{"parentRunId": "v1:work:run:parent"})
	goal("pipeline", "Maintenance", "system", "pipeline", "open", owner, start, nil)
	goal("recording", "Recording", "system", "api", "open", owner, start, nil)
	goal("internal", "Discussion", "user", "ask", "open", owner, start, nil)
	run("discussion", "internal", "running", owner, start, map[string]any{"parentRunId": "root"})
	goal("knowledge", "Background refresh", "user", "api", "open", owner, start, nil)
	run("cadence", "knowledge", "running", owner, start, map[string]any{"triggeredBy": "refresh.cadence"})
	goal("nested-change", "Child proposal", "user", "pipeline", "open", owner, start, nil)
	run("child-proposal", "nested-change", "running", owner, start, map[string]any{"triggeredBy": "repository-change", "input": map[string]any{"parentRequestId": "root"}})
	goal("weekly", "Research", "user", "api", "open", owner, start, nil)
	run("cron", "weekly", "running", owner, start, map[string]any{"triggeredBy": "catalog.weekly"})
	run("cron-fork", "weekly", "running", owner, start.Add(time.Minute), map[string]any{"mode": "fork"})
	goal("agent", "Internal task", "user", "agent", "open", owner, start, nil)
	run("agent-child", "agent", "running", owner, start, map[string]any{"triggeredBy": "agent.dsl"})
	goal("moved", "Formerly mine", "user", "ask", "open", owner, start, nil)
	goal("moved", "Transferred", "user", "ask", "open", other, start.Add(time.Hour), nil)
	require.Empty(t, read("", false, "").Buckets)

	goal("release", "Check release", "user", "ask", "open", owner, start, nil)
	goal("release", "Verify the change", "user", "ask", "active", owner, start.AddDate(0, 1, 0), nil)
	run("attempt-1", "v1:work:goal:release", "failed", owner, start, nil)
	run("attempt-2", "release", "running", "primary-owner", start.Add(time.Minute), map[string]any{"title": "Verify the revised release"})
	run("nested", "release", "failed", owner, start.Add(time.Hour), map[string]any{"parentRunId": "attempt-2"})
	run("replay", "release", "waiting", owner, start.Add(2*time.Hour), map[string]any{"mode": "replay", "waitingOn": map[string]any{"kind": "approval"}})
	run("transferred", "release", "waiting", owner, start, map[string]any{"waitingOn": map[string]any{"kind": "approval"}})
	run("transferred", "release", "waiting", other, start.Add(time.Second), nil)
	leaf := goals()["release"]
	require.Equal(t, "v1:work:run:attempt-2", leaf.Run)
	require.Equal(t, "Verify the revised release", leaf.Name)
	require.Equal(t, "running", leaf.State)
	require.Equal(t, 1, leaf.Status)
	require.True(t, start.Equal(leaf.Date))
	require.Equal(t, []MeliHistoryBucket{{Key: "23", Count: 1, Status: 1}}, read(day, true, "").Buckets)
	require.Equal(t, []MeliHistoryBucket{{Key: "2025", Count: 1, Status: 1}}, read("", false, "").Buckets)
	require.Empty(t, read("2025/02", false, "").Buckets)
	for i, tc := range []struct {
		state, waiting, want string
		status               int
	}{
		{"waiting", "retry", "waiting", 1}, {"waiting", "feedback", "awaiting_feedback", 2}, {"waiting", "approval", "awaiting_approval", 2}, {"succeeded", "", "ready_for_review", 2},
	} {
		run("attempt-2", "release", tc.state, owner, start.Add(time.Duration(3+i)*time.Hour), map[string]any{"waitingOn": map[string]any{"kind": tc.waiting}})
		r := goals()["release"]
		require.Equal(t, tc.want, r.State)
		require.Equal(t, tc.status, r.Status)
		require.Equal(t, r.Status, read("", false, "").Buckets[0].Status)
	}
	goal("release", "Accepted the partial work", "user", "ask", "closed", owner, start.AddDate(0, 2, 0), map[string]any{"acceptance": map[string]any{"runId": "attempt-1"}})
	leaf = goals()["release"]
	require.Equal(t, "accepted", leaf.State)
	require.Equal(t, "v1:work:run:attempt-1", leaf.Run)
	require.Equal(t, 0, leaf.Status)
	goal("release", "Continued by the owner", "user", "ask", "active", owner, start.AddDate(0, 3, 0), nil)
	run("attempt-2", "release", "running", owner, start.AddDate(0, 3, 0), nil)
	require.Equal(t, "running", goals()["release"].State)
	goal("release", "Stopped", "user", "ask", "closed", owner, start.AddDate(0, 4, 0), nil)
	require.Equal(t, "closed", goals()["release"].State)

	goal("change", "Review requested repository change", "user", "pipeline", "open", owner, start, nil)
	run("proposal", "change", "waiting", owner, start, map[string]any{"triggeredBy": "repository-change", "waitingOn": map[string]any{"kind": "approval"}})
	require.Equal(t, "awaiting_approval", goals()["change"].State)
	goal("queued", "Create a work item named Fleet inventory check. Report which machines are online.", "user", "nexus", "open", owner, start, nil)
	goal("standing", "Recurring goal", "responsibility", "responsibility", "active", owner, start, nil)
	goal("approved", "Training", "user", "api", "active", owner, start, nil)
	run("training", "approved", "running", owner, start, map[string]any{"triggeredBy": "user.approved"})
	goal("legacy", "Retained goal", "", "", "open", "primary-owner", start, nil)
	require.Equal(t, "", goals()["queued"].Run)
	require.Equal(t, "Fleet inventory check", goals()["queued"].Name)
	run("inventory", "queued", "failed", owner, start, nil)
	require.Equal(t, "Fleet inventory check", goals()["queued"].Name)
	require.Len(t, goals(), 6)

	for i := 0; i < 23; i++ {
		goal(fmt.Sprintf("e%02d", i), "Another goal", "user", "api", "open", owner, start, nil)
	}
	first := read(day, false, "")
	require.Len(t, first.Rows, 25)
	require.NotEmpty(t, first.Cursor)
	second := read(day, false, first.Cursor)
	require.Len(t, second.Rows, 4)
	require.Empty(t, second.Cursor)
	seen := map[string]bool{}
	for _, r := range append(first.Rows, second.Rows...) {
		require.False(t, seen[r.ID])
		seen[r.ID] = true
	}
	require.Equal(t, len(seen), read("", false, "").Buckets[0].Count)

	dev := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "primary-developer", Role: auth.RoleDeveloper})
	foreign, err := e.ReadMeliHistory(dev, zone, day, false, "")
	require.NoError(t, err)
	for _, row := range foreign.Rows {
		require.NotContains(t, seen, row.ID)
	}
	_, err = e.ReadMeliHistory(dev, zone, day, false, first.Cursor)
	require.ErrorIs(t, err, ErrMeliHistorySelection)
	_, err = e.ReadMeliHistory(ctx, "UTC", day, false, first.Cursor)
	require.ErrorIs(t, err, ErrMeliHistorySelection)
	_, err = e.ReadMeliHistory(ctx, zone, "2025/02/31", false, "")
	require.ErrorIs(t, err, ErrMeliHistorySelection)
	_, err = e.ReadMeliHistory(context.Background(), zone, "", false, "")
	require.ErrorIs(t, err, ErrMeliHistoryAccess)
}

func TestMeliHiveCellIndexAndGoalLookupUseTheSameScope(t *testing.T) {
	e := boundaryCast(t)
	db := e.database()
	ctx := clusterOwnerCtx("primary-owner")
	const day = "2026/03/19"
	const count = 517
	_, err := db.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
		SELECT 'v1:work:goal:test-'||n,'v1:work:goal','2026-03-19 18:00+00','fixture','{}',jsonb_build_object(
		'ownerUserId',?::text,'statement','Check '||n,'origin','user','status','open','requestedVia','ask')
		FROM generate_series(1,?) n`, userRef("primary-owner"), count)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
		SELECT 'v1:work:run:test-'||n,'v1:work:run','2026-03-19 18:00+00','fixture','{}',jsonb_build_object(
		'goalId','test-'||n,'ownerUserId',?::text,'status','running','mode','live','triggeredBy','manual')
		FROM generate_series(1,?) n`, userRef("primary-owner"), count)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `ANALYZE "MemoryNodes"`)
	require.NoError(t, err)
	index := MeliHistoryQuery{Zone: "UTC", View: "cells"}
	p, err := e.QueryMeliHistory(ctx, index)
	require.NoError(t, err)
	require.Len(t, p.Cells, 512)
	require.Empty(t, p.Rows)
	require.NotEmpty(t, p.Cursor)
	wire, err := json.Marshal(p.Cells[0])
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(wire, &fields))
	require.Len(t, fields, 3)
	require.Equal(t, "2026", fields["group"])
	require.Equal(t, float64(1), fields["status"])
	summaries, err := e.QueryMeliHistory(ctx, MeliHistoryQuery{View: "goals", Path: day, Zone: "UTC"})
	require.NoError(t, err)
	require.Len(t, summaries.Rows, 25)
	for i, r := range summaries.Rows {
		require.Equal(t, p.Cells[i].ID, r.ID)
		require.Equal(t, p.Cells[i].Status, r.Status)
	}
	index.Cursor = p.Cursor
	next, err := e.QueryMeliHistory(ctx, index)
	require.NoError(t, err)
	require.Len(t, next.Cells, 5)
	require.Empty(t, next.Cursor)
	seen := map[string]bool{}
	for _, cell := range append(p.Cells, next.Cells...) {
		require.Equal(t, "2026", cell.Group)
		require.False(t, seen[cell.ID])
		seen[cell.ID] = true
	}
	id := next.Cells[0].ID
	detail := MeliHistoryQuery{Zone: "UTC", Path: day, Goal: id}
	p, err = e.QueryMeliHistory(ctx, detail)
	require.NoError(t, err)
	require.Len(t, p.Rows, 1)
	require.Equal(t, id, p.Rows[0].ID)
	require.NotEmpty(t, p.Rows[0].Run)
	developer := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "primary-developer", Role: auth.RoleDeveloper})
	p, err = e.QueryMeliHistory(developer, detail)
	require.NoError(t, err)
	require.Empty(t, p.Rows)
	detail.Path = "2026/03/20"
	p, err = e.QueryMeliHistory(ctx, detail)
	require.NoError(t, err)
	require.Empty(t, p.Rows)
	index.View = "goals"
	_, err = e.QueryMeliHistory(ctx, index)
	require.ErrorIs(t, err, ErrMeliHistorySelection)
}

func TestMeliHiveCellGroupUsesTheNextLocalInterval(t *testing.T) {
	e := boundaryCast(t)
	ctx := clusterOwnerCtx("primary-owner")
	for id, at := range map[string]string{
		"year-before": "2026-01-01 07:59:59+00",
		"year-after":  "2026-01-01 08:00:00+00",
		"daylight":    "2026-11-01 08:30:00+00",
		"standard":    "2026-11-01 09:30:00+00",
	} {
		_, err := e.database().ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
			VALUES (?, 'v1:work:goal', ?::timestamptz, 'fixture','{}',
					jsonb_build_object('ownerUserId',?::text,'statement',?::text,'origin','user','status','open','requestedVia','ask'))`,
			"v1:work:goal:"+id, at, userRef("primary-owner"), id)
		require.NoError(t, err)
	}
	groups := func(path, zone string) map[string]string {
		t.Helper()
		page, err := e.QueryMeliHistory(ctx, MeliHistoryQuery{Path: path, Zone: zone, View: "cells"})
		require.NoError(t, err)
		got := map[string]string{}
		for _, cell := range page.Cells {
			got[BareShortId(cell.ID)] = cell.Group
			wire, err := json.Marshal(cell)
			require.NoError(t, err)
			if cell.Group == "" {
				require.NotContains(t, string(wire), `"group"`)
			}
		}
		return got
	}
	const zone = "America/Los_Angeles"
	require.Equal(t, "2025", groups("", zone)["year-before"])
	require.Equal(t, "2026", groups("", "UTC")["year-before"])
	require.Equal(t, "2026", groups("", zone)["year-after"])
	require.Equal(t, map[string]string{"year-before": "2025/12"}, groups("2025", zone))
	require.Equal(t, map[string]string{"year-before": "2025/12/31"}, groups("2025/12", zone))
	require.Equal(t, map[string]string{"year-before": "2025/12/31/23"}, groups("2025/12/31", zone))
	require.Equal(t, map[string]string{"daylight": "2026/11/01/01", "standard": "2026/11/01/01"}, groups("2026/11/01", zone))
	require.Equal(t, map[string]string{"daylight": "", "standard": ""}, groups("2026/11/01/01", zone))
}
