//go:build utcp

package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/common"
)

func settingsGenerationRequest() meliGenerationRequest {
	return meliGenerationRequest{
		Confirmed: true, RequestID: "7e370bef-0f8a-45fa-8ea9-5020054fa56d", Provider: "kimi-code",
		Instruction: "Give these settings a little more room to breathe, please.",
		Scene:       contourScene{Version: 1, Kind: "collection", Accent: "fern", Fields: []string{"name", "section"}, Parts: []contourPart{{Type: "records", Fields: []string{"name", "section"}}}},
		Context:     meliLayoutContext{View: "settings", Many: true, Choices: true, Selectable: true, ChoiceIcons: true, Deck: true, Pagination: true, Controls: true, Fields: []meliLayoutField{{Name: "name", Type: "string"}, {Name: "section", Type: "string", Groupable: true}}},
	}
}

func settingsLayoutAnswer() meliLayoutAnswer {
	return meliLayoutAnswer{Status: "apply", Reply: "I gave each settings group more space so the choices are easier to scan.", FieldOrder: []string{"name", "section"}, Parts: []contourPart{{Type: "summary", Fields: []string{"name", "section"}}}, GroupBy: "section", SectionGap: "wide", RowDensity: "normal", RowDividers: "none", SelectionIndicator: "circle", ChoiceIcons: "auto", ActionPlacement: "below"}
}

func TestMeliLayoutProviderPins(t *testing.T) {
	for app, source := range map[string]string{
		"kimi-code": "app:kimi-code:k3.1-pro", "codex": "app:codex", "claude-code": "app:claude-code",
	} {
		q := settingsGenerationRequest()
		q.Provider = app
		route := q.layoutRoute("owner", 4000)
		if !q.valid() || route.RequestId != q.RequestID || route.ExplicitProvider != source || route.PinnedBy != "owner" || !route.NoPaidProviders {
			t.Errorf("layout app %q admitted=%v route=%+v", app, q.valid(), route)
		}
	}
}

func TestMeliLayoutRecoveryEnvelope(t *testing.T) {
	now := time.Date(2026, 12, 3, 23, 59, 57, 200000000, time.UTC)
	reset := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	w := httptest.NewRecorder()
	meliGenerationWait(w, http.StatusTooManyRequests, "daily_layout_limit", "Daily limit reached.", reset, now)
	var problem meliLayoutProblem
	if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil || w.Code != 429 || w.Header().Get("Retry-After") != "3" ||
		problem.Code != "daily_layout_limit" || problem.Recovery.Kind != "retryAfter" ||
		problem.Recovery.RetryAt != reset.Format(time.RFC3339Nano) || problem.Recovery.ServerTime != now.Format(time.RFC3339Nano) {
		t.Fatalf("incorrect reset receipt: %v %s %v", w.Header(), w.Body.String(), err)
	}
	for status, kind := range map[int]string{400: "none", 403: "none", 410: "newAttempt", 422: "revise"} {
		w := httptest.NewRecorder()
		meliGenerationProblem(w, status, "Request guidance")
		if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil || problem.Recovery.Kind != kind {
			t.Fatalf("HTTP %d has incorrect recovery: %s", status, w.Body.String())
		}
	}
}

func TestMeliLayoutValidatesProviderOutput(t *testing.T) {
	q := settingsGenerationRequest()
	parse := func(d meliLayoutAnswer, prefs []contourPreference) (contourScene, string, error) {
		t.Helper()
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		layout, reason, err := meliLayoutFromAnswer(q, string(b), prefs)
		return layout.Scene, reason, err
	}
	scene, reason, err := parse(settingsLayoutAnswer(), nil)
	if err != nil || reason != "" || scene.Kind != q.Scene.Kind || scene.Accent != "fern" || scene.Parts[0].Type != "summary" {
		t.Fatalf("valid redesign: %+v %q %v", scene, reason, err)
	}
	for label, edit := range map[string]func(*meliLayoutAnswer){
		"unknown field":           func(d *meliLayoutAnswer) { d.FieldOrder = []string{"arbitrary"} },
		"misapplied metric":       func(d *meliLayoutAnswer) { d.Parts[0].Type = "metrics" },
		"moved fitted actions":    func(d *meliLayoutAnswer) { d.ActionPlacement = "above" },
		"made up group":           func(d *meliLayoutAnswer) { d.GroupBy = "name" },
		"missing reply":           func(d *meliLayoutAnswer) { d.Reply = "" },
		"oversized reply":         func(d *meliLayoutAnswer) { d.Reply = strings.Repeat("a", 241) },
		"markup in reply":         func(d *meliLayoutAnswer) { d.Reply = "<link>view</link>" },
		"format control in reply": func(d *meliLayoutAnswer) { d.Reply = "more spacing\u202e" },
		"link in reply":           func(d *meliLayoutAnswer) { d.Reply = "See https://example.test" },
		"grid dividers":           func(d *meliLayoutAnswer) { d.RowDividers = "line" },
	} {
		t.Run(label, func(t *testing.T) {
			d := settingsLayoutAnswer()
			edit(&d)
			if _, _, err := parse(d, nil); err == nil {
				t.Fatal("inapplicable layout accepted")
			}
		})
	}
	raw, _ := json.Marshal(settingsLayoutAnswer())
	for _, override := range []string{`"background":"red"`, `"heading":"Settings"`, `"subtitle":"I changed the layout."`, `"optionsPlacement":"footer"`} {
		answer := strings.Replace(string(raw), `"status":"apply"`, `"status":"apply",`+override, 1)
		if _, _, err := meliLayoutFromAnswer(q, answer, nil); err == nil {
			t.Errorf("renderer-owned property accepted: %s", override)
		}
	}
	if _, reason, err := parse(settingsLayoutAnswer(), []contourPreference{{Scene: scene, Preference: -1}}); err != nil || reason == "" {
		t.Fatal("regeneration repeated a disliked design")
	}
	d := settingsLayoutAnswer()
	d.Parts = q.Scene.Parts
	d.GroupBy = ""
	d.SectionGap = "normal"
	if _, reason, err := parse(d, nil); err != nil || reason == "" {
		t.Fatal("explicit defaults counted as a new visual")
	}
	d.Status = "unsupported"
	d.Explanation = "This view has no numeric fields for a chart."
	if _, reason, err := parse(d, nil); err != nil || reason != "That request cannot be applied to this view’s layout." {
		t.Fatalf("unsupported reason: %q %v", reason, err)
	}
}

func TestMeliChoiceStyleCombinations(t *testing.T) {
	// A generic picker with both selectable rows and authored icons.
	q := settingsGenerationRequest()
	q.Context.View = "Projects"
	q.Context.Segmented, q.Context.IconOnlySegments = true, true
	q.initial = true
	seen := map[string]int{}
	for _, part := range []string{"records", "summary", "segmented"} {
		dividers := []string{"none"}
		if part == "records" {
			dividers = append(dividers, "line")
		}
		icons := []string{"auto", "show", "hide"}
		markers := []string{"circle", "check", "highlight"}
		if part == "segmented" {
			icons = append(icons, "only")
			markers = []string{"highlight"}
		}
		for _, divider := range dividers {
			for _, marker := range markers {
				for _, iconStyle := range icons {
					d := settingsLayoutAnswer()
					d.Parts[0].Type = part
					d.RowDividers, d.SelectionIndicator, d.ChoiceIcons = divider, marker, iconStyle
					raw, err := json.Marshal(d)
					require.NoError(t, err)
					result, reason, err := meliLayoutFromAnswer(q, string(raw), nil)
					require.NoError(t, err)
					require.Empty(t, reason)
					sketch, err := json.Marshal(sketchMeliLayout(result.Scene))
					require.NoError(t, err)
					seen[string(sketch)]++
					layout := result.Scene.Layout
					if part == "segmented" || marker == "circle" {
						require.Empty(t, layout.SelectionIndicator)
					} else {
						require.Equal(t, marker, layout.SelectionIndicator)
					}
					if iconStyle == "auto" || (iconStyle == "hide" && part != "segmented") {
						require.Empty(t, layout.ChoiceIcons)
					} else {
						require.Equal(t, iconStyle, layout.ChoiceIcons)
					}
				}
			}
		}
	}
	// 12 list styles, 6 card styles and 4 segmented styles. Effective
	// defaults share the same history sketch, including old saved layouts.
	require.Len(t, seen, 22)
}

func TestMeliChoiceStylesRequireBindings(t *testing.T) {
	q := settingsGenerationRequest()
	q.initial = true
	q.Context.Selectable, q.Context.ChoiceIcons = false, false
	parse := func(marker, icons string) (meliGeneratedLayout, error) {
		t.Helper()
		d := settingsLayoutAnswer()
		d.SelectionIndicator, d.ChoiceIcons = marker, icons
		raw, err := json.Marshal(d)
		require.NoError(t, err)
		result, reason, err := meliLayoutFromAnswer(q, string(raw), nil)
		require.Empty(t, reason)
		return result, err
	}
	for _, choices := range []bool{false, true} {
		q.Context.Choices = choices
		for _, pair := range [][2]string{{"highlight", "auto"}, {"check", "auto"}, {"circle", "hide"}, {"circle", "show"}, {"", "auto"}, {"circle", ""}, {"square", "auto"}, {"circle", "moon"}, {"circle", "only"}} {
			_, err := parse(pair[0], pair[1])
			require.Error(t, err, pair)
		}
		layout, err := parse("circle", "auto")
		require.NoError(t, err)
		require.Empty(t, layout.Scene.Layout.SelectionIndicator)
		require.Empty(t, layout.Scene.Layout.ChoiceIcons)
	}
	q.Context.ChoiceIcons = true // Directory of destinations can use its bound icons without selection.
	_, err := parse("circle", "show")
	require.NoError(t, err)
	q.Context.Choices = false
	require.False(t, q.valid())
	q.Context.Selectable, q.Context.ChoiceIcons = true, false
	require.False(t, q.valid())
}

func TestMeliChoiceStyleRevision(t *testing.T) {
	q := settingsGenerationRequest()
	d := settingsLayoutAnswer()
	d.Parts, d.GroupBy, d.SectionGap = q.Scene.Parts, "", "normal"
	for _, marker := range []string{"check", "highlight"} {
		d.SelectionIndicator = marker
		raw, err := json.Marshal(d)
		require.NoError(t, err)
		result, reason, err := meliLayoutFromAnswer(q, string(raw), nil)
		require.NoError(t, err)
		require.Empty(t, reason, "A marker-only revision should replace the active layout.")
		other := result.Scene
		other.Layout = &contourLayout{SelectionIndicator: marker, ChoiceIcons: "hide"}
		_, reason, err = meliLayoutFromAnswer(q, string(raw), []contourPreference{{Scene: other, Preference: -1}})
		require.NoError(t, err)
		require.Contains(t, reason, "disliked")
	}
	d.SelectionIndicator, d.ChoiceIcons = "circle", "hide"
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	_, reason, err := meliLayoutFromAnswer(q, string(raw), nil)
	require.NoError(t, err)
	require.Contains(t, reason, "already uses")
}

func TestMeliLayoutSegmentedApplicability(t *testing.T) {
	q := settingsGenerationRequest()
	q.Context.Segmented = true
	d := settingsLayoutAnswer()
	d.Parts[0].Type = "segmented"
	d.SelectionIndicator = "highlight"
	raw, _ := json.Marshal(d)
	scene, reason, err := meliLayoutFromAnswer(q, string(raw), nil)
	if err != nil || reason != "" || !scene.Scene.valid() {
		t.Fatalf("segmented Settings layout: %v %q", err, reason)
	}
	q.Context.Segmented = false
	if _, _, err := meliLayoutFromAnswer(q, string(raw), nil); err == nil {
		t.Fatal("accepted a segmented control for ordinary actions")
	}
	q.Context.Segmented = true
	for name, edit := range map[string]func(*meliLayoutAnswer){
		"circle marker": func(d *meliLayoutAnswer) { d.SelectionIndicator = "circle" },
		"bare check":    func(d *meliLayoutAnswer) { d.SelectionIndicator = "check" },
		"split options": func(d *meliLayoutAnswer) { d.PageSize = 1 },
		"dividers":      func(d *meliLayoutAnswer) { d.RowDividers = "line" },
		"extra parts": func(d *meliLayoutAnswer) {
			d.Parts = append(d.Parts, contourPart{Type: "records", Fields: d.FieldOrder})
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := d
			edit(&next)
			raw, _ := json.Marshal(next)
			if _, _, err := meliLayoutFromAnswer(q, string(raw), nil); err == nil {
				t.Fatal("accepted inapplicable segmented descriptor")
			}
		})
	}
	d.ChoiceIcons = "only"
	raw, _ = json.Marshal(d)
	_, _, err = meliLayoutFromAnswer(q, string(raw), nil)
	require.Error(t, err, "An icons-only segment needs a distinct bound icon on every option.")
	q.Context.IconOnlySegments = true
	scene, reason, err = meliLayoutFromAnswer(q, string(raw), nil)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, "only", scene.Scene.Layout.ChoiceIcons)
	d.Parts[0].Type = "records"
	raw, _ = json.Marshal(d)
	_, _, err = meliLayoutFromAnswer(q, string(raw), nil)
	require.Error(t, err, "A list still needs its labels when segment capabilities are present.")
	q.Context.Segmented = false
	require.False(t, q.valid(), "An icons-only capability cannot stand without segments.")
	q.Context.Segmented, q.Context.ChoiceIcons = true, false
	require.False(t, q.valid(), "An icons-only capability cannot stand without bound icons.")
	q.Context.Choices = false
	if q.valid() {
		t.Fatal("accepted a segmented capability on a result surface")
	}
}

func TestMeliLayoutRecentPresentations(t *testing.T) {
	q := settingsGenerationRequest()
	q.Context.Segmented = true
	grid := q.Scene
	grid.Parts = []contourPart{{Type: "summary", Fields: q.Scene.Fields}}
	grid.Layout = &contourLayout{GroupBy: "section"}
	oldList := q.Scene
	oldList.Layout = &contourLayout{SectionGap: "normal", RowDensity: "normal", RowDividers: "none", ActionPlacement: "below"}
	recent := []contourScene{oldList, grid, grid}
	history, untried := meliRecentLayouts(q, recent)
	if len(history) != 1 || history[0].Layout.GroupBy != "section" || !slices.Equal(history[0].Sections, []string{"summary"}) || !slices.Equal(untried, []string{"segmented"}) {
		t.Fatalf("normalized recent designs: %+v, untried=%v", history, untried)
	}
	q.Context.Segmented = false
	if _, options := meliRecentLayouts(q, recent); len(options) != 0 {
		t.Fatalf("offered a control outside this surface's capabilities: %v", options)
	}
	for i := 1; i <= 16; i++ {
		older := grid
		older.Layout = &contourLayout{PageSize: &i}
		recent = append(recent, older)
	}
	history, _ = meliRecentLayouts(q, recent)
	if len(history) != 6 || history[0].Layout.GroupBy != "section" || *history[5].Layout.PageSize != 5 {
		t.Fatal("recent designs lost their bound or newest-first order")
	}
}

func TestMeliLayoutFeedbackBudget(t *testing.T) {
	prefs := []contourPreference{}
	current := settingsGenerationRequest().Scene
	for _, vote := range []int{1, -1} {
		for i := 0; i < 8; i++ {
			prefs = append(prefs, contourPreference{Scene: current, Preference: vote, Starred: vote == 1 && i == 0, Reasons: []string{"old", strings.Repeat("✨", 1000), strings.Repeat("✨", 1000)}})
		}
	}
	ex := meliPromptExamples(prefs)
	out, _ := json.Marshal(ex)
	if len(out) > 6150 || !ex[0].Starred || ex[len(ex)-1].Preference != -1 || !strings.Contains(string(out), "✨") || strings.Contains(string(out), "old") {
		t.Fatalf("budget lost recent feedback, star or negative examples, bytes=%d", len(out))
	}
}

type meliLayoutTestProvider struct {
	t        *testing.T
	calls    int
	resolves int
	owner    string
	offline  bool
	initial  bool
	answer   meliLayoutAnswer
	prompt   struct {
		Instruction string             `json:"instruction"`
		Recent      []meliLayoutSketch `json:"recentLayouts"`
		Untried     []string           `json:"untriedChoiceParts"`
	}
}

func (p *meliLayoutTestProvider) ResolveFor(ctx context.Context, req airoute.ResolveRequest) (memql.ResolvedProvider, error) {
	p.resolves++
	if req.UserId != p.owner || req.PinnedBy != p.owner || req.ExplicitProvider != "app:kimi-code:k3.1-pro" || !req.NoPaidProviders || req.Modality != airoute.ModalityStructured || req.Level != airoute.LevelFast || !req.Needs.Structured || req.Needs.MinContextTokens <= 0 {
		p.t.Fatalf("unexpected inference routing: %+v", req)
	}
	if req.Effort != "low" {
		p.t.Fatalf("layout request must bound the fast profile's effort, got %q", req.Effort)
	}
	if p.offline {
		return memql.ResolvedProvider{}, errors.New("test worker offline")
	}
	return memql.ResolvedProvider{Client: p}, nil
}
func (p *meliLayoutTestProvider) CallChatStructured(ctx context.Context, messages []common.ChatMessage, schema common.StructuredSchema) (string, error) {
	p.calls++
	// Verify the exact assertion the remote agent consumes, on the context
	// reaching inference. Merely attaching an HTTP actor cannot cross a pod.
	authority, ok := auth.ForwardedAuthorityFromContext(ctx)
	actor, err := auth.VerifyForwardedAuthority(authority, time.Now())
	wantRole := auth.RoleReader
	if p.initial {
		wantRole = auth.RoleOwner
	}
	if !ok || err != nil || actor.UserId != p.owner || actor.Role != wantRole ||
		authority.CredentialClass != auth.ForwardedClassUser || authority.AccountId != "my-account" {
		p.t.Fatalf("remote agent could not verify the signed-in actor and account: %+v, %v", authority, err)
	}
	if !schema.Strict || !json.Valid(schema.Schema) || len(messages) != 2 || !strings.Contains(string(schema.Schema), `"segmented"`) || (!p.initial && !strings.Contains(messages[1].Content, "Keep sections recognizable")) || strings.Contains(messages[1].Content, p.owner) {
		p.t.Fatal("request lost structured schema, original instruction, saved feedback, or included identity")
	}
	for _, rule := range []string{
		"collection title and count share one line, for example “Settings · 4 total”",
		"A middle dot separates any additional header metadata",
		"Long header text ends in an ellipsis",
		"layout options button first in the footer of generated views",
		"Meli binds editor actions to the actual draft",
		"actionPlacement applies only to content actions",
		"Use only the field or record name for its title",
		"“Set value · Required”",
		"Field edits use Meli’s existing composer",
		"the exact confirmation supplied by the authorized catalog",
	} {
		if !strings.Contains(messages[0].Content, rule) {
			p.t.Errorf("Fleet prompt is missing %q", rule)
		}
	}
	p.prompt.Recent = nil
	p.prompt.Untried = nil
	if err := json.Unmarshal([]byte(messages[1].Content), &p.prompt); err != nil {
		p.t.Fatal(err)
	}
	out, _ := json.Marshal(p.answer)
	return string(out), nil
}

func TestMeliLayoutGenerationRoute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	reachable, err := dbtest.EnsureSchema(ctx)
	if !reachable {
		dbtest.Unreachable(t, "Meli layout generation", dbtest.DSN(), err)
	}
	if err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer pool.Close()
	a := newAppWithDB(bun.NewDB(pool, pgdialect.New()), nil)
	a.engine = &memql.MemQLEngine{}
	owner := fmt.Sprintf("layout-test-%d", time.Now().UnixNano())
	p := &meliLayoutTestProvider{t: t, owner: owner, answer: settingsLayoutAnswer()}
	a.engine.SetAIResolver(p)
	defer pool.Exec("DELETE FROM memql_contour_scenes WHERE owner_id=$1", owner)
	defer pool.Exec("DELETE FROM memql_meli_scene_generations WHERE owner_id=$1", owner)
	mux := http.NewServeMux()
	a.registerMeliRoutes(mux)
	key := "/meli/scenes/" + strings.Repeat("a", 64)
	ctx = auth.ContextWithCallAccount(ctx, "my-account")
	ctx = verifier.AttachToContext(ctx, &verifier.VerifiedClaims{
		UserId: owner, SessionId: "interactive", Class: verifier.ClassUser, Source: verifier.SourceJWT,
		ClaimsMap: map[string]any{"sub": owner, "role": "reader", "class": verifier.ClassUser},
	})
	post := func(path string, input any, status int) []byte {
		t.Helper()
		payload, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", key+path, bytes.NewReader(payload)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: HTTP %d (want %d), %s", path, w.Code, status, w.Body.String())
		}
		return w.Body.Bytes()
	}
	q := settingsGenerationRequest()
	q.Context.Segmented = true
	untrusted := q
	untrusted.Provider = "kimi-code:k3.1-pro-highspeed"
	post("/regenerate", untrusted, 400)
	q.Provider = "" // Clients may request the Meli default without naming an app.
	post("/feedback", map[string]any{"action": "like", "scene": q.Scene, "reason": "Keep sections recognizable"}, 204)
	post("/feedback", map[string]any{"action": "star", "scene": q.Scene}, 204)
	p.offline = true
	post("/regenerate", q, 503)
	var attempts int
	if err := pool.QueryRow("SELECT count(*) FROM memql_meli_scene_generations WHERE owner_id=$1", owner).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("a missing provider spent quota: count=%d err=%v", attempts, err)
	}
	p.offline = false
	q.Confirmed = false
	post("/regenerate", q, 400)
	q.Confirmed = true
	q.Instruction = "    "
	first := post("/regenerate", q, 200)
	var result meliGeneratedLayout
	if err := json.Unmarshal(first, &result); err != nil || len(result.Scene.Parts) != 1 || result.Scene.Parts[0].Type != "summary" || result.Reply != p.answer.Reply {
		t.Fatalf("wrong result: %s", first)
	}
	if p.prompt.Instruction != defaultMeliLayoutInstruction {
		t.Fatal("blank request did not send the effective default instruction to Fleet")
	}
	q.Instruction = defaultMeliLayoutInstruction
	q.Provider = "kimi-code" // Explicit and default Kimi selection share the same receipt.
	p.offline = true
	if got := post("/regenerate", q, 200); !bytes.Equal(got, first) || p.calls != 1 || p.resolves != 2 {
		t.Fatalf("replay issued an inference: calls=%d resolves=%d", p.calls, p.resolves)
	}
	// Even after reopening the app, the original list and newly generated grid
	// are available to the same user and shape without any client-supplied history.
	p.offline = false
	next := q
	next.Scene = result.Scene
	next.RequestID = "4644c393-57fa-496b-9b1f-679ef7f81bc8"
	next.Instruction = "Could I see a different view?"
	p.answer.Parts[0].Type = "segmented"
	p.answer.SelectionIndicator = "highlight"
	p.answer.Reply = "I placed the choices side by side so you can switch between them."
	second := post("/regenerate", next, 200)
	if p.prompt.Instruction != next.Instruction || len(p.prompt.Recent) != 1 ||
		!slices.Equal(p.prompt.Recent[0].Sections, []string{"records"}) ||
		!slices.Equal(p.prompt.Untried, []string{"segmented"}) || p.calls != 2 {
		t.Fatalf("ordinary request lost the previous list or an untried control: %+v", p.prompt)
	}
	if err := json.Unmarshal(second, &result); err != nil || result.Scene.Parts[0].Type != "segmented" || result.Reply != p.answer.Reply {
		t.Fatalf("wrong second layout: %s", second)
	}
	next.Scene = result.Scene
	next.RequestID = "87f25b1e-6382-47f1-8429-2e13f5bcc1a8"
	next.Instruction = "Please bring back the grid"
	p.answer = settingsLayoutAnswer()
	p.answer.Reply = "I brought back the grid you requested."
	require.NoError(t, json.Unmarshal(post("/regenerate", next, 200), &result))
	require.Equal(t, p.answer.Reply, result.Reply)
	// Two instructions can produce the same scene. Their words stay on their own receipts.
	require.Equal(t, first, post("/regenerate", q, 200))
	if p.calls != 3 || len(p.prompt.Recent) != 2 || len(p.prompt.Untried) != 0 {
		t.Fatalf("explicit return to an earlier design: calls=%d, prompt=%+v", p.calls, p.prompt)
	}
	q.Instruction = "Group these settings in a grid"
	post("/regenerate", q, 400)

	// Fill the remaining slots using only this isolated test owner. A quota
	// refusal has no paid receipt, so the same UUID can be tried after reset.
	var reset time.Time
	for i := p.calls; i < contourDailyLimit; i++ {
		_, reset, err = claimContourGeneration(ctx, pool, owner, "other", "shape", fmt.Sprintf("48919b1c-76a6-4c40-8742-%012d", i), "sample")
		if err != nil {
			t.Fatal(err)
		}
	}
	q = settingsGenerationRequest()
	q.RequestID = "70575e48-2003-43a7-88d6-8f682e900992"
	var limited meliLayoutProblem
	if err := json.Unmarshal(post("/regenerate", q, 429), &limited); err != nil || limited.Code != "daily_layout_limit" ||
		limited.Recovery.RetryAt != reset.UTC().Format(time.RFC3339Nano) || p.calls != 3 {
		t.Fatalf("quota crossed Fleet dispatch or lost the DB reset: %+v, calls=%d, err=%v", limited, p.calls, err)
	}
	if _, err := pool.ExecContext(ctx, "UPDATE memql_meli_scene_generations SET started_at=started_at-interval '1 day' WHERE owner_id=$1", owner); err != nil {
		t.Fatal(err)
	}
	post("/regenerate", q, 200)
	if p.calls != 4 {
		t.Fatalf("explicit retry after reset called Fleet %d times", p.calls)
	}
}

func TestMeliInitialLayoutDailyWorkRoute(t *testing.T) {
	engine, db := workTemplateDBEngineAndDB(t)
	gate, err := database.NewGatePool(dbtest.DSN(), 3)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Close() })
	a := newAppWithDB(db, nil)
	a.db.Gate = gate
	a.engine = engine
	owner := fmt.Sprintf("cold-work-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, table := range []string{"memql_meli_scene_generations", "memql_contour_scenes", "memql_meli_surface_work"} {
			_, _ = db.DB.Exec("DELETE FROM "+table+" WHERE owner_id=$1", owner)
		}
		_, _ = db.DB.Exec(`DELETE FROM "MemoryNodes" WHERE payload->>'ownerUserId' IN ($1,'v1:identity:user:'||$1)`, owner)
	})
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: owner, Role: auth.RoleOwner})
	ctx = auth.ContextWithToken(ctx, &auth.TokenInfo{Subject: owner})
	ctx = auth.ContextWithCallAccount(ctx, "my-account")
	ctx = verifier.AttachToContext(ctx, &verifier.VerifiedClaims{UserId: owner, Class: verifier.ClassUser,
		Source: verifier.SourceJWT, SessionId: "interactive", ClaimsMap: map[string]any{"sub": owner, "role": "owner", "class": verifier.ClassUser}})
	day := time.Now().UTC()
	scope := contourDigest([]byte("{}"))
	settings, err := a.surfaceStore().open(ctx, owner, scope, "settings", "UTC", "", day)
	require.NoError(t, err)
	apps, err := a.surfaceStore().open(ctx, owner, scope, "apps", "UTC", "", day)
	require.NoError(t, err)
	provider := &meliLayoutTestProvider{t: t, owner: owner, initial: true, answer: settingsLayoutAnswer()}
	engine.SetAIResolver(provider)
	mux := http.NewServeMux()
	a.registerMeliRoutes(mux)
	key := "/meli/scenes/" + strings.Repeat("b", 64)
	call := func(method, path string, body any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		r := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		if status != 200 {
			return nil
		}
		var state map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &state))
		return state
	}
	q := settingsGenerationRequest()
	q.Context.View = "Settings"
	q.WorkGoalID = settings.GoalID
	call("POST", key+"/initialize", q, 400)
	q.Confirmed = false
	q.Instruction = ""
	q.WorkGoalID = apps.GoalID
	call("POST", key+"/initialize", q, 403)
	require.Zero(t, provider.resolves)
	q.WorkGoalID = settings.GoalID
	first := call("POST", key+"/initialize", q, 200)
	require.NotNil(t, first["default"])
	require.NotContains(t, first["default"], "subtitle")
	require.NotContains(t, first["default"], "reply")
	require.Empty(t, first["liked"])
	require.Equal(t, 1, provider.calls)
	provider.offline = true
	q.RequestID = "a5b79e90-421e-4950-86db-f8c139f84b42"
	require.Equal(t, first, call("POST", key+"/initialize", q, 200))
	tomorrow, err := a.surfaceStore().open(ctx, owner, scope, "settings", "UTC", "", day.Add(24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, first, call("GET", key+"?workSurface=settings&workGoalId="+tomorrow.GoalID, nil, 200))
	for _, tc := range []struct{ goal, source string }{{settings.GoalID, "fleet"}, {tomorrow.GoalID, "saved"}} {
		var source string
		require.NoError(t, db.DB.QueryRowContext(ctx, `SELECT source FROM memql_meli_surface_work WHERE goal_id=$1`, tc.goal).Scan(&source))
		require.Equal(t, tc.source, source)
	}
	require.Equal(t, 1, provider.resolves)
	require.Equal(t, 1, provider.calls)
}
