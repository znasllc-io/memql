package calls

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// capacity_judge_test.go -- judgeHold, the repair's one decision, over every kind of hold
// and every state of its source, with no database (plan task E8, review I2). Ruling 23's
// "a private visit is never extended" and "a configured call is never extended" live here:
// a later edit that dropped a clause of openEnded would pass every database test that only
// starts an unconfigured call.
func TestJudgeHoldOverEachKindAndState(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	old, fresh := now.Add(-3*time.Minute), now.Add(-30*time.Second)
	nearEnd := callrules.Interval{Start: now.Add(-23 * time.Hour), End: now.Add(time.Hour)}
	farEnd := callrules.Interval{Start: now.Add(-time.Hour), End: now.Add(23 * time.Hour)}
	room := func(edit func(*roomRow)) *roomRow {
		r := &roomRow{ID: "r1", Status: "open"}
		if edit != nil {
			edit(r)
		}
		return r
	}
	roomHold := func(w callrules.Interval, created time.Time) holdRow {
		return holdRow{HoldID: "room:r1", Kind: "room", SourceID: "r1", Window: w, CreatedAt: created}
	}
	bookingHold := func(gen int, created time.Time) holdRow {
		return holdRow{HoldID: "booking:b1:0", Kind: "booking", SourceID: "b1", Generation: gen, Window: farEnd, CreatedAt: created}
	}
	booking := func(status string, gen int) *bookingRow {
		return &bookingRow{ID: "b1", Status: status, CapacityGeneration: gen}
	}
	cases := []struct {
		name    string
		hold    holdRow
		room    *roomRow
		booking *bookingRow
		want    holdVerdict
	}{
		{"an unconfigured open call near its end is extended", roomHold(nearEnd, old), room(nil), nil, holdExtend},
		{"an unconfigured open call with most of its day left is kept", roomHold(farEnd, old), room(nil), nil, holdKeep},
		{"a configured call is never extended", roomHold(nearEnd, old), room(func(r *roomRow) { r.UsageConfig = `{"x":1}` }), nil, holdKeep},
		{"a booked call is never extended", roomHold(nearEnd, old), room(func(r *roomRow) { r.ScheduledCallID = "b1" }), nil, holdKeep},
		{"a usage preview is never extended", roomHold(nearEnd, old), room(func(r *roomRow) { r.FundingMode = usagePreviewMode }), nil, holdKeep},
		{"a private visit is never extended (Ruling 23)", roomHold(nearEnd, old), room(func(r *roomRow) { r.PrivateRoomID = "p1" }), nil, holdKeep},
		{"a missing room's old hold is removed", roomHold(farEnd, old), nil, nil, holdRemove},
		{"a missing room's fresh hold is the write order's gap and stays", roomHold(farEnd, fresh), nil, nil, holdKeep},
		{"an ended room's old hold is removed", roomHold(farEnd, old), room(func(r *roomRow) { r.Status = "ended" }), nil, holdRemove},
		{"a waiting room's old hold is removed", roomHold(farEnd, old), room(func(r *roomRow) { r.CapacityWaiting = true }), nil, holdRemove},
		{"a waiting private visit's old hold is removed", roomHold(farEnd, old), room(func(r *roomRow) { r.CapacityWaiting, r.PrivateRoomID = true, "p1" }), nil, holdRemove},
		{"a waiting room's fresh hold stays", roomHold(farEnd, fresh), room(func(r *roomRow) { r.CapacityWaiting = true }), nil, holdKeep},
		{"a scheduled booking's current hold stays", bookingHold(0, old), nil, booking("scheduled", 0), holdKeep},
		{"a missing booking's old hold is removed", bookingHold(0, old), nil, nil, holdRemove},
		{"a cancelled booking's old hold is removed", bookingHold(0, old), nil, booking("cancelled", 0), holdRemove},
		{"another generation's old hold is removed", bookingHold(0, old), nil, booking("scheduled", 1), holdRemove},
		{"another generation's fresh hold stays", bookingHold(0, fresh), nil, booking("scheduled", 1), holdKeep},
		{"an unknown kind is never touched", holdRow{HoldID: "x:1", Kind: "other", Window: farEnd, CreatedAt: old}, nil, nil, holdKeep},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, until := judgeHold(c.hold, c.room, c.booking, now)
			require.Equal(t, c.want, got)
			if got == holdExtend {
				require.Equal(t, now.Add(openEndedHold), until)
			}
		})
	}
}
