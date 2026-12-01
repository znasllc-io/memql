package calls

import "time"

// AccountLifecycle contains only the reusable age result and bounded effect
// references. Identity documents, selfies, birth dates and payment credentials
// never belong in this visitor projection.
type AccountLifecycle struct {
	Mode                      string             `json:"mode"`
	Adult                     AdultEvidence      `json:"adult"`
	Checkout                  *CheckoutState     `json:"checkout,omitempty"`
	Verification              *VerificationState `json:"verification,omitempty"`
	VerificationAttempts      int                `json:"verificationAttempts"`
	VerificationReservedCents int64              `json:"verificationReservedCents"`
	VerificationSpentCents    int64              `json:"verificationSpentCents"`
	HostingAllowed            bool               `json:"hostingAllowed"`
	BlockingReason            string             `json:"blockingReason,omitempty"`
	MinimumTopUpCents         int64              `json:"minimumTopUpCents"`
	SavedPaymentMethod        bool               `json:"savedPaymentMethod"`
	// AdultVerificationRequiredFor names the kinds of action that need the
	// completed age check (the adult verification), so a client can explain the
	// check where an action needs it. It is the same closed set for every
	// account (AdultVerificationActions), whatever that account's own state;
	// Adult says whether this account has passed the check. Ordinary hosting is
	// not on it: starting, scheduling and opening a call work on the host's 18+
	// declaration, made with every purchase and again at every start and join.
	AdultVerificationRequiredFor []string `json:"adultVerificationRequiredFor"`
}

// AdultVerificationActions is the closed set of kinds of action that need the
// completed age check, as wire names (memql-callkey
// docs/design/2026-11-29-age-check-scope.md). A skill whose effective
// requiresAdultVerification is set needs it too; its definition says so
// (WorkflowNeedsAdultVerification).
var AdultVerificationActions = []string{"agents", "booking_pages", "family_calls", "sources"}

type AdultEvidence struct {
	Status     string     `json:"status"`
	Provider   string     `json:"provider"`
	Method     string     `json:"method,omitempty"`
	VerifiedAt *time.Time `json:"verifiedAt,omitempty"`
}
type CheckoutState struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	URL         string `json:"url,omitempty"`
	AmountCents int64  `json:"amountCents"`
}
type VerificationState struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	URL    string `json:"url,omitempty"`
}
