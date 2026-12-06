package calls

import (
	"context"
	"sort"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// booking_reserve.go -- paid reservations (design 2026-11-30-calls-capacity.md,
// "Paid reservations", owner decision 11). A booking takes its configuration's maximum
// cost from its payer's available balance into reserve; a cancellation, a call that never
// opens, or time not used returns it.
//
// WHERE THE RESERVE LIVES. On the booking row (usageReservedCents), not in the wallet
// journal: no money moves, it is set aside exactly as an open metered room's reserve is
// (usageWalletAmounts), and settlement at the end of a call is unchanged.
//
// WHEN A BOOKING COUNTS. While it is scheduled and its booked end is ahead, and in one
// more case, the hand-over below. It leaves the count by a fact already on its row, on
// its room's row or on the clock, never by a second write that could fail: cancelled and
// ended change its status, and an unopened booking's end passes. So an unopened booking
// releases at its end with no sweep, and a failed release write cannot strand a reserve.
//
// THE HAND-OVER TO THE ROOM. Opening marks the booking started and then writes the room
// (the file note's write order: the booking is marked started after the seat and before
// the room), and the room's own reserve is the same maximum cost. So a started booking
// counts exactly while its room row does not exist yet (bookedRoom's own reading: a
// booking marked started whose room was never written stands as booked), and stops the
// instant the room row does, whose reserve then counts instead. A read made at one point
// between the two writes counts the amount exactly once (TestOpeningHandsTheReserveToTheRoomOnce
// reads there). A read SPANNING the room's write (rooms read before it, bookings after,
// the booking judged by a fresh room read) counts it zero times; that cannot happen under
// the payer's account gate, which openGated and backfillOne hold, but a read holding none
// (the slot list, a balance display) can over-report the available balance until its next read. A started booking whose room never gets written counts
// until its booked end passes and then returns, as an unopened one does.
//
// WHICH GATES. Every booking or move decision that asks availableCents holds
// accountGate(key) of the PAYER and commerceGlobalGate, so two bookings of one payer, on
// one replica or two, never read the same available balance together: the last one in
// sees the first one's reserve. A SETTLEMENT takes neither of those two gates. What
// serializes it with a key-holder, delegated or page booking is the payer's KEY gate
// (keyGate), which a settlement takes (endGates, host.go) and a booking of that payer
// takes too (usage_schedule.go, booking_page.go). A decision that holds no key gate, the
// reservation backfill (backfillOne), has only the stability loop of availableExcept
// (the wallet read again after the rooms, receipts and bookings, retried while it moved,
// failing wallet_snapshot_changed rather than guessing). The booking page's payer is the
// host's key; a delegated booking's is the delegating account's, and it is also bounded
// by the grant (delegatedConfigurationAllowed, reserveDelegated).
//
// Regression tests: booking_reserve_db_test.go.

// bookingReserve is the amount a booking of this configuration sets aside: the
// configuration's maximum cost, which is what its room will reserve when it opens.
func bookingReserve(c callrules.CallConfiguration) int64 {
	return callrules.PreviewReservation(c)
}

// holdsReserve reports whether a booking's reserve counts at now, for the cases that need
// no room read: scheduled (an absent status reads as scheduled) and not past its booked
// end. A started booking is the caller's to judge against its room (bookingReserveFor).
func (b bookingRow) holdsReserve(now time.Time) bool {
	return b.UsageReservedCents > 0 && b.status() == callrules.BookingScheduled && now.Before(b.End)
}

// bookingReserveFor is the sum of the reserves of the key's bookings that count now,
// leaving out the booking named except (a move is judged without the reserve it
// replaces). Rows are read as the site's owner under the caller's fresh-read context;
// the caller holds the payer's account gate when it decides from the answer.
func (s *Service) bookingReserveFor(ctx context.Context, owner, siteAccount, site, key, except string) (int64, error) {
	rows, err := s.store.bookingsForKey(ctx, owner, siteAccount, key)
	if err != nil {
		return 0, err
	}
	now := s.now()
	var total int64
	for _, b := range rows {
		if b.SiteID != site || b.KeyID != key || b.ID == except || b.UsageReservedCents <= 0 {
			continue
		}
		counts := b.holdsReserve(now)
		if !counts && b.status() == callrules.BookingStarted && b.RoomID != "" && now.Before(b.End) {
			// Marked started and its room not written yet: still the booking's.
			room, err := s.bookedRoom(ctx, owner, siteAccount, b)
			if err != nil {
				return 0, err
			}
			counts = room == nil
		}
		if counts {
			total += b.UsageReservedCents
		}
	}
	return total, nil
}

// availableCents is what the key's account can still commit to a new call or booking:
// its balance less the reserves of open metered rooms without a settlement and of its
// scheduled bookings whose end is ahead. It reads fresh. A decision that acts on it holds
// accountGate(keyID) and commerceGlobalGate.
func (s *Service) availableCents(ctx context.Context, site callrules.SiteRef, keyID string) (int64, error) {
	return s.availableExcept(ctx, site, keyID, "")
}

// availableExcept is availableCents without the reserve of the booking named except.
func (s *Service) availableExcept(ctx context.Context, site callrules.SiteRef, keyID, except string) (int64, error) {
	_, available, _, err := s.usageWalletSnapshotExcept(ctx, site.OwnerUserID, site.AccountID, site.SiteID, keyID, except)
	return available, err
}

// reservationLeftListLimit bounds the bookings the answer names; leftCount says how many
// were left in all, soonest first, so a longer list is a re-run after the first are dealt with.
const reservationLeftListLimit = 100

// reservationLeft is a booking the backfill could not cover, as the answer names it.
type reservationLeft struct {
	BookingID      string `json:"bookingId"`
	SiteID         string `json:"siteId"`
	KeyID          string `json:"keyId"`
	StartsAt       string `json:"startsAt"`
	ReserveCents   int64  `json:"reserveCents"`
	AvailableCents int64  `json:"availableCents"`
}

// reservationBackfill is the rollout of paid reservations for bookings made before they
// existed: every upcoming configured booking with nothing set aside is given its reserve
// where its payer's available balance covers it, soonest first, so the nearest calls are
// the ones protected when a balance covers only some. A booking the balance does not cover
// is left exactly as it is (checked when it opens, as before) and is written nowhere: the
// answer is its record, and a later run reserves what has become affordable. Each booking
// is decided under its own gates (the payer's account gate, its booking gate and
// commerceGlobalGate), rereading the booking and the balance fresh inside them, so a
// booking cancelled, opened or moved meanwhile is skipped and the reserve it would have
// taken is never counted twice. It walks every page until the cursor ends (nothing is silently skipped), and returns the number reserved, the number left and the first reservationLeftListLimit of them.
func (s *Service) reservationBackfill(ctx context.Context) (reserved, leftCount int, left []reservationLeft, err error) {
	var pending []bookingRow
	owners := map[string]callrules.SiteRef{}
	cursor := ""
	for {
		rows, next, err := s.store.lifecyclePage(ctx, "callsBookingsWithoutReserve", cursor, 50)
		if err != nil {
			return 0, 0, nil, err
		}
		for _, r := range rows {
			b := bookingFromRow(r)
			if b.ID == "" || b.UsageConfig == "" || b.UsageReservedCents > 0 {
				continue
			}
			pending = append(pending, b)
			owners[b.ID] = callrules.SiteRef{OwnerUserID: memql.BareShortId(rowString(r, "ownerUserId")), AccountID: memql.BareShortId(rowString(r, "accountId")), SiteID: b.SiteID}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	sort.SliceStable(pending, func(a, b int) bool {
		if !pending[a].Start.Equal(pending[b].Start) {
			return pending[a].Start.Before(pending[b].Start)
		}
		return pending[a].ID < pending[b].ID
	})
	left = []reservationLeft{}
	for _, b := range pending {
		done, miss, err := s.backfillOne(ctx, owners[b.ID], b)
		if err != nil {
			return reserved, leftCount, left, err
		}
		if done {
			reserved++
		}
		if miss != nil {
			leftCount++
			if len(left) < reservationLeftListLimit {
				left = append(left, *miss)
			}
		}
	}
	return reserved, leftCount, left, nil
}

// backfillOne decides one booking of the backfill under its gates: reserved (true), left
// (a non-nil answer), or neither when the booking is no longer one to reserve.
func (s *Service) backfillOne(ctx context.Context, site callrules.SiteRef, hint bookingRow) (bool, *reservationLeft, error) {
	release, err := s.gates(ctx, accountGate(hint.KeyID), bookingGate(hint.ID), commerceGlobalGate)
	if err != nil {
		return false, nil, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	b, err := s.store.bookingByID(fresh, site.OwnerUserID, site.AccountID, hint.ID)
	if err != nil || b == nil {
		return false, nil, err
	}
	now := s.now()
	if b.UsageConfig == "" || b.UsageReservedCents > 0 || b.status() != callrules.BookingScheduled || !now.Before(b.End) || b.SiteID != site.SiteID {
		return false, nil, nil
	}
	c, err := decodeUsageConfig(b.UsageConfig)
	if err != nil {
		return false, nil, err
	}
	reserve := bookingReserve(c)
	available, err := s.availableCents(fresh, site, b.KeyID)
	if err != nil {
		return false, nil, err
	}
	if available < reserve {
		return false, &reservationLeft{BookingID: b.ID, SiteID: b.SiteID, KeyID: b.KeyID, StartsAt: b.Start.UTC().Format(time.RFC3339), ReserveCents: reserve, AvailableCents: available}, nil
	}
	if err = s.store.updateBooking(fresh, site.OwnerUserID, site.AccountID, *b, map[string]any{"usageReservedCents": reserve}, memql.VersionTimeAfter(b.Version, now)); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}
