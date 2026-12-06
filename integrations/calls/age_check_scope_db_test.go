package calls

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/calls/providers"
)

// Ordinary hosting works on the host's 18+ declaration, made with every purchase
// and again at every start and join. A blocked (under-18) result, a financial
// hold, a mode mismatch and an account with no commerce state (funding_required)
// refuse it.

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
	state, err := cw2.svc.store.commerceState(ctx, cw2.owner, "", cw2.site, k2.result.Account.AccountID)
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
	v, err := cw.svc.store.commerceState(ctx, cw.owner, "", cw.site, key)
	require.NoError(t, err)
	v.Adult.Status = "recheck_required"
	require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, "", v, cw.clock.Now()))
	// The snapshot the client's notices read: hosting stays allowed with no
	// blocking reason, and the same four kinds of action need the check.
	snapshot, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, nil)
	require.NoError(t, err)
	require.Equal(t, "recheck_required", snapshot.Lifecycle.Adult.Status)
	require.True(t, snapshot.Lifecycle.HostingAllowed)
	require.True(t, snapshot.Account.CanHost)
	require.Empty(t, snapshot.Lifecycle.BlockingReason)
	require.Equal(t, []string{"agents", "booking_pages", "family_calls", "sources"}, snapshot.Lifecycle.AdultVerificationRequiredFor)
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
	v, err := cw.svc.store.commerceState(ctx, cw.owner, "", cw.site, k.result.Account.AccountID)
	require.NoError(t, err)
	require.NotNil(t, v)
	v.Adult.Status = "recheck_required"
	require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, "", v, cw.clock.Now()))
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

// Everything an agent does keeps the completed age check. An agent's request is
// authenticated first (agentAuthority asks the check then, without the gates),
// so its effect asks again: a proof withdrawn after authentication stops the
// agent's start, and the agent opening a call its host booked, before any media
// room is placed (openRefusal, asked before placement and again under the
// gates). The host still opens that call: for the host it is ordinary hosting.
func TestAgentOpeningRechecksTheAgeCheckAfterAuthentication(t *testing.T) {
	cw, k, c := commerceFixture(t, "agecheck-agent-late")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	c.ValidUntil = cw.clock.Now().Add(3 * time.Hour)
	commerceVerified(t, cw, k)
	credential, grant := delegationTestGrant(t, cw, k, delegationTestRequest(cw))
	ctx := context.Background()
	d, pepper, err := cw.svc.agentAuthority(ctx, cw.ref, credential)
	require.NoError(t, err)
	sess, err := cw.svc.delegationSessionReady(ctx, cw.ref, d, pepper)
	require.NoError(t, err)
	quoted, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, credential, callrules.AgentRequest{Action: "quote", ParticipantLimit: 2, DurationMinutes: 60})
	require.NoError(t, err)
	q := meteredQuote(t, cw, k, 2, 30)
	booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Host booked", Start: cw.clock.Now().Add(time.Hour).Truncate(time.Second), Minutes: 30, QuoteID: q.QuoteID, IdempotencyKey: "agecheck-agent-late-book"})
	require.NoError(t, err)
	commerceRecheck(t, cw, k)
	// Requests already in flight hold the agent's internal session.
	late := context.WithValue(ctx, agentCallContext{}, grant)
	_, err = cw.svc.Start(late, sess, callrules.StartBody{Name: "Assistant", Confirm: confirmed, QuoteID: quoted.(*callrules.CallQuote).QuoteID, IdempotencyKey: "agecheck-agent-late-start"})
	requireAdultRefused(t, err)
	cw.advanceTo(booked.Start)
	_, _, err = cw.svc.Join(late, cw.ref, &sess, callrules.JoinBody{HostToken: booked.HostToken, Name: "Assistant", Confirm: confirmed})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms(), "a refused agent opening places no media room")
	require.Empty(t, cw.rowsOf(roomConcept))
	in, _, err := cw.joinBy(callrules.JoinBody{HostToken: booked.HostToken, Name: "Host"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, in.Outcome)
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
	before, err := cw.svc.store.bookingByID(ctx, cw.owner, "", booked.ID)
	require.NoError(t, err)
	commerceRecheck(t, cw, k)
	move := callrules.ScheduleRequest{Title: "Plain", Start: when.Add(time.Hour), Minutes: 30, QuoteID: withResources.QuoteID, IdempotencyKey: "agecheck-resched-0002"}
	_, err = cw.svc.Reschedule(ctx, *k.result.Session, booked.ID, move)
	requireAdultRefused(t, err)
	fresh := memql.ContextWithFreshRead(ctx)
	after, err := cw.svc.store.bookingByID(fresh, cw.owner, "", booked.ID)
	require.NoError(t, err)
	require.Equal(t, before.UsageConfig, after.UsageConfig)
	require.True(t, before.Start.Equal(after.Start))
	// The proof is made good again: the same reschedule goes through.
	v, err := cw.svc.store.commerceState(fresh, cw.owner, "", cw.site, k.result.Account.AccountID)
	require.NoError(t, err)
	v.Adult.Status = "verified"
	require.NoError(t, cw.svc.store.saveCommerce(fresh, cw.owner, "", v, cw.clock.Now()))
	_, err = cw.svc.Reschedule(ctx, *k.result.Session, booked.ID, move)
	require.NoError(t, err)
	moved, err := cw.svc.store.bookingByID(fresh, cw.owner, "", booked.ID)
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

// A supervised family call keeps the guardian's completed age check. A family
// booking made while verified is refused at its opening once the proof is
// withdrawn, and before a media room is placed, as every other booking that
// keeps the check is (bookingNeedsAdultVerification).
func TestFamilyBookingOpeningRefusedBeforeMediaRoom(t *testing.T) {
	t.Setenv("MEMQL_CALLS_FAMILY_MODE", "mock")
	cw, k, _ := commerceFixture(t, "agecheck-family-open")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commerceVerified(t, cw, k)
	q := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 30, ParticipationMode: familyMode})
	booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Family", Start: cw.clock.Now().Add(10 * time.Minute), Minutes: 30, QuoteID: q.Quote.QuoteID, IdempotencyKey: "agecheck-family-book-0001"})
	require.NoError(t, err)
	require.Equal(t, familyMode, booked.Configuration.ParticipationMode)
	commerceRecheck(t, cw, k)
	cw.advanceTo(booked.Start)
	_, _, err = cw.svc.Join(ctx, cw.ref, k.result.Session, callrules.JoinBody{HostToken: booked.HostToken, Name: "Guardian", Confirm: confirmed})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms(), "a refused family opening places no media room")
	require.Empty(t, cw.rowsOf(roomConcept))
}

// Configuring a supervised family call keeps the guardian's completed age check
// (familyConfigurationAllowed): an account that has paid and only declared 18+ is
// refused a family quote.
func TestFamilyConfigurationNeedsTheAgeCheck(t *testing.T) {
	t.Setenv("MEMQL_CALLS_FAMILY_MODE", "mock")
	cw, k, _ := commerceFixture(t, "agecheck-family-quote")
	if cw == nil {
		return
	}
	paid := commercePurchase(t, cw, k, "agecheck-family-buy-0001")
	require.NotEqual(t, "verified", paid.Lifecycle.Adult.Status)
	_, err := cw.svc.Account(context.Background(), cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.AccountID, ParticipantLimit: 4, DurationMinutes: 60, ParticipationMode: familyMode})
	requireAdultRefused(t, err)
}

// Starting an external source keeps the completed age check, asked at every
// start: a source registered while verified is refused once the proof is
// withdrawn, and no gateway ingress is created for it.
func TestSourceStartNeedsTheAgeCheckAfterWithdrawal(t *testing.T) {
	cw, k, room, provider := resourceFixture(t, "agecheck-source-start")
	if cw == nil {
		return
	}
	source := registerTestResource(t, cw, k, "agecheck-source-register")
	commerceRecheck(t, cw, k)
	_, err := cw.svc.Resource(context.Background(), cw.ref, k.result.Session.Token, callrules.ResourceRequest{Action: "start", ResourceID: source.ID, RoomID: room.Call.ID, ExpectedRevision: source.Revision, RequestID: "agecheck-source-start-0001"})
	requireAdultRefused(t, err)
	require.Zero(t, provider.created)
}

// Authorizing an agent keeps the completed age check: an account that has paid
// and only declared 18+, and then one whose proof Didit withdrew, are refused a
// grant, and no grant is written.
func TestAgentGrantNeedsTheAgeCheck(t *testing.T) {
	cw, k, _ := commerceFixture(t, "agecheck-agent-grant")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	paid := commercePurchase(t, cw, k, "agecheck-grant-buy-0001")
	require.NotEqual(t, "verified", paid.Lifecycle.Adult.Status)
	req := delegationTestRequest(cw)
	_, err := cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, &req)
	requireAdultRefused(t, err)
	begun := commerceBeginVerification(t, cw, k, "agecheck-grant-verify-0001")
	commerceDo(t, cw, k, callrules.AccountRequest{Action: "mock_verification_complete", OperationID: begun.Lifecycle.Verification.ID, Outcome: "approved", TesterCode: testTesterCode})
	commerceRecheck(t, cw, k)
	_, err = cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, &req)
	requireAdultRefused(t, err)
	listed, err := cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, nil)
	require.NoError(t, err)
	require.Empty(t, listed.Grants)
}

// Booking through a published page keeps the completed age check, asked again at
// every booking (publicBookingPayer): once the payer's proof is withdrawn, a
// visitor's booking is refused and nothing is written. Another replica answers
// the booking and reads the withdrawal fresh from the database.
func TestPublicPageBookingKeepsTheAgeCheck(t *testing.T) {
	cw, k, commerce := commerceFixture(t, "agecheck-public-book")
	if cw == nil {
		return
	}
	ctx := context.Background()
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
	commerceRecheck(t, cw, k)
	replica := allowanceReplica(t, cw)
	replica.commerce = func() CommerceConfig { return *commerce }
	_, err = replica.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "book", InviteeName: "Taylor", PageID: pageID, TypeID: "intro", Start: slots.Slots[0], DurationMinutes: 30, TimeZone: "UTC", RequestID: "4f8c3a52-7e1d-4b6a-9c2e-1d5f8a3b7c90"})
	requireAdultRefused(t, err)
	require.Empty(t, cw.rowsOf(scheduledCallConcept))
}

// A family quote taken while verified is judged again when it is used, before
// any media room is placed.
func TestStaleFamilyQuoteRefusedBeforeMediaRoom(t *testing.T) {
	t.Setenv("MEMQL_CALLS_FAMILY_MODE", "mock")
	cw, k, _ := commerceFixture(t, "agecheck-family-stale")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	q := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 60, ParticipationMode: familyMode})
	commerceRecheck(t, cw, k)
	_, err := cw.svc.Start(context.Background(), *k.result.Session, callrules.StartBody{Name: "Guardian", Confirm: confirmed, QuoteID: q.Quote.QuoteID, IdempotencyKey: "agecheck-family-start-0001"})
	requireAdultRefused(t, err)
	require.Empty(t, cw.media.rooms(), "a refused family start places no media room")
	require.Empty(t, cw.rowsOf(roomConcept))
}

// Credit and accounts never depend on age-check capacity: with the
// installation's check budget spent, registering, claiming a guest Callkey,
// starting a checkout and applying a paid result all succeed, while the check
// itself (verification_begin) is refused for capacity before them and after
// them. None of it prices, holds or starts a check.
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

	c.VerificationBudgetCents = 0 // the installation's check budget is spent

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

	// A check started after the paid result is still refused for capacity, and
	// nothing in the account's journal prices, holds or starts one.
	_, err = cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "verification_begin", AccountID: k.result.Account.AccountID, IdempotencyKey: "agecheck-cap-verify-0002", AdultDeclared: true, TermsAccepted: true})
	require.ErrorContains(t, err, "verification_capacity")
	state, err := cw.svc.store.commerceState(memql.ContextWithFreshRead(ctx), cw.owner, "", cw.site, k.result.Account.AccountID)
	require.NoError(t, err)
	require.NotEmpty(t, state.Operations)
	for _, o := range state.Operations {
		require.NotEqual(t, "verification", o.Kind, o.ID)
		require.Zero(t, o.CostCents, o.ID)
		require.True(t, o.CapacityUntil.IsZero(), o.ID)
	}
}

// An older engine priced an age check into an unverified account's checkout and
// held a check slot until CapacityUntil. Credit never needs a check now, so such a
// stored hold is ignored (commerceCapacity): it fills no pending slot and spends
// none of the check budget, and verification_begin is judged without it. The
// capacity itself still holds: once that check is pending, the next is refused.
func TestOldCheckoutHoldLeavesAgeCheckCapacity(t *testing.T) {
	// Sandbox mode: in mock mode a pending checkout was never counted at all.
	cw, k, c, _ := commerceSandboxFixture(t, "agecheck-old-hold")
	if cw == nil {
		return
	}
	ctx := memql.ContextWithFreshRead(context.Background())
	at := cw.clock.Now().UTC()
	checkout := func(acct accountTestKey, name, status string) commerceOperation {
		key := acct.result.Account.AccountID
		return commerceOperation{ID: callrules.HistoryDigest(nil, "commerce-operation", cw.site, key, name)[:32], Kind: "checkout",
			RequestDigest: callrules.HistoryDigest(nil, "commerce-request", name), CreatedAt: at, AmountCents: 1000, Status: status, ProviderID: "cs_test_" + name}
	}
	seed := func(acct accountTestKey, ops ...commerceOperation) {
		v := newCommerceState(cw.site, acct.result.Account.AccountID, providers.Sandbox)
		for _, o := range ops {
			if o.Status == "paid" {
				v.PaidCents += o.AmountCents
			}
		}
		v.Operations = append(v.Operations, ops...)
		require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, "", v, cw.clock.Now()))
	}
	// Both accounts have paid $10 and started no check. The second also holds a
	// checkout exactly as an older engine wrote one: a check priced in and its slot
	// held for 15 minutes.
	other := accountRegister(t, cw, newSoftwareAuthenticator(t))
	seed(k, checkout(k, "agecheck-oldhold-paid-1", "paid"))
	hold := checkout(other, "agecheck-oldhold-hold", "pending")
	hold.CostCents, hold.CapacityUntil = c.VerificationUnitCents, cw.clock.Now().Add(15*time.Minute)
	seed(other, checkout(other, "agecheck-oldhold-paid-2", "paid"), hold)
	// Under the old rule that hold alone filled the only pending slot and the whole
	// check budget.
	c.MaxPendingVerifications = 1
	c.VerificationBudgetCents = c.VerificationUnitCents
	key := k.result.Account.AccountID
	nonce := "agecheck-oldhold-verify-0001"
	fake := c.Verifications.(*commerceFakeVerification)
	fake.result = providers.Verification{ID: "didit-agecheck-oldhold", AccountID: key, OperationID: callrules.HistoryDigest(nil, "commerce-operation", cw.site, key, nonce)[:32], Status: "Not Started"}
	begun, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "verification_begin", AccountID: key, IdempotencyKey: nonce, AdultDeclared: true, TermsAccepted: true})
	require.NoError(t, err)
	require.Equal(t, 1, fake.creates)
	require.NotNil(t, begun.Lifecycle.Verification)
	require.Equal(t, "not_started", begun.Lifecycle.Verification.Status)
	_, err = cw.svc.Account(ctx, cw.ref, other.result.Session.Token, &callrules.AccountRequest{Action: "verification_begin", AccountID: other.result.Account.AccountID, IdempotencyKey: "agecheck-oldhold-verify-0002", AdultDeclared: true, TermsAccepted: true})
	require.ErrorContains(t, err, "verification_capacity")
	require.Equal(t, 1, fake.creates)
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
	seed, err := cw.svc.store.commerceState(ctx, cw.owner, "", cw.site, key)
	require.NoError(t, err)
	at := cw.clock.Now().UTC()
	oldID := callrules.HistoryDigest(nil, "commerce-operation", cw.site, key, "kyc-old")[:32]
	curID := callrules.HistoryDigest(nil, "commerce-operation", cw.site, key, "kyc-current")[:32]
	seed.Operations = append(seed.Operations,
		commerceOperation{ID: oldID, Kind: "verification", RequestDigest: callrules.HistoryDigest(nil, "commerce-request", "kyc-old"), CreatedAt: at, CostCents: 100, Status: "abandoned", ProviderID: "didit-old"},
		commerceOperation{ID: curID, Kind: "verification", RequestDigest: callrules.HistoryDigest(nil, "commerce-request", "kyc-current"), CreatedAt: at, CostCents: 100, Status: "approved", ProviderID: seed.AdultReference})
	require.NoError(t, cw.svc.store.saveCommerce(ctx, cw.owner, "", seed, cw.clock.Now()))
	before, err := cw.svc.store.commerceState(ctx, cw.owner, "", cw.site, key)
	require.NoError(t, err)
	attempts, _, _ := before.verificationCosts()
	fake := c.Verifications.(*commerceFakeVerification)

	for _, tc := range []struct{ name, op, provider, opStatus string }{
		{"current", curID, before.AdultReference, "approved"},
		{"older attempt", oldID, "didit-old", "abandoned"},
	} {
		err = cw.svc.applyCommerceVerification(ctx, cw.ref, key, tc.op, providers.Verification{ID: tc.provider, Status: "Kyc Expired", AccountID: key, OperationID: tc.op}, true)
		require.NoError(t, err, tc.name)
		after, err := cw.svc.store.commerceState(ctx, cw.owner, "", cw.site, key)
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
	declined, err := cw.svc.store.commerceState(ctx, cw.owner, "", cw.site, key)
	require.NoError(t, err)
	require.Equal(t, "recheck_required", declined.Adult.Status)
}

// workflowUnverifiedFixture is workflowFixture for a host who has paid and
// declared 18+ but has not passed the age check, in a started Insights call.
func workflowUnverifiedFixture(t *testing.T, name string) (*callWorld, accountTestKey, *CommerceConfig, callrules.StartResult) {
	t.Helper()
	cw, k, c := commerceFixture(t, name)
	if cw == nil {
		return nil, k, c, callrules.StartResult{}
	}
	t.Cleanup(func() {
		for _, site := range cw.sites {
			for _, concept := range []string{workflowConcept, resourceConcept} {
				_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", concept).Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
			}
		}
	})
	paid := commercePurchase(t, cw, k, "agecheck-skills-buy-0001")
	require.NotEqual(t, "verified", paid.Lifecycle.Adult.Status)
	quote, err := cw.svc.Account(context.Background(), cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 4, DurationMinutes: 60, Insights: true})
	require.NoError(t, err)
	require.NotNil(t, quote.Quote)
	start, err := cw.svc.Start(context.Background(), *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: quote.Quote.QuoteID, IdempotencyKey: "agecheck-skills-start-1"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, start.Join.Outcome)
	return cw, k, c, start
}

// ageCheckSkill is a valid authored skill: an instruction, a discussion and a
// finish. With supervised, the discussion is a supervisor step (a required
// supervisor role), so a run of it starts running at the instruction.
func ageCheckSkill(id string, declared, supervised bool) callrules.WorkflowDefinition {
	d := callrules.WorkflowDefinition{ID: id, Title: "Age check " + id, RequiresInsights: true, RequiresAdultVerification: declared, EntryNodeID: "open",
		Nodes: []callrules.WorkflowNode{
			{ID: "open", Type: "instruction", Label: "Open", Visibility: "all", DurationSeconds: 60},
			{ID: "talk", Type: "discussion", Label: "Talk", Visibility: "all", DurationSeconds: 60},
			{ID: "done", Type: "finish", Label: "Done", Visibility: "all"},
		},
		Edges: []callrules.WorkflowEdge{{ID: "open-talk", Source: "open", Target: "talk"}, {ID: "talk-done", Source: "talk", Target: "done"}}}
	if supervised {
		d.Roles = []callrules.WorkflowRole{{ID: "supervisor", Label: "Supervisor", Required: true}}
		d.Nodes[1].Requirements.SupervisorRoleID = "supervisor"
	}
	return d
}

// A skill needs the completed age check only when it requires it: by its
// author's requiresAdultVerification field or, whatever the field says, by a
// supervisor step or an external source. Among the catalog skills that is
// Supervised learning, Wildlife camera watch and Shared design critique, with no
// catalog file edited. Every other skill runs, and is pinned to a booking, for a
// host who has paid and only declared 18+.
func TestSkillsNeedTheAgeCheckOnlyWhenTheyRequireIt(t *testing.T) {
	cw, k, _, _ := workflowUnverifiedFixture(t, "agecheck-skills")
	if cw == nil {
		return
	}
	ctx := context.Background()
	token := k.result.Session.Token
	key := func(d callrules.WorkflowDefinition) string { return fmt.Sprintf("%s:%d", d.ID, d.Version) }
	marked := func(defs []callrules.WorkflowDefinition) map[string]bool {
		out := map[string]bool{}
		for _, d := range defs {
			if d.RequiresAdultVerification {
				out[key(d)] = true
			}
		}
		return out
	}
	host, _, err := cw.svc.session(ctx, cw.ref, token, cw.clock.Now())
	require.NoError(t, err)
	supervisor := map[string]string{"supervisor": host.SeatID}

	// The catalog reports the effective requirement, computed on read.
	catalog := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "catalog"}).Catalog
	require.NotEmpty(t, catalog)
	// The catalog's skill versions that declare a source slot, give a step
	// resourceIds or name a supervisor (WorkflowNeedsAdultVerification): the
	// three of the age check's own design, and the eight catalog versions that
	// arrived with the 48 catalog skills (main 1ae4d0849), each for one of
	// those reasons.
	catalogNeeding := map[string]bool{
		"supervised-learning:1": true, "supervised-learning:2": true,
		"wildlife-watch:1": true, "wildlife-watch:2": true,
		"design-critique:1": true, "design-critique:2": true,
		"demonstration:2": true, "camera-check:1": true, "camera-patrol:1": true,
		"watch-shift:1": true, "alarm-check:1": true, "camera-patrol:2": true, "watch-shift:2": true, "alarm-check:2": true,
	}
	require.Equal(t, catalogNeeding, marked(catalog))

	// One authored skill declares the requirement; another leaves the field false
	// but has a supervisor step, so it is saved, published, listed and stored with
	// the field true. A third has neither and stays unmarked.
	declared := ageCheckSkill("agecheck-declared", true, false)
	supervised := ageCheckSkill("agecheck-supervised", false, true)
	plain := ageCheckSkill("agecheck-plain", false, false)
	for _, d := range []callrules.WorkflowDefinition{declared, supervised, plain} {
		require.Empty(t, callrules.ValidateWorkflow(d), d.ID)
	}
	draft := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "save", Definition: &supervised, IdempotencyKey: "agecheck-save-supervised"})
	require.NotNil(t, draft.Definition)
	require.True(t, draft.Definition.RequiresAdultVerification, "a saved draft carries the effective value")
	published := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "publish", Definition: &supervised, ExpectedRevision: draft.Definition.Revision, IdempotencyKey: "agecheck-publish-supervised"})
	require.True(t, published.Definition.RequiresAdultVerification, "the structural rule holds whatever the author sent")
	require.True(t, workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "publish", Definition: &declared, IdempotencyKey: "agecheck-publish-declared"}).Definition.RequiresAdultVerification)
	require.False(t, workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "publish", Definition: &plain, IdempotencyKey: "agecheck-publish-plain"}).Definition.RequiresAdultVerification)
	library := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "list"}).Definitions
	require.Len(t, library, 3)
	require.Equal(t, map[string]bool{"agecheck-declared:1": true, "agecheck-supervised:1": true}, marked(library))
	stored, err := cw.svc.store.workflowState(memql.ContextWithFreshRead(ctx), cw.ref.OwnerUserID, cw.ref.AccountID, workflowStateID(cw.ref.SiteID, "library", k.result.Account.KeyID))
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, map[string]bool{"agecheck-declared:1": true, "agecheck-supervised:1": true}, marked(stored.Definitions), "save and publish store the effective value")

	// The facilitator's options are summaries without steps; each carries the
	// value computed from its full definition.
	needing := maps.Clone(catalogNeeding)
	needing["agecheck-declared:1"], needing["agecheck-supervised:1"] = true, true
	options := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "facilitator_options"}).Catalog
	require.Len(t, options, len(catalog)+3)
	for _, d := range options {
		require.Empty(t, d.Nodes)
	}
	require.Equal(t, needing, marked(options))

	// Starting a skill that needs the check is refused before any run exists.
	start := func(skill string, bindings map[string]string, refs map[string]callrules.WorkflowResourceRef, nonce string) (*callrules.WorkflowRun, error) {
		// Each request gets its own map: the service fills the facilitator role
		// into the one it is given.
		req := callrules.WorkflowRequest{Action: "start", SkillID: skill, Version: 1, Bindings: maps.Clone(bindings), ResourceBindings: refs, IdempotencyKey: nonce}
		if current := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot"}).Run; current != nil {
			if !workflowTerminal(current) {
				current = workflowDo(t, cw, k, workflowCommand(current, "cancel", nonce+"-cancel")).Run
			}
			req.RunID, req.ExpectedRevision, req.ExpectedEpoch = current.ID, current.Revision, current.ControlEpoch
		}
		out, err := cw.svc.Workflow(ctx, cw.ref, token, req)
		return out.Run, err
	}
	for skill, bindings := range map[string]map[string]string{"supervised-learning": supervisor, "wildlife-watch": nil, "design-critique": nil, declared.ID: nil, supervised.ID: supervisor} {
		_, err = start(skill, bindings, nil, "agecheck-refused-"+skill)
		requireAdultRefused(t, err)
	}
	require.Nil(t, workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot"}).Run, "a refused start writes no run")

	// An ordinary skill runs on the 18+ declaration, and every step re-asks only
	// the host check.
	ordinary, err := start("working-session", nil, nil, "agecheck-ordinary")
	require.NoError(t, err)
	require.Equal(t, "running", ordinary.Status)
	require.False(t, ordinary.Definition.RequiresAdultVerification)
	observed := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot"}).Run
	require.Equal(t, "running", observed.Status)
	require.Empty(t, observed.Blockers)
	moved := workflowDo(t, cw, k, workflowCommand(observed, "next", "agecheck-ordinary-next")).Run
	require.Equal(t, "step-2", moved.NodeID)
	// A change is judged by the skill changed to: refused, leaving the running
	// guidance paused as any failed change does.
	change := workflowCommand(moved, "change", "agecheck-refused-change")
	change.SkillID, change.Version = declared.ID, 1
	paused, err := cw.svc.Workflow(ctx, cw.ref, token, change)
	requireAdultRefused(t, err)
	require.Equal(t, "working-session", paused.Run.DefinitionID)
	require.Equal(t, "paused", paused.Run.Status)

	// Pinning to a booking follows the same rule.
	bookingQuote := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 10, Insights: true})
	booking, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(10 * time.Minute), Minutes: 10, QuoteID: bookingQuote.Quote.QuoteID, IdempotencyKey: "agecheck-skills-book-1"})
	require.NoError(t, err)
	bind := func(bookingID, skill string, revision int64, refs map[string]callrules.WorkflowResourceRef, nonce string) (*callrules.WorkflowBinding, error) {
		out, err := cw.svc.Workflow(ctx, cw.ref, token, callrules.WorkflowRequest{Action: "bind_booking", BookingID: bookingID, SkillID: skill, Version: 1, ExpectedRevision: revision, ResourceBindings: refs, IdempotencyKey: nonce})
		return out.Binding, err
	}
	for _, skill := range []string{"supervised-learning", "wildlife-watch", "design-critique", declared.ID, supervised.ID} {
		_, err = bind(booking.ID, skill, 0, nil, "agecheck-refused-bind-"+skill)
		requireAdultRefused(t, err)
	}
	pinned, err := bind(booking.ID, "working-session", 0, nil, "agecheck-bind-ordinary")
	require.NoError(t, err)
	require.EqualValues(t, 1, pinned.Revision)

	// After the check, every case succeeds.
	commerceVerified(t, cw, k)
	for i, c := range []struct {
		skill    string
		bindings map[string]string
	}{{"supervised-learning", supervisor}, {declared.ID, nil}, {supervised.ID, supervisor}} {
		run, err := start(c.skill, c.bindings, nil, "agecheck-verified-"+c.skill)
		require.NoError(t, err, c.skill)
		require.Equal(t, c.skill, run.DefinitionID)
		require.True(t, run.Definition.RequiresAdultVerification, "a run reports its pinned definition's effective value")
		pinned, err = bind(booking.ID, c.skill, int64(i+1), nil, "agecheck-verified-bind-"+c.skill)
		require.NoError(t, err, c.skill)
		require.Equal(t, c.skill, pinned.SkillID)
	}
	// Sources need a call and a booking that share resources, which the check
	// now allows.
	require.NoError(t, cw.svc.Host(ctx, *k.result.Session, callrules.HostActionRequest{Action: callrules.HostEnd}))
	shared := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 30, Insights: true, Resources: true})
	_, err = cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: shared.Quote.QuoteID, IdempotencyKey: "agecheck-skills-start-2"})
	require.NoError(t, err)
	source := func(slot, kind, label string) map[string]callrules.WorkflowResourceRef {
		spec := resourceTestSpec()
		spec.Kind, spec.Label = kind, label
		out, err := cw.svc.Resource(ctx, cw.ref, token, callrules.ResourceRequest{Action: "register", RequestID: "agecheck-register-" + slot, Resource: &spec})
		require.NoError(t, err)
		for _, r := range out.Resources {
			if r.Label == label {
				return map[string]callrules.WorkflowResourceRef{slot: {ResourceID: r.ID, Revision: r.Revision}}
			}
		}
		t.Fatalf("registered %s missing", label)
		return nil
	}
	sharedBooking := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 10, Insights: true, Resources: true})
	booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(20 * time.Minute), Minutes: 10, QuoteID: sharedBooking.Quote.QuoteID, IdempotencyKey: "agecheck-skills-book-2"})
	require.NoError(t, err)
	for i, c := range []struct {
		skill string
		refs  map[string]callrules.WorkflowResourceRef
	}{{"wildlife-watch", source("camera", "camera", "Nest camera")}, {"design-critique", source("design", "window", "Design window")}} {
		run, err := start(c.skill, nil, c.refs, "agecheck-verified-"+c.skill)
		require.NoError(t, err, c.skill)
		require.Equal(t, c.skill, run.DefinitionID)
		require.True(t, run.Definition.RequiresAdultVerification)
		pinned, err = bind(booked.ID, c.skill, int64(i), c.refs, "agecheck-verified-bind-"+c.skill)
		require.NoError(t, err, c.skill)
		require.Equal(t, c.skill, pinned.SkillID)
	}

	// The requirement is asked again at every step: once the proof is withdrawn,
	// a skill that needs it is blocked and its next step refused. A change to an
	// ordinary skill is judged by that skill, so it goes through.
	running, err := start(declared.ID, nil, nil, "agecheck-withdrawn")
	require.NoError(t, err)
	require.Equal(t, "running", running.Status)
	commerceRecheck(t, cw, k)
	blocked := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot"}).Run
	require.Equal(t, "blocked", blocked.Status)
	require.Contains(t, blocked.Blockers, "insights_or_account_unavailable")
	_, err = cw.svc.Workflow(ctx, cw.ref, token, workflowCommand(blocked, "next", "agecheck-withdrawn-next"))
	requireAdultRefused(t, err)
	change = workflowCommand(blocked, "change", "agecheck-withdrawn-change")
	change.SkillID, change.Version = "working-session", 1
	changed, err := cw.svc.Workflow(ctx, cw.ref, token, change)
	require.NoError(t, err)
	require.Equal(t, "working-session", changed.Run.DefinitionID)
	require.Equal(t, "running", changed.Run.Status)
}

// An ordinary skill's presentation in a room whose paying account has no
// commerce state (commerce switched on after the room opened, say): the host
// check answers funding_required, a durable account answer as the completed
// check's refusal was, so the presentation reports the entitlement loss rather
// than failing the read.
func TestPresentationTreatsMissingCommerceStateAsEntitlementLoss(t *testing.T) {
	f := newPresentationFixture(t, "agecheck-presentation-unfunded")
	if f.cw == nil {
		return
	}
	ctx := context.Background()
	workflowDo(t, f.cw, f.key, f.request(t, "presentation_set", "present-funded", f.hostSeat(t)))
	r, err := f.cw.svc.store.roomByID(ctx, f.cw.owner, "", f.start.Call.ID)
	require.NoError(t, err)
	v, err := f.cw.svc.store.workflowState(ctx, f.cw.owner, "", workflowStateID(f.cw.site, "run", r.ID))
	require.NoError(t, err)
	unfunded := accountRegister(t, f.cw, newSoftwareAuthenticator(t))
	room := *r
	room.KeyID = unfunded.result.Account.KeyID
	require.Equal(t, "funding_required", callrules.ReasonOf(f.cw.svc.workflowEntitlement(ctx, f.cw.ref, room, &v.Run.Definition)))
	active, reason, err := f.cw.svc.presentationEffective(ctx, room, v)
	require.NoError(t, err)
	require.False(t, active)
	require.Equal(t, "presentation_insights_unavailable", reason)
}

// An unverified host may not review or admit a guest agent, but is told how
// many requests wait for the check; the request details stay hidden.
func TestUnverifiedHostSeesOnlyTheWaitingCount(t *testing.T) {
	cw, host, _ := commerceFixture(t, "agecheck-agent-count")
	if cw == nil {
		return
	}
	ctx := context.Background()
	cleanupDelegationTestRows(t, cw)
	portraitCleanup(t, cw)
	cw.svc = cw.svc.WithPortraitStorage(&portraitTestStorage{})
	paid := commercePurchase(t, cw, host, "agecheck-agent-buy-0001")
	require.NotEqual(t, "verified", paid.Lifecycle.Adult.Status)
	owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, owner)
	uploaded, err := cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "portrait_upload", PortraitData: portraitSource(t, 11)})
	require.NoError(t, err)
	require.NotNil(t, uploaded.Portrait)
	grant := delegationTestRequest(cw)
	grant.Scopes = []string{"read", "join", "portraits_write"}
	grant.PortraitID, grant.PortraitDigest = uploaded.Portrait.ID, uploaded.Portrait.Digest
	grant.Purpose = "Participate as an assistant in the approved discussion"
	token, _ := delegationTestGrant(t, cw, owner, grant)
	q := commerceDo(t, cw, host, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 60})
	room, err := cw.svc.Start(ctx, *host.result.Session, callrules.StartBody{QuoteID: q.Quote.QuoteID, IdempotencyKey: "agecheck-agent-room-0001", Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", agentAdmissionConcept).Where("payload->>'siteId' = ?", siteConcept+":"+cw.site).Exec(context.Background())
	})
	pending := requestGuestAgent(t, cw, token, room, "agecheck-agent-request-0001")
	view, err := cw.svc.SessionCall(ctx, *host.result.Session)
	require.NoError(t, err)
	require.Empty(t, view.PendingAgents)
	require.Equal(t, 1, view.PendingAgentsAwaitingVerification)
	err = cw.svc.Host(ctx, *host.result.Session, callrules.HostActionRequest{Action: "agent_approve", RequestID: pending.RequestID, ReviewDigest: strings.Repeat("a", 64)})
	require.ErrorContains(t, err, "adult_verification_required")
	// The portrait path keeps refusing the unverified host: no request is listed
	// for it, so nothing authorizes fetching the waiting agent's asset.
	_, err = cw.svc.Portrait(ctx, *host.result.Session, uploaded.Portrait.ID)
	require.Error(t, err)
	// Passing the check shows the request exactly as before.
	begun := commerceBeginVerification(t, cw, host, "agecheck-agent-verify-0001")
	commerceDo(t, cw, host, callrules.AccountRequest{Action: "mock_verification_complete", OperationID: begun.Lifecycle.Verification.ID, Outcome: "approved", TesterCode: testTesterCode})
	view, err = cw.svc.SessionCall(ctx, *host.result.Session)
	require.NoError(t, err)
	require.Len(t, view.PendingAgents, 1)
	require.Zero(t, view.PendingAgentsAwaitingVerification)
	_, err = cw.svc.Portrait(ctx, *host.result.Session, uploaded.Portrait.ID)
	require.NoError(t, err)
}
