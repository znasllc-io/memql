//go:build utcp

package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
type contourScene struct {
	Version int           `json:"version"`
	Kind    string        `json:"kind"`
	Fields  []string      `json:"fields"`
	Accent  string        `json:"accent"`
	Parts   []contourPart `json:"parts,omitempty"`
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
	for _, part := range s.Parts {
		if !slices.Contains([]string{"summary", "records", "metrics", "relations", "status"}, part.Type) || !validContourFields(part.Fields) {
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

func (a *App) registerContourSceneRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /contour/investigations", a.contourInvestigation)
	mux.HandleFunc("GET /contour/scenes/{shape}", a.contourSceneRequest)
	mux.HandleFunc("PUT /contour/scenes/{shape}", a.contourSceneRequest)
	mux.HandleFunc("POST /contour/scenes/{shape}/feedback", a.contourSceneRequest)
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
	var input struct {
		Scene contourScene `json:"scene"`
		Liked *bool        `json:"liked"`
	}
	if r.Method != http.MethodGet {
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" {
			http.Error(w, "Send application/json", http.StatusUnsupportedMediaType)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !input.Scene.valid() || (r.Method == http.MethodPost) != (input.Liked != nil) {
			http.Error(w, "Invalid scene descriptor", http.StatusBadRequest)
			return
		}
	}
	db := a.db.BunDB()
	if db == nil {
		http.Error(w, "Scene store unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		var current json.RawMessage
		rejected := []json.RawMessage{}
		rows, err := db.DB.QueryContext(r.Context(), `SELECT descriptor,preference FROM memql_contour_scenes
    WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 ORDER BY preference DESC,updated_at DESC,scene_hash`, claims.UserId, scope, shape)
		if err != nil {
			http.Error(w, "Could not read saved views", http.StatusServiceUnavailable)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var raw json.RawMessage
			var pref int
			if err := rows.Scan(&raw, &pref); err != nil {
				http.Error(w, "Could not read view", http.StatusServiceUnavailable)
				return
			}
			if pref < 0 {
				rejected = append(rejected, raw)
			} else if current == nil {
				current = raw
			}
		}
		if err := rows.Err(); err != nil {
			http.Error(w, "Could not read views", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"scene": current, "rejected": rejected})
		return
	}
	raw, _ := json.Marshal(input.Scene)
	pref := 0
	if input.Liked != nil {
		if *input.Liked {
			pref = 1
		} else {
			pref = -1
		}
	}
	// A stale render may register a candidate after feedback. Only explicit
	// feedback can change a saved preference on a conflicting descriptor.
	_, err = db.DB.ExecContext(r.Context(), `INSERT INTO memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash,descriptor,preference) VALUES($1,$2,$3,$4,$5::jsonb,$6)
 ON CONFLICT (owner_id,account_scope,schema_hash,scene_hash) DO UPDATE SET preference=EXCLUDED.preference,updated_at=clock_timestamp() WHERE EXCLUDED.preference<>0`, claims.UserId, scope, shape, contourDigest(raw), string(raw), pref)
	if err != nil {
		http.Error(w, "Could not save view", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
