package calls

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/core/id"
)

// transcript_history_db_test.go -- Task E6 of the call transcripts build (design record
// 2026-11-29-transcripts.md, sections 4, 7, 8 and 10, decisions 3 and 6): after the call a
// reader reads the whole transcript, paged, through the history route; a reader asks for it
// by email until it closes; a participant who left removes their words until it closes, and
// is not transcribed again in that call; a participant the host removed stops being a reader
// and loses their pending email; History says where each transcribed call's transcript
// stands; and an agent reads a transcript only with the separately approved transcripts scope,
// for a call one of its grant's seats was admitted to. Every write runs under the history
// entry's and the room's gates with fresh reads, so a second Service holding none of the
// first one's state (processingReplica) decides the same.
//
// The close is the per-minute pass's (transcript_delivery.go, held by
// transcript_delivery_db_test.go); these tests close a transcript the way it does, by writing
// the state closed with the room's last receive sequence (closeTranscript), so each can close at
// the moment its case needs.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure.

// historyEntryFor is the history entry a Callkey holds for a call, derived as History derives
// it (historySource): the id a seat's session names as transcript.historyId.
func historyEntryFor(t *testing.T, cw *callWorld, key, room string) string {
	t.Helper()
	r := mustProcessingRoom(t, cw, room)
	kind, source := historySource(*r)
	return historyID(cw.pepper(), cw.site, key, kind, source)
}

// transcriptAct is one history transcript action by a session on the given replica, and the
// transcript it answers: every transcript action answers one, never an empty body.
func transcriptAct(t *testing.T, svc *Service, sess callrules.Session, req callrules.HistoryActionRequest) (*callrules.HistoryTranscript, error) {
	t.Helper()
	out, err := svc.HistoryAction(context.Background(), sess, req)
	if err != nil {
		return nil, err
	}
	require.NotNil(t, out.Transcript, "a transcript action answers the transcript")
	require.Nil(t, out.Call, "a transcript action answers no history row")
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Contains(t, wire, "transcript", "the wire answer is an object carrying transcript")
	return out.Transcript, nil
}

// closeTranscript closes a call's transcript as the per-minute pass does (closeTranscript in
// transcript_delivery.go): closed now, deleted 30 days after the call ended, with the room's
// last receive sequence.
func closeTranscript(t *testing.T, cw *callWorld, room string, last int64) {
	t.Helper()
	r := mustProcessingRoom(t, cw, room)
	require.False(t, r.open(), "a transcript closes after its call ended")
	st := mustTranscriptState(t, cw, room)
	require.NotNil(t, st)
	now := cw.clock.Now()
	st.Status, st.EndedAt, st.ClosedAt, st.DeleteAt, st.LastSequence = "closed", r.EndedAt, now, r.EndedAt.Add(callrules.TranscriptRetention), last
	st.recomputeDue(nil)
	require.NoError(t, cw.svc.store.saveTranscriptState(context.Background(), cw.owner, "", st, now))
}

// writeSegments saves segments straight through the store, as a publish saves them, for a
// transcript longer than a test publishes: sequences from..to, each a line of one speaker,
// except the sequences in holes, which stay unsaved (a publication that failed before its
// receipt).
func writeSegments(t *testing.T, cw *callWorld, room, key, name string, from, to int64, holes ...int64) {
	t.Helper()
	at := cw.clock.Now()
	for n := from; n <= to; n++ {
		hole := false
		for _, h := range holes {
			hole = hole || h == n
		}
		if hole {
			continue
		}
		g := transcriptSegment{ID: callrules.TranscriptSegmentID(room, n), SiteID: cw.site, RoomID: room, TrackID: "TR_written", SegmentID: fmt.Sprintf("written-%d", n), SpeakerSeatID: "seat-written", SpeakerKeyID: key, SpeakerName: name, SpeakerKind: string(callrules.KindPerson), Language: "en", Text: fmt.Sprintf("Line %d", n), Sequence: n, Epoch: 1, StartSample: n * 16000, EndSample: (n + 1) * 16000, ReceivedAt: at}
		require.NoError(t, cw.svc.store.saveTranscriptSegment(context.Background(), cw.owner, "", g))
	}
}

// deliveryOf is a Callkey's email delivery for a call, read fresh; nil when none was asked.
func deliveryOf(t *testing.T, cw *callWorld, room, key string) *transcriptDelivery {
	t.Helper()
	d, err := cw.svc.store.transcriptDelivery(context.Background(), cw.owner, "", callrules.TranscriptDeliveryID(room, key))
	require.NoError(t, err)
	return d
}

// failingEngine refuses every statement that names one of its constructs, as a database
// refusing that write would, and passes everything else through.
type failingEngine struct {
	Engine
	names    []string
	failures int
}

func (e *failingEngine) Execute(ctx context.Context, query string) (any, error) {
	for _, name := range e.names {
		if strings.Contains(query, name+"(") {
			e.failures++
			return nil, errors.New("test: the statement was refused")
		}
	}
	return e.Engine.Execute(ctx, query)
}

// failingService is the test's Service over a store whose engine refuses the named
// constructs (failingEngine): the same media, gates and clock, nothing else changed.
func failingService(cw *callWorld, names ...string) (*Service, *failingEngine) {
	store := *cw.svc.store
	broken := &failingEngine{Engine: store.engine, names: names}
	store.engine = broken
	service := *cw.svc
	service.store = &store
	return &service, broken
}

// removedIdentity reports whether the media server was asked to disconnect the identity.
func removedIdentity(cw *callWorld, identity string) bool {
	for _, removal := range cw.media.removals() {
		if removal.Identity == identity {
			return true
		}
	}
	return false
}

// sequencesOf is the receive sequences of a page's lines, in order.
func sequencesOf(lines []callrules.TranscriptLine) []int64 {
	out := []int64{}
	for _, line := range lines {
		out = append(out, line.Sequence)
	}
	return out
}

// archiveEntry archives a session's own finished history entry, as History does.
func archiveEntry(t *testing.T, cw *callWorld, sess callrules.Session, id string) {
	t.Helper()
	ctx := context.Background()
	preview, err := cw.svc.HistoryAction(ctx, sess, callrules.HistoryActionRequest{Action: "archive_preview", ID: id})
	require.NoError(t, err)
	_, err = cw.svc.HistoryAction(ctx, sess, callrules.HistoryActionRequest{Action: "archive", ID: id, ConfirmationToken: preview.ConfirmationToken, Acknowledged: true})
	require.NoError(t, err)
}

// TestReadersReadAfterClose: design section 7. Once the transcript closes, a reader reads every
// line, in receive order and pages of at most TranscriptReadPage, with the call's gaps and the
// number of participants who removed their words (never their lines); a missing sequence is
// skipped. Before the close a read says when it will be available and carries no line; once
// the transcript was deleted it says unavailable. Refused: a Callkey whose seat only waited in
// the lobby, one the host removed, another Callkey, and an archived entry.
func TestReadersReadAfterClose(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room, link := start.Call.ID, start.Call.GuestToken
	replica := processingReplica(t, cw)
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	quiet, quietID := captureGuest(t, cw.svc, cw, start, "Quiet guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")), person(quietID, microphone("TR_quiet_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	spokeAt := cw.clock.Now()
	said := []processingEvent{
		spoken(b, leasedTrack(t, b, "TR_host_mic"), 0, 16000),
		spoken(b, leasedTrack(t, b, "TR_guest_mic"), 0, 16000),
		spoken(b, leasedTrack(t, b, "TR_quiet_mic"), 0, 16000),
		spoken(b, leasedTrack(t, b, "TR_host_mic"), 16000, 32000),
	}
	for _, ev := range said {
		out, err := publishUnder(cw.svc, cw, b, ev)
		requirePublished(t, out, err, "a transcribed call's speech is published and saved")
	}
	require.EqualValues(t, 4, rateOf(t, cw, room).TranscriptSequence)

	// The quiet guest leaves and removes their words; their line is withdrawn from every copy.
	require.NoError(t, cw.svc.Leave(ctx, quiet))
	quietEntry := historyEntryFor(t, cw, quiet.KeyID, room)
	_, err := transcriptAct(t, replica, quiet, callrules.HistoryActionRequest{Action: "transcript_remove", ID: quietEntry, Acknowledged: true})
	require.NoError(t, err)

	// A guest the host removes, and a guest who only waits in the lobby.
	removed, _ := captureGuest(t, cw.svc, cw, start, "Removed guest")
	require.NoError(t, cw.act(host, callrules.HostRemove, removed.SeatID))
	require.NoError(t, cw.act(host, callrules.HostLock, ""))
	res, waiter, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: link, Name: "Waiter", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeWait, res.Outcome)

	// A long transcript: sequences 5..205 by the host, 100 never saved. Then the host stops
	// transcription (a gap the transcript states) and ends the call.
	writeSegments(t, cw, room, host.KeyID, "Host", 5, 205, 100)
	cw.clock.Advance(time.Second)
	require.NoError(t, cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostStopTranscription}))
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	ended := mustProcessingRoom(t, cw, room)

	guestEntry := historyEntryFor(t, cw, guest.KeyID, room)
	read := callrules.HistoryActionRequest{Action: "transcript_read", ID: guestEntry}
	pending, err := transcriptAct(t, cw.svc, guest, read)
	require.NoError(t, err)
	require.Equal(t, "pending", pending.Status, "before the close a read says it is coming")
	requireStamp(t, ended.EndedAt.Add(callrules.TranscriptCloseDelay), pending.AvailableAt, "available ten minutes after the call")
	require.Empty(t, pending.Lines)
	require.Empty(t, pending.Cursor)
	require.Empty(t, pending.Gaps)
	require.Equal(t, 1, pending.RemovedParticipants)
	require.False(t, pending.WordsRemoved)

	closeTranscript(t, cw, room, 205)
	for name, svc := range map[string]*Service{"replica A": cw.svc, "replica B": replica} {
		first, err := transcriptAct(t, svc, guest, read)
		require.NoError(t, err, name)
		require.Equal(t, "available", first.Status, name)
		require.Empty(t, first.AvailableAt, name)
		requireStamp(t, ended.EndedAt.Add(callrules.TranscriptRetention), first.DeleteAt, name+": deleted 30 days after the call")
		requireStamp(t, ended.OpenedAt, first.StartedAt, name)
		requireStamp(t, ended.EndedAt, first.EndedAt, name)
		require.NotEmpty(t, first.Title, name)
		require.Equal(t, 1, first.RemovedParticipants, "%s: the count, never who", name)
		require.False(t, first.WordsRemoved, name)
		require.Nil(t, first.Email, name)
		require.Len(t, first.Gaps, 1, name)
		require.Equal(t, "stopped", first.Gaps[0].Kind, "%s: the host's stop is stated", name)
		want := []int64{1, 2, 4}
		for n := int64(5); n <= 200; n++ {
			if n != 100 {
				want = append(want, n)
			}
		}
		require.Equal(t, want, sequencesOf(first.Lines), "%s: a page covers %d sequences; the removed line and the hole are skipped", name, callrules.TranscriptReadPage)
		require.Equal(t, callrules.TranscriptLine{Sequence: 1, At: first.Lines[0].At, Speaker: "Host", Text: said[0].Text}, first.Lines[0])
		requireStamp(t, spokeAt, first.Lines[0].At, name+": a line is stamped with when the engine received it")
		require.Equal(t, "Guest", first.Lines[1].Speaker)
		require.Equal(t, said[1].Text, first.Lines[1].Text)
		require.Equal(t, "201", first.Cursor, name)

		next := read
		next.Cursor = first.Cursor
		second, err := transcriptAct(t, svc, guest, next)
		require.NoError(t, err, name)
		require.Equal(t, []int64{201, 202, 203, 204, 205}, sequencesOf(second.Lines), name)
		require.Empty(t, second.Cursor, "%s: the last page names no next page", name)
	}
	for _, cursor := range []string{"0", "206", "abc", "01", "-1"} {
		bad := read
		bad.Cursor = cursor
		_, err := cw.svc.HistoryAction(ctx, guest, bad)
		require.ErrorIs(t, err, callrules.ErrInvalid, "cursor %q", cursor)
	}
	status, err := transcriptAct(t, cw.svc, guest, callrules.HistoryActionRequest{Action: "transcript_status", ID: guestEntry})
	require.NoError(t, err)
	require.Equal(t, "available", status.Status)
	require.Empty(t, status.Lines, "status carries no lines")

	// The participant who removed their words still reads everyone else's.
	theirs, err := transcriptAct(t, cw.svc, quiet, callrules.HistoryActionRequest{Action: "transcript_read", ID: quietEntry})
	require.NoError(t, err)
	require.True(t, theirs.WordsRemoved)
	require.NotContains(t, sequencesOf(theirs.Lines), int64(3))

	// Refused: the lobby-only Callkey (no history entry names the call; given one, it is still
	// no reader), the Callkey the host removed, another Callkey and an archived entry.
	waiterEntry := historyEntryFor(t, cw, waiter.KeyID, room)
	_, err = cw.svc.HistoryAction(ctx, waiter, callrules.HistoryActionRequest{Action: "transcript_read", ID: waiterEntry})
	require.ErrorIs(t, err, callrules.ErrNotFound, "a seat that only waited holds no history entry")
	projected, err := cw.svc.roomHistory(ctx, cw.ref, waiter.KeyID, *ended, cw.pepper())
	require.NoError(t, err)
	_, err = cw.svc.upsertHistory(ctx, projected)
	require.NoError(t, err)
	_, err = cw.svc.HistoryAction(ctx, waiter, callrules.HistoryActionRequest{Action: "transcript_read", ID: waiterEntry})
	requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
	_, err = cw.svc.HistoryAction(ctx, removed, callrules.HistoryActionRequest{Action: "transcript_read", ID: historyEntryFor(t, cw, removed.KeyID, room)})
	requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
	_, err = cw.svc.HistoryAction(ctx, cw.host(), read)
	require.ErrorIs(t, err, callrules.ErrNotFound, "another Callkey cannot name this one's entry")
	archiveEntry(t, cw, guest, guestEntry)
	_, err = cw.svc.HistoryAction(ctx, guest, read)
	requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
	_, err = cw.svc.HistoryAction(ctx, guest, callrules.HistoryActionRequest{Action: "restore", ID: guestEntry})
	require.NoError(t, err)
	_, err = transcriptAct(t, cw.svc, guest, read)
	require.NoError(t, err, "a restored entry reads again")

	// Deleted: the purge (Task E7) removes the state; the transcript is then unavailable.
	_, err = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ? AND id = ?", transcriptStateConcept, transcriptStateConcept+":"+room).Exec(ctx)
	require.NoError(t, err)
	gone, err := transcriptAct(t, cw.svc, guest, read)
	require.NoError(t, err)
	require.Equal(t, "unavailable", gone.Status)
	require.Empty(t, gone.Lines)
}

// TestTranscriptEmailRequest: design section 8. A reader asks for the transcript by email until
// it closes: the address is sealed on the reader's delivery row and the reader's Callkey joins
// the state's EmailKeys; a second request replaces the address; the status shows the address
// and its delivery's status to that Callkey alone; after the close the request is refused.
func TestTranscriptEmailRequest(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-email")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-email-0001")
	room := started.Call.ID
	res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	replica := processingReplica(t, cw)
	guestEntry, hostEntry := historyEntryFor(t, cw, guest.KeyID, room), historyEntryFor(t, cw, host.KeyID, room)
	ask := func(svc *Service, sess callrules.Session, entry, address string) (*callrules.HistoryTranscript, error) {
		return transcriptAct(t, svc, sess, callrules.HistoryActionRequest{Action: "transcript_email", ID: entry, Email: address})
	}

	before := cw.versions(transcriptStateConcept, room)
	for _, address := range []string{"", "not an address", "two@example.test\nbcc@example.test", "a..b@example.test"} {
		_, err := cw.svc.HistoryAction(ctx, guest, callrules.HistoryActionRequest{Action: "transcript_email", ID: guestEntry, Email: address})
		require.ErrorIs(t, err, callrules.ErrInvalid, "address %q", address)
	}
	require.Equal(t, before, cw.versions(transcriptStateConcept, room), "a refused request writes nothing")

	// During the call, on the other replica: the address is sealed and the Callkey recorded.
	asked, err := ask(replica, guest, guestEntry, "  Guest.Transcript-Email@Example.TEST ")
	require.NoError(t, err)
	require.Equal(t, &callrules.HistoryTranscriptEmail{Address: "guest.transcript-email@example.test", Status: "pending"}, asked.Email)
	require.Equal(t, "pending", asked.Status)
	st := mustTranscriptState(t, cw, room)
	require.Equal(t, []string{guest.KeyID}, st.EmailKeys)
	require.True(t, st.Due)
	d := deliveryOf(t, cw, room, guest.KeyID)
	require.NotNil(t, d)
	require.Equal(t, "pending", d.Status)
	require.Equal(t, room, d.RoomID)
	require.Equal(t, guest.KeyID, d.KeyID)
	require.True(t, d.RequestedAt.Equal(cw.clock.Now()))
	plain, err := secret.Decrypt(d.SealedEmail)
	require.NoError(t, err)
	require.Equal(t, "guest.transcript-email@example.test", plain)
	for _, table := range []string{`"MemoryNodes"`, `"SecretMemoryNodes"`} {
		var n int
		require.NoError(t, cw.db.NewRaw(`SELECT count(*) FROM `+table+` WHERE payload::text ILIKE ?`, "%guest.transcript-email@example.test%").Scan(ctx, &n))
		require.Zero(t, n, "the address is stored sealed only (%s)", table)
	}

	// A second request replaces the address; the delivery keeps its id, the state its list.
	cw.clock.Advance(time.Minute)
	replaced, err := ask(cw.svc, guest, guestEntry, "second@example.test")
	require.NoError(t, err)
	require.Equal(t, &callrules.HistoryTranscriptEmail{Address: "second@example.test", Status: "pending"}, replaced.Email)
	d = deliveryOf(t, cw, room, guest.KeyID)
	plain, err = secret.Decrypt(d.SealedEmail)
	require.NoError(t, err)
	require.Equal(t, "second@example.test", plain)
	require.True(t, d.RequestedAt.Equal(cw.clock.Now()))
	require.Len(t, cw.rowsOf(transcriptDeliveryConcept), 1)
	require.Equal(t, []string{guest.KeyID}, mustTranscriptState(t, cw, room).EmailKeys)
	version := mustTranscriptState(t, cw, room).Version
	_, err = ask(replica, guest, guestEntry, "Second@example.test")
	require.NoError(t, err)
	require.True(t, mustTranscriptState(t, cw, room).Version.Equal(version), "the same request again writes nothing")

	// The status shows the address to that Callkey alone.
	mine, err := transcriptAct(t, replica, guest, callrules.HistoryActionRequest{Action: "transcript_status", ID: guestEntry})
	require.NoError(t, err)
	require.Equal(t, &callrules.HistoryTranscriptEmail{Address: "second@example.test", Status: "pending"}, mine.Email)
	theirs, err := transcriptAct(t, cw.svc, host, callrules.HistoryActionRequest{Action: "transcript_status", ID: hostEntry})
	require.NoError(t, err)
	require.Nil(t, theirs.Email, "another reader sees no address of this one")
	_, err = ask(cw.svc, host, hostEntry, "host@example.test")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{guest.KeyID, host.KeyID}, mustTranscriptState(t, cw, room).EmailKeys)

	// After the close the request is refused, and nothing is written.
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	closeTranscript(t, cw, room, 0)
	version = mustTranscriptState(t, cw, room).Version
	_, err = cw.svc.HistoryAction(ctx, guest, callrules.HistoryActionRequest{Action: "transcript_email", ID: guestEntry, Email: "late@example.test"})
	requireReason(t, err, callrules.ErrConflict, "transcript_closed")
	require.True(t, mustTranscriptState(t, cw, room).Version.Equal(version))
	plain, err = secret.Decrypt(deliveryOf(t, cw, room, guest.KeyID).SealedEmail)
	require.NoError(t, err)
	require.Equal(t, "second@example.test", plain, "a refused request replaces nothing")
}

// TestRemoveMyWords: design section 4. A participant removes everything their Callkey's seats
// said only after leaving (refused while any of them is in the call) and only acknowledged:
// every reader's copy loses their lines at once, the count of participants who removed their
// words says one, the removal records the receive sequence it covers, and a segment of theirs
// still in flight is refused and not saved. Coming back is allowed, with the agreement, but they
// are not transcribed again in that call. After the close the action is gone.
func TestRemoveMyWords(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room, link := start.Call.ID, start.Call.GuestToken
	replica := processingReplica(t, cw)
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	hostMic, guestMic := leasedTrack(t, b, "TR_host_mic"), leasedTrack(t, b, "TR_guest_mic")
	for _, ev := range []processingEvent{spoken(b, hostMic, 0, 16000), spoken(b, guestMic, 0, 16000), spoken(b, guestMic, 16000, 32000)} {
		out, err := publishUnder(cw.svc, cw, b, ev)
		requirePublished(t, out, err, "the call's speech is saved")
	}
	entry := historyEntryFor(t, cw, guest.KeyID, room)
	remove := callrules.HistoryActionRequest{Action: "transcript_remove", ID: entry, Acknowledged: true}

	_, err := cw.svc.HistoryAction(ctx, guest, remove)
	requireReason(t, err, callrules.ErrConflict, "transcript_remove_in_call")
	unacknowledged := remove
	unacknowledged.Acknowledged = false
	_, err = cw.svc.HistoryAction(ctx, guest, unacknowledged)
	require.ErrorIs(t, err, callrules.ErrInvalid, "removal cannot be undone, so it must be acknowledged")
	require.Empty(t, mustTranscriptState(t, cw, room).Removals)

	// After leaving, on the other replica.
	require.NoError(t, cw.svc.Leave(ctx, guest))
	through := rateOf(t, cw, room).TranscriptSequence
	require.EqualValues(t, 3, through)
	removedAt := cw.clock.Now()
	out, err := transcriptAct(t, replica, guest, remove)
	require.NoError(t, err)
	require.True(t, out.WordsRemoved)
	require.Equal(t, 1, out.RemovedParticipants)
	require.Equal(t, "pending", out.Status)
	st := mustTranscriptState(t, cw, room)
	require.Equal(t, []transcriptRemoval{{KeyID: guest.KeyID, At: removedAt, Through: through}}, st.Removals)
	require.True(t, st.Due, "a removal not yet purged keeps the transcript due")
	version := st.Version
	_, err = transcriptAct(t, cw.svc, guest, remove)
	require.NoError(t, err, "a repeated removal is no failure")
	require.True(t, mustTranscriptState(t, cw, room).Version.Equal(version), "and writes nothing")

	// A segment of theirs still in flight (within the departure grace) is a withdrawal now.
	_, err = publishUnder(cw.svc, cw, b, spoken(b, guestMic, 32000, 48000))
	require.ErrorContains(t, err, "processing_tracks_changed", "removed words are never saved again")
	require.EqualValues(t, through, rateOf(t, cw, room).TranscriptSequence)

	// Coming back asks for the agreement, admits, and transcribes them no more.
	res, _, err := cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Token: link, Name: "Guest", Confirm: confirmed})
	requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
	res, back, err := cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Token: link, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.Equal(t, transcriptNoticeVersion, seatNotice(cw, back.SeatID))
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(res.Identity, microphone("TR_guest_mic_back")))
	renewed := captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, []string{"TR_host_mic"}, leasedIDs(renewed), "a Callkey that removed its words is not transcribed again in the call")
	_, err = cw.svc.HistoryAction(ctx, back, remove)
	requireReason(t, err, callrules.ErrConflict, "transcript_remove_in_call")
	require.NoError(t, cw.svc.Leave(ctx, back))

	// Every reader's copy has lost the lines at once; the rows wait for the purge (Task E7).
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	closeTranscript(t, cw, room, rateOf(t, cw, room).TranscriptSequence)
	page, err := transcriptAct(t, cw.svc, host, callrules.HistoryActionRequest{Action: "transcript_read", ID: historyEntryFor(t, cw, host.KeyID, room)})
	require.NoError(t, err)
	require.Equal(t, []int64{1}, sequencesOf(page.Lines))
	require.Equal(t, 1, page.RemovedParticipants)
	require.False(t, page.WordsRemoved)
	require.NotNil(t, segmentAt(t, cw, room, 2), "the rows themselves are the purge's to delete")

	_, err = cw.svc.HistoryAction(ctx, guest, remove)
	requireReason(t, err, callrules.ErrConflict, "transcript_closed")
}

// TestHostRemovalEndsReading: design section 7. A participant the host removes is taken off
// the transcript's readers and their pending email is cancelled, its address cleared; a segment
// of theirs still in flight is refused, and they can neither read nor ask for email. Readers
// are Callkeys: a Callkey with another seat still in the call (a person whose agent the host
// removed) stays a reader until its last seat is removed.
func TestHostRemovalEndsReading(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	room := start.Call.ID
	replica := processingReplica(t, cw)
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	entry := historyEntryFor(t, cw, guest.KeyID, room)
	_, err := transcriptAct(t, cw.svc, guest, callrules.HistoryActionRequest{Action: "transcript_email", ID: entry, Email: "guest@example.test"})
	require.NoError(t, err)

	removedAt := cw.clock.Now()
	require.NoError(t, replica.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: guest.SeatID}))
	st := mustTranscriptState(t, cw, room)
	require.Equal(t, []string{guest.KeyID}, st.RemovedReaders)
	require.Contains(t, st.Readers, guest.KeyID, "the record of who was a reader stays")
	d := deliveryOf(t, cw, room, guest.KeyID)
	require.Equal(t, "cancelled", d.Status)
	require.Empty(t, d.SealedEmail, "a cancelled request keeps no address")
	require.True(t, d.FinishedAt.Equal(removedAt))
	require.True(t, d.NextAttemptAt.IsZero())

	for _, req := range []callrules.HistoryActionRequest{{Action: "transcript_status", ID: entry}, {Action: "transcript_read", ID: entry}, {Action: "transcript_email", ID: entry, Email: "again@example.test"}} {
		_, err := cw.svc.HistoryAction(ctx, guest, req)
		requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
	}
	_, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_guest_mic"), 0, 16000))
	require.ErrorContains(t, err, "processing_tracks_changed", "a removed participant's speech is not saved")
	require.Nil(t, segmentAt(t, cw, room, 1))

	// A second removal of the removed seat writes nothing: its transcript record was written
	// before the seat was.
	version := mustTranscriptState(t, cw, room).Version
	require.NoError(t, cw.act(host, callrules.HostRemove, guest.SeatID))
	require.True(t, mustTranscriptState(t, cw, room).Version.Equal(version), "a removal already recorded writes nothing")

	// A person in the call whose own agent the host removes keeps reading the call; removing
	// the person, the Callkey's last seat, takes it off.
	owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, owner)
	token, _ := guestAgentGrant(t, cw, owner, transcriptNoticeVersion)
	raw, err := cw.svc.Agent(ctx, cw.ref, token, approvedGuestAgent(t, cw, host, token, start, "host-removal-agent-01"))
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, raw.(callrules.JoinResult).Outcome)
	res, person, err := cw.svc.Join(ctx, cw.ref, owner.result.Session, callrules.JoinBody{Token: start.Call.GuestToken, Name: "Owner", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	agentSeat := ""
	for id, seat := range cw.seatsIn(room) {
		if rowString(seat, "kind") == string(callrules.KindAgent) {
			agentSeat = id
		}
	}
	require.NotEmpty(t, agentSeat)
	ownerKey := owner.result.Session.KeyID
	require.Contains(t, mustTranscriptState(t, cw, room).Readers, ownerKey)
	require.NoError(t, replica.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: agentSeat}))
	require.NotContains(t, mustTranscriptState(t, cw, room).RemovedReaders, ownerKey, "the agent's person is still in the call")
	ownerEntry := historyEntryFor(t, cw, ownerKey, room)
	_, err = transcriptAct(t, cw.svc, person, callrules.HistoryActionRequest{Action: "transcript_status", ID: ownerEntry})
	require.NoError(t, err, "and still reads")
	require.NoError(t, cw.act(host, callrules.HostRemove, person.SeatID))
	require.Contains(t, mustTranscriptState(t, cw, room).RemovedReaders, ownerKey, "its last seat is removed")
	_, err = cw.svc.HistoryAction(ctx, person, callrules.HistoryActionRequest{Action: "transcript_status", ID: ownerEntry})
	requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
}

// TestHistoryPageStopsAtItsByteCapAndResumes: the final engine review's E6 M11 row. A
// transcript_read page also stops before it holds transcriptReadPageBytes of encoded lines;
// its cursor then names the first line it left out, and the next page starts there, so the
// pages together carry every saved line once, in order, with nothing dropped at the cut.
func TestHistoryPageStopsAtItsByteCapAndResumes(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-page-bytes")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-page-bytes-0001")
	room := started.Call.ID
	const saved = 100
	long := strings.Repeat("a long spoken line ", 220)[:3996]
	for n := int64(1); n <= saved; n++ {
		g := transcriptSegment{ID: callrules.TranscriptSegmentID(room, n), SiteID: cw.site, RoomID: room, TrackID: "TR_written", SegmentID: fmt.Sprintf("written-%d", n), SpeakerSeatID: "seat-written", SpeakerKeyID: host.KeyID, SpeakerName: "Host", SpeakerKind: string(callrules.KindPerson), Language: "en", Text: fmt.Sprintf("%03d %s", n, long), Sequence: n, Epoch: 1, StartSample: n * 16000, EndSample: (n + 1) * 16000, ReceivedAt: cw.clock.Now()}
		require.NoError(t, cw.svc.store.saveTranscriptSegment(ctx, cw.owner, "", g))
	}
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	closeTranscript(t, cw, room, saved)

	read := callrules.HistoryActionRequest{Action: "transcript_read", ID: historyEntryFor(t, cw, host.KeyID, room)}
	first, err := transcriptAct(t, cw.svc, host, read)
	require.NoError(t, err)
	require.NotEmpty(t, first.Lines)
	require.Less(t, len(first.Lines), saved, "the byte cap, not the window, ends the first page")
	size := 0
	for _, line := range first.Lines {
		encoded, err := json.Marshal(line)
		require.NoError(t, err)
		size += len(encoded)
	}
	require.LessOrEqual(t, size, transcriptReadPageBytes, "a page stays within its byte cap")
	cut := first.Lines[len(first.Lines)-1].Sequence
	require.Equal(t, fmt.Sprint(cut+1), first.Cursor, "the cursor names the first line the page left out")

	next := read
	next.Cursor = first.Cursor
	second, err := transcriptAct(t, cw.svc, host, next)
	require.NoError(t, err)
	require.Equal(t, cut+1, second.Lines[0].Sequence, "the next page starts at the line left out")
	require.Empty(t, second.Cursor, "the last page names no next page")
	all := append(sequencesOf(first.Lines), sequencesOf(second.Lines)...)
	want := make([]int64, 0, saved)
	for n := int64(1); n <= saved; n++ {
		want = append(want, n)
	}
	require.Equal(t, want, all, "every saved line once, in order, nothing dropped at the cut")
}

// TestHistoryAgentRemovedByTheHostReadsNothing: design section 7 and the final engine review's
// E6 M9 row. When the host removes an agent's seat, the agent's grant leaves the transcript's
// AgentGrants whatever its Callkey's other seats: the person who delegated it, still in the
// call, keeps reading, and the agent can no longer read the transcript through the agent route,
// though its grant carries the transcripts scope.
func TestHistoryAgentRemovedByTheHostReadsNothing(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	room := start.Call.ID
	owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, owner)
	ownerKey := owner.result.Session.KeyID
	grant := delegationTestRequest(cw)
	grant.Scopes = []string{"read", "join", "transcripts"}
	grant.Purpose = "Participate as an assistant in the approved discussion"
	grant.TranscriptNotice = transcriptNoticeVersion
	token, grantID := delegationTestGrant(t, cw, owner, grant)
	raw, err := cw.svc.Agent(ctx, cw.ref, token, approvedGuestAgent(t, cw, host, token, start, "removed-agent-read-01"))
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, raw.(callrules.JoinResult).Outcome)
	res, person, err := cw.svc.Join(ctx, cw.ref, owner.result.Session, callrules.JoinBody{Token: start.Call.GuestToken, Name: "Owner", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.Contains(t, mustTranscriptState(t, cw, room).AgentGrants, grantID)
	agentSeat := ""
	for id, seat := range cw.seatsIn(room) {
		if rowString(seat, "kind") == string(callrules.KindAgent) {
			agentSeat = id
		}
	}
	require.NotEmpty(t, agentSeat)

	require.NoError(t, cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: agentSeat}))
	st := mustTranscriptState(t, cw, room)
	require.NotContains(t, st.AgentGrants, grantID, "the removed agent's grant is no reader")
	require.Contains(t, st.Readers, ownerKey)
	require.NotContains(t, st.RemovedReaders, ownerKey, "its person is still in the call")

	writeSegments(t, cw, room, ownerKey, "Owner", 1, 2)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	closeTranscript(t, cw, room, 2)
	entry := historyEntryFor(t, cw, ownerKey, room)
	mine, err := transcriptAct(t, cw.svc, person, callrules.HistoryActionRequest{Action: "transcript_read", ID: entry})
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2}, sequencesOf(mine.Lines), "the person reads the call")
	_, err = cw.svc.Agent(ctx, cw.ref, token, callrules.AgentRequest{Action: "transcript", ID: entry})
	requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
}

// TestHistoryListShowsTranscript: design sections 7 and 9. A transcribed call's history entry
// carries transcript.status: pending while the call runs, pending with when it will be available
// once the call ended, available after the close; unavailable on an archived entry. An entry
// of a call that is not transcribed carries none.
func TestHistoryListShowsTranscript(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-history-list")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-history-list-0001")
	room := started.Call.ID
	res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	only := func(sess callrules.Session) callrules.HistoryCall {
		t.Helper()
		page := completeHistory(t, cw, sess)
		require.Len(t, page.Calls, 1)
		return page.Calls[0]
	}
	for _, sess := range []callrules.Session{host, guest} {
		require.Equal(t, &callrules.HistoryTranscriptSummary{Status: "pending"}, only(sess).Transcript, "while the call runs")
	}

	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	ended := mustProcessingRoom(t, cw, room)
	for _, sess := range []callrules.Session{host, guest} {
		got := only(sess).Transcript
		require.NotNil(t, got)
		require.Equal(t, "pending", got.Status)
		requireStamp(t, ended.EndedAt.Add(callrules.TranscriptCloseDelay), got.AvailableAt, "available ten minutes after the call")
	}
	closeTranscript(t, cw, room, 0)
	for _, sess := range []callrules.Session{host, guest} {
		require.Equal(t, &callrules.HistoryTranscriptSummary{Status: "available"}, only(sess).Transcript)
	}
	raw, err := json.Marshal(only(guest))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"transcript":{"status":"available"}`)

	guestEntry := only(guest).ID
	archiveEntry(t, cw, guest, guestEntry)
	archived := historyPage(t, cw, guest, true)
	require.Len(t, archived.Calls, 1)
	require.Equal(t, &callrules.HistoryTranscriptSummary{Status: "unavailable"}, archived.Calls[0].Transcript, "an archived entry is no reader")
	restored, err := cw.svc.HistoryAction(ctx, guest, callrules.HistoryActionRequest{Action: "restore", ID: guestEntry})
	require.NoError(t, err)
	require.Equal(t, &callrules.HistoryTranscriptSummary{Status: "available"}, restored.Call.Transcript, "an action's row answers it too")

	// A call that is not transcribed has no transcript to show.
	cw.clock.Advance(time.Minute)
	plain, err := cw.svc.Start(ctx, host, callrules.StartBody{QuoteID: transcribedQuoteID(t, cw, k, false), IdempotencyKey: "transcript-history-list-0002", Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, plain.Join.Outcome)
	page := completeHistory(t, cw, host)
	require.Len(t, page.Calls, 2)
	for _, call := range page.Calls {
		if call.ID == historyEntryFor(t, cw, host.KeyID, plain.Call.ID) {
			require.Nil(t, call.Transcript, "an untranscribed call carries no transcript")
		} else {
			require.Equal(t, &callrules.HistoryTranscriptSummary{Status: "available"}, call.Transcript)
		}
	}
}

// TestAgentReadsWithTheTranscriptsScope: decision 3. An agent reads a transcript through the
// agent route only with the transcripts scope its person approved, and only for a call one of
// its grant's seats was admitted to; it reads what its person reads, the person's emailed copy
// aside, and like every reader none of the lines of a participant who removed their words
// (the final engine review's E6 M11 row). Without the scope it is refused delegation_scope; a
// grant none of whose seats was admitted is refused transcript_not_reader.
func TestAgentReadsWithTheTranscriptsScope(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-agent-read")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	grant := delegationTestRequest(cw)
	grant.Scopes = append(grant.Scopes, "transcripts")
	grant.TranscriptNotice = transcriptNoticeVersion
	reader, readerID := delegationTestGrant(t, cw, k, grant)
	bare, _ := delegationTestGrant(t, cw, k, delegationTestRequest(cw))
	absent := delegationTestRequest(cw)
	absent.Scopes = []string{"read", "transcripts"}
	elsewhere, _ := delegationTestGrant(t, cw, k, absent)

	quoted, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, reader, callrules.AgentRequest{Action: "quote", ParticipantLimit: 2, DurationMinutes: 60, Insights: true, Transcription: true})
	require.NoError(t, err)
	started, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, reader, callrules.AgentRequest{Action: "start", IdempotencyKey: "transcript-agent-read-0001", QuoteID: quoted.(*callrules.CallQuote).QuoteID, Name: "Assistant"})
	require.NoError(t, err)
	call := started.(callrules.StartResult)
	require.Equal(t, callrules.OutcomeAdmit, call.Join.Outcome)
	room := call.Call.ID
	st := mustTranscriptState(t, cw, room)
	require.Equal(t, []string{readerID}, st.AgentGrants)
	writeSegments(t, cw, room, k.result.Session.KeyID, "Assistant", 1, 2)
	entry := historyEntryFor(t, cw, k.result.Session.KeyID, room)
	agentRead := func(credential string, req callrules.AgentRequest) (*callrules.HistoryTranscript, error) {
		t.Helper()
		raw, err := cw.svc.Agent(ctx, cw.ref, credential, req)
		if err != nil {
			return nil, err
		}
		out, ok := raw.(callrules.HistoryActionResult)
		require.True(t, ok, "the transcript action answers {transcript}: %T", raw)
		require.NotNil(t, out.Transcript)
		return out.Transcript, nil
	}

	pending, err := agentRead(reader, callrules.AgentRequest{Action: "transcript", ID: entry})
	require.NoError(t, err)
	require.Equal(t, "pending", pending.Status, "before the close there is nothing to read")
	require.Empty(t, pending.Lines)

	// The person who delegated the agent is a reader through the agent's seat: they ask for
	// their own copy by email, which their agent never sees.
	person := *k.result.Session
	_, err = transcriptAct(t, cw.svc, person, callrules.HistoryActionRequest{Action: "transcript_email", ID: entry, Email: "person@example.test"})
	require.NoError(t, err)

	// A guest speaks, leaves and removes their words before the close.
	res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: call.Call.GuestToken, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	writeSegments(t, cw, room, guest.KeyID, "Guest", 3, 4)
	require.NoError(t, cw.svc.Leave(ctx, guest))
	_, err = transcriptAct(t, cw.svc, guest, callrules.HistoryActionRequest{Action: "transcript_remove", ID: historyEntryFor(t, cw, guest.KeyID, room), Acknowledged: true})
	require.NoError(t, err)

	_, err = delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, reader, callrules.AgentRequest{Action: "host", Control: callrules.HostEnd})
	require.NoError(t, err)
	closeTranscript(t, cw, room, 4)

	read, err := agentRead(reader, callrules.AgentRequest{Action: "transcript", ID: entry})
	require.NoError(t, err)
	require.Equal(t, "available", read.Status)
	require.Equal(t, []int64{1, 2}, sequencesOf(read.Lines), "the guest's removed lines are left out of the agent's read")
	require.Equal(t, 1, read.RemovedParticipants, "the count, never who")
	require.Equal(t, "Assistant", read.Lines[0].Speaker)
	require.Nil(t, read.Email, "an agent never sees its person's address")
	mine, err := transcriptAct(t, cw.svc, person, callrules.HistoryActionRequest{Action: "transcript_read", ID: entry})
	require.NoError(t, err)
	require.Equal(t, read.Lines, mine.Lines, "the agent reads what its person reads")
	require.NotNil(t, mine.Email)

	_, err = cw.svc.Agent(ctx, cw.ref, bare, callrules.AgentRequest{Action: "transcript", ID: entry})
	requireReason(t, err, callrules.ErrForbidden, "delegation_scope")
	_, err = cw.svc.Agent(ctx, cw.ref, elsewhere, callrules.AgentRequest{Action: "transcript", ID: entry})
	requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")

	// Only the transcript action carries an entry id and a cursor, and it carries nothing else.
	for _, req := range []callrules.AgentRequest{
		{Action: "transcript"},
		{Action: "transcript", ID: "not-an-entry"},
		{Action: "transcript", ID: entry, Cursor: "0"},
		{Action: "transcript", ID: entry, Name: "Assistant"},
		{Action: "balance", ID: entry},
		{Action: "history", Cursor: "1"},
	} {
		_, err := cw.svc.Agent(ctx, cw.ref, reader, req)
		require.ErrorIs(t, err, callrules.ErrInvalid, "%+v", req)
	}

	// A revoked grant reads nothing more.
	release, err := cw.svc.gates(ctx, accountGate(k.result.Session.KeyID), delegationGate(readerID))
	require.NoError(t, err)
	d, err := cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", readerID)
	require.NoError(t, err)
	d.State.RevokedAt = cw.clock.Now()
	err = cw.svc.store.saveDelegation(ctx, cw.owner, "", d, cw.clock.Now())
	release()
	require.NoError(t, err)
	_, err = cw.svc.Agent(ctx, cw.ref, reader, callrules.AgentRequest{Action: "transcript", ID: entry})
	require.Error(t, err)
}

// TestHostRemovalFailureLeavesARetry: a host's removal writes the transcript's record -- the
// Callkey off the readers, its pending email cancelled -- before the seat, so a removal whose
// transcript write fails leaves the seat in the call, connected and in the roster, for the host
// to remove again; and once the seat's removal is written its identity is disconnected even
// when a later write fails. A Callkey that never was a reader (a seat that only waited) is not
// written into the record.
func TestHostRemovalFailureLeavesARetry(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room, link := start.Call.ID, start.Call.GuestToken
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	entry := historyEntryFor(t, cw, guest.KeyID, room)
	_, err := transcriptAct(t, cw.svc, guest, callrules.HistoryActionRequest{Action: "transcript_email", ID: entry, Email: "retry@example.test"})
	require.NoError(t, err)

	// The transcript state cannot be saved: nothing of the removal is written.
	broken, engine := failingService(cw, "saveCallsTranscript")
	err = broken.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: guest.SeatID})
	require.Error(t, err)
	require.Positive(t, engine.failures)
	require.NotEqual(t, seatRemoved, rowString(cw.row(seatConcept, guest.SeatID), "status"), "the seat stays in the call for the host to remove again")
	require.NotContains(t, mustTranscriptState(t, cw, room).RemovedReaders, guest.KeyID)
	require.Equal(t, "pending", deliveryOf(t, cw, room, guest.KeyID).Status, "nothing of the removal was written")
	require.False(t, removedIdentity(cw, guestID), "a seat still in the call is not disconnected")
	roster := cw.roster(host)
	require.NotNil(t, roster)
	listed := false
	for _, seat := range roster.InCall {
		listed = listed || seat.Seat == guest.SeatID
	}
	require.True(t, listed, "the host still sees the seat to remove")

	// The host's retry succeeds, and the Callkey can neither ask for email nor read.
	require.NoError(t, cw.act(host, callrules.HostRemove, guest.SeatID))
	require.Equal(t, seatRemoved, rowString(cw.row(seatConcept, guest.SeatID), "status"))
	require.Equal(t, []string{guest.KeyID}, mustTranscriptState(t, cw, room).RemovedReaders)
	d := deliveryOf(t, cw, room, guest.KeyID)
	require.Equal(t, "cancelled", d.Status)
	require.Empty(t, d.SealedEmail)
	require.True(t, removedIdentity(cw, guestID), "the removed seat is disconnected")
	for _, req := range []callrules.HistoryActionRequest{{Action: "transcript_email", ID: entry, Email: "again@example.test"}, {Action: "transcript_read", ID: entry}} {
		_, err := cw.svc.HistoryAction(ctx, guest, req)
		requireReason(t, err, callrules.ErrForbidden, "transcript_not_reader")
	}

	// A seat that only waited holds a place in line, and expiring that place fails after the
	// seat's removal was written: the removal answers the failure and still disconnects it.
	require.NoError(t, cw.act(host, callrules.HostLock, ""))
	res, waiter, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: link, Name: "Waiter", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeWait, res.Outcome)
	waiterID := rowString(cw.row(seatConcept, waiter.SeatID), "identity")
	require.NotEmpty(t, waiterID)
	now := cw.clock.Now()
	require.NoError(t, cw.calls.store.createQueueEntry(ctx, cw.owner, "", newQueueEntry{ID: id.NewShortId(), SiteID: cw.site, RoomID: room, SeatID: waiter.SeatID, KeyID: host.KeyID, Class: callrules.ClassRunningCall, EnqueuedAt: now}, now))
	version := mustTranscriptState(t, cw, room).Version
	broken, engine = failingService(cw, "updateCallsQueueEntry")
	err = broken.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: waiter.SeatID})
	require.Error(t, err, "the failure after the seat's removal is answered")
	require.Positive(t, engine.failures)
	require.Equal(t, seatRemoved, rowString(cw.row(seatConcept, waiter.SeatID), "status"))
	require.True(t, removedIdentity(cw, waiterID), "a seat whose removal was written is disconnected whatever failed after")
	st := mustTranscriptState(t, cw, room)
	require.NotContains(t, st.RemovedReaders, waiter.KeyID, "a Callkey that never read is not recorded")
	require.True(t, st.Version.Equal(version), "nor is the state written for it")
}

// TestTranscriptPastItsDeadlineReadsAsDeleted: design section 6, the 30-day promise holds at
// read time. A transcript past its deletion deadline reads as deleted -- unavailable, no lines
// -- in transcript_read, transcript_status and History, whether or not the purge has run.
func TestTranscriptPastItsDeadlineReadsAsDeleted(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-deadline")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-deadline-0001")
	room := started.Call.ID
	writeSegments(t, cw, room, host.KeyID, "Host", 1, 3)
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	closeTranscript(t, cw, room, 3)
	entry := historyEntryFor(t, cw, host.KeyID, room)
	read := callrules.HistoryActionRequest{Action: "transcript_read", ID: entry}
	page, err := transcriptAct(t, cw.svc, host, read)
	require.NoError(t, err)
	require.Equal(t, "available", page.Status)
	require.Len(t, page.Lines, 3)

	st := mustTranscriptState(t, cw, room)
	st.DeleteAt = cw.clock.Now()
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))
	require.NotNil(t, mustTranscriptState(t, cw, room), "the purge has not run")
	gone, err := transcriptAct(t, cw.svc, host, read)
	require.NoError(t, err)
	require.Equal(t, callrules.HistoryTranscript{Status: "unavailable", Title: gone.Title, StartedAt: gone.StartedAt, EndedAt: gone.EndedAt}, *gone, "no lines, gaps, counts or deadline")
	status, err := transcriptAct(t, cw.svc, host, callrules.HistoryActionRequest{Action: "transcript_status", ID: entry})
	require.NoError(t, err)
	require.Equal(t, "unavailable", status.Status)
	listed := completeHistory(t, cw, host)
	require.Len(t, listed.Calls, 1)
	require.Equal(t, &callrules.HistoryTranscriptSummary{Status: "unavailable"}, listed.Calls[0].Transcript)
}

// TestTranscriptSummaryFailureDegrades: a history entry's transcript summary is a read beside
// the entry. When it fails -- a state row that does not decode, a room that cannot be found --
// that entry's summary says unavailable and the failure is logged, and neither the History list
// nor a rename, archive or restore already written reports a failure.
func TestTranscriptSummaryFailureDegrades(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-summary-failure")
	if cw == nil {
		return
	}
	ctx := context.Background()
	logs := &lockedBuffer{}
	cw.svc.logger = slog.New(slog.NewTextHandler(logs, nil))
	host, started := transcribedCall(t, cw, k, "transcript-summary-failure-0001")
	room := started.Call.ID
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	closeTranscript(t, cw, room, 0)
	entry := historyEntryFor(t, cw, host.KeyID, room)
	unavailable := &callrules.HistoryTranscriptSummary{Status: "unavailable"}

	_, err := cw.db.NewRaw(`UPDATE "MemoryNodes" SET payload = jsonb_set(payload, '{stateData}', '"not a transcript state"') WHERE concept = ? AND id = ?`, transcriptStateConcept, transcriptStateConcept+":"+room).Exec(ctx)
	require.NoError(t, err)
	_, err = cw.svc.store.transcriptState(ctx, cw.owner, "", room)
	require.Error(t, err, "the state row no longer decodes")

	page := completeHistory(t, cw, host)
	require.Len(t, page.Calls, 1)
	require.Equal(t, unavailable, page.Calls[0].Transcript, "the list answers, that entry's summary unavailable")
	title := "Renamed review"
	renamed, err := cw.svc.HistoryAction(ctx, host, callrules.HistoryActionRequest{Action: "rename", ID: entry, Title: &title})
	require.NoError(t, err, "a rename that was written is no failure")
	require.Equal(t, title, renamed.Call.Title)
	require.Equal(t, unavailable, renamed.Call.Transcript)
	preview, err := cw.svc.HistoryAction(ctx, host, callrules.HistoryActionRequest{Action: "archive_preview", ID: entry})
	require.NoError(t, err)
	archived, err := cw.svc.HistoryAction(ctx, host, callrules.HistoryActionRequest{Action: "archive", ID: entry, ConfirmationToken: preview.ConfirmationToken, Acknowledged: true})
	require.NoError(t, err)
	require.Equal(t, unavailable, archived.Call.Transcript)
	restored, err := cw.svc.HistoryAction(ctx, host, callrules.HistoryActionRequest{Action: "restore", ID: entry})
	require.NoError(t, err, "a restore that was written is no failure")
	require.Empty(t, restored.Call.ArchivedAt)
	require.Equal(t, unavailable, restored.Call.Transcript)
	require.Contains(t, logs.String(), "transcript summary could not be read")

	// A room that cannot be found reads as no transcript too.
	_, err = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ? AND id = ?", roomConcept, roomConcept+":"+room).Exec(ctx)
	require.NoError(t, err)
	page = completeHistory(t, cw, host)
	require.Len(t, page.Calls, 1)
	require.Equal(t, unavailable, page.Calls[0].Transcript)
}
