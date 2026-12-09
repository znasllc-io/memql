package calls

import (
	"testing"
	"time"
)

var capBase = time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

func capAt(minutes int) time.Time { return capBase.Add(time.Duration(minutes) * time.Minute) }

func capHold(from, to int, l Load) Hold {
	return Hold{ID: "h", Window: Interval{Start: capAt(from), End: capAt(to)}, Load: l}
}

func TestTalkLoadIsOneTalkerPlusOneHundredthPerSeat(t *testing.T) {
	if got := TalkLoadFor(CallConfiguration{ParticipantLimit: 2, Insights: true, Transcription: true}); got != 102 {
		t.Fatalf("2-person = %d", got)
	}
	if got := TalkLoadFor(CallConfiguration{ParticipantLimit: 40, Insights: true, Transcription: true}); got != 140 {
		t.Fatalf("40-person = %d", got)
	}
	if got := TalkLoadFor(CallConfiguration{ParticipantLimit: 40, Insights: true}); got != 0 {
		t.Fatalf("not transcribed = %d", got)
	}
	l := ConfiguredLoad(CallConfiguration{ParticipantLimit: 4, Insights: true, Transcription: true})
	if l != (Load{Seats: 4, Calls: 1, TalkLoad: 104}) {
		t.Fatalf("configured = %+v", l)
	}
	u := UnconfiguredLoad(Policy{MaxPeople: 8, MaxAgents: 2})
	if u != (Load{Seats: 10, Calls: 1}) {
		t.Fatalf("unconfigured = %+v", u)
	}
}

func TestPeakLoadSweepsOverlapsAndIgnoresTouchingHolds(t *testing.T) {
	holds := []Hold{capHold(0, 60, Load{Seats: 10, Calls: 1}), capHold(60, 120, Load{Seats: 10, Calls: 1})}
	w := Interval{Start: capAt(0), End: capAt(120)}
	if got := PeakLoad(holds, w); got.Seats != 10 || got.Calls != 1 {
		t.Fatalf("touching peak = %+v", got)
	}
	holds = append(holds, capHold(30, 90, Load{Seats: 5, Calls: 1}))
	if got := PeakLoad(holds, w); got.Seats != 15 || got.Calls != 2 {
		t.Fatalf("overlap peak = %+v", got)
	}
	// A hold that only touches the window is outside it.
	if got := PeakLoad(holds, Interval{Start: capAt(120), End: capAt(180)}); got != (Load{}) {
		t.Fatalf("touching window = %+v", got)
	}
}

func TestShortfallNamesTheFirstShortDimension(t *testing.T) {
	c := Capacity{Seats: 160, Calls: 80, TalkLoad: 1650}
	w := Interval{Start: capAt(0), End: capAt(60)}
	holds := []Hold{capHold(0, 60, Load{Seats: 10, Calls: 1, TalkLoad: 1600})}
	if d, ok := Shortfall(holds, w, Load{Seats: 2, Calls: 1, TalkLoad: 102}, c); ok || d != DimTalkLoad {
		t.Fatalf("got %q %v", d, ok)
	}
	if d, ok := Shortfall(holds, w, Load{Seats: 2, Calls: 1}, c); !ok || d != "" {
		t.Fatalf("got %q %v", d, ok)
	}
	if d, ok := Shortfall(nil, w, Load{Seats: 161, Calls: 1}, c); ok || d != DimSeats {
		t.Fatalf("got %q %v", d, ok)
	}
	many := []Hold{capHold(0, 60, Load{Calls: 1000})}
	if _, ok := Shortfall(many, w, Load{Calls: 1}, Capacity{Seats: 10}); !ok {
		t.Fatal("Calls 0 must not limit")
	}
	if d, ok := Shortfall(nil, w, Load{Calls: 1, TalkLoad: 102}, Capacity{Seats: 10, Calls: 5}); ok || d != DimTalkLoad {
		t.Fatalf("zero talk capacity: %q %v", d, ok)
	}
}

func TestNearTermIsStrictlyBeforeTheWindowEnd(t *testing.T) {
	w := 14 * 24 * time.Hour
	if !InNearTerm(capBase, capBase.Add(w-time.Second), w) {
		t.Fatal("one second inside must be near term")
	}
	if InNearTerm(capBase, capBase.Add(w), w) {
		t.Fatal("exactly 14 days is beyond")
	}
}

func TestNextFitsStepsFifteenMinutesWithinTheSpan(t *testing.T) {
	c := Capacity{Seats: 10, Calls: 1}
	holds := []Hold{capHold(60, 120, Load{Seats: 10, Calls: 1})}
	d := Load{Seats: 2, Calls: 1}
	got := NextFits(holds, capAt(60), 60, d, c, 15*time.Minute, 14*24*time.Hour, 3)
	want := []time.Time{capAt(120), capAt(135), capAt(150)}
	if len(got) != 3 || !got[0].Equal(want[0]) || !got[1].Equal(want[1]) || !got[2].Equal(want[2]) {
		t.Fatalf("got %v", got)
	}
	if got := NextFits(holds, capAt(60), 60, d, c, 15*time.Minute, 30*time.Minute, 3); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestLongestFitNowChoosesTheLongestAllowedDuration(t *testing.T) {
	c := Capacity{Seats: 10, Calls: 1}
	d := Load{Seats: 2, Calls: 1}
	durations := []int{10, 15, 30, 45, 60}
	if got := LongestFitNow([]Hold{capHold(35, 120, Load{Seats: 10, Calls: 1})}, capAt(0), d, c, durations); got != 30 {
		t.Fatalf("got %d", got)
	}
	if got := LongestFitNow([]Hold{capHold(5, 120, Load{Seats: 10, Calls: 1})}, capAt(0), d, c, durations); got != 0 {
		t.Fatalf("got %d", got)
	}
}

func TestBookingHoldWindowOpensTenMinutesEarly(t *testing.T) {
	w := BookingHoldWindow(capAt(60), capAt(90))
	if !w.Start.Equal(capAt(50)) || !w.End.Equal(capAt(90)) {
		t.Fatalf("got %+v", w)
	}
}
