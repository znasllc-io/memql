package calls

import (
	"context"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

func (s *Service) startConfigured(ctx context.Context, sess callrules.Session, body callrules.StartBody, h keyHolder, p callrules.Policy, title, name string, confirm callrules.Confirmation) (callrules.StartResult, error) {
	operation, err := configuredOperation(h.pepper, h.site.SiteID, h.row.KeyID, "start", body.IdempotencyKey)
	if err != nil {
		return callrules.StartResult{}, err
	}
	digest := configuredRequestDigest(h.pepper, "start", body)
	links := configuredLinks(h.pepper, operation)
	// A durable room is the operation receipt and reservation. Resolve it before
	// quote expiry: a committed start whose response was lost must replay.
	existing, err := s.store.roomByID(memql.ContextWithFreshRead(ctx), h.site.OwnerUserID, h.site.AccountID, operation)
	if err != nil {
		return callrules.StartResult{}, err
	}
	if existing != nil {
		return s.configuredStartAnswer(ctx, sess, h, *existing, digest, links)
	}
	c, err := s.readCallQuote(h, body.QuoteID, false)
	if err != nil {
		return callrules.StartResult{}, err
	}
	// A quote taken while verified is judged again when it is used, and before any
	// media room is placed: resource sharing and a supervised family call keep the
	// completed age check. commerceOpeningAllowed asks it again under the gates
	// (through familyConfigurationAllowed for a family call), but only after a media
	// room is placed; asking here first keeps a refused start from placing one.
	// Regressions: TestResourceSharingNeedsTheAgeCheck and
	// TestStaleFamilyQuoteRefusedBeforeMediaRoom (age_check_scope_db_test.go).
	if c.Resources || c.ParticipationMode == familyMode {
		if err = s.commerceAdultAllowed(memql.ContextWithFreshRead(ctx), h.site, h.row.KeyID); err != nil {
			return callrules.StartResult{}, err
		}
	}
	if err = configuredPolicyAllows(p, c); err != nil {
		return callrules.StartResult{}, err
	}
	// The transcript agreement (design 2026-11-29-transcripts section 2): the host of a
	// transcribed call agrees at Start like anyone else at a join. Asked before a media
	// room is placed, so a refused start takes no lock and places no room; openRoom asks it
	// again under the gates. A replayed start answered above carried it the first time.
	if err = transcriptConsentAllowed(c, nil, confirm); err != nil {
		return callrules.StartResult{}, err
	}
	if refused, err := s.openRefusal(ctx, h.site, h.row.KeyID, h.row, true); err != nil {
		// A sibling may have committed after the first operation lookup.
		if won, e := s.store.roomByID(memql.ContextWithFreshRead(ctx), h.site.OwnerUserID, h.site.AccountID, operation); e == nil && won != nil {
			return s.configuredStartAnswer(ctx, sess, h, *won, digest, links)
		}
		return callrules.StartResult{Join: refused}, err
	}
	var familyRelease func()
	if c.ParticipationMode == familyMode {
		familyRelease, err = s.gates(ctx, familyMediaGate(operation))
		if err != nil {
			return callrules.StartResult{}, err
		}
		defer func() {
			if familyRelease != nil {
				familyRelease()
			}
		}()
		if existing, e := s.store.roomByID(memql.ContextWithFreshRead(ctx), h.site.OwnerUserID, h.site.AccountID, operation); e != nil {
			return callrules.StartResult{}, e
		} else if existing != nil {
			familyRelease()
			familyRelease = nil
			return s.configuredStartAnswer(ctx, sess, h, *existing, digest, links)
		}
	}
	p.MaxPeople, p.MaxAgents = c.ParticipantLimit, 0
	// Each family placement attempt gets a never-reused physical name. A timed-out
	// provider create may finish late; no token was ever issued for that attempt.
	mediaName := operation
	if c.ParticipationMode == familyMode {
		mediaName = id.NewShortId()
	}
	placed, refused, err := s.placeNamedRoom(ctx, p, mediaName)
	if err != nil {
		return callrules.StartResult{Join: refused}, err
	}
	identity, err := callrules.NewToken(s.random, identityBytes)
	if err != nil {
		return callrules.StartResult{}, err
	}
	ask := joinAsk{name: name, confirm: confirm, asHost: true, pepper: h.pepper, token: sess.Token}
	_, _, err = s.startGated(ctx, h, p, placed.server, ask, roomOpening{roomID: operation, mediaRoom: placed.roomID, identity: identity, keyID: h.row.KeyID, host: true, class: callrules.ClassNewCall, title: title, guestDigest: callrules.Digest(h.pepper, []byte(links.GuestToken)), hostDigest: callrules.Digest(h.pepper, []byte(links.HostToken)), configuration: &c, quoteID: body.QuoteID, usageOperation: operation, usageDigest: digest})
	if err != nil {
		return callrules.StartResult{}, err
	}
	existing, err = s.store.roomByID(memql.ContextWithFreshRead(ctx), h.site.OwnerUserID, h.site.AccountID, operation)
	if err != nil || existing == nil {
		return callrules.StartResult{}, err
	}
	if familyRelease != nil {
		familyRelease()
		familyRelease = nil
	}
	return s.configuredStartAnswer(ctx, sess, h, *existing, digest, links)
}
func (s *Service) configuredStartAnswer(ctx context.Context, sess callrules.Session, h keyHolder, r roomRow, digest string, links callrules.CallLinks) (callrules.StartResult, error) {
	if r.SiteID != h.site.SiteID || r.KeyID != h.row.KeyID || r.UsageDigest != digest || r.FundingMode != usageMeteredMode {
		return callrules.StartResult{}, fundingConflict("idempotency_conflict")
	}
	if !r.open() {
		return callrules.StartResult{}, callrules.ErrEnded
	}
	current, err := s.store.sessionByID(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.ID)
	if err != nil {
		return callrules.StartResult{}, err
	}
	if current == nil || current.RoomID != r.ID {
		return callrules.StartResult{}, fundingConflict("call_already_started")
	}
	join, err := s.Queue(ctx, sess)
	return callrules.StartResult{Call: links, Join: join}, err
}

// A crash before the final room insert can leave the ordered session/seat/queue
// writes, and the room's capacity hold, which is written after them, before the room row
// (service.go openRoom; capacity_open.go).
// No media token has been issued. Before retrying the same deterministic room id, retire
// those orphan seats so they cannot become phantom occupants when the room is finally
// created. The hold needs nothing: the retry's ledger decision leaves the room's own hold
// out (standingHolds) and writes it again, an upsert on the room. The payer+room+server
// gates exclude a simultaneous winning insert.
func (s *Service) retireUnopenedSeats(ctx context.Context, owner, siteAccount, roomID string) error {
	seats, err := s.store.seatsForRoom(ctx, owner, siteAccount, roomID)
	if err != nil {
		return err
	}
	now := s.now()
	for _, seat := range seats {
		if seat.placed() {
			if err = s.store.updateSeat(ctx, owner, siteAccount, seat, map[string]any{"status": seatLeft, "leftAt": now}, memql.VersionTimeAfter(seat.Version, now)); err != nil {
				return err
			}
		}
	}
	entries, err := s.store.queueEntriesForRoom(ctx, owner, siteAccount, roomID)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.waiting() {
			if err = s.store.updateQueueEntry(ctx, owner, siteAccount, entry, entryExpired, time.Time{}, memql.VersionTimeAfter(entry.Version, now)); err != nil {
				return err
			}
		}
	}
	return nil
}
