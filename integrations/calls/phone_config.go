package calls

import (
	"fmt"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/telephony"
)

const (
	EnvPhoneProvider                   = "MEMQL_CALLS_PHONE_PROVIDER"
	EnvPhoneTelnyxAPIKey               = "MEMQL_CALLS_PHONE_TELNYX_API_KEY"
	EnvPhoneTelnyxBaseURL              = "MEMQL_CALLS_PHONE_TELNYX_BASE_URL"
	EnvPhoneTelnyxConnectionID         = "MEMQL_CALLS_PHONE_TELNYX_CONNECTION_ID"
	EnvPhoneTelnyxMessagingProfileID   = "MEMQL_CALLS_PHONE_TELNYX_MESSAGING_PROFILE_ID"
	EnvPhoneMediaServerID              = "MEMQL_CALLS_PHONE_MEDIA_SERVER_ID"
	EnvPhoneSIPOutboundAddress         = "MEMQL_CALLS_PHONE_SIP_OUTBOUND_ADDRESS"
	EnvPhoneSIPOutboundUsername        = "MEMQL_CALLS_PHONE_SIP_OUTBOUND_USERNAME"
	EnvPhoneSIPOutboundPassword        = "MEMQL_CALLS_PHONE_SIP_OUTBOUND_PASSWORD"
	EnvPhoneSIPInboundAllowedAddresses = "MEMQL_CALLS_PHONE_SIP_INBOUND_ALLOWED_ADDRESSES"
	EnvPhoneSIPInboundUsername         = "MEMQL_CALLS_PHONE_SIP_INBOUND_USERNAME"
	EnvPhoneSIPInboundPassword         = "MEMQL_CALLS_PHONE_SIP_INBOUND_PASSWORD"
)

func PhoneEnvNames() []string {
	return []string{EnvPhoneProvider, EnvPhoneTelnyxAPIKey, EnvPhoneTelnyxBaseURL, EnvPhoneTelnyxConnectionID, EnvPhoneTelnyxMessagingProfileID, EnvPhoneMediaServerID, EnvPhoneSIPOutboundAddress, EnvPhoneSIPOutboundUsername, EnvPhoneSIPOutboundPassword, EnvPhoneSIPInboundAllowedAddresses, EnvPhoneSIPInboundUsername, EnvPhoneSIPInboundPassword}
}

func PhoneProviderFromEnv(getenv func(string) string, media MediaConfig, mediaPresent bool) (PhoneSettings, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	providerName := strings.ToLower(get(EnvPhoneProvider))
	if providerName == "" {
		for _, name := range PhoneEnvNames()[1:] {
			if get(name) != "" {
				return PhoneSettings{}, fmt.Errorf("calls: %s must be set when another phone setting is present", EnvPhoneProvider)
			}
		}
		return PhoneSettings{}, nil
	}
	settings := PhoneSettings{Name: providerName, MediaServerID: get(EnvPhoneMediaServerID)}
	if settings.MediaServerID == "" {
		settings.MediaServerID = BootstrapMediaServerID
	}
	if providerName == "fake" {
		settings.Provider = telephony.NewFakeProvider()
		settings.Simulated = true
		return settings, nil
	}
	if providerName != "telnyx" {
		return PhoneSettings{}, fmt.Errorf("calls: %s must be fake or telnyx", EnvPhoneProvider)
	}
	if !mediaPresent {
		return PhoneSettings{}, fmt.Errorf("calls: Telnyx phone service needs the complete calls media configuration")
	}
	for _, name := range []string{EnvPhoneTelnyxAPIKey, EnvPhoneTelnyxConnectionID, EnvPhoneTelnyxMessagingProfileID, EnvPhoneSIPOutboundAddress} {
		if get(name) == "" {
			return PhoneSettings{}, fmt.Errorf("calls: Telnyx phone service needs %s", name)
		}
	}
	sip, err := telephony.NewLiveKitSIP(telephony.SIPConfig{
		APIURL: media.APIURL, APIKey: media.APIKey, APISecret: media.APISecret,
		OutboundAddress: get(EnvPhoneSIPOutboundAddress), OutboundAuthUsername: get(EnvPhoneSIPOutboundUsername), OutboundAuthPassword: get(EnvPhoneSIPOutboundPassword),
		InboundAllowedAddresses: splitPhoneAddresses(get(EnvPhoneSIPInboundAllowedAddresses)), InboundAuthUsername: get(EnvPhoneSIPInboundUsername), InboundAuthPassword: get(EnvPhoneSIPInboundPassword),
		MaxCallDuration: time.Duration(callrules.PhoneMaxCallMinutes) * time.Minute,
	})
	if err != nil {
		return PhoneSettings{}, err
	}
	provider, err := telephony.NewTelnyxProvider(telephony.TelnyxConfig{APIKey: get(EnvPhoneTelnyxAPIKey), BaseURL: get(EnvPhoneTelnyxBaseURL), ConnectionID: get(EnvPhoneTelnyxConnectionID), MessagingProfileID: get(EnvPhoneTelnyxMessagingProfileID), Calls: sip})
	if err != nil {
		return PhoneSettings{}, err
	}
	settings.Provider = provider
	return settings, nil
}

func splitPhoneAddresses(raw string) []string {
	out := []string{}
	for _, value := range strings.Split(raw, ",") {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}
