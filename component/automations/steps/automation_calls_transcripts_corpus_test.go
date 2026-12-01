package steps

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDeliverCallTranscriptsHandsEachPurgeOver runs the shipped deliverCallTranscripts
// automation (dsl/calls/automations.memql) through the corpus interpreter with the pass's and
// the purge's answers given: every transcript the pass answers is handed to the native purge,
// and when the purge purged a removal, the state version it answers -- never a Callkey (M3 of the
// final engine review) -- is handed to the mark for that transcript, in order; a purge that purged
// nothing marks nothing, and a pass with nothing to purge calls nothing else. It holds the recipe's
// shape only: the builtins' own gates and effects are tested where they live (integrations/calls
// transcript_delivery_db_test.go, component/retention calls_transcripts_db_test.go).
func TestDeliverCallTranscriptsHandsEachPurgeOver(t *testing.T) {
	sources := logicCorpusSources(t)
	arm := newAutomationArm(t, "calls-transcripts", func(f *corpusSource) string { return f.Bodies }, sources)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	run := func(answers map[string]any) logicRecord {
		require.NotNil(t, arm.byName["deliverCallTranscripts"])
		return arm.runWithBuiltinAnswers(automationFixture{Name: "deliverCallTranscripts"}, now, answers)
	}
	const version = "2026-12-01T00:00:00.000001Z"

	t.Run("each transcript purged, then marked from the state version the purge read", func(t *testing.T) {
		record := run(map[string]any{
			"callsTranscriptsDeliver": map[string]any{"purges": []any{
				map[string]any{"siteId": "site-a", "roomId": "room-a"},
				map[string]any{"siteId": "site-b", "roomId": "room-b"},
			}},
			"callTranscriptPurge": map[string]any{"purged": 2, "stateVersion": version},
		})
		require.False(t, record.Refused)
		require.Equal(t, []probeCall{
			{Kind: "builtin", Name: "callsTranscriptsDeliver", Args: map[string]any{}},
			{Kind: "builtin", Name: "callTranscriptPurge", Args: map[string]any{"siteId": "site-a", "roomId": "room-a"}},
			{Kind: "builtin", Name: "callsTranscriptPurged", Args: map[string]any{"siteId": "site-a", "roomId": "room-a", "stateVersion": version}},
			{Kind: "builtin", Name: "callTranscriptPurge", Args: map[string]any{"siteId": "site-b", "roomId": "room-b"}},
			{Kind: "builtin", Name: "callsTranscriptPurged", Args: map[string]any{"siteId": "site-b", "roomId": "room-b", "stateVersion": version}},
		}, record.Calls)
	})

	t.Run("a purge that purged no removal, or deleted the transcript at its deadline, marks nothing", func(t *testing.T) {
		record := run(map[string]any{
			"callsTranscriptsDeliver": map[string]any{"purges": []any{map[string]any{"siteId": "site-a", "roomId": "room-a"}}},
			"callTranscriptPurge":     map[string]any{"purged": 0, "stateVersion": ""},
		})
		require.False(t, record.Refused)
		require.Equal(t, []probeCall{
			{Kind: "builtin", Name: "callsTranscriptsDeliver", Args: map[string]any{}},
			{Kind: "builtin", Name: "callTranscriptPurge", Args: map[string]any{"siteId": "site-a", "roomId": "room-a"}},
		}, record.Calls)
	})

	t.Run("nothing to purge", func(t *testing.T) {
		record := run(map[string]any{"callsTranscriptsDeliver": map[string]any{"purges": []any{}}})
		require.False(t, record.Refused)
		require.Equal(t, []probeCall{{Kind: "builtin", Name: "callsTranscriptsDeliver", Args: map[string]any{}}}, record.Calls)
	})
}
