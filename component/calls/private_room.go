package calls

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// private_room.go -- the pure rules of a PRIVATE ROOM: a saved monitoring room of one
// Callkey, and the calls it opens (design record memql-callkey
// docs/design/2026-12-01-private-rooms.md, approved 1 December 2026, with its room-code,
// approved-agent and watch extensions). The calls service reads the rows these decide
// from and writes what they decided (integrations/calls private_rooms.go and
// private_visit.go).
//
// # What private means here
//
// A saved room holds no media room, no seat and no reserve. ENTERING OPENS A VISIT: an
// ordinary configured, metered call whose room row names the saved room, and that mark
// is what every closure reads. The engine keeps out what it never hands a credential to:
// a private call is made with no guest link and no host link, it is stored locked, and a
// seat in it is written only when DecidePrivateSeat admits the request.
//
// # Who may take a seat (step 1)
//
//  1. THE ROOM'S OWN CALLKEY, SIGNED IN: a person's own account session of the Callkey
//     that owns the room (a Passkey sign-in, or its linked MemQL account). A typed raw
//     key, a guest session, a host-link session and an agent's delegated session are not
//     one. Opening a visit, and every other NEW admission (a second device, a seat that
//     left coming back), also needs a Passkey check within PrivateRoomVerificationAge; a
//     sign-in is such a check. A RECONNECT, the session's own seat still in the call or
//     waiting for a media seat, needs none.
//  2. A CAMERA OF THE ROOM: a source lease on one of the room's saved cameras, started
//     by a session that passes 1 and holds an owner seat in the call now.
//
// Room-code and connector checks read live saved-room and lease rows in the service;
// an approved agent is admitted only when the exact room grant was checked there too.
//
// # What a refusal says, and to whom
//
// Anybody who is not the room's own signed-in Callkey is answered PrivateSeatNotFound,
// which the service maps to the one 404 a link that opens nothing gets, so a stranger
// learns nothing, not even that a room is there. The remaining reasons are given only to
// a session that already passed that test, so they tell the owner what to do next and
// tell nobody else anything: verification_required (check the Passkey and ask again),
// room_full (both owner seats are taken) and private_room_camera (the source is not one
// of this room's cameras).

// The limits of a saved room. They are the capability's constants, not policy values: a
// site turns private rooms on or off (Policy.PrivateRooms) and does not resize them.
const (
	// MaxPrivateRooms is how many saved rooms one Callkey keeps.
	MaxPrivateRooms = 8
	// MaxPrivateRoomCameras is how many cameras one saved room names.
	MaxPrivateRoomCameras = 8
	// MaxPrivateRoomNameRunes bounds a room's name, which is also its visits' call title.
	MaxPrivateRoomNameRunes = 64
	// PrivateRoomOwnerSeats is how many seats the owner takes at once: a phone and a
	// computer. A visit's participant limit reserves exactly these, and one more for the
	// live camera when the room has cameras.
	PrivateRoomOwnerSeats = 2
	// PrivateRoomAgentSeats reserves the one approved agent a private visit may admit.
	PrivateRoomAgentSeats = 1
	// PrivateRoomDefaultMinutes is how long a visit lasts unless the owner chose otherwise.
	PrivateRoomDefaultMinutes = 60
	// PrivateRoomVerificationAge is how old the session's last Passkey check may be when a
	// visit is opened or a new owner seat is taken (decision 7 of the record).
	PrivateRoomVerificationAge = 5 * time.Minute
)

// PrivateAccessOwner admits only the owner. PrivateAccessCode additionally admits
// guests presenting the room's current code while the owner is present.
const PrivateAccessOwner = "owner"
const PrivateAccessCode = "code"

const (
	MaxPrivateRoomGuests     = 4
	DefaultPrivateRoomGuests = 2
)

// PrivateRoomCodeLifetime maps the four expiry choices the owner approved.
func PrivateRoomCodeLifetime(value string) (time.Duration, bool) {
	switch value {
	case "1h":
		return time.Hour, true
	case "1d":
		return 24 * time.Hour, true
	case "7d":
		return 7 * 24 * time.Hour, true
	case "30d":
		return 30 * 24 * time.Hour, true
	default:
		return 0, false
	}
}

// EndReasonOwnerLeft: the last owner seat of a private call left it. The call ends at
// once, with no host-left grace, no keep-running choice and no wrap-up, and a camera's
// seat never keeps it open (v1:calls:room.endReason).
const EndReasonOwnerLeft = "owner_left"

// The reason codes private rooms add. Each is stable: a client switches on it.
const (
	// ReasonPrivateRoom: an act a private call never takes -- a link recovery, an email
	// invitation, an unlock, an admission past the lock, a leave that chooses how the call
	// continues, a processing choice, a booking.
	ReasonPrivateRoom = "private_room"
	// ReasonPrivateRoomsDisabled: the deployable's privateRooms switch is off.
	ReasonPrivateRoomsDisabled = "private_rooms_disabled"
	// ReasonVerificationRequired: the owner's Passkey check is older than
	// PrivateRoomVerificationAge. The account route's verify_begin and verify_finish
	// refresh it. It is the account route's own reason for the same thing.
	ReasonVerificationRequired = "verification_required"
	// ReasonPrivateRoomCamera: the source named is not one of this room's saved cameras.
	ReasonPrivateRoomCamera = "private_room_camera"
	// ReasonRoomClosed: the owner asked to join a room no visit of which is open.
	ReasonRoomClosed = "room_closed"
	// ReasonPrivateRoomOpen: a saved room is not changed or removed while a visit of it
	// is open.
	ReasonPrivateRoomOpen = "private_room_open"
	// ReasonPrivateRoomLimit: the Callkey already keeps MaxPrivateRooms.
	ReasonPrivateRoomLimit = "private_room_limit"
	// ReasonPrivateRoomRevision: the room changed since the revision the request names.
	ReasonPrivateRoomRevision = "private_room_revision_conflict"
	// ReasonPrivateRoomRequest: a create's request id was already used for another room.
	ReasonPrivateRoomRequest = "private_room_request_conflict"
	// ReasonPrivateRoomConfiguration: a quote that names a private room also named a
	// configuration. The engine works a visit's configuration out from the saved room.
	ReasonPrivateRoomConfiguration = "private_room_configuration"
)

// PrivateSeatNotFound is DecidePrivateSeat's answer to anybody who is not the room's own
// signed-in Callkey. It is not a wire reason: the service answers it as ErrNotFound, the
// one 404 with no reason.
const PrivateSeatNotFound = "not_found"

// PrivateSeatAsk is one request to take, or keep, a seat in a private call, as the
// service read it under the call's gates from rows read fresh.
type PrivateSeatAsk struct {
	// Source is a camera's seat (a source lease) rather than a person's.
	Source bool
	// OwnSession: the request presents a person's own account session, signed in with a
	// Passkey or the linked MemQL account, of the Callkey that owns the room.
	OwnSession bool
	// Delegated: the request arrived through an agent grant. An agent's delegated session
	// carries its approver's credential, so this is asked beside OwnSession and never
	// inferred from it.
	Delegated bool
	// ByLink: the request presented a link. A private call has none, so a link that names
	// one cannot be this call's.
	ByLink bool
	// PrivateAgent is the room's own Callkey grant whose approval names this saved room.
	// OwnerPresent is required for ordinary entry; unattended watch opening is a separate rule.
	PrivateAgent, OwnerPresent bool
	// Reconnect: the session already holds a seat of this call that is in it or waits
	// for a media seat. Nothing new is admitted, so neither the Passkey check nor the
	// owner seats are asked.
	Reconnect bool
	// VerifiedAt is the session's last Passkey check, and Now the service's clock.
	VerifiedAt, Now time.Time
	// OwnerSeats is how many owner seats are in the call or wait for a media seat now.
	OwnerSeats int
	// For a source. Camera: the source named is one of the room's saved cameras.
	// OwnerSeated: the asking session holds an owner seat in the call now.
	Camera, OwnerSeated bool
}

// DecidePrivateSeat is the one rule that decides who takes a seat in a private call (the
// file note). The three places that write a seat ask it before DecideJoin: the opening
// of a visit, a join, and the start of a source. It answers whether the seat is given
// and, when it is not, why: PrivateSeatNotFound for anybody who is not the room's own
// signed-in Callkey, and one of the owner's reasons otherwise.
//
// THE ORDER IS THE CONTRACT. Who is asking comes first, so nothing after it is ever said
// to a stranger. A reconnect comes before the Passkey check and the seat count, because
// a dropped connection must never become a Passkey prompt or a full room.
func DecidePrivateSeat(ask PrivateSeatAsk) (bool, string) {
	if ask.ByLink {
		return false, PrivateSeatNotFound
	}
	if ask.PrivateAgent {
		if !ask.Source && ask.OwnerPresent {
			return true, ""
		}
		return false, PrivateSeatNotFound
	}
	if ask.Delegated || !ask.OwnSession {
		return false, PrivateSeatNotFound
	}
	if ask.Source {
		if !ask.OwnerSeated {
			return false, PrivateSeatNotFound
		}
		if !ask.Camera {
			return false, ReasonPrivateRoomCamera
		}
		return true, ""
	}
	if ask.Reconnect {
		return true, ""
	}
	if !PrivateRoomVerified(ask.VerifiedAt, ask.Now) {
		return false, ReasonVerificationRequired
	}
	if ask.OwnerSeats >= PrivateRoomOwnerSeats {
		return false, "room_full"
	}
	return true, ""
}

// PrivateRoomVerified reports whether a session's last Passkey check is fresh enough to
// open a visit or take a new owner seat. A check that never happened, or one stamped
// after now, is not: the account route holds a recent check to the same two conditions.
func PrivateRoomVerified(verifiedAt, now time.Time) bool {
	return !verifiedAt.IsZero() && !now.Before(verifiedAt) && now.Sub(verifiedAt) <= PrivateRoomVerificationAge
}

// PrivateRoomSpec is a saved room as its owner writes it: its name, its cameras in order
// (ids of sources in the Callkey's own library), how many minutes a visit lasts, who may
// enter, and whether guided skills (Insights) are on for its visits.
type PrivateRoomSpec struct {
	Name         string   `json:"name"`
	Cameras      []string `json:"cameras"`
	VisitMinutes int      `json:"visitMinutes"`
	Access       string   `json:"access"`
	Insights     bool     `json:"insights"`
}

// NormalPrivateRoomSpec is spec as it is stored, and whether it may be: the name trimmed,
// 1 to MaxPrivateRoomNameRunes characters and no control character; at most
// MaxPrivateRoomCameras cameras, each a well-formed id named once; a visit of 10 minutes
// or a multiple of 15 up to 24 hours, PrivateRoomDefaultMinutes when none is given; and
// the one access step 1 has, which an absent value means. Whether each camera is a source
// of the owner's library is the service's to ask, since only its rows can say.
func NormalPrivateRoomSpec(spec PrivateRoomSpec) (PrivateRoomSpec, bool) {
	spec.Name = strings.TrimSpace(spec.Name)
	if spec.Name == "" || !utf8.ValidString(spec.Name) || utf8.RuneCountInString(spec.Name) > MaxPrivateRoomNameRunes || strings.IndexFunc(spec.Name, unicode.IsControl) >= 0 {
		return spec, false
	}
	if len(spec.Cameras) > MaxPrivateRoomCameras {
		return spec, false
	}
	seen := map[string]bool{}
	cameras := make([]string, 0, len(spec.Cameras))
	for _, camera := range spec.Cameras {
		if camera == "" || len(camera) > 128 || strings.TrimSpace(camera) != camera || seen[camera] {
			return spec, false
		}
		seen[camera] = true
		cameras = append(cameras, camera)
	}
	spec.Cameras = cameras
	if spec.VisitMinutes == 0 {
		spec.VisitMinutes = PrivateRoomDefaultMinutes
	}
	if !ValidPrivateVisitMinutes(spec.VisitMinutes) {
		return spec, false
	}
	if spec.Access == "" {
		spec.Access = PrivateAccessOwner
	}
	if spec.Access != PrivateAccessOwner {
		return spec, false
	}
	return spec, true
}

// ValidPrivateVisitMinutes holds a visit's length to what a configured call may last: 10
// minutes, or a multiple of 15 from 15 minutes to 24 hours.
func ValidPrivateVisitMinutes(minutes int) bool {
	return minutes == 10 || minutes >= 15 && minutes <= 1440 && minutes%15 == 0
}

// PrivateVisitConfiguration is the configuration of a visit, worked out from the saved
// room and from nothing a request sends: PrivateRoomOwnerSeats seats for the owner; one
// more, and resource sharing, when the room has at least one camera; Insights only when
// the owner turned it on for the room; and never transcription or family mode. cameras
// is how many of the room's saved cameras are sources of the owner's library now.
//
// A REQUEST CANNOT WIDEN IT. The quote seals this value, the start works it out again
// under the gates and requires the two equal, and the room keeps it for its whole life,
// as every configured call does.
func PrivateVisitConfiguration(cameras, visitMinutes int, insights bool, extraSeats ...int) CallConfiguration {
	c := CallConfiguration{ParticipantLimit: PrivateRoomOwnerSeats + PrivateRoomAgentSeats, DurationMinutes: visitMinutes, Insights: insights, RateVersion: PreviewRateVersion}
	for _, seats := range extraSeats {
		if seats > 0 {
			c.ParticipantLimit += seats
		}
	}
	if cameras > 0 {
		c.ParticipantLimit++
		c.Resources = true
	}
	if c.Insights || c.Resources {
		c.RateVersion = GuidanceRateVersion
	}
	return c
}

// PrivateRoomRequest is the workflows route's typed private room request: list the
// Callkey's saved rooms, save one, or remove one. A save that names no id creates a
// room and carries a request id, so a retry after a lost reply answers the room it made
// and makes no second one; a save or a remove that names an id carries the revision it
// read. A person's own account session only.
type PrivateRoomRequest struct {
	Action           string           `json:"action"`
	ID               string           `json:"id,omitempty"`
	ExpectedRevision int              `json:"expectedRevision,omitempty"`
	RequestID        string           `json:"requestId,omitempty"`
	Room             *PrivateRoomSpec `json:"room,omitempty"`
	GuestLimit       int              `json:"guestLimit,omitempty"`
	Expiry           string           `json:"expiry,omitempty"`
}

// The private room actions.
const (
	PrivateRoomList        = "list"
	PrivateRoomSave        = "save"
	PrivateRoomRemove      = "remove"
	PrivateRoomCodeCreate  = "code_create"
	PrivateRoomCodeReplace = "code_replace"
	PrivateRoomCodeExpiry  = "code_expiry"
	PrivateRoomCodeDisable = "code_disable"
)

// PrivateRoomInfo is one saved room as its owner reads it. Cameras are the room's saved
// cameras that are sources of the library now, in the room's order, each as the library
// lists it. Open is whether a visit of the room is open now, and CallID that visit's
// call, so the owner's other device joins it rather than opening another.
type PrivateRoomCodeInfo struct {
	LastFour   string    `json:"lastFour"`
	ExpiresAt  time.Time `json:"expiresAt"`
	GuestLimit int       `json:"guestLimit"`
	Generation int       `json:"generation"`
	Guests     int       `json:"guests"`
}

type PrivateRoomInfo struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Cameras      []ResourceInfo       `json:"cameras"`
	VisitMinutes int                  `json:"visitMinutes"`
	Access       string               `json:"access"`
	Insights     bool                 `json:"insights"`
	Code         *PrivateRoomCodeInfo `json:"code,omitempty"`
	Revision     int                  `json:"revision"`
	Open         bool                 `json:"open"`
	CallID       string               `json:"callId,omitempty"`
	UpdatedAt    time.Time            `json:"updatedAt"`
}

// PrivateRoomLimits is what a client needs to offer the editor without a list of its own.
type PrivateRoomLimits struct {
	MaxRooms            int `json:"maxRooms"`
	MaxCameras          int `json:"maxCameras"`
	OwnerSeats          int `json:"ownerSeats"`
	DefaultVisitMinutes int `json:"defaultVisitMinutes"`
	VerificationSeconds int `json:"verificationSeconds"`
}

// PrivateRoomResult answers every private room request: the Callkey's saved rooms in the
// order they were made, and the limits.
type PrivateRoomResult struct {
	Rooms  []PrivateRoomInfo `json:"rooms"`
	Limits PrivateRoomLimits `json:"limits"`
	Code   string            `json:"code,omitempty"`
}

// CurrentPrivateRoomLimits is the limits as this engine holds them.
func CurrentPrivateRoomLimits() PrivateRoomLimits {
	return PrivateRoomLimits{
		MaxRooms: MaxPrivateRooms, MaxCameras: MaxPrivateRoomCameras, OwnerSeats: PrivateRoomOwnerSeats,
		DefaultVisitMinutes: PrivateRoomDefaultMinutes, VerificationSeconds: int(PrivateRoomVerificationAge / time.Second),
	}
}

// PrivateRoomCall is what a seat in a private call is told about its room when it asks
// after itself (SeatCall.PrivateRoom): the room's id and name, who may enter, and, to an
// owner seat, its cameras in order as the library lists them, with LiveCameraID naming
// the one that holds a lease in this call now. A seat that is not the owner's is told
// the name and the live camera's label, and no list to choose from.
type PrivateRoomCall struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	Access          string               `json:"access"`
	Revision        int                  `json:"revision,omitempty"`
	Code            *PrivateRoomCodeInfo `json:"code,omitempty"`
	Cameras         []ResourceInfo       `json:"cameras,omitempty"`
	LiveCameraID    string               `json:"liveCameraId,omitempty"`
	LiveCameraLabel string               `json:"liveCameraLabel,omitempty"`
}
