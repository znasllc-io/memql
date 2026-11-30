package calls

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/calls/providers"
)

// Ordinary hosting works on the 18+ declaration made at purchase. Only a
// blocked (under-18) result, a financial hold and a mode mismatch refuse it.

func TestUnverifiedAccountHostsOrdinaryCalls(t *testing.T) {
	cw, k, c := commerceFixture(t, "agecheck-unverified-host")
	if cw == nil {
		return
	}
	ctx := context.Background()
	out := commercePurchase(t, cw, k, "agecheck-buy-0001")
	require.NotEqual(t, "verified", out.Lifecycle.Adult.Status)
	require.True(t, out.Lifecycle.HostingAllowed)
	require.True(t, out.Account.CanHost)
	require.Empty(t, out.Lifecycle.BlockingReason)
	require.Equal(t, []string{"agents", "booking_pages", "family_calls", "sources"}, out.Lifecycle.AdultVerificationRequiredFor)
	// A second replica starts first, while the key has no call open, so only the
	// host check can refuse it.
	other := allowanceReplica(t, cw)
	other.commerce = func() CommerceConfig { return *c }
	q3 := meteredQuote(t, cw, k, 2, 30)
	start, err := other.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q3.QuoteID, IdempotencyKey: "agecheck-start-0002"})
	require.NoError(t, err)
	require.NotEmpty(t, start.Call.ID)
	q2 := meteredQuote(t, cw, k, 2, 30)
	_, err = cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Later", Start: cw.clock.Now().Add(time.Hour), Minutes: 30, QuoteID: q2.QuoteID, IdempotencyKey: "agecheck-schedule-0001"})
	require.NoError(t, err)
}

func TestHostCheckRefusesBlockedAndHeldAccounts(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-blocked")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commercePurchase(t, cw, k, "agecheck-buy-0001")
	begun := commerceBeginVerification(t, cw, k, "agecheck-verify-0001")
	blocked := commerceDo(t, cw, k, callrules.AccountRequest{Action: "mock_verification_complete", OperationID: begun.Lifecycle.Verification.ID, Outcome: "underage", TesterCode: testTesterCode})
	require.Equal(t, "blocked", blocked.Lifecycle.Adult.Status)
	require.False(t, blocked.Lifecycle.HostingAllowed)
	require.Equal(t, "age_requirement_not_met", blocked.Lifecycle.BlockingReason)
	q := meteredQuote(t, cw, k, 2, 60)
	_, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "agecheck-start-0001"})
	require.ErrorContains(t, err, "age_requirement_not_met")
}

func TestHostCheckRefusesHeldAccounts(t *testing.T) {
	cw2, k2, _ := commerceFixture(t, "agecheck-held")
	if cw2 == nil {
		return
	}
	ctx := context.Background()
	commercePurchase(t, cw2, k2, "agecheck-buy-0002")
	state, err := cw2.svc.store.commerceState(ctx, cw2.owner, cw2.site, k2.result.Account.AccountID)
	require.NoError(t, err)
	o := state.latest("checkout")
	refunded := providers.Checkout{ID: "cs_test_refund", AccountID: k2.result.Account.AccountID, OperationID: o.ID, AmountCents: o.AmountCents, Currency: "usd", Paid: true, PaymentID: "pi_refund", Refunded: true}
	require.NoError(t, cw2.svc.applyCommerceCheckout(ctx, cw2.ref, k2.result.Account.AccountID, o.ID, refunded))
	q2 := meteredQuote(t, cw2, k2, 2, 60)
	_, err = cw2.svc.Start(ctx, *k2.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q2.QuoteID, IdempotencyKey: "agecheck-start-0002"})
	require.ErrorContains(t, err, "payment_review_required")
}

func TestRecheckRequiredHostsOrdinaryCalls(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-recheck")
	if cw == nil {
		return
	}
	ctx := memql.ContextWithFreshRead(context.Background())
	commerceVerified(t, cw, k)
	key := k.result.Account.AccountID
	v, err := cw.svc.store.commerceState(ctx, cw.owner, cw.site, key)
	require.NoError(t, err)
	v.Adult.Status = "recheck_required"
	require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, v, cw.clock.Now()))
	q := meteredQuote(t, cw, k, 2, 60)
	start, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "agecheck-start-0001"})
	require.NoError(t, err)
	require.NotEmpty(t, start.Call.ID)
}

func TestNeverPaidAccountIsRefusedForFundingNotAge(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-never-paid")
	if cw == nil {
		return
	}
	ctx := context.Background()
	// A quote is available to a never-paid account; the host check then refuses.
	q := meteredQuote(t, cw, k, 2, 60)
	_, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "agecheck-start-0001"})
	require.Error(t, err)
	require.Equal(t, "funding_required", callrules.ReasonOf(err), "%v", err)
	_, err = cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Later", Start: cw.clock.Now().Add(time.Hour), Minutes: 30, QuoteID: q.QuoteID, IdempotencyKey: "agecheck-schedule-0001"})
	require.Error(t, err)
	require.Equal(t, "funding_required", callrules.ReasonOf(err), "%v", err)
	require.Empty(t, cw.media.rooms())
	require.Empty(t, cw.rowsOf(roomConcept))
	require.Empty(t, cw.rowsOf(scheduledCallConcept))
}

// A code-unlocked key has no commerce state: nothing may be placed for it
// before the refusal (no media room, no booking that could never open).
func TestCodeUnlockedKeyWithNoStateIsRefusedBeforeAnyEffect(t *testing.T) {
	cw, _, _ := commerceFixture(t, "agecheck-code-key")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host := cw.host()
	_, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: confirmed})
	require.Error(t, err)
	require.Equal(t, "funding_required", callrules.ReasonOf(err), "%v", err)
	_, err = cw.svc.Schedule(ctx, host, callrules.ScheduleRequest{Title: "Later", Start: cw.clock.Now().Add(time.Hour), Minutes: 30})
	require.Error(t, err)
	require.Equal(t, "funding_required", callrules.ReasonOf(err), "%v", err)
	require.Empty(t, cw.media.rooms())
	require.Empty(t, cw.rowsOf(roomConcept))
	require.Empty(t, cw.rowsOf(scheduledCallConcept))
}

// An unverified, paid host schedules a configured call and it opens, once by
// the host and once when the guest opens it first.
func TestUnverifiedHostScheduledCallOpensByHostAndByGuest(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-scheduled-open")
	if cw == nil {
		return
	}
	ctx := context.Background()
	out := commercePurchase(t, cw, k, "agecheck-buy-0001")
	require.NotEqual(t, "verified", out.Lifecycle.Adult.Status)
	book := func(k accountTestKey, title, nonce string) callrules.ScheduledCall {
		q := meteredQuote(t, cw, k, 2, 30)
		sc, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: title, Start: cw.clock.Now().Add(5 * time.Minute).Truncate(time.Second), Minutes: 30, QuoteID: q.QuoteID, IdempotencyKey: nonce})
		require.NoError(t, err)
		return sc
	}
	// Each host key holds one open room, so the guest-first case uses a second
	// unverified, paid key.
	k2 := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commercePurchase(t, cw, k2, "agecheck-buy-0002")
	byHost := book(k, "By host", "agecheck-schedule-0001")
	byGuest := book(k2, "By guest", "agecheck-schedule-0002")
	in, _, err := cw.joinBy(callrules.JoinBody{HostToken: byHost.HostToken, Name: "Host"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, in.Outcome)
	require.NotContains(t, in.Reason, "adult_verification_required")
	cw.bookingRoom(byHost.ID)
	opened, _, err := cw.joinBy(callrules.JoinBody{Token: byGuest.GuestToken})
	require.NoError(t, err)
	require.NotContains(t, opened.Reason, "adult_verification_required")
	require.Equal(t, callrules.OutcomeWait, opened.Outcome)
	cw.bookingRoom(byGuest.ID)
}
