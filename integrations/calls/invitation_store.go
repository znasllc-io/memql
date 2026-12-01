package calls

import (
	"context"
	"fmt"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// Each named invitation construct is server-only. Repeat the internal-origin
// stamp at this file's calls, as rooms.go and schedule.go do for their constructs:
// the per-file caller gate requires it here. readAs/writeAs still select the
// nonblank checked site owner, and writeAs still installs the version fence.

type invitationReceipt struct {
	ID, SiteID, RoomID, Status, Fingerprint string
	AttemptedAt, RetryAt, Version           time.Time
}

func invitationFromRow(row map[string]any) invitationReceipt {
	return invitationReceipt{ID: memql.BareShortId(rowString(row, "id")), SiteID: memql.BareShortId(rowString(row, "siteId")), RoomID: memql.BareShortId(rowString(row, "roomId")), Status: rowString(row, "status"), Fingerprint: rowString(row, "fingerprint"), AttemptedAt: rowTime(row, "attemptedAt"), RetryAt: rowTime(row, "retryAt"), Version: rowTime(row, "createdAt")}
}

func (s *Store) invitationByID(ctx context.Context, owner, siteAccount, id string) (*invitationReceipt, error) {
	call, err := langparser.RenderCall("callsInvitationById", map[string]any{"id": id})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "the invitation receipt", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := invitationFromRow(rows[0])
	return &row, nil
}

func (s *Store) invitationsForRoom(ctx context.Context, owner, siteAccount, room string) ([]invitationReceipt, error) {
	call, err := langparser.RenderCall("callsInvitationsForRoom", map[string]any{"roomId": room})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "the call's invitation receipts", call, err)
	if err != nil {
		return nil, err
	}
	out := make([]invitationReceipt, 0, len(rows))
	for _, row := range rows {
		out = append(out, invitationFromRow(row))
	}
	return out, nil
}

func (s *Store) writeInvitation(ctx context.Context, owner, siteAccount string, row invitationReceipt, create bool, now time.Time) error {
	args := map[string]any{"invitationId": row.ID, "status": row.Status, "attemptedAt": versionStamp(row.AttemptedAt), "fingerprint": row.Fingerprint, "versionTime": versionStamp(memql.VersionTimeAfter(row.Version, now))}
	name := "updateCallsInvitation"
	expected := at(invitationConcept, row.ID, row.Version)
	if create {
		name = "createCallsInvitation"
		expected = absent(invitationConcept, row.ID)
		args["siteId"] = row.SiteID
		args["roomId"] = row.RoomID
	}
	if !row.RetryAt.IsZero() {
		args["retryAt"] = versionStamp(row.RetryAt)
	}
	call, err := langparser.RenderCall(name, args)
	return s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, expected, "the invitation receipt", call, err)
}

const invitationBudgetConcept = "v1:calls:invitationBudget"

// invitationBudget is one site's mail counters for one kind of mail (mailPolicy.Scope). The
// invitations keep the row whose id is the site's, as before transcript mail existed; every
// other scope has its own row beside it (invitationBudgetID), so neither kind of mail spends
// the other's ceiling.
type invitationBudget struct {
	Scope, SiteID                  string
	MinuteStart, DayStart, Version time.Time
	MinuteCount, DayCount          int
}

// invitationBudgetID is the row id of a site's counters for a scope: the site's own id for
// invitations (and an unnamed scope), "<scope>-<site>" for any other. A scope is a fixed word
// of this package, never input. Nothing stops a site's own id from carrying such a prefix,
// though: the invitations of a site whose id is "transcript-x" and the transcript mail of site
// "x" derive the same id, so the read checks the row's site (invitationBudget).
func invitationBudgetID(scope, site string) string {
	if scope == "" || scope == invitationMailPolicy.Scope {
		return site
	}
	return scope + "-" + site
}

// invitationBudget is policy scope's counters for the site, nil when the site has none yet.
//
// A ROW THAT NAMES ANOTHER SITE IS REFUSED (N3 of the E8 review): an id two sites can derive
// (invitationBudgetID) would otherwise let one site's mail spend, and be refused by, the other's
// ceiling. A refusal spends nothing and sends nothing; the row stays as it is.
func (s *Store) invitationBudget(ctx context.Context, owner, siteAccount, scope, site string) (*invitationBudget, error) {
	id := invitationBudgetID(scope, site)
	call, err := langparser.RenderCall("callsInvitationBudget", map[string]any{"id": id})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "the invitation budget", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := rows[0]
	if memql.BareShortId(rowString(row, "siteId")) != memql.BareShortId(site) {
		return nil, fmt.Errorf("calls: the %s mail budget row %q belongs to another deployable; nothing was spent", scope, id)
	}
	return &invitationBudget{Scope: scope, SiteID: site, MinuteStart: rowTime(row, "minuteStartedAt"), DayStart: rowTime(row, "dayStartedAt"), MinuteCount: rowInt(row, "minuteCount"), DayCount: rowInt(row, "dayCount"), Version: rowTime(row, "createdAt")}, nil
}

func (s *Store) writeInvitationBudget(ctx context.Context, owner, siteAccount string, row invitationBudget, now time.Time) error {
	id := invitationBudgetID(row.Scope, row.SiteID)
	args := map[string]any{"budgetId": id, "minuteStartedAt": versionStamp(row.MinuteStart), "dayStartedAt": versionStamp(row.DayStart), "minuteCount": row.MinuteCount, "dayCount": row.DayCount, "versionTime": versionStamp(memql.VersionTimeAfter(row.Version, now))}
	name := "updateCallsInvitationBudget"
	expected := at(invitationBudgetConcept, id, row.Version)
	if row.Version.IsZero() {
		name = "createCallsInvitationBudget"
		expected = absent(invitationBudgetConcept, id)
		args["siteId"] = row.SiteID
	}
	call, err := langparser.RenderCall(name, args)
	return s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, expected, "the invitation budget", call, err)
}
