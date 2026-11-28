package memql

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

const accountCalendarConcept = "v1:calendar:accountCalendarEvent"

func (e *MemQLEngine) calendarPermits(ctx context.Context, account, verb string) bool {
	ac, _ := auth.AccessFromContext(ctx)
	if !actorIsAPerson(ac) || BareShortId(account) == "self" {
		return false
	}
	state, err := e.accountAccessFor(ctx, account)
	return err == nil && state.role(ac.UserId) != "" && e.MayAccessAccountContent(ctx, account) &&
		e.OrganizationCapable(ctx, account, verb, auth.ResourceData) &&
		e.OrganizationCapable(ctx, account, verb, "app:calendar")
}

func (e *MemQLEngine) calendarAccountChoices(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, _ := auth.AccessFromContext(ctx)
	if !actorIsAPerson(ac) {
		return nil, errors.New("calendar requires sign-in")
	}
	type choice struct{ id, name string }
	var choices []choice
	seen := map[string]bool{}
	for _, id := range e.membershipsFor(ctx, ac.UserId).accountIds {
		id = BareShortId(id)
		if seen[id] || id == "" || id == "self" || !e.calendarPermits(ctx, id, auth.VerbRead) {
			continue
		}
		seen[id] = true
		state, err := e.accountAccessFor(ctx, id)
		if err != nil {
			return nil, err
		}
		p := accountRowPayload(state.account)
		if p["status"] == "active" {
			choices = append(choices, choice{id, stringArg(p, "name")})
		}
	}
	sort.Slice(choices, func(i, j int) bool {
		a, b := strings.ToLower(choices[i].name), strings.ToLower(choices[j].name)
		if a == b {
			return choices[i].id < choices[j].id
		}
		return a < b
	})
	rows := make([]memorynodes.MemoryNode, 0, len(choices))
	for _, c := range choices {
		account := accountCanonicalPrefix + c.id
		row, err := singleVirtualRow("memql:calendarAccountChoice", account, map[string]any{
			"accountId": account, "name": c.name,
			"canWrite":  e.calendarPermits(ctx, account, auth.VerbCreate),
			"canUpdate": e.calendarPermits(ctx, account, auth.VerbUpdate),
			"canDelete": e.calendarPermits(ctx, account, auth.VerbDelete),
		})
		if err != nil {
			return nil, err
		}
		rows = append(rows, row[0])
	}
	return rows, nil
}

// All writes, including raw inserts with an existing id, preserve the event's
// original calendar and author. Check the final payload after write hooks.
func (e *MemQLEngine) validateAccountCalendarEvent(ctx context.Context, prior, payload map[string]any) error {
	ac, _ := auth.AccessFromContext(ctx)
	account, err := BareAccountID(stringArg(payload, "accountId"))
	if !actorIsAPerson(ac) || err != nil || account == "self" || payload["source"] != "native" {
		return ErrOrganizationRowForbidden
	}
	verb := auth.VerbCreate
	if prior != nil {
		verb = auth.VerbUpdate
		if BareShortId(stringArg(prior, "accountId")) != account || !sameRowAuthzOwner(stringArg(prior, "ownerUserId"), stringArg(payload, "ownerUserId")) {
			return ErrOrganizationRowForbidden
		}
	} else if !sameRowAuthzOwner(stringArg(payload, "ownerUserId"), ac.UserId) {
		return ErrOrganizationRowForbidden
	}
	if deleted, _ := payload["deleted"].(bool); deleted {
		verb = auth.VerbDelete
	}
	if !e.calendarPermits(ctx, account, verb) {
		return ErrOrganizationRowForbidden
	}
	return nil
}
