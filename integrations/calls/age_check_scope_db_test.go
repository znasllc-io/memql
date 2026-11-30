package calls

import (
	"context"
	"strings"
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

// commerceRecheck leaves the key's proof needing a fresh check, the way the
// store write in TestRecheckRequiredHostsOrdinaryCalls does.
func commerceRecheck(t *testing.T, cw *callWorld, k accountTestKey) {
	t.Helper()
	ctx := memql.ContextWithFreshRead(context.Background())
	v, err := cw.svc.store.commerceState(ctx, cw.owner, cw.site, k.result.Account.AccountID)
	require.NoError(t, err)
	require.NotNil(t, v)
	v.Adult.Status = "recheck_required"
	require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, v, cw.clock.Now()))
}

func requireAdultRefused(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, "adult_verification_required", callrules.ReasonOf(err), "%v", err)
}

// A call booked through a public page brings a stranger to the host, so its
// opening keeps the completed age check.
func TestPublicBookingOpeningKeepsTheAgeCheck(t *testing.T) {
	cw, k, commerce := commerceFixture(t, "agecheck-public-open")
	if cw == nil {
		return
	}
	ctx := context.Background()
	// The clock moves to the booked start; keep the service envelope fresh for it.
	commerce.ValidUntil = cw.clock.Now().Add(72 * time.Hour)
	commerceVerified(t, cw, k)
	template := callrules.BookingPageSettings{Title: "Studio", Published: true, TimeZone: "America/Phoenix",
		Types: []callrules.BookingType{{ID: "intro", Title: "Intro", Format: "one-on-one", Durations: []int{30}}}}
	for day := range 7 {
		template.Hours = append(template.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	host, err := cw.svc.BookingPage(ctx, cw.ref, k.result.Session.Token, callrules.BookingPageRequest{Action: "publish", AccountID: k.result.Account.AccountID, Settings: &template})
	require.NoError(t, err)
	pageID := host.Settings.PageID
	slots, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "intro", DurationMinutes: 30})
	require.NoError(t, err)
	require.NotEmpty(t, slots.Slots)
	replica := allowanceReplica(t, cw)
	replica.commerce = func() CommerceConfig { return *commerce }
	booked, err := replica.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "book", InviteeName: "Taylor", PageID: pageID, TypeID: "intro", Start: slots.Slots[0], DurationMinutes: 30, TimeZone: "UTC", RequestID: "b46d53f8-5f44-4a15-906a-a42bd9bc13cd"})
	require.NoError(t, err)
	commerceRecheck(t, cw, k)
	start, err := time.Parse(time.RFC3339, booked.Booking.Start)
	require.NoError(t, err)
	cw.advanceTo(start)
	_, _, err = cw.joinBy(callrules.JoinBody{Token: strings.Split(booked.Booking.GuestURL, "#j=")[1]})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms())
	require.Empty(t, cw.rowsOf(roomConcept))
}

// A call an agent arranged is the agent's act, so its opening keeps the check.
func TestAgentBookedOpeningKeepsTheAgeCheck(t *testing.T) {
	cw, k, c := commerceFixture(t, "agecheck-agent-open")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	c.ValidUntil = cw.clock.Now().Add(3 * time.Hour)
	commerceVerified(t, cw, k)
	credential, _ := delegationTestGrant(t, cw, k, delegationTestRequest(cw))
	ctx := context.Background()
	quoted, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, credential, callrules.AgentRequest{Action: "quote", ParticipantLimit: 2, DurationMinutes: 60})
	require.NoError(t, err)
	response, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, credential, callrules.AgentRequest{Action: "schedule", IdempotencyKey: "agecheck-agent-booking", QuoteID: quoted.(*callrules.CallQuote).QuoteID, Title: "Agent lesson", Start: cw.clock.Now().Add(time.Hour)})
	require.NoError(t, err)
	booking := response.(callrules.ScheduledCall)
	commerceRecheck(t, cw, k)
	cw.advanceTo(booking.Start)
	_, _, err = cw.joinBy(callrules.JoinBody{Token: booking.GuestToken})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms())
	require.Empty(t, cw.rowsOf(roomConcept))
}

// Resource sharing starts external sources and is charged for the whole call,
// so it keeps the completed age check at quote, start and schedule.
func TestResourceSharingNeedsTheAgeCheck(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-resources")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commercePurchase(t, cw, k, "agecheck-buy-0001")
	token := k.result.Session.Token
	quote := func(resources bool) (callrules.AccountResult, error) {
		return cw.svc.Account(ctx, cw.ref, token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 2, DurationMinutes: 30, Resources: resources})
	}
	_, err := quote(true)
	requireAdultRefused(t, err)
	_, err = quote(false)
	require.NoError(t, err)
	// A quote taken while verified is checked again when it is used.
	commerceVerified(t, cw, k)
	q, err := quote(true)
	require.NoError(t, err)
	require.NotNil(t, q.Quote)
	commerceRecheck(t, cw, k)
	_, err = cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.Quote.QuoteID, IdempotencyKey: "agecheck-start-0001"})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms(), "a refused start places no media room")
	_, err = cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Later", Start: cw.clock.Now().Add(time.Hour), Minutes: 30, QuoteID: q.Quote.QuoteID, IdempotencyKey: "agecheck-schedule-0001"})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms())
	require.Empty(t, cw.rowsOf(roomConcept))
	require.Empty(t, cw.rowsOf(scheduledCallConcept))
}

// Rescheduling an existing booking to a configuration with resource sharing
// keeps the completed age check (configuredSchedule serves both Schedule and
// Reschedule), and a refusal leaves the booking as it was.
func TestResourceSharingRescheduleNeedsTheAgeCheck(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-resources-resched")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commerceVerified(t, cw, k)
	token := k.result.Session.Token
	quote := func(resources bool) *callrules.CallQuote {
		out, err := cw.svc.Account(ctx, cw.ref, token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 2, DurationMinutes: 30, Resources: resources})
		require.NoError(t, err)
		return out.Quote
	}
	plain, withResources := quote(false), quote(true)
	when := cw.clock.Now().Add(time.Hour).Truncate(time.Second)
	booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Plain", Start: when, Minutes: 30, QuoteID: plain.QuoteID, IdempotencyKey: "agecheck-resched-0001"})
	require.NoError(t, err)
	before, err := cw.svc.store.bookingByID(ctx, cw.owner, booked.ID)
	require.NoError(t, err)
	commerceRecheck(t, cw, k)
	move := callrules.ScheduleRequest{Title: "Plain", Start: when.Add(time.Hour), Minutes: 30, QuoteID: withResources.QuoteID, IdempotencyKey: "agecheck-resched-0002"}
	_, err = cw.svc.Reschedule(ctx, *k.result.Session, booked.ID, move)
	requireAdultRefused(t, err)
	fresh := memql.ContextWithFreshRead(ctx)
	after, err := cw.svc.store.bookingByID(fresh, cw.owner, booked.ID)
	require.NoError(t, err)
	require.Equal(t, before.UsageConfig, after.UsageConfig)
	require.True(t, before.Start.Equal(after.Start))
	// The proof is made good again: the same reschedule goes through.
	v, err := cw.svc.store.commerceState(fresh, cw.owner, cw.site, k.result.Account.AccountID)
	require.NoError(t, err)
	v.Adult.Status = "verified"
	require.NoError(t, cw.svc.store.saveCommerce(fresh, cw.owner, v, cw.clock.Now()))
	_, err = cw.svc.Reschedule(ctx, *k.result.Session, booked.ID, move)
	require.NoError(t, err)
	moved, err := cw.svc.store.bookingByID(fresh, cw.owner, booked.ID)
	require.NoError(t, err)
	require.NotEqual(t, before.UsageConfig, moved.UsageConfig)
}

// A booking with resource sharing made while verified is judged again when it
// opens, and funds are reserved then: once the payer has fallen to
// recheck_required it is refused, whoever opens it, before any room exists.
func TestResourceBookingOpeningKeepsTheAgeCheck(t *testing.T) {
	cw, k, c := commerceFixture(t, "agecheck-resources-open")
	if cw == nil {
		return
	}
	c.ValidUntil = cw.clock.Now().Add(72 * time.Hour)
	ctx := context.Background()
	commerceVerified(t, cw, k)
	book := func(start time.Duration, nonce string) callrules.ScheduledCall {
		out, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 2, DurationMinutes: 30, Resources: true})
		require.NoError(t, err)
		sc, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Resources", Start: cw.clock.Now().Add(start).Truncate(time.Second), Minutes: 30, QuoteID: out.Quote.QuoteID, IdempotencyKey: nonce})
		require.NoError(t, err)
		return sc
	}
	byHost := book(5*time.Minute, "agecheck-resopen-0001")
	byGuest := book(2*time.Hour, "agecheck-resopen-0002")
	commerceRecheck(t, cw, k)
	cw.advanceTo(byHost.Start)
	_, _, err := cw.joinBy(callrules.JoinBody{HostToken: byHost.HostToken, Name: "Host"})
	requireAdultRefused(t, err)
	cw.advanceTo(byGuest.Start)
	_, _, err = cw.joinBy(callrules.JoinBody{Token: byGuest.GuestToken})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms())
	require.Empty(t, cw.rowsOf(roomConcept))
}

// A never-paid account asking for a resource quote is told what it lacks,
// funding, not the age check.
func TestNeverPaidResourceQuoteIsRefusedForFunding(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-resources-never-paid")
	if cw == nil {
		return
	}
	_, err := cw.svc.Account(context.Background(), cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 2, DurationMinutes: 30, Resources: true})
	require.Error(t, err)
	require.Equal(t, "funding_required", callrules.ReasonOf(err), "%v", err)
}

// Credit and accounts never depend on age-check capacity: with the
// installation's check budget spent, registering, claiming a guest Callkey,
// starting a checkout and applying a paid result all succeed, while the check
// itself (verification_begin) is still refused for capacity. Callkey never
// pays for a check from its own money.
func TestCreditAndAccountsIgnoreAgeCheckCapacity(t *testing.T) {
	cw, k, c := commerceFixture(t, "agecheck-credit-capacity")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commercePurchase(t, cw, k, "agecheck-cap-buy-0001")
	// A guest in a call the paid account hosts, to claim below.
	q := meteredQuote(t, cw, k, 2, 30)
	start, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "agecheck-cap-start-0001"})
	require.NoError(t, err)
	_, guest, err := cw.join(start.Call.GuestToken, "Guest")
	require.NoError(t, err)
	require.NoError(t, cw.svc.Leave(ctx, guest))

	c.VerificationBudgetCents = 0 // every check slot is spent

	_, err = cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "verification_begin", AccountID: k.result.Account.AccountID, IdempotencyKey: "agecheck-cap-verify-0001", AdultDeclared: true, TermsAccepted: true})
	require.ErrorContains(t, err, "verification_capacity")

	accountRegister(t, cw, newSoftwareAuthenticator(t))

	a := newSoftwareAuthenticator(t)
	begin, err := cw.svc.Account(ctx, cw.ref, guest.Token, &callrules.AccountRequest{Action: "claim_begin"})
	require.NoError(t, err)
	challenge, rp, _ := accountCreation(t, begin)
	claimed, err := cw.svc.Account(ctx, cw.ref, guest.Token, &callrules.AccountRequest{Action: "claim_finish", ChallengeID: begin.ChallengeID, Label: "Keep guest key", Credential: a.Attest(challenge, rp, "https://"+rp)})
	require.NoError(t, err)
	require.False(t, claimed.Account.Unclaimed)

	out := commerceDo(t, cw, k, callrules.AccountRequest{Action: "checkout_begin", AmountCents: 1000, IdempotencyKey: "agecheck-cap-checkout-0001", AdultDeclared: true, TermsAccepted: true})
	paid := commerceDo(t, cw, k, callrules.AccountRequest{Action: "mock_checkout_complete", OperationID: out.Lifecycle.Checkout.ID, Outcome: "paid", TesterCode: testTesterCode})
	require.EqualValues(t, 2000, *paid.Account.BalanceCents)
}

// A passed check is kept for good: Didit's default document monitoring moves an
// approved session to "Kyc Expired" when the ID document itself expires, which
// says nothing about the person's age. Only a decline reverses a result.
func TestKycExpiredKeepsAPassedCheck(t *testing.T) {
	cw, k, c, _ := commerceSandboxFixture(t, "agecheck-kyc-expired")
	if cw == nil {
		return
	}
	ctx := memql.ContextWithFreshRead(context.Background())
	key := k.result.Account.AccountID
	commerceSandboxVerified(t, cw, k)
	// A consistent state: an older abandoned attempt, then the current approved
	// one whose provider id is the account's adult reference.
	seed, err := cw.svc.store.commerceState(ctx, cw.owner, cw.site, key)
	require.NoError(t, err)
	at := cw.clock.Now().UTC()
	oldID := callrules.HistoryDigest(nil, "commerce-operation", cw.site, key, "kyc-old")[:32]
	curID := callrules.HistoryDigest(nil, "commerce-operation", cw.site, key, "kyc-current")[:32]
	seed.Operations = append(seed.Operations,
		commerceOperation{ID: oldID, Kind: "verification", RequestDigest: callrules.HistoryDigest(nil, "commerce-request", "kyc-old"), CreatedAt: at, CostCents: 100, Status: "abandoned", ProviderID: "didit-old"},
		commerceOperation{ID: curID, Kind: "verification", RequestDigest: callrules.HistoryDigest(nil, "commerce-request", "kyc-current"), CreatedAt: at, CostCents: 100, Status: "approved", ProviderID: seed.AdultReference})
	require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, seed, cw.clock.Now()))
	before, err := cw.svc.store.commerceState(ctx, cw.owner, cw.site, key)
	require.NoError(t, err)
	attempts, _, _ := before.verificationCosts()
	fake := c.Verifications.(*commerceFakeVerification)

	for _, tc := range []struct{ name, op, provider, opStatus string }{
		{"current", curID, before.AdultReference, "approved"},
		{"older attempt", oldID, "didit-old", "abandoned"},
	} {
		err = cw.svc.applyCommerceVerification(ctx, cw.ref, key, tc.op, providers.Verification{ID: tc.provider, Status: "Kyc Expired", AccountID: key, OperationID: tc.op}, true)
		require.NoError(t, err, tc.name)
		after, err := cw.svc.store.commerceState(ctx, cw.owner, cw.site, key)
		require.NoError(t, err)
		require.Equal(t, "verified", after.Adult.Status, tc.name)
		require.Equal(t, before.Adult.VerifiedAt, after.Adult.VerifiedAt, tc.name)
		require.Equal(t, before.AdultReference, after.AdultReference, tc.name)
		require.Equal(t, tc.opStatus, after.operation(tc.op).Status, tc.name)
		n, _, _ := after.verificationCosts()
		require.Equal(t, attempts, n, tc.name)
		require.Zero(t, fake.creates, tc.name)
	}

	// A decline after Didit's own review of the current proof still withdraws it.
	require.NoError(t, cw.svc.applyCommerceVerification(ctx, cw.ref, key, curID, providers.Verification{ID: before.AdultReference, Status: "Declined", AccountID: key, OperationID: curID}, true))
	declined, err := cw.svc.store.commerceState(ctx, cw.owner, cw.site, key)
	require.NoError(t, err)
	require.Equal(t, "recheck_required", declined.Adult.Status)
}
