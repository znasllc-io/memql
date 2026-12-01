package calls

import (
	"context"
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
	started, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.Quote.QuoteID, IdempotencyKey: "transcript-start-0001"})
	require.NoError(t, err)
	room, err := cw.svc.store.roomByID(ctx, cw.owner, started.Call.ID)
	require.NoError(t, err)
	c, err := decodeUsageConfig(room.UsageConfig)
	require.NoError(t, err)
	require.True(t, c.Insights && c.Transcription)
	booked, err := cw.svc.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(2 * time.Hour), Minutes: 30, Title: "Transcribed", QuoteID: q.Quote.QuoteID, IdempotencyKey: "transcript-sched-0001"})
	require.NoError(t, err)
	b, err := cw.svc.store.bookingByID(ctx, cw.owner, booked.ID)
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
	row, err := cw.svc.store.bookingByID(ctx, cw.owner, got.Booking.ID)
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
