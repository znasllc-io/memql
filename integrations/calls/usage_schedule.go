package calls

import (
	"context"
	"encoding/json"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func (s *Service) configuredSchedule(ctx context.Context, h keyHolder, req callrules.ScheduleRequest, callID string) (callrules.ScheduledCall, error) {
	none := callrules.ScheduledCall{}
	operation, err := configuredOperation(h.pepper, h.site.SiteID, h.row.KeyID, "booking", req.IdempotencyKey)
	if err != nil {
		return none, err
	}
	digest := configuredRequestDigest(h.pepper, "booking", struct {
		ID      string
		Request callrules.ScheduleRequest
	}{callID, req})
	isNew := callID == ""
	if isNew {
		callID = operation
	}
	host, err := s.store.publicHost(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID)
	if err != nil {
		return none, err
	}
	release, err := s.calendarBookingGates(ctx, h.site, h.row.KeyID, accountGate(h.row.KeyID), keyGate(h.row.KeyID), bookingGate(callID), commerceGlobalGate)
	if err != nil {
		return none, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	if err := s.delegatedEffectAllowed(fresh, h.site, h.row.KeyID); err != nil {
		return none, err
	}
	now := s.now()
	owner := h.site.OwnerUserID
	siteAccount := h.site.AccountID
	if err = s.heldKeyForCancellation(fresh, h, now); err != nil {
		return none, err
	}
	current, err := s.store.bookingByID(fresh, owner, siteAccount, callID)
	if err != nil {
		return none, err
	}
	if current != nil && (current.SiteID != h.site.SiteID || current.KeyID != h.row.KeyID) {
		return none, callrules.ErrNotFound
	}
	if current == nil && !isNew {
		return none, callrules.ErrNotFound
	}
	if current != nil && current.PublicBooking != "" {
		return none, accountRefusal("booking_page_management_required")
	}
	if current != nil {
		if err := delegatedBookingAllowed(ctx, current); err != nil {
			return none, err
		}
	}
	prior := map[string]string{}
	if current != nil && current.UsageRequests != "" {
		if json.Unmarshal([]byte(current.UsageRequests), &prior) != nil {
			return none, allowanceUnavailable()
		}
	}
	if current != nil && current.status() == callrules.BookingCancelled {
		return none, callrules.Refuse(callrules.ErrEnded, callrules.ReasonCancelled, "the booking was cancelled")
	}
	if old, ok := prior[operation]; ok {
		if old != digest {
			return none, fundingConflict("idempotency_conflict")
		}
		if current.UsageOperation != operation {
			return none, fundingConflict("operation_superseded")
		}
		return configuredBookingReply(*current, configuredLinks(h.pepper, operation), host), nil
	}
	if isNew && current != nil {
		return none, fundingConflict("idempotency_conflict")
	}
	if len(prior) >= 100 {
		return none, callrules.Refuse(callrules.ErrConflict, "booking_revision_limit", "this booking has reached its local simulation revision limit")
	}
	c, err := s.readCallQuote(h, req.QuoteID, false)
	if err != nil {
		return none, err
	}
	if err = s.familyConfigurationAllowed(fresh, h.site, h.row.KeyID, c); err != nil {
		return none, err
	}
	// Resource sharing keeps the completed age check, here too: a booking is the
	// call it will open, and reschedule reads a fresh quote through this path.
	if c.Resources {
		if err = s.commerceAdultAllowed(fresh, h.site, h.row.KeyID); err != nil {
			return none, err
		}
	}
	if current != nil && current.UsageConfig != "" {
		old, e := decodeUsageConfig(current.UsageConfig)
		if e != nil {
			return none, e
		}
		if (old.ParticipationMode == familyMode) != (c.ParticipationMode == familyMode) {
			return none, accountRefusal("family_policy_immutable")
		}
	}
	if err = s.delegatedConfigurationAllowed(fresh, h.site, h.row.KeyID, c, req.Start); err != nil {
		return none, err
	}
	if req.Minutes != c.DurationMinutes {
		return none, callrules.ErrInvalid
	}
	p, err := s.store.PolicyFor(fresh, owner, siteAccount, h.site.SiteID)
	if err != nil {
		return none, err
	}
	if err = configuredPolicyAllows(p, c); err != nil {
		return none, err
	}
	// A configured booking asks the envelope whether or not it uses Insights or
	// Resources, as the booking page and public bookings do (public_scheduled_call.go):
	// commerce on and an envelope that refuses admission is refused with the envelope's own
	// refusal, not judged against zero limits (engine ledger Ruling 22, G5; quoteCall asks
	// too, and capacityOn refuses again under the gates for the capacity decision).
	if commerce := s.commerceConfig(h.site.SiteID); commerce.enabled() {
		if err = commerce.admission(now); err != nil {
			return none, err
		}
	}
	p.MaxScheduledMinutes = 1440
	want, err := checkBooking(req)
	if err != nil {
		return none, err
	}
	span := want.span(p)
	if current != nil {
		room, e := s.bookedRoom(fresh, owner, siteAccount, *current)
		if e != nil {
			return none, e
		}
		if standing(*current, room, now) != callrules.BookingScheduled {
			return none, callrules.Refuse(callrules.ErrConflict, callrules.ReasonStarted, "only an upcoming call can be rescheduled")
		}
	}
	if err = s.checkConfiguredBookingSlot(fresh, h.site, h.row.KeyID, callID, now, span, p, c, callrules.BookingAvailabilityRules{}); err != nil {
		return none, err
	}
	title := callTitle(want.title, span.Start)
	if current != nil && want.title == "" {
		title = current.Title
	}
	// The capacity hold of this booking's next generation is written before the row
	// that names it, under the cluster-wide admission gate this decision holds
	// (capacity.go reserveBooking). A move's old generation goes after the row.
	var previous bookingRow
	generation := 0
	if current != nil {
		previous = *current
		generation = current.CapacityGeneration + 1
	}
	if _, err = s.reserveBooking(fresh, bookingRow{ID: callID, SiteID: h.site.SiteID, Start: span.Start, End: span.End, CapacityGeneration: generation}, callrules.ConfiguredLoad(c), now, p); err != nil {
		return none, err
	}
	links := configuredLinks(h.pepper, operation)
	prior[operation] = digest
	requests, _ := json.Marshal(prior)
	grantID, _ := ctx.Value(agentCallContext{}).(string)
	fields := map[string]any{"capacityGeneration": generation, "delegationId": grantID, "usageReservedCents": bookingReserve(c), "usageConfig": encodeUsageConfig(c), "usageOperation": operation, "usageDigest": digest, "usageRequests": string(requests), "start": span.Start, "end": span.End, "title": title, "guestDigest": callrules.Digest(h.pepper, []byte(links.GuestToken)), "hostDigest": callrules.Digest(h.pepper, []byte(links.HostToken))}
	if current == nil {
		n := newBooking{DelegationID: grantID, ID: callID, SiteID: h.site.SiteID, KeyID: h.row.KeyID, Title: title, Start: span.Start, End: span.End, CalendarUID: callID + "@" + host, GuestDigest: fields["guestDigest"].(string), HostDigest: fields["hostDigest"].(string), UsageConfig: encodeUsageConfig(c), UsageReservedCents: bookingReserve(c), UsageOperation: operation, UsageDigest: digest, UsageRequests: string(requests), CapacityGeneration: generation}
		if err = s.store.createBooking(fresh, owner, siteAccount, n, now); err != nil {
			return none, err
		}
	} else {
		if err = s.store.updateBooking(fresh, owner, siteAccount, *current, fields, memql.VersionTimeAfter(current.Version, now)); err != nil {
			return none, err
		}
		s.releaseBookingQuietly(fresh, previous)
	}
	b, err := s.store.bookingByID(fresh, owner, siteAccount, callID)
	if err != nil || b == nil {
		return none, err
	}
	// History is projected after the caller releases these gates; the operational
	// booking and immutable quote configuration are already durable.
	return configuredBookingReply(*b, links, host), nil
}
func configuredBookingReply(b bookingRow, links callrules.CallLinks, host string) callrules.ScheduledCall {
	out := scheduledCall(b.ID, callrules.Interval{Start: b.Start, End: b.End}, b.Title, links, host, b.CalendarUID, b.Version)
	if c, e := decodeUsageConfig(b.UsageConfig); e == nil {
		out.Configuration = &c
	}
	return out
}

// Configured bookings share the payer's ordinary busy intervals and available
// wallet balance. A future booking holds time AND sets aside its maximum cost
// (booking_reserve.go); the room's own reserve replaces it when the first join
// opens the room. The caller holds the account and key gates.
func (s *Service) checkConfiguredBookingSlot(ctx context.Context, site callrules.SiteRef, key, except string, now time.Time, span callrules.Interval, p callrules.Policy, c callrules.CallConfiguration, timing callrules.BookingAvailabilityRules) error {
	upcoming, err := s.upcoming(ctx, site.OwnerUserID, site.AccountID, key, now, except)
	if err != nil {
		return err
	}
	if err := upcoming.validate(now, span, p); err != nil {
		return callrules.BookingRefusal(err)
	}
	if timing.BufferBeforeMinutes > 0 || timing.BufferAfterMinutes > 0 {
		occupied := timing.BufferedInterval(span)
		if callrules.ConflictsWith(occupied, upcoming.meetings) || callrules.ConflictsWith(occupied, upcoming.breaks) {
			return callrules.BookingRefusal(callrules.ErrOverlaps)
		}
	}
	if err := s.checkConnectedSlot(ctx, site, key, except, timing.BufferedInterval(span)); err != nil {
		return err
	}
	// Paid reservations (booking_reserve.go): the balance less open rooms' reserves and
	// the key's other upcoming bookings' must cover this booking's maximum cost. The
	// booking's own current reserve is left out, so a move is judged as release then hold.
	// The caller holds the payer's account gate and commerceGlobalGate.
	available, err := s.availableExcept(ctx, site, key, except)
	if err != nil {
		return err
	}
	if available < bookingReserve(c) {
		return fundingConflict("insufficient_balance")
	}
	return nil
}
