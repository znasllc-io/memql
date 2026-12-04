//go:build utcp

package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

func TestMeliDailyWorkRegistry(t *testing.T) {
	engine, db := workTemplateDBEngineAndDB(t)
	gate, err := database.NewGatePool(dbtest.DSN(), 4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Close() })
	store := meliWorkStore{db.DB, gate, engine}
	owner := "meli-work-" + id.NewShortId()
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: owner, Role: auth.RoleOwner})
	ctx = auth.ContextWithToken(ctx, &auth.TokenInfo{Subject: owner})
	t.Cleanup(func() {
		_, _ = db.DB.Exec(`DELETE FROM memql_meli_surface_work WHERE owner_id=$1`, owner)
		_, _ = db.DB.Exec(`DELETE FROM "MemoryNodes" WHERE payload->>'ownerUserId' IN ($1,'v1:identity:user:'||$1)`, owner)
	})
	zone := "America/New_York"
	start := time.Date(2026, 11, 1, 4, 15, 0, 0, time.UTC) // the 25-hour fall-back day
	const n = 5
	results := make([]meliSurfaceSession, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = store.open(ctx, owner, "alpha", "settings", zone, "", start)
		}(i)
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
		require.Equal(t, results[0], results[i])
	}
	first := results[0]
	require.Equal(t, "2026-11-01", first.Day)
	require.NotEmpty(t, first.ConversationID)
	other, err := store.open(ctx, owner, "alpha", "settings", zone, "", start.Add(24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, first, other)
	after, err := store.open(ctx, owner, "alpha", "settings", zone, "", start.Add(25*time.Hour))
	require.NoError(t, err)
	require.NotEqual(t, first.GoalID, after.GoalID)
	apps, err := store.open(ctx, owner, "alpha", "apps", zone, "", start)
	require.NoError(t, err)
	require.NotEqual(t, first.GoalID, apps.GoalID)
	b, err := store.open(ctx, owner, "beta", "settings", zone, "", start)
	require.NoError(t, err)
	require.NotEqual(t, first.ConversationID, b.ConversationID)
	for _, scope := range []string{"beta", "not a scope"} {
		_, err := store.open(ctx, owner, scope, "settings", zone, first.GoalID, start)
		require.ErrorIs(t, err, sql.ErrNoRows)
	}
	_, err = store.open(ctx, owner, "alpha", "apps", zone, first.GoalID, start)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = store.open(ctx, "different-person", "alpha", "settings", zone, first.GoalID, start)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = store.open(ctx, owner, "alpha", "settings", "Local", "", start)
	require.ErrorIs(t, err, errMeliWorkInput)
	pending, err := engine.QueryMeliHistory(ctx, memql.MeliHistoryQuery{Zone: zone, Goal: first.GoalID, AccountScope: "alpha"})
	require.NoError(t, err)
	require.Len(t, pending.Rows, 1)
	require.Equal(t, "running", pending.Rows[0].State)
	require.Equal(t, "Settings", pending.Rows[0].Name)
	require.Equal(t, "settings", pending.Rows[0].Surface)
	cells, err := engine.QueryMeliHistory(ctx, memql.MeliHistoryQuery{Zone: zone, View: "cells", Path: "2026/11/01", AccountScope: "alpha"})
	require.NoError(t, err)
	cellTypes := map[string]string{}
	for _, cell := range cells.Cells {
		cellTypes[cell.ID] = cell.Surface
	}
	require.Equal(t, map[string]string{first.GoalID: "settings", apps.GoalID: "apps"}, cellTypes)
	shape := contourDigest([]byte("settings"))
	require.NoError(t, store.finish(ctx, owner, "alpha", first.GoalID, shape, "saved"))
	require.NoError(t, store.finish(ctx, owner, "alpha", first.GoalID, shape, "fleet"))
	var source, state string
	var runs, steps int
	require.NoError(t, db.DB.QueryRow(`SELECT source FROM memql_meli_surface_work WHERE goal_id=$1`, first.GoalID).Scan(&source))
	require.Equal(t, "saved", source)
	require.NoError(t, db.DB.QueryRow(`SELECT payload->>'status' FROM "MemoryNodes" WHERE concept='v1:work:run' AND payload->>'goalId' IN ($1,$2) ORDER BY "createdAt" DESC LIMIT 1`, first.GoalID, memql.BareShortId(first.GoalID)).Scan(&state))
	require.Equal(t, "succeeded", state)
	require.NoError(t, db.DB.QueryRow(`SELECT count(DISTINCT id) FROM "MemoryNodes" WHERE concept='v1:work:run' AND payload->>'goalId' IN ($1,$2)`, first.GoalID, memql.BareShortId(first.GoalID)).Scan(&runs))
	require.Equal(t, 1, runs)
	require.NoError(t, db.DB.QueryRow(`SELECT count(DISTINCT id) FROM "MemoryNodes" WHERE concept='v1:work:step' AND payload#>>'{result,source}'='saved' AND payload->>'ownerUserId' IN ($1,'v1:identity:user:'||$1)`, owner).Scan(&steps))
	require.Equal(t, 1, steps)
	rail := []byte(`{"groups":[{"query":"","start":0},{"query":"","start":0,"destination":"workspace","after":{"group":"search-0","start":0}}],"active":1}`)
	saved, code, err := store.putRail(ctx, owner, "alpha", "settings", first.GoalID, 0, rail)
	require.NoError(t, err)
	require.Equal(t, 200, code)
	conflict, code, err := store.putRail(ctx, owner, "alpha", "settings", first.GoalID, 0, rail)
	require.NoError(t, err)
	require.Equal(t, 409, code)
	require.Equal(t, saved, conflict)
	reopened, err := store.open(ctx, owner, "alpha", "settings", zone, first.GoalID, start.AddDate(0, 1, 0))
	require.NoError(t, err)
	require.Equal(t, saved, reopened.meliRailState)
	page, err := engine.QueryMeliHistory(ctx, memql.MeliHistoryQuery{Zone: zone, View: "goals", AccountScope: "alpha"})
	require.NoError(t, err)
	matching := map[string]memql.MeliHistoryRow{}
	for _, row := range page.Rows {
		matching[row.ID] = row
	}
	require.Equal(t, "settings", matching[first.GoalID].Surface)
	require.Equal(t, "succeeded", matching[first.GoalID].State)
	require.Equal(t, "apps", matching[apps.GoalID].Surface)
	require.NotContains(t, matching, b.GoalID)
}

func TestMeliDailyWorkValidatesDirectoryRail(t *testing.T) {
	for _, tc := range []struct {
		surface, body string
		ok            bool
	}{
		{"settings", `{"groups":[{"query":"","start":0},{"query":"","start":0,"destination":"workspace","after":{"group":"search-0/layout-2","start":0}}],"active":1}`, true},
		{"settings", `{"groups":[{"query":"","start":0},{"query":"","start":0,"destination":"workspace","after":{"group":"search-0/layout-b9000000-2681-457c-bcf3-5b0000000001","start":2}}],"active":1}`, true},
		{"apps", `{"groups":[{"query":"","start":0},{"query":"","start":0,"destination":"workspace"}],"active":1}`, false},
		{"apps", `{"groups":[{"query":"","start":0},{"query":"test","start":0,"limit":25}],"active":1}`, false},
		{"settings", `{"groups":[{"query":"","start":0},{"query":"test","start":0,"root":2}],"active":1}`, false},
		{"settings", `{"groups":[{"query":"test"}],"active":0}`, false},
	} {
		var rail meliDirectoryRail
		require.NoError(t, json.Unmarshal([]byte(tc.body), &rail))
		require.Equal(t, tc.ok, rail.valid(tc.surface))
	}
}

func TestMeliDailyWorkLayoutStop(t *testing.T) {
	engine, db := workTemplateDBEngineAndDB(t)
	gate, err := database.NewGatePool(dbtest.DSN(), 4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Close() })
	owner := "meli-layout-stop-" + id.NewShortId()
	app := newAppWithDB(db, nil)
	app.engine = engine
	mux := http.NewServeMux()
	app.registerMeliRoutes(mux)
	provider := &meliLayoutTestProvider{t: t, owner: owner, answer: settingsLayoutAnswer()}
	engine.SetAIResolver(provider)
	ctx := auth.ContextWithToken(auth.ContextWithAccess(t.Context(), &auth.AccessContext{UserId: owner, Role: auth.RoleOwner}), &auth.TokenInfo{Subject: owner})
	actor := func(user, account string) context.Context {
		c := auth.ContextWithCallAccount(t.Context(), "my-account")
		return verifier.AttachToContext(c, &verifier.VerifiedClaims{
			UserId: user, SessionId: "interactive", Class: verifier.ClassUser, Source: verifier.SourceJWT,
			Partitions: map[string]string{"account": account},
			ClaimsMap:  map[string]any{"sub": user, "role": "reader", "class": verifier.ClassUser},
		})
	}
	authorized := actor(owner, "alpha")
	scope := meliSurfaceScope(httptest.NewRequest("GET", "/", nil).WithContext(authorized))
	store := meliWorkStore{db.DB, gate, engine}
	work, err := store.open(ctx, owner, scope, "settings", "UTC", "", time.Now())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.DB.Exec(`DELETE FROM memql_meli_session_layouts WHERE owner_id=$1`, owner)
		_, _ = db.DB.Exec(`DELETE FROM memql_contour_scenes WHERE owner_id=$1`, owner)
		_, _ = db.DB.Exec(`DELETE FROM memql_meli_scene_generations WHERE owner_id=$1`, owner)
		_, _ = db.DB.Exec(`DELETE FROM memql_meli_surface_work WHERE owner_id=$1`, owner)
		_, _ = db.DB.Exec(`DELETE FROM "MemoryNodes" WHERE payload->>'ownerUserId' IN ($1,'v1:identity:user:'||$1)`, owner)
	})
	modernClient := true
	call := func(c context.Context, method, path string, input any, status int) []byte {
		t.Helper()
		raw, err := json.Marshal(input)
		require.NoError(t, err)
		r := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(c)
		r.Header.Set("Content-Type", "application/json")
		if modernClient {
			r.Header.Set("Meli-Layout-Reply", "generated")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, "%s", w.Body.String())
		return w.Body.Bytes()
	}
	key := "/meli/scenes/" + strings.Repeat("a", 64)
	path := func(shapePath, surface, group string) string {
		return shapePath + "/session-layouts?goal=" + work.GoalID + "&surface=" + surface + "&group=" + group
	}
	mine := path(key, "settings", "search-0")
	require.JSONEq(t, "[]", string(call(authorized, "GET", mine, nil, 200)))
	q := settingsGenerationRequest()
	q.Context.Segmented = true
	q.Directory = &meliLayoutStop{Goal: work.GoalID, Surface: "settings", Group: "search-0", ID: q.RequestID}
	call(authorized, "POST", key+"/feedback", map[string]any{"action": "like", "scene": q.Scene, "reason": "Keep sections recognizable"}, 204)
	preview := func(req meliGenerationRequest) map[string]any {
		return map[string]any{"instruction": req.Instruction, "scene": req.Scene, "context": req.Context, "directory": req.Directory}
	}
	call(authorized, "POST", key+"/regenerate", q, 409)
	call(actor(owner, "beta"), "POST", key+"/preview", preview(q), 403)
	call(actor("another-owner", "alpha"), "POST", key+"/preview", preview(q), 403)
	mismatch := auth.ContextWithAccess(authorized, &auth.AccessContext{UserId: "different-principal", Role: auth.RoleOwner})
	call(mismatch, "POST", key+"/preview", preview(q), 403)
	call(mismatch, "POST", key+"/regenerate", q, 403)
	call(context.Background(), "POST", key+"/preview", preview(q), 403)
	call(context.Background(), "POST", key+"/regenerate", q, 403)
	malformed := preview(q)
	malformed["records"] = []string{"Unexpected application data"}
	call(authorized, "POST", key+"/preview", malformed, 400)
	wrongShape := preview(q)
	bad := q.Scene
	bad.Fields = []string{"privateKey"}
	wrongShape["scene"] = bad
	call(authorized, "POST", key+"/preview", wrongShape, 400)
	assessed := call(authorized, "POST", key+"/preview", preview(q), 200)
	var draft meliLayoutRevision
	require.NoError(t, json.Unmarshal(assessed, &draft))
	require.Equal(t, q.Instruction, *draft.Instruction)
	require.True(t, *draft.Eligible)
	require.Empty(t, *draft.Reply)
	modernClient = false
	var legacyPreview meliLayoutRevision
	require.NoError(t, json.Unmarshal(call(authorized, "POST", key+"/preview", preview(q), 200), &legacyPreview))
	require.NotEmpty(t, *legacyPreview.Reply)
	modernClient = true
	require.Empty(t, draft.Result)
	require.JSONEq(t, `[`+string(assessed)+`]`, string(call(authorized, "GET", mine, nil, 200)))
	require.JSONEq(t, string(assessed), string(call(authorized, "POST", key+"/preview", preview(q), 200)))
	rewrite := q
	rewrite.Instruction = "Please make this a grid"
	call(authorized, "POST", key+"/preview", preview(rewrite), 409)
	call(authorized, "POST", key+"/regenerate", rewrite, 409)
	declined := q
	declined.Instruction = "What is tomorrow's weather?"
	newStop := *q.Directory
	newStop.ID = "bc0f9998-bc92-4d1f-b3b5-c56b441989dd"
	newStop.Group = "search-1"
	declined.Directory = &newStop
	var refusal meliLayoutRevision
	refusedWire := call(authorized, "POST", key+"/preview", preview(declined), 200)
	require.NoError(t, json.Unmarshal(refusedWire, &refusal))
	require.False(t, *refusal.Eligible)
	require.NotEmpty(t, *refusal.Reply)
	call(authorized, "POST", key+"/regenerate", declined, 422)
	require.JSONEq(t, `[`+string(refusedWire)+`]`, string(call(authorized, "GET", path(key, "settings", "search-1"), nil, 200)))
	conversationRows := func() int {
		t.Helper()
		var count int
		require.NoError(t, db.DB.QueryRow(`SELECT count(*) FROM "MemoryNodes" WHERE concept='v1:os:askConversation'
			AND payload->>'ownerUserId' IN ($1,'v1:identity:user:' || $1)`, owner).Scan(&count))
		return count
	}
	chatsBeforeCancel := conversationRows()
	cancelBody := func(stop meliLayoutStop) any { return map[string]any{"directory": stop} }
	call(authorized, "POST", key+"/cancel", cancelBody(newStop), 204)
	call(authorized, "POST", key+"/cancel", cancelBody(newStop), 204)
	canceledRefusal := call(authorized, "POST", key+"/preview", preview(declined), 200)
	require.Contains(t, string(canceledRefusal), `"canceled":true`)
	require.JSONEq(t, `[`+string(canceledRefusal)+`]`, string(call(authorized, "GET", path(key, "settings", newStop.Group), nil, 200)))

	other := q
	withdrawn := *q.Directory
	withdrawn.ID = "ff739474-35b3-49ae-a2f8-0677b085c6b8"
	withdrawn.Group = "search-4"
	other.Directory = &withdrawn
	call(authorized, "POST", key+"/preview", preview(other), 200)
	for _, outside := range []context.Context{actor(owner, "beta"), actor("another-owner", "alpha"), mismatch, context.Background()} {
		call(outside, "POST", key+"/cancel", cancelBody(withdrawn), 403)
	}
	wrong := withdrawn
	wrong.Group = "search-5"
	call(authorized, "POST", key+"/cancel", cancelBody(wrong), 409)
	wrong = withdrawn
	wrong.Surface = "apps"
	call(authorized, "POST", key+"/cancel", cancelBody(wrong), 403)
	call(authorized, "POST", "/meli/scenes/"+strings.Repeat("b", 64)+"/cancel", cancelBody(withdrawn), 409)
	call(authorized, "POST", key+"/cancel", map[string]any{"directory": withdrawn, "instruction": "Also do something else"}, 400)
	call(authorized, "POST", key+"/cancel", cancelBody(withdrawn), 204)
	call(authorized, "POST", key+"/cancel", cancelBody(withdrawn), 204)
	closed := call(authorized, "POST", key+"/preview", preview(other), 200)
	var canceled meliLayoutRevision
	require.NoError(t, json.Unmarshal(closed, &canceled))
	require.True(t, canceled.Canceled)
	require.False(t, canceled.Confirmed)
	require.Empty(t, canceled.Result)
	require.Equal(t, other.Instruction, *canceled.Instruction)
	require.JSONEq(t, `[`+string(closed)+`]`, string(call(authorized, "GET", path(key, "settings", withdrawn.Group), nil, 200)))
	call(authorized, "POST", key+"/regenerate", other, 409)
	other.RequestID = "813d44ba-adba-44e9-8ab2-a802aa6fa238"
	call(authorized, "POST", key+"/regenerate", other, 409)
	_, _, err = claimMeliLayout(ctx, db.DB, owner, scope, strings.Repeat("a", 64), other.RequestID, "canceled", false, &withdrawn)
	require.ErrorIs(t, err, errMeliStopCanceled)
	require.Equal(t, chatsBeforeCancel, conversationRows())
	q.Confirmed = false
	call(authorized, "POST", key+"/regenerate", q, 400)
	q.Confirmed = true
	require.Zero(t, provider.resolves)
	var attempts int
	require.NoError(t, db.DB.QueryRow("SELECT COUNT(*) FROM memql_meli_scene_generations WHERE owner_id=$1", owner).Scan(&attempts))
	require.Zero(t, attempts)
	raw := call(authorized, "POST", key+"/regenerate", q, 200)
	var generated meliGeneratedLayout
	require.NoError(t, json.Unmarshal(raw, &generated))
	require.Equal(t, "summary", generated.Scene.Parts[0].Type)
	require.Equal(t, provider.answer.Reply, generated.Reply)
	call(authorized, "POST", key+"/cancel", cancelBody(*q.Directory), 409)
	completedPreview := call(authorized, "POST", key+"/preview", preview(q), 200)
	require.JSONEq(t, `[`+string(completedPreview)+`]`, string(call(authorized, "GET", mine, nil, 200)))
	provider.offline = true
	require.JSONEq(t, string(raw), string(call(authorized, "POST", key+"/regenerate", q, 200)))
	require.Equal(t, 1, provider.calls)
	history := call(authorized, "GET", mine, nil, 200)
	var revisions []struct {
		ID, Instruction, Reply string
		Eligible               bool
		Previous, Result       contourScene
	}
	require.NoError(t, json.Unmarshal(history, &revisions))
	require.Len(t, revisions, 1)
	require.Equal(t, q.Directory.ID, revisions[0].ID)
	require.Equal(t, q.Instruction, revisions[0].Instruction)
	require.True(t, revisions[0].Eligible)
	require.Equal(t, generated.Reply, revisions[0].Reply)
	require.Equal(t, q.Scene, revisions[0].Previous)
	require.Equal(t, generated.Scene, revisions[0].Result)
	require.JSONEq(t, "[]", string(call(authorized, "GET", path(key, "settings", "search-2"), nil, 200)))
	require.JSONEq(t, "[]", string(call(authorized, "GET", path("/meli/scenes/"+strings.Repeat("b", 64), "settings", "search-0"), nil, 200)))
	call(actor(owner, "beta"), "GET", mine, nil, 403)
	call(actor("another-owner", "alpha"), "GET", mine, nil, 403)
	call(authorized, "GET", path(key, "apps", "search-0"), nil, 403)
	_, err = db.DB.ExecContext(ctx, `DELETE FROM memql_meli_scene_generations WHERE owner_id=$1`, owner)
	require.NoError(t, err)
	require.JSONEq(t, string(history), string(call(authorized, "GET", mine, nil, 200)))
	resolves := provider.resolves
	require.JSONEq(t, string(raw), string(call(authorized, "POST", key+"/regenerate", q, 200)))
	q.Instruction = "Please show these choices in a grid instead"
	call(authorized, "POST", key+"/regenerate", q, 409)
	require.Equal(t, resolves, provider.resolves)
	require.Equal(t, 1, provider.calls)
	var reservations int
	require.NoError(t, db.DB.QueryRow(`SELECT count(*) FROM memql_meli_scene_generations WHERE owner_id=$1`, owner).Scan(&reservations))
	require.Zero(t, reservations)
	// A blank proposal and its explicit default are the same saved exchange.
	q.Instruction = " "
	raceStop := *q.Directory
	raceStop.Group = "search-3"
	raceStop.ID = "e25f34d7-5a4e-40a1-ba24-99e34110caee"
	q.Directory = &raceStop
	emptyDraft := call(authorized, "POST", key+"/preview", preview(q), 200)
	require.Contains(t, string(emptyDraft), defaultMeliLayoutInstruction)
	q.Instruction = defaultMeliLayoutInstruction
	require.JSONEq(t, string(emptyDraft), string(call(authorized, "POST", key+"/preview", preview(q), 200)))
	// Two tabs can use different request IDs for the same exchange; only one
	// reservation may commit before Fleet dispatch.
	var wg sync.WaitGroup
	reserved := make(chan error, 2)
	for _, attempt := range []string{"8275cde1-12b3-435c-83c1-aaea5e23ec18", "c3fb4d04-41d7-45b8-abdd-23fec192f02c"} {
		wg.Add(1)
		go func(requestID string) {
			defer wg.Done()
			_, _, err := claimMeliLayout(ctx, db.DB, owner, scope, strings.Repeat("a", 64), requestID, "digest", false, &raceStop)
			reserved <- err
		}(attempt)
	}
	wg.Wait()
	close(reserved)
	var admitted, alreadyPending int
	for err := range reserved {
		if err == nil {
			admitted++
		} else if errors.Is(err, errContourGenerationPending) {
			alreadyPending++
		} else {
			t.Fatal(err)
		}
	}
	require.Equal(t, 1, admitted)
	require.Equal(t, 1, alreadyPending)
	call(authorized, "POST", key+"/cancel", cancelBody(raceStop), 409)
	pendingPreview := call(authorized, "POST", key+"/preview", preview(q), 200)
	require.Contains(t, string(pendingPreview), `"confirmed":true`)
	require.NotContains(t, string(pendingPreview), `"canceled"`)
	require.JSONEq(t, `[`+string(pendingPreview)+`]`, string(call(authorized, "GET", path(key, "settings", raceStop.Group), nil, 200)))

	// After an unsuccessful attempt, reopening either endpoint must offer an
	// explicit retry, including after the short-lived receipt has been pruned.
	var attemptID string
	require.NoError(t, db.DB.QueryRow(`SELECT attempt_id FROM memql_meli_session_layouts WHERE goal_id=$1 AND stop_id=$2`, work.GoalID, raceStop.ID).Scan(&attemptID))
	beforeReopen := provider.calls
	for _, expire := range []string{
		`UPDATE memql_meli_scene_generations SET state='failed' WHERE owner_id=$1 AND request_id=$2`,
		`UPDATE memql_meli_scene_generations SET state='pending',started_at=clock_timestamp()-interval '16 minutes' WHERE owner_id=$1 AND request_id=$2`,
		`DELETE FROM memql_meli_scene_generations WHERE owner_id=$1 AND request_id=$2`,
	} {
		_, err := db.DB.Exec(expire, owner, attemptID)
		require.NoError(t, err)
		body := call(authorized, "POST", key+"/preview", preview(q), 200)
		require.Contains(t, string(body), `"retryable":true`)
		require.NotContains(t, string(body), `"confirmed"`)
		require.JSONEq(t, `[`+string(body)+`]`, string(call(authorized, "GET", path(key, "settings", raceStop.Group), nil, 200)))
		call(authorized, "POST", key+"/cancel", cancelBody(raceStop), 409)
	}
	require.Equal(t, beforeReopen, provider.calls)
	q.RequestID = "5f77791b-c780-400c-8f77-9715710106b6"
	provider.offline = false
	call(authorized, "POST", key+"/regenerate", q, 200)
	require.Equal(t, beforeReopen+1, provider.calls)
	resumedResult := call(authorized, "GET", path(key, "settings", raceStop.Group), nil, 200)
	require.Contains(t, string(resumedResult), `"result"`)
	require.NotContains(t, string(resumedResult), `"retryable"`)
	require.NotContains(t, string(resumedResult), `"confirmed"`)

	// Independently submitting Cancel and Generate on two connections must
	// commit exactly one outcome for their shared stop.
	competing := raceStop
	competing.ID = "1341d825-73a5-4fbf-a4ee-7e7a13b054db"
	competing.Group = "search-5"
	q.Directory = &competing
	call(authorized, "POST", key+"/preview", preview(q), 200)
	startRace := make(chan struct{})
	cancelOutcome := make(chan error, 1)
	confirmOutcome := make(chan error, 1)
	go func() {
		<-startRace
		cancelOutcome <- cancelMeliLayoutStop(ctx, db.DB, owner, scope, strings.Repeat("a", 64), competing)
	}()
	go func() {
		<-startRace
		_, _, err := claimMeliLayout(ctx, db.DB, owner, scope, strings.Repeat("a", 64), competing.ID, "race", false, &competing)
		confirmOutcome <- err
	}()
	close(startRace)
	cancelErr, confirmErr := <-cancelOutcome, <-confirmOutcome
	var raceHistory []meliLayoutRevision
	require.NoError(t, json.Unmarshal(call(authorized, "GET", path(key, "settings", competing.Group), nil, 200), &raceHistory))
	require.Len(t, raceHistory, 1)
	if cancelErr == nil {
		require.ErrorIs(t, confirmErr, errMeliStopCanceled)
		require.True(t, raceHistory[0].Canceled)
		require.False(t, raceHistory[0].Confirmed)
	} else {
		require.ErrorIs(t, cancelErr, errMeliStopConflict)
		require.NoError(t, confirmErr)
		require.False(t, raceHistory[0].Canceled)
		require.True(t, raceHistory[0].Confirmed)
	}
	// Rows from before the proposal migration still reopen with their exact
	// descriptor pair. There is no historical request text to display.
	_, err = db.DB.ExecContext(ctx, `UPDATE memql_meli_session_layouts SET generated_reply=NULL WHERE owner_id=$1 AND result_hash IS NOT NULL`, owner)
	require.NoError(t, err)
	var legacyCompleted []meliLayoutRevision
	require.NoError(t, json.Unmarshal(call(authorized, "GET", mine, nil, 200), &legacyCompleted))
	require.Empty(t, *legacyCompleted[0].Reply)
	require.NotEmpty(t, legacyCompleted[0].Result)
	_, err = db.DB.ExecContext(ctx, `UPDATE memql_meli_session_layouts SET instruction=NULL,eligible=NULL,reply=NULL WHERE owner_id=$1 AND result_hash IS NOT NULL`, owner)
	require.NoError(t, err)
	legacy := call(authorized, "GET", mine, nil, 200)
	require.NotContains(t, string(legacy), `"instruction"`)
	require.NotContains(t, string(legacy), `"reply"`)
	require.NotContains(t, string(legacy), `"eligible"`)
	require.Contains(t, string(legacy), `"result"`)

	t.Run("follow-ups and continuations", func(t *testing.T) {
		base := settingsGenerationRequest()
		group := "search-29"
		stop := func(id string) meliLayoutStop {
			return meliLayoutStop{Goal: work.GoalID, Surface: "settings", Group: group, ID: id}
		}
		submit := func(stop meliLayoutStop, follows, continues, note string, scene contourScene, status int) meliLayoutRevision {
			t.Helper()
			body := map[string]any{"directory": meliLayoutSubmission{meliLayoutStop: stop, Follows: follows, Continues: continues}, "context": base.Context, "scene": scene, "instruction": note}
			data := call(authorized, "POST", key+"/preview", body, status)
			var row meliLayoutRevision
			if status == 200 {
				require.NoError(t, json.Unmarshal(data, &row))
			}
			return row
		}
		root := stop("8f5e741a-9f02-4892-9cf8-747da9a00001")
		reply := stop("8f5e741a-9f02-4892-9cf8-747da9a00002")
		next := stop("8f5e741a-9f02-4892-9cf8-747da9a00003")
		proposal := submit(root, "", "", "Use a list.", base.Scene, 200)
		require.Equal(t, root.ID, proposal.ThreadID)
		follow := submit(reply, root.ID, "", "Use a grid.", base.Scene, 200)
		require.Equal(t, root.ID, follow.SegmentID)
		require.Equal(t, root.ID, follow.ThreadID)
		require.Equal(t, follow, submit(reply, root.ID, "", "Use a grid.", base.Scene, 200))
		require.True(t, submit(root, "", "", "Use a list.", base.Scene, 200).Superseded)
		submit(next, root.ID, "", "Use a grid.", base.Scene, 409)
		submit(root, reply.ID, "", "Use a list.", base.Scene, 409)
		wrongGroup := next
		wrongGroup.Group = "search-28"
		submit(wrongGroup, reply.ID, "", "Use a grid.", base.Scene, 409)
		call(authorized, "POST", key+"/cancel", cancelBody(root), 409)
		base.RequestID, base.Directory, base.Instruction = root.ID, &root, "Use a list."
		call(authorized, "POST", key+"/regenerate", base, 409)
		submit(next, "", reply.ID, "Give the sections more space.", base.Scene, 409)

		base.RequestID, base.Directory, base.Instruction = reply.ID, &reply, "Use a grid."
		provider.offline = false
		provider.answer = settingsLayoutAnswer()
		var result struct{ Scene contourScene }
		require.NoError(t, json.Unmarshal(call(authorized, "POST", key+"/regenerate", base, 200), &result))
		submit(next, reply.ID, "", "Give the sections more space.", base.Scene, 409)
		continuation := submit(next, "", reply.ID, "Give the sections more space.", result.Scene, 200)
		require.Equal(t, next.ID, continuation.SegmentID)
		require.Equal(t, root.ID, continuation.ThreadID)
		sibling := stop("8f5e741a-9f02-4892-9cf8-747da9a00010")
		submit(sibling, "", reply.ID, "Use a list.", result.Scene, 409)
		replay := submit(next, "", reply.ID, "Give the sections more space.", result.Scene, 200)
		require.Equal(t, continuation, replay)
		call(authorized, "POST", key+"/regenerate", base, 200)
		var rows []meliLayoutRevision
		require.NoError(t, json.Unmarshal(call(authorized, "GET", path(key, "settings", group), nil, 200), &rows))
		require.Len(t, rows, 3)
		require.True(t, rows[0].Superseded)
		require.Equal(t, rows[0].SegmentID, rows[1].SegmentID)
		require.Equal(t, continuation.ID, rows[2].ID)
		require.Equal(t, continuation.SegmentID, rows[2].SegmentID)
		require.Equal(t, continuation.ThreadID, rows[2].ThreadID)
		require.JSONEq(t, string(continuation.Previous), string(rows[2].Previous))
		call(authorized, "POST", key+"/cancel", cancelBody(next), 204)
		later := stop("8f5e741a-9f02-4892-9cf8-747da9a00004")
		submit(later, next.ID, "", "Use a list.", result.Scene, 409)
		independent := submit(later, "", "", "Use a list.", result.Scene, 200)
		require.Equal(t, later.ID, independent.ThreadID)
		// Two tabs advancing the same segment can admit just one new turn.
		source, err := json.Marshal(result.Scene)
		require.NoError(t, err)
		outcomes := make(chan error, 2)
		for _, candidate := range []string{"8f5e741a-9f02-4892-9cf8-747da9a00005", "8f5e741a-9f02-4892-9cf8-747da9a00006"} {
			go func(id string) {
				note, reply, yes := "Use a grid.", "Ready.", true
				draft := meliLayoutRevision{Previous: source, Instruction: &note, Reply: &reply, Eligible: &yes}
				outcomes <- storeMeliLayoutProposal(ctx, db.DB, owner, scope, strings.Repeat("a", 64), meliLayoutSubmission{meliLayoutStop: stop(id), Follows: later.ID}, &draft)
			}(candidate)
		}
		first, second := <-outcomes, <-outcomes
		require.True(t, (first == nil && errors.Is(second, errMeliStopConflict)) || (second == nil && errors.Is(first, errMeliStopConflict)), "concurrent replies: %v, %v", first, second)
	})

}
