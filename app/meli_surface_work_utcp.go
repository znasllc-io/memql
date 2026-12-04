//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/workjournal"
)

type meliDirectoryRail struct {
	Groups []meliDirectoryGroup `json:"groups"`
	Active *int                 `json:"active"`
}
type meliDirectoryGroup struct {
	Query       *string `json:"query"`
	Start       *int    `json:"start"`
	Root        *int    `json:"root,omitempty"`
	Destination string  `json:"destination,omitempty"`
	Limit       *int    `json:"limit,omitempty"`
	Origin      *int    `json:"origin,omitempty"`
	After       *struct {
		Group string `json:"group"`
		Start *int   `json:"start,omitempty"`
	} `json:"after,omitempty"`
}
type meliRailState struct {
	Rail        json.RawMessage `json:"rail,omitempty"`
	RailVersion int64           `json:"railVersion"`
}
type meliSurfaceSession struct {
	GoalID         string `json:"goalId"`
	ConversationID string `json:"conversationId"`
	Day            string `json:"day"`
	meliRailState
}

var meliSurfaceGoal = regexp.MustCompile(`^v1:work:goal:[a-f0-9]{32}$`)
var meliSurfaceShape = regexp.MustCompile(`^[a-f0-9]{64}$`)
var meliRailGroupID = regexp.MustCompile(`^search-([0-9]{1,3})(/layout-([0-9]{1,6}|[a-f0-9-]{36}(-source)?))?$`)
var errMeliWorkInput = errors.New("invalid directory work selection")

func (rail *meliDirectoryRail) valid(surface string) bool {
	if rail == nil || rail.Active == nil || len(rail.Groups) == 0 || len(rail.Groups) > 128 || *rail.Active < 0 || *rail.Active >= len(rail.Groups) {
		return false
	}
	validOffset := func(v *int) bool { return v == nil || *v >= 0 && *v <= 1_000_000 }
	for i, g := range rail.Groups {
		if g.Query == nil || utf8.RuneCountInString(*g.Query) > 256 || g.Start == nil || !validOffset(g.Start) || !validOffset(g.Origin) ||
			g.Limit != nil && (*g.Limit < 1 || *g.Limit > 24) || g.Root != nil && (*g.Root < 0 || *g.Root >= i) ||
			g.Destination != "" && (surface != "settings" || g.Destination != "workspace") {
			return false
		}
		if i == 0 && (*g.Query != "" || g.Destination != "" || g.After != nil) {
			return false
		}
		if g.After != nil {
			m := meliRailGroupID.FindStringSubmatch(g.After.Group)
			if m == nil || !validOffset(g.After.Start) {
				return false
			}
			var source int
			if _, err := fmt.Sscan(m[1], &source); err != nil || source >= i {
				return false
			}
		}
	}
	return true
}

func meliSurfaceScope(r *http.Request) string {
	claims, ok := verifier.VerifiedFromContext(r.Context())
	var parts map[string]string
	if ok && claims != nil {
		parts = claims.Partitions
	}
	if parts == nil {
		parts = map[string]string{}
	}
	wire, _ := json.Marshal(parts)
	return contourDigest(wire)
}

func (a *App) meliSurfaceWork(w http.ResponseWriter, r *http.Request, surface string) {
	ac, ok := a.meliReader(w, r)
	if !ok {
		return
	}
	ctx := auth.ContextWithAccess(r.Context(), ac)
	if !a.engine.PersonalAppCapable(ctx, "ask") {
		http.Error(w, "Work access is required", http.StatusForbidden)
		return
	}
	if a.db == nil || a.db.BunDB() == nil {
		a.meliUnavailable(w, r, "Directory work is unavailable", nil)
		return
	}
	media, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaErr != nil || media != "application/json" {
		http.Error(w, "Use a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	var result any
	var err error
	status := http.StatusOK
	svc := a.surfaceStore()
	owner, scope := memql.BareShortId(ac.UserId), meliSurfaceScope(r)
	if r.Method == http.MethodPut {
		var q struct {
			RailVersion *int64             `json:"railVersion"`
			Rail        *meliDirectoryRail `json:"rail"`
		}
		goal := r.PathValue("goalId")
		if d.Decode(&q) != nil || d.Decode(&struct{}{}) != io.EOF || q.RailVersion == nil || *q.RailVersion < 0 || !q.Rail.valid(surface) || !meliSurfaceGoal.MatchString(goal) {
			http.Error(w, "Invalid directory rail", 400)
			return
		}
		data, _ := json.Marshal(q.Rail)
		result, status, err = svc.putRail(ctx, owner, scope, surface, goal, *q.RailVersion, data)
	} else {
		var q struct {
			Timezone string `json:"tz"`
			GoalID   string `json:"goalId"`
		}
		if d.Decode(&q) != nil || d.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid directory work request", 400)
			return
		}
		result, err = svc.open(ctx, owner, scope, surface, q.Timezone, q.GoalID, time.Now())
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "This work is unavailable", 404)
	case errors.Is(err, errMeliWorkInput):
		http.Error(w, "Invalid directory work selection", 400)
	case err != nil:
		a.meliUnavailable(w, r, "Could not open directory work", err)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(result)
	}
}

type meliWorkStore struct {
	db, gate *sql.DB
	engine   *memql.MemQLEngine
}

func (a *App) surfaceStore() meliWorkStore {
	return meliWorkStore{a.db.BunDB().DB, a.db.GateDB(), a.engine}
}
func (s meliWorkStore) journal() *workjournal.Journal {
	return workjournal.New(workjournal.ExecutorFunc(func(ctx context.Context, q string) (any, error) { return s.engine.Execute(ctx, q) }), s.engine.Logger, "meli").WithRunnerOwnedLiveness()
}

var meliWorkSteps = []workjournal.StepDecl{
	{Key: "present", Kind: workjournal.KindDeterministic, StepType: "exec", Call: map[string]any{"construct": "meliDirectory"}},
}

func (s meliWorkStore) get(ctx context.Context, owner, scope, surface, goal string) (d meliSurfaceSession, err error) {
	var rail []byte
	err = s.db.QueryRowContext(ctx, `SELECT goal_id,conversation_id,to_char(work_day,'YYYY-MM-DD'),rail,rail_version FROM memql_meli_surface_work WHERE owner_id=$1 AND account_scope=$2 AND surface=$3 AND goal_id=$4`, owner, scope, surface, goal).Scan(&d.GoalID, &d.ConversationID, &d.Day, &rail, &d.RailVersion)
	d.Rail = rail
	return
}
func (s meliWorkStore) open(ctx context.Context, owner, scope, surface, zone, existing string, now time.Time) (meliSurfaceSession, error) {
	var zero meliSurfaceSession
	if surface != "settings" && surface != "apps" || len(zone) > 128 || zone == "Local" {
		return zero, errMeliWorkInput
	}
	if zone == "" {
		zone = "UTC"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return zero, errMeliWorkInput
	}
	if existing != "" {
		if !meliSurfaceGoal.MatchString(existing) {
			return zero, errMeliWorkInput
		}
		return s.get(ctx, owner, scope, surface, existing)
	}
	day := now.In(loc).Format(time.DateOnly)
	key, _ := json.Marshal([]string{owner, scope, surface, day})
	title := "Settings"
	if surface == "apps" {
		title = "Apps"
	}
	work := workjournal.Work{OwnerUserID: owner, Template: "meliDirectory", Statement: title, GoalKey: contourDigest(key), RunKey: "open", Steps: meliWorkSteps,
		Input: map[string]any{"surface": surface, "day": day}}
	goal, run, err := workjournal.IDs(work)
	if err != nil {
		return zero, err
	}
	goal = "v1:work:goal:" + goal
	if prior, err := s.get(ctx, owner, scope, surface, goal); !errors.Is(err, sql.ErrNoRows) {
		return prior, err
	}
	release, err := memql.AcquireWriteGate(ctx, s.gate, "meli-surface/"+goal)
	if err != nil {
		return zero, err
	}
	defer release()
	if prior, err := s.get(ctx, owner, scope, surface, goal); !errors.Is(err, sql.ErrNoRows) {
		return prior, err
	}
	// Every side effect has the same stable ID on replay after a lost connection.
	call, err := parser.RenderCall("createAskConversation", map[string]any{"requestId": "meli-" + work.GoalKey, "title": title})
	if err != nil {
		return zero, err
	}
	res, err := s.engine.Execute(ctx, "mutation "+call)
	if err != nil {
		return zero, err
	}
	rows := memql.MaterializeRows(res.OutputPayload())
	if len(rows) != 1 {
		return zero, errors.New("missing directory conversation")
	}
	conversation, ok := rows[0]["id"].(string)
	if !ok || conversation == "" {
		return zero, errors.New("missing directory conversation id")
	}
	work.Input["conversation"] = map[string]any{"id": conversation}
	if _, err = s.journal().Begin(ctx, work); err != nil {
		return zero, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO memql_meli_surface_work(owner_id,account_scope,surface,work_day,goal_id,run_id,conversation_id,opened_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`, owner, scope, surface, day, goal, run, conversation, now.UTC())
	if err != nil {
		return zero, err
	}
	return s.get(ctx, owner, scope, surface, goal)
}
func (s meliWorkStore) putRail(ctx context.Context, owner, scope, surface, goal string, version int64, data []byte) (meliRailState, int, error) {
	var state meliRailState
	var raw []byte
	err := s.db.QueryRowContext(ctx, `UPDATE memql_meli_surface_work SET rail=$6::jsonb,rail_version=rail_version+1 WHERE owner_id=$1 AND account_scope=$2 AND surface=$3 AND goal_id=$4 AND rail_version=$5 RETURNING rail,rail_version`, owner, scope, surface, goal, version, string(data)).Scan(&raw, &state.RailVersion)
	if errors.Is(err, sql.ErrNoRows) {
		current, e := s.get(ctx, owner, scope, surface, goal)
		return current.meliRailState, 409, e
	}
	state.Rail = raw
	return state, 200, err
}

// Only an authenticated scene handler supplies source after resolving the actual
// selected scene. The browser cannot issue or overwrite a harness completion.
func (a *App) meliWorkActor(r *http.Request) (context.Context, string, error) {
	claims, ok := verifier.VerifiedFromContext(r.Context())
	if !ok || claims == nil || claims.Source != verifier.SourceJWT || claims.UserId == "" || claims.SessionId == "" ||
		(claims.Class != "" && claims.Class != verifier.ClassUser) {
		return nil, "", memql.ErrMeliHistoryAccess
	}
	ac, ok := auth.AccessFromContext(r.Context())
	if !ok {
		ac = auth.FallbackFromClaims(claims.ClaimsMap)
	}
	if ac == nil || ac.UserId != claims.UserId || a.engine == nil || a.db == nil || a.db.BunDB() == nil {
		return nil, "", memql.ErrMeliHistoryAccess
	}
	ctx := auth.ContextWithAccess(r.Context(), ac)
	if !a.engine.PersonalAppCapable(ctx, "ask") {
		return nil, "", memql.ErrMeliHistoryAccess
	}
	return ctx, memql.BareShortId(ac.UserId), nil
}

func (a *App) validateMeliWorkScene(r *http.Request, goal, surface string) error {
	if !meliSurfaceGoal.MatchString(goal) || (surface != "" && surface != "settings" && surface != "apps") {
		return errMeliWorkInput
	}
	ctx, owner, err := a.meliWorkActor(r)
	if err != nil {
		return err
	}
	var one int
	return a.db.BunDB().DB.QueryRowContext(ctx, `SELECT 1 FROM memql_meli_surface_work WHERE owner_id=$1 AND account_scope=$2 AND goal_id=$3 AND ($4='' OR surface=$4)`, owner, meliSurfaceScope(r), goal, surface).Scan(&one)
}

func (a *App) recordMeliWorkScene(r *http.Request, goal, shape, source string) error {
	if goal == "" {
		return nil
	}
	ctx, owner, err := a.meliWorkActor(r)
	if err != nil {
		return err
	}
	return a.surfaceStore().finish(ctx, owner, meliSurfaceScope(r), goal, shape, source)
}
func (s meliWorkStore) finish(ctx context.Context, owner, scope, goal, shape, source string) error {
	if !meliSurfaceGoal.MatchString(goal) || !meliSurfaceShape.MatchString(shape) || source != "saved" && source != "fleet" {
		return errMeliWorkInput
	}
	release, err := memql.AcquireWriteGate(ctx, s.gate, "meli-surface/"+goal)
	if err != nil {
		return err
	}
	defer release()
	var run, previous string
	var opened time.Time
	err = s.db.QueryRowContext(ctx, `SELECT run_id,opened_at,source FROM memql_meli_surface_work WHERE owner_id=$1 AND account_scope=$2 AND goal_id=$3`, owner, scope, goal).Scan(&run, &opened, &previous)
	if err != nil || previous != "" {
		return err
	}
	handle := s.journal().Reopen(owner, goal, run, meliWorkSteps, opened)
	step, err := handle.Step(ctx, "present")
	if err != nil {
		return err
	}
	outcome := map[string]any{"source": source, "shape": shape}
	if err = step.Done(ctx, outcome); err != nil {
		return err
	}
	if err = handle.Succeeded(ctx, outcome); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE memql_meli_surface_work SET source=$1,scene_shape=$2 WHERE goal_id=$3 AND owner_id=$4 AND account_scope=$5`, source, shape, goal, owner, scope)
	return err
}
