package calls

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const PhoneRateVersion = "preview-phone-2026-12-06-v1"

const (
	phoneNumberMonthlyCents = 200
	phoneCallMinuteCents    = 2
	phoneSMSPartCents       = 1
	phoneMMSPartCents       = 5
	PhoneMaxCallMinutes     = 30
	PhoneMaxMessageBytes    = 8000
	PhoneMaxMediaItems      = 5
)

type PhoneLimits struct {
	RateVersion        string `json:"rateVersion"`
	NumberMonthlyCents int64  `json:"numberMonthlyCents"`
	CallMinuteCents    int64  `json:"callMinuteCents"`
	SMSPartCents       int64  `json:"smsPartCents"`
	MMSPartCents       int64  `json:"mmsPartCents"`
	MaxCallMinutes     int    `json:"maxCallMinutes"`
	MaxMessageBytes    int    `json:"maxMessageBytes"`
	MaxMediaItems      int    `json:"maxMediaItems"`
}

func CurrentPhoneLimits() PhoneLimits {
	return PhoneLimits{RateVersion: PhoneRateVersion, NumberMonthlyCents: phoneNumberMonthlyCents, CallMinuteCents: phoneCallMinuteCents, SMSPartCents: phoneSMSPartCents, MMSPartCents: phoneMMSPartCents, MaxCallMinutes: PhoneMaxCallMinutes, MaxMessageBytes: PhoneMaxMessageBytes, MaxMediaItems: PhoneMaxMediaItems}
}

func PhoneNumberCharge(upfrontMicros int64) int64 {
	if upfrontMicros < 0 {
		return 0
	}
	return phoneNumberMonthlyCents + (upfrontMicros+9_999)/10_000
}
func PhoneCallReservation(maxMinutes int) int64 {
	if maxMinutes <= 0 {
		maxMinutes = PhoneMaxCallMinutes
	}
	if maxMinutes > PhoneMaxCallMinutes {
		return 0
	}
	return int64(maxMinutes) * phoneCallMinuteCents
}
func PhoneCallCharge(durationSeconds int64) int64 {
	if durationSeconds <= 0 {
		return 0
	}
	return (durationSeconds + 59) / 60 * phoneCallMinuteCents
}
func PhoneMessageCharge(kind string, parts int) int64 {
	if parts <= 0 {
		return 0
	}
	if kind == "MMS" {
		return int64(parts) * phoneMMSPartCents
	}
	if kind == "SMS" {
		return int64(parts) * phoneSMSPartCents
	}
	return 0
}

type PhoneNumber struct {
	ID                 string    `json:"id"`
	ProviderID         string    `json:"providerId,omitempty"`
	OrderID            string    `json:"orderId,omitempty"`
	Provider           string    `json:"provider"`
	E164               string    `json:"e164"`
	Type               string    `json:"type"`
	CountryCode        string    `json:"countryCode"`
	Region             string    `json:"region,omitempty"`
	Status             string    `json:"status"`
	RequirementsStatus string    `json:"requirementsStatus,omitempty"`
	Capabilities       []string  `json:"capabilities"`
	MonthlyCostMicros  int64     `json:"monthlyCostMicros"`
	UpfrontCostMicros  int64     `json:"upfrontCostMicros"`
	ChargeCents        int64     `json:"chargeCents"`
	ChargedCents       int64     `json:"chargedCents"`
	NextChargeAt       time.Time `json:"nextChargeAt,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
	Error              string    `json:"error,omitempty"`
}

type PhoneMessage struct {
	ID                 string    `json:"id"`
	ProviderID         string    `json:"providerId,omitempty"`
	NumberID           string    `json:"numberId"`
	Direction          string    `json:"direction"`
	From               string    `json:"from"`
	To                 string    `json:"to"`
	Kind               string    `json:"kind"`
	Text               string    `json:"text"`
	MediaURLs          []string  `json:"mediaUrls,omitempty"`
	Status             string    `json:"status"`
	Parts              int       `json:"parts"`
	ChargedCents       int64     `json:"chargedCents"`
	ProviderCostMicros int64     `json:"providerCostMicros,omitempty"`
	ProviderCostKnown  bool      `json:"providerCostKnown"`
	AutoResponse       string    `json:"autoResponse,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
	FinalizedAt        time.Time `json:"finalizedAt,omitempty"`
	Error              string    `json:"error,omitempty"`
	DelegationID       string    `json:"-"`
}

type PhoneCall struct {
	ID                 string    `json:"id"`
	ProviderID         string    `json:"providerId,omitempty"`
	NumberID           string    `json:"numberId"`
	Direction          string    `json:"direction"`
	From               string    `json:"from"`
	To                 string    `json:"to"`
	Status             string    `json:"status"`
	RoomName           string    `json:"roomName,omitempty"`
	MediaServerID      string    `json:"mediaServerId,omitempty"`
	Identity           string    `json:"-"`
	ReservedCents      int64     `json:"reservedCents"`
	ChargedCents       int64     `json:"chargedCents"`
	ProviderCostMicros int64     `json:"providerCostMicros,omitempty"`
	ProviderCostKnown  bool      `json:"providerCostKnown"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
	AnsweredAt         time.Time `json:"answeredAt,omitempty"`
	EndedAt            time.Time `json:"endedAt,omitempty"`
	Error              string    `json:"error,omitempty"`
	DelegationID       string    `json:"-"`
}

type PhoneMedia struct {
	URL         string `json:"url"`
	Pass        string `json:"pass"`
	Identity    string `json:"identity"`
	RoomName    string `json:"roomName"`
	ExpiresInMs int64  `json:"expiresInMs"`
}

type PhonePortability struct {
	E164             string `json:"e164"`
	Portable         bool   `json:"portable"`
	FastPortable     bool   `json:"fastPortable"`
	MessagingCapable bool   `json:"messagingCapable"`
	Reason           string `json:"reason,omitempty"`
}

type PhonePortDetails struct {
	AccountHolder      string `json:"accountHolder"`
	AuthorizedPerson   string `json:"authorizedPerson"`
	AccountNumber      string `json:"accountNumber"`
	PIN                string `json:"pin,omitempty"`
	BillingPhoneNumber string `json:"billingPhoneNumber,omitempty"`
	StreetAddress      string `json:"streetAddress"`
	ExtendedAddress    string `json:"extendedAddress,omitempty"`
	Locality           string `json:"locality"`
	AdministrativeArea string `json:"administrativeArea,omitempty"`
	PostalCode         string `json:"postalCode,omitempty"`
	CountryCode        string `json:"countryCode"`
	LOADocumentID      string `json:"loaDocumentId,omitempty"`
	InvoiceDocumentID  string `json:"invoiceDocumentId,omitempty"`
}

type PhonePort struct {
	ID              string    `json:"id"`
	ProviderID      string    `json:"providerId,omitempty"`
	E164            string    `json:"e164"`
	Status          string    `json:"status"`
	RequirementsMet bool      `json:"requirementsMet"`
	MessagingStatus string    `json:"messagingStatus,omitempty"`
	Detail          string    `json:"detail,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type PhoneConsent struct {
	E164      string    `json:"e164"`
	Status    string    `json:"status"`
	Source    string    `json:"source"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type PhoneRequest struct {
	Action         string            `json:"action"`
	AccountID      string            `json:"accountId"`
	NumberID       string            `json:"numberId,omitempty"`
	CallID         string            `json:"callId,omitempty"`
	PortID         string            `json:"portId,omitempty"`
	E164           string            `json:"e164,omitempty"`
	To             string            `json:"to,omitempty"`
	Text           string            `json:"text,omitempty"`
	MediaURLs      []string          `json:"mediaUrls,omitempty"`
	CountryCode    string            `json:"countryCode,omitempty"`
	AreaCode       string            `json:"areaCode,omitempty"`
	NumberType     string            `json:"numberType,omitempty"`
	Limit          int               `json:"limit,omitempty"`
	MaxMinutes     int               `json:"maxMinutes,omitempty"`
	IdempotencyKey string            `json:"idempotencyKey,omitempty"`
	Details        *PhonePortDetails `json:"details,omitempty"`
	ConsentStatus  string            `json:"consentStatus,omitempty"`
	Reason         string            `json:"reason,omitempty"`
}

type PhoneResult struct {
	Provider    string            `json:"provider"`
	Simulated   bool              `json:"simulated"`
	Limits      PhoneLimits       `json:"limits"`
	Numbers     []PhoneNumber     `json:"numbers"`
	Messages    []PhoneMessage    `json:"messages"`
	Calls       []PhoneCall       `json:"calls"`
	Ports       []PhonePort       `json:"ports"`
	Consents    []PhoneConsent    `json:"consents"`
	Available   []PhoneNumber     `json:"available,omitempty"`
	Number      *PhoneNumber      `json:"number,omitempty"`
	Message     *PhoneMessage     `json:"message,omitempty"`
	Call        *PhoneCall        `json:"call,omitempty"`
	Media       *PhoneMedia       `json:"media,omitempty"`
	Port        *PhonePort        `json:"port,omitempty"`
	Portability *PhonePortability `json:"portability,omitempty"`
	Consent     *PhoneConsent     `json:"consent,omitempty"`
}

var phoneAddressPattern = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

func ValidPhoneAddress(value string) bool {
	return phoneAddressPattern.MatchString(strings.TrimSpace(value))
}

func ValidPhoneText(value string) bool {
	return utf8.ValidString(value) && len(value) <= PhoneMaxMessageBytes && strings.IndexFunc(value, func(r rune) bool { return r == 0 }) < 0
}

// PhoneActionScope is the explicit grant each agent action needs. Empty is human-only.
func PhoneActionScope(action string) string {
	switch action {
	case "snapshot":
		return "phone_read"
	case "message_send":
		return "phone_message"
	case "call_start", "call_join", "call_end":
		return "phone_call"
	default:
		return ""
	}
}
