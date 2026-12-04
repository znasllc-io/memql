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

	"github.com/znasllc-io/memql/component/identity/verifier"
)

type contourPart struct {
	Type   string   `json:"type"`
	Fields []string `json:"fields"`
}
type contourLayout struct {
	GroupBy         string `json:"groupBy,omitempty"`
	SectionGap      string `json:"sectionGap,omitempty"`
	RowDensity      string `json:"rowDensity,omitempty"`
	ActionPlacement string `json:"actionPlacement,omitempty"`
	PageSize        *int   `json:"pageSize,omitempty"`
	RowDividers     string `json:"rowDividers,omitempty"`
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
			(layout.PageSize != nil && (*layout.PageSize < 1 || *layout.PageSize > 24)) {
			return false
		}
	}
	for _, part := range s.Parts {
		if !slices.Contains([]string{"summary", "records", "metrics", "relations", "status", "diagram"}, part.Type) || !validContourFields(part.Fields) {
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
	mux.HandleFunc("GET /meli/scenes/{shape}", a.contourSceneRequest)
	mux.HandleFunc("PUT /meli/scenes/{shape}", a.contourSceneRequest)
	mux.HandleFunc("POST /meli/scenes/{shape}/feedback", a.contourSceneRequest)
}

func (a *App) contourSceneRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	claims, ok := verifier.VerifiedFromContext(r.Context())
	if !ok || claims == nil || claims.Source != verifier.SourceJWT || (claims.Class != "" && claims.Class != verifier.ClassUser) || claims.SessionId == "" || claims.UserId == "" {
		http.Error(w, "Sign in to use saved views", http.StatusForbidden)
		return
	}
	shape := r.PathValue("shape")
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
	scope := contourDigest(scopeBytes)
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
	if r.Method == http.MethodGet {
		var current json.RawMessage
		rejected := []json.RawMessage{}
		rows, err := db.DB.QueryContext(r.Context(), `SELECT descriptor,preference FROM memql_contour_scenes
    WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 ORDER BY selected DESC,preference DESC,updated_at DESC,scene_hash`, claims.UserId, scope, shape)
		if err != nil {
			a.meliUnavailable(w, r, "Could not read saved views", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var raw json.RawMessage
			var pref int
			if err := rows.Scan(&raw, &pref); err != nil {
				a.meliUnavailable(w, r, "Could not read view", err)
				return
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
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"scene": current, "rejected": rejected})
		return
	}
	if err := input.persist(r.Context(), db.DB, claims.UserId, scope, shape); err != nil {
		if errors.Is(err, errContourRejected) {
			http.Error(w, "That view was previously disliked", http.StatusConflict)
			return
		}
		a.meliUnavailable(w, r, "Could not save view", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var errContourRejected = errors.New("rejected view")

type contourFeedback struct {
	Scene       contourScene  `json:"scene"`
	Liked       *bool         `json:"liked,omitempty"`
	Action      string        `json:"action,omitempty"`
	Replacement *contourScene `json:"replacement,omitempty"`
}

func (f *contourFeedback) valid(method string) bool {
	if !f.Scene.valid() || f.Replacement != nil && !f.Replacement.valid() {
		return false
	}
	if method == http.MethodPut {
		return f.Liked == nil && f.Action == "" && f.Replacement == nil
	}
	if f.Liked != nil {
		if f.Action != "" || f.Replacement != nil {
			return false
		}
		f.Action = "dislike"
		if *f.Liked {
			f.Action = "like"
		}
	}
	if !slices.Contains([]string{"like", "dislike", "regenerate"}, f.Action) {
		return false
	}
	if f.Action == "regenerate" && f.Replacement == nil {
		return false
	}
	if f.Replacement != nil && f.Action != "like" {
		shown, _ := json.Marshal(f.Scene)
		next, _ := json.Marshal(f.Replacement)
		if string(shown) == string(next) {
			return false
		}
	}
	return true
}

func (f contourFeedback) persist(ctx context.Context, db *sql.DB, owner, scope, shape string) error {
	raw, _ := json.Marshal(f.Scene)
	shown := contourDigest(raw)
	const insert = `INSERT INTO memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash,descriptor)
 VALUES ($1,$2,$3,$4,$5::jsonb) ON CONFLICT DO NOTHING`
	if f.Action == "" {
		_, err := db.ExecContext(ctx, insert, owner, scope, shape, shown, string(raw))
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize feedback per actor and result shape. Background registrations
	// only insert and can never select or restore an already disliked layout.
	lockID, _ := json.Marshal([]string{owner, scope, shape})
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, string(lockID)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, insert, owner, scope, shape, shown, string(raw)); err != nil {
		return err
	}
	const one = `owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND scene_hash=$4`
	if f.Action == "like" || f.Action == "dislike" {
		pref := 1
		if f.Action == "dislike" {
			pref = -1
		}
		if _, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET preference=$5,selected=false,updated_at=clock_timestamp() WHERE `+one, owner, scope, shape, shown, pref); err != nil {
			return err
		}
	}
	if f.Replacement == nil && f.Action == "dislike" {
		return tx.Commit()
	}
	selected := shown
	if f.Replacement != nil {
		data, _ := json.Marshal(f.Replacement)
		selected = contourDigest(data)
		if _, err = tx.ExecContext(ctx, insert, owner, scope, shape, selected, string(data)); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET selected=false WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND selected`, owner, scope, shape); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE memql_contour_scenes SET selected=true,updated_at=clock_timestamp() WHERE `+one+` AND preference >= 0`, owner, scope, shape, selected)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errContourRejected
	}
	return tx.Commit()
}
