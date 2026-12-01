package calls

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/calls/providers"
)

func TestTranscriptionTalkersParsesDecimals(t *testing.T) {
	get := func(v string) func(string) string {
		return func(name string) string {
			require.Equal(t, EnvTranscriptionTalkers, name)
			return v
		}
	}
	for in, want := range map[string]int{"16.5": 1650, "": 0, "  ": 0, "0": 0, "16": 1600, "0.05": 5, "3.25": 325, " 2 ": 200} {
		got, err := TranscriptionTalkersFromEnv(get(in))
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"-1", "16.555", "abc", ".5", "5.", "1e3", "+4", "1000001", "99999999999999999999"} {
		_, err := TranscriptionTalkersFromEnv(get(in))
		require.Error(t, err, in)
		require.Contains(t, err.Error(), EnvTranscriptionTalkers)
	}
}

func TestCapacityTakesTheLowerOfSeatsAndEnvelope(t *testing.T) {
	on := CommerceConfig{Mode: providers.Mock, MaxParticipants: 40, MaxOpenCalls: 12}
	require.Equal(t, callrules.Capacity{Seats: 40, Calls: 12, TalkLoad: 1650}, capacityFrom(160, 1650, on))
	// An envelope larger than the seats never raises them.
	big := on
	big.MaxParticipants = 500
	require.Equal(t, 160, capacityFrom(160, 0, big).Seats)
	// Commerce off: the seats stand alone and calls are unlimited (0).
	off := CommerceConfig{Mode: providers.Disabled, MaxParticipants: 40, MaxOpenCalls: 12}
	require.Equal(t, callrules.Capacity{Seats: 160}, capacityFrom(160, 0, off))
}

func TestPolicyNearTermBounds(t *testing.T) {
	require.Equal(t, 14*24*time.Hour, policyFromValues(nil).CapacityNearTerm)
	require.Equal(t, 30*24*time.Hour, policyFromValues(map[string]int{"capacityNearTermDays": 30}).CapacityNearTerm)
	var f policyField
	for _, c := range policyFields {
		if c.name == "capacityNearTermDays" {
			f = c
		}
	}
	require.Equal(t, "capacityNearTermDays", f.name)
	require.False(t, f.seconds)
	require.Equal(t, 0, f.min)
	require.Equal(t, 60, f.max, "61 days is outside the bounds handlePolicySet enforces")
	require.Equal(t, 14, f.get(callrules.DefaultPolicy()))
}
