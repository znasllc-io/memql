package calls

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// transcript_end_call_speech_db_test.go -- M6 of the final engine review: speech the media worker
// drains after End call is kept. End call deletes the media room, and the worker publishes what it
// had already heard under its final lease within the grace the engine keeps after the end
// (processingEndGrace, design record 2026-11-29-transcripts.md section 9 and ruling 122). That
// speech must be saved, counted by the close and carried by the readers' copies; local acceptance
// step 5 checks the same by hand. TestSpeechJustBeforeTheEndIsKept (processing_capture_db_test.go)
// asserts only that such a publish is accepted, so a change that skipped the save for an ended
// room would pass it while the last sentence before End call vanished from History and mail.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a failure.

// TestSpeechAfterEndCallIsSavedAndSent: the host ends the call while the guest is still speaking,
// and 25 seconds later the worker publishes the guest's last words under the final lease. They are
// saved at the next receive sequence as the guest's, the close records that sequence as the
// transcript's last, and the guest's emailed copy carries the line.
func TestSpeechAfterEndCallIsSavedAndSent(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	cw := c.cw
	c.ask(t, c.guest, "guest-last-words@example.test")
	cw.clock.Advance(5 * time.Second)
	require.NoError(t, cw.act(c.host, callrules.HostEnd, ""))
	cw.clock.Advance(25 * time.Second)
	out, err := publishUnder(cw.svc, cw, c.lease, spoken(c.lease, leasedTrack(t, c.lease, "TR_guest_mic"), 0, 16000))
	requirePublished(t, out, err, "words in flight at End call")

	segment := segmentAt(t, cw, c.room, 2)
	require.NotNil(t, segment, "the guest's last words are saved, at the next receive sequence")
	require.Equal(t, c.guest.KeyID, segment.SpeakerKeyID, "as the guest's")

	cw.clock.Advance(callrules.TranscriptCloseDelay)
	c.pass(t, c.svc)
	st := mustTranscriptState(t, cw, c.room)
	require.Equal(t, "closed", st.Status)
	require.EqualValues(t, 2, st.LastSequence, "the close counts the segment saved after the end")
	sent := c.sent()
	require.Len(t, sent, 1)
	require.Equal(t, "guest-last-words@example.test", sent[0].To)
	require.Contains(t, sent[0].TextBody, "Guest: Words between 0 and 16000\n", "the guest's copy carries the line said as the call ended")
}
