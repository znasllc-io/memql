package calls

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// THE NATIVE PURGE READS TRANSCRIPT ROWS BY NAME. component/retention's calls_transcripts.go
// cannot import this package's types, so it decodes what decides its deletions by JSON name
// and finds the rows by ids it derives. A renamed name would decode there as empty: the purge
// would delete the state and leave segments or sealed addresses it no longer finds, delete no
// segment while answering a removal as purged, or keep a transcript forever. These tests pin
// the names and ids this package writes; the purge's own tests pin the same names on the
// reading side (component/retention calls_transcripts_db_test.go).

// The state's stateData: lastSequence bounds the segment ids the purge derives, emailKeys
// names the deliveries, removals[].keyId/through/purged are the words a participant removed.
func TestTranscriptStateNamesThePurgeReads(t *testing.T) {
	st := &transcriptState{Status: "closed", LastSequence: 9, EmailKeys: []string{"key-a"},
		Removals: []transcriptRemoval{{KeyID: "key-b", At: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), Through: 4, Purged: true}}}
	raw, err := st.encode()
	require.NoError(t, err)
	var read struct {
		LastSequence int64    `json:"lastSequence"`
		EmailKeys    []string `json:"emailKeys"`
		Removals     []struct {
			KeyID   string `json:"keyId"`
			Through int64  `json:"through"`
			Purged  bool   `json:"purged"`
		} `json:"removals"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &read))
	require.EqualValues(t, 9, read.LastSequence)
	require.Equal(t, []string{"key-a"}, read.EmailKeys)
	require.Len(t, read.Removals, 1)
	require.Equal(t, "key-b", read.Removals[0].KeyID)
	require.EqualValues(t, 4, read.Removals[0].Through)
	require.True(t, read.Removals[0].Purged)
}

// The payload keys and row ids, from rows this package's store writes: every row's siteId,
// ownerUserId and roomId; the state's status, deleteAt (canonical UTC, which the purge's
// hourly candidate query compares as text) and stateData; a segment's sequence and
// speakerKeyId; a delivery's keyId; an emailed copy's part receipt (E8 fix round, M6: the
// deadline purge deletes them too) under the id callrules.TranscriptPartReceiptID derives; and
// the ids the purge derives for each.
func TestTranscriptRowsCarryThePayloadKeysThePurgeReads(t *testing.T) {
	cw := newCallWorld(t, "transcript-purge-keys", 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	st := cw.svc.store
	room, now := transcriptRoomID(), cw.clock.Now()
	state := &transcriptState{ID: room, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, Status: "closed", OpenedAt: now, EndedAt: now, ClosedAt: now,
		DeleteAt: now.Add(callrules.TranscriptRetention), LastSequence: 1, EmailKeys: []string{"key-1"}}
	require.NoError(t, st.saveTranscriptState(ctx, cw.owner, "", state, now))
	require.NoError(t, st.saveTranscriptSegment(ctx, cw.owner, "", transcriptSegmentFixture(cw, room, 1, "words the purge must find")))
	require.NoError(t, st.saveTranscriptDelivery(ctx, cw.owner, "", &transcriptDelivery{ID: callrules.TranscriptDeliveryID(room, "key-1"), SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, KeyID: "key-1", Status: "sent", RequestedAt: now}, now))

	text := func(p map[string]any, key string) string {
		t.Helper()
		v, ok := p[key].(string)
		require.True(t, ok, "%s is not a string in the stored payload: %v", key, p[key])
		return v
	}
	binding := func(p map[string]any) {
		t.Helper()
		require.Equal(t, cw.site, memql.BareShortId(text(p, "siteId")))
		require.Equal(t, cw.owner, memql.BareShortId(text(p, "ownerUserId")))
		require.Equal(t, room, memql.BareShortId(text(p, "roomId")))
	}

	p, _ := latestPayload(t, cw.db, transcriptStateConcept, transcriptStateConcept+":"+room)
	binding(p)
	require.Equal(t, "closed", text(p, "status"))
	deleteAt := text(p, "deleteAt")
	parsed, err := time.Parse(time.RFC3339Nano, deleteAt)
	require.NoError(t, err)
	require.Equal(t, parsed.UTC().Format(time.RFC3339Nano), deleteAt, "deleteAt must be canonical UTC")
	require.True(t, parsed.Equal(persistedCallTime(state.DeleteAt)))
	text(p, "stateData")

	p, _ = latestPayload(t, cw.db, transcriptSegmentConcept, transcriptSegmentConcept+":"+callrules.TranscriptSegmentID(room, 1))
	binding(p)
	require.EqualValues(t, 1, p["sequence"])
	require.Equal(t, "key-1", memql.BareShortId(text(p, "speakerKeyId")))

	p, _ = latestPayload(t, cw.db, transcriptDeliveryConcept, transcriptDeliveryConcept+":"+callrules.TranscriptDeliveryID(room, "key-1"))
	binding(p)
	require.Equal(t, "key-1", memql.BareShortId(text(p, "keyId")))

	// A part's receipt, written as a transcript part's send writes it (deliverMail), and
	// updated once, as its final status is: both versions carry the binding.
	part := transcriptPartKey(room, "key-1", 1)
	require.Equal(t, callrules.TranscriptPartReceiptID(room, "key-1", 1), part, "the send and the purge derive the same receipt id")
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ? AND id = ?", invitationConcept, invitationConcept+":"+part).Exec(context.Background())
	})
	receipt := invitationReceipt{ID: part, SiteID: cw.site, RoomID: room, Status: "attempting", AttemptedAt: now, Fingerprint: strings.Repeat("ab", 32)}
	require.NoError(t, st.writeInvitation(ctx, cw.owner, "", receipt, true, now))
	written, err := st.invitationByID(memql.ContextWithFreshRead(ctx), cw.owner, "", part)
	require.NoError(t, err)
	written.Status = "sent"
	require.NoError(t, st.writeInvitation(ctx, cw.owner, "", *written, false, now.Add(time.Second)))
	var versions []map[string]any
	var payloads []string
	require.NoError(t, cw.db.NewRaw(`SELECT payload::text FROM "MemoryNodes" WHERE concept=? AND id=? ORDER BY "createdAt"`, invitationConcept, invitationConcept+":"+part).Scan(ctx, &payloads))
	require.Len(t, payloads, 2)
	for _, raw := range payloads {
		var v map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &v))
		versions = append(versions, v)
	}
	for _, v := range versions {
		binding(v)
	}
}
