package calls

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// transcript_capture_test.go -- the pure rules of saving a transcript (Task E5; the database
// half is transcript_publish_db_test.go): when the next segment takes a sequence, and how
// gaps are noted.

// TestTranscriptTakeStopsAtEitherBound: a segment takes the next receive sequence and adds its
// bytes, unless it would pass the call's segment or text bound; from then on nothing more is
// saved, even a segment small enough to fit, and the moment the bound was reached is kept.
func TestTranscriptTakeStopsAtEitherBound(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	r := &processingRateState{}
	seq, limited := r.takeTranscript(0, t0)
	require.Zero(t, seq, "a publication that saves nothing takes no sequence")
	require.False(t, limited)
	seq, limited = r.takeTranscript(10, t0)
	require.EqualValues(t, 1, seq)
	require.False(t, limited)
	seq, _ = r.takeTranscript(20, t0)
	require.EqualValues(t, 2, seq)
	require.EqualValues(t, 30, r.TranscriptBytes)

	bytes := &processingRateState{TranscriptSequence: 7, TranscriptBytes: callrules.TranscriptTextLimit - 5}
	seq, limited = bytes.takeTranscript(6, t0)
	require.Zero(t, seq, "six more bytes would pass the text bound")
	require.True(t, limited)
	require.True(t, t0.Equal(bytes.TranscriptLimitAt))
	require.EqualValues(t, 7, bytes.TranscriptSequence)
	seq, limited = bytes.takeTranscript(1, t0.Add(time.Minute))
	require.Zero(t, seq, "past the bound nothing more is saved, even a segment that would fit")
	require.True(t, limited)
	require.True(t, t0.Equal(bytes.TranscriptLimitAt), "the moment is recorded once")

	full := &processingRateState{TranscriptSequence: callrules.TranscriptSegmentLimit - 1}
	seq, limited = full.takeTranscript(1, t0)
	require.EqualValues(t, callrules.TranscriptSegmentLimit, seq, "the last segment the bound allows")
	require.False(t, limited)
	seq, limited = full.takeTranscript(1, t0)
	require.Zero(t, seq)
	require.True(t, limited)
}

// TestTranscriptGapsAreNotedOnceAndBounded: a stop and a reached bound are each noted once;
// a pause that overlaps the last one extends it (a retried note), a pause is never noted
// after a stop or past the bound, and past 100 gaps a new pause merges into the last one.
func TestTranscriptGapsAreNotedOnceAndBounded(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	at := func(s int) string { return transcriptStamp(t0.Add(time.Duration(s) * time.Second)) }
	paused := func(from, to int) callrules.TranscriptGap {
		return callrules.TranscriptGap{Kind: "paused", From: at(from), To: at(to)}
	}

	st := &transcriptState{Status: "open"}
	require.True(t, addTranscriptGap(st, paused(0, 40)))
	require.True(t, addTranscriptGap(st, paused(0, 41)), "a retried note extends the gap rather than adding one")
	require.Len(t, st.Gaps, 1)
	require.Equal(t, at(41), st.Gaps[0].To)
	require.False(t, addTranscriptGap(st, paused(10, 30)), "a pause inside the last one changes nothing")
	require.Len(t, st.Gaps, 1)
	require.True(t, addTranscriptGap(st, paused(100, 140)))
	require.Len(t, st.Gaps, 2)

	limit := callrules.TranscriptGap{Kind: "limit", From: at(200)}
	require.True(t, addTranscriptGap(st, limit))
	require.False(t, addTranscriptGap(st, callrules.TranscriptGap{Kind: "limit", From: at(300)}), "the bound is reached once")
	require.False(t, addTranscriptGap(st, paused(400, 440)), "past the bound nothing is saved, so no pause is noted")
	require.Len(t, st.Gaps, 3)

	stopped := &transcriptState{Status: "stopped"}
	require.True(t, addTranscriptGap(stopped, callrules.TranscriptGap{Kind: "stopped", From: at(10)}))
	require.False(t, addTranscriptGap(stopped, callrules.TranscriptGap{Kind: "stopped", From: at(20)}), "a stop is final")
	require.False(t, addTranscriptGap(stopped, paused(30, 70)), "nothing is transcribed after a stop")
	require.Len(t, stopped.Gaps, 1)
	require.False(t, addTranscriptGap(&transcriptState{Status: "closed"}, paused(0, 40)), "a closed transcript takes no gap")

	many := &transcriptState{Status: "open"}
	for n := 0; n < transcriptGapLimit; n++ {
		require.True(t, addTranscriptGap(many, paused(100*n, 100*n+30)), fmt.Sprint(n))
	}
	require.True(t, addTranscriptGap(many, paused(100*transcriptGapLimit, 100*transcriptGapLimit+30)))
	require.Len(t, many.Gaps, transcriptGapLimit, "past 100 gaps a pause merges into the last")
	last := many.Gaps[transcriptGapLimit-1]
	require.Equal(t, at(100*(transcriptGapLimit-1)), last.From)
	require.Equal(t, at(100*transcriptGapLimit+30), last.To)
	require.True(t, addTranscriptGap(many, callrules.TranscriptGap{Kind: "limit", From: at(100*transcriptGapLimit + 50)}), "a bound is still noted past 100 gaps")
	require.Len(t, many.Gaps, transcriptGapLimit+1)
}
