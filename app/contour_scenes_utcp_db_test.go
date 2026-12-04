//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	req("PUT", key, "{"+scene+"}", claims, 204)
	if req("GET", key, "", claims, 200)["scene"] == nil {
		t.Fatal("saved scene missing")
	}
	other := claims
	other.UserId = owner + "-other"
	if req("GET", key, "", other, 200)["scene"] != nil {
		t.Fatal("another user received a saved view")
	}
	other = claims
	other.Partitions = map[string]string{"account": "elsewhere"}
	if req("GET", key, "", other, 200)["scene"] != nil {
		t.Fatal("another account received a saved view")
	}
	req("POST", key+"/feedback", "{"+scene+`,"liked":false}`, claims, 204)
	req("PUT", key, "{"+scene+"}", claims, 204)
	state := req("GET", key, "", claims, 200)
	if state["scene"] != nil || len(state["rejected"].([]any)) != 1 {
		t.Fatalf("stale registration replaced feedback: %v", state)
	}
	// A previously liked view can be replaced independently of its like.
	replacement := `{"version":1,"kind":"collection","fields":["name"],"accent":"fern","parts":[{"type":"diagram","fields":["name"]}],"layout":{"groupBy":"name","sectionGap":"wide","rowDensity":"compact","actionPlacement":"above","rowDividers":"line","pageSize":3}}`
	req("POST", key+"/feedback", "{"+scene+`,"action":"like"}`, claims, 204)
	req("POST", key+"/feedback", "{"+scene+`,"action":"regenerate","replacement":`+replacement+"}", claims, 204)
	current := req("GET", key, "", claims, 200)["scene"].(map[string]any)
	layout := current["layout"].(map[string]any)
	if layout["sectionGap"] != "wide" || layout["pageSize"] != float64(3) || layout["actionPlacement"] != "above" || layout["rowDividers"] != "line" {
		t.Fatalf("regeneration did not select layout: %v", current)
	}
	req("POST", key+"/feedback", `{"scene":`+replacement+`,"action":"dislike","replacement":`+strings.TrimPrefix(scene, `"scene":`)+"}", claims, 204)
	req("POST", key+"/feedback", "{"+scene+`,"action":"regenerate","replacement":`+replacement+"}", claims, 409)
	if result := req("GET", key, "", claims, 200); len(result["rejected"].([]any)) != 1 || result["scene"].(map[string]any)["layout"] != nil {
		t.Fatalf("failed feedback changed saved state: %v", result)
	}
	req("POST", key+"/feedback", "{"+scene+`,"action":"regenerate","replacement":`+strings.Replace(replacement, `"groupBy":"name"`, `"groupBy":"unknown"`, 1)+"}", claims, 400)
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
