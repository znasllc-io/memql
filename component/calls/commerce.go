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
	// AdultVerificationRequiredFor names what still needs the completed 18+
	// check, so a client can explain it at the point of use. Ordinary hosting
	// is not on the list: it works on the 18+ declaration made at purchase.
	AdultVerificationRequiredFor []string `json:"adultVerificationRequiredFor"`
}

// AdultVerificationActions is the closed set of things that need the completed
// age check (wire names, fixed by the age-check scope design).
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
