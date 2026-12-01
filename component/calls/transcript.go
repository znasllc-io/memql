package calls

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Call transcripts (design record 2026-11-29-transcripts.md). This file holds the
// pure values: the limits every later task enforces and the deterministic row ids.
// The rows themselves are written by integrations/calls (transcript_store.go).
const (
	// TranscriptCloseDelay is how long after the call ends the transcript stays open
	// for late segments before the per-minute pass closes it and sends requested copies.
	TranscriptCloseDelay = 10 * time.Minute
	// TranscriptRetention is how long after the call a transcript is kept. The native
	// purge owns expiry; the concepts carry no @retention on purpose.
	TranscriptRetention = 30 * 24 * time.Hour
	// TranscriptSegmentLimit bounds the segments one call may save; TranscriptTextLimit
	// bounds their total text in bytes. A call that reaches either records a "limit" gap.
	TranscriptSegmentLimit = 10_000
	TranscriptTextLimit    = 524_288
	// TranscriptReaderLimit bounds the people who may read one call's transcript.
	TranscriptReaderLimit = 1_000
	// TranscriptReadPage is the segments one read returns.
	TranscriptReadPage = 200
	// TranscriptPauseThreshold is how long the media worker may leave a room uncovered, while
	// somebody in the call could be transcribed, before the transcript notes the time as a
	// "paused" gap; a shorter lapse is renewal jitter, not an outage (Task E5's pause rule,
	// integrations/calls transcript_capture.go).
	TranscriptPauseThreshold = 20 * time.Second
	// ProcessingSpeechGrace is how long after a speech track leaves the lease (its
	// speaker left, its publication vanished, or the call ended) the engine still
	// accepts that track's transcript publishes, so words already in flight are kept.
	// Muted microphones are not affected: in a transcribed call they stay in the lease.
	ProcessingSpeechGrace = 30 * time.Second
	// Email sending is bounded per site per minute and per day; a message is split into
	// parts of at most TranscriptMailPartBytes; an unsent copy is retried for
	// TranscriptMailRetryWindow (after 1, 2, 4 and 8 minutes, then every 15 minutes).
	TranscriptMailSiteMinute  = 30
	TranscriptMailSiteDay     = 1_000
	TranscriptMailPartBytes   = 196_608
	TranscriptMailRetryWindow = 24 * time.Hour
	// TranscriptMailPartLimit is the most parts one emailed copy can have. A copy's parts are
	// reserved together, in one minute's window of the site's transcript mail budget
	// (TranscriptMailSiteMinute), so a copy with more is never sent and no part receipt is
	// written past it (integrations/calls transcript_delivery.go refuses it first); the native
	// purge derives a copy's part receipts, TranscriptPartReceiptID, up to it (component/retention
	// calls_transcripts.go). The bounds on a call's text and names keep a copy far below it.
	TranscriptMailPartLimit = TranscriptMailSiteMinute
)

// TranscriptNoticeMaxRunes bounds an accepted transcript notice version, as the terms
// version a join accepts is bounded.
const TranscriptNoticeMaxRunes = 64

// ValidTranscriptNotice is the shape of an accepted transcript notice version: what a
// join's confirmation (Confirmation.Transcript) and an agent grant's declaration
// (DelegationRequest.TranscriptNotice) carry. Design section 2 and the plan ruling: the
// server checks the shape only -- non-empty, already trimmed, at most
// TranscriptNoticeMaxRunes runes, no control characters -- and records the version as
// sent, exactly as it treats the human terms version; the notice text itself is the
// client's copy, so an outdated client's version is accepted rather than pinned.
func ValidTranscriptNotice(v string) bool {
	return v != "" && strings.TrimSpace(v) == v && utf8.RuneCountInString(v) <= TranscriptNoticeMaxRunes && strings.IndexFunc(v, unicode.IsControl) < 0
}

// TranscriptGap marks time a reader should not take as silence. Kind is "paused",
// "stopped" or "limit"; From and To are RFC3339 times. A "stopped" or "limit" gap has no To:
// it runs to the end of the call (a stop is final, and past a bound nothing more is saved).
type TranscriptGap struct {
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to,omitempty"`
}

// TranscriptLine is one line of a rendered transcript: the segment's sequence, its
// RFC3339 time, the speaker's label and the words.
type TranscriptLine struct {
	Sequence int64  `json:"sequence"`
	At       string `json:"at"`
	Speaker  string `json:"speaker"`
	Text     string `json:"text"`
}

// transcriptDigestID derives a short row id from a purpose and its parts. Each part is
// length-prefixed so ("room-", "a-key") and ("room", "-a-key") cannot collide, and the
// purpose prefix keeps a segment id from ever equalling a delivery id. Letters and
// digits only: valid for ValidWorkflowID and as the short id of a row.
func transcriptDigestID(prefix string, parts ...string) string {
	h := sha256.New()
	h.Write([]byte("memql.calls.transcript.v1\x00" + prefix + "\x00"))
	for _, part := range parts {
		h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(part))))
		h.Write([]byte(part))
	}
	return prefix + hex.EncodeToString(h.Sum(nil))[:40]
}

// TranscriptSegmentID is the row id of one saved segment: a pure function of the room
// and the room's own sequence, so a retried save names the row it already wrote.
func TranscriptSegmentID(roomID string, sequence int64) string {
	return transcriptDigestID("tseg", roomID, strconv.FormatInt(sequence, 10))
}

// TranscriptDeliveryID is the row id of one reader's email delivery for one call.
func TranscriptDeliveryID(roomID, keyID string) string {
	return transcriptDigestID("tdel", roomID, keyID)
}

// TranscriptPartReceiptID is the receipt id (a v1:calls:invitationReceipt row) of one part, from
// 1, of a reader's emailed copy: the delivery id, "p" and the part number. It lives here because
// two packages derive it: integrations/calls writes a part's receipt under it before the provider
// is asked, and component/retention deletes every part's receipt at the transcript's deadline,
// for each Callkey on the state's email list and each part up to TranscriptMailPartLimit, since
// it cannot import the calls integration. "p" and not ":": the engine composes
// "<concept>:<id>" only for a bare id without a colon (memql resolveFullId), so a colon-joined
// key would be written and looked up under different ids. Letters and digits only, like the
// delivery id it extends.
func TranscriptPartReceiptID(roomID, keyID string, part int) string {
	return TranscriptDeliveryID(roomID, keyID) + "p" + strconv.Itoa(part)
}

// TranscriptCallStatus is a transcribed call's transcript as a seat in it is told, the
// session's `transcript` field (design sections 1 and 2): Status is "on" while the transcript
// is open and "stopped" once a host stopped it, StoppedAt (RFC 3339) saying when; a stop
// cannot be undone in the call. HistoryID is the seat's own Callkey's history entry for the
// call, which the history transcript actions take, so a page that leaves the call can still
// ask for the transcript by email.
type TranscriptCallStatus struct {
	Status    string `json:"status"`
	StoppedAt string `json:"stoppedAt,omitempty"`
	HistoryID string `json:"historyId"`
}
