package steps

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDeliverCallTranscriptsHandsEachPurgeOver runs the shipped deliverCallTranscripts
// automation (dsl/calls/automations.memql) through the corpus interpreter with the pass's and
// the purge's answers given: every transcript the pass answers is handed to the native purge,
// and the Callkeys the purge answers -- exactly those -- are marked for that transcript, in
// order; a pass with nothing to purge calls nothing else. It holds the recipe's shape only: the
// builtins' own gates and effects are tested where they live (integrations/calls
// transcript_delivery_db_test.go, component/retention calls_transcripts_db_test.go).
func TestDeliverCallTranscriptsHandsEachPurgeOver(t *testing.T) {
	sources := logicCorpusSources(t)
	arm := newAutomationArm(t, "calls-transcripts", func(f *corpusSource) string { return f.Bodies }, sources)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	run := func(answers map[string]any) logicRecord {
		require.NotNil(t, arm.byName["deliverCallTranscripts"])
		return arm.runWithBuiltinAnswers(automationFixture{Name: "deliverCallTranscripts"}, now, answers)
	}

	t.Run("each transcript purged, then exactly its answered Callkeys marked", func(t *testing.T) {
		record := run(map[string]any{
			"callsTranscriptsDeliver": map[string]any{"purges": []any{
				map[string]any{"siteId": "site-a", "roomId": "room-a"},
				map[string]any{"siteId": "site-b", "roomId": "room-b"},
			}},
			"callTranscriptPurge": map[string]any{"removalsPurged": []any{"key-1", "key-2"}},
		})
		require.False(t, record.Refused)
		require.Equal(t, []probeCall{
			{Kind: "builtin", Name: "callsTranscriptsDeliver", Args: map[string]any{}},
			{Kind: "builtin", Name: "callTranscriptPurge", Args: map[string]any{"siteId": "site-a", "roomId": "room-a"}},
			{Kind: "builtin", Name: "callsTranscriptPurged", Args: map[string]any{"siteId": "site-a", "roomId": "room-a", "keys": []any{"key-1", "key-2"}}},
			{Kind: "builtin", Name: "callTranscriptPurge", Args: map[string]any{"siteId": "site-b", "roomId": "room-b"}},
			{Kind: "builtin", Name: "callsTranscriptPurged", Args: map[string]any{"siteId": "site-b", "roomId": "room-b", "keys": []any{"key-1", "key-2"}}},
		}, record.Calls)
	})

	t.Run("a purge at the deadline answers nobody, and nobody is marked", func(t *testing.T) {
		record := run(map[string]any{
			"callsTranscriptsDeliver": map[string]any{"purges": []any{map[string]any{"siteId": "site-a", "roomId": "room-a"}}},
			"callTranscriptPurge":     map[string]any{"removalsPurged": []any{}},
		})
		require.False(t, record.Refused)
		require.Len(t, record.Calls, 3)
		require.Equal(t, map[string]any{"siteId": "site-a", "roomId": "room-a", "keys": []any{}}, record.Calls[2].Args)
	})

	t.Run("nothing to purge", func(t *testing.T) {
		record := run(map[string]any{"callsTranscriptsDeliver": map[string]any{"purges": []any{}}})
		require.False(t, record.Refused)
		require.Equal(t, []probeCall{{Kind: "builtin", Name: "callsTranscriptsDeliver", Args: map[string]any{}}}, record.Calls)
	})
}
