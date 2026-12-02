package calls

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func transcriptProcessing(t *testing.T, cw *callWorld, on int) {
	t.Helper()
	_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "processingEnabled": on})
	require.NoError(t, err)
}

func transcriptQuote(t *testing.T, cw *callWorld, k accountTestKey, insights, transcription bool) (callrules.AccountResult, error) {
	t.Helper()
	return cw.svc.Account(context.Background(), cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.AccountID, ParticipantLimit: 4, DurationMinutes: 30, Insights: insights, Transcription: transcription})
}

func TestQuoteRefusesTranscriptionWithoutProcessing(t *testing.T) {
	cw, k, _ := commerceFixture(t, "transcript-quote-off")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	_, err := transcriptQuote(t, cw, k, true, true)
	require.Equal(t, "transcription_unavailable", callrules.ReasonOf(err))
	out, err := transcriptQuote(t, cw, k, true, false)
	require.NoError(t, err)
	require.False(t, out.Quote.Transcription)
}

func TestQuoteRefusesTranscriptionWithoutInsights(t *testing.T) {
	cw, k, _ := commerceFixture(t, "transcript-quote-insights")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	_, err := transcriptQuote(t, cw, k, false, true)
	require.Equal(t, "transcription_requires_insights", callrules.ReasonOf(err))
}

func TestTranscribedQuoteStartsAndSchedules(t *testing.T) {
	cw, k, _ := commerceFixture(t, "transcript-start")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	plain, err := transcriptQuote(t, cw, k, true, false)
	require.NoError(t, err)
	q, err := transcriptQuote(t, cw, k, true, true)
	require.NoError(t, err)
	require.True(t, q.Quote.Transcription)
	require.Equal(t, plain.Quote.RateMicroDollarsPerMinute, q.Quote.RateMicroDollarsPerMinute)
	host := *k.result.Session
	// The host of a transcribed call agrees to the transcript notice at Start like
	// anyone at a join (Task E3, transcript_consent_db_test.go).
	started, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: agreed, QuoteID: q.Quote.QuoteID, IdempotencyKey: "transcript-start-0001"})
	require.NoError(t, err)
	room, err := cw.svc.store.roomByID(ctx, cw.owner, "", started.Call.ID)
	require.NoError(t, err)
	c, err := decodeUsageConfig(room.UsageConfig)
	require.NoError(t, err)
	require.True(t, c.Insights && c.Transcription)
	booked, err := cw.svc.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(2 * time.Hour), Minutes: 30, Title: "Transcribed", QuoteID: q.Quote.QuoteID, IdempotencyKey: "transcript-sched-0001"})
	require.NoError(t, err)
	b, err := cw.svc.store.bookingByID(ctx, cw.owner, "", booked.ID)
	require.NoError(t, err)
	c, err = decodeUsageConfig(b.UsageConfig)
	require.NoError(t, err)
	require.True(t, c.Insights && c.Transcription)
}

func TestTranscribedMeetingTypeTurnsInsightsOn(t *testing.T) {
	cw, k, commerce := commerceFixture(t, "transcript-booking")
	if cw == nil {
		return
	}
	ctx := context.Background()
	token, key := k.result.Session.Token, k.result.Account.AccountID
	commerceVerified(t, cw, k)
	settings := callrules.BookingPageSettings{Title: "Studio", Published: true, TimeZone: "America/Phoenix",
		Types: []callrules.BookingType{{ID: "talk", Title: "Recorded talk", Format: "working-session", ParticipantLimit: 3, Durations: []int{30}, Transcription: true}}}
	for day := range 7 {
		settings.Hours = append(settings.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	pub := callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &settings}
	_, err := cw.svc.BookingPage(ctx, cw.ref, token, pub)
	require.Equal(t, "transcription_unavailable", callrules.ReasonOf(err))
	transcriptProcessing(t, cw, 1)
	host, err := cw.svc.BookingPage(ctx, cw.ref, token, pub)
	require.NoError(t, err)
	pageID := host.Settings.PageID
	page, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "page", PageID: pageID})
	require.NoError(t, err)
	require.True(t, page.Page.Types[0].Transcription)
	slots, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "talk", DurationMinutes: 30})
	require.NoError(t, err)
	svc := allowanceReplica(t, cw)
	svc.commerce = func() CommerceConfig { return *commerce }
	got, err := svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "book", PageID: pageID, TypeID: "talk", Start: slots.Slots[0], DurationMinutes: 30, InviteeName: "Taylor", TimeZone: "UTC", RequestID: "7b1c2a5e-3f0d-4c55-9a56-0f1d5a1d7a10"})
	require.NoError(t, err)
	row, err := cw.svc.store.bookingByID(ctx, cw.owner, "", got.Booking.ID)
	require.NoError(t, err)
	c, err := decodeUsageConfig(row.UsageConfig)
	require.NoError(t, err)
	require.True(t, c.Insights && c.Transcription)
}

func TestAccountSnapshotOffersTranscription(t *testing.T) {
	cw, k, commerce := commerceFixture(t, "transcript-capability")
	if cw == nil {
		return
	}
	ctx := context.Background()
	snap := func() callrules.AccountCapabilities {
		out, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, nil)
		require.NoError(t, err)
		return out.Capabilities
	}
	c := snap()
	require.True(t, c.Insights)
	require.False(t, c.Transcription)
	transcriptProcessing(t, cw, 1)
	require.True(t, snap().Transcription)
	commerce.ValidUntil = cw.clock.Now().Add(-time.Hour)
	c = snap()
	require.False(t, c.Insights)
	require.False(t, c.Transcription)
}

// Design 2026-11-29-transcripts section 1: a supervised family call is never
// transcribed, whichever way the configuration reaches the engine.
func TestFamilyCallRefusesTranscription(t *testing.T) {
	t.Setenv("MEMQL_CALLS_FAMILY_MODE", "mock")
	cw, k, _ := commerceFixture(t, "transcript-family")
	if cw == nil {
		return
	}
	ctx := context.Background()
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	_, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.AccountID, ParticipantLimit: 4, DurationMinutes: 60, ParticipationMode: familyMode, Insights: true, Transcription: true})
	require.Equal(t, "family_features_unavailable", callrules.ReasonOf(err))
	_, err = cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.AccountID, ParticipantLimit: 4, DurationMinutes: 60, ParticipationMode: familyMode, Transcription: true})
	require.Equal(t, "family_features_unavailable", callrules.ReasonOf(err), "the family rule, asked before transcription_requires_insights")
	// The opening path asks the same family rule as it asks for Insights.
	cfg := callrules.CallConfiguration{ParticipationMode: familyMode, ParticipantLimit: 4, DurationMinutes: 60, RateVersion: callrules.GuidanceRateVersion, Insights: true, Transcription: true}
	_, _, err = cw.svc.configuredFunding(ctx, cw.ref, k.result.Account.AccountID, "", cfg, cw.clock.Now())
	require.Equal(t, "family_features_unavailable", callrules.ReasonOf(err))
	cfg.Insights = false
	cfg.RateVersion = callrules.PreviewRateVersion
	_, _, err = cw.svc.configuredFunding(ctx, cw.ref, k.result.Account.AccountID, "", cfg, cw.clock.Now())
	require.Equal(t, "family_features_unavailable", callrules.ReasonOf(err))
}

// Controller ruling: a booked transcribed call whose site later turns processing
// off refuses to open (transcription_unavailable) rather than opening untranscribed.
// The page stays published and new bookings of the type are refused.
func TestTranscriptionTurnedOffAfterPublish(t *testing.T) {
	cw, k, commerce := commerceFixture(t, "transcript-turned-off")
	if cw == nil {
		return
	}
	ctx := context.Background()
	token, key := k.result.Session.Token, k.result.Account.AccountID
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	settings := callrules.BookingPageSettings{Title: "Studio", Published: true, TimeZone: "America/Phoenix",
		Types: []callrules.BookingType{{ID: "talk", Title: "Recorded talk", Format: "working-session", ParticipantLimit: 3, Durations: []int{30}, Transcription: true}}}
	for day := range 7 {
		settings.Hours = append(settings.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	host, err := cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &settings})
	require.NoError(t, err)
	pageID := host.Settings.PageID
	slots, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "talk", DurationMinutes: 30})
	require.NoError(t, err)
	svc := allowanceReplica(t, cw)
	svc.commerce = func() CommerceConfig { return *commerce }
	book := func(i int, id string) (callrules.BookingPageResult, error) {
		return svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "book", PageID: pageID, TypeID: "talk", Start: slots.Slots[i], DurationMinutes: 30, InviteeName: "Taylor", TimeZone: "UTC", RequestID: id})
	}
	// The second booking takes the first slot that starts once the first booking ends:
	// the slot grid is finer than the meeting, so the next slot can overlap the first
	// booking (late in the page's day the first two slots are both tomorrow morning) and
	// would be refused slot_unavailable before the refusal this test is about.
	first, err := time.Parse(time.RFC3339, slots.Slots[0])
	require.NoError(t, err)
	later := -1
	for i, raw := range slots.Slots {
		at, err := time.Parse(time.RFC3339, raw)
		require.NoError(t, err)
		if !at.Before(first.Add(30 * time.Minute)) {
			later = i
			break
		}
	}
	require.Positive(t, later, "no slot starts after the first booking ends")
	booked, err := book(0, "9a1c2a5e-3f0d-4c55-9a56-0f1d5a1d7a11")
	require.NoError(t, err)
	transcriptProcessing(t, cw, 0)
	before := len(cw.rowsOf(scheduledCallConcept))
	_, err = book(later, "9a1c2a5e-3f0d-4c55-9a56-0f1d5a1d7a12")
	require.Equal(t, "transcription_unavailable", callrules.ReasonOf(err))
	require.Len(t, cw.rowsOf(scheduledCallConcept), before, "a refused booking writes nothing")
	page, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "page", PageID: pageID})
	require.NoError(t, err)
	require.Len(t, page.Page.Types, 1, "the page stays published")
	start, err := time.Parse(time.RFC3339, booked.Booking.Start)
	require.NoError(t, err)
	// The first slot can be tomorrow morning, past the fixture's one-hour commerce
	// envelope, which would refuse the opening admission_stale first.
	commerce.ValidUntil = start.Add(time.Hour)
	cw.advanceTo(start)
	_, _, err = cw.joinBy(callrules.JoinBody{Token: strings.Split(booked.Booking.GuestURL, "#j=")[1]})
	require.Equal(t, "transcription_unavailable", callrules.ReasonOf(err))
}
