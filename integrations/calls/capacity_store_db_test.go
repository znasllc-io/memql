package calls

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// ledgerStore is a store over the shared test database whose holds live in a pool
// of this test's own, swept afterwards, so no other test's holds are read.
func ledgerStore(t *testing.T) (*Store, string) {
	t.Helper()
	_, db, _ := bootEngine(t)
	if db == nil {
		return nil, ""
	}
	pool := fmt.Sprintf("test-%s-%d", t.Name(), time.Now().UnixNano())
	// Built by NewStore, as every Store is (TestEveryStoreIsBuiltByNewStore); the ledger
	// reads and writes need only its database.
	s := NewStore(nil, nil)
	s.ledgerDB = func() *bun.DB { return db }
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM calls_capacity_holds WHERE pool = ?`, pool)
	})
	return s, pool
}

func hold(pool, id string, start time.Time, minutes int) holdRow {
	return holdRow{
		HoldID: id, Pool: pool, SiteID: "site", Kind: "room", SourceID: id,
		Window: callrules.Interval{Start: start, End: start.Add(time.Duration(minutes) * time.Minute)},
		Load:   callrules.Load{Seats: 2, Calls: 1, TalkLoad: 102},
	}
}

func holdIDs(rows []holdRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.HoldID)
	}
	return out
}

func TestHoldsOverlappingReadsOnlyTheWindow(t *testing.T) {
	s, pool := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	at := time.Date(2031, 3, 1, 15, 0, 0, 0, time.UTC)
	w := callrules.Interval{Start: at, End: at.Add(time.Hour)}
	for _, h := range []holdRow{
		hold(pool, "ends-at-start", at.Add(-time.Hour), 60),
		hold(pool, "starts-at-end", w.End, 30),
		hold(pool, "inside", at.Add(10*time.Minute), 20),
		hold(pool, "long-before", at.Add(-1449*time.Minute), 1450),
		hold(pool, "ends-a-minute-in", at.Add(-time.Hour), 61),
		hold(pool, "long-too-early", at.Add(-1451*time.Minute), 1450),
	} {
		require.NoError(t, s.putHold(ctx, h))
	}
	// Another pool's hold in the same window is not this pool's.
	other := hold(pool+"-other", "other-pool", at, 30)
	require.NoError(t, s.putHold(ctx, other))
	t.Cleanup(func() { _ = s.deleteHold(ctx, "other-pool") })

	got, err := s.holdsOverlapping(ctx, pool, w)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"inside", "long-before", "ends-a-minute-in"}, holdIDs(got))
	for _, h := range got {
		if h.HoldID == "inside" {
			require.Equal(t, callrules.Load{Seats: 2, Calls: 1, TalkLoad: 102}, h.Load)
			require.True(t, h.Window.Start.Equal(at.Add(10*time.Minute)))
		}
	}
}

func TestPutHoldIsIdempotentByID(t *testing.T) {
	s, pool := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	at := time.Date(2031, 4, 1, 9, 0, 0, 0, time.UTC)
	id := bookingHoldID("b1", 2)
	require.Equal(t, "booking:b1:2", id)
	require.Equal(t, "room:r1", roomHoldID("r1"))
	h := hold(pool, id, at, 30)
	h.Kind, h.SourceID, h.Generation = "booking", "b1", 2
	require.NoError(t, s.putHold(ctx, h))
	require.NoError(t, s.putHold(ctx, h))
	h.Load.Seats, h.Overrun = 5, true
	require.NoError(t, s.putHold(ctx, h))

	got, err := s.holdsOverlapping(ctx, pool, callrules.Interval{Start: at, End: at.Add(time.Hour)})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, 5, got[0].Load.Seats)
	require.True(t, got[0].Overrun)
	require.Equal(t, 2, got[0].Generation)

	require.NoError(t, s.setHoldTalkLoad(ctx, id, 0))
	require.NoError(t, s.extendHold(ctx, id, at.Add(2*time.Hour)))
	got, err = s.holdsOverlapping(ctx, pool, callrules.Interval{Start: at.Add(time.Hour), End: at.Add(90 * time.Minute)})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, 0, got[0].Load.TalkLoad)

	page, err := s.holdsPage(ctx, id[:len(id)-1], 500)
	require.NoError(t, err)
	require.Contains(t, holdIDs(page), id)

	require.NoError(t, s.deleteHold(ctx, id))
	require.NoError(t, s.deleteHold(ctx, id), "a hold already gone is not an error")
	got, err = s.holdsOverlapping(ctx, pool, callrules.Interval{Start: at, End: at.Add(time.Hour)})
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestDeleteHoldsEndedBeforeTrimsInBatches(t *testing.T) {
	s, pool := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	at := time.Date(2031, 5, 1, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		require.NoError(t, s.putHold(ctx, hold(pool, fmt.Sprintf("old-%d", i), at.Add(time.Duration(i)*time.Hour), 30)))
	}
	require.NoError(t, s.putHold(ctx, hold(pool, "current", at.Add(24*time.Hour), 30)))
	// A hold ending exactly at the cut stays: only an end before it goes.
	cut := at.Add(4*time.Hour + 30*time.Minute)
	require.NoError(t, s.putHold(ctx, hold(pool, "ends-at-cut", cut.Add(-30*time.Minute), 30)))

	remaining := func() []string {
		rows, err := s.holdsOverlapping(ctx, pool, callrules.Interval{Start: at.Add(-time.Hour), End: at.Add(48 * time.Hour)})
		require.NoError(t, err)
		return holdIDs(rows)
	}
	n, err := s.deleteHoldsEndedBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Len(t, remaining(), 5)
	n, err = s.deleteHoldsEndedBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	n, err = s.deleteHoldsEndedBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 0, n)
	require.ElementsMatch(t, []string{"current", "old-4", "ends-at-cut"}, remaining())
}

func TestCapacityEventCountsSince(t *testing.T) {
	s, _ := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	// Far-future timestamps keep other tests' events out of the count.
	base := time.Date(2090, 1, 1, 0, 0, 0, 0, time.UTC)
	db, _ := s.ledger()
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM calls_capacity_events WHERE at >= ?`, base) })
	require.NoError(t, s.recordCapacityEvent(ctx, "refused", "seats", "site", base.Add(-time.Hour)))
	require.NoError(t, s.recordCapacityEvent(ctx, "refused", "seats", "site", base))
	require.NoError(t, s.recordCapacityEvent(ctx, "refused", "seats", "site2", base.Add(time.Minute)))
	require.NoError(t, s.recordCapacityEvent(ctx, "refused", "calls", "site", base.Add(time.Minute)))
	require.NoError(t, s.recordCapacityEvent(ctx, "warning", "", "site", base.Add(time.Minute)))

	got, err := s.capacityEventCounts(ctx, base)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"refused:seats": 2, "refused:calls": 1, "warning": 1}, got)
}

func TestPutHoldRefusesAWindowBeyondTheBound(t *testing.T) {
	s, pool := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	at := time.Date(2031, 6, 1, 9, 0, 0, 0, time.UTC)
	w := callrules.Interval{Start: at.Add(-time.Hour), End: at.Add(3 * time.Hour)}
	require.Error(t, s.putHold(ctx, hold(pool, "too-long", at, 1451)))
	require.Error(t, s.putHold(ctx, hold(pool, "empty", at, 0)))
	require.Error(t, s.putHold(ctx, hold(pool, "backwards", at, -5)))
	require.NoError(t, s.putHold(ctx, hold(pool, "at-the-bound", at, 1450)))
	got, err := s.holdsOverlapping(ctx, pool, w)
	require.NoError(t, err)
	require.Equal(t, []string{"at-the-bound"}, holdIDs(got), "refused holds wrote nothing")
}

func TestExtendHoldKeepsTheBound(t *testing.T) {
	s, pool := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	at := time.Date(2031, 7, 1, 9, 0, 0, 0, time.UTC)
	require.NoError(t, s.putHold(ctx, hold(pool, "room", at, 24*60)))
	end := at.Add(24 * time.Hour)
	for i := 0; i < 5; i++ {
		end = end.Add(24 * time.Hour)
		require.NoError(t, s.extendHold(ctx, "room", end))
	}
	got, err := s.holdsOverlapping(ctx, pool, callrules.Interval{Start: end.Add(-time.Hour), End: end})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.True(t, got[0].Window.End.Equal(end))
	require.LessOrEqual(t, got[0].Window.End.Sub(got[0].Window.Start), longestHold)
	require.True(t, got[0].Window.Start.After(at), "the start moved forward")
}
