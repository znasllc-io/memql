package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
)

// Work shares one time-series journal across product installations. A missing
// stamp is the original OS scope; it is never widened to a wildcard.
var workScopedConcepts = []string{
	"v1:work:goal", "v1:work:run", "v1:work:step", "v1:work:approval",
	"v1:work:modelCall", "v1:work:observation", "v1:os:askConversation",
	"v1:calendar:calendarEvent", "v1:calendar:accountCalendarEvent",
	conversationEvidenceConcept, workAcknowledgementConcept,
}

func workScopedConcept(concept string) bool {
	for _, scoped := range workScopedConcepts {
		if scoped == concept {
			return true
		}
	}
	return false
}

func currentWorkScope(ctx context.Context) string {
	if ac, ok := auth.AccessFromContext(ctx); ok {
		return ac.WorkScope
	}
	return ""
}

// WorkScopeForConcept gives hand-written readers the same product boundary as
// a DSL scan. An empty string still selects just the legacy OS scope.
func WorkScopeForConcept(ctx context.Context, concept string) (string, bool) {
	return currentWorkScope(ctx), workScopedConcept(concept)
}

func workScopeAdmitsRow(ctx context.Context, concept string, payload []byte) bool {
	if !workScopedConcept(concept) {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return false
	}
	if stamp, ok := fields["workScope"]; ok {
		var scope string
		return json.Unmarshal(stamp, &scope) == nil && scope == currentWorkScope(ctx)
	}
	return currentWorkScope(ctx) == ""
}

// Scope the candidates before keyset pagination and LIMIT. An unbound filter
// may reach a protected row even when no concept appeared in its syntax.
func workScopeScan(ctx context.Context, q *bun.SelectQuery, concept string) *bun.SelectQuery {
	if concept == "" {
		return q.Where(`(mn.concept NOT IN (?) OR COALESCE(mn.payload->>'workScope','')=?)`, bun.In(workScopedConcepts), currentWorkScope(ctx))
	}
	if workScopedConcept(concept) {
		return q.Where(`COALESCE(mn.payload->>'workScope','')=?`, currentWorkScope(ctx))
	}
	return q
}

var errWorkScope = errors.New("work is unavailable in this scope")

func stampWorkScope(ctx context.Context, concept string, delta, prior map[string]any, existed bool) error {
	if !workScopedConcept(concept) {
		return nil
	}
	scope := currentWorkScope(ctx)
	if supplied, ok := delta["workScope"]; ok && supplied != scope {
		return errWorkScope
	}
	if stored, ok := prior["workScope"]; existed && ((ok && stored != scope) || (!ok && scope != "")) {
		return errWorkScope
	}
	if scope != "" {
		delta["workScope"] = scope
	}
	return nil
}

// A child is created under its parent's scope. In particular, a server-only
// mutation invoked on behalf of an end user cannot attach a fresh run, goal or
// journal record to a parent that belongs to another product environment.
var workParentReferences = map[string]map[string]string{
	conversationEvidenceConcept: {"conversationId": "v1:os:askConversation"},
	workAcknowledgementConcept:  {"sourceRunId": "v1:work:run"},
	"v1:work:goal":              {"parentRunId": "v1:work:run"},
	"v1:work:run":               {"goalId": "v1:work:goal", "parentRunId": "v1:work:run", "forkedFromRunId": "v1:work:run"},
	"v1:work:step":              {"runId": "v1:work:run"},
	"v1:work:approval":          {"runId": "v1:work:run"},
	"v1:work:modelCall":         {"runId": "v1:work:run"},
	"v1:work:observation":       {"runId": "v1:work:run"},
}

// staged-data: MUST-NOT-GATE -- this read checks the immutable parent scope
// before writing a child. It never releases the parent to the caller.
func (e *MemQLEngine) validateWorkParents(ctx context.Context, concept string, prior, final map[string]any) error {
	scope := currentWorkScope(ctx)
	for field, target := range workParentReferences[concept] {
		ref, _ := final[field].(string)
		if ref == "" || ref == prior[field] {
			continue
		}
		id, err := resolveFullId(ref, target)
		if err != nil {
			return errWorkScope
		}
		var parentScope string
		err = e.database().NewSelect().TableExpr("public.memql_latest_node(?::text, NULL::timestamptz) AS mn", id).
			ColumnExpr("COALESCE(mn.payload->>'workScope','')").
			Where("mn.concept = ?", target).Scan(ctx, &parentScope)
		if errors.Is(err, sql.ErrNoRows) {
			// The original OS journal allows a detached or external parent
			// reference. A product child always requires a persisted parent.
			if scope == "" {
				continue
			}
			return errWorkScope
		}
		if err != nil {
			return fmt.Errorf("check Work parent scope: %w", err)
		}
		if parentScope != scope {
			return errWorkScope
		}
	}
	return nil
}
