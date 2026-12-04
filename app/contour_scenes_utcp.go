//go:build utcp

package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

type contourPart struct {
	Type   string   `json:"type"`
	Fields []string `json:"fields"`
}
type contourLayout struct {
	GroupBy            string `json:"groupBy,omitempty"`
	SectionGap         string `json:"sectionGap,omitempty"`
	RowDensity         string `json:"rowDensity,omitempty"`
	ActionPlacement    string `json:"actionPlacement,omitempty"`
	PageSize           *int   `json:"pageSize,omitempty"`
	RowDividers        string `json:"rowDividers,omitempty"`
	SelectionIndicator string `json:"selectionIndicator,omitempty"`
	ChoiceIcons        string `json:"choiceIcons,omitempty"`
}
type contourScene struct {
	Version int            `json:"version"`
	Kind    string         `json:"kind"`
	Fields  []string       `json:"fields"`
	Accent  string         `json:"accent"`
	Parts   []contourPart  `json:"parts,omitempty"`
	Layout  *contourLayout `json:"layout,omitempty"`
}

var contourFieldName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`)
var contourSensitiveName = regexp.MustCompile(`(?i)(password|passphrase|secret|bearer|token|credential|private.?key|authorization|^(__proto__|constructor|prototype)$)`)

func validContourFields(fields []string) bool {
	if fields == nil || len(fields) > 16 {
		return false
	}
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		if !contourFieldName.MatchString(field) || contourSensitiveName.MatchString(field) || seen[field] {
			return false
		}
		seen[field] = true
	}
	return true
}
func (s contourScene) valid() bool {
	if s.Version != 1 || !slices.Contains([]string{"collection", "relation", "detail", "form", "status"}, s.Kind) || !slices.Contains([]string{"fern", "amber", "blue"}, s.Accent) || !validContourFields(s.Fields) || len(s.Parts) > 8 {
		return false
	}
	if layout := s.Layout; layout != nil {
		if (layout.GroupBy != "" && !slices.Contains(s.Fields, layout.GroupBy)) || !slices.Contains([]string{"", "wide", "normal"}, layout.SectionGap) || !slices.Contains([]string{"", "compact", "normal"}, layout.RowDensity) ||
			!slices.Contains([]string{"", "above", "below"}, layout.ActionPlacement) ||
			!slices.Contains([]string{"", "none", "line"}, layout.RowDividers) ||
			!slices.Contains([]string{"", "circle", "check", "highlight"}, layout.SelectionIndicator) ||
			!slices.Contains([]string{"", "auto", "show", "hide", "only"}, layout.ChoiceIcons) ||
			(layout.ChoiceIcons == "only" && (len(s.Parts) != 1 || s.Parts[0].Type != "segmented")) ||
			(layout.PageSize != nil && (*layout.PageSize < 1 || *layout.PageSize > 24)) {
			return false
		}
	}
	if l := s.Layout; l != nil && (l.SelectionIndicator != "" || l.ChoiceIcons != "") &&
		(s.Kind != "collection" || !slices.ContainsFunc(s.Parts, func(p contourPart) bool {
			return p.Type == "records" || p.Type == "summary" || p.Type == "segmented"
		})) {
		return false
	}
	for _, part := range s.Parts {
		if !slices.Contains([]string{"summary", "records", "segmented", "metrics", "relations", "status", "diagram"}, part.Type) || !validContourFields(part.Fields) {
			return false
		}
		if part.Type == "segmented" && (len(s.Parts) != 1 || len(part.Fields) == 0 ||
			(s.Layout != nil && (s.Layout.PageSize != nil || s.Layout.RowDividers == "line" ||
				(s.Layout.SelectionIndicator != "" && s.Layout.SelectionIndicator != "highlight")))) {
			return false
		}
		for _, f := range part.Fields {
			if !slices.Contains(s.Fields, f) {
				return false
			}
		}
	}
	return true
}

func contourDigest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func (a *App) registerMeliRoutes(mux *http.ServeMux) {
	a.registerMeliHistoryRoutes(mux)
	mux.Handle("POST /meli/incidents", newMeliIncidentHandler(a.Logger))
	mux.HandleFunc("GET /meli/suggestions", a.meliSuggestions)
	mux.HandleFunc("PATCH /meli/suggestions/preferences", a.meliSuggestions)
	mux.HandleFunc("POST /meli/suggestions/{id}/{action}", a.meliSuggestions)
	mux.HandleFunc("GET /meli/apps", a.meliApps)
	mux.HandleFunc("POST /meli/investigations", a.contourInvestigation)
	mux.HandleFunc("POST /meli/scenes/{shape}/regenerate", a.regenerateMeliScene)
	mux.HandleFunc("GET /meli/scenes/{shape}/session-layouts", a.meliSessionLayouts)
	mux.HandleFunc("POST /meli/scenes/{shape}/usage", a.meliLayoutUsage)
	mux.HandleFunc("POST /meli/scenes/{shape}/preview", a.previewMeliLayout)
	mux.HandleFunc("POST /meli/scenes/{shape}/cancel", a.cancelMeliLayout)
	mux.HandleFunc("POST /meli/scenes/{shape}/initialize", a.initializeMeliScene)
	mux.HandleFunc("GET /meli/scenes/{shape}", a.contourSceneRequest)
	mux.HandleFunc("PUT /meli/scenes/{shape}", a.contourSceneRequest)
	mux.HandleFunc("POST /meli/scenes/{shape}/feedback", a.contourSceneRequest)
}

func contourIdentity(w http.ResponseWriter, r *http.Request) (owner, scope, shape string, ok bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	claims, verified := verifier.VerifiedFromContext(r.Context())
	if !verified || claims == nil || claims.Source != verifier.SourceJWT || (claims.Class != "" && claims.Class != verifier.ClassUser) || claims.SessionId == "" || claims.UserId == "" {
		http.Error(w, "Sign in to use saved views", http.StatusForbidden)
		return
	}
	if ac, present := auth.AccessFromContext(r.Context()); present && ac.UserId != claims.UserId {
		http.Error(w, "Sign in to use saved views", http.StatusForbidden)
		return
	}
	shape = r.PathValue("shape")
	decoded, err := hex.DecodeString(shape)
	if err != nil || len(decoded) != sha256.Size || strings.ToLower(shape) != shape {
		http.Error(w, "Invalid schema hash", http.StatusBadRequest)
		return
	}
	// The verifier derives partitions and user ID from the signed token. An empty
	// partition map identifies the user's cluster-wide context.
	partitions := claims.Partitions
	if partitions == nil {
		partitions = map[string]string{}
	}
	scopeBytes, _ := json.Marshal(partitions)
	return claims.UserId, contourDigest(scopeBytes), shape, true
}

func (a *App) contourSceneRequest(w http.ResponseWriter, r *http.Request) {
	owner, scope, shape, ok := contourIdentity(w, r)
	if !ok {
		return
	}
	workGoal := r.URL.Query().Get("workGoalId")
	if workGoal != "" {
		if err := a.validateMeliWorkScene(r, workGoal, r.URL.Query().Get("workSurface")); err != nil {
			http.Error(w, "This work view is unavailable.", http.StatusForbidden)
			return
		}
	}
	var input contourFeedback
	if r.Method != http.MethodGet {
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" {
			http.Error(w, "Send application/json", http.StatusUnsupportedMediaType)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !input.valid(r.Method) {
			http.Error(w, "Invalid scene descriptor", http.StatusBadRequest)
			return
		}
	}
	db := a.db.BunDB()
	if db == nil {
		a.meliUnavailable(w, r, "Scene store unavailable", nil)
		return
	}
	if r.Method != http.MethodGet {
		if err := input.persist(r.Context(), db.DB, owner, scope, shape); err != nil {
			a.meliUnavailable(w, r, "Could not save view", err)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	a.writeContourSceneState(w, r, db.DB, owner, scope, shape, workGoal)
}

func (a *App) writeContourSceneState(w http.ResponseWriter, r *http.Request, db *sql.DB, owner, scope, shape, workGoal string) {
	// Registration may have raced another browser or an explicit vote. Both
	// GET and PUT return the current winner and its authoritative badges.
	var current json.RawMessage
	rejected := []json.RawMessage{}
	liked := []json.RawMessage{}
	var starred json.RawMessage
	source := "saved"
	// Feedback order determines the opening layout, while history shows the
	// most recently saved descriptors first, including neutral alternatives.
	type savedVersion struct {
		descriptor json.RawMessage
		updated    time.Time
	}
	var history []savedVersion
	rows, err := db.QueryContext(r.Context(), `SELECT descriptor,preference,starred,COALESCE(initial_work_goal,''),updated_at FROM memql_contour_scenes
    WHERE `+contourKey+` ORDER BY `+contourPreferenceOrder, owner, scope, shape)
	if err != nil {
		a.meliUnavailable(w, r, "Could not read saved views", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var raw json.RawMessage
		var pref int
		var star bool
		var origin string
		var updated time.Time
		if err := rows.Scan(&raw, &pref, &star, &origin, &updated); err != nil {
			a.meliUnavailable(w, r, "Could not read view", err)
			return
		}
		history = append(history, savedVersion{raw, updated})
		if workGoal != "" && origin == workGoal {
			source = "fleet"
		}
		if star {
			starred = raw
			current = raw
		}
		if pref > 0 {
			liked = append(liked, raw)
		}
		if pref < 0 {
			rejected = append(rejected, raw)
		} else if current == nil {
			current = raw
		}
	}
	if err := rows.Err(); err != nil {
		a.meliUnavailable(w, r, "Could not read views", err)
		return
	}
	if workGoal != "" && current != nil {
		if err := a.recordMeliWorkScene(r, workGoal, shape, source); err != nil {
			a.meliUnavailable(w, r, "Could not finish opening this work view.", err)
			return
		}
	}
	slices.SortStableFunc(history, func(a, b savedVersion) int { return b.updated.Compare(a.updated) })
	versions := make([]json.RawMessage, len(history))
	for i, version := range history {
		versions[i] = version.descriptor
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"versions": versions, "default": starred, "scene": current, "rejected": rejected, "liked": liked, "starred": starred})
}

var errContourRejected = errors.New("rejected view")

type contourFeedback struct {
	Scene         contourScene `json:"scene"`
	PreviousShape string       `json:"previousShape,omitempty"`
	Liked         *bool        `json:"liked,omitempty"`
	Action        string       `json:"action,omitempty"`
	Reason        string       `json:"reason,omitempty"`
}

func (f *contourFeedback) valid(method string) bool {
	if !f.Scene.valid() {
		return false
	}
	f.Reason = strings.TrimSpace(f.Reason)
	if utf8.RuneCountInString(f.Reason) > 1000 || strings.ContainsRune(f.Reason, 0) {
		return false
	}
	if method == http.MethodPut {
		if f.PreviousShape != "" {
			hash, err := hex.DecodeString(f.PreviousShape)
			if err != nil || len(hash) != sha256.Size || f.PreviousShape != strings.ToLower(f.PreviousShape) {
				return false
			}
		}
		return f.Liked == nil && f.Action == "" && f.Reason == ""
	}
	if f.PreviousShape != "" {
		return false
	}
	if f.Liked != nil {
		if f.Action != "" {
			return false
		}
		f.Action = "dislike"
		if *f.Liked {
			f.Action = "like"
		}
	}
	switch f.Action {
	case "like", "dislike":
		return true
	case "default", "star", "unstar":
		return f.Reason == ""
	}
	return false
}

const insertContourScene = `INSERT INTO memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash,descriptor)
 VALUES ($1,$2,$3,$4,$5::jsonb) ON CONFLICT DO NOTHING`
const contourPreferenceOrder = `starred DESC,preference DESC,selected DESC,updated_at DESC,scene_hash`
const contourKey = `owner_id=$1 AND account_scope=$2 AND schema_hash=$3`
const contourRow = contourKey + ` AND scene_hash=$4`

func lockContourScene(ctx context.Context, tx *sql.Tx, owner, scope, shape string) error {
	// Votes, default selection and completed generations share this lock so the unique
	// defaults and the rejection check survive concurrent requests to replicas.
	lockID, _ := json.Marshal([]string{owner, scope, shape})
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, string(lockID))
	return err
}

func (f contourFeedback) persist(ctx context.Context, db *sql.DB, owner, scope, shape string) error {
	raw, err := json.Marshal(f.Scene)
	if err != nil {
		return err
	}
	shown := contourDigest(raw)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockContourScene(ctx, tx, owner, scope, shape); err != nil {
		return err
	}
	if err = f.register(ctx, tx, owner, scope, shape, shown, raw); err != nil {
		return err
	}
	if f.Action == "" {
		return tx.Commit()
	}
	switch f.Action {
	case "unstar":
		// Older clients send this toggle. Preserve their current default.
	case "default", "star":
		if _, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET starred=false WHERE `+contourKey+` AND starred AND scene_hash<>$4`, owner, scope, shape, shown); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET starred=true,updated_at=clock_timestamp() WHERE `+contourRow, owner, scope, shape, shown)
	case "like", "dislike":
		pref := 1
		if f.Action == "dislike" {
			pref = -1
		}
		var reasons []string
		// A bare vote retains earlier notes of the same kind. Changing the vote
		// retires the reasons for the previous vote.
		var old int
		var blob []byte
		if err = tx.QueryRowContext(ctx, `SELECT preference,reasons FROM memql_contour_scenes WHERE `+contourRow, owner, scope, shape, shown).Scan(&old, &blob); err != nil {
			return err
		}
		if old == pref {
			if err = json.Unmarshal(blob, &reasons); err != nil {
				return err
			}
		}
		if f.Reason != "" && !slices.Contains(reasons, f.Reason) {
			reasons = append(reasons, f.Reason)
		}
		if len(reasons) > 4 {
			reasons = reasons[len(reasons)-4:]
		}
		if reasons == nil {
			reasons = []string{}
		}
		notes, _ := json.Marshal(reasons)
		_, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET preference=$5,selected=selected AND $5=1,reasons=$6::jsonb,updated_at=clock_timestamp() WHERE `+contourRow, owner, scope, shape, shown, pref, string(notes))
	default:
		return errors.New("invalid scene feedback action")
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// The shape lock covers this check and insert, plus every explicit preference
// change and generated fallback. Once initialized, the view keeps its
// chosen default until an explicit replacement.
func (f contourFeedback) register(ctx context.Context, tx *sql.Tx, owner, scope, shape, hash string, raw []byte) error {
	var existing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memql_contour_scenes WHERE `+contourKey+`)`, owner, scope, shape).Scan(&existing); err != nil {
		return err
	}
	if existing {
		_, err := tx.ExecContext(ctx, insertContourScene, owner, scope, shape, hash, string(raw))
		return err
	}
	preference, notes := 0, "[]"
	if f.PreviousShape != "" {
		// A legacy deck is the same view. Carry its existing preference (and
		// written reasons) only when its selected descriptor is migrated.
		var prior, reasons []byte
		var vote int
		err := tx.QueryRowContext(ctx, `SELECT descriptor,preference,reasons FROM memql_contour_scenes
			WHERE `+contourKey+` ORDER BY `+contourPreferenceOrder+` LIMIT 1`, owner, scope, f.PreviousShape).Scan(&prior, &vote, &reasons)
		switch {
		case err == nil:
			preference = 0
			var scene contourScene
			if err := json.Unmarshal(prior, &scene); err != nil {
				return err
			}
			if migratedContourScene(scene, f.Scene) {
				preference, notes = vote, string(reasons)
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash,descriptor,preference,starred,reasons)
		VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7,$8::jsonb)`, owner, scope, shape, hash, string(raw), preference, true, notes)
	return err
}

// Older decks stored the automatic row/card counts explicitly. fetchScene
// drops that count when migrating, retaining the rest of the descriptor.
func migratedContourScene(prior, next contourScene) bool {
	if prior.Layout != nil && prior.Layout.PageSize != nil && (next.Layout == nil || next.Layout.PageSize == nil) {
		if size := *prior.Layout.PageSize; size == 4 || size == 6 {
			l := *prior.Layout
			l.PageSize = nil
			prior.Layout = &l
		}
	}
	return equivalentMeliLayout(prior, next)
}
