package calls

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/email"
)

func bookingContact(name, address string) (string, bool) {
	if strings.TrimSpace(name) == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", false
	}
	if address == "" {
		return "", true
	}
	return callrules.InvitationRecipient(address)
}

func sealBookingEmail(address string) (string, error) {
	sealed, _, err := secret.Encrypt(address)
	return sealed, err
}

func (s *Service) bookingMailAvailable(ctx context.Context) bool {
	if s.invitationSender == nil {
		return false
	}
	_, err := email.ResolveDeliverySender(ctx, s.invitationSender(), email.SendAs{})
	return err == nil
}

func bookingCalendar(b bookingRow, meta pageBookingMetadata, guest, status string) string {
	cancelled := status == callrules.BookingCancelled
	sequence := len(meta.Moves)
	if cancelled {
		sequence++
		guest = ""
	}
	stamp := meta.ReceiptStamp
	if stamp.IsZero() {
		stamp = b.Version
	}
	return string(callrules.RenderICS(callrules.CalendarEvent{
		UID: b.CalendarUID, Summary: b.Title, Description: b.Title, URL: guest, ProductID: calendarProductID,
		Start: b.Start, End: b.End, Stamp: stamp, Sequence: sequence, Cancelled: cancelled,
	}))
}

func bookingMail(siteHost, recipient string, b bookingRow, meta pageBookingMetadata, confirmation callrules.PublicBooking) email.Message {
	action := "Booking confirmed"
	if confirmation.Status == callrules.BookingCancelled {
		action = "Booking cancelled"
	} else if len(meta.Moves) > 0 {
		action = "Booking rescheduled"
	}
	zone, err := callrules.BookingTimeZone(meta.TimeZone)
	if err != nil {
		zone = time.UTC
	}
	const format = "Mon, 2 Jan 2006 at 15:04 MST (-07:00)"
	text := action + "\n\n" + b.Title + "\n" + b.Start.In(zone).Format(format) + " – " + b.End.In(zone).Format(format) + "\n"
	if confirmation.GuestURL != "" && confirmation.Status != callrules.BookingCancelled {
		text += "\nJoin the call: " + confirmation.GuestURL + "\n"
	}
	text += "\nPrivate booking details and calendar download: https://" + siteHost + "/book/manage#" + confirmation.ManageToken
	message := email.Message{To: recipient, Subject: action + ": " + b.Title, TextBody: text}
	// A booking confirmation is the invitation a booking guest receives, so a transcribed
	// meeting carries the same line (design 2026-11-29-transcripts section 2); a cancellation
	// opens no call and says nothing about one.
	if confirmation.Status != callrules.BookingCancelled && bookingTranscribed(b) {
		message = withTranscribedCallLine(message)
	}
	return message
}

// Run after the booking commits and its gates are released. A sender failure can
// affect only this receipt. Replays use the same attempt for each revision, and
// a stale retry cannot send an invitation to an earlier time or rotated link.
func (s *Service) bookingMailStatus(ctx context.Context, site callrules.SiteRef, pepper []byte, b bookingRow, meta pageBookingMetadata, confirmation callrules.PublicBooking, send bool) string {
	key := callrules.HistoryDigest(pepper, "booking-confirmation", site.SiteID, b.ID, b.UsageOperation, b.status())
	if !send {
		prior, err := s.store.invitationByID(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, key)
		if err != nil || prior == nil {
			return "retryable"
		}
		return bookingReceiptStatus(*prior, s.now())
	}
	authorized := func(fresh context.Context) error {
		current, err := s.store.bookingByID(fresh, site.OwnerUserID, site.AccountID, b.ID)
		if err != nil {
			return err
		}
		if current == nil || current.SiteID != site.SiteID || current.UsageOperation != b.UsageOperation || current.status() != b.status() {
			return callrules.ErrConflict
		}
		var currentMeta pageBookingMetadata
		if json.Unmarshal([]byte(publicBookingMetadata(*current)), &currentMeta) != nil || currentMeta.SealedEmail != meta.SealedEmail {
			return callrules.ErrConflict
		}
		return nil
	}
	build := func(fresh context.Context) (email.Message, error) {
		addr, err := secret.Decrypt(meta.SealedEmail)
		if err != nil {
			return email.Message{}, err
		}
		host, err := s.store.publicHost(fresh, site.OwnerUserID, site.AccountID, site.SiteID)
		if err != nil {
			return email.Message{}, err
		}
		return bookingMail(host, addr, b, meta, confirmation), nil
	}
	result, err := s.deliverInvitation(ctx, invitationMailPolicy, site, b.ID, bookingGate(b.ID), key, authorized, build)
	if err != nil {
		return "retryable"
	}
	return result.Status
}

// A status read performs no provider I/O. Once the sender's bounded attempt
// expires, a durable "attempting" receipt can only be reported as uncertain.
// An explicit confirmation retry can reconcile the provider's outcome.
func bookingReceiptStatus(receipt invitationReceipt, now time.Time) string {
	switch receipt.Status {
	case "sent", "captured", "retryable":
		return receipt.Status
	case "attempting":
		if now.Sub(receipt.AttemptedAt) < invitationSendLimit {
			return "pending"
		}
	}
	return "unknown"
}

func (s *Service) cancelPageBooking(ctx context.Context, site callrules.SiteRef, b *bookingRow, meta *pageBookingMetadata) error {
	meta.ReceiptStamp = s.now().UTC()
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.publicScheduledCancel(ctx, site, b.KeyID, b, string(raw))
}

func (s *Service) notifyHostBookingCancellation(ctx context.Context, h keyHolder, id string) {
	b, err := s.store.bookingByID(memql.ContextWithFreshRead(ctx), h.site.OwnerUserID, h.site.AccountID, id)
	if err != nil || b == nil || b.SiteID != h.site.SiteID || b.KeyID != h.row.KeyID || b.status() != callrules.BookingCancelled {
		return
	}
	var meta pageBookingMetadata
	if json.Unmarshal([]byte(publicBookingMetadata(*b)), &meta) != nil || meta.SealedEmail == "" {
		return
	}
	receipt := callrules.PublicBooking{Status: callrules.BookingCancelled, ManageToken: pageManageToken(h.pepper, h.site.SiteID, b.ID)}
	s.bookingMailStatus(ctx, h.site, h.pepper, *b, meta, receipt, true)
}
