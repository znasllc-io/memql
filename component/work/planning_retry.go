package work

import (
	"strings"

	"github.com/google/uuid"
	"github.com/znasllc-io/memql/core/id"
)

const PlanningRetryPrefix = "retryPlanning:"

func planningBareID(value string) string {
	value = strings.TrimSpace(value)
	if _, short, err := id.ParseNodeId(value); err == nil && short != "" {
		return short
	}
	return value
}

// PlanningRetryRunID makes admission idempotent across replicas and lets Ask
// find the admitted successor of a failed attempt without scanning all work.
func PlanningRetryRunID(sourceRunID string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("memql:work:retryPlanning:"+planningBareID(sourceRunID))).String()
}

// CanRetryPlanning checks the durable row evidence that compilation stopped
// before a plan existed. Callers separately verify the caller, step journal,
// and concurrent or newer runs under the owning goal's lifecycle lock.
func CanRetryPlanning(goal, run map[string]any) bool {
	field := func(row map[string]any, key string) string { v, _ := row[key].(string); return v }
	if (goal["status"] != "open" && goal["status"] != "active") || goal["origin"] != "user" || goal["requestedVia"] != "ask" ||
		run["mode"] != "live" || run["status"] != "failed" || run["errorCode"] != "compile_failed" || run["automationName"] != "work.compile" || run["cancelRequested"] == true {
		return false
	}
	goalID, owner := planningBareID(field(goal, "id")), planningBareID(field(goal, "ownerUserId"))
	if goalID == "" || owner == "" || planningBareID(field(run, "goalId")) != goalID || planningBareID(field(run, "ownerUserId")) != owner ||
		field(goal, "parentRunId") != "" || field(run, "parentRunId") != "" || field(run, "forkedFromRunId") != "" || field(run, "templateFingerprint") != "" || field(run, "templateConstructId") != "" || field(run, "templateVersion") != "" {
		return false
	}
	for _, row := range []map[string]any{goal, run} {
		routing, _ := row["routing"].(map[string]any)
		if routing["forVisitor"] == true {
			return false
		}
	}
	accepted, _ := goal["acceptance"].(map[string]any)
	if len(accepted) != 0 || field(run, "id") == "" {
		return false
	}
	trigger := field(run, "triggeredBy")
	if trigger == "manual" {
		return true
	}
	predecessor, retry := strings.CutPrefix(trigger, PlanningRetryPrefix)
	_, err := uuid.Parse(predecessor)
	return retry && err == nil && planningBareID(field(run, "id")) == PlanningRetryRunID(predecessor)
}
