package memql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
)

// The outbox of account notices (account_notices.go): a notice is written in
// the transaction of the change it announces, claimed by exactly one pass,
// and settled once.

// withNoticeTables creates the outbox's tables in the engine's schema: the
// client boundary pass's, then this release's notice table and the two
// columns it adds to the pass's notices. The two-engine fixture copies only
// the row tables.
func withNoticeTables(t *testing.T, e *MemQLEngine) {
	t.Helper()
	withBoundaryTables(t, e)
	raw, err := os.ReadFile("../database/memory-nodes/migrations/20261129060000_account_notice.up.sql")
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(), string(raw))
	require.NoError(t, err)
}

// noticeRecord is one stored account_notice row.
type noticeRecord struct {
	ID        string          `bun:"id"`
	Account   string          `bun:"account_id"`
	Kind      string          `bun:"kind"`
	Recipient string          `bun:"recipient_user_id"`
	Facts     json.RawMessage `bun:"facts"`
	TriedAt   *time.Time      `bun:"tried_at"`
	SentAt    *time.Time      `bun:"sent_at"`
	Settled   *string         `bun:"settled"`
}

func storedNotices(t *testing.T, e *MemQLEngine) []noticeRecord {
	t.Helper()
	var out []noticeRecord
	require.NoError(t, e.database().NewRaw(`SELECT id, account_id, kind, recipient_user_id, facts, tried_at, sent_at, settled
		FROM account_notice ORDER BY created_at, id`).Scan(context.Background(), &out))
	return out
}

func storedNotice(t *testing.T, e *MemQLEngine, id string) noticeRecord {
	t.Helper()
	for _, n := range storedNotices(t, e) {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("no account_notice row %q", id)
	return noticeRecord{}
}

// boundaryNoticeRecord is one stored client_boundary_notice row, with the
// columns this release adds.
type boundaryNoticeRecord struct {
	Account string     `bun:"account_id"`
	TriedAt *time.Time `bun:"tried_at"`
	SentAt  *time.Time `bun:"sent_at"`
	Settled *string    `bun:"settled"`
}

func storedBoundaryNotice(t *testing.T, e *MemQLEngine, account string) boundaryNoticeRecord {
	t.Helper()
	var out []boundaryNoticeRecord
	require.NoError(t, e.database().NewRaw(`SELECT account_id, tried_at, sent_at, settled FROM client_boundary_notice WHERE account_id = ?`, account).
		Scan(context.Background(), &out))
	require.Len(t, out, 1, "client_boundary_notice row for %s", account)
	return out[0]
}

// oweNotice stores one owed notice directly, with its own id and time, so a
// test can say which is oldest.
func oweNotice(t *testing.T, e *MemQLEngine, id, kind, recipient string, at time.Time) {
	t.Helper()
	facts, err := json.Marshal(AccountNoticeFacts{AccountName: "Client", At: at})
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(),
		`INSERT INTO account_notice (id, account_id, kind, recipient_user_id, facts, created_at) VALUES (?, 'client', ?, ?, ?::jsonb, ?)`,
		id, kind, recipient, string(facts), at)
	require.NoError(t, err)
}

// oweBoundaryNotice stores the pass's notice for one account as the pass
// writes it.
func oweBoundaryNotice(t *testing.T, e *MemQLEngine, account, owner string, people []map[string]string) {
	t.Helper()
	encoded, err := json.Marshal(people)
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(),
		`INSERT INTO client_boundary_notice (account_id, owner_user_id, people) VALUES (?, ?, ?::jsonb)`, account, owner, string(encoded))
	require.NoError(t, err)
}

func noticeIDs(notices []AccountNotice) []string {
	ids := make([]string, 0, len(notices))
	for _, n := range notices {
		ids = append(ids, n.ID)
	}
	return ids
}

func claimNotices(t *testing.T, e *MemQLEngine, limit int) []AccountNotice {
	t.Helper()
	notices, err := e.ClaimAccountNotices(context.Background(), limit)
	require.NoError(t, err)
	return notices
}

// noticeEngine is one engine on a schema of its own, holding the outbox and
// three people who can be told.
func noticeEngine(t *testing.T) *MemQLEngine {
	t.Helper()
	e := hierarchyTestEngine(t)
	withNoticeTables(t, e)
	for _, person := range []string{"dana", "erin", "finn"} {
		seedPrincipal(t, e, person, auth.Role("viewer"))
	}
	return e
}

func TestANoticeIsWrittenOnlyWithTheTransactionThatAnnouncesIt(t *testing.T) {
	e := noticeEngine(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC)
	facts := AccountNoticeFacts{
		AccountName:     "Client",
		By:              &NoticePerson{ID: "primary-owner", Name: "Pat Primary", Email: "pat@example.test", Role: "owner"},
		Previous:        &NoticePerson{ID: "client-owner", Name: "Olive", Email: "olive@example.test", Role: "owner"},
		New:             &NoticePerson{ID: "dana", Name: "Dana", Email: "dana@example.test", Role: "owner"},
		KeptAsDeveloper: true,
		PrimaryPeople:   []NoticePerson{{ID: "primary-owner", Name: "Pat Primary", Email: "pat@example.test", Role: "developer"}},
		At:              at,
	}

	// The change fails after the notice was written: neither commits.
	failed := errors.New("the change it announces failed")
	err := e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		require.NoError(t, writeAccountNotice(ctx, tx, "client", AccountNoticeOwnerReplacedNew, "dana", facts))
		return failed
	})
	require.ErrorIs(t, err, failed)
	require.Empty(t, storedNotices(t, e), "a notice outlived the transaction that was to announce it")

	// The change commits: so does its notice, once, with the ids bare and the
	// facts as written.
	require.NoError(t, e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return writeAccountNotice(ctx, tx, conceptAccount+":client", AccountNoticeOwnerReplacedNew, conceptIdentityUser+":dana", facts)
	}))
	rows := storedNotices(t, e)
	require.Len(t, rows, 1)
	require.NotEmpty(t, rows[0].ID)
	require.Equal(t, "client", rows[0].Account)
	require.Equal(t, "dana", rows[0].Recipient)
	require.Equal(t, AccountNoticeOwnerReplacedNew, rows[0].Kind)
	require.Nil(t, rows[0].SentAt, "writing a notice sends nothing")
	require.Nil(t, rows[0].TriedAt, "writing a notice sends nothing")
	var stored AccountNoticeFacts
	require.NoError(t, json.Unmarshal(rows[0].Facts, &stored))
	require.True(t, stored.At.Equal(at), "facts.at = %v, want %v", stored.At, at)
	stored.At = at
	require.Equal(t, facts, stored)

	// An outbox that cannot be written fails the change: the change never
	// commits without its notice.
	_, err = e.database().ExecContext(ctx, `ALTER TABLE account_notice RENAME TO account_notice_away`)
	require.NoError(t, err)
	err = e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return writeAccountNotice(ctx, tx, "client", AccountNoticeOwnerReplacedNew, "dana", facts)
	})
	_, restore := e.database().ExecContext(ctx, `ALTER TABLE account_notice_away RENAME TO account_notice`)
	require.NoError(t, restore)
	require.Error(t, err, "a notice that could not be written was reported as written")

	// A kind outside the closed set is refused, and so is the pass's own
	// kind, whose rows live in client_boundary_notice: neither is written.
	for _, kind := range []string{"owner-renamed", AccountNoticeBoundary, ""} {
		require.Error(t, writeAccountNotice(ctx, e.database(), "client", kind, "dana", facts), "kind %q", kind)
	}
	// A notice names the account and the person it tells.
	require.Error(t, writeAccountNotice(ctx, e.database(), "", AccountNoticeOwnerReplacedNew, "dana", facts))
	require.Error(t, writeAccountNotice(ctx, e.database(), "client", AccountNoticeOwnerReplacedNew, " ", facts))
	require.Len(t, storedNotices(t, e), 1, "a refused notice was written")
}

func TestClaimingTakesEachNoticeOnceAndWaitsAfterAFailure(t *testing.T) {
	e := noticeEngine(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	oweNotice(t, e, "n1", AccountNoticeOwnerReplacedNew, "dana", base)
	oweNotice(t, e, "n2", AccountNoticePersonPlaced, "erin", base.Add(time.Minute))
	oweNotice(t, e, "n3", AccountNoticeOwnerReplacedPrevious, "finn", base.Add(2*time.Minute))

	first := claimNotices(t, e, 2)
	require.Equal(t, []string{"n1", "n2"}, noticeIDs(first), "a claim takes the oldest notices first, at most limit of them")
	require.Equal(t, NoticePerson{ID: "dana", Name: "dana", Email: "dana@example.test"}, first[0].Recipient,
		"the recipient is resolved from their user row when claimed")
	require.Equal(t, AccountNoticeOwnerReplacedNew, first[0].Kind)
	require.Equal(t, "client", first[0].AccountID)
	require.Equal(t, "Client", first[0].Facts.AccountName)
	require.NotNil(t, storedNotice(t, e, "n1").TriedAt, "the claim stamps what it took")

	require.Equal(t, []string{"n3"}, noticeIDs(claimNotices(t, e, 2)), "a second claim takes what the first left")
	require.Empty(t, claimNotices(t, e, 2), "a claimed notice is not claimed again while its send may still be running")
	require.Empty(t, claimNotices(t, e, 0), "a claim of none takes none")

	// n1's send failed and nothing settled it. Half an hour after it was
	// tried, it is owed again; before that it is not.
	_, err := e.database().ExecContext(ctx, `UPDATE account_notice SET tried_at = clock_timestamp() - interval '29 minutes' WHERE id = 'n1'`)
	require.NoError(t, err)
	require.Empty(t, claimNotices(t, e, 50))
	_, err = e.database().ExecContext(ctx, `UPDATE account_notice SET tried_at = clock_timestamp() - interval '31 minutes' WHERE id = 'n1'`)
	require.NoError(t, err)
	require.Equal(t, []string{"n1"}, noticeIDs(claimNotices(t, e, 50)))
}

func TestTwoReplicasClaimDisjointNotices(t *testing.T) {
	eng, other, _, otherDB, _ := livenessEngines(t)
	t.Cleanup(eng.cache.close)
	t.Cleanup(other.cache.close)
	withNoticeTables(t, eng)
	people := []string{"dana", "erin", "finn", "gale"}
	for _, person := range people {
		seedPrincipal(t, eng, person, auth.Role("viewer"))
	}
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)

	// Both replicas claim at the same moment, round after round, so that
	// their statements overlap: no notice is answered to both.
	seen := map[string]int{}
	for round := 0; round < 5; round++ {
		for i := 0; i < 40; i++ {
			oweNotice(t, eng, fmt.Sprintf("r%d-%02d", round, i), AccountNoticePersonPlaced, people[i%len(people)], base.Add(time.Duration(round*40+i)*time.Millisecond))
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		answers := make([][]AccountNotice, 2)
		failures := make([]error, 2)
		for i, replica := range []*MemQLEngine{eng, other} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				answers[i], failures[i] = replica.ClaimAccountNotices(ctx, 50)
			}()
		}
		close(start)
		wg.Wait()
		require.NoError(t, failures[0])
		require.NoError(t, failures[1])
		got := 0
		for _, answer := range answers {
			for _, n := range answer {
				seen[n.ID]++
				got++
			}
		}
		require.Equal(t, 40, got, "round %d: the two claims answered %d notices, want the 40 owed", round, got)
	}
	for id, times := range seen {
		require.Equal(t, 1, times, "notice %s was claimed by both replicas", id)
	}
	require.Len(t, seen, 200)

	// A replica part way through its claim holds its rows. The other neither
	// takes them nor waits for them.
	for i := 0; i < 3; i++ {
		oweNotice(t, eng, fmt.Sprintf("held-%d", i), AccountNoticePersonPlaced, "dana", base.Add(time.Duration(i)*time.Second))
	}
	held, err := otherDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = held.ExecContext(ctx, `UPDATE account_notice SET tried_at = clock_timestamp() WHERE id IN ('held-0', 'held-1')`)
	require.NoError(t, err)
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	notices, err := eng.ClaimAccountNotices(bounded, 50)
	cancel()
	require.NoError(t, err, "a claim waited for rows another replica holds")
	require.Equal(t, []string{"held-2"}, noticeIDs(notices))
	require.NoError(t, held.Rollback())
	// The other replica never committed its claim, so its two rows are owed
	// and the next claim takes them.
	released := noticeIDs(claimNotices(t, eng, 50))
	sort.Strings(released)
	require.Equal(t, []string{"held-0", "held-1"}, released)
}

func TestANoticeNobodyCanReadIsSettledWithoutSending(t *testing.T) {
	e := noticeEngine(t)
	seedAuthorityFixture(t, e, conceptIdentityUser, "gone", map[string]any{"displayName": "Gone", "primaryEmail": "gone@example.test", "role": "viewer", "active": false})
	seedAuthorityFixture(t, e, conceptIdentityUser, "quiet", map[string]any{"displayName": "Quiet", "role": "viewer", "active": true})
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	oweNotice(t, e, "inactive", AccountNoticeOwnerReplacedNew, "gone", base)
	oweNotice(t, e, "no-address", AccountNoticeOwnerReplacedNew, "quiet", base.Add(time.Second))
	oweNotice(t, e, "unknown", AccountNoticeOwnerReplacedNew, "nobody-here", base.Add(2*time.Second))
	oweNotice(t, e, "told", AccountNoticeOwnerReplacedNew, "dana", base.Add(3*time.Second))

	claim, err := e.ClaimOwedAccountNotices(context.Background(), 50)
	require.NoError(t, err)
	require.Equal(t, []string{"told"}, noticeIDs(claim.Notices), "a notice nobody can be told is not answered")
	require.Equal(t, 3, claim.Nobody)
	require.Zero(t, claim.Unread)
	for _, id := range []string{"inactive", "no-address", "unknown"} {
		row := storedNotice(t, e, id)
		require.NotNil(t, row.SentAt, "%s: settled, so no later pass asks about it again", id)
		require.NotNil(t, row.Settled)
		require.Equal(t, "nobody", *row.Settled, id)
	}
	require.Nil(t, storedNotice(t, e, "told").SentAt, "claiming a notice that can be told does not settle it")

	// Settled for good: half an hour on, none of them is claimed again.
	_, err = e.database().ExecContext(context.Background(), `UPDATE account_notice SET tried_at = clock_timestamp() - interval '31 minutes'`)
	require.NoError(t, err)
	require.Equal(t, []string{"told"}, noticeIDs(claimNotices(t, e, 50)))
}

func TestABoundaryNoticeGoesToTheAccountsCurrentOwner(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	withNoticeTables(t, e)
	people := []map[string]string{{"id": "dev", "name": "Dev", "email": "dev@example.test"}}
	oweBoundaryNotice(t, e, "client", "client-owner", people)

	// The pass recorded client-owner. The account has since been handed to
	// member and renamed: the notice goes to who owns it now, under its name
	// now, and lists who the pass recorded.
	seedAuthorityFixture(t, e, conceptAccount, "client", map[string]any{"ownerUserId": "member", "name": "Client Co", "status": "active", "domainStatus": "unverified"})
	notices := claimNotices(t, e, 50)
	require.Len(t, notices, 1)
	got := notices[0]
	require.Equal(t, AccountNoticeBoundary, got.Kind)
	require.Equal(t, "client", got.AccountID)
	require.Equal(t, NoticePerson{ID: "member", Name: "member", Email: "member@example.test"}, got.Recipient)
	require.Equal(t, "Client Co", got.Facts.AccountName)
	require.Equal(t, []NoticePerson{{ID: "dev", Name: "Dev", Email: "dev@example.test"}}, got.Facts.PrimaryPeople)
	require.False(t, got.Facts.At.IsZero(), "the notice says when the pass placed them")
	require.NotNil(t, storedBoundaryNotice(t, e, "client").TriedAt)

	// Owned by a primary developer now: nobody from the client is the owner,
	// and the primary side needs no notice of its own staff.
	_, err := e.database().ExecContext(context.Background(), `UPDATE client_boundary_notice SET tried_at = NULL WHERE account_id = 'client'`)
	require.NoError(t, err)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedAuthorityFixture(t, e, conceptAccount, "client", map[string]any{"ownerUserId": "dev", "name": "Client Co", "status": "active", "domainStatus": "unverified"})
	claim, err := e.ClaimOwedAccountNotices(context.Background(), 50)
	require.NoError(t, err)
	require.Empty(t, claim.Notices)
	require.Equal(t, 1, claim.Nobody)
	row := storedBoundaryNotice(t, e, "client")
	require.NotNil(t, row.SentAt)
	require.NotNil(t, row.Settled)
	require.Equal(t, "nobody", *row.Settled)
}

func TestSettlingMarksANoticeSentOnce(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	withNoticeTables(t, e)
	ctx := context.Background()
	oweNotice(t, e, "n1", AccountNoticeOwnerReplacedNew, "member", time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond))
	oweBoundaryNotice(t, e, "client", "client-owner", []map[string]string{{"id": "dev", "name": "Dev", "email": "dev@example.test"}})

	notices := claimNotices(t, e, 50)
	require.Len(t, notices, 2, "one notice of each table")
	for _, n := range notices {
		require.NoError(t, e.SettleAccountNotice(ctx, n))
	}
	first := storedNotice(t, e, "n1")
	require.NotNil(t, first.SentAt)
	require.Equal(t, "sent", *first.Settled)
	boundary := storedBoundaryNotice(t, e, "client")
	require.NotNil(t, boundary.SentAt)
	require.Equal(t, "sent", *boundary.Settled)

	// Settling again changes nothing.
	for _, n := range notices {
		require.NoError(t, e.SettleAccountNotice(ctx, n))
	}
	require.True(t, storedNotice(t, e, "n1").SentAt.Equal(*first.SentAt), "a second settle moved sent_at")
	require.True(t, storedBoundaryNotice(t, e, "client").SentAt.Equal(*boundary.SentAt), "a second settle moved sent_at")

	// And no later claim answers either, however long ago it was tried.
	for _, stmt := range []string{
		`UPDATE account_notice SET tried_at = clock_timestamp() - interval '2 hours'`,
		`UPDATE client_boundary_notice SET tried_at = clock_timestamp() - interval '2 hours'`,
	} {
		_, err := e.database().ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.Empty(t, claimNotices(t, e, 50))

	// A notice of a kind that is no kind is not settled anywhere.
	require.Error(t, e.SettleAccountNotice(ctx, AccountNotice{ID: "n1", AccountID: "client", Kind: "owner-renamed"}))
}

// An engine claims only the kinds it has words for. A notice of a kind a
// later release added waits, untouched, for an engine of that release, rather
// than being claimed here, failing to send and waiting half an hour.
func TestANoticeOfAKindThisEngineDoesNotKnowIsLeftForOneThatDoes(t *testing.T) {
	e := noticeEngine(t)
	oweNotice(t, e, "later", "owner-renamed-in-a-later-release", "dana", time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond))
	require.Empty(t, claimNotices(t, e, 50))
	row := storedNotice(t, e, "later")
	require.Nil(t, row.TriedAt, "a kind this engine cannot word was claimed")
	require.Nil(t, row.SentAt)
}
