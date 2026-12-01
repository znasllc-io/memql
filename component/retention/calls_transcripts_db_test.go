package retention

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// calls_transcripts_db_test.go -- the native purge of call transcripts (design record
// 2026-11-29-transcripts.md sections 4 and 6; calls_transcripts.go). The rows are written
// as the calls store writes them (integrations/calls transcript_store.go): canonical site,
// room and key ids, a bare owner, the state's lists inside stateData.

const (
	transcriptTestSite  = "site-e7"
	transcriptTestOwner = "owner-e7"
)

func transcriptRetentionFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.sweep.Concepts = memorynodes.NewRegistry(map[string]*memorynodes.Concept{
		callsTranscriptStateConcept:    {Name: callsTranscriptStateConcept},
		callsTranscriptSegmentConcept:  {Name: callsTranscriptSegmentConcept},
		callsTranscriptDeliveryConcept: {Name: callsTranscriptDeliveryConcept},
	})
	f.sweep.GateDB = func() *sql.DB { return f.db.DB }
	return f
}

// putTranscriptRow writes one version of a transcript row into table, age before f.now,
// and answers its full id.
func (f *fixture) putTranscriptRow(t *testing.T, table, concept, shortID string, age time.Duration, fields map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	id := concept + ":" + shortID
	_, err = f.db.ExecContext(context.Background(), `INSERT INTO ? (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,?,?,'object','{"$id":"original"}',?::jsonb,'{"kind":"mutation","name":"fixture"}')`,
		bun.Ident(table), id, f.now.Add(-age), transcriptTestOwner, concept, string(raw))
	require.NoError(t, err)
	return id
}

type transcriptTestRemoval struct {
	KeyID   string `json:"keyId"`
	At      string `json:"at"`
	Through int64  `json:"through"`
	Purged  bool   `json:"purged,omitempty"`
}

func transcriptRowFieldsFor(room string) map[string]any {
	return map[string]any{"siteId": "v1:platform:site:" + transcriptTestSite, "ownerUserId": transcriptTestOwner, "roomId": "v1:calls:room:" + room}
}

func transcriptStateFields(room, status string, deleteAt time.Time, last int64, emailKeys []string, removals []transcriptTestRemoval) map[string]any {
	data := map[string]any{"openedAt": "2026-10-30T10:00:00Z", "readers": []string{"key-a", "key-b"}}
	if last > 0 {
		data["lastSequence"] = last
	}
	if len(emailKeys) > 0 {
		data["emailKeys"] = emailKeys
	}
	if len(removals) > 0 {
		data["removals"] = removals
	}
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	fields := transcriptRowFieldsFor(room)
	fields["status"], fields["due"], fields["stateData"] = status, status != "closed", string(raw)
	if !deleteAt.IsZero() {
		fields["deleteAt"] = deleteAt.UTC().Format(time.RFC3339Nano)
	}
	return fields
}

func transcriptSegmentFields(room string, n int64, key, text string) map[string]any {
	fields := transcriptRowFieldsFor(room)
	for k, v := range map[string]any{"trackId": "track-" + key, "segmentId": fmt.Sprintf("seg-%d", n), "sequence": n, "epoch": 1, "startSample": 100 * n, "endSample": 100*n + 90,
		"speakerSeatId": "seat-" + key, "speakerKeyId": key, "speakerName": "Speaker " + key, "speakerKind": "person", "text": text, "receivedAt": "2026-10-30T10:05:00Z"} {
		fields[k] = v
	}
	return fields
}

func transcriptDeliveryFields(room, key, status string) map[string]any {
	fields := transcriptRowFieldsFor(room)
	for k, v := range map[string]any{"keyId": "v1:calls:key:" + key, "status": status, "sealedEmail": "sealed-fixture-address", "attempts": 1, "parts": 1, "requestedAt": "2026-10-30T10:30:00Z", "nextAttemptAt": nil, "finishedAt": nil} {
		fields[k] = v
	}
	return fields
}

// transcriptReceiptFields is a v1:calls:invitationReceipt version as the calls store writes one
// (writeInvitation): the binding, and a fingerprint, a status and an attempt time; no address,
// link or words.
func transcriptReceiptFields(room, status string) map[string]any {
	fields := transcriptRowFieldsFor(room)
	for k, v := range map[string]any{"status": status, "fingerprint": strings.Repeat("ab", 32), "attemptedAt": "2026-10-30T10:40:00Z"} {
		fields[k] = v
	}
	return fields
}

// putTranscriptReceipt writes one version of the receipt of one part of a Callkey's emailed copy,
// under the id the send derives (callrules.TranscriptPartReceiptID).
func (f *fixture) putTranscriptReceipt(t *testing.T, room, key string, part int, age time.Duration, status string) string {
	return f.putTranscriptRow(t, "MemoryNodes", callsInvitationReceiptConcept, callrules.TranscriptPartReceiptID(room, key, part), age, transcriptReceiptFields(room, status))
}

func (f *fixture) putTranscriptState(t *testing.T, room string, age time.Duration, fields map[string]any) string {
	return f.putTranscriptRow(t, "MemoryNodes", callsTranscriptStateConcept, room, age, fields)
}

func (f *fixture) putTranscriptSegment(t *testing.T, room string, n int64, key string, age time.Duration) string {
	return f.putTranscriptRow(t, "MemoryNodes", callsTranscriptSegmentConcept, callrules.TranscriptSegmentID(room, n), age, transcriptSegmentFields(room, n, key, fmt.Sprintf("words %d of %s", n, key)))
}

func (f *fixture) putTranscriptDelivery(t *testing.T, room, key, status string, age time.Duration) string {
	return f.putTranscriptRow(t, "MemoryNodes", callsTranscriptDeliveryConcept, callrules.TranscriptDeliveryID(room, key), age, transcriptDeliveryFields(room, key, status))
}

func transcriptTexts(t *testing.T, f *fixture, room string) []string {
	t.Helper()
	var texts []string
	require.NoError(t, f.db.NewRaw(`SELECT payload->>'text' FROM "MemoryNodes" WHERE concept=? AND payload->>'roomId'=? ORDER BY (payload->>'sequence')::int,"createdAt"`, callsTranscriptSegmentConcept, "v1:calls:room:"+room).Scan(context.Background(), &texts))
	return texts
}

// At its deadline a transcript goes whole: every version of every segment and delivery, then
// the state. Before it nothing goes, and a dry run only counts it. Another call's transcript,
// whose rows share the sequences and the Callkeys, is untouched.
func TestCallTranscriptPurgeDeletesEveryVersionAtTheDeadline(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	deadline := f.now.Add(time.Second)
	room, other := "room-e7", "room-kept"

	purged := []string{
		f.putTranscriptState(t, room, 3*time.Hour, transcriptStateFields(room, "open", time.Time{}, 0, []string{"key-a"}, nil)),
		f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", deadline, 3, []string{"key-a", "key-b", "key-never-sent"}, nil)),
		f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour),
		f.putTranscriptSegment(t, room, 2, "key-b", 2*time.Hour),
		f.putTranscriptSegment(t, room, 3, "key-a", 2*time.Hour),
		f.putTranscriptDelivery(t, room, "key-a", "pending", 2*time.Hour),
		f.putTranscriptDelivery(t, room, "key-b", "cancelled", 2*time.Hour),
	}
	// A second version of a segment and of a delivery: every version holds the words or the address.
	f.putTranscriptRow(t, "MemoryNodes", callsTranscriptSegmentConcept, callrules.TranscriptSegmentID(room, 2), 90*time.Minute, transcriptSegmentFields(room, 2, "key-b", "words 2 of key-b, again"))
	f.putTranscriptRow(t, "MemoryNodes", callsTranscriptDeliveryConcept, callrules.TranscriptDeliveryID(room, "key-a"), 90*time.Minute, transcriptDeliveryFields(room, "key-a", "sent"))
	kept := []string{
		f.putTranscriptState(t, other, time.Hour, transcriptStateFields(other, "closed", f.now.Add(24*time.Hour), 2, []string{"key-a"}, nil)),
		f.putTranscriptSegment(t, other, 1, "key-a", time.Hour),
		f.putTranscriptSegment(t, other, 2, "key-b", time.Hour),
		f.putTranscriptDelivery(t, other, "key-a", "sent", time.Hour),
	}
	f.concept = &memorynodes.Concept{Name: "v1:calls:wallet"}
	f.insert(t, "MemoryNodes", "v1:calls:wallet:preserved", time.Hour, `{"balanceCents":1200}`)
	kept = append(kept, "v1:calls:wallet:preserved")
	before := f.count(t, "MemoryNodes")

	var report Report
	removals, version, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.NoError(t, err)
	require.Zero(t, removals)
	stateVersions := f.versionsOf(t, purged[0])
	require.True(t, version.Equal(stateVersions[len(stateVersions)-1]), "before its deadline the purge answers the state version it read: %s", version)
	require.Zero(t, report.Deleted)
	require.Zero(t, report.Eligible)
	require.Equal(t, before, f.count(t, "MemoryNodes"), "a transcript before its deadline lost a row")

	report = Report{}
	removals, version, err = f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, deadline, true, &report)
	require.NoError(t, err)
	require.Zero(t, removals)
	require.True(t, version.IsZero(), "at its deadline the state goes whole, so no version is answered")
	require.Equal(t, 1, report.Eligible)
	require.Zero(t, report.Deleted)
	require.Equal(t, before, f.count(t, "MemoryNodes"), "a dry run deleted a row")
	require.Empty(t, f.invalidated)

	report = Report{}
	removals, version, err = f.sweep.purgeCallTranscript(ctx, "v1:platform:site:"+transcriptTestSite, "v1:calls:room:"+room, deadline, false, &report)
	require.NoError(t, err)
	require.Zero(t, removals, "the state is gone, so no removal is left to mark")
	require.True(t, version.IsZero(), "the state is gone, so no version is answered")
	require.Equal(t, 1, report.Eligible)
	require.Equal(t, 2+4+3, report.Deleted, "two state versions, four segment versions, three delivery versions")
	for _, id := range purged {
		require.Empty(t, f.versionsOf(t, id), "%s outlived its transcript", id)
	}
	for _, id := range kept {
		require.NotEmpty(t, f.versionsOf(t, id), "%s belongs to nothing that was purged", id)
	}
	require.Equal(t, before-9, f.count(t, "MemoryNodes"))
	for _, concept := range []string{callsTranscriptStateConcept, callsTranscriptSegmentConcept, callsTranscriptDeliveryConcept} {
		require.Contains(t, f.invalidated, concept)
	}
	require.Equal(t, []string{"words 1 of key-a", "words 2 of key-b"}, transcriptTexts(t, f, other))

	report = Report{}
	removals, version, err = f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, deadline, false, &report)
	require.NoError(t, err, "a purged transcript asked again is nothing to do")
	require.Zero(t, removals)
	require.True(t, version.IsZero())
	require.Zero(t, report.Deleted)
}

// NOTHING DERIVED FROM A TRANSCRIPT'S WORDS OUTLIVES ITS DEADLINE (owner decision 2; E8 fix round,
// M6): at the deadline the purge also deletes every version of the receipt of every part of
// every emailed copy -- found by the id the send derives from the room, a Callkey on the state's
// email list and the part, up to callrules.TranscriptMailPartLimit -- so no receipt of the call
// is left. An invitation's receipt for the same call (no word of the transcript went into it)
// and another call's part receipts stay; before the deadline nothing goes.
func TestCallTranscriptPurgeDeletesThePartReceiptsAtTheDeadline(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	deadline := f.now.Add(time.Second)
	room, other := "room-e7", "room-kept"
	f.putTranscriptState(t, room, 2*time.Hour, transcriptStateFields(room, "closed", deadline, 1, []string{"key-a", "key-b", "key-never-sent"}, nil))
	f.putTranscriptSegment(t, room, 1, "key-a", 3*time.Hour)
	f.putTranscriptDelivery(t, room, "key-a", "sent", 2*time.Hour)
	f.putTranscriptDelivery(t, room, "key-b", "uncertain", 2*time.Hour)
	receipts := []string{
		f.putTranscriptReceipt(t, room, "key-a", 1, 3*time.Hour, "attempting"),
		f.putTranscriptReceipt(t, room, "key-a", 2, 3*time.Hour, "attempting"),
		f.putTranscriptReceipt(t, room, "key-b", callrules.TranscriptMailPartLimit, 3*time.Hour, "unknown"),
	}
	// A second version of two of them: every version names the call and when a copy went.
	f.putTranscriptReceipt(t, room, "key-a", 1, 150*time.Minute, "sent")
	f.putTranscriptReceipt(t, room, "key-a", 2, 150*time.Minute, "sent")
	kept := []string{
		f.putTranscriptRow(t, "MemoryNodes", callsInvitationReceiptConcept, "invite"+strings.Repeat("0", 58), time.Hour, transcriptReceiptFields(room, "sent")),
		f.putTranscriptReceipt(t, other, "key-a", 1, time.Hour, "sent"),
	}

	var report Report
	_, _, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.NoError(t, err)
	require.Zero(t, report.Deleted, "before the deadline nothing goes")
	for _, id := range receipts {
		require.NotEmpty(t, f.versionsOf(t, id))
	}

	report = Report{}
	_, _, err = f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, deadline, true, &report)
	require.NoError(t, err)
	require.Zero(t, report.Deleted)
	for _, id := range receipts {
		require.NotEmpty(t, f.versionsOf(t, id), "a dry run deleted %s", id)
	}

	report = Report{}
	removals, version, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, deadline, false, &report)
	require.NoError(t, err)
	require.Zero(t, removals)
	require.True(t, version.IsZero())
	require.Equal(t, 1+1+2+5, report.Deleted, "the state, one segment, two deliveries and five receipt versions")
	for _, id := range receipts {
		require.Empty(t, f.versionsOf(t, id), "%s outlived its transcript", id)
	}
	for _, id := range kept {
		require.NotEmpty(t, f.versionsOf(t, id), "%s is no part of the purged transcript's copies", id)
	}
	var left int
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT count(*) FROM "MemoryNodes" WHERE concept=? AND payload->>'roomId'=? AND id LIKE ?`, callsInvitationReceiptConcept, "v1:calls:room:"+room, callsInvitationReceiptConcept+":tdel%").Scan(&left))
	require.Zero(t, left, "no receipt of the call's emailed copies remains")
	require.Contains(t, f.invalidated, callsInvitationReceiptConcept)
}

// "Remove my words" deletes every version of the removed Callkey's segments up to the
// removal's sequence, and nothing else: other speakers' lines, the state and the deliveries
// stay, and the purge answers how many removals it purged and the state version it read them
// from, so the per-minute pass can mark them; never a Callkey (M3 of the final engine review).
// A removal already marked purged is not counted again.
func TestCallTranscriptPurgeRemovesOnlyRemovedWords(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	room := "room-e7"
	removals := []transcriptTestRemoval{
		{KeyID: "key-a", At: "2026-10-30T11:00:00Z", Through: 3},
		{KeyID: "key-c", At: "2026-10-30T11:01:00Z", Through: 2, Purged: true},
	}
	f.putTranscriptState(t, room, 3*time.Hour, transcriptStateFields(room, "open", time.Time{}, 0, []string{"key-a"}, nil))
	state := f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "stopped", time.Time{}, 0, []string{"key-a"}, removals))
	gone := []string{f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour), f.putTranscriptSegment(t, room, 3, "key-a", 2*time.Hour)}
	f.putTranscriptRow(t, "MemoryNodes", callsTranscriptSegmentConcept, callrules.TranscriptSegmentID(room, 3), 90*time.Minute, transcriptSegmentFields(room, 3, "key-a", "words 3 of key-a, again"))
	// Sequence 4 is past the removal's sequence: no segment of the Callkey can be saved after the
	// removal is recorded, so the purge does not look there.
	stays := []string{
		f.putTranscriptSegment(t, room, 2, "key-b", 2*time.Hour),
		f.putTranscriptSegment(t, room, 4, "key-a", 2*time.Hour),
		f.putTranscriptSegment(t, room, 5, "key-b", 2*time.Hour),
		f.putTranscriptDelivery(t, room, "key-a", "pending", 2*time.Hour),
	}

	var report Report
	count, version, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.NoError(t, err)
	require.Equal(t, 1, count, "key-a's removal; key-c's was purged before")
	stateVersions := f.versionsOf(t, state)
	require.True(t, version.Equal(stateVersions[len(stateVersions)-1]), "the version the removals were read from: %s", version)
	require.Equal(t, 1, report.Eligible)
	require.Equal(t, 3, report.Deleted, "segment 1 and both versions of segment 3")
	for _, id := range gone {
		require.Empty(t, f.versionsOf(t, id), "%s was the removed Callkey's", id)
	}
	for _, id := range stays {
		require.Len(t, f.versionsOf(t, id), 1, "%s is not the removed Callkey's words up to its removal", id)
	}
	require.Len(t, f.versionsOf(t, state), 2, "the state stays, both versions: the per-minute pass marks the removal purged")
	require.Equal(t, []string{"words 2 of key-b", "words 4 of key-a", "words 5 of key-b"}, transcriptTexts(t, f, room))
	require.Contains(t, f.invalidated, callsTranscriptSegmentConcept)

	// Until the removal is marked, asking again deletes nothing more and answers the same.
	report = Report{}
	count, again, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.True(t, again.Equal(version))
	require.Zero(t, report.Deleted)

	// A dry run purges nothing, so it answers no removal as purged.
	f.putTranscriptState(t, room, 30*time.Minute, transcriptStateFields(room, "stopped", time.Time{}, 0, []string{"key-a"}, append(removals, transcriptTestRemoval{KeyID: "key-b", At: "2026-10-30T11:02:00Z", Through: 5})))
	report = Report{}
	count, _, err = f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, true, &report)
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, 1, report.Eligible)
	require.Zero(t, report.Deleted)
	require.Equal(t, []string{"words 2 of key-b", "words 4 of key-a", "words 5 of key-b"}, transcriptTexts(t, f, room))
}

// The hourly sweep keeps a durable cursor: a page of transcripts it must preserve does not
// starve the next one, a second replica holding none of the first one's state continues
// from the shared row, a short page wraps it so preserved transcripts get another turn, and
// a transcript before its deadline is never a candidate. A dry run records no progress.
func TestCallTranscriptSweepAdvancesItsCursor(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	expired := f.now.Add(-time.Second)
	for i := range pageSize {
		room := fmt.Sprintf("a-preserved-%03d", i)
		f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", expired, 0, nil, nil))
	}
	notDue := f.putTranscriptState(t, "b-not-due", time.Hour, transcriptStateFields("b-not-due", "closed", f.now.Add(time.Hour), 0, nil, nil))
	eligible := f.putTranscriptState(t, "z-eligible", time.Hour, transcriptStateFields("z-eligible", "closed", expired, 1, nil, nil))
	segment := f.putTranscriptSegment(t, "z-eligible", 1, "key-a", time.Hour)
	repaired := ""
	f.sweep.Admit = func(_ context.Context, row memorynodes.MemoryNode) bool {
		return !strings.Contains(row.ID, ":a-preserved-") || row.ID == repaired
	}
	cursorID := func() string {
		t.Helper()
		var id string
		require.NoError(t, f.db.QueryRowContext(ctx, `SELECT cursor_id FROM concept_retention_progress WHERE policy=?`, transcriptRetentionProgress).Scan(&id))
		return id
	}

	dry, err := f.sweep.Run(ctx, true)
	require.Error(t, err, "the preserved page is reported")
	require.Equal(t, pageSize, dry.Scanned)
	require.Zero(t, dry.Deleted)
	require.Zero(t, f.count(t, "concept_retention_progress"), "a dry run recorded progress")

	first, err := f.sweep.Run(ctx, false)
	require.Error(t, err, "the preserved page is reported")
	require.NotContains(t, err.Error(), "words")
	require.Contains(t, err.Error(), `"a-preserved-000"`, "a refused candidate names its room")
	require.Equal(t, pageSize, first.Scanned)
	require.Zero(t, first.Deleted)
	require.Equal(t, callsTranscriptStateConcept+":a-preserved-099", cursorID(), "the cursor passed the preserved page")

	replica := *f.sweep
	replica.DB = f.open()
	replica.GateDB = func() *sql.DB { return replica.DB.DB }
	second, err := replica.Run(ctx, false)
	require.NoError(t, err)
	require.Equal(t, 1, second.Scanned)
	require.Equal(t, 1, second.Eligible)
	require.Equal(t, 2, second.Deleted)
	require.Empty(t, f.versionsOf(t, eligible))
	require.Empty(t, f.versionsOf(t, segment))
	require.Equal(t, "", cursorID(), "a short page wraps the cursor")

	repaired = callsTranscriptStateConcept + ":a-preserved-000"
	third, err := f.sweep.Run(ctx, false)
	require.Error(t, err, "the other preserved transcripts still fail their admission")
	require.Equal(t, pageSize, third.Scanned)
	require.Equal(t, 1, third.Deleted)
	require.Empty(t, f.versionsOf(t, repaired))
	require.Len(t, f.versionsOf(t, notDue), 1, "a transcript before its deadline is never a candidate")
}

// The builtin is the per-minute pass's and nobody else's: a person, a cluster owner, the
// retention sweep's own principal, an actor merely carrying the automation's id, another
// automation, a pack's automation of the same name and the automation without internal
// origin are all refused before anything is read. The engine's deliverCallTranscripts
// automation purges, under the real concepts and the real row admission, and only the
// transcript of the site it names.
func TestCallTranscriptPurgeIsRefusedToOtherCallers(t *testing.T) {
	f := transcriptRetentionFixture(t)
	_, err := memql.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	concepts := map[string]*memorynodes.Concept{}
	for _, name := range []string{callsTranscriptStateConcept, callsTranscriptSegmentConcept, callsTranscriptDeliveryConcept} {
		c, err := memorynodes.Get(name)
		require.NoError(t, err)
		require.Nil(t, c.Retention, "%s: the native purge owns its expiry", name)
		concepts[name] = c
	}
	room := "room-e7"
	f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "stopped", time.Time{}, 0, nil, []transcriptTestRemoval{{KeyID: "key-a", At: "2026-10-30T11:00:00Z", Through: 2}}))
	removed := f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour)
	kept := f.putTranscriptSegment(t, room, 2, "key-b", 2*time.Hour)
	integration := &Integration{context: memql.PluginContext{
		Concepts:          memorynodes.NewRegistry(concepts),
		BunDB:             func() *bun.DB { return f.db },
		GateDB:            func() *sql.DB { return f.db.DB },
		AdmitSourceRow:    memql.AdmitSourceRow,
		InvalidateConcept: func(string) {},
	}}
	args := map[string]any{"siteId": transcriptTestSite, "roomId": room}
	ctx := context.Background()
	internal := func(ac *auth.AccessContext) context.Context {
		return auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, ac))
	}
	before := f.count(t, "MemoryNodes")
	for name, caller := range map[string]context.Context{
		"no caller":                              auth.ContextWithInternalOrigin(ctx),
		"the site's owner":                       internal(&auth.AccessContext{UserId: transcriptTestOwner, Role: auth.RoleWriter}),
		"a cluster owner":                        internal(&auth.AccessContext{UserId: "operator-e7", Role: auth.RoleOwner}),
		"an actor carrying the automation's id":  internal(&auth.AccessContext{UserId: "system:automation:" + transcriptPurgeAutomation, Role: auth.RoleOwner, Synthetic: true}),
		"the retention sweep's principal":        internal(auth.MaintenanceActor(auth.AutomationOriginEngine, "retireDeclaredConceptVersions")),
		"another automation":                     internal(auth.AutomationActor(auth.AutomationOriginEngine, "reconcileCalls")),
		"a pack's automation of the same name":   internal(auth.AutomationActor(auth.AutomationOriginOther, transcriptPurgeAutomation)),
		"the automation without internal origin": auth.ContextWithClientOrigin(auth.ContextWithAccess(ctx, auth.AutomationActor(auth.AutomationOriginEngine, transcriptPurgeAutomation))),
	} {
		t.Run(name, func(t *testing.T) {
			nodes, err := integration.transcripts(caller, args, 0)
			require.Error(t, err, "%s purged a transcript", name)
			require.Empty(t, nodes)
		})
	}
	require.Equal(t, before, f.count(t, "MemoryNodes"), "a refused caller deleted a row")

	automation := internal(auth.AutomationActor(auth.AutomationOriginEngine, transcriptPurgeAutomation))
	_, err = integration.transcripts(automation, map[string]any{"siteId": "another-site", "roomId": room}, 0)
	require.Error(t, err, "a site the transcript does not name purged it")
	require.Equal(t, before, f.count(t, "MemoryNodes"))

	nodes, err := integration.transcripts(automation, args, 0)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	// M3 of the final engine review: a count and the state version the removals were read from,
	// never a Callkey -- the automation's run journal keeps every statement's result.
	versions := f.versionsOf(t, transcriptStateRowID(room))
	require.JSONEq(t, `{"purged":1,"stateVersion":"`+versions[len(versions)-1].UTC().Format(time.RFC3339Nano)+`"}`, string(nodes[0].Payload))
	for _, key := range []string{"key-a", "key-b"} {
		require.NotContains(t, string(nodes[0].Payload), key, "the purge's answer names a Callkey")
	}
	require.Empty(t, f.versionsOf(t, removed))
	require.Len(t, f.versionsOf(t, kept), 1)

	// A room with no transcript state (never transcribed) answers nothing purged and no version;
	// a state with nothing to purge answers the version it read
	// (TestCallTranscriptPurgeDeletesEveryVersionAtTheDeadline, before the deadline).
	nodes, err = integration.transcripts(automation, map[string]any{"siteId": transcriptTestSite, "roomId": "room-never-transcribed"}, 0)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.JSONEq(t, `{"purged":0,"stateVersion":""}`, string(nodes[0].Payload))
}

// The hourly retention automation's own handler, under the maintenance principal it runs as
// and the real concepts' row admission, deletes an expired transcript whole, its emailed copies'
// part receipts included.
func TestCallTranscriptScheduledSweepPurgesUnderTheRealAdmission(t *testing.T) {
	f := transcriptRetentionFixture(t)
	_, err := memql.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	concepts := map[string]*memorynodes.Concept{}
	for _, name := range []string{callsTranscriptStateConcept, callsTranscriptSegmentConcept, callsTranscriptDeliveryConcept, callsInvitationReceiptConcept} {
		c, err := memorynodes.Get(name)
		require.NoError(t, err)
		concepts[name] = c
	}
	room := "room-e7"
	ids := []string{
		f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", f.now.Add(-time.Second), 1, []string{"key-a"}, nil)),
		f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour),
		f.putTranscriptDelivery(t, room, "key-a", "sent", 2*time.Hour),
		f.putTranscriptReceipt(t, room, "key-a", 1, 2*time.Hour, "sent"),
	}
	integration := &Integration{context: memql.PluginContext{
		Concepts:          memorynodes.NewRegistry(concepts),
		BunDB:             func() *bun.DB { return f.db },
		GateDB:            func() *sql.DB { return f.db.DB },
		AdmitSourceRow:    memql.AdmitSourceRow,
		InvalidateConcept: func(string) {},
	}}
	scheduled := auth.ContextWithAccess(context.Background(), auth.MaintenanceActor(auth.AutomationOriginEngine, "retireDeclaredConceptVersions"))
	nodes, err := integration.sweep(scheduled, map[string]any{}, 0)
	require.NoError(t, err)
	require.Equal(t, 4, sweepReport(t, nodes).Deleted)
	for _, id := range ids {
		require.Empty(t, f.versionsOf(t, id))
	}
}

// What the purge cannot account for is kept and reported, with no content in the error. A
// check made before anything is deleted keeps the whole transcript; one made on a later row
// keeps that row and the state, which stays the index to whatever is left.
func TestCallTranscriptPurgePreservesWhatItCannotAccountFor(t *testing.T) {
	const room = "room-e7"
	type world struct {
		f                             *fixture
		state, seg, receipt, delivery []string
	}
	build := func(t *testing.T) world {
		f := transcriptRetentionFixture(t)
		w := world{f: f}
		w.state = append(w.state,
			f.putTranscriptState(t, room, 3*time.Hour, transcriptStateFields(room, "open", time.Time{}, 0, []string{"key-a"}, nil)),
			f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", f.now.Add(-time.Second), 2, []string{"key-a"}, nil)))
		w.seg = append(w.seg, f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour), f.putTranscriptSegment(t, room, 2, "key-b", 2*time.Hour))
		w.receipt = append(w.receipt, f.putTranscriptReceipt(t, room, "key-a", 1, 2*time.Hour, "sent"))
		w.delivery = append(w.delivery, f.putTranscriptDelivery(t, room, "key-a", "sent", 2*time.Hour))
		return w
	}
	// gone names the parts deleted before the purge reached what it could not account for;
	// every other part, and always the state, is kept.
	cases := map[string]struct {
		mutate func(t *testing.T, w world)
		site   string
		gone   []string
	}{
		"a segment past the recorded sequence": {
			mutate: func(t *testing.T, w world) { w.f.putTranscriptSegment(t, room, 3, "key-a", time.Minute) },
		},
		"a copy of a segment in the secret table": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptRow(t, "SecretMemoryNodes", callsTranscriptSegmentConcept, callrules.TranscriptSegmentID(room, 1), time.Minute, transcriptSegmentFields(room, 1, "key-a", "private-fixture-do-not-echo"))
			},
		},
		"a row of another call under a derived id": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptRow(t, "MemoryNodes", callsTranscriptSegmentConcept, callrules.TranscriptSegmentID(room, 2), time.Minute, transcriptSegmentFields("room-other", 2, "key-b", "private-fixture-do-not-echo"))
			},
		},
		"segment versions naming different speakers": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptRow(t, "MemoryNodes", callsTranscriptSegmentConcept, callrules.TranscriptSegmentID(room, 1), time.Minute, transcriptSegmentFields(room, 1, "key-b", "private-fixture-do-not-echo"))
			},
		},
		"a state naming another site than asked": {
			site: "another-site",
		},
		"a deletion date on a transcript that never closed": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptState(t, room, time.Minute, transcriptStateFields(room, "stopped", w.f.now.Add(-time.Second), 2, []string{"key-a"}, nil))
			},
		},
		"a delivery of another Callkey under a derived id": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptRow(t, "MemoryNodes", callsTranscriptDeliveryConcept, callrules.TranscriptDeliveryID(room, "key-a"), time.Minute, transcriptDeliveryFields(room, "key-z", "sent"))
			},
			gone: []string{"segments", "receipts"},
		},
		"an older state version naming another owner": {
			mutate: func(t *testing.T, w world) {
				_, err := w.f.db.ExecContext(context.Background(), `UPDATE "MemoryNodes" SET payload=jsonb_set(payload,'{ownerUserId}','"someone-else"') WHERE id=? AND "createdAt"=?`, w.state[0], w.f.now.Add(-3*time.Hour))
				require.NoError(t, err)
			},
			gone: []string{"segments", "receipts", "deliveries"},
		},
		// No copy has more parts than its budget window holds, so the purge derives receipts up to
		// that bound; a receipt past it would be one it never finds again once the state is gone.
		"a part receipt past the part bound": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptReceipt(t, room, "key-a", callrules.TranscriptMailPartLimit+1, time.Minute, "sent")
			},
		},
		"a part receipt of another call under a derived id": {
			mutate: func(t *testing.T, w world) {
				w.f.putTranscriptRow(t, "MemoryNodes", callsInvitationReceiptConcept, callrules.TranscriptPartReceiptID(room, "key-a", 1), time.Minute, transcriptReceiptFields("room-other", "sent"))
			},
			gone: []string{"segments"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := build(t)
			if tc.mutate != nil {
				tc.mutate(t, w)
			}
			site := transcriptTestSite
			if tc.site != "" {
				site = tc.site
			}
			var report Report
			removals, version, err := w.f.sweep.purgeCallTranscript(context.Background(), site, room, w.f.now, false, &report)
			require.Error(t, err)
			require.Contains(t, err.Error(), "records preserved")
			require.Contains(t, err.Error(), `"`+room+`"`, "the refusal names the room an operator traces it to")
			require.NotContains(t, err.Error(), "private-fixture-do-not-echo")
			require.NotContains(t, err.Error(), "words")
			require.Zero(t, removals)
			require.True(t, version.IsZero(), "a refused purge answers no version to mark from")
			for part, ids := range map[string][]string{"state": w.state, "segments": w.seg, "receipts": w.receipt, "deliveries": w.delivery} {
				for _, id := range ids {
					if slices.Contains(tc.gone, part) {
						require.Empty(t, w.f.versionsOf(t, id), "%s (%s) was accounted for and stays deleted", id, part)
					} else {
						require.NotEmpty(t, w.f.versionsOf(t, id), "%s (%s) was deleted although the purge could not account for it", id, part)
					}
				}
			}
		})
	}
}

// The purge takes the room's gate before it reads, so it waits for a publish, a removal or
// the close holding it, and deletes nothing meanwhile.
func TestCallTranscriptPurgeHoldsTheRoomGate(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	room := "room-e7"
	state := f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", f.now.Add(-time.Second), 1, nil, nil))
	segment := f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour)
	release, err := memql.AcquireWriteGate(ctx, f.db.DB, "calls.room."+room)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, _, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &Report{})
		done <- err
	}()
	select {
	case err := <-done:
		release()
		t.Fatalf("the purge ran while the room's gate was held: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.Len(t, f.versionsOf(t, state), 1)
	require.Len(t, f.versionsOf(t, segment), 1)
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the purge did not finish once the gate was released")
	}
	require.Empty(t, f.versionsOf(t, state))
	require.Empty(t, f.versionsOf(t, segment))
}

// A removal's scan takes the room's gate one batch of sequences at a time, never for the
// whole scan: a live call's publish, which waits only a few seconds for that gate, gets it
// between two batches.
func TestCallTranscriptRemovalTakesTheGateBatchByBatch(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	room := "room-e7"
	f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "open", time.Time{}, 0, nil, []transcriptTestRemoval{{KeyID: "key-a", At: "2026-10-30T11:00:00Z", Through: transcriptPurgeBatch + 1}}))
	first := f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour)
	second := f.putTranscriptSegment(t, room, transcriptPurgeBatch+1, "key-a", 2*time.Hour)
	var published atomic.Bool
	publish := make(chan error, 1)
	publishedBetween := false
	f.sweep.Admit = func(_ context.Context, row memorynodes.MemoryNode) bool {
		switch row.ID {
		case first:
			// A publish arrives while the first batch holds the gate, and queues for it.
			go func() {
				release, err := memql.AcquireWriteGate(ctx, f.db.DB, "calls.room."+room)
				if err == nil {
					published.Store(true)
					time.Sleep(50 * time.Millisecond)
					release()
				}
				publish <- err
			}()
			require.Eventually(t, func() bool {
				var waiting int
				err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&waiting)
				return err == nil && waiting > 0
			}, 3*time.Second, 10*time.Millisecond, "the publish never queued for the room's gate")
		case second:
			publishedBetween = published.Load()
		}
		return true
	}
	removals, _, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &Report{})
	require.NoError(t, err)
	require.Equal(t, 1, removals)
	require.NoError(t, <-publish)
	require.True(t, publishedBetween, "the publish waited for the whole scan instead of getting the gate between two batches")
	require.Empty(t, f.versionsOf(t, first))
	require.Empty(t, f.versionsOf(t, second))
}

// The hourly pass gives the transcripts at most a quarter of what is left of it: a purge
// interrupted when that share runs out leaves the rest of the pass to the declared @retention
// policies, and the interrupted transcript is the first the next pass examines.
func TestCallTranscriptSweepLeavesTheRestOfThePassToDeclaredRetention(t *testing.T) {
	f := transcriptRetentionFixture(t)
	declared := &memorynodes.Concept{Name: "v1:test:retained", Retention: &memorynodes.RetentionPolicy{TTL: time.Hour, Archive: "none"}}
	f.sweep.Concepts = memorynodes.NewRegistry(map[string]*memorynodes.Concept{
		callsTranscriptStateConcept:    {Name: callsTranscriptStateConcept},
		callsTranscriptSegmentConcept:  {Name: callsTranscriptSegmentConcept},
		callsTranscriptDeliveryConcept: {Name: callsTranscriptDeliveryConcept},
		declared.Name:                  declared,
	})
	f.concept = declared
	f.insert(t, "MemoryNodes", declared.Name+":expired", 2*time.Hour, `{"value":"old"}`)
	room := "room-e7"
	state := f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", f.now.Add(-time.Second), 1, nil, nil))
	segment := f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour)
	interrupted := false
	f.sweep.Admit = func(ctx context.Context, row memorynodes.MemoryNode) bool {
		if row.Concept == callsTranscriptSegmentConcept && !interrupted {
			interrupted = true
			<-ctx.Done() // the purge stalls inside a batch until its share of the pass runs out
		}
		return true
	}
	pass, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	report, err := f.sweep.Run(pass, false)
	require.Error(t, err, "the interrupted purge is reported")
	require.True(t, interrupted)
	require.Empty(t, f.versionsOf(t, declared.Name+":expired"), "a stalled transcript purge left the declared policy no time in the pass")
	require.Equal(t, 1, report.Deleted)
	require.Len(t, f.versionsOf(t, state), 1)
	require.Len(t, f.versionsOf(t, segment), 1)

	f.sweep.Admit = func(context.Context, memorynodes.MemoryNode) bool { return true }
	report, err = f.sweep.Run(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 1, report.Scanned, "the interrupted transcript is examined first")
	require.Equal(t, 2, report.Deleted)
	require.Empty(t, f.versionsOf(t, state))
	require.Empty(t, f.versionsOf(t, segment))
}

// Two replicas, each with its own connections and none of the other's state, asked to purge
// the same transcript at once take turns at the room's gate: one deletes it whole, the other
// then finds no state and does nothing, and neither fails.
func TestCallTranscriptPurgeOnTwoReplicasDeletesOnce(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	room := "room-e7"
	ids := []string{
		f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "closed", f.now.Add(-time.Second), 2, []string{"key-a"}, nil)),
		f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour),
		f.putTranscriptSegment(t, room, 2, "key-b", 2*time.Hour),
		f.putTranscriptDelivery(t, room, "key-a", "sent", 2*time.Hour),
	}
	replica := *f.sweep
	replica.DB = f.open()
	replica.GateDB = func() *sql.DB { return replica.DB.DB }
	replica.Invalidate = func(string) {}
	reports := make([]Report, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, s := range []*Sweeper{f.sweep, &replica} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = s.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &reports[i])
		}()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, 4, reports[0].Deleted+reports[1].Deleted, "the transcript was deleted once, whole")
	require.Equal(t, 1, reports[0].Eligible+reports[1].Eligible)
	for _, id := range ids {
		require.Empty(t, f.versionsOf(t, id))
	}
}

// A version that changes between the purge's read and its delete (another writer updating
// it in place) matches no fenced delete: the batch is kept whole and a later pass deletes it.
func TestCallTranscriptPurgeRefusesAVersionChangedUnderIt(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	room := "room-e7"
	f.putTranscriptState(t, room, time.Hour, transcriptStateFields(room, "stopped", time.Time{}, 0, nil, []transcriptTestRemoval{{KeyID: "key-a", At: "2026-10-30T11:00:00Z", Through: 2}}))
	first := f.putTranscriptSegment(t, room, 1, "key-a", 2*time.Hour)
	second := f.putTranscriptSegment(t, room, 2, "key-a", 2*time.Hour)
	changed := false
	f.sweep.Admit = func(_ context.Context, row memorynodes.MemoryNode) bool {
		if row.ID == second && !changed {
			changed = true
			_, err := f.db.ExecContext(context.Background(), `UPDATE "MemoryNodes" SET metadata='{"changed":true}' WHERE id=?`, row.ID)
			require.NoError(t, err)
		}
		return true
	}
	var report Report
	removals, _, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.ErrorContains(t, err, "snapshot changed")
	require.Zero(t, removals)
	require.Zero(t, report.Deleted)
	require.Len(t, f.versionsOf(t, first), 1, "an earlier delete of the batch was not rolled back")
	require.Len(t, f.versionsOf(t, second), 1)

	removals, _, err = f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.NoError(t, err)
	require.Equal(t, 1, removals)
	require.Empty(t, f.versionsOf(t, first))
	require.Empty(t, f.versionsOf(t, second))
}

// A state with more versions than one transaction takes is deleted in turns, oldest first,
// the newest last, and every version goes.
func TestCallTranscriptPurgeTakesALongStateInTurns(t *testing.T) {
	f := transcriptRetentionFixture(t)
	ctx := context.Background()
	room := "room-e7"
	versions := 2*transcriptPurgeBatch + 7
	var state string
	for i := range versions {
		fields := transcriptStateFields(room, "open", time.Time{}, 0, nil, nil)
		if i == versions-1 {
			fields = transcriptStateFields(room, "closed", f.now.Add(-time.Second), 0, nil, nil)
		}
		state = f.putTranscriptState(t, room, time.Duration(versions-i)*time.Minute, fields)
	}
	require.Len(t, f.versionsOf(t, state), versions)

	var report Report
	_, _, err := f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, true, &report)
	require.NoError(t, err)
	require.Equal(t, 1, report.Eligible)
	require.Len(t, f.versionsOf(t, state), versions, "a dry run deleted a version")

	report = Report{}
	_, _, err = f.sweep.purgeCallTranscript(ctx, transcriptTestSite, room, f.now, false, &report)
	require.NoError(t, err)
	require.Equal(t, versions, report.Deleted)
	require.Empty(t, f.versionsOf(t, state))
}
