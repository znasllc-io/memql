package calls

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// client_boundary_db_test.go -- a deployable whose owner is somebody its account does not
// count (Task B9, row 25 of the client approval build). Nothing changes a row's owner, so a
// site in a client account can name a primary person the account removed or never placed.
// The calls rows are records of the site (Task B2), so without a mark that person's
// borrowed authority is refused every one of them, and no call could start. Every borrow
// the calls store makes is therefore marked as unattended work for the site's account
// (store.go, ownerContext).
//
// The cast: dev, a primary developer in no client account, who owns the site; acme, a client
// account owned by clientOwner, a viewer; the site is recorded in acme. Account recording is
// switched on for these tests, so every calls row the service files is recorded in acme, as
// it is on a live installation.

// boundaryCast is one test's people, account and deployable.
type boundaryCast struct {
	dev, clientOwner, acme, site string
}

func newBoundaryCast(cw *callWorld) boundaryCast {
	cw.t.Helper()
	b := boundaryCast{
		dev:         "cb-dev-" + cw.suffix,
		clientOwner: "cb-client-owner-" + cw.suffix,
		acme:        "acme-" + cw.suffix,
		site:        "cb-site-" + cw.suffix,
	}
	cw.principal(b.dev, auth.RoleDeveloper)
	cw.principal(b.clientOwner, auth.Role("viewer"))
	dbtest.SeedClientAccount(cw.t, cw.db.DB, b.acme, "Acme", b.clientOwner, "app:email", "app:pipelines", "app:deployables")
	cw.siteRow(b.site, map[string]any{"ownerUserId": "v1:identity:user:" + b.dev, "accountId": b.acme})
	// The world sweeps the calls rows it knows by their site; the media journal is not
	// among them.
	cw.t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", mediaSignalConcept).
			Where("payload->>'siteId' IN (?)", bun.In([]string{b.site, siteConcept + ":" + b.site})).Exec(context.Background())
	})
	return b
}

// rowsOf is the newest version of every row of a calls concept on the cast's site.
func (b boundaryCast) rowsOf(cw *callWorld, concept string) map[string]map[string]any {
	cw.t.Helper()
	var nodes []memorynodes.MemoryNode
	err := cw.db.NewRaw(`SELECT DISTINCT ON (id) * FROM "MemoryNodes" WHERE concept = ? AND payload->>'siteId' IN (?, ?) ORDER BY id, "createdAt" DESC`,
		concept, b.site, siteConcept+":"+b.site).Scan(context.Background(), &nodes)
	require.NoError(cw.t, err)
	out := map[string]map[string]any{}
	for _, node := range nodes {
		var payload map[string]any
		require.NoError(cw.t, json.Unmarshal(node.Payload, &payload))
		out[memql.BareShortId(node.ID)] = payload
	}
	return out
}

func (b boundaryCast) ref(cw *callWorld, account string) callrules.SiteRef {
	return callrules.SiteRef{SiteID: b.site, OwnerUserID: b.dev, AccountID: account, Deployable: "desk-" + cw.suffix}
}

// recordAccounts switches account recording on for the test, as a live installation runs,
// and back to what it was when the test ends.
func recordAccounts(t *testing.T, eng *memql.MemQLEngine) {
	t.Helper()
	was := eng.AccountStampingEnabled()
	eng.SetAccountStampingEnabled(true)
	t.Cleanup(func() { eng.SetAccountStampingEnabled(was) })
}

// mintFor writes a key for the cast's site as its owner, with the account given.
func (b boundaryCast) mintFor(cw *callWorld, account string) (string, error) {
	cw.t.Helper()
	raw, key, err := callrules.NewKey(rand.Reader)
	require.NoError(cw.t, err)
	keyID := id.NewShortId()
	row := newKey{ID: keyID, SiteID: b.site, Digest: callrules.Digest(cw.pepper(), raw[:]), Kind: "test"}
	if err := cw.calls.store.createKey(context.Background(), b.dev, account, row, time.Now()); err != nil {
		return "", err
	}
	return key, nil
}

// recordedUnder says that a calls row of the cast's site is recorded in acme and still names
// dev, who owns it: the mark changed nobody's ownership.
func (b boundaryCast) recordedUnder(t *testing.T, what string, row map[string]any) {
	t.Helper()
	require.NotNil(t, row, "no %s was stored", what)
	require.Equal(t, b.acme, bare(row["accountId"]), "the %s is not recorded in the site's account", what)
	require.Equal(t, b.dev, bare(row["ownerUserId"]), "the %s does not name the site's owner", what)
}

// TestACallIsStartedOnASiteWhoseOwnerIsNotInTheAccount: the key, the session, the room and
// a booking of a deployable whose owner the account does not count are written, in the
// site's account and naming its owner. With the account passed as "", which is the mark
// removed by hand, the first new row is refused, and so is the key's read.
func TestACallIsStartedOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T) {
	cw := newCallWorld(t, "boundary-start", 50)
	if cw == nil {
		return
	}
	b := newBoundaryCast(cw)
	recordAccounts(t, cw.eng)
	ctx := context.Background()

	_, err := b.mintFor(cw, "")
	require.ErrorIs(t, err, memql.ErrClientAccountNotJoined, "an unmarked key was filed in a client account its owner is not in")
	require.Empty(t, b.rowsOf(cw, keyConcept), "a refused key left a row")

	key, err := b.mintFor(cw, b.acme)
	require.NoError(t, err)
	keys := b.rowsOf(cw, keyConcept)
	require.Len(t, keys, 1)
	for _, row := range keys {
		b.recordedUnder(t, "key", row)
	}

	_, err = cw.svc.Unlock(ctx, b.ref(cw, ""), key)
	require.Error(t, err, "an unmarked unlock read a key recorded in a client account its owner is not in")
	require.Empty(t, b.rowsOf(cw, sessionConcept))

	sess, err := cw.svc.Unlock(ctx, b.ref(cw, b.acme), key)
	require.NoError(t, err)
	res, err := cw.svc.Start(ctx, sess, callrules.StartBody{Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Join.Outcome, "the host was not admitted: %+v", res.Join)
	booking, err := cw.svc.Schedule(ctx, sess, callrules.ScheduleRequest{Start: cw.clock.Now().Add(2 * time.Hour).Truncate(time.Second), Minutes: 30, Title: "Review"})
	require.NoError(t, err)

	for concept, what := range map[string]string{sessionConcept: "session", roomConcept: "room", seatConcept: "seat"} {
		rows := b.rowsOf(cw, concept)
		require.NotEmpty(t, rows, "no %s was stored", what)
		for _, row := range rows {
			b.recordedUnder(t, what, row)
		}
	}
	b.recordedUnder(t, "booking", cw.row(scheduledCallConcept, booking.ID))
}

// accountReadingEngine is the engine with its own read of the account a row records, and a
// count of how often it was asked for a site's.
type accountReadingEngine struct {
	liveEngine
	siteReads *atomic.Int32
}

func (e accountReadingEngine) RecordedAccountOfRow(ctx context.Context, concept, rowID string) (string, bool, error) {
	if concept == siteConcept {
		e.siteReads.Add(1)
	}
	return e.liveEngine.e.RecordedAccountOfRow(ctx, concept, rowID)
}

// TestACallSetsUpMediaWhenTheSitesOwnerIsNotInTheAccount: the media routes hold only the
// room the token names. Its own account marks the journal's writes; the first save of the
// journal of a room that records no account (one filed before account recording began)
// asks the engine for the site's account once, and the next save asks nothing.
func TestACallSetsUpMediaWhenTheSitesOwnerIsNotInTheAccount(t *testing.T) {
	cw := newCallWorld(t, "boundary-media", 50)
	if cw == nil {
		return
	}
	b := newBoundaryCast(cw)
	ctx := context.Background()
	started := func(t *testing.T, account string) roomRow {
		t.Helper()
		key, err := b.mintFor(cw, account)
		require.NoError(t, err)
		sess, err := cw.svc.Unlock(ctx, b.ref(cw, account), key)
		require.NoError(t, err)
		res, err := cw.svc.Start(ctx, sess, callrules.StartBody{Name: "Host", Confirm: confirmed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Join.Outcome)
		room, err := cw.calls.store.roomByID(ctx, b.dev, account, res.Call.ID)
		require.NoError(t, err)
		require.NotNil(t, room)
		return *room
	}
	journal := func(r roomRow) *mediaSignalJournal {
		return &mediaSignalJournal{ID: r.ID, RoomID: r.ID, SiteID: r.SiteID}
	}
	reads := &atomic.Int32{}
	withReader := NewStore(accountReadingEngine{liveEngine{cw.eng}, reads}, cw.eng.ResolveSystemSecret)

	t.Run("a room filed before account recording began", func(t *testing.T) {
		room := started(t, "")
		require.Empty(t, room.AccountID, "the room was filed with recording off and records no account")
		j := journal(room)
		require.NoError(t, withReader.saveMediaSignals(ctx, room, j, cw.clock.Now()))
		require.EqualValues(t, 1, reads.Load(), "the first save of a room's journal reads its site's account once")
		require.False(t, j.Version.IsZero())
		require.NoError(t, withReader.saveMediaSignals(ctx, room, j, cw.clock.Now()))
		require.EqualValues(t, 1, reads.Load(), "a later save read the site's account again")
		stored := cw.row(mediaSignalConcept, room.ID)
		require.NotNil(t, stored)
		require.Equal(t, b.dev, bare(stored["ownerUserId"]))
	})

	t.Run("a room that records its account", func(t *testing.T) {
		recordAccounts(t, cw.eng)
		room := started(t, b.acme)
		require.Equal(t, b.acme, room.AccountID, "a room opened with recording on records its site's account")
		before := reads.Load()
		j := journal(room)
		require.NoError(t, withReader.saveMediaSignals(ctx, room, j, cw.clock.Now()))
		require.NoError(t, withReader.saveMediaSignals(ctx, room, j, cw.clock.Now()))
		require.Equal(t, before, reads.Load(), "the room's own account marks its journal; the site's account was read")
		b.recordedUnder(t, "media journal", cw.row(mediaSignalConcept, room.ID))

		// A room that records no account, as one filed before recording began reads, while
		// its journal is filed in the site's account: the first save is marked by the
		// engine's read of the site's account, and the journal is filed.
		legacy := started(t, b.acme)
		legacy.AccountID = ""
		require.NoError(t, withReader.saveMediaSignals(ctx, legacy, journal(legacy), cw.clock.Now()))
		require.Equal(t, before+1, reads.Load(), "the first save of a room that records no account did not read its site's account")
		b.recordedUnder(t, "media journal", cw.row(mediaSignalConcept, legacy.ID))

		// The mark removed by hand: the room's account blanked, and a store with no reader.
		blank := room
		blank.AccountID = ""
		other := started(t, b.acme)
		other.AccountID = ""
		err := cw.calls.store.saveMediaSignals(ctx, other, journal(other), cw.clock.Now())
		require.ErrorIs(t, err, memql.ErrClientAccountNotJoined, "an unmarked journal was filed in a client account its owner is not in")
		unmarked, err := cw.calls.store.mediaSignals(ctx, blank)
		require.NoError(t, err)
		require.True(t, unmarked.Version.IsZero(), "an unmarked read found a journal recorded in a client account its owner is not in")
	})
}

// TestATranscriptIsKeptOnASiteWhoseOwnerIsNotInTheAccount: a transcribed call on a deployable
// whose owner its account does not count. A transcript is a record of its site, as every
// calls row is, so the opening files the transcript state in the site's account, naming the
// owner, under the same marked borrow the room is created under; and the per-minute pass,
// which starts from no request, finds the state with the account it records and reads it
// under that mark. With the account taken off the listing, which is the mark removed by hand,
// the pass reads nothing of it. The purge's mark, handed only the site, the room and a state
// version, marks a removal under the account the state records.
//
// The cast is the commerce world's, with its site's owner made primary staff the site's
// account never placed: a developer by stored role, without the membership of the account's
// own group the world gives the owner. Account recording is switched on just before the call
// starts, so every row the call files is recorded in the site's account.
func TestATranscriptIsKeptOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T) {
	cw, k, _ := commerceFixture(t, "boundary-transcript")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	ctx := context.Background()
	_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "processingEnabled": 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?)", bun.In([]string{processingConcept, processingReceiptConcept, processingRateConcept, transcriptStateConcept, transcriptSegmentConcept, transcriptDeliveryConcept})).Where("payload->>'siteId' = ?", siteConcept+":"+cw.site).Exec(context.Background())
	})
	quoted := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 6, DurationMinutes: 30, Insights: true, Transcription: true})
	require.True(t, quoted.Quote.Transcription, "the quote is not for a transcribed call")

	// The site's owner becomes primary staff outside the site's account.
	cw.principal(cw.owner, auth.RoleDeveloper)
	_, err = cw.db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = ?`, "v1:identity:groupMembership:acct-"+cw.account+"-"+cw.owner)
	require.NoError(t, err)
	for _, concept := range []string{"v1:identity:user", "v1:identity:groupMembership"} {
		cw.eng.InvalidateCacheForConcept(concept)
	}
	recordAccounts(t, cw.eng)

	host := *k.result.Session
	host.Site.AccountID = cw.account
	start, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: agreed, QuoteID: quoted.Quote.QuoteID, IdempotencyKey: "boundary-transcript-0001"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, start.Join.Outcome, "the host was not admitted: %+v", start.Join)
	room := cw.row(roomConcept, start.Call.ID)
	require.Equal(t, cw.account, bare(room["accountId"]), "the room is not recorded in the site's account")
	state := cw.row(transcriptStateConcept, start.Call.ID)
	require.NotNil(t, state, "the opening filed no transcript state")
	require.Equal(t, cw.account, bare(state["accountId"]), "the transcript state is not recorded in the site's account")
	require.Equal(t, cw.owner, bare(state["ownerUserId"]), "the transcript state does not name the site's owner")

	var listed *transcriptState
	for cursor := ""; listed == nil; {
		states, _, next, err := cw.svc.store.transcriptsDue(ctx, cursor)
		require.NoError(t, err)
		for _, s := range states {
			if s.RoomID == start.Call.ID {
				listed = s
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	require.NotNil(t, listed, "the pass does not list the call's transcript")
	require.Equal(t, cw.account, listed.AccountID, "the pass's listing does not carry the account the state records")
	plan, err := cw.svc.closeAndPlan(ctx, listed)
	require.NoError(t, err)
	require.NotNil(t, plan, "the pass could not read the transcript under the account its state records")
	require.Equal(t, cw.account, plan.state.AccountID)

	unmarked := *listed
	unmarked.AccountID = ""
	plan, err = cw.svc.closeAndPlan(ctx, &unmarked)
	require.NoError(t, err)
	require.Nil(t, plan, "an unmarked borrow read a transcript recorded in a client account its owner is not in")

	// The purge's mark, which is handed only the site, the room and a state version, finds the
	// state as the cluster and marks the removals it holds under the account the state records.
	// The removal is recorded straight on the state under the marked borrow, as the History
	// action records one; the purge itself is retention's, and has nothing to delete here.
	now := cw.clock.Now()
	st, err := cw.svc.store.transcriptState(memql.ContextWithFreshRead(ctx), cw.owner, cw.account, start.Call.ID)
	require.NoError(t, err)
	require.NotNil(t, st)
	st.Removals = append(st.Removals, transcriptRemoval{KeyID: "boundary-remover", At: now})
	st.recomputeDue(nil)
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, cw.account, st, now))
	marked, err := cw.svc.markTranscriptPurged(ctx, cw.site, start.Call.ID, st.Version)
	require.NoError(t, err)
	require.Equal(t, 1, marked, "the purge's mark could not read and write the transcript under the account its state records")
	after, err := cw.svc.store.transcriptState(memql.ContextWithFreshRead(ctx), cw.owner, cw.account, start.Call.ID)
	require.NoError(t, err)
	require.Len(t, after.Removals, 1)
	require.True(t, after.Removals[0].Purged, "the removal is not marked purged")
}
