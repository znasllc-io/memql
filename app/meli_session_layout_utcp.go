//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
)

type meliLayoutStop struct {
	Goal    string `json:"goal"`
	Surface string `json:"surface"`
	Group   string `json:"group"`
	ID      string `json:"id"`
}

type meliLayoutRevision struct {
	ID          string          `json:"id,omitempty"`
	Previous    json.RawMessage `json:"previous,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Instruction *string         `json:"instruction,omitempty"`
	Eligible    *bool           `json:"eligible,omitempty"`
	Reply       *string         `json:"reply,omitempty"`
}

func (s meliLayoutStop) valid() bool {
	return (s.Surface == "settings" || s.Surface == "apps") && meliLayoutGroup.MatchString(s.Group) && meliLayoutStopID.MatchString(s.ID)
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
	rows, err := a.BunDB().DB.QueryContext(r.Context(), `SELECT s.stop_id,p.descriptor,n.descriptor,s.instruction,s.eligible,s.reply
 FROM memql_meli_session_layouts s
 JOIN memql_contour_scenes p ON (p.owner_id,p.account_scope,p.schema_hash,p.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.previous_hash)
 LEFT JOIN memql_contour_scenes n ON (n.owner_id,n.account_scope,n.schema_hash,n.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.result_hash)
 WHERE s.owner_id=$1 AND s.account_scope=$2 AND s.schema_hash=$3 AND s.goal_id=$4 AND s.group_key=$5
 ORDER BY s.created_at,s.stop_id`, owner, scope, shape, goal, group)
	if err != nil {
		a.meliUnavailable(w, r, "Could not read this layout history", err)
		return
	}
	defer rows.Close()
	revisions := []meliLayoutRevision{}
	for rows.Next() {
		var v meliLayoutRevision
		var result []byte
		if err := rows.Scan(&v.ID, &v.Previous, &result, &v.Instruction, &v.Eligible, &v.Reply); err != nil {
			a.meliUnavailable(w, r, "Could not read this layout history", err)
			return
		}
		v.Result = result
		revisions = append(revisions, v)
	}
	if err := rows.Err(); err != nil {
		a.meliUnavailable(w, r, "Could not read this layout history", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(revisions)
}

// A preview assesses the submitted instruction without resolving a provider,
// selecting a new layout, or reserving daily quota.
func (a *App) previewMeliLayout(w http.ResponseWriter, r *http.Request) {
	owner, scope, shape, ok := contourIdentity(w, r)
	if !ok {
		return
	}
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		http.Error(w, "Send a JSON layout proposal", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		EventID     string            `json:"eventId,omitempty"`
		Directory   *meliLayoutStop   `json:"directory,omitempty"`
		Instruction string            `json:"instruction"`
		Scene       contourScene      `json:"scene"`
		Context     meliLayoutContext `json:"context"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || !body.Context.describes(body.Scene) || (body.EventID != "" && !meliDeliveryKey.MatchString(body.EventID)) || !validMeliInstruction(body.Instruction) {
		http.Error(w, "Invalid layout proposal", http.StatusBadRequest)
		return
	}
	body.Instruction = effectiveMeliInstruction(body.Instruction)
	assessment := assessMeliLayoutIntent(body.Instruction, body.Context)
	eligible, reply := assessment.eligible, assessment.reply
	if !eligible {
		if db := a.BunDB(); db != nil {
			reply = meliClarification(body.Context, meliUsageProfile(r.Context(), db.DB, owner, scope, shape), reply)
		}
	}
	revision := meliLayoutRevision{Instruction: &body.Instruction, Eligible: &eligible, Reply: &reply}
	if s := body.Directory; s != nil {
		if !s.valid() {
			http.Error(w, "Invalid directory layout stop", http.StatusBadRequest)
			return
		}
		if err := a.validateMeliWorkScene(r, s.Goal, s.Surface); err != nil {
			http.Error(w, "This directory session is unavailable", http.StatusForbidden)
			return
		}
		body.EventID = s.ID
		revision.ID = s.ID
		revision.Previous, _ = json.Marshal(body.Scene)
		err := storeMeliLayoutProposal(r.Context(), a.BunDB().DB, owner, scope, shape, *s, &revision)
		if errors.Is(err, errMeliStopConflict) {
			http.Error(w, "This layout stop already has a different request", http.StatusConflict)
			return
		}
		if err != nil {
			a.meliUnavailable(w, r, "Could not save this layout request", err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if eligible && body.EventID != "" {
		if db := a.BunDB(); db != nil {
			for _, signal := range assessment.signals {
				_ = observeMeliUsage(r.Context(), db.DB, owner, scope, shape, "request."+signal, "", body.EventID)
			}
		}
	}
	_ = json.NewEncoder(w).Encode(revision)
}

var errMeliStopConflict = errors.New("layout stop does not match the submitted proposal")

func storeMeliLayoutProposal(ctx context.Context, db *sql.DB, owner, scope, shape string, s meliLayoutStop, revision *meliLayoutRevision) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hash := contourDigest(revision.Previous)
	// Bind the proposal to an already-saved source in this user and account.
	// A preview cannot register a scene or change its default.
	err = tx.QueryRowContext(ctx, `INSERT INTO memql_meli_session_layouts AS s
		(goal_id,group_key,schema_hash,stop_id,owner_id,account_scope,previous_hash,instruction,eligible,reply)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10 FROM memql_contour_scenes p
		WHERE (p.owner_id,p.account_scope,p.schema_hash,p.scene_hash)=($5,$6,$3,$7)
		ON CONFLICT(goal_id,stop_id) DO UPDATE SET instruction=s.instruction
		WHERE (s.owner_id,s.account_scope,s.schema_hash,s.group_key,s.previous_hash,s.instruction)=
		      (excluded.owner_id,excluded.account_scope,excluded.schema_hash,excluded.group_key,excluded.previous_hash,excluded.instruction)
		RETURNING eligible,reply`, s.Goal, s.Group, shape, s.ID, owner, scope, hash, *revision.Instruction, *revision.Eligible, *revision.Reply).Scan(&revision.Eligible, &revision.Reply)
	if errors.Is(err, sql.ErrNoRows) {
		return errMeliStopConflict
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// A retry must match the submitted source and note. Completed stops remain
// available after the short-lived generation receipt expires.
func lookupMeliLayoutStop(ctx context.Context, db *sql.DB, owner, scope, shape, digest string, stop meliLayoutStop, previous contourScene, instruction string) (*contourScene, error) {
	var savedShape, group, previousHash string
	var note, savedDigest sql.NullString
	var eligible sql.NullBool
	var result []byte
	err := db.QueryRowContext(ctx, `SELECT s.schema_hash,s.group_key,s.previous_hash,s.instruction,s.eligible,s.request_hash,n.descriptor
		FROM memql_meli_session_layouts s
		LEFT JOIN memql_contour_scenes n ON (n.owner_id,n.account_scope,n.schema_hash,n.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.result_hash)
		WHERE s.owner_id=$1 AND s.account_scope=$2 AND s.goal_id=$3 AND s.stop_id=$4`, owner, scope, stop.Goal, stop.ID).Scan(&savedShape, &group, &previousHash, &note, &eligible, &savedDigest, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errMeliStopConflict
	}
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(previous)
	if savedShape != shape || group != stop.Group || previousHash != contourDigest(raw) || (note.Valid && note.String != instruction) || (eligible.Valid && !eligible.Bool) || (savedDigest.Valid && savedDigest.String != digest) {
		return nil, errMeliStopConflict
	}
	if !savedDigest.Valid {
		return nil, nil
	}
	var scene contourScene
	if err = json.Unmarshal(result, &scene); err != nil {
		return nil, err
	}
	return &scene, nil
}
