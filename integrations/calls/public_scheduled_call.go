package calls

import (
	"context"
	"encoding/json"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// A single versioned scheduledCall write commits the guest receipt and Skill
// with the time and the host's funded configuration. Opening still uses the
// regular scheduled-call join, funding reservation, consent and seat checks.
type publishedBookingTerms struct {
	// The display title is resolved from the host library at publication.
	SkillTitle     string `json:"-"`
	Metadata       string `json:"metadata"`
	SkillID        string `json:"skillId,omitempty"`
	SkillVersion   int    `json:"skillVersion,omitempty"`
	HasFacilitator bool   `json:"hasFacilitator,omitempty"`
}

func readPublishedBooking(b bookingRow) (publishedBookingTerms, error) {
	var terms publishedBookingTerms
	if b.PublicBooking == "" || json.Unmarshal([]byte(b.PublicBooking), &terms) != nil || terms.Metadata == "" ||
		(terms.SkillID == "" && (terms.SkillVersion != 0 || terms.HasFacilitator)) ||
		(terms.SkillID != "" && (!callrules.ValidWorkflowID(terms.SkillID) || terms.SkillVersion < 1)) {
		return terms, accountRefusal("booking_unavailable")
	}
	return terms, nil
}

func publicBookingMetadata(b bookingRow) string {
	terms, err := readPublishedBooking(b)
	if err != nil {
		return ""
	}
	return terms.Metadata
}

func publicBookingBinding(b bookingRow) (*callrules.WorkflowBinding, error) {
	terms, err := readPublishedBooking(b)
	if err != nil {
		return nil, err
	}
	if !workflowBookingUsable(b) || terms.SkillID == "" {
		return nil, nil
	}
	c, err := decodeUsageConfig(b.UsageConfig)
	if err != nil || !c.Insights {
		return nil, accountRefusal("workflow_insights_required")
	}
	return &callrules.WorkflowBinding{BookingID: b.ID, SkillID: terms.SkillID, Version: terms.SkillVersion, Revision: 1,
		HostFacilitates: terms.HasFacilitator, Bindings: map[string]string{}}, nil
}

// The published offer supplies authority only for this fixed configuration.
// Recheck the payer's durable credential, funding and account policy without
// creating a host session for the caller or depending on a publisher's cookie.

func (s *Service) publicBookingPayer(ctx context.Context, site callrules.SiteRef, key string) (callrules.Policy, error) {
	p, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return p, err
	}
	if !p.SimulatedFunding || !p.CallConfiguration {
		return p, accountRefusal("call_configuration_disabled")
	}
	k, err := s.store.keyByID(ctx, site.OwnerUserID, site.AccountID, key)
	if err != nil {
		return p, err
	}
	if k == nil || k.Kind != "guest" || k.SiteID != site.SiteID || !keyActive(k.Status) || k.UserHandle == "" {
		return p, accountRefusal("key_unavailable")
	}
	if c := s.commerceConfig(site.SiteID); c.enabled() {
		if err := c.admission(s.now()); err != nil {
			return p, err
		}
	}
	if err := s.commerceAdultAllowed(ctx, site, key); err != nil {
		return p, err
	}
	wallet, err := s.simulatedWallet(ctx, site.OwnerUserID, site.AccountID, site.SiteID, key)
	if err != nil {
		return p, err
	}
	eligible, err := s.usagePreviewEligible(ctx, site, key, wallet, p)
	if err != nil {
		return p, err
	}
	if !eligible {
		return p, fundingConflict("insufficient_balance")
	}
	return p, nil
}

func (s *Service) publicSkillTerms(ctx context.Context, site callrules.SiteRef, key, skillID string, skillVersion, seats int) (publishedBookingTerms, error) {
	terms := publishedBookingTerms{SkillID: skillID, SkillVersion: skillVersion}
	if skillID == "" && skillVersion == 0 {
		return terms, nil
	}
	d, err := s.workflowDefinition(ctx, site, key, callrules.WorkflowRequest{SkillID: skillID, Version: skillVersion})
	if err != nil {
		return terms, err
	}
	terms.SkillTitle = d.Title
	required := 0
	for _, role := range d.Roles {
		if role.ID == "facilitator" {
			terms.HasFacilitator = true
		}
		if role.Required || role.ID == "facilitator" {
			required++
		}
	}
	if len(d.Resources) > 0 || required > seats {
		return terms, accountRefusal("booking_skill_setup_required")
	}
	return terms, nil
}

// The caller takes the account, key and booking gates together with its page
// gate. The key gate is shared by direct Schedule/Reschedule, and the booking
// gate by joins and cancellation, across replicas. operation identifies this
// confirmed change and yields a fresh pair of links on every successful move.
func (s *Service) publicScheduledWrite(ctx context.Context, site callrules.SiteRef, key, id, operation string, start time.Time, title string, config callrules.CallConfiguration, skillID string, skillVersion int, metadata string, create bool, timing callrules.BookingAvailabilityRules) (*bookingRow, error) {
	if metadata == "" || operation == "" || !callrules.ValidWorkflowID(id) || config.ParticipantLimit < 2 || config.Resources || config.Insights != (skillID != "" || config.Transcription) || config.ParticipationMode == familyMode {
		return nil, callrules.ErrInvalid
	}
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	p, err := s.publicBookingPayer(ctx, site, key)
	if err != nil {
		return nil, err
	}
	if err = configuredPolicyAllows(p, config); err != nil {
		return nil, err
	}
	if config.Insights {
		if err = s.commerceConfig(site.SiteID).admission(s.now()); err != nil {
			return nil, err
		}
	}
	terms, err := s.publicSkillTerms(ctx, site, key, skillID, skillVersion, config.ParticipantLimit)
	if err != nil {
		return nil, err
	}
	terms.Metadata = metadata
	raw, _ := json.Marshal(terms)
	b, err := s.store.bookingByID(ctx, owner, siteAccount, id)
	if err != nil {
		return nil, err
	}
	if !create && (b == nil || b.SiteID != site.SiteID || b.KeyID != key || b.PublicBooking == "") {
		return nil, callrules.ErrNotFound
	}
	if create && b != nil {
		return nil, fundingConflict("idempotency_conflict")
	}
	if b != nil {
		prior, e := readPublishedBooking(*b)
		if e != nil {
			return nil, e
		}
		if prior.SkillID != skillID || prior.SkillVersion != skillVersion || b.UsageConfig != encodeUsageConfig(config) {
			return nil, accountRefusal("booking_terms_changed")
		}
		if err = s.publicBookingEditable(ctx, site, *b); err != nil {
			return nil, err
		}
	}
	want, err := checkBooking(callrules.ScheduleRequest{Start: start, Minutes: config.DurationMinutes, Title: title})
	if err != nil {
		return nil, err
	}
	p.MaxScheduledMinutes = 1440 // same configured-duration policy as configuredSchedule
	span := want.span(p)
	now := s.now()
	if err = s.checkConfiguredBookingSlot(ctx, site, key, id, now, span, p, config, timing); err != nil {
		return nil, err
	}
	// The hold of the booking's next generation precedes the row that names it, under
	// the cluster-wide admission gate the page's caller holds (capacity.go
	// reserveBooking); a move's old generation goes after the row.
	var previous bookingRow
	generation := 0
	if b != nil {
		previous = *b
		generation = b.CapacityGeneration + 1
	}
	if _, err = s.reserveBooking(ctx, bookingRow{ID: id, SiteID: site.SiteID, Start: span.Start, End: span.End, CapacityGeneration: generation}, callrules.ConfiguredLoad(config), now, p); err != nil {
		return nil, err
	}
	pepper, err := s.pepperOr(ctx, callrules.ErrNotFound)
	if err != nil {
		return nil, err
	}
	linkOp := callrules.HistoryDigest(pepper, "published-booking-call-links", site.SiteID, key, id, operation)
	links := configuredLinks(pepper, linkOp)
	guestDigest, hostDigest := callrules.Digest(pepper, []byte(links.GuestToken)), callrules.Digest(pepper, []byte(links.HostToken))
	buffered := timing.BufferedInterval(span)
	if create {
		host, e := s.store.publicHost(ctx, owner, siteAccount, site.SiteID)
		if e != nil {
			return nil, e
		}
		n := newBooking{ID: id, SiteID: site.SiteID, KeyID: key, Start: span.Start, End: span.End, Title: callTitle(want.title, span.Start), CalendarUID: id + "@" + host,
			GuestDigest: guestDigest, HostDigest: hostDigest, UsageConfig: encodeUsageConfig(config), UsageOperation: linkOp, PublicBooking: string(raw), CapacityGeneration: generation, UsageReservedCents: bookingReserve(config)}
		if timing.BufferBeforeMinutes != 0 || timing.BufferAfterMinutes != 0 {
			n.BufferedStart, n.BufferedEnd = buffered.Start, buffered.End
		}
		err = s.store.createBooking(ctx, owner, siteAccount, n, now)
	} else {
		err = s.store.updateBooking(ctx, owner, siteAccount, *b, map[string]any{"capacityGeneration": generation, "usageReservedCents": bookingReserve(config), "start": span.Start, "end": span.End, "bufferedStart": buffered.Start, "bufferedEnd": buffered.End, "guestDigest": guestDigest, "hostDigest": hostDigest, "usageOperation": linkOp, "publicBooking": string(raw)}, memql.VersionTimeAfter(b.Version, now))
	}
	if err != nil {
		return nil, err
	}
	if !create {
		s.releaseBookingQuietly(ctx, previous)
	}
	written, err := s.store.bookingByID(ctx, owner, siteAccount, id)
	if err == nil && written == nil {
		return nil, accountRefusal("booking_unavailable")
	}
	return written, err
}

func (s *Service) publicBookingEditable(ctx context.Context, site callrules.SiteRef, b bookingRow) error {
	room, err := s.bookedRoom(ctx, site.OwnerUserID, site.AccountID, b)
	if err != nil {
		return err
	}
	switch standing(b, room, s.now()) {
	case callrules.BookingStarted:
		return callrules.Refuse(callrules.ErrConflict, callrules.ReasonStarted, "the call has started")
	case callrules.BookingEnded:
		return callrules.Refuse(callrules.ErrEnded, callrules.ReasonCallEnded, "the call has ended")
	case callrules.BookingCancelled:
		return callrules.Refuse(callrules.ErrEnded, callrules.ReasonCancelled, "the booking was cancelled")
	}
	return nil
}

func (s *Service) publicScheduledCancel(ctx context.Context, site callrules.SiteRef, key string, b *bookingRow, metadata string) error {
	if metadata == "" || b == nil || b.SiteID != site.SiteID || b.KeyID != key || b.PublicBooking == "" {
		return callrules.ErrNotFound
	}
	if b.status() == callrules.BookingCancelled {
		// A retried cancel heals a hold an earlier one failed to remove.
		s.releaseBookingQuietly(ctx, *b)
		return nil
	}
	if err := s.publicBookingEditable(ctx, site, *b); err != nil {
		return err
	}
	terms, err := readPublishedBooking(*b)
	if err != nil {
		return err
	}
	terms.Metadata = metadata
	raw, _ := json.Marshal(terms)
	if err := s.store.updateBooking(ctx, site.OwnerUserID, site.AccountID, *b, map[string]any{"status": callrules.BookingCancelled, "publicBooking": string(raw)}, memql.VersionTimeAfter(b.Version, s.now())); err != nil {
		return err
	}
	// The hold goes after the row that says the call is cancelled. The caller holds
	// commerceGlobalGate, as every booking-page and host cancel does.
	s.releaseBookingQuietly(ctx, *b)
	return nil
}

// Separate projections keep host authority out of the guest response type.
func (s *Service) publicScheduledGuestLink(ctx context.Context, site callrules.SiteRef, b bookingRow) (string, error) {
	host, links, err := s.publicScheduledLinks(ctx, site, b)
	if err != nil {
		return "", err
	}
	return callrules.GuestLink(host, links.GuestToken), nil
}

func (s *Service) publicScheduledHostLink(ctx context.Context, site callrules.SiteRef, b bookingRow) (string, error) {
	host, links, err := s.publicScheduledLinks(ctx, site, b)
	if err != nil {
		return "", err
	}
	return callrules.HostLink(host, links.GuestToken, links.HostToken), nil
}

func (s *Service) publicScheduledLinks(ctx context.Context, site callrules.SiteRef, b bookingRow) (string, callrules.CallLinks, error) {
	if b.PublicBooking == "" || b.SiteID != site.SiteID || b.UsageOperation == "" || !workflowBookingUsable(b) {
		return "", callrules.CallLinks{}, callrules.ErrNotFound
	}
	pepper, err := s.pepperOr(ctx, callrules.ErrNotFound)
	if err != nil {
		return "", callrules.CallLinks{}, err
	}
	host, err := s.store.publicHost(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	return host, configuredLinks(pepper, b.UsageOperation), err
}
