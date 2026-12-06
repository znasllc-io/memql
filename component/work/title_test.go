package work

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestDisplayTitle(t *testing.T) {
	const named = "Create a work item named Fleet inventory check. Use the MemQL work harness and the live Fleet inventory for my workspace. Count the registered machines."
	for _, tc := range []struct{ statement, revised, classified, want string }{
		{named, "", "", "Fleet inventory check"},
		{named, "", "Inventory the fleet", "Fleet inventory check"},
		{named, "Fleet inventory after rollout", "Inventory the fleet", "Fleet inventory after rollout"},
		{"Please call this work “Release v2.1. Audit” and gather the evidence.", "", "", "Release v2.1. Audit"},
		{"Can you please check why the integration tests failed? Use the latest run.", "", "", "Check why the integration tests failed"},
		{"Start a new task to count online Fleet machines. Report the count.", "", "", "Count online Fleet machines"},
		{"Find the file named release.toml. Report its size.", "", "Release manifest size", "Release manifest size"},
		{"Inspect v2.1 of release.toml. Report changes.", "", "", "Inspect v2.1 of release.toml"},
		{"检查机群容量。列出可用空间。", "", "", "检查机群容量"},
		{"Please review the failure. Check the logs.", "", "Please review the failure. Check the logs.", "Review the failure"},
		{"", "", "", "Work"},
	} {
		require.Equal(t, tc.want, DisplayTitle(tc.statement, tc.revised, tc.classified))
	}
	const long = "Please review the release pipeline using the latest run and report the reason for every test failure."
	require.Equal(t, "Review the release pipeline", DisplayTitle(long, "", long[:80]))
	require.Equal(t, "Review the release pipeline", DisplayTitle(long, "", long[:70]+"…"))
	for _, statement := range []string{strings.Repeat("équipe ", 30), strings.Repeat("界", 85)} {
		got := DisplayTitle(statement, "", "")
		require.LessOrEqual(t, utf8.RuneCountInString(got), 64)
		require.True(t, utf8.ValidString(got))
		require.False(t, strings.HasSuffix(got, "…"))
	}
}
