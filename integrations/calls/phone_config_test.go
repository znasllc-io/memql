package calls

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhoneProviderConfigurationIsOptInAndComplete(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"unset": {},
		"fake":  {EnvPhoneProvider: " FAKE ", EnvPhoneMediaServerID: "media-a"},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := PhoneProviderFromEnv(func(key string) string { return values[key] }, MediaConfig{}, false)
			require.NoError(t, err)
			if name == "unset" {
				require.Nil(t, settings.Provider)
				return
			}
			require.NotNil(t, settings.Provider)
			require.True(t, settings.Simulated)
			require.Equal(t, "fake", settings.Name)
			require.Equal(t, "media-a", settings.MediaServerID)
		})
	}
	for name, values := range map[string]map[string]string{
		"other credential without provider": {EnvPhoneTelnyxAPIKey: "not-a-live-key"},
		"unknown provider":                  {EnvPhoneProvider: "other"},
		"telnyx without media":              {EnvPhoneProvider: "telnyx"},
		"incomplete telnyx":                 {EnvPhoneProvider: "telnyx", EnvPhoneTelnyxAPIKey: "test"},
		"bad SIP source":                    {EnvPhoneProvider: "telnyx", EnvPhoneTelnyxAPIKey: "test", EnvPhoneTelnyxConnectionID: "voice", EnvPhoneTelnyxMessagingProfileID: "message", EnvPhoneSIPOutboundAddress: "sip.example.test", EnvPhoneSIPInboundAllowedAddresses: "not-an-address"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := PhoneProviderFromEnv(func(key string) string { return values[key] }, testMediaConfig(), name != "telnyx without media")
			require.Error(t, err)
		})
	}
}

func TestPhoneTelnyxConfigurationBuildsWithoutDialing(t *testing.T) {
	values := map[string]string{
		EnvPhoneProvider: "telnyx", EnvPhoneTelnyxAPIKey: "test-only", EnvPhoneTelnyxConnectionID: "voice", EnvPhoneTelnyxMessagingProfileID: "messages",
		EnvPhoneSIPOutboundAddress: "sip.example.test", EnvPhoneSIPInboundAllowedAddresses: "192.0.2.10, 2001:db8::/32",
	}
	settings, err := PhoneProviderFromEnv(func(key string) string { return values[key] }, testMediaConfig(), true)
	require.NoError(t, err)
	require.NotNil(t, settings.Provider)
	require.Equal(t, "telnyx", settings.Name)
	require.False(t, settings.Simulated)
	require.Equal(t, BootstrapMediaServerID, settings.MediaServerID)
}
