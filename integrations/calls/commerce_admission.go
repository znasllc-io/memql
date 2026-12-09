package calls

import (
	"context"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/calls/providers"
)

// commerceStateChecked is the part of both account checks that does not differ:
// with commerce off it answers (nil, false, nil); otherwise it reads the account's
// state fresh (so every replica answers the same) and, when there is one, refuses
// a provider-mode mismatch, a financial hold and a blocked (under-18) result.
// A nil state with a nil error means the account has none; each caller says what
// that costs.
func (s *Service) commerceStateChecked(ctx context.Context, site callrules.SiteRef, keyID string) (*commerceState, bool, error) {
	c := s.commerceConfig(site.SiteID)
	if !c.enabled() {
		return nil, false, nil
	}
	v, err := s.store.commerceState(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, site.SiteID, keyID)
	if err != nil || v == nil {
		return nil, true, err
	}
	if err = v.validateMode(c); err != nil {
		return nil, true, err
	}
	if v.FinancialHold {
		return nil, true, accountRefusal("payment_review_required")
	}
	if v.Adult.Status == "blocked" {
		return nil, true, accountRefusal("age_requirement_not_met")
	}
	return v, true, nil
}

// commerceAdultAllowed asks for the COMPLETED age check (agents, booking pages,
// family calls, sources): no state or no verified evidence is
// adult_verification_required.
func (s *Service) commerceAdultAllowed(ctx context.Context, site callrules.SiteRef, keyID string) error {
	v, on, err := s.commerceStateChecked(ctx, site, keyID)
	if err != nil || !on {
		return err
	}
	if v == nil || v.Adult.Status != "verified" || v.Adult.VerifiedAt == nil || v.AdultReference == "" {
		return accountRefusal("adult_verification_required")
	}
	return nil
}

// commerceHostAllowed is the check for ordinary hosting: starting, scheduling
// and opening a call. Hosting works on the host's 18+ declaration, made with
// every purchase and again at every start and join (checkJoiner), so an account
// that has not completed the age check (or whose proof needs a recheck) may
// host. A blocked (under-18) result, a financial hold and a provider-mode
// mismatch refuse it. An account with no commerce state has never paid, so it is
// refused funding_required BEFORE any media room or booking is written (a
// code-unlocked key and a host invitation's unfunded guest key have no state and
// must stop here, as they did under the old gate).
func (s *Service) commerceHostAllowed(ctx context.Context, site callrules.SiteRef, keyID string) error {
	v, on, err := s.commerceStateChecked(ctx, site, keyID)
	if err != nil || !on {
		return err
	}
	if v == nil {
		return accountRefusal("funding_required")
	}
	return nil
}

// commerceCapacity is called while the GLOBAL admission gate is held, together
// with the account gate. The existing room's final insert is the reservation;
// unfinished/uncertain provider operations retain their whole maximum cost.
// Historical calls conservatively consume their full quote until accounting
// reconciliation can prove a smaller business cost. We prefer closing admission
// to estimating missing costs from optimistic revenue.
//
// IT DECIDES MONEY ONLY: the call budget, the verification budget and the business
// reserve. How many calls may be open and how many people may be in them is the capacity
// ledger's (capacity.go capacityOn reads MaxOpenCalls and MaxParticipants into the pool's
// calls and seats), decided over the time a call holds rather than over the rooms open
// now, so a start beyond them waits in line or is offered other times instead of being
// refused call_capacity (capacity_open.go).
func (s *Service) commerceCapacity(ctx context.Context, c CommerceConfig, verificationCost, callCost, incomingCents int64) error {
	if err := c.admission(s.now()); err != nil {
		return err
	}
	states, err := s.store.commerceAll(memql.ContextWithFreshRead(ctx))
	if err != nil {
		return err
	}
	var verificationTotal int64
	liability := (incomingCents*c.FulfillmentReserveBPS + 9999) / 10000
	pending := 0
	for _, v := range states {
		if v.Mode != c.Mode {
			continue
		}
		_, reserved, spent := v.verificationCosts()
		verificationTotal += reserved + spent
		for _, o := range v.Operations {
			// In mock mode only a tester's result finishes a checkout, so one a
			// stranger starts and abandons holds nothing; its room is checked when a
			// password-checked successful payment applies (completeMockCommerce).
			if c.Mode == providers.Mock && o.Kind == "checkout" && paymentPending(o.Status) {
				continue
			}
			if o.Kind != "verification" && paymentPending(o.Status) {
				liability += (o.AmountCents*c.FulfillmentReserveBPS + 9999) / 10000
			}
			// A checkout holds no age check (credit never needs one), so a stored
			// checkout's CostCents/CapacityUntil, written by an older engine, are
			// ignored: neither its cost nor a pending slot is counted.
			if o.Kind == "verification" && verificationPending(o.Status) {
				pending++
			}
		}
		liability += (v.PaidCents*c.FulfillmentReserveBPS + 9999) / 10000
	}
	if verificationCost > 0 && (pending >= c.MaxPendingVerifications || verificationTotal > c.VerificationBudgetCents-verificationCost || verificationTotal > c.ProviderCreditCents-verificationCost) {
		return accountRefusal("verification_capacity")
	}
	rooms, err := s.store.commerceRooms(ctx)
	if err != nil {
		return err
	}
	var callTotal int64
	for _, r := range rooms {
		if r.open() && (r.FundingMode != usageMeteredMode || r.FundingMaxPeople < 1 || r.UsageConfig == "" || r.UsageReservedCents <= 0) {
			return accountRefusal("unmetered_commitment")
		}
		if r.FundingMode == usageMeteredMode && r.UsageReservedCents > 0 {
			callTotal += (r.UsageReservedCents*c.FulfillmentReserveBPS + 9999) / 10000
		}
	}
	if callCost > 0 && callTotal > c.CallBudgetCents-callCost {
		return accountRefusal("call_capacity")
	}
	if c.AvailableCashCents-c.ProtectedCents-c.FixedCents-liability-verificationTotal-callTotal < verificationCost+callCost {
		return accountRefusal("business_reserve")
	}
	return nil
}
func (s *Service) commerceOpeningAllowed(ctx context.Context, site callrules.SiteRef, keyID string, cfg *callrules.CallConfiguration) error {
	c := s.commerceConfig(site.SiteID)
	if cfg != nil {
		if err := s.familyConfigurationAllowed(ctx, site, keyID, *cfg); err != nil {
			return err
		}
	}
	if !c.enabled() {
		return nil
	}
	// Opening a configured call is ordinary hosting: the host check, not the
	// completed age check.
	if err := s.commerceHostAllowed(ctx, site, keyID); err != nil {
		return err
	}
	if cfg == nil {
		return accountRefusal("configured_call_required")
	}
	// Resource sharing exists only to start external sources, and the whole call
	// is charged for it, so it keeps the completed age check. It is judged at
	// opening too, and funds are reserved then: a booking made while verified is
	// refused here once the payer has fallen to recheck_required, whoever opens it.
	if cfg.Resources {
		if err := s.commerceAdultAllowed(ctx, site, keyID); err != nil {
			return err
		}
	}
	cost := (callrules.PreviewReservation(*cfg)*c.FulfillmentReserveBPS + 9999) / 10000
	return s.commerceCapacity(ctx, c, 0, cost, 0)
}
func (s *Service) commerceRegistrationAllowed(ctx context.Context, siteID string) error {
	c := s.commerceConfig(siteID)
	if !c.enabled() {
		return nil
	}
	if err := c.admission(s.now()); err != nil {
		return err
	}
	count, err := s.store.commerceAccountCount(memql.ContextWithFreshRead(ctx))
	if err != nil {
		return err
	}
	if count >= c.MaxAccounts {
		return accountRefusal("registration_capacity")
	}
	// Registering or claiming an account needs no age check, so it reserves
	// none. A closed admission window (asked above and again in
	// commerceCapacity), the account cap, an open unmetered commitment and the
	// business reserve still refuse it.
	return s.commerceCapacity(ctx, c, 0, 0, 0)
}
func commerceSnapshot(v *commerceState, c CommerceConfig, canHost bool) *callrules.AccountLifecycle {
	out := &callrules.AccountLifecycle{Mode: string(c.Mode), Adult: v.Adult, MinimumTopUpCents: 1000, SavedPaymentMethod: v.CustomerID != "" && v.PaymentMethodID != ""}
	out.VerificationAttempts, out.VerificationReservedCents, out.VerificationSpentCents = v.verificationCosts()
	if o := v.latest("checkout"); o != nil {
		out.Checkout = &callrules.CheckoutState{ID: o.ID, Status: o.Status, URL: o.URL, AmountCents: o.AmountCents}
	}
	if o := v.latest("verification"); o != nil {
		out.Verification = &callrules.VerificationState{ID: o.ID, Status: o.Status, URL: o.URL}
	}
	// Ordinary hosting works on the 18+ declaration: a held or blocked
	// (under-18) account refuses, an unchecked one does not. What needs the
	// completed check is listed for the client instead of blocking hosting.
	out.AdultVerificationRequiredFor = append([]string(nil), callrules.AdultVerificationActions...)
	out.HostingAllowed = canHost && !v.FinancialHold && v.Adult.Status != "blocked"
	switch {
	case v.FinancialHold:
		out.BlockingReason = "payment_review_required"
	case v.Adult.Status == "blocked":
		out.BlockingReason = "age_requirement_not_met"
	case !canHost:
		out.BlockingReason = "funding_required"
	}
	return out
}
func (s *Service) commerceAccountSnapshot(ctx context.Context, site callrules.SiteRef, out *callrules.AccountResult, key *Key) error {
	c := s.commerceConfig(site.SiteID)
	if !c.enabled() {
		return nil
	}
	v, err := s.store.commerceState(ctx, site.OwnerUserID, site.AccountID, site.SiteID, key.ID)
	if err != nil {
		return err
	}
	if v == nil {
		v = newCommerceState(site.SiteID, key.ID, c.Mode)
	}
	out.Lifecycle = commerceSnapshot(v, c, out.Account.CanHost)
	out.Account.FundingMode = string(c.Mode)
	out.Capabilities.Payments = true
	if err = c.admission(s.now()); err != nil {
		out.Lifecycle.HostingAllowed = false
		out.Lifecycle.BlockingReason = callrules.ReasonOf(err)
	}
	if err = v.validateMode(c); err != nil {
		out.Lifecycle.HostingAllowed = false
		out.Lifecycle.BlockingReason = callrules.ReasonOf(err)
	}
	out.Account.CanHost = out.Lifecycle.HostingAllowed
	return nil
}

// noExpiry is intentional: age does not decrease. Fresh authentication and
// account continuity are checked independently; a revoked/disputed proof can
// be invalidated by the provider reconciliation path without a yearly fee.
func verifiedAdult(at time.Time) callrules.AdultEvidence {
	return callrules.AdultEvidence{Status: "verified", Provider: "didit", Method: "id_liveness_face_match", VerifiedAt: &at}
}
