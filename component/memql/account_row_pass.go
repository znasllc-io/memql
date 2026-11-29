package memql

// A REMOVED MEMBER'S SHARED THINGS PASS TO THE ACCOUNT'S OWNER (client
// approval design, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1, Task A3).
//
// Primary staff reach a client account only when the account admitted them.
// That is safe only while nobody outside a client account owns something the
// account's people share in it: a site, a package or a campaign owned by a
// person the account no longer counts would sit under an owner it cannot see,
// and the server's own work on that row, which borrows the row owner's
// authority (a shopper form, an access code, a pipeline deploy), would stop
// the moment that person's reach ended. So when a person leaves a client
// account's own group, by removal or by leaving, the things they BUILT there
// pass to the account's owner.
//
// THE PATH, and what survives what:
//
//  1. The removal writes one intent row (account_owner_hand_on) in its own
//     access transaction (recordAccountHandOns, account_hand_on.go). It
//     commits with the removal or not at all.
//  2. After the commit, the same call works that account's open intents
//     under a deadline of its own. Any replica may run them again later
//     (RunPendingAccountHandOns, every account); a later task's background
//     runner calls it on every tick. An intent is taken FOR UPDATE SKIP
//     LOCKED, so two replicas never work the same one, and one whose pass
//     failed stays open and backs off. A crash, a timeout or a replica change
//     between the commit and the hand-on leaves an open intent, never a lost
//     one. Before the table exists (a node serving ahead of its migration)
//     the call hands the rows on directly; only a crash in that window loses
//     a hand-on.
//  3. Each run decides afresh from rows: an account no longer active, or a
//     person back in it, completes the intent with nothing moved; otherwise
//     the person's rows pass to the account's CURRENT owner.
//
// WHAT PASSES. organizationKind is the base predicate, read from declarations
// (the owned tier over a named field, recorded under one account). Of those,
// only the kinds people build pass (ownerPassKinds). The records of what
// happened (deliveries, engagement and consent events, enrollments, signups,
// recipients, deployments, runs) keep who made them (ownerStaysKinds): there
// are thousands, nothing borrows their owner later, the account's people reach
// them through the account, and rewriting them would erase who did what. A
// kind on neither list stays (a pack's kinds, a kind added later), and
// TestEveryOrganizationKindIsClassified makes whoever adds one decide.
//
// WHAT NEVER PASSES. A kind whose account field is a list (account="accountIds":
// Library artifacts, goals, compose rows) is a person's own row shared WITH
// accounts. A credential and the engine's records about one never change
// owner for any writer (ownerHeld). An access code and its session keep the
// owner they were stamped with (stampedAtBirth in
// integrations/identity/ownership_transfer.go says why). The authority records
// (account, group, membership, invitation, user) change only through account
// access management. The primary account is outside this whole path: primary
// staff are in it by their cluster role.
//
// THE ENGINE'S OWNER RESTORE. executeWrite puts the stored owner back on every
// write to an organization-owned row recorded under an account
// (organizationRestore, executor_mutation.go). The hand-on is the one write
// that means to change the owning principal, so it carries
// contextWithOwnerHandOn, honoured only for internal origin under a synthetic
// actor.
//
// Regression tests: account_row_pass_db_test.go; the parity with
// stampedAtBirth is integrations/identity/ownership_transfer_kinds_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// accountRowPassActor names the cluster acting when it hands a removed
// member's rows on. The write is the cluster carrying out an authority
// decision a person already made, not that person writing: a manager who may
// remove a member need not be able to write every row the member owned.
const accountRowPassActor = "account-row-pass"

// ownerHandOnKey marks the hand-on's own writes. Unexported, and set only by
// contextWithOwnerHandOn, so nothing outside this package can mint it.
type ownerHandOnKey struct{}

// contextWithOwnerHandOn marks ctx as the account owner hand-on. passAccountRows
// is its only caller.
func contextWithOwnerHandOn(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerHandOnKey{}, true)
}

// ownerHandOnWrite reports whether a write may change the owner of an
// organization-owned row recorded under an account: it carries the hand-on
// mark AND is internal origin AND its actor is synthetic (the cluster acting).
// A person's context that somehow carried the mark changes nothing.
func ownerHandOnWrite(ctx context.Context) bool {
	marked, _ := ctx.Value(ownerHandOnKey{}).(bool)
	if !marked || !auth.OriginFromContext(ctx).IsInternal() {
		return false
	}
	ac, _ := auth.AccessFromContext(ctx)
	return ac != nil && ac.Synthetic
}

// accountRowPassStays lists the kinds whose owner stays where it was stamped
// although they are owned and account-scoped. The reason is the one
// integrations/identity/ownership_transfer.go's stampedAtBirth gives for each
// (that package imports this one, so it is named rather than read); the other
// four entries of that map are on ownerHeld. ownership_transfer_kinds_test.go
// fails if a key of stampedAtBirth ever passes.
var accountRowPassStays = map[string]bool{
	"v1:platform:siteAccessCode":    true,
	"v1:platform:siteAccessSession": true,
}

// accountRowPassAuthority lists the authority records: they are the account's
// structure, changed only through account access management.
var accountRowPassAuthority = map[string]bool{
	conceptAccount:                 true,
	conceptIdentityGroup:           true,
	conceptIdentityGroupMembership: true,
	"v1:identity:invitation":       true,
	conceptIdentityUser:            true,
}

// ownerPassKinds is the closed list of organization kinds that pass to the
// account's owner: the things people build and the server later acts on as
// their owner.
var ownerPassKinds = map[string]string{
	conceptPlatformSite:              "a deployable; shopper forms and access codes borrow its owner's authority",
	conceptPlatformPackage:           "the source a deployable is built from; its pipeline fetches and deploys as its owner",
	"v1:pipelines:pipeline":          "a pipeline definition the account runs; its runs start under its owner",
	"v1:pipelines:channel":           "a release channel the account publishes through",
	"v1:campaigns:campaign":          "a campaign; its sends run as its owner",
	"v1:campaigns:campaignSeries":    "a series of campaigns the account plans",
	"v1:campaigns:journey":           "an automated journey; its steps send as its owner",
	"v1:campaigns:emailRule":         "a sending rule the account set up",
	"v1:campaigns:newsletterBinding": "a newsletter's binding to a site; signups arrive through it",
	"v1:campaigns:senderIdentity":    "an address the account sends from",
	"v1:campaigns:audience":          "an audience definition the account sends to",
	"v1:campaigns:template":          "an email template the account designed",
	"v1:campaigns:emailLayout":       "an email layout the account designed",
	"v1:campaigns:brandKit":          "the account's brand kit",
	"v1:campaigns:testSettings":      "the account's test-send settings",
}

// ownerStaysKinds is the organization kinds that do not pass: records of what
// happened, which keep who made them.
var ownerStaysKinds = map[string]string{
	"v1:campaigns:delivery":          "a record of one send",
	"v1:campaigns:engagementEvent":   "a record of an open or a click",
	"v1:campaigns:consentEvent":      "a record of a consent decision",
	"v1:campaigns:journeyEnrollment": "a record of a contact entering a journey",
	"v1:campaigns:newsletterSignup":  "a record of a signup",
	"v1:campaigns:recipient":         "a contact record, reached through its audience",
	"v1:platform:packageDeployment":  "a record of one deployment on a package's timeline",
	"v1:pipelines:run":               "a record of one pipeline run",
}

// organizationKind reports whether concept is a kind whose rows an account's
// people share and whose owner is a named field: the owned tier, an owner
// field other than "id", and either account="accountId" or
// organizationOwnedConcept. Never an owner-held kind, an access code or its
// session, or an authority record (account, group, membership, invitation,
// user).
func organizationKind(concept string) bool {
	concept = strings.TrimSpace(concept)
	if _, held := ownerHeld[concept]; held || accountRowPassStays[concept] || accountRowPassAuthority[concept] {
		return false
	}
	decl := rowAuthzDeclFor(concept)
	if decl == nil || decl.Tier != langparser.RowAuthzOwned {
		return false
	}
	owner := strings.TrimSpace(decl.Owner)
	if owner == "" || owner == langparser.RowAuthzSelfOwnedField {
		return false
	}
	// account="accountIds" (a list) is deliberately not matched: such a row
	// is its owner's, shared with accounts, and never the account's to keep.
	return strings.TrimSpace(decl.Account) == "accountId" || organizationOwnedConcept(concept)
}

// passesToAccountOwner reports whether a removed member's rows of concept pass
// to the account's owner: an organization kind on ownerPassKinds.
func passesToAccountOwner(concept string) bool {
	_, listed := ownerPassKinds[strings.TrimSpace(concept)]
	return listed && organizationKind(concept)
}

// PassesToAccountOwner is passesToAccountOwner for integrations/identity's
// parity test (ownership_transfer_kinds_test.go): no kind whose owner stays
// where it was stamped may pass. It exists for that test only.
func PassesToAccountOwner(concept string) bool { return passesToAccountOwner(concept) }

// accountPassKinds is every kind that passes, sorted so a partial failure
// reports the same progress every time.
func accountPassKinds() []string {
	names := []string{}
	for name := range ownerPassKinds {
		if passesToAccountOwner(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// accountPassRow is one newest row of a kind that passes, recorded under an
// account: its kind, its id, its owner field and the bare owner it names.
type accountPassRow struct{ concept, id, field, owner string }

// accountPassRows is every newest row of a kind that passes (accountPassKinds),
// recorded under the account, with the bare owner it names in either
// spelling; a row naming no owner is left out. It is the ONE reader of these
// rows: the hand-on (passAccountRows) keeps one person's, and the client
// boundary pass (client_boundary_pass.go) asks who owns any.
//
// COST. Rows are decided by the account index readers (AccountKindRowIDs,
// AccountRowHeads), kind by kind, over the kinds that pass only. It must never
// walk a record kind: those hold thousands of rows per account and none of
// them passes.
//
// It takes the *sql.Tx, not bun's: the account readers write $n placeholders,
// which bun's own QueryContext would try to format as its own. The caller's
// transaction is what holds withIndexPlans' transaction-local settings and
// makes every kind read from one instant.
func accountPassRows(ctx context.Context, tx *sql.Tx, accountID string) ([]accountPassRow, error) {
	var out []accountPassRow
	for _, concept := range accountPassKinds() {
		field := strings.TrimSpace(rowAuthzDeclFor(concept).Owner)
		ids, err := AccountKindRowIDs(ctx, tx, accountID, concept)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", concept, err)
		}
		for start := 0; start < len(ids); start += accountRowHeadsLimit {
			end := min(start+accountRowHeadsLimit, len(ids))
			err := AccountRowHeads(ctx, tx, concept, ids[start:end], func(newest memorynodes.MemoryNode, _ bool, _ time.Time) error {
				var payload map[string]any
				if json.Unmarshal(newest.Payload, &payload) != nil {
					return nil
				}
				if owner := BareShortId(strings.TrimSpace(stringFromAny(payload[field]))); owner != "" {
					out = append(out, accountPassRow{concept: concept, id: newest.ID, field: field, owner: owner})
				}
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", concept, err)
			}
		}
	}
	return out, nil
}

// passAccountRows gives toUserID every newest row of a kind that passes,
// recorded under the account and owned by fromUserID (found by
// accountPassRows, whose COST note binds here). Internal origin, the cluster's
// own actor, the hand-on mark. It keeps going past a row that fails, logging
// it, and answers the count moved and every failure joined.
func (e *MemQLEngine) passAccountRows(ctx context.Context, accountID, fromUserID, toUserID string) (int, error) {
	accountID, from, to := BareShortId(strings.TrimSpace(accountID)), BareShortId(strings.TrimSpace(fromUserID)), BareShortId(strings.TrimSpace(toUserID))
	if accountID == "" || from == "" || to == "" || from == to {
		return 0, nil
	}
	db := e.database()
	if db == nil {
		return 0, errors.New("account_row_pass_unavailable: no database")
	}
	var targets []accountPassRow
	err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, btx bun.Tx) error {
		rows, err := accountPassRows(ctx, btx.Tx, accountID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.owner == from {
				targets = append(targets, row)
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("account_row_pass: reading the account's rows: %w", err)
	}
	// The cluster acting, with internal origin for these writes alone: the
	// person who removed the member is not the writer (see
	// accountRowPassActor). The hand-on mark is what lets the write past the
	// engine's owner restore (ownerHandOnWrite).
	writeCtx := contextWithOwnerHandOn(auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(ctx, accountRowPassActor)))
	moved := 0
	var failures []error
	for _, row := range targets {
		payload, err := json.Marshal(map[string]any{row.field: to})
		if err == nil {
			_, err = e.Execute(writeCtx, fmt.Sprintf(`insert(%s, id=%s, payload=%s)`,
				langparser.QuoteString(row.concept), langparser.QuoteString(row.id), string(payload)))
		}
		if err != nil {
			e.accountRowPassLogger().Error("a removed member's row did not pass to the account's owner",
				slog.String("account", accountID), slog.String("person", from), slog.String("concept", row.concept),
				slog.String("rowId", row.id), slog.Any("error", err))
			failures = append(failures, fmt.Errorf("%s %s: %w", row.concept, row.id, err))
			continue
		}
		moved++
	}
	return moved, errors.Join(failures...)
}

// accountRowPassLogger is the engine's logger, or the default one for an
// engine built without its component (some tests): a hand-on failure must be
// logged, never a nil dereference.
func (e *MemQLEngine) accountRowPassLogger() *slog.Logger {
	if e.Component != nil && e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}
