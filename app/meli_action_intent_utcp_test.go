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
	for _, wording := range []string{
		"Remove the circles", "No checkmarks or dividers", "No icons",
		"Keep the cards and just highlight the selected one",
		"Show a bare check beside the selected option",
		"Use icons alongside the labels", "Hide the empty circles",
		"Highlight the selected card without checkboxes", "Use the sun and moon icons beside their labels",
	} {
		require.True(t, assessMeliLayoutIntent(wording, c).eligible, wording)
	}
	require.Empty(t, assessMeliLayoutIntent("Remove the circles", c).signals)
	require.Empty(t, assessMeliLayoutIntent("Hide the icons", c).signals)
	for _, wording := range []string{"Use icon-only segments", "Show only icons with the selected label beneath", "Use icons without labels", "Show icons instead of labels",
		"Use just the device, sun and moon icons in the toggle and show the selected name below.",
		"Use only the symbols for the device, sun, and moon and put the name underneath"} {
		require.False(t, assessMeliLayoutIntent(wording, c).eligible, wording)
		withIcons := c
		withIcons.IconOnlySegments = true
		require.True(t, assessMeliLayoutIntent(wording, withIcons).eligible, wording)
	}
	actions := c
	actions.Selectable, actions.Segmented = false, false
	for _, wording := range []string{"Show my device", "Show the moon forecast", "Show my device and use moon icons", "Use a rocket icon"} {
		require.False(t, assessMeliLayoutIntent(wording, actions).eligible, wording)
	}
	require.False(t, assessMeliLayoutIntent("Show checkmarks", actions).eligible)
	require.True(t, assessMeliLayoutIntent("Show icons", actions).eligible)
	actions.ChoiceIcons = false
	require.False(t, assessMeliLayoutIntent("Show icons", actions).eligible)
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

func TestMeliLayoutBoundWorkspacePlacement(t *testing.T) {
	c := settingsGenerationRequest().Context
	c.Segmented, c.IconOnlySegments = true, true
	for _, note := range []string{
		"Show Appearance as an icon-only toggle. Keep Workspace as a separate action.",
		"Display Workspace settings in its own section",
		"Keep Workspace as a separate section",
	} {
		require.True(t, assessMeliLayoutIntent(note, c).eligible, note)
	}
	// Even a view that happens to be called Workspace cannot authorize a
	// request for its records or a change to the destination.
	c.View = "Workspace Settings"
	for _, note := range []string{
		"Use a grid and read the workspace", "Open Workspace as a separate action in the grid",
		"Keep Workspace as a separate action and read its records", "Change the workspace and show cards",
		"Keep Workspace as a separate section. Disconnect an external connection",
		"Show Appearance as an icon-only toggle and write to this workspace",
		"Show an unrelated token as a separate action in the grid",
	} {
		require.False(t, assessMeliLayoutIntent(note, c).eligible, note)
	}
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
