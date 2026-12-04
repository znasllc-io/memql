//go:build utcp

package app

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestMeliLayoutActionAssessment(t *testing.T) {
	c := settingsGenerationRequest().Context
	c.Segmented = true
	for _, text := range []string{defaultMeliLayoutInstruction, "Can we try a list instead?", "Please bring back the grid", "Use a segmented control.", "Make this easier to scan.", "Regenerate this view as a grid", "Give these settings a little more room to breathe, please."} {
		ok, reply := assessMeliLayoutRequest(text, c)
		require.True(t, ok, text)
		require.NotEmpty(t, reply)
	}
	for _, text := range []string{"What is tomorrow’s weather?", "asdfghjkl", "Show these in a grid and order lunch.", "Never mind.", "Don't generate a different layout.", "Show metrics.", "Open another account.", "Create a new record.", "What’s new?", "Try a grid. 今日の天気は？"} {
		ok, reply := assessMeliLayoutRequest(text, c)
		require.False(t, ok, text)
		require.NotEmpty(t, reply)
	}
	c.Pagination = true
	ok, _ := assessMeliLayoutRequest("Show 4 items per page", c)
	require.True(t, ok)
	ok, _ = assessMeliLayoutRequest("Show 40 items per page", c)
	require.False(t, ok)
	require.Empty(t, assessMeliLayoutIntent("Try a list instead of a grid.", c).signals)
	c.Segmented = false
	ok, _ = assessMeliLayoutRequest("Use a segmented control", c)
	require.False(t, ok)
}

func TestMeliLayoutPreferenceGuidance(t *testing.T) {
	q := settingsGenerationRequest()
	q.usage = []meliUsageCount{{"action.dislike", "records", 9}, {"action.like", "segmented", 7}, {"request.grid", "", 3}}
	require.Contains(t, meliClarification(q.Context, q.usage, "fallback"), "Use a grid.")
	messages, _ := meliLayoutPrompt(q, nil, nil)
	require.Contains(t, messages[1].Content, `"signal":"request.grid"`)
	require.Contains(t, messages[0].Content, "authorized actions")
	q.Context.Many, q.Context.Choices = false, false
	require.Equal(t, "fallback", meliClarification(q.Context, q.usage, "fallback"))
	require.False(t, strings.Contains(messages[1].Content, "owner_id"))
}
