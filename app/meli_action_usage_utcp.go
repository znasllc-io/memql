//go:build utcp

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
)

type meliUsageCount struct {
	Signal       string `json:"signal"`
	Presentation string `json:"presentation,omitempty"`
	Uses         int    `json:"uses"`
}

// Count deliberate activations in an existing scoped view. Keep a bounded
// replay window so an HTTP retry doesn't represent a second preference.
func observeMeliUsage(ctx context.Context, db *sql.DB, owner, scope, shape, signal, part, event string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO memql_meli_action_usage AS u
		(owner_id,account_scope,schema_hash,signal,presentation,uses,recent_events,last_used_at)
		SELECT $1,$2,$3,$4,$5,1,ARRAY[$6::text],now()
		WHERE EXISTS (SELECT 1 FROM memql_contour_scenes WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3)
		ON CONFLICT (owner_id,account_scope,schema_hash,signal,presentation) DO UPDATE SET
		uses=CASE WHEN u.last_used_at < now()-interval '30 days' THEN 1 ELSE LEAST(1000,u.uses+1) END,
		recent_events=ARRAY[$6::text] || u.recent_events[1:15], last_used_at=now()
		WHERE NOT ($6=ANY(u.recent_events))`, owner, scope, shape, signal, part, event)
	return err
}

func meliUsageProfile(ctx context.Context, db *sql.DB, owner, scope, shape string) []meliUsageCount {
	rows, err := db.QueryContext(ctx, `SELECT signal,presentation,uses FROM memql_meli_action_usage
		WHERE owner_id=$1 AND account_scope=$2 AND schema_hash=$3 AND last_used_at>now()-interval '30 days'
		ORDER BY uses DESC,last_used_at DESC,signal,presentation LIMIT 12`, owner, scope, shape)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var counts []meliUsageCount
	for rows.Next() {
		var c meliUsageCount
		if err := rows.Scan(&c.Signal, &c.Presentation, &c.Uses); err != nil {
			return nil
		}
		counts = append(counts, c)
	}
	if rows.Err() != nil {
		return nil
	}
	return counts
}

func (a *App) meliLayoutUsage(w http.ResponseWriter, r *http.Request) {
	owner, scope, shape, ok := contourIdentity(w, r)
	if !ok {
		return
	}
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		http.Error(w, "Send application/json", 415)
		return
	}
	var click struct {
		Action       string `json:"action"`
		Presentation string `json:"presentation"`
		EventID      string `json:"eventId"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&click) != nil || dec.Decode(new(any)) != io.EOF || !meliDeliveryKey.MatchString(click.EventID) ||
		!slices.Contains([]string{"open", "select", "search", "filter", "page", "default", "like", "dislike", "cancel", "ask.search", "ask.compare", "ask.explain", "ask.edit"}, click.Action) ||
		!slices.Contains([]string{"", "records", "summary", "segmented", "metrics", "relations", "status", "diagram"}, click.Presentation) {
		http.Error(w, "Unknown action or presentation", 400)
		return
	}
	db := a.BunDB()
	if db == nil {
		a.meliUnavailable(w, r, "Could not record the interaction.", nil)
		return
	}
	signal := click.Action
	if !strings.HasPrefix(signal, "ask.") {
		signal = "action." + signal
	}
	if err := observeMeliUsage(r.Context(), db.DB, owner, scope, shape, signal, click.Presentation, click.EventID); err != nil {
		a.meliUnavailable(w, r, "Could not record the interaction.", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
