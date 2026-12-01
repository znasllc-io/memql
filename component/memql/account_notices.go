package memql

// THE ACCOUNT NOTICES OUTBOX (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2 and D12).
//
// When a client account's owner is replaced or handed on, or somebody is
// placed in an account, the people it concerns are told by email. This file
// holds the outbox those emails wait in: the row a change writes, the claim a
// sending pass takes, and the record that a notice went. The pass itself is
// integrations/accounts/notices.go, the words are
// component/identity/emailsender/account_notice.go, and app/account_notices.go
// connects the two.
//
// WRITTEN WITH THE CHANGE. writeAccountNotice inserts into account_notice on
// the transaction of the change it announces (the owner change, an accepted
// owner invitation, a placement), so the notice commits with the change or not
// at all: nobody is told about a change that rolled back, and no change goes
// untold because the mail server was down when it was made. Writing sends
// nothing. Mail is slow, fails and is tried again, and none of that belongs
// inside the account authority lock that every identity write waits on.
//
// THE CLIENT BOUNDARY PASS'S NOTICE. The one-time pass (client_boundary_pass.go)
// records, per client account, which primary people it placed there, in
// client_boundary_notice. The same claim sends it, as kind
// AccountNoticeBoundary, to the account's owner as the account row names them
// WHEN IT IS SENT, not as the pass recorded: the owner may have changed since
// the pass ran. The pass's rule for whom to tell is applied again then: an
// active person with an address who is not primary staff, because the primary
// side needs no notice of its own staff.
//
// CLAIMED ONCE. ClaimAccountNotices takes what is owed in one statement per
// table, in one transaction: UPDATE ... SET tried_at WHERE the row is in a
// subselect taken FOR UPDATE SKIP LOCKED. The claim and its stamp are one
// statement, so two replicas never take one row: a row another replica is
// claiming is locked and skipped, not waited for, and a row it has claimed is
// stamped and no longer owed. The automation's lease places the pass on one
// bff replica, and a lease can change hands; the claim, not the lease, is what
// makes a notice go once (TestTwoReplicasClaimDisjointNotices).
//
// HALF AN HOUR BETWEEN TRIES. A claimed notice is owed again only
// accountNoticeRetryEvery after its stamp. That one interval is both the wait
// after a failed send and the protection of a send still running: the pass
// bounds each send (integrations/accounts/notices.go), so a notice is settled
// or given up long before another pass may take it. A notice is told twice
// only when it went and the record that it went could not be written; told
// twice was chosen over possibly never.
//
// WHO IS TOLD is decided when the notice is claimed, from the user row as it
// is then: the recipient of an account_notice row, or the boundary notice's
// account's current owner. A notice nobody can be told (the person is
// inactive, unknown or has no address, or the account's owner is primary
// staff) is settled at once as 'nobody' and not answered, so the pass does not
// ask about it again every minute for ever.
//
// A KIND THIS ENGINE CANNOT WORD IS NOT CLAIMED. kind carries no CHECK, so a
// later release adds a kind without a migration. During a roll an engine of
// this release would claim that release's notice, find no words for it, fail
// to send it and hold it for half an hour; it claims only the kinds below, and
// leaves the rest for an engine that has their words
// (TestANoticeOfAKindThisEngineDoesNotKnowIsLeftForOneThatDoes).
//
// Regression tests: account_notices_db_test.go; the pass in
// integrations/accounts/notices_db_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/core/logger"
)

const (
	AccountNoticeOwnerReplacedPrevious = "owner-replaced-previous" // to the owner the primary owner replaced
	AccountNoticeOwnerReplacedNew      = "owner-replaced-new"      // to the owner the primary owner named
	AccountNoticeOwnerTransferredNew   = "owner-transferred-new"   // to the member a client's own owner handed the account to
	AccountNoticeBoundary              = "boundary"                // a client_boundary_notice row (the one-time pass's)
	AccountNoticePersonPlaced          = "person-placed"           // to a client account's owner
	accountNoticeRetryEvery            = 30 * time.Minute
)

// accountNoticeKinds are the kinds that live in account_notice: every kind but
// the pass's, whose rows live in client_boundary_notice. The one list the
// writer refuses by and the claim selects by.
var accountNoticeKinds = []string{
	AccountNoticeOwnerReplacedPrevious,
	AccountNoticeOwnerReplacedNew,
	AccountNoticeOwnerTransferredNew,
	AccountNoticePersonPlaced,
}

// How a notice was settled, in its settled column.
const (
	accountNoticeSettledSent   = "sent"
	accountNoticeSettledNobody = "nobody"
)

// NoticePerson is a person a notice names. Role is their role in the account
// ("owner", "developer", "admin", "member", "viewer"), or "" where the writer
// knew none: the client boundary pass records who it placed, not at which
// role. The JSON keys are the ones that pass writes ({"id","name","email"}),
// so its list reads into this type as it stands.
type NoticePerson struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	Role  string `json:"role,omitempty"`
}

// AccountNoticeFacts is what happened, as the writer knew it when the change
// committed. Which fields a kind carries is the words' business
// (component/identity/emailsender/account_notice.go).
type AccountNoticeFacts struct {
	AccountName     string         `json:"accountName"`
	By              *NoticePerson  `json:"by,omitempty"`
	Previous        *NoticePerson  `json:"previous,omitempty"`
	New             *NoticePerson  `json:"new,omitempty"`
	Person          *NoticePerson  `json:"person,omitempty"`
	KeptAsDeveloper bool           `json:"keptAsDeveloper,omitempty"`
	PrimaryPeople   []NoticePerson `json:"primaryPeople,omitempty"`
	At              time.Time      `json:"at"`
}

// AccountNotice is one claimed notice: who is told, and what. ID is the
// account_notice row's id, or "boundary:" and the account for the pass's
// notice, whose table is keyed by account.
type AccountNotice struct {
	ID, AccountID, Kind string
	Recipient           NoticePerson // resolved when claimed; Role is not
	Facts               AccountNoticeFacts
}

// AccountNoticeClaim is what one claim took: the notices somebody can be told,
// oldest first (account_notice's, then the pass's), and what became of the
// rest. Nobody is how many it settled because nobody could be told. Unread is
// how many it could not address because a read failed; those stay owed and
// are claimed again after accountNoticeRetryEvery.
type AccountNoticeClaim struct {
	Notices []AccountNotice
	Nobody  int
	Unread  int
}

// writeAccountNotice records one notice inside the caller's transaction: the
// notice commits with the change it announces, or not at all. It refuses a
// kind outside the closed set, the pass's own kind among them (that notice
// lives in client_boundary_notice), and a notice that names no account or no
// person: a refusal fails the caller's change, which is the safe direction
// for a change whose announcement is part of it. It never sends.
func writeAccountNotice(ctx context.Context, tx bun.IDB, accountID, kind, recipientUserID string, facts AccountNoticeFacts) error {
	if !accountNoticeKindWritten(kind) {
		return fmt.Errorf("account_notice_kind: %q is not a notice this engine writes", kind)
	}
	account := BareShortId(strings.TrimSpace(accountID))
	recipient := BareShortId(strings.TrimSpace(recipientUserID))
	if account == "" || recipient == "" {
		return errors.New("account_notice_unaddressed: a notice names the account and the person it tells")
	}
	// Every notice says when; a writer that left the time out means now.
	if facts.At.IsZero() {
		facts.At = time.Now().UTC()
	}
	encoded, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO account_notice (id, account_id, kind, recipient_user_id, facts) VALUES (?, ?, ?, ?, ?::jsonb)`,
		id.NewShortId(), account, kind, recipient, string(encoded))
	return err
}

func accountNoticeKindWritten(kind string) bool {
	for _, known := range accountNoticeKinds {
		if kind == known {
			return true
		}
	}
	return false
}

// ClaimAccountNotices takes up to limit owed notices, oldest first, and
// answers the ones somebody can be told. See ClaimOwedAccountNotices.
func (e *MemQLEngine) ClaimAccountNotices(ctx context.Context, limit int) ([]AccountNotice, error) {
	claim, err := e.ClaimOwedAccountNotices(ctx, limit)
	return claim.Notices, err
}

// ClaimOwedAccountNotices is the claim with the counts the sending pass
// reports: up to limit owed notices in all, account_notice's first and then
// the pass's, each stamped as tried in the statement that takes it. The
// notices nobody can be told are settled here and counted, not answered. An
// error means nothing was claimed.
func (e *MemQLEngine) ClaimOwedAccountNotices(ctx context.Context, limit int) (AccountNoticeClaim, error) {
	var out AccountNoticeClaim
	if e == nil || limit <= 0 {
		return out, nil
	}
	db := e.database()
	if db == nil {
		return out, errors.New("account notices: this node has no database")
	}
	var notices, boundary []accountNoticeClaimed
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		retry := accountNoticeRetryEvery.Seconds()
		if err := tx.NewRaw(`UPDATE account_notice SET tried_at = clock_timestamp()
			WHERE id IN (SELECT id FROM account_notice
			              WHERE sent_at IS NULL AND kind IN (?)
			                AND (tried_at IS NULL OR tried_at < clock_timestamp() - make_interval(secs => ?))
			              ORDER BY created_at, id LIMIT ? FOR UPDATE SKIP LOCKED)
			RETURNING id, account_id, kind, recipient_user_id, facts, created_at`,
			bun.In(accountNoticeKinds), retry, limit).Scan(ctx, &notices); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		left := limit - len(notices)
		if left <= 0 {
			return nil
		}
		if err := tx.NewRaw(`UPDATE client_boundary_notice SET tried_at = clock_timestamp()
			WHERE account_id IN (SELECT account_id FROM client_boundary_notice
			                      WHERE sent_at IS NULL
			                        AND (tried_at IS NULL OR tried_at < clock_timestamp() - make_interval(secs => ?))
			                      ORDER BY created_at, account_id LIMIT ? FOR UPDATE SKIP LOCKED)
			RETURNING account_id, people, created_at`,
			retry, left).Scan(ctx, &boundary); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil
	})
	if err != nil {
		return AccountNoticeClaim{}, fmt.Errorf("account notices: claim: %w", err)
	}
	// RETURNING answers in no particular order.
	sort.Slice(notices, func(a, b int) bool { return notices[a].before(notices[b], notices[a].ID, notices[b].ID) })
	sort.Slice(boundary, func(a, b int) bool {
		return boundary[a].before(boundary[b], boundary[a].AccountID, boundary[b].AccountID)
	})
	for i := range boundary {
		boundary[i].Kind = AccountNoticeBoundary
	}

	// Addressed after the claim committed, outside its transaction: the
	// stamps are what keep the rows this replica's, and a read made under
	// the row locks would only hold them longer.
	for _, row := range append(notices, boundary...) {
		notice, addressed, err := e.addressAccountNotice(ctx, db, row)
		switch {
		case err != nil:
			out.Unread++
			if e.Component != nil && e.Logger != nil {
				e.Logger.Warn("account notices: whom a notice is for could not be read; it is claimed again in half an hour",
					"noticeId", row.noticeID(), "kind", row.Kind, logger.Subject(conceptAccount, row.AccountID), "error", err)
			}
		case !addressed:
			out.Nobody++
			if err := e.settleAccountNotice(ctx, notice, accountNoticeSettledNobody); err != nil && e.Component != nil && e.Logger != nil {
				e.Logger.Warn("account notices: a notice nobody can be told could not be settled; it is asked about again in half an hour",
					"noticeId", row.noticeID(), "kind", row.Kind, logger.Subject(conceptAccount, row.AccountID), "error", err)
			}
		default:
			out.Notices = append(out.Notices, notice)
		}
	}
	return out, nil
}

// accountNoticeClaimed is one row a claim took, from either table. The pass's
// rows carry people and no id, kind, recipient or facts.
type accountNoticeClaimed struct {
	ID        string          `bun:"id"`
	AccountID string          `bun:"account_id"`
	Kind      string          `bun:"kind"`
	Recipient string          `bun:"recipient_user_id"`
	Facts     json.RawMessage `bun:"facts"`
	People    json.RawMessage `bun:"people"`
	CreatedAt time.Time       `bun:"created_at"`
}

// before orders claimed rows oldest first, then by key, the order the claim
// selected them in.
func (r accountNoticeClaimed) before(other accountNoticeClaimed, key, otherKey string) bool {
	if !r.CreatedAt.Equal(other.CreatedAt) {
		return r.CreatedAt.Before(other.CreatedAt)
	}
	return key < otherKey
}

// noticeID is the notice's id as AccountNotice carries it.
func (r accountNoticeClaimed) noticeID() string {
	if r.Kind == AccountNoticeBoundary {
		return "boundary:" + r.AccountID
	}
	return r.ID
}

// addressAccountNotice resolves whom a claimed notice is for. addressed is
// false when nobody can be told; the notice is then still answered, so the
// caller can settle it. An error is a read that failed: nobody is decided.
func (e *MemQLEngine) addressAccountNotice(ctx context.Context, db bun.IDB, row accountNoticeClaimed) (AccountNotice, bool, error) {
	notice := AccountNotice{ID: row.noticeID(), AccountID: row.AccountID, Kind: row.Kind}
	if row.Kind == AccountNoticeBoundary {
		return e.addressBoundaryNotice(ctx, db, notice, row)
	}
	// Only a direct insert can store facts that do not read, and no later try
	// would read them either: nobody can be told.
	if err := json.Unmarshal(row.Facts, &notice.Facts); err != nil {
		if e.Component != nil && e.Logger != nil {
			e.Logger.Warn("account notices: a notice's facts do not read, so it is settled with nobody told",
				"noticeId", row.ID, "kind", row.Kind, logger.Subject(conceptAccount, row.AccountID))
		}
		return notice, false, nil
	}
	recipient, addressed, err := noticeRecipient(ctx, db, row.Recipient, false)
	if err != nil || !addressed {
		return notice, false, err
	}
	notice.Recipient = recipient
	if strings.TrimSpace(notice.Facts.AccountName) == "" {
		// A writer that knew no name: the account's own, as it is now.
		name, err := accountNoticeAccountName(ctx, db, row.AccountID)
		if err != nil {
			return notice, false, err
		}
		notice.Facts.AccountName = name
	}
	return notice, true, nil
}

// addressBoundaryNotice tells the pass's notice to the account's owner as the
// account row names them now, under the account's name now, listing who the
// pass recorded.
func (e *MemQLEngine) addressBoundaryNotice(ctx context.Context, db bun.IDB, notice AccountNotice, row accountNoticeClaimed) (AccountNotice, bool, error) {
	account, found, err := authorityRow(ctx, db, conceptAccount, row.AccountID)
	if err != nil {
		return notice, false, err
	}
	payload := accountRowPayload(account)
	owner := BareShortId(strings.TrimSpace(stringFromAny(payload["ownerUserId"])))
	if !found || owner == "" {
		return notice, false, nil
	}
	var people []NoticePerson
	if err := json.Unmarshal(row.People, &people); err != nil {
		if e.Component != nil && e.Logger != nil {
			e.Logger.Warn("account notices: the client boundary pass's list does not read, so its notice is settled with nobody told",
				"noticeId", notice.ID, logger.Subject(conceptAccount, row.AccountID))
		}
		return notice, false, nil
	}
	recipient, addressed, err := noticeRecipient(ctx, db, owner, true)
	if err != nil || !addressed {
		return notice, false, err
	}
	notice.Recipient = recipient
	notice.Facts = AccountNoticeFacts{
		AccountName:   strings.TrimSpace(stringFromAny(payload["name"])),
		PrimaryPeople: people,
		At:            row.CreatedAt.UTC(),
	}
	return notice, true, nil
}

// noticeRecipient is the person a notice can be told to: an active user with
// an address, read from their newest user row. notStaff refuses primary staff
// too (the boundary notice's rule). addressed is false when nobody can be
// told; an error is a read that failed.
func noticeRecipient(ctx context.Context, db bun.IDB, userID string, notStaff bool) (NoticePerson, bool, error) {
	userID = BareShortId(strings.TrimSpace(userID))
	if userID == "" {
		return NoticePerson{}, false, nil
	}
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userID)
	if err != nil {
		return NoticePerson{}, false, err
	}
	payload := accountRowPayload(user)
	address := strings.TrimSpace(stringFromAny(payload["primaryEmail"]))
	if !found || !activeAuthorityUser(payload) || address == "" {
		return NoticePerson{}, false, nil
	}
	if notStaff && auth.IsClusterOperator(auth.Role(stringFromAny(payload["role"]))) {
		return NoticePerson{}, false, nil
	}
	return NoticePerson{ID: userID, Name: strings.TrimSpace(stringFromAny(payload["displayName"])), Email: address}, true, nil
}

// accountNoticeAccountName is an account's name as its row says now, or "".
func accountNoticeAccountName(ctx context.Context, db bun.IDB, accountID string) (string, error) {
	account, _, err := authorityRow(ctx, db, conceptAccount, accountID)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(stringFromAny(accountRowPayload(account)["name"])), nil
}

// SettleAccountNotice records that a notice was sent, on the row's own table.
// A notice already settled is left as it is, so a second settle changes
// nothing. A send that failed is not settled: its stamp keeps it out of the
// passes for accountNoticeRetryEvery.
func (e *MemQLEngine) SettleAccountNotice(ctx context.Context, n AccountNotice) error {
	return e.settleAccountNotice(ctx, n, accountNoticeSettledSent)
}

func (e *MemQLEngine) settleAccountNotice(ctx context.Context, n AccountNotice, how string) error {
	if e == nil {
		return errors.New("account notices: no engine")
	}
	db := e.database()
	if db == nil {
		return errors.New("account notices: this node has no database")
	}
	switch {
	case n.Kind == AccountNoticeBoundary:
		_, err := db.ExecContext(ctx, `UPDATE client_boundary_notice SET sent_at = clock_timestamp(), settled = ?
			WHERE account_id = ? AND sent_at IS NULL`, how, n.AccountID)
		return err
	case accountNoticeKindWritten(n.Kind):
		_, err := db.ExecContext(ctx, `UPDATE account_notice SET sent_at = clock_timestamp(), settled = ?
			WHERE id = ? AND sent_at IS NULL`, how, n.ID)
		return err
	}
	return fmt.Errorf("account notices: %q is not a notice kind", n.Kind)
}
