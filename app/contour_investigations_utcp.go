//go:build utcp

package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/pipelinerun"
	"io"
	"net/http"
	"strings"
)

func (a *App) contourInvestigation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	c, ok := verifier.VerifiedFromContext(r.Context())
	if !ok || c == nil || c.Source != verifier.SourceJWT || c.SessionId == "" || c.UserId == "" || (c.Class != "" && c.Class != verifier.ClassUser) {
		http.Error(w, "Sign in to manage pipeline investigations", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	if _, ok := auth.AccessFromContext(ctx); !ok {
		ctx = auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: c.UserId, Role: auth.Role(c.Role)})
	}
	subject, ok := auth.SubjectFromContext(ctx)
	if !ok || subject.UserId != c.UserId {
		http.Error(w, "Pipeline access is required", http.StatusForbidden)
		return
	}
	var input struct {
		Run      string `json:"runId"`
		Stage    string `json:"stage"`
		Decision string `json:"decision"`
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "Send a JSON request", http.StatusUnsupportedMediaType)
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || input.Run == "" || len(input.Run) > 256 || len(input.Stage) > 256 {
		http.Error(w, "Invalid investigation request", http.StatusBadRequest)
		return
	}
	pipe := a.lookupPipelinesIntegration()
	if pipe == nil {
		http.Error(w, "Pipeline integration is unavailable", http.StatusServiceUnavailable)
		return
	}
	// Completion notifications carry the work-spine ID. Resolve only the
	// signed-in owner's receipt, then recheck current source access below.
	if input.Decision == "source" {
		db := a.BunDB()
		if db == nil {
			http.Error(w, "Pipeline storage is unavailable", http.StatusServiceUnavailable)
			return
		}
		key := memql.BareShortId(input.Run)
		err := db.DB.QueryRowContext(ctx, `SELECT source_run,stage FROM memql_pipeline_stage_investigations WHERE owner_id=$1 AND work_run_id IN ($2,$3) LIMIT 1`, memql.BareShortId(c.UserId), key, "v1:work:run:"+key).Scan(&input.Run, &input.Stage)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Investigation unavailable", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "Pipeline storage is unavailable", http.StatusServiceUnavailable)
			return
		}
		input.Decision = "state"
	}
	state, err := pipe.StageInvestigation(ctx, input.Run, input.Stage, input.Decision)
	if errors.Is(err, pipelinerun.ErrInvestigationScope) {
		http.Error(w, "This pipeline stage is unavailable", http.StatusNotFound)
		return
	}
	if errors.Is(err, pipelinerun.ErrInvestigationThreshold) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		a.Logger.Warn("pipeline stage investigation unavailable", "error", err)
		http.Error(w, "Pipeline investigation is unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		pipelinerun.InvestigationState
		Source string `json:"sourceRunId"`
		Stage  string `json:"stage"`
	}{state, input.Run, input.Stage})
}
