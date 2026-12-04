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

// Follows appends to a still-open exchange. Continues resumes from its
// resulting view. These links only belong to preview, never to dispatch.
type meliLayoutSubmission struct {
	meliLayoutStop
	Follows   string `json:"follows,omitempty"`
	Continues string `json:"continues,omitempty"`
}

func (s meliLayoutSubmission) valid() bool {
	if !s.meliLayoutStop.valid() || (s.Follows != "" && s.Continues != "") {
		return false
	}
	parent := s.Follows + s.Continues
	return parent == "" || (parent != s.ID && meliLayoutStopID.MatchString(parent))
}

type meliLayoutRevision struct {
	generatedReply *string
	SegmentID      string          `json:"segmentId,omitempty"`
	ThreadID       string          `json:"threadId,omitempty"`
	Superseded     bool            `json:"superseded,omitempty"`
	Retryable      bool            `json:"retryable,omitempty"`
	Confirmed      bool            `json:"confirmed,omitempty"`
	Canceled       bool            `json:"canceled,omitempty"`
	ID             string          `json:"id,omitempty"`
	Previous       json.RawMessage `json:"previous,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	Instruction    *string         `json:"instruction,omitempty"`
	Eligible       *bool           `json:"eligible,omitempty"`
	Reply          *string         `json:"reply,omitempty"`
}

// Older clients require a nonempty eligibility acknowledgement. New clients
// show an eligible exchange's Meli turn only when a confirmed generation wrote it.
func (v *meliLayoutRevision) projectReply(r *http.Request) {
	if v.generatedReply != nil {
		v.Reply = v.generatedReply
	} else if r.Header.Get("Meli-Layout-Reply") == "generated" && v.Eligible != nil && *v.Eligible {
		empty := ""
		v.Reply = &empty
	}
}

// The short-lived receipt distinguishes a live reservation from an interrupted
// attempt. The durable attempt_id still blocks cancellation after receipt expiry.
const meliPendingLayoutAttempt = `EXISTS (
	SELECT 1 FROM memql_meli_scene_generations g
	WHERE (g.owner_id,g.account_scope,g.schema_hash,g.request_id)=(s.owner_id,s.account_scope,s.schema_hash,s.attempt_id)
	AND g.state='pending' AND g.started_at>clock_timestamp()-interval '15 minutes')`

const meliOutstandingLayoutAttempt = `CASE WHEN s.result_hash IS NULL AND s.attempt_id IS NOT NULL THEN ` + meliPendingLayoutAttempt + ` END`

func (v *meliLayoutRevision) setAttempt(pending sql.NullBool) {
	v.Confirmed = pending.Valid && pending.Bool
	v.Retryable = pending.Valid && !pending.Bool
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
	rows, err := a.BunDB().DB.QueryContext(r.Context(), `SELECT s.stop_id,COALESCE(s.segment_id,s.stop_id),COALESCE(s.thread_id,s.stop_id),(s.next_stop_id IS NOT NULL AND s.result_hash IS NULL),p.descriptor,n.descriptor,s.instruction,s.eligible,s.reply,s.generated_reply,s.canceled,`+meliOutstandingLayoutAttempt+`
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
		var pending sql.NullBool
		var result []byte
		if err := rows.Scan(&v.ID, &v.SegmentID, &v.ThreadID, &v.Superseded, &v.Previous, &result, &v.Instruction, &v.Eligible, &v.Reply, &v.generatedReply, &v.Canceled, &pending); err != nil {
			a.meliUnavailable(w, r, "Could not read this layout history", err)
			return
		}
		v.Result = result
		v.projectReply(r)
		v.setAttempt(pending)
		revisions = append(revisions, v)
	}
	if err := rows.Err(); err != nil {
		a.meliUnavailable(w, r, "Could not read this layout history", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Add("Vary", "Meli-Layout-Reply")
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
		EventID     string                `json:"eventId,omitempty"`
		Directory   *meliLayoutSubmission `json:"directory,omitempty"`
		Instruction string                `json:"instruction"`
		Scene       contourScene          `json:"scene"`
		Context     meliLayoutContext     `json:"context"`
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
	if eligible && !revision.Superseded && !revision.Canceled && !revision.Confirmed && !revision.Retryable && len(revision.Result) == 0 && body.EventID != "" {
		if db := a.BunDB(); db != nil {
			for _, signal := range assessment.signals {
				_ = observeMeliUsage(r.Context(), db.DB, owner, scope, shape, "request."+signal, "", body.EventID)
			}
		}
	}
	revision.projectReply(r)
	w.Header().Add("Vary", "Meli-Layout-Reply")
	_ = json.NewEncoder(w).Encode(revision)
}

var errMeliStopConflict = errors.New("layout stop does not match the submitted proposal")
var errMeliStopCanceled = errors.New("layout proposal has been canceled")

func (a *App) cancelMeliLayout(w http.ResponseWriter, r *http.Request) {
	owner, scope, shape, ok := contourIdentity(w, r)
	if !ok {
		return
	}
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		http.Error(w, "Send a JSON cancellation", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Directory meliLayoutStop `json:"directory"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || !body.Directory.valid() {
		http.Error(w, "Invalid directory layout stop", http.StatusBadRequest)
		return
	}
	s := body.Directory
	if err := a.validateMeliWorkScene(r, s.Goal, s.Surface); err != nil {
		http.Error(w, "This directory session is unavailable", http.StatusForbidden)
		return
	}
	err := cancelMeliLayoutStop(r.Context(), a.BunDB().DB, owner, scope, shape, s)
	if errors.Is(err, errMeliStopConflict) {
		http.Error(w, "This layout request is no longer available to cancel.", http.StatusConflict)
		return
	}
	if err != nil {
		a.meliUnavailable(w, r, "Could not cancel this layout request.", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func cancelMeliLayoutStop(ctx context.Context, db *sql.DB, owner, scope, shape string, s meliLayoutStop) error {
	// The dispatch reservation locks this same row before setting attempt_id.
	// PostgreSQL rechecks the predicate after a competing writer commits.
	// A repeated cancel still matches; it retains the original exchange.
	result, err := db.ExecContext(ctx, `UPDATE memql_meli_session_layouts SET canceled=true
		WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND goal_id=$4 AND group_key=$5 AND stop_id=$6
		AND instruction IS NOT NULL AND result_hash IS NULL AND attempt_id IS NULL AND next_stop_id IS NULL`, owner, scope, shape, s.Goal, s.Group, s.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return errMeliStopConflict
	}
	return err
}

// Advancing the head updates the same row that Cancel and Generate guard.
// If the new turn cannot be stored, the surrounding transaction also rolls
// back this update. Replaying the same child is idempotent.
func (s meliLayoutSubmission) resolveSegment(ctx context.Context, tx *sql.Tx, owner, scope, shape, hash string) (segment, thread string, err error) {
	switch {
	case s.Follows != "":
		err = tx.QueryRowContext(ctx, `UPDATE memql_meli_session_layouts SET next_stop_id=$8
			WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND goal_id=$4 AND group_key=$5 AND stop_id=$6
			AND previous_hash=$7 AND instruction IS NOT NULL AND result_hash IS NULL AND attempt_id IS NULL AND NOT canceled
			AND (next_stop_id IS NULL OR next_stop_id=$8)
			RETURNING COALESCE(segment_id,stop_id),COALESCE(thread_id,stop_id)`, owner, scope, shape, s.Goal, s.Group, s.Follows, hash, s.ID).Scan(&segment, &thread)
	case s.Continues != "":
		segment = s.ID
		err = tx.QueryRowContext(ctx, `UPDATE memql_meli_session_layouts SET next_stop_id=$8
			WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND goal_id=$4 AND group_key=$5 AND stop_id=$6
			AND result_hash=$7 AND instruction IS NOT NULL AND (next_stop_id IS NULL OR next_stop_id=$8)
			RETURNING COALESCE(thread_id,stop_id)`, owner, scope, shape, s.Goal, s.Group, s.Continues, hash, s.ID).Scan(&thread)
	default:
		return s.ID, s.ID, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = errMeliStopConflict
	}
	return segment, thread, err
}

func storeMeliLayoutProposal(ctx context.Context, db *sql.DB, owner, scope, shape string, s meliLayoutSubmission, revision *meliLayoutRevision) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hash := contourDigest(revision.Previous)
	segment, thread, err := s.resolveSegment(ctx, tx, owner, scope, shape, hash)
	if err != nil {
		return err
	}
	var pending sql.NullBool
	var result []byte
	// Bind the proposal to an already-saved source in this user and account.
	// A preview cannot register a scene or change its default.
	err = tx.QueryRowContext(ctx, `INSERT INTO memql_meli_session_layouts AS s
		(goal_id,group_key,schema_hash,stop_id,owner_id,account_scope,previous_hash,instruction,eligible,reply,segment_id,thread_id,parent_stop_id)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NULLIF($13,'') FROM memql_contour_scenes p
		WHERE (p.owner_id,p.account_scope,p.schema_hash,p.scene_hash)=($5,$6,$3,$7)
		ON CONFLICT(goal_id,stop_id) DO UPDATE SET instruction=s.instruction
		WHERE (s.owner_id,s.account_scope,s.schema_hash,s.group_key,s.previous_hash,s.instruction)=
		      (excluded.owner_id,excluded.account_scope,excluded.schema_hash,excluded.group_key,excluded.previous_hash,excluded.instruction)
		AND s.parent_stop_id IS NOT DISTINCT FROM excluded.parent_stop_id
		RETURNING COALESCE(s.segment_id,s.stop_id),COALESCE(s.thread_id,s.stop_id),(s.next_stop_id IS NOT NULL AND s.result_hash IS NULL),s.eligible,s.reply,s.generated_reply,s.canceled,`+meliOutstandingLayoutAttempt+`,
		(SELECT n.descriptor FROM memql_contour_scenes n WHERE (n.owner_id,n.account_scope,n.schema_hash,n.scene_hash)=
		(s.owner_id,s.account_scope,s.schema_hash,s.result_hash))`, s.Goal, s.Group, shape, s.ID, owner, scope, hash, *revision.Instruction, *revision.Eligible, *revision.Reply, segment, thread, s.Follows+s.Continues).Scan(&revision.SegmentID, &revision.ThreadID, &revision.Superseded, &revision.Eligible, &revision.Reply, &revision.generatedReply, &revision.Canceled, &pending, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return errMeliStopConflict
	}
	if err != nil {
		return err
	}
	revision.Result = result
	revision.setAttempt(pending)
	return tx.Commit()
}

// A retry must match the submitted source and note. Completed stops remain
// available after the short-lived generation receipt expires.
func lookupMeliLayoutStop(ctx context.Context, db *sql.DB, owner, scope, shape, digest string, stop meliLayoutStop, previous contourScene, instruction string) (*meliGeneratedLayout, error) {
	var savedShape, group, previousHash string
	var note, savedDigest sql.NullString
	var eligible sql.NullBool
	var canceled bool
	var result []byte
	var reply string
	err := db.QueryRowContext(ctx, `SELECT s.schema_hash,s.group_key,s.previous_hash,s.instruction,s.eligible,s.request_hash,n.descriptor,s.canceled,COALESCE(s.generated_reply,'')
		FROM memql_meli_session_layouts s
		LEFT JOIN memql_contour_scenes n ON (n.owner_id,n.account_scope,n.schema_hash,n.scene_hash)=(s.owner_id,s.account_scope,s.schema_hash,s.result_hash)
		WHERE s.owner_id=$1 AND s.account_scope=$2 AND s.goal_id=$3 AND s.stop_id=$4 AND (s.next_stop_id IS NULL OR s.result_hash IS NOT NULL)`, owner, scope, stop.Goal, stop.ID).Scan(&savedShape, &group, &previousHash, &note, &eligible, &savedDigest, &result, &canceled, &reply)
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
	if canceled {
		return nil, errMeliStopCanceled
	}
	if !savedDigest.Valid {
		return nil, nil
	}
	var scene contourScene
	if err = json.Unmarshal(result, &scene); err != nil {
		return nil, err
	}
	return &meliGeneratedLayout{Scene: scene, Reply: reply}, nil
}
