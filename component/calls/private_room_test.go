package calls

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// private_room_test.go -- the pure rules of a private room (private_room.go): who takes
// a seat, how fresh a Passkey check must be, what a saved room may say, and what a visit
// is configured as. The seat rule's cases are named for the rows of the design record's
// never table (memql-callkey docs/design/2026-12-01-private-rooms.md, "What must never
// happen") that a rule over values can decide; the rest of each row, what the service
// reads and writes, is held by the database tests in integrations/calls. Rows 5, 9 and
// 15 to 19 ask this rule nothing (a booking, a media pass, the processing worker, an
// operator, a page, an older replica and an identity with no seat are not requests for
// a seat), and rows 10 to 12 and 14 belong to steps that are not built.

// TestDecidePrivateSeat walks the one rule that decides a seat in a private call.
func TestDecidePrivateSeat(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Minute)
	stale := now.Add(-PrivateRoomVerificationAge - time.Second)
	owner := PrivateSeatAsk{OwnSession: true, VerifiedAt: fresh, Now: now}
	with := func(base PrivateSeatAsk, change func(*PrivateSeatAsk)) PrivateSeatAsk {
		change(&base)
		return base
	}
	camera := PrivateSeatAsk{Source: true, OwnSession: true, OwnerSeated: true, Camera: true, Now: now}
	cases := []struct {
		name   string
		ask    PrivateSeatAsk
		admit  bool
		reason string
	}{
		// Who is admitted.
		{"the owner opens a visit with a fresh Passkey check", owner, true, ""},
		{"the owner's second device takes the second seat", with(owner, func(a *PrivateSeatAsk) { a.OwnerSeats = 1 }), true, ""},
		{"a reconnect asks for no Passkey check", with(owner, func(a *PrivateSeatAsk) { a.Reconnect, a.VerifiedAt = true, stale }), true, ""},
		{"a reconnect is counted against no seat", with(owner, func(a *PrivateSeatAsk) { a.Reconnect, a.OwnerSeats = true, PrivateRoomOwnerSeats }), true, ""},
		{"a check exactly five minutes old still counts", with(owner, func(a *PrivateSeatAsk) { a.VerifiedAt = now.Add(-PrivateRoomVerificationAge) }), true, ""},
		{"a saved camera started from an owner seat", camera, true, ""},

		// Rows 1 and 2: a link, of this visit, of another call or of an earlier visit.
		{"row 1 and 2: a link is refused whoever presents it", with(owner, func(a *PrivateSeatAsk) { a.ByLink = true }), false, PrivateSeatNotFound},
		{"row 1 and 2: a link with no session", PrivateSeatAsk{ByLink: true, Now: now}, false, PrivateSeatNotFound},
		// Row 3: knocking. A newcomer with no session of the Callkey gets no seat at all.
		{"row 3: a newcomer with no session", PrivateSeatAsk{Now: now}, false, PrivateSeatNotFound},
		// Row 4: nobody but the owner is asked about the seat count or the Passkey.
		{"row 4: a stranger is told nothing about the room being full", PrivateSeatAsk{OwnerSeats: PrivateRoomOwnerSeats, Now: now}, false, PrivateSeatNotFound},
		// Row 6: a history entry names a call and is no way in of its own. Whoever holds one is
		// decided as anybody is: the owning Callkey's own session under rule 1, anybody else not.
		{"row 6: the owning Callkey's entry, from a new device with a fresh check", with(owner, func(a *PrivateSeatAsk) { a.OwnerSeats = 1 }), true, ""},
		{"row 6: the owning Callkey's entry, with an old check", with(owner, func(a *PrivateSeatAsk) { a.OwnerSeats, a.VerifiedAt = 1, stale }), false, ReasonVerificationRequired},
		{"row 6: another Callkey's session that names the call by an entry", PrivateSeatAsk{VerifiedAt: fresh, Now: now}, false, PrivateSeatNotFound},
		// Row 7: a stale or copied session of the owner's own Callkey.
		{"row 7: a Passkey check older than five minutes", with(owner, func(a *PrivateSeatAsk) { a.VerifiedAt = stale }), false, ReasonVerificationRequired},
		{"row 7: a session that never checked a Passkey", with(owner, func(a *PrivateSeatAsk) { a.VerifiedAt = time.Time{} }), false, ReasonVerificationRequired},
		{"row 7: a check stamped after now", with(owner, func(a *PrivateSeatAsk) { a.VerifiedAt = now.Add(time.Second) }), false, ReasonVerificationRequired},
		// Row 8: a typed raw key, a guest session, a host-link session: not an own account session.
		{"row 8: a session that is not the Callkey's own account session", PrivateSeatAsk{VerifiedAt: fresh, Now: now}, false, PrivateSeatNotFound},
		{"row 8: such a session cannot reconnect either", PrivateSeatAsk{Reconnect: true, Now: now}, false, PrivateSeatNotFound},
		// A delegated credential alone is never the per-room approval.
		{"row 13: an agent's delegated request, though it carries the owner's credential", with(owner, func(a *PrivateSeatAsk) { a.Delegated = true }), false, PrivateSeatNotFound},
		{"row 13: an agent cannot start a camera", with(camera, func(a *PrivateSeatAsk) { a.Delegated = true }), false, PrivateSeatNotFound},
		{"an approved private agent enters beside its owner", PrivateSeatAsk{PrivateAgent: true, OwnerPresent: true, Now: now}, true, ""},
		{"a private agent cannot enter while its owner is absent", PrivateSeatAsk{PrivateAgent: true, Now: now}, false, PrivateSeatNotFound},
		{"a private agent does not choose a camera beside its owner", PrivateSeatAsk{Source: true, PrivateAgent: true, OwnerPresent: true, Camera: true, OwnerSeated: true, Now: now}, false, PrivateSeatNotFound},
		{"a private agent cannot arrive through a link", PrivateSeatAsk{PrivateAgent: true, OwnerPresent: true, ByLink: true, Now: now}, false, PrivateSeatNotFound},
		// The owner's own limits.
		{"a third owner seat", with(owner, func(a *PrivateSeatAsk) { a.OwnerSeats = PrivateRoomOwnerSeats }), false, "room_full"},
		{"the Passkey is asked before the seat count", with(owner, func(a *PrivateSeatAsk) { a.VerifiedAt, a.OwnerSeats = stale, PrivateRoomOwnerSeats }), false, ReasonVerificationRequired},
		// A camera's seat.
		{"a source that is not one of the room's cameras", with(camera, func(a *PrivateSeatAsk) { a.Camera = false }), false, ReasonPrivateRoomCamera},
		{"a camera asked for by a session with no owner seat in the call", with(camera, func(a *PrivateSeatAsk) { a.OwnerSeated = false }), false, PrivateSeatNotFound},
		{"a camera asked for by somebody else's session", with(camera, func(a *PrivateSeatAsk) { a.OwnSession = false }), false, PrivateSeatNotFound},
		{"a camera needs no Passkey check of its own", with(camera, func(a *PrivateSeatAsk) { a.VerifiedAt = stale }), true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			admit, reason := DecidePrivateSeat(c.ask)
			if admit != c.admit || reason != c.reason {
				t.Fatalf("got admit=%v reason=%q, want admit=%v reason=%q", admit, reason, c.admit, c.reason)
			}
		})
	}
}

// TestDecidePrivateSeatTellsAStrangerOneThing: whatever else is true of a request, one
// that is not the room's own signed-in Callkey gets the same answer, so no combination of
// the other inputs is an oracle for the room's state.
func TestDecidePrivateSeatTellsAStrangerOneThing(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, source := range []bool{false, true} {
		for _, reconnect := range []bool{false, true} {
			for _, seats := range []int{0, 1, PrivateRoomOwnerSeats, 9} {
				for _, verified := range []time.Time{{}, now, now.Add(-time.Hour)} {
					for _, camera := range []bool{false, true} {
						for _, seated := range []bool{false, true} {
							ask := PrivateSeatAsk{Source: source, Reconnect: reconnect, OwnerSeats: seats, VerifiedAt: verified, Now: now, Camera: camera, OwnerSeated: seated}
							if admit, reason := DecidePrivateSeat(ask); admit || reason != PrivateSeatNotFound {
								t.Fatalf("a stranger was answered admit=%v reason=%q for %+v", admit, reason, ask)
							}
							delegated := ask
							delegated.OwnSession, delegated.Delegated = true, true
							if admit, reason := DecidePrivateSeat(delegated); admit || reason != PrivateSeatNotFound {
								t.Fatalf("an agent was answered admit=%v reason=%q for %+v", admit, reason, delegated)
							}
							linked := ask
							linked.OwnSession, linked.ByLink = true, true
							if admit, reason := DecidePrivateSeat(linked); admit || reason != PrivateSeatNotFound {
								t.Fatalf("a link was answered admit=%v reason=%q for %+v", admit, reason, linked)
							}
						}
					}
				}
			}
		}
	}
}

func TestPrivateRoomVerified(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		at   time.Time
		want bool
	}{
		{"never", time.Time{}, false},
		{"now", now, true},
		{"four minutes ago", now.Add(-4 * time.Minute), true},
		{"exactly five minutes ago", now.Add(-5 * time.Minute), true},
		{"a second past five minutes", now.Add(-5*time.Minute - time.Second), false},
		{"in the future", now.Add(time.Millisecond), false},
	}
	for _, c := range cases {
		if got := PrivateRoomVerified(c.at, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNormalPrivateRoomSpec(t *testing.T) {
	valid := PrivateRoomSpec{Name: "  Garage  ", Cameras: []string{"cam-a", "cam-b"}, VisitMinutes: 30, Access: PrivateAccessOwner, Insights: true}
	got, ok := NormalPrivateRoomSpec(valid)
	want := PrivateRoomSpec{Name: "Garage", Cameras: []string{"cam-a", "cam-b"}, VisitMinutes: 30, Access: PrivateAccessOwner, Insights: true}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v ok=%v, want %+v", got, ok, want)
	}
	// What is left out takes the record's defaults: an hour, only the owner, no cameras.
	got, ok = NormalPrivateRoomSpec(PrivateRoomSpec{Name: "Porch"})
	want = PrivateRoomSpec{Name: "Porch", Cameras: []string{}, VisitMinutes: PrivateRoomDefaultMinutes, Access: PrivateAccessOwner}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults: got %+v ok=%v, want %+v", got, ok, want)
	}
	nine := make([]string, MaxPrivateRoomCameras+1)
	for i := range nine {
		nine[i] = "cam-" + string(rune('a'+i))
	}
	refused := map[string]PrivateRoomSpec{
		"no name":                           {Name: "   "},
		"a name too long":                   {Name: strings.Repeat("n", MaxPrivateRoomNameRunes+1)},
		"a control character":               {Name: "Garage\nDoor"},
		"a name that is not text":           {Name: "Garage\xff"},
		"nine cameras":                      {Name: "Garage", Cameras: nine},
		"a camera named twice":              {Name: "Garage", Cameras: []string{"cam-a", "cam-a"}},
		"an empty camera id":                {Name: "Garage", Cameras: []string{""}},
		"a padded camera id":                {Name: "Garage", Cameras: []string{" cam-a"}},
		"a camera id too long":              {Name: "Garage", Cameras: []string{strings.Repeat("c", 129)}},
		"a visit of 20 minutes":             {Name: "Garage", VisitMinutes: 20},
		"a visit of 5 minutes":              {Name: "Garage", VisitMinutes: 5},
		"a visit past a day":                {Name: "Garage", VisitMinutes: 1455},
		"a negative visit":                  {Name: "Garage", VisitMinutes: -15},
		"an access nobody has":              {Name: "Garage", Access: "anyone"},
		"code access without a code action": {Name: "Shared", Access: PrivateAccessCode},
	}
	for name, spec := range refused {
		if _, ok := NormalPrivateRoomSpec(spec); ok {
			t.Errorf("%s was accepted: %+v", name, spec)
		}
	}
	eight := nine[:MaxPrivateRoomCameras]
	if _, ok := NormalPrivateRoomSpec(PrivateRoomSpec{Name: strings.Repeat("n", MaxPrivateRoomNameRunes), Cameras: eight, VisitMinutes: 1440}); !ok {
		t.Error("a room at every limit was refused")
	}
}

func TestValidPrivateVisitMinutes(t *testing.T) {
	for _, minutes := range []int{10, 15, 30, 60, 240, 1440} {
		if !ValidPrivateVisitMinutes(minutes) {
			t.Errorf("%d minutes was refused", minutes)
		}
	}
	for _, minutes := range []int{0, 1, 9, 11, 20, 59, 1441, 1455, -60} {
		if ValidPrivateVisitMinutes(minutes) {
			t.Errorf("%d minutes was accepted", minutes)
		}
	}
}

// TestPrivateVisitConfiguration: a visit's configuration is the saved room's and nothing
// else's, it is always a valid configured call, and its reserve is what the record's
// Money section says.
func TestPrivateVisitConfiguration(t *testing.T) {
	cases := []struct {
		name              string
		cameras, minutes  int
		insights          bool
		want              CallConfiguration
		reserveCents      int64
		ratePerMinuteFull int64
	}{
		{"no cameras, including the approved-agent place", 0, 60, false,
			CallConfiguration{ParticipantLimit: 3, DurationMinutes: 60, RateVersion: PreviewRateVersion}, 45, 7500},
		{"with cameras and the approved-agent place", 2, 60, false,
			CallConfiguration{ParticipantLimit: 4, DurationMinutes: 60, Resources: true, RateVersion: GuidanceRateVersion}, 75, 12500},
		{"with cameras, a day and the approved-agent place", 8, 1440, false,
			CallConfiguration{ParticipantLimit: 4, DurationMinutes: 1440, Resources: true, RateVersion: GuidanceRateVersion}, 1800, 12500},
		{"guided skills on, no cameras", 0, 30, true,
			CallConfiguration{ParticipantLimit: 3, DurationMinutes: 30, Insights: true, RateVersion: GuidanceRateVersion}, 40, 13125},
		{"one camera is one camera seat, as eight are", 1, 10, false,
			CallConfiguration{ParticipantLimit: 4, DurationMinutes: 10, Resources: true, RateVersion: GuidanceRateVersion}, 13, 12500},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := PrivateVisitConfiguration(c.cameras, c.minutes, c.insights)
			if got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
			if !ValidCallConfiguration(got) {
				t.Fatalf("the configuration is not a valid configured call: %+v", got)
			}
			// Never transcription, never family mode, whatever the room says.
			if got.Transcription || got.ParticipationMode != "" {
				t.Fatalf("a visit was configured with transcription or a participation mode: %+v", got)
			}
			if rate := ConfigurationRate(got, got.ParticipantLimit); rate != c.ratePerMinuteFull {
				t.Fatalf("full-room rate: got %d, want %d microdollars a minute", rate, c.ratePerMinuteFull)
			}
			if reserve := PreviewReservation(got); reserve != c.reserveCents {
				t.Fatalf("reserve: got %d cents, want %d", reserve, c.reserveCents)
			}
		})
	}
	// The record's hourly rates while the owner is in a room with cameras: none live
	// ($0.30), one live ($0.45).
	room := PrivateVisitConfiguration(2, 60, false)
	if rate := ConfigurationRate(room, 1) * 60; rate != 300000 {
		t.Errorf("owner in, no camera live: %d microdollars an hour, want 300000", rate)
	}
	if rate := ConfigurationRate(room, 2) * 60; rate != 450000 {
		t.Errorf("owner in, one camera live: %d microdollars an hour, want 450000", rate)
	}
	if rate := ConfigurationRate(PrivateVisitConfiguration(0, 60, false), 1) * 60; rate != 150000 {
		t.Errorf("owner in a room with no cameras: %d microdollars an hour, want 150000", rate)
	}
}

func TestCurrentPrivateRoomLimits(t *testing.T) {
	want := PrivateRoomLimits{MaxRooms: 8, MaxCameras: 8, OwnerSeats: 2, DefaultVisitMinutes: 60, VerificationSeconds: 300}
	if got := CurrentPrivateRoomLimits(); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
