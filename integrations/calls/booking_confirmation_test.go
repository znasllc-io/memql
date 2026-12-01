package calls

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/email"
)

func TestBookingContactAndCalendar(t *testing.T) {
	for _, name := range []string{"", " \t", "\nKai", strings.Repeat("ñ", 65)} {
		_, ok := bookingContact(name, "")
		require.False(t, ok)
	}
	name := strings.Repeat("ñ", 64)
	for _, address := range []string{"Kai <kai@example.test>", "a@b.test\r\nBcc: other@b.test", "x@@y.test", strings.Repeat("a", 65) + "@b.test"} {
		_, ok := bookingContact(name, address)
		require.False(t, ok)
	}
	for _, address := range []string{"", "  Kai@EXAMPLE.TEST  "} {
		got, ok := bookingContact(name, address)
		require.True(t, ok)
		require.Equal(t, strings.ToLower(strings.TrimSpace(address)), got)
	}
	start := time.Date(2030, 11, 3, 6, 30, 0, 0, time.UTC)
	row := bookingRow{ID: "booking", Title: "Intro; a meeting", CalendarUID: "booking@public.test", Start: start, End: start.Add(30 * time.Minute)}
	meta := pageBookingMetadata{TimeZone: "America/New_York", ReceiptStamp: start.Add(-time.Hour)}
	public := callrules.PublicBooking{GuestURL: "https://public.test/#j=guest", ManageToken: "private-capability", Status: callrules.BookingScheduled}
	create := bookingCalendar(row, meta, public.GuestURL, public.Status)
	require.Contains(t, create, "UID:booking@public.test\r\n")
	require.Contains(t, create, "DTSTART:20301103T063000Z\r\nDTEND:20301103T070000Z\r\n")
	require.NotContains(t, create, public.ManageToken)
	msg := bookingMail("public.test", "kai@example.test", row, meta, public)
	require.NoError(t, msg.Validate())
	require.Contains(t, msg.TextBody, "01:30 EST (-05:00)")
	require.Contains(t, msg.TextBody, "/book/manage#private-capability")
	meta.Moves = map[string]string{"one": "digest"}
	require.Contains(t, bookingCalendar(row, meta, public.GuestURL, public.Status), "SEQUENCE:1")
	public.Status = callrules.BookingCancelled
	cancel := bookingCalendar(row, meta, public.GuestURL, public.Status)
	require.Contains(t, cancel, "UID:booking@public.test")
	require.Contains(t, cancel, "SEQUENCE:2\r\nSTATUS:CANCELLED")
	require.NotContains(t, cancel, "#j=")
	require.NotContains(t, bookingMail("public.test", "kai@example.test", row, meta, public).TextBody, "#j=")
}

func TestPublicBookingConfirmationEmailAcrossRevisions(t *testing.T) {
	cw, k, _ := commerceFixture(t, "booking-mail")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	ctx := context.Background()
	// A controlled sender exercises the native receipt, retry and reconciliation path without external email.
	mail := &invitationMail{}
	svc := cw.svc.WithInvitationSender(func() email.Sender { return mail })
	t.Cleanup(func() {
		for _, site := range cw.sites {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?, ?)", invitationConcept, invitationBudgetConcept).Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
		}
	})
	settings := callrules.BookingPageSettings{Title: "Office hours", Published: true, TimeZone: "UTC", Types: []callrules.BookingType{{ID: "intro", Format: "one-on-one", Title: "Introduction", Durations: []int{15}}}}
	for d := range 7 {
		settings.Hours = append(settings.Hours, callrules.BookingHours{Weekday: d, Start: "08:00", End: "18:00"})
	}
	host, err := svc.BookingPage(ctx, cw.ref, k.result.Session.Token, callrules.BookingPageRequest{Action: "publish", AccountID: k.result.Account.AccountID, Settings: &settings})
	require.NoError(t, err)
	do := func(req callrules.BookingPageRequest) callrules.BookingPageResult {
		t.Helper()
		out, err := svc.BookingPage(ctx, cw.ref, "", req)
		require.NoError(t, err)
		return out
	}
	pid := host.Settings.PageID
	require.True(t, do(callrules.BookingPageRequest{Action: "page", PageID: pid}).Page.EmailConfirmation)
	query := callrules.BookingPageRequest{Action: "slots", PageID: pid, TypeID: "intro", DurationMinutes: 15}
	slots := do(query).Slots
	require.Greater(t, len(slots), 4)
	req := callrules.BookingPageRequest{Action: "book", PageID: pid, Start: slots[0], TypeID: "intro", DurationMinutes: 15, TimeZone: "Asia/Tokyo", RequestID: "58af406b-24cf-4a71-94a9-07f065fd190a", InviteeName: "  Taylor  ", ConfirmationEmail: "Taylor@EXAMPLE.TEST"}
	mail.reserveErr = errors.New("mail transport temporarily busy")
	b := do(req).Booking
	require.Equal(t, "retryable", b.ConfirmationStatus)
	require.NotEmpty(t, b.ManageToken)
	require.NotEmpty(t, b.ICS)
	require.Zero(t, mail.count())
	retry := callrules.BookingPageRequest{Action: "retry_confirmation", ManageToken: b.ManageToken}
	mail.reserveErr = nil
	require.Equal(t, "sent", do(retry).Booking.ConfirmationStatus)
	require.Equal(t, "sent", do(req).Booking.ConfirmationStatus)
	require.Equal(t, 1, mail.count())
	view, err := svc.BookingPage(ctx, cw.ref, k.result.Session.Token, callrules.BookingPageRequest{Action: "settings", AccountID: k.result.Account.AccountID})
	require.NoError(t, err)
	require.Len(t, view.Upcoming, 1)
	require.Equal(t, "Taylor", view.Upcoming[0].InviteeName)
	altered := req
	altered.ConfirmationEmail = "other@example.test"
	_, err = svc.BookingPage(ctx, cw.ref, "", altered)
	require.ErrorContains(t, err, "idempotency_conflict")
	saved, err := svc.store.bookingByID(ctx, cw.ref.OwnerUserID, cw.ref.AccountID, b.ID)
	require.NoError(t, err)
	require.NotContains(t, strings.ToLower(saved.PublicBooking), "@example.test")
	publicJSON, err := json.Marshal(b)
	require.NoError(t, err)
	require.NotContains(t, string(publicJSON), "Taylor")
	require.NotContains(t, string(publicJSON), "hostUrl")
	move := callrules.BookingPageRequest{Action: "move", ManageToken: b.ManageToken, Start: slots[3], TimeZone: "America/Phoenix", RequestID: "c562ba11-8707-4a04-99b5-e0cc07962f13"}
	m := do(move).Booking
	require.Equal(t, 2, mail.count())
	require.NotEqual(t, b.GuestURL, m.GuestURL)
	require.Equal(t, m.ICS, do(move).Booking.ICS)
	require.Equal(t, 2, mail.count())
	cancel := callrules.BookingPageRequest{Action: "cancel", ManageToken: b.ManageToken}
	c := do(cancel).Booking
	require.Equal(t, 3, mail.count())
	require.Contains(t, c.ICS, "STATUS:CANCELLED")
	require.Equal(t, c.ICS, do(cancel).Booking.ICS)
	require.Equal(t, 3, mail.count())
	for i, msg := range mail.messages {
		require.Equal(t, "taylor@example.test", msg.To)
		require.Contains(t, msg.TextBody, b.ManageToken)
		require.NotContains(t, msg.TextBody, "&h=")
		if i == 2 {
			require.NotContains(t, msg.TextBody, "#j=")
		} else {
			require.Contains(t, msg.TextBody, "#j=")
		}
	}
	require.Contains(t, mail.messages[1].Subject, "rescheduled")
	require.Contains(t, mail.messages[2].Subject, "cancelled")

	// Run the same booking service through the native encrypted capture sender, without dialing a recipient.
	capture := bookingTestCaptureSender(t, cw)
	svc = cw.svc.WithInvitationSender(func() email.Sender { return capture })
	req.RequestID = "6cff587a-8291-41ab-aa33-7dc827cc55e3"
	req.Start = slots[4]
	req.ConfirmationEmail = "booking-capture@example.test"
	captured := do(req).Booking
	require.Equal(t, "captured", captured.ConfirmationStatus)
	require.Equal(t, captured, do(req).Booking)
	hostSession := callrules.Session{Site: cw.ref, Token: k.result.Session.Token}
	require.NoError(t, svc.Cancel(ctx, hostSession, captured.ID))
	require.NoError(t, svc.Cancel(ctx, hostSession, captured.ID))
	cancelled := do(callrules.BookingPageRequest{Action: "manage", ManageToken: captured.ManageToken}).Booking
	require.Equal(t, "captured", cancelled.ConfirmationStatus)
	require.Equal(t, callrules.BookingCancelled, cancelled.Status)
	var stored []memorynodes.MemoryNode
	require.NoError(t, cw.db.NewSelect().Model(&stored).Where("concept = ?", "v1:email:capturedMessage").Scan(ctx))
	found := 0
	for _, row := range stored {
		var payload map[string]any
		require.NoError(t, json.Unmarshal(row.Payload, &payload))
		sealed, _ := payload["encryptedValue"].(string)
		plain, err := secret.Decrypt(sealed)
		if err != nil {
			continue
		}
		var actual email.Message
		require.NoError(t, json.Unmarshal([]byte(plain), &actual))
		if actual.To != req.ConfirmationEmail || !strings.Contains(actual.TextBody, captured.ManageToken) {
			continue
		}
		found++
		id := row.ID
		t.Cleanup(func() {
			_, _ = cw.db.NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where("concept = ? AND id = ?", "v1:email:capturedMessage", id).Exec(context.Background())
		})
		if strings.Contains(actual.Subject, "cancelled") {
			require.NotContains(t, actual.TextBody, captured.GuestURL)
		} else {
			require.Contains(t, actual.TextBody, captured.GuestURL)
		}
		require.NotContains(t, actual.TextBody, "&h=")
		require.NotContains(t, string(row.Payload), req.ConfirmationEmail)
	}
	require.Equal(t, 2, found)

}
