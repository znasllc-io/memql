package calls

import (
	"encoding/json"
	"time"
)

// AccountRequest is one bounded account ceremony or credential-management act.
// Credential is the browser's WebAuthn response, verified by the service.
type AccountRequest struct {
	Phone             *PhoneRequest  `json:"phone,omitempty"`
	Grant             string         `json:"grant,omitempty"`
	ExchangeVerifier  string         `json:"exchangeVerifier,omitempty"`
	SelectionID       string         `json:"selectionId,omitempty"`
	Report            *ReportRequest `json:"report,omitempty"`
	ParticipationMode string         `json:"participationMode,omitempty"`
	OperationID       string         `json:"operationId,omitempty"`
	Outcome           string         `json:"outcome,omitempty"`
	// TesterCode applies a simulated payment or age result in mock commerce mode:
	// a tester's access code for the site's calls-testers gate. Only the
	// mock_*_complete actions carry it; it is never stored or logged.
	TesterCode       string                `json:"testerCode,omitempty"`
	AdultDeclared    bool                  `json:"adultDeclared,omitempty"`
	TermsAccepted    bool                  `json:"termsAccepted,omitempty"`
	SaveMethod       bool                  `json:"saveMethod,omitempty"`
	ParticipantLimit int                   `json:"participantLimit,omitempty"`
	DurationMinutes  int                   `json:"durationMinutes,omitempty"`
	Insights         bool                  `json:"insights,omitempty"`
	Transcription    bool                  `json:"transcription,omitempty"`
	Resources        bool                  `json:"resources,omitempty"`
	Action           string                `json:"action"`
	Key              string                `json:"key,omitempty"`
	ChallengeID      string                `json:"challengeId,omitempty"`
	Credential       json.RawMessage       `json:"credential,omitempty"`
	CredentialID     string                `json:"credentialId,omitempty"`
	Settings         *AccountSettingsPatch `json:"settings,omitempty"`
	Label            string                `json:"label,omitempty"`
	AccountID        string                `json:"accountId,omitempty"`
	AmountCents      int64                 `json:"amountCents,omitempty"`
	Plan             string                `json:"plan,omitempty"`
	IdempotencyKey   string                `json:"idempotencyKey,omitempty"`
	// PrivateRoomID names a saved private room on quote_call, in place of a
	// configuration: the engine works the visit's configuration out from the room.
	PrivateRoomID string `json:"privateRoomId,omitempty"`
	Email         string `json:"email,omitempty"`
	Code          string `json:"code,omitempty"`
}

// A missing field preserves the current preference. An empty name clears it.
type AccountSettingsPatch struct {
	KeyDisplayName     *string `json:"keyDisplayName,omitempty"`
	DefaultDisplayName *string `json:"defaultDisplayName,omitempty"`
	HostLeaveDefault   *string `json:"hostLeaveDefault,omitempty"`
}

type AccountCapabilities struct {
	Phone      bool               `json:"phone"`
	Reports    ReportCapabilities `json:"reports"`
	FamilyMode string             `json:"familyMode,omitempty"`
	Resources  bool               `json:"resources"`
	Insights   bool               `json:"insights"`
	// Transcription: Insights is offered and the site's processing switch is on.
	Transcription bool `json:"transcription"`
	// PrivateRooms: the site's privateRooms switch is on and configured calls are
	// offered, so a signed-in Callkey can save a private room and open a visit of it.
	PrivateRooms      bool `json:"privateRooms"`
	CameraWatch       bool `json:"cameraWatch"`
	CallConfiguration bool `json:"callConfiguration"`
	Passkeys          bool `json:"passkeys"`
	RequirePasskeys   bool `json:"requirePasskeys"`
	Payments          bool `json:"payments"`
	SimulatedFunding  bool `json:"simulatedFunding"`
	UsagePreview      bool `json:"usagePreview"`
}

// AccountID is the durable calls key id, not a MemQL operator identity or the
// site's owning organization. A separate random handle identifies it to WebAuthn.
type AccountInfo struct {
	PlatformLinked      bool         `json:"platformLinked,omitempty"`
	PlatformSettingsURL string       `json:"platformSettingsUrl,omitempty"`
	HostLeaveDefault    string       `json:"hostLeaveDefault,omitempty"`
	AvailableCents      *int64       `json:"availableCents,omitempty"`
	ReservedCents       *int64       `json:"reservedCents,omitempty"`
	AccountID           string       `json:"accountId"`
	KeyID               string       `json:"keyId"`
	KeyDisplayName      string       `json:"keyDisplayName,omitempty"`
	DefaultDisplayName  string       `json:"defaultDisplayName,omitempty"`
	KeyLabel            string       `json:"keyLabel"`
	CreatedAt           time.Time    `json:"createdAt"`
	BalanceCents        *int64       `json:"balanceCents"`
	CredentialCount     int          `json:"credentialCount"`
	Unclaimed           bool         `json:"unclaimed"`
	Legacy              bool         `json:"legacy"`
	CanHost             bool         `json:"canHost"`
	FundingMode         string       `json:"fundingMode"`
	HostingMode         string       `json:"hostingMode,omitempty"`
	ActivePass          *AccountPass `json:"activePass,omitempty"`
}

// AccountPass is a simulated hosting entitlement. Its fixed grant comes from
// the server catalog; remaining room time is derived from authoritative rooms.
type AccountPass struct {
	ID                    string    `json:"id"`
	Plan                  string    `json:"plan"`
	ActivatedAt           time.Time `json:"activatedAt"`
	ExpiresAt             time.Time `json:"expiresAt"`
	TotalSeconds          int64     `json:"totalSeconds"`
	DailySeconds          int64     `json:"dailySeconds"`
	MaxPeople             int       `json:"maxPeople"`
	TotalRemainingSeconds int64     `json:"totalRemainingSeconds"`
	TodayRemainingSeconds int64     `json:"todayRemainingSeconds"`
	DailyResetsAt         time.Time `json:"dailyResetsAt"`
}

type FundingReceipt struct {
	ID             string    `json:"id"`
	IdempotencyKey string    `json:"idempotencyKey"`
	Kind           string    `json:"kind"`
	Status         string    `json:"status"`
	Simulated      bool      `json:"simulated"`
	CreditedCents  int64     `json:"creditedCents"`
	DebitedCents   int64     `json:"debitedCents"`
	BalanceCents   int64     `json:"balanceCents"`
	CreatedAt      time.Time `json:"createdAt"`
	Plan           string    `json:"plan,omitempty"`
}

type AccountCredential struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

type LinkedAccount struct {
	AccountID string `json:"accountId"`
	KeyLabel  string `json:"keyLabel"`
}

type AccountResult struct {
	Phone            *PhoneResult         `json:"phone,omitempty"`
	RequestID        string               `json:"requestId,omitempty"`
	ExchangeVerifier string               `json:"exchangeVerifier,omitempty"`
	OSURL            string               `json:"osUrl,omitempty"`
	SelectionID      string               `json:"selectionId,omitempty"`
	LinkedAccounts   []LinkedAccount      `json:"linkedAccounts,omitempty"`
	Report           *ReportResult        `json:"report,omitempty"`
	Lifecycle        *AccountLifecycle    `json:"lifecycle,omitempty"`
	Quote            *CallQuote           `json:"quote,omitempty"`
	Authenticated    bool                 `json:"authenticated"`
	Capabilities     AccountCapabilities  `json:"capabilities"`
	Account          *AccountInfo         `json:"account,omitempty"`
	Credentials      []AccountCredential  `json:"credentials"`
	Key              string               `json:"key,omitempty"`
	ChallengeID      string               `json:"challengeId,omitempty"`
	ExpiresAt        *time.Time           `json:"expiresAt,omitempty"`
	CreationOptions  json.RawMessage      `json:"creationOptions,omitempty"`
	RequestOptions   json.RawMessage      `json:"requestOptions,omitempty"`
	Session          *Session             `json:"-"`
	ClearSession     bool                 `json:"-"`
	Receipt          *FundingReceipt      `json:"receipt,omitempty"`
	Replayed         bool                 `json:"replayed"`
	ReportAddress    *CameraReportAddress `json:"reportAddress,omitempty"`
}
