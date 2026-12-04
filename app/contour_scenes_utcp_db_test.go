//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// Feedback races with reads and automatic scene registration across replicas.
func TestContourSceneIsolationAndFeedback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reachable, err := dbtest.EnsureSchema(ctx)
	if !reachable {
		dbtest.Unreachable(t, "canvas scene feedback", dbtest.DSN(), err)
	}
	if err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer pool.Close()
	handle := bun.NewDB(pool, pgdialect.New())
	app := newAppWithDB(handle, nil)
	mux := http.NewServeMux()
	app.registerMeliRoutes(mux)
	owner := fmt.Sprintf("scene-test-%d", time.Now().UnixNano())
	defer pool.Exec("DELETE FROM memql_contour_scenes WHERE owner_id=$1", owner)
	defer pool.Exec("DELETE FROM memql_meli_scene_generations WHERE owner_id=$1", owner)
	key := "/meli/scenes/" + strings.Repeat("a", 64)
	claims := verifier.VerifiedClaims{UserId: owner, SessionId: "interactive", Class: verifier.ClassUser, Source: verifier.SourceJWT}
	scene := `"scene":{"version":1,"kind":"collection","fields":["name"],"accent":"fern","parts":[{"type":"records","fields":["name"]}]}`
	req := func(method, path, body string, actor verifier.VerifiedClaims, expect int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(verifier.AttachToContext(ctx, &actor))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expect {
			t.Fatalf("%s %s status %d; want %d: %s", method, path, w.Code, expect, w.Body.String())
		}
		var result map[string]any
		if w.Code == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	initial := req("PUT", key, "{"+scene+"}", claims, 200)
	defer pool.Exec("DELETE FROM memql_meli_action_usage WHERE owner_id=$1", owner)
	const event = `{"action":"open","presentation":"records","eventId":"99c4c13a-b95e-4cca-96ac-63d10c78e5a7"}`
	req("POST", key+"/usage", event, claims, 204)
	req("POST", key+"/usage", event, claims, 204)
	req("POST", key+"/usage", strings.Replace(event, "open", "arbitrary", 1), claims, 400)
	req("POST", key+"/usage", strings.Replace(event, "open", "ask.search", 1), claims, 204)
	const canceled = `{"action":"cancel","eventId":"99c4c13a-b95e-4cca-96ac-63d10c78e5a7"}`
	req("POST", key+"/usage", canceled, claims, 204)
	req("POST", key+"/usage", canceled, claims, 204)
	scoped := claims
	scoped.Partitions = map[string]string{"account": "another"}
	req("POST", key+"/usage", event, scoped, 204)
	usage := meliUsageProfile(ctx, pool, owner, contourDigest([]byte("{}")), strings.Repeat("a", 64))
	if len(usage) != 3 {
		t.Fatalf("expected three independent action categories: %#v", usage)
	}
	for _, observed := range usage {
		if observed.Uses != 1 || (observed.Signal == "action.cancel" && observed.Presentation != "") {
			t.Fatalf("expected each action once and no layout vote on cancellation: %#v", observed)
		}
	}
	if got := meliUsageProfile(ctx, pool, owner, contourDigest([]byte(`{"account":"another"}`)), strings.Repeat("a", 64)); len(got) != 0 {
		t.Fatalf("preferences crossed an account boundary: %#v", got)
	}
	if initial["default"] == nil || initial["starred"] == nil || len(initial["liked"].([]any)) != 0 {
		t.Fatalf("first registration should return the neutral default: %v", initial)
	}
	if req("GET", key, "", claims, 200)["scene"] == nil {
		t.Fatal("saved scene missing")
	}
	other := claims
	other.UserId = owner + "-other"
	if outside := req("GET", key, "", other, 200); outside["scene"] != nil || len(outside["versions"].([]any)) != 0 {
		t.Fatal("another user received a saved view")
	}
	other = claims
	other.Partitions = map[string]string{"account": "elsewhere"}
	if outside := req("GET", key, "", other, 200); outside["scene"] != nil || len(outside["versions"].([]any)) != 0 {
		t.Fatal("another account received a saved view")
	}
	req("POST", key+"/feedback", "{"+scene+`,"liked":false}`, claims, 204)
	req("PUT", key, "{"+scene+"}", claims, 200)
	state := req("GET", key, "", claims, 200)
	if state["default"] == nil || state["scene"] == nil || len(state["rejected"].([]any)) != 1 {
		t.Fatalf("stale registration replaced feedback: %v", state)
	}
	// Store feedback notes and an explicit default, then generate a different layout.
	// Revisiting prefers the star even after another design has been generated or liked.
	replacement := `{"version":1,"kind":"collection","fields":["name"],"accent":"fern","parts":[{"type":"records","fields":["name"]}],"layout":{"sectionGap":"wide","rowDensity":"compact","actionPlacement":"below","rowDividers":"line","pageSize":3}}`
	req("POST", key+"/feedback", "{"+scene+`,"action":"like","reason":"The short rows are easy to read"}`, claims, 204)
	req("POST", key+"/feedback", "{"+scene+`,"action":"star"}`, claims, 204)
	var original, next contourScene
	if err := json.Unmarshal([]byte(strings.TrimPrefix(scene, `"scene":`)), &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(replacement), &next); err != nil {
		t.Fatal(err)
	}
	scope := contourDigest([]byte("{}"))
	shape := strings.Repeat("a", 64)
	uuid := "be878b6c-7150-11ed-9195-0800200c9a66"
	hash := contourDigest([]byte("my instruction"))
	if got, _, err := claimContourGeneration(ctx, pool, owner, scope, shape, uuid, hash); got != nil || err != nil {
		t.Fatalf("new claim: %+v %v", got, err)
	}
	if _, err := lookupContourGeneration(ctx, pool, owner, scope, shape, uuid, hash); !errors.Is(err, errContourGenerationPending) {
		t.Fatalf("duplicate pending: %v", err)
	}
	if _, err := lookupContourGeneration(ctx, pool, owner, scope, "other-shape", uuid, hash); !errors.Is(err, errContourGenerationConflict) {
		t.Fatalf("reused key: %v", err)
	}
	if err := finishContourGeneration(ctx, pool, owner, scope, shape, uuid, hash, original, next); err != nil {
		t.Fatal(err)
	}
	if got, _, err := claimContourGeneration(ctx, pool, owner, scope, shape, uuid, hash); err != nil || got == nil || got.Scene.Layout.RowDensity != "compact" {
		t.Fatalf("lost result on replay: %+v %v", got, err)
	}
	versions := req("GET", key, "", claims, 200)["versions"].([]any)
	if len(versions) != 2 || versions[0].(map[string]any)["layout"] == nil || versions[1].(map[string]any)["layout"] != nil {
		t.Fatalf("history did not include the newly generated neutral layout and its predecessor: %v", versions)
	}
	req("POST", key+"/feedback", `{"scene":`+replacement+`,"action":"like","reason":"Better spacing"}`, claims, 204)
	state = req("GET", key, "", claims, 200)
	if state["starred"].(map[string]any)["layout"] != nil || state["scene"].(map[string]any)["layout"] != nil || len(state["liked"].([]any)) != 2 {
		t.Fatalf("generation or vote displaced default: %v", state)
	}
	prefs, err := readContourPreferences(ctx, pool, owner, scope, shape)
	if err != nil || len(prefs) != 2 || !prefs[0].Starred || len(prefs[0].Reasons) != 1 || prefs[0].Reasons[0] != "The short rows are easy to read" {
		t.Fatalf("missing liked reasoning in model context: %+v %v", prefs, err)
	}
	private, err := readContourPreferences(ctx, pool, owner, "different-account", shape)
	if err != nil || len(private) != 0 {
		t.Fatalf("scope leaked: %+v %v", private, err)
	}
	for _, identity := range [][]string{{owner + "-other", scope, shape}, {owner, "other-account", shape}, {owner, scope, "other-shape"}} {
		recent, err := readRecentContourScenes(ctx, pool, identity[0], identity[1], identity[2])
		if err != nil || len(recent) != 0 {
			t.Fatalf("recent layouts crossed identity or view: %+v %v", recent, err)
		}
	}
	req("POST", key+"/feedback", `{"scene":`+replacement+`,"action":"star"}`, claims, 204)
	req("POST", key+"/feedback", "{"+scene+`,"action":"unstar"}`, claims, 204)
	state = req("GET", key, "", claims, 200)
	if state["starred"].(map[string]any)["layout"] == nil {
		t.Fatal("stale unstar cleared new default")
	}
	req("POST", key+"/feedback", `{"scene":`+replacement+`,"action":"dislike","reason":"Too crowded"}`, claims, 204)
	state = req("GET", key, "", claims, 200)
	if state["default"] == nil || len(state["liked"].([]any)) != 1 || len(state["rejected"].([]any)) != 1 || state["scene"].(map[string]any)["layout"] == nil {
		t.Fatalf("dislike failed: %v", state)
	}
	prefs, err = readContourPreferences(ctx, pool, owner, scope, shape)
	if err != nil || prefs[1].Reasons[0] != "Too crowded" || len(prefs[1].Reasons) != 1 {
		t.Fatalf("obsolete likes: %+v %v", prefs, err)
	}
	// Disliking a proposed view while Codex is working must win against the
	// completion. Its transaction also rolls back the candidate's replay receipt.
	racedID := "be878b6c-7150-11ed-9195-0800200c9a67"
	if _, _, err = claimContourGeneration(ctx, pool, owner, scope, shape, racedID, hash); err != nil {
		t.Fatal(err)
	}
	if err = finishContourGeneration(ctx, pool, owner, scope, shape, racedID, hash, original, next); !errors.Is(err, errContourRejected) {
		t.Fatalf("rejected candidate accepted: %v", err)
	}
	if _, err = lookupContourGeneration(ctx, pool, owner, scope, shape, racedID, hash); !errors.Is(err, errContourGenerationPending) {
		t.Fatalf("rollback leaked a completed receipt: %v", err)
	}
	if err = failContourGeneration(ctx, pool, owner, scope, shape, racedID, hash); err != nil {
		t.Fatal(err)
	}
	req("POST", key+"/feedback", `{"scene":`+replacement+`,"action":"star"}`, claims, 204)
	req("POST", key+"/feedback", `{"scene":`+replacement+`,"action":"unstar"}`, claims, 204)
	state = req("GET", key, "", claims, 200)
	if state["default"] == nil || len(state["liked"].([]any)) != 1 || len(state["rejected"].([]any)) != 1 {
		t.Fatalf("legacy star changed an independent vote: %v", state)
	}
	req("POST", key+"/feedback", "{"+scene+`,"action":"regenerate","replacement":`+replacement+"}", claims, 400)
	req("POST", key+"/feedback", "{"+scene+`,"action":"like","reason":"`+strings.Repeat("a", 1001)+`"}`, claims, 400)
	req("PUT", key, strings.ReplaceAll("{"+scene+"}", "name", "credential"), claims, 400)
	other = claims
	other.Class = verifier.ClassAppSession
	req("GET", key, "", other, 403)
	other = claims
	other.Source = verifier.SourcePAT
	req("GET", key, "", other, 403)
}

// Layout preferences cannot supply executable controls, arbitrary visual styles,
// or unbounded collection sizes. Legacy v1 layouts still pass without new keys.
func TestContourGeneratedLayoutBounds(t *testing.T) {
	base := `{"version":1,"kind":"collection","fields":["name"],"accent":"fern",`
	for _, tc := range []struct {
		layout string
		want   bool
	}{
		{`{}`, true}, {`{"pageSize":1,"actionPlacement":"above","rowDividers":"line"}`, true},
		{`{"pageSize":24,"actionPlacement":"below","rowDividers":"none"}`, true},
		{`{"pageSize":0}`, false}, {`{"pageSize":25}`, false}, {`{"pageSize":1.5}`, false},
		{`{"actionPlacement":"overlay"}`, false}, {`{"rowDividers":"dotted-red"}`, false},
		{`{"choiceIcons":"moon"}`, false}, {`{"selectionIndicator":"box"}`, false},
		{`{"selectionIndicator":"check"}`, false}, // requires an appropriate part
		{`{"heading":"Custom title"}`, false}, {`{"optionsPlacement":"footer"}`, false},
		{`{"actions":[{"label":"Save","path":"/admin"}]}`, false},
		{`{"color":"red"}`, false}, {`{"font":"serif"}`, false},
	} {
		var scene contourScene
		dec := json.NewDecoder(strings.NewReader(base + `"layout":` + tc.layout + "}"))
		dec.DisallowUnknownFields()
		got := dec.Decode(&scene) == nil && scene.valid()
		if got != tc.want {
			t.Errorf("layout %s: accepted = %t, want %t", tc.layout, got, tc.want)
		}
	}
}

func TestContourGenerationQuotaAndRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reachable, err := dbtest.EnsureSchema(ctx)
	if !reachable {
		dbtest.Unreachable(t, "canvas regeneration budget", dbtest.DSN(), err)
	}
	if err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer pool.Close()
	owner := fmt.Sprintf("quota-test-%d", time.Now().UnixNano())
	defer pool.Exec("DELETE FROM memql_meli_scene_generations WHERE owner_id=$1", owner)
	defer pool.Exec("DELETE FROM memql_contour_scenes WHERE owner_id=$1", owner)
	id := func(i int) string { return fmt.Sprintf("48919b1c-76a6-4c40-8742-%012d", i) }
	// Make one slot fail after dispatch. Replaying it cannot trigger inference
	// again; an explicit new attempt uses a new UUID and another daily slot.
	hash := contourDigest([]byte("same input"))
	_, reset, err := claimContourGeneration(ctx, pool, owner, "one", "shape-a", id(1), hash)
	if err != nil || reset.UTC().Hour() != 0 {
		t.Fatalf("first request: %v %v", reset, err)
	}
	if err = failContourGeneration(ctx, pool, owner, "one", "shape-a", id(1), hash); err != nil {
		t.Fatal(err)
	}
	if _, _, err = claimContourGeneration(ctx, pool, owner, "one", "shape-a", id(1), hash); !errors.Is(err, errContourGenerationFailed) {
		t.Fatalf("failed replay: %v", err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 18)
	for i := 2; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := claimContourGeneration(ctx, pool, owner, fmt.Sprintf("scope-%d", i%3), fmt.Sprintf("shape-%d", i%2), id(i), hash)
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	allowed := 1
	for err := range results {
		if err == nil {
			allowed++
			continue
		}
		if !errors.Is(err, errContourDailyLimit) {
			t.Fatal(err)
		}
	}
	if allowed != contourDailyLimit {
		t.Fatalf("allowed %d in one UTC day", allowed)
	}
	if _, err = pool.ExecContext(ctx, `UPDATE memql_meli_scene_generations SET started_at=started_at-interval '1 day' WHERE owner_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	if _, _, err = claimContourGeneration(ctx, pool, owner, "one", "shape-a", id(30), hash); err != nil {
		t.Fatalf("yesterday's requests blocked today: %v", err)
	}
}

func TestContourFirstFavorite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	reachable, err := dbtest.EnsureSchema(ctx)
	if !reachable {
		dbtest.Unreachable(t, "first favorite", dbtest.DSN(), err)
	}
	if err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer pool.Close()
	a := newAppWithDB(bun.NewDB(pool, pgdialect.New()), nil)
	mux := http.NewServeMux()
	a.registerMeliRoutes(mux)
	owner := fmt.Sprintf("first-favorite-%d", time.Now().UnixNano())
	defer pool.Exec("DELETE FROM memql_contour_scenes WHERE owner_id=$1", owner)
	actor := verifier.AttachToContext(ctx, &verifier.VerifiedClaims{UserId: owner, SessionId: "interactive", Class: verifier.ClassUser, Source: verifier.SourceJWT})
	scope := contourDigest([]byte("{}"))
	type state struct {
		Scene, Starred  *contourScene
		Liked, Rejected []contourScene
	}
	put := func(shape string, f contourFeedback) (state, error) {
		raw, err := json.Marshal(f)
		if err != nil {
			return state{}, err
		}
		r := httptest.NewRequest(http.MethodPut, "/meli/scenes/"+shape, strings.NewReader(string(raw))).WithContext(actor)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != 200 {
			return state{}, fmt.Errorf("HTTP %d: %s", w.Code, w.Body.String())
		}
		var got state
		err = json.Unmarshal(w.Body.Bytes(), &got)
		return got, err
	}
	base := settingsGenerationRequest().Scene
	key := contourDigest([]byte("concurrent"))
	type result struct {
		state state
		err   error
	}
	responses := make(chan result, 8)
	for i := 1; i <= 8; i++ {
		go func(size int) {
			proposed := base
			proposed.Layout = &contourLayout{PageSize: &size}
			got, err := put(key, contourFeedback{Scene: proposed})
			responses <- result{got, err}
		}(i)
	}
	var winner *contourScene
	for range 8 {
		r := <-responses
		if r.err != nil || r.state.Starred == nil || r.state.Scene == nil || len(r.state.Liked) != 0 ||
			!equivalentMeliLayout(*r.state.Scene, *r.state.Starred) {
			t.Fatalf("concurrent registration: %+v", r)
		}
		if winner != nil && !equivalentMeliLayout(*winner, *r.state.Starred) {
			t.Fatal("concurrent clients received different favorites")
		}
		winner = r.state.Starred
	}
	for _, action := range []string{"unstar", "dislike"} {
		if err := (contourFeedback{Scene: *winner, Action: action}).persist(ctx, pool, owner, scope, key); err != nil {
			t.Fatal(err)
		}
		got, err := put(key, contourFeedback{Scene: *winner})
		if err != nil || got.Starred == nil || (action == "unstar" && len(got.Liked) != 0) || (action == "dislike" && (len(got.Rejected) != 1 || len(got.Liked) != 0)) {
			t.Fatalf("registration replay after %s restored the initial state: %+v %v", action, got, err)
		}
	}
	// The previous receipt scope used an explicit default page size. Opening the
	// fitted deck always needs one default. A migrated default preserves the
	// original vote and reasons separately from its opening status.
	for _, tc := range []struct {
		name string
		vote int
		star bool
	}{
		{"favorite", 1, true}, {"unstarred", 1, false}, {"neutral", 0, false}, {"rejected", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := contourDigest([]byte("old/" + tc.name))
			old := base
			count := 4
			old.Layout = &contourLayout{PageSize: &count}
			raw, _ := json.Marshal(old)
			if _, err := pool.ExecContext(ctx, `INSERT INTO memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash,descriptor,preference,starred,reasons)
				VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7,'["My note"]'::jsonb)`, owner, scope, previous, contourDigest(raw), string(raw), tc.vote, tc.star); err != nil {
				t.Fatal(err)
			}
			proposed := base
			if tc.vote < 0 {
				proposed.Accent = "blue"
			}
			newKey := contourDigest([]byte("new/" + tc.name))
			got, err := put(newKey, contourFeedback{Scene: proposed, PreviousShape: previous})
			if err != nil || got.Scene == nil || got.Starred == nil || (len(got.Liked) == 1) != (tc.vote > 0) {
				t.Fatalf("migrated preferences: %+v %v", got, err)
			}
			if tc.vote > 0 {
				prefs, err := readContourPreferences(ctx, pool, owner, scope, newKey)
				if err != nil || len(prefs) != 1 || len(prefs[0].Reasons) != 1 || prefs[0].Reasons[0] != "My note" {
					t.Fatalf("migrated favorite lost reasoning: %+v, %v", prefs, err)
				}
			}
		})
	}
}

func TestMeliInitialLayoutUsesOneClaimAndKeepsItsDefault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reachable, err := dbtest.EnsureSchema(ctx)
	if !reachable {
		dbtest.Unreachable(t, "initial layouts", dbtest.DSN(), err)
	}
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer db.Close()
	owner := fmt.Sprintf("first-layout-%d", time.Now().UnixNano())
	defer db.Exec("DELETE FROM memql_contour_scenes WHERE owner_id=$1", owner)
	defer db.Exec("DELETE FROM memql_meli_scene_generations WHERE owner_id=$1", owner)
	const scope, shape, digest = "account-a", "settings", "first"
	type claimed struct {
		id  string
		err error
	}
	claims := make(chan claimed, 8)
	for i := 0; i < 8; i++ {
		go func(i int) {
			id := fmt.Sprintf("a3a89155-b35f-4403-875e-%012d", i)
			_, _, err := claimMeliLayout(ctx, db, owner, scope, shape, id, digest, true, nil)
			claims <- claimed{id, err}
		}(i)
	}
	winner := ""
	for range 8 {
		claim := <-claims
		if claim.err == nil && winner == "" {
			winner = claim.id
			continue
		}
		if !errors.Is(claim.err, errContourGenerationPending) {
			t.Fatalf("unexpected racing claim: %+v", claim)
		}
	}
	if winner == "" {
		t.Fatal("no initial generation was reserved")
	}
	seed := settingsGenerationRequest().Scene
	design := seed
	design.Layout = &contourLayout{SectionGap: "wide"}
	if err = finishMeliLayout(ctx, db, owner, scope, shape, winner, digest, seed, meliGeneratedLayout{Scene: design}, "settings-day-one", nil); err != nil {
		t.Fatal(err)
	}
	var rows, defaults, votes int
	var origin string
	if err = db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE starred),count(*) FILTER(WHERE preference<>0), max(initial_work_goal)
		FROM memql_contour_scenes WHERE `+contourKey, owner, scope, shape).Scan(&rows, &defaults, &votes, &origin); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || defaults != 1 || votes != 0 || origin != "settings-day-one" {
		t.Fatalf("cold state: %d rows, %d defaults, %d votes, %q", rows, defaults, votes, origin)
	}
	// The preferred descriptor outlives short-lived generation receipts.
	if _, err = db.ExecContext(ctx, `DELETE FROM memql_meli_scene_generations WHERE owner_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	newID := "6731977d-7df7-4480-94ad-0094d6eb7135"
	replayed, _, err := claimMeliLayout(ctx, db, owner, scope, shape, newID, digest, true, nil)
	if err != nil || replayed == nil || !equivalentMeliLayout(replayed.Scene, design) {
		t.Fatalf("returning default: %+v %v", replayed, err)
	}
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM memql_meli_scene_generations WHERE owner_id=$1`, owner).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("cached open consumed a reservation: %d, %v", rows, err)
	}
}

func TestMeliLayoutDefaultMigration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		dbtest.Unreachable(t, "default upgrade", dbtest.DSN(), err)
	}
	defer tx.Rollback()
	// Exercise the actual upgrade against pre-upgrade rows without modifying
	// the shared test tables. Keeping the search path local also guards the DDL.
	_, err = tx.ExecContext(ctx, `SET LOCAL search_path=pg_temp;
	CREATE TEMP TABLE memql_contour_scenes(owner_id text DEFAULT 'u', account_scope text DEFAULT 'a',
		schema_hash text, scene_hash text, preference int, selected bool, starred bool, updated_at int,
		CONSTRAINT memql_contour_star_liked CHECK(NOT starred OR preference=1));
	CREATE TEMP TABLE memql_meli_scene_generations(request_id text);
	INSERT INTO memql_contour_scenes(schema_hash,scene_hash,preference,selected,starred,updated_at) VALUES
	('star','original',1,false,true,1),('star','newer',1,true,false,2),
	('unstarred','liked',1,false,false,1),('unstarred','trial',0,true,false,2),
	('negative','a',-1,false,false,1),('negative','b',-1,false,false,2),
	('neutral','opened',0,true,false,1),('neutral','latest',0,false,false,2)`)
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := os.ReadFile("../component/database/memory-nodes/migrations/20261204020000_meli_scene_defaults.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, string(upgrade)); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT schema_hash,scene_hash,preference FROM memql_contour_scenes WHERE starred ORDER BY schema_hash`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	winners := map[string]string{}
	for rows.Next() {
		var shape, scene string
		var vote int
		if err = rows.Scan(&shape, &scene, &vote); err != nil {
			t.Fatal(err)
		}
		if _, exists := winners[shape]; exists {
			t.Fatal("two defaults in", shape)
		}
		winners[shape] = fmt.Sprintf("%s/%d", scene, vote)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	for shape, want := range map[string]string{"star": "original/1", "unstarred": "liked/1", "negative": "b/-1", "neutral": "opened/0"} {
		if winners[shape] != want {
			t.Errorf("shape %s default = %q, want %q", shape, winners[shape], want)
		}
	}
}
