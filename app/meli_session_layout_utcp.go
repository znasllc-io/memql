//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
)

type meliLayoutStop struct {
	Goal    string `json:"goal"`
	Surface string `json:"surface"`
	Group   string `json:"group"`
	ID      string `json:"id"`
}

var meliLayoutGroup = regexp.MustCompile(`^search-[0-9]{1,3}$`)
var meliLayoutStopID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (a *App) meliSessionLayouts(w http.ResponseWriter, r *http.Request) {
	owner, scope, shape, ok := contourIdentity(w, r)
	if !ok {
		return
	}
	goal, surface, group := r.URL.Query().Get("goal"), r.URL.Query().Get("surface"), r.URL.Query().Get("group")
	if (surface != "settings" && surface != "apps") || !meliLayoutGroup.MatchString(group) {
		http.Error(w, "Invalid directory group", http.StatusBadRequest)
		return
	}
	if err := a.validateMeliWorkScene(r, goal, surface); err != nil {
		http.Error(w, "This directory session is unavailable", http.StatusForbidden)
		return
	}
	rows, err := a.BunDB().DB.QueryContext(r.Context(), `SELECT s.stop_id,p.descriptor,n.descriptor
 FROM memql_meli_session_layouts s
 JOIN memql_contour_scenes p ON (p.owner_id,p.account_scope,p.schema_hash,p.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.previous_hash)
 JOIN memql_contour_scenes n ON (n.owner_id,n.account_scope,n.schema_hash,n.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.result_hash)
 WHERE s.owner_id=$1 AND s.account_scope=$2 AND s.schema_hash=$3 AND s.goal_id=$4 AND s.group_key=$5
 ORDER BY s.created_at,s.stop_id`, owner, scope, shape, goal, group)
	if err != nil {
		a.meliUnavailable(w, r, "Could not read this layout history", err)
		return
	}
	defer rows.Close()
	type revision struct {
		ID       string          `json:"id"`
		Previous json.RawMessage `json:"previous"`
		Result   json.RawMessage `json:"result"`
	}
	revisions := []revision{}
	for rows.Next() {
		var v revision
		if err := rows.Scan(&v.ID, &v.Previous, &v.Result); err != nil {
			a.meliUnavailable(w, r, "Could not read this layout history", err)
			return
		}
		revisions = append(revisions, v)
	}
	if err := rows.Err(); err != nil {
		a.meliUnavailable(w, r, "Could not read this layout history", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(revisions)
}

var errMeliStopConflict = errors.New("layout stop already used for a different request")

// Paid generation receipts expire. The session stop and its validated request
// digest stay with the goal, so even a late response retry requires no provider.
func lookupMeliLayoutStop(ctx context.Context, db *sql.DB, owner, scope, shape, digest string, stop meliLayoutStop) (*contourScene, error) {
	var savedShape, savedDigest string
	var result []byte
	err := db.QueryRowContext(ctx, `SELECT s.schema_hash,s.request_hash,n.descriptor
        FROM memql_meli_session_layouts s
        JOIN memql_contour_scenes n ON (n.owner_id,n.account_scope,n.schema_hash,n.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.result_hash)
        WHERE s.owner_id=$1 AND s.account_scope=$2 AND s.goal_id=$3 AND s.stop_id=$4`, owner, scope, stop.Goal, stop.ID).Scan(&savedShape, &savedDigest, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if savedShape != shape || savedDigest != digest {
		return nil, errMeliStopConflict
	}
	var scene contourScene
	if err = json.Unmarshal(result, &scene); err != nil {
		return nil, err
	}
	return &scene, nil
}
