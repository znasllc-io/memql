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
//     access transaction (recordAccountHandOns). It commits with the removal
//     or not at all.
//  2. After the commit, the same call works the open intents
//     (RunPendingAccountHandOns) under a deadline of its own. Any replica may
//     run it again later; a later task's background runner calls it on every
//     tick. An intent is taken FOR UPDATE SKIP LOCKED, so two replicas never
//     work the same one, and one whose pass failed stays open. A crash, a
//     timeout or a replica change between the commit and the hand-on leaves an
//     open intent, never a lost one.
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

// accountHandOnRunTimeout bounds the run right after a removal commits. The
// access operation's own deadline (15 seconds) covers its transaction and is
// nearly spent by then; an intent this run does not finish stays open.
const accountHandOnRunTimeout = 30 * time.Second

// accountHandOnBatch is the most intents one run takes.
const accountHandOnBatch = 20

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

// passAccountRows gives toUserID every newest row of a kind that passes,
// recorded under the account and owned by fromUserID. Internal origin, the
// cluster's own actor, the hand-on mark. It keeps going past a row that fails,
// logging it, and answers the count moved and every failure joined.
//
// COST. Rows are decided by the account index readers (AccountKindRowIDs,
// AccountRowHeads), kind by kind, over the kinds that pass only. It must never
// walk a record kind: those hold thousands of rows per account and none of
// them passes.
func (e *MemQLEngine) passAccountRows(ctx context.Context, accountID, fromUserID, toUserID string) (int, error) {
	accountID, from, to := BareShortId(strings.TrimSpace(accountID)), BareShortId(strings.TrimSpace(fromUserID)), BareShortId(strings.TrimSpace(toUserID))
	if accountID == "" || from == "" || to == "" || from == to {
		return 0, nil
	}
	db := e.database()
	if db == nil {
		return 0, errors.New("account_row_pass_unavailable: no database")
	}
	type target struct{ concept, id, field string }
	var targets []target
	// One read-only transaction for the decision, so every kind is read from
	// one instant and withIndexPlans' transaction-local settings hold.
	err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, btx bun.Tx) error {
		// The *sql.Tx, not bun's: the account readers write $n placeholders,
		// which bun's own QueryContext would try to format as its own.
		tx := btx.Tx
		for _, concept := range accountPassKinds() {
			field := strings.TrimSpace(rowAuthzDeclFor(concept).Owner)
			ids, err := AccountKindRowIDs(ctx, tx, accountID, concept)
			if err != nil {
				return fmt.Errorf("%s: %w", concept, err)
			}
			for start := 0; start < len(ids); start += accountRowHeadsLimit {
				end := min(start+accountRowHeadsLimit, len(ids))
				err := AccountRowHeads(ctx, tx, concept, ids[start:end], func(newest memorynodes.MemoryNode, _ bool, _ time.Time) error {
					var payload map[string]any
					if json.Unmarshal(newest.Payload, &payload) != nil {
						return nil
					}
					if BareShortId(strings.TrimSpace(stringFromAny(payload[field]))) == from {
						targets = append(targets, target{concept: concept, id: newest.ID, field: field})
					}
					return nil
				})
				if err != nil {
					return fmt.Errorf("%s: %w", concept, err)
				}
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

// removedFromAccount is the people an access change took out of a client
// account's own group, by removal or by leaving, bare and once each.
//
// Only the account's own group (acct-<account>) counts: a removal from a
// custom group is not a removal from the account, since the person still
// belongs to it. The primary account answers nobody: primary staff are in it
// by their cluster role, and what they own there is the cluster's to keep.
func removedFromAccount(accountID string, written []memorynodes.Node) []string {
	accountID = BareShortId(accountID)
	if accountID == "" || accountID == "self" {
		return nil
	}
	removed := []string{}
	seen := map[string]bool{}
	for _, node := range written {
		if node.Concept != conceptIdentityGroupMembership {
			continue
		}
		var p map[string]any
		if json.Unmarshal(node.Payload, &p) != nil {
			continue
		}
		person := BareShortId(stringFromAny(p["userId"]))
		if BareShortId(stringFromAny(p["groupId"])) != "acct-"+accountID || stringFromAny(p["status"]) != "removed" || person == "" || seen[person] {
			continue
		}
		seen[person] = true
		removed = append(removed, person)
	}
	return removed
}

// recordAccountHandOns writes one open intent per removed person inside the
// access transaction, so the intent commits with the removal or not at all.
//
// A node of this release can serve before the migration job has created the
// table. The insert therefore sits in a savepoint: a missing table rolls back
// to it, is logged once for the call, and the removal goes on without an
// intent (the removal is the authority decision; refusing it for want of
// bookkeeping would be the worse failure). Any other error fails the change,
// because a removal whose intent was meant to be written and was not is
// exactly the silent loss this table exists to prevent.
func (e *MemQLEngine) recordAccountHandOns(ctx context.Context, tx bun.Tx, accountID string, people []string) error {
	if len(people) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT account_hand_on"); err != nil {
		return err
	}
	for _, person := range people {
		_, err := tx.ExecContext(ctx, `INSERT INTO account_owner_hand_on (account_id, from_user_id, requested_at) VALUES (?, ?, clock_timestamp())`, BareShortId(accountID), person)
		if err == nil {
			continue
		}
		if !isMissingRelation(err) {
			return fmt.Errorf("account_hand_on: recording the hand-on for %s: %w", person, err)
		}
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT account_hand_on"); rbErr != nil {
			return rbErr
		}
		e.accountRowPassLogger().Warn("the account owner hand-on table is not there yet (migration pending); the removal goes on without a hand-on intent",
			slog.String("account", BareShortId(accountID)), slog.Any("people", people))
		return nil
	}
	_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT account_hand_on")
	return err
}

// RunPendingAccountHandOns works up to accountHandOnBatch open hand-on
// intents, oldest first, and answers how many it completed. Each is taken FOR
// UPDATE SKIP LOCKED in one transaction, so two replicas never work the same
// intent. For each it loads the account's state afresh: an account no longer
// active, or a person back in it, completes the intent with nothing moved;
// otherwise the person's rows pass to the account's CURRENT owner and the
// intent records done_at and rows_moved. An intent whose pass returned an
// error, or whose account has no owner to receive, stays open for the next
// run. A missing table answers 0, nil (the migration has not run yet).
//
// Nothing in this package calls it on a timer; the access operation calls it
// right after a removal commits, and a later task's background runner calls it
// on every tick.
func (e *MemQLEngine) RunPendingAccountHandOns(ctx context.Context) (done int, err error) {
	if e == nil || e.database() == nil {
		return 0, nil
	}
	db := e.database()
	var failures []error
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		type intent struct {
			Account string    `bun:"account_id"`
			Person  string    `bun:"from_user_id"`
			At      time.Time `bun:"requested_at"`
		}
		var intents []intent
		if err := tx.NewRaw(`SELECT account_id, from_user_id, requested_at FROM account_owner_hand_on
			WHERE done_at IS NULL ORDER BY requested_at LIMIT ? FOR UPDATE SKIP LOCKED`, accountHandOnBatch).Scan(ctx, &intents); err != nil {
			if isMissingRelation(err) {
				return nil
			}
			return err
		}
		for _, in := range intents {
			moved := 0
			s, loadErr := loadAccountAccess(ctx, tx, in.Account)
			switch {
			case loadErr != nil && strings.HasPrefix(loadErr.Error(), "account_unavailable"):
				// The account is gone or archived: nobody is left to receive,
				// and nothing will be.
			case loadErr != nil:
				failures = append(failures, fmt.Errorf("%s/%s: %w", in.Account, in.Person, loadErr))
				continue
			case s.inAccount(in.Person) != "":
				// Back in the account before the hand-on ran: their things
				// are theirs again.
			case s.owner() == "":
				failures = append(failures, fmt.Errorf("%s/%s: account_owner_required: the account has no owner to receive", in.Account, in.Person))
				continue
			default:
				n, passErr := e.passAccountRows(ctx, in.Account, in.Person, s.owner())
				if passErr != nil {
					failures = append(failures, fmt.Errorf("%s/%s: %w", in.Account, in.Person, passErr))
					continue
				}
				moved = n
			}
			if _, err := tx.ExecContext(ctx, `UPDATE account_owner_hand_on SET done_at = clock_timestamp(), rows_moved = ?
				WHERE account_id = ? AND from_user_id = ? AND requested_at = ?`, moved, in.Account, in.Person, in.At); err != nil {
				return err
			}
			done++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return done, errors.Join(failures...)
}
