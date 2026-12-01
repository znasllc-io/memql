package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

func transcriptRoomID() string { return "tr" + string(id.NewShortId()) }

func TestTranscriptStateRoundTripsAndFences(t *testing.T) {
	cw := newCallWorld(t, "transcript-state", 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	st := cw.svc.store
	room := transcriptRoomID()
	require.Nil(t, mustTranscriptState(t, cw, room), "an untranscribed room has no state")

	now := cw.clock.Now()
	state := &transcriptState{ID: room, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, Status: "open", OpenedAt: now, LastSequence: 7,
		Readers: []string{"key-a", "key-b"}, AgentGrants: []string{"grant-1"}, RemovedReaders: []string{"key-c"}, EmailKeys: []string{"key-a"},
		Removals: []transcriptRemoval{{KeyID: "key-c", At: now.Add(time.Minute), Through: 5}},
		Gaps:     []callrules.TranscriptGap{{Kind: "paused", From: now.Format(time.RFC3339), To: now.Add(time.Minute).Format(time.RFC3339)}}}
	state.recomputeDue(map[string]string{"key-a": "pending"})
	require.True(t, state.Due)
	require.NoError(t, st.saveTranscriptState(ctx, cw.owner, "", state, now))
	first := state.Version
	require.False(t, first.IsZero())

	// The first write is absent-fenced: a second create of the same id is refused.
	dup := &transcriptState{ID: room, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, Status: "open"}
	require.Error(t, st.saveTranscriptState(ctx, cw.owner, "", dup, now))

	got := mustTranscriptState(t, cw, room)
	require.NotNil(t, got)
	require.Equal(t, room, got.ID)
	require.Equal(t, cw.site, got.SiteID)
	require.Equal(t, room, got.RoomID)
	require.Equal(t, "open", got.Status)
	require.True(t, got.Due)
	require.True(t, got.OpenedAt.Equal(now))
	require.True(t, got.StoppedAt.IsZero() && got.EndedAt.IsZero() && got.ClosedAt.IsZero() && got.DeleteAt.IsZero())
	require.EqualValues(t, 7, got.LastSequence)
	require.Equal(t, state.Readers, got.Readers)
	require.Equal(t, state.AgentGrants, got.AgentGrants)
	require.Equal(t, state.RemovedReaders, got.RemovedReaders)
	require.Equal(t, state.EmailKeys, got.EmailKeys)
	require.Len(t, got.Removals, 1)
	require.Equal(t, "key-c", got.Removals[0].KeyID)
	require.EqualValues(t, 5, got.Removals[0].Through)
	require.False(t, got.Removals[0].Purged)
	require.Equal(t, state.Gaps, got.Gaps)
	require.True(t, got.Version.Equal(first))

	// A writer holding the stale version is refused once the row has moved on.
	stale := mustTranscriptState(t, cw, room)
	later := now.Add(time.Hour)
	got.Status, got.EndedAt, got.DeleteAt = "closed", later, later.Add(callrules.TranscriptRetention)
	got.Removals[0].Purged = true
	got.recomputeDue(map[string]string{"key-a": "sent"})
	require.False(t, got.Due)
	require.NoError(t, st.saveTranscriptState(ctx, cw.owner, "", got, later))
	require.True(t, got.Version.After(first))
	stale.Status = "stopped"
	require.Error(t, st.saveTranscriptState(ctx, cw.owner, "", stale, later.Add(time.Minute)), "a stale version must be refused")

	again := mustTranscriptState(t, cw, room)
	require.Equal(t, "closed", again.Status)
	require.False(t, again.Due)
	require.True(t, again.Removals[0].Purged)
	require.True(t, again.DeleteAt.Equal(got.DeleteAt))
}

func mustTranscriptState(t *testing.T, cw *callWorld, room string) *transcriptState {
	t.Helper()
	s, e := cw.svc.store.transcriptState(context.Background(), cw.owner, "", room)
	require.NoError(t, e)
	return s
}

func TestTranscriptDueIsDerivedFromWhatIsLeft(t *testing.T) {
	st := &transcriptState{Status: "closed", EmailKeys: []string{"a", "b"}, Removals: []transcriptRemoval{{KeyID: "c", Purged: true}}}
	st.recomputeDue(map[string]string{"a": "sent", "b": "cancelled"})
	require.False(t, st.Due, "closed with nothing pending is not due")
	st.recomputeDue(map[string]string{"a": "sent", "b": "pending"})
	require.True(t, st.Due, "a pending delivery keeps it due")
	st.recomputeDue(nil)
	require.False(t, st.Due, "a key with no delivery row is not pending")
	st.Removals[0].Purged = false
	st.recomputeDue(nil)
	require.True(t, st.Due, "an unpurged removal keeps it due")
	st.Removals[0].Purged = true
	st.Status = "stopped"
	st.recomputeDue(nil)
	require.True(t, st.Due, "an unclosed transcript is due")
}

func TestTranscriptsDueListsOnlyDueStates(t *testing.T) {
	cw := newCallWorld(t, "transcript-due", 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	make1 := func(status string, due bool) string {
		room := transcriptRoomID()
		s := &transcriptState{ID: room, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, Status: status, Due: due, OpenedAt: now}
		require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", s, now))
		return room
	}
	open, closed := make1("open", true), make1("closed", false)
	var seen []string
	cursor := ""
	for range 20 {
		page, _, next, e := cw.svc.store.transcriptsDue(ctx, cursor)
		require.NoError(t, e)
		for _, p := range page {
			require.True(t, p.Due)
			require.NotEmpty(t, p.OwnerUserID, "a due state names the owner its room's rows are read as")
			seen = append(seen, p.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	require.Contains(t, seen, open)
	require.NotContains(t, seen, closed)
}

func transcriptSegmentFixture(cw *callWorld, room string, seq int64, text string) transcriptSegment {
	return transcriptSegment{ID: callrules.TranscriptSegmentID(room, seq), SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, TrackID: "track-1", SegmentID: fmt.Sprintf("seg-%d", seq), SpeakerSeatID: "seat-1", SpeakerKeyID: "key-1", SpeakerName: "Ada", SpeakerKind: "person", Language: "en", Text: text, Sequence: seq, Epoch: 2, StartSample: 100 * seq, EndSample: 100*seq + 90, ReceivedAt: cw.clock.Now()}
}

func TestTranscriptSegmentSaveIsIdempotent(t *testing.T) {
	cw := newCallWorld(t, "transcript-segment", 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	st := cw.svc.store
	room := transcriptRoomID()
	one, two := transcriptSegmentFixture(cw, room, 1, "hello there"), transcriptSegmentFixture(cw, room, 2, "second line")
	require.NoError(t, st.saveTranscriptSegment(ctx, cw.owner, "", one))
	require.NoError(t, st.saveTranscriptSegment(ctx, cw.owner, "", one), "the same segment again is success")
	require.NoError(t, st.saveTranscriptSegment(ctx, cw.owner, "", two))

	rows, e := st.transcriptSegments(ctx, cw.owner, "", []string{one.ID})
	require.NoError(t, e)
	require.Len(t, rows, 1, "saving twice wrote one row")
	g := rows[0]
	require.Equal(t, one.ID, g.ID)
	require.Equal(t, cw.site, g.SiteID)
	require.Equal(t, room, g.RoomID)
	require.Equal(t, "track-1", g.TrackID)
	require.Equal(t, "seg-1", g.SegmentID)
	require.Equal(t, "seat-1", g.SpeakerSeatID)
	require.Equal(t, "key-1", g.SpeakerKeyID)
	require.Equal(t, "Ada", g.SpeakerName)
	require.Equal(t, "person", g.SpeakerKind)
	require.Equal(t, "en", g.Language)
	require.Equal(t, "hello there", g.Text)
	require.EqualValues(t, 1, g.Sequence)
	require.EqualValues(t, 2, g.Epoch)
	require.EqualValues(t, 100, g.StartSample)
	require.EqualValues(t, 190, g.EndSample)
	require.True(t, g.ReceivedAt.Equal(one.ReceivedAt))

	// A different segment under the taken id is refused, never overwritten.
	clash := one
	clash.SegmentID, clash.Text = "other-segment", "replaced"
	require.Error(t, st.saveTranscriptSegment(ctx, cw.owner, "", clash))
	rows, e = st.transcriptSegments(ctx, cw.owner, "", []string{one.ID})
	require.NoError(t, e)
	require.Equal(t, "hello there", rows[0].Text)

	// A read by ids returns only the requested ids; an unknown id is absent.
	rows, e = st.transcriptSegments(ctx, cw.owner, "", []string{two.ID, callrules.TranscriptSegmentID(room, 99)})
	require.NoError(t, e)
	require.Len(t, rows, 1)
	require.Equal(t, two.ID, rows[0].ID)
	_, e = st.transcriptSegments(ctx, cw.owner, "", make([]string, 101))
	require.Error(t, e, "at most 100 ids")
}

func TestTranscriptDeliveryRoundTrip(t *testing.T) {
	cw := newCallWorld(t, "transcript-delivery", 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	st := cw.svc.store
	room, key := transcriptRoomID(), "reader-key"
	did := callrules.TranscriptDeliveryID(room, key)
	got, e := st.transcriptDelivery(ctx, cw.owner, "", did)
	require.NoError(t, e)
	require.Nil(t, got)

	now := cw.clock.Now()
	d := &transcriptDelivery{ID: did, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, KeyID: key, Status: "pending", SealedEmail: "sealed-address", Attempts: 1, Parts: 2, RequestedAt: now, NextAttemptAt: now.Add(time.Minute)}
	require.NoError(t, st.saveTranscriptDelivery(ctx, cw.owner, "", d, now))
	got, e = st.transcriptDelivery(ctx, cw.owner, "", did)
	require.NoError(t, e)
	require.NotNil(t, got)
	require.Equal(t, did, got.ID)
	require.Equal(t, room, got.RoomID)
	require.Equal(t, key, got.KeyID)
	require.Equal(t, "pending", got.Status)
	require.Equal(t, "sealed-address", got.SealedEmail)
	require.Equal(t, 1, got.Attempts)
	require.Equal(t, 2, got.Parts)
	require.True(t, got.RequestedAt.Equal(now))
	require.True(t, got.NextAttemptAt.Equal(now.Add(time.Minute)))
	require.True(t, got.FinishedAt.IsZero())

	stale := *got
	done := now.Add(2 * time.Minute)
	got.Status, got.SealedEmail, got.NextAttemptAt, got.FinishedAt = "sent", "", time.Time{}, done
	require.NoError(t, st.saveTranscriptDelivery(ctx, cw.owner, "", got, done))
	stale.Status = "uncertain"
	require.Error(t, st.saveTranscriptDelivery(ctx, cw.owner, "", &stale, done.Add(time.Minute)), "a stale version must be refused")
	after, e := st.transcriptDelivery(ctx, cw.owner, "", did)
	require.NoError(t, e)
	require.Equal(t, "sent", after.Status)
	require.Empty(t, after.SealedEmail, "the address is cleared when the send finishes")
	require.True(t, after.FinishedAt.Equal(done))
	require.True(t, after.NextAttemptAt.IsZero(), "no retry is scheduled once the send finishes")
}

// THE ROWS HOLD WORDS AND A SEALED ADDRESS. Written as the site's owner, the row tier
// alone would admit that owner and a cluster owner to a raw read; clientUnreadableConcepts
// is what shuts it. Proven against stored rows, with the server's own read as the control
// so a pass cannot be an empty fixture.
func TestTranscriptRowsAreUnreadableToClients(t *testing.T) {
	cw := newCallWorld(t, "transcript-unreadable", 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	st := cw.svc.store
	now := cw.clock.Now()
	room := transcriptRoomID()
	require.NoError(t, st.saveTranscriptState(ctx, cw.owner, "", &transcriptState{ID: room, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, Status: "open", Due: true, OpenedAt: now}, now))
	words := "benign transcript words fixture 5519"
	require.NoError(t, st.saveTranscriptSegment(ctx, cw.owner, "", transcriptSegmentFixture(cw, room, 1, words)))
	did := callrules.TranscriptDeliveryID(room, "reader")
	require.NoError(t, st.saveTranscriptDelivery(ctx, cw.owner, "", &transcriptDelivery{ID: did, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, KeyID: "reader", Status: "pending", SealedEmail: "sealed-5519", RequestedAt: now}, now))

	for concept, marker := range map[string]string{transcriptStateConcept: "open", transcriptSegmentConcept: words, transcriptDeliveryConcept: "sealed-5519"} {
		query := `concept==` + concept
		// THE CONTROL: internal origin as the site's owner reads the row through this form.
		res, e := cw.eng.Execute(auth.ContextWithInternalOrigin(actorContext(cw.owner, auth.RoleWriter)), query)
		require.NoError(t, e, "%s: the control read failed, so the refusals below prove nothing", concept)
		control, e := json.Marshal(memql.MaterializeRows(res))
		require.NoError(t, e)
		require.Contains(t, string(control), marker, "%s: the control read did not return the stored row", concept)
		for caller, client := range map[string]context.Context{
			"the site's owner":  actorContext(cw.owner, auth.RoleWriter),
			"a cluster owner":   actorContext(cw.operator, auth.RoleOwner),
			"the site's member": actorContext(cw.developer, auth.RoleDeveloper),
		} {
			res, e := cw.eng.Execute(client, query)
			if e != nil {
				continue // a refusal is a refusal
			}
			rows := memql.MaterializeRows(res)
			raw, _ := json.Marshal(rows)
			require.Empty(t, rows, "%s read %d %s row(s): %s", caller, len(rows), concept, raw)
		}
	}
}
