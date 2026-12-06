package memql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAskTurnWorkTitleProjectsTheSavedGoal(t *testing.T) {
	turn := AskTurn{Prompt: "Carry on, and can you do another check?", Routed: &AskRouting{Statement: "Create a work item named Fleet inventory check. Report the number online."}}
	run := map[string]any{}
	require.Equal(t, "Fleet inventory check", askTurnWorkTitle(run, turn))
	run["classification"] = map[string]any{"workTitle": "Registered machines"}
	require.Equal(t, "Fleet inventory check", askTurnWorkTitle(run, turn))
	turn.Routed = nil
	require.Equal(t, "Registered machines", askTurnWorkTitle(run, turn))
	run["title"] = "Remaining machines"
	require.Equal(t, "Remaining machines", askTurnWorkTitle(run, turn))
}

func TestAskConversationTitlePreservesCustomNamesAndRecoversLegacyDefaults(t *testing.T) {
	const statement = "Create a work item named Fleet inventory check. Count the registered machines and report which ones are online."
	turn := AskTurn{Prompt: statement, RunID: "run"}
	turns := askTranscript{Turns: []AskTurn{turn}}
	require.Equal(t, "Fleet inventory check", askConversationTitle(statement[:80], turns))
	require.Equal(t, "My December work", askConversationTitle("My December work", turns))
	turns.Turns[0] = AskTurn{Prompt: "Please inspect the release. Report failing stages.", RunID: "run", WorkTitle: "Release pipeline failures"}
	require.Equal(t, "Release pipeline failures", askConversationTitle("Inspect the release", turns))
}
