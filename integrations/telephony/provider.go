// Package telephony defines provider-neutral phone, messaging, and number-porting operations.
package telephony

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	ErrUnavailable = errors.New("telephony: provider is unavailable")
	ErrNotFound    = errors.New("telephony: resource not found")
	ErrInvalid     = errors.New("telephony: invalid request")
	ErrConflict    = errors.New("telephony: operation conflict")
)

// UncertainError means the provider may have performed the external effect.
type UncertainError struct{ Err error }

func (e *UncertainError) Error() string { return "telephony: provider outcome is uncertain" }
func (e *UncertainError) Unwrap() error { return e.Err }
func Uncertain(err error) error {
	if err == nil {
		return nil
	}
	return &UncertainError{Err: err}
}
func IsUncertain(err error) bool {
	var target *UncertainError
	return errors.As(err, &target)
}

// ProviderError is a definitive provider response. Response details are not copied into logs.
type ProviderError struct {
	Operation string
	Status    int
	Code      string
	Retryable bool
}

func (e *ProviderError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("telephony: %s returned HTTP %d (%s)", e.Operation, e.Status, e.Code)
	}
	return fmt.Sprintf("telephony: %s returned HTTP %d", e.Operation, e.Status)
}

type NumberQuery struct {
	CountryCode string
	AreaCode    string
	Contains    string
	Type        string
	Limit       int
}

type Number struct {
	ProviderID         string
	OrderID            string
	E164               string
	Type               string
	CountryCode        string
	Region             string
	Status             string
	RequirementsStatus string
	MonthlyCostMicros  int64
	UpfrontCostMicros  int64
	Capabilities       []string
}

type NumberOrder struct {
	ID                 string
	Status             string
	RequirementsStatus string
	CustomerReference  string
	Number             Number
}

type MessageInput struct {
	NumberID       string
	From           string
	To             string
	Text           string
	MediaURLs      []string
	IdempotencyKey string
}

type Message struct {
	ProviderID   string
	NumberID     string
	Direction    string
	From         string
	To           string
	Kind         string
	Text         string
	MediaURLs    []string
	Status       string
	Parts        int
	CostMicros   int64
	CostKnown    bool
	AutoResponse string
	ReceivedAt   time.Time
	FinalizedAt  time.Time
}

type CallInput struct {
	NumberID    string
	From        string
	To          string
	RoomName    string
	OperationID string
	MaxDuration time.Duration
}

type Call struct {
	ProviderID string
	NumberID   string
	Direction  string
	From       string
	To         string
	RoomName   string
	Identity   string
	Status     string
	AnsweredAt time.Time
	EndedAt    time.Time
	CostMicros int64
	CostKnown  bool
}

type Portability struct {
	E164             string
	Portable         bool
	FastPortable     bool
	MessagingCapable bool
	Reason           string
}

type PortDetails struct {
	AccountHolder      string
	AuthorizedPerson   string
	AccountNumber      string
	PIN                string
	BillingPhoneNumber string
	StreetAddress      string
	ExtendedAddress    string
	Locality           string
	AdministrativeArea string
	PostalCode         string
	CountryCode        string
	LOADocumentID      string
	InvoiceDocumentID  string
}

type PortInput struct {
	E164               string
	CustomerRef        string
	ConnectionID       string
	MessagingProfileID string
	Details            PortDetails
	IdempotencyKey     string
}

type PortOrder struct {
	ProviderID        string
	CustomerReference string
	E164              string
	Status            string
	RequirementsMet   bool
	MessagingStatus   string
	Detail            string
	UpdatedAt         time.Time
}

type Provider interface {
	SearchNumbers(context.Context, NumberQuery) ([]Number, error)
	OrderNumber(context.Context, Number, string) (NumberOrder, error)
	NumberOrder(context.Context, string) (NumberOrder, error)
	NumberOrderByReference(context.Context, string) (NumberOrder, error)
	ConfigureNumber(context.Context, Number) (Number, error)
	NumberByAddress(context.Context, string) (Number, error)
	ReleaseNumber(context.Context, Number) error
	CheckPortability(context.Context, string) (Portability, error)
	CreatePortOrder(context.Context, PortInput) (PortOrder, error)
	UpdatePortOrder(context.Context, string, PortDetails) (PortOrder, error)
	SubmitPortOrder(context.Context, string) (PortOrder, error)
	PortOrder(context.Context, string) (PortOrder, error)
	PortOrderByReference(context.Context, string) (PortOrder, error)
	SendMessage(context.Context, MessageInput) (Message, error)
	Message(context.Context, string) (Message, error)
	StartCall(context.Context, CallInput) (Call, error)
	EndCall(context.Context, Call) error
	Call(context.Context, Call) (Call, error)
}

var (
	e164Pattern      = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	operationPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
)

func ValidE164(value string) bool        { return e164Pattern.MatchString(strings.TrimSpace(value)) }
func ValidOperationID(value string) bool { return operationPattern.MatchString(value) }
func ValidNumberType(value string) bool {
	switch value {
	case "", "local", "toll_free", "mobile", "national", "shared_cost":
		return true
	default:
		return false
	}
}
func ValidCountryCode(value string) bool {
	return len(value) == 2 && strings.ToUpper(value) == value && value[0] >= 'A' && value[0] <= 'Z' && value[1] >= 'A' && value[1] <= 'Z'
}
func ValidMediaURLs(values []string) bool {
	if len(values) > 5 {
		return false
	}
	seen := map[string]bool{}
	for _, value := range values {
		u, err := url.Parse(value)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(value) > 2048 || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func ValidateMessageInput(in MessageInput) error {
	switch {
	case !ValidE164(in.From), !ValidE164(in.To):
		return fmt.Errorf("%w: message addresses must use +E.164", ErrInvalid)
	case !ValidOperationID(in.IdempotencyKey):
		return fmt.Errorf("%w: invalid idempotency key", ErrInvalid)
	case !ValidMediaURLs(in.MediaURLs):
		return fmt.Errorf("%w: invalid media URLs", ErrInvalid)
	case len(in.MediaURLs) == 0 && (strings.TrimSpace(in.Text) == "" || len(in.Text) > 8000 || !utf8.ValidString(in.Text)):
		return fmt.Errorf("%w: SMS text is empty or too large", ErrInvalid)
	case len(in.MediaURLs) > 0 && len(in.Text) > 8000:
		return fmt.Errorf("%w: MMS text is too large", ErrInvalid)
	case EstimateMessageParts(in.Text) > 25 && len(in.MediaURLs) == 0:
		return fmt.Errorf("%w: SMS exceeds 25 parts", ErrInvalid)
	default:
		return nil
	}
}

// ParseDecimalMicros converts an exact decimal currency amount to integer micros.
func ParseDecimalMicros(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "-") {
		return 0, fmt.Errorf("%w: invalid decimal amount", ErrInvalid)
	}
	whole, fraction, found := strings.Cut(value, ".")
	if whole == "" || found && fraction == "" {
		return 0, fmt.Errorf("%w: invalid decimal amount", ErrInvalid)
	}
	for _, part := range []string{whole, fraction} {
		if part != "" && strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return 0, fmt.Errorf("%w: invalid decimal amount", ErrInvalid)
		}
	}
	if len(fraction) > 6 {
		if strings.Trim(fraction[6:], "0") != "" {
			return 0, fmt.Errorf("%w: amount has sub-micro precision", ErrInvalid)
		}
		fraction = fraction[:6]
	}
	fraction += strings.Repeat("0", 6-len(fraction))
	units, err := strconv.ParseInt(whole+fraction, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: amount is out of range", ErrInvalid)
	}
	return units, nil
}

var gsmBasic = map[rune]bool{}
var gsmExtended = map[rune]bool{'\f': true, '^': true, '{': true, '}': true, '\\': true, '[': true, ']': true, '~': true, '|': true, '€': true}

func init() {
	for _, r := range "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà" {
		gsmBasic[r] = true
	}
}

// EstimateMessageParts is the conservative pre-provider SMS reservation unit.
// Provider-returned parts and cost supersede this estimate after acceptance.
func EstimateMessageParts(text string) int {
	if text == "" {
		return 0
	}
	septets := 0
	for _, r := range text {
		switch {
		case gsmBasic[r]:
			septets++
		case gsmExtended[r]:
			septets += 2
		default:
			units := len(utf16.Encode([]rune(text)))
			if units <= 70 {
				return 1
			}
			return (units + 66) / 67
		}
	}
	if septets <= 160 {
		return 1
	}
	return (septets + 152) / 153
}
