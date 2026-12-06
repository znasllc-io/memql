package calls

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// private_rooms.go -- a Callkey's SAVED PRIVATE ROOMS: the rows, and the three acts its
// owner makes on them through the workflows route (list, save, remove and code actions).
// Design record: memql-callkey docs/design/2026-12-01-private-rooms.md. The rules are the
// pure module's (component/calls private_room.go); what a
// saved room opens, and every closure of the call it opens, is private_visit.go's.
//
// # What a saved room is
//
// A definition and nothing else: its name, its cameras in order (ids of sources in the
// Callkey's own library, resource_store.go), how long a visit lasts, who may enter, and
// whether guided skills are on. It holds no media room, no seat and no reserve, so it
// costs nothing while it is closed. Entering it opens a visit, an ordinary configured call
// (private_visit.go).
//
// # Two kinds of row, with code lookup by digest
//
// One v1:calls:privateRoom row per saved room (kind room), and one per Callkey that lists
// its rooms in the order they were made (kind index). Both ids are derived. Room-code
// lookup alone uses the digest's shared lookup key 33, never a new MemoryNodes index;
// every other read is by id. No lookup changes
// "MemoryNodes": the index row's from the site and the key (privateRoomIndexID), a room's
// from the site, the key and the request that created it (privateRoomID).
//
//   - WHY A ROOM'S ID COMES FROM ITS CREATING REQUEST. A create whose reply was lost is
//     sent again with the same request id, derives the same id, finds the row it made and
//     answers it: no second room, and no journal of requests to keep. A request id used
//     again for a different room is refused (private_room_request_conflict).
//   - WHY A REMOVED ROOM KEEPS ITS ROW (status removed). A room's id is what a quote, a
//     call and, in the record's later steps, an agent's approval name. If a removed room's
//     id could be given to a new room, whatever still named the old one would silently
//     name the new one. The row stays, so the id is taken for good.
//   - WHY THE INDEX IS WRITTEN FIRST on a create and LAST on a removal. The list is what a
//     Callkey's eight rooms are counted from, so a failure part-way must never leave a
//     usable room the count does not see. A create writes the index, then the room: cut
//     short, the index names a room with no row, which every reader skips and the retried
//     create finishes. A removal marks the room removed, then drops it from the index:
//     cut short, the index names a removed room, which every reader skips and the next
//     save of the list drops.
//
// # Who may act, and under which gates
//
// A PERSON'S OWN ACCOUNT SESSION OF THE CALLKEY, and nobody else (privateRoomHolder): a
// Passkey sign-in or the linked MemQL account, never a typed raw key, a link's session or
// an agent's grant. A save or a removal is decided under the Callkey's account and key
// gates from rows read fresh, the gates every start, join and source start of that
// Callkey also takes, so a room cannot change between a visit's quote and its opening
// without the opening seeing it, whichever replica each lands on.
//
// A SAVED ROOM IS NOT CHANGED OR REMOVED WHILE A VISIT OF IT IS OPEN
// (private_room_open). The record does not say what an open visit should do when its
// room's cameras, length or name change under it, so this step does not decide it: the
// owner closes the room first, which is one Leave. KNOWN LIMITATION, stated in the runbook.
//
// # Which actor
//
// These are a site's rows like every calls row: read and written as the site's owner with
// internal origin, marked for the site's account (store.go ownerContext). One read and one
// write reach them (privateRoomRowByID, writePrivateRoomRow).

const privateRoomConcept = "v1:calls:privateRoom"

// The kinds and statuses of a v1:calls:privateRoom row.
const (
	privateRoomKindRoom  = "room"
	privateRoomKindIndex = "index"
	privateRoomActive    = "active"
	privateRoomRemoved   = "removed"
)

// privateRoomIDShape is what both derived ids look like: the first 32 hex symbols of a
// digest. A request that names anything else names no room, and costs no read.
var privateRoomIDShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// privateRoomState is a saved room's definition as its row's stateData holds it.
type privateRoomState struct {
	OwnerUserID          string
	Name                 string
	Cameras              []string
	VisitMinutes         int
	Access               string
	Insights             bool
	CodeHint             string
	CodeExpiresAt        time.Time
	CodeGeneration       int
	GuestLimit           int
	Revision             int
	CreatedAt, UpdatedAt time.Time
}

func (v privateRoomState) spec() callrules.PrivateRoomSpec {
	return callrules.PrivateRoomSpec{Name: v.Name, Cameras: slices.Clone(v.Cameras), VisitMinutes: v.VisitMinutes, Access: callrules.PrivateAccessOwner, Insights: v.Insights}
}

// privateRoomRow is one saved room. Its ids are BARE.
type privateRoomRow struct {
	ID, SiteID, KeyID, Status string
	// AccountID is the account the row records (its site's), or, for a row not written
	// yet, the account its writer was handed: what every borrow for it is marked with.
	AccountID  string
	Version    time.Time
	CodeDigest string
	State      privateRoomState
}

// active is the concept's rule: an absent status reads as active.
func (r *privateRoomRow) active() bool {
	return r != nil && (r.Status == "" || r.Status == privateRoomActive)
}

// privateRoomIndex is a Callkey's list of its saved rooms, in the order they were made.
type privateRoomIndex struct {
	ID, SiteID, KeyID, AccountID string
	Version                      time.Time
	OwnerUserID                  string
	Rooms                        []string
}

func privateRoomIndexID(site, key string) string {
	return callrules.HistoryDigest(nil, "private-room-index", site, key)[:32]
}

func privateRoomID(site, key, request string) string {
	return callrules.HistoryDigest(nil, "private-room", site, key, request)[:32]
}

// ---------------------------------------------------------------------------
// the rows
// ---------------------------------------------------------------------------

// privateRoomRowByID is the one read of a v1:calls:privateRoom row, of either kind, as
// the site's owner. A miss is (nil, nil).
func (s *Store) privateRoomRowByID(ctx context.Context, owner, siteAccount, rowID string) (map[string]any, error) {
	call, err := langparser.RenderCall("callsPrivateRoomById", map[string]any{"id": rowID})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "a saved private room", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// writePrivateRoomRow is the one write: a whole new version of a row of either kind,
// fenced on the version it was decided from, or on the row's absence when prior is zero.
func (s *Store) writePrivateRoomRow(ctx context.Context, owner, siteAccount, rowID, siteID, keyID, kind, status, stateData, codeDigest string, prior, version time.Time) error {
	call, err := langparser.RenderCall("saveCallsPrivateRoom", map[string]any{
		"rowId": rowID, "versionTime": versionStamp(version), "siteId": siteID, "keyId": keyID,
		"kind": kind, "status": status, "stateData": stateData, "codeDigest": codeDigest,
	})
	fence := absent(privateRoomConcept, rowID)
	if !prior.IsZero() {
		fence = at(privateRoomConcept, rowID, prior)
	}
	return s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "the saved private room", call, err)
}

func privateRoomUnavailable() error {
	return callrules.Refuse(callrules.ErrConflict, "private_room_unavailable", "the saved private room cannot be read")
}

// privateRoom reads one saved room on one site, whatever its status, or nil when no row
// holds that id. A row that is not a room of this site and owner, or does not decode, is
// refused rather than trusted: the caller holds only what the row itself proves. Whose
// room it is (KeyID) and whether it still opens anything (active) are the caller's to
// ask, since they decide differently for an owner, a stranger and a visit already open.
func (s *Store) privateRoom(ctx context.Context, owner, siteAccount, siteID, roomID string) (*privateRoomRow, error) {
	if !privateRoomIDShape.MatchString(roomID) {
		return nil, nil
	}
	r, err := s.privateRoomRowByID(ctx, owner, siteAccount, roomID)
	if err != nil || r == nil {
		return nil, err
	}
	if rowString(r, "kind") != privateRoomKindRoom {
		// An index row's id names no room: a miss, as any id no room holds is.
		return nil, nil
	}
	d := &privateRoomRow{
		ID: memql.BareShortId(rowString(r, "id")), SiteID: memql.BareShortId(rowString(r, "siteId")), KeyID: memql.BareShortId(rowString(r, "keyId")),
		Status: rowString(r, "status"), AccountID: memql.BareShortId(rowString(r, "accountId")), Version: rowTime(r, "createdAt"), CodeDigest: rowString(r, "codeDigest"),
	}
	data := rowString(r, "stateData")
	if len(data) > 16384 || json.Unmarshal([]byte(data), &d.State) != nil || d.ID != roomID || d.SiteID != siteID || d.KeyID == "" ||
		d.State.OwnerUserID != owner || d.State.Revision < 1 {
		return nil, privateRoomUnavailable()
	}
	if _, ok := callrules.NormalPrivateRoomSpec(d.State.spec()); !ok {
		return nil, privateRoomUnavailable()
	}
	code := d.CodeDigest != "" && d.State.Access == callrules.PrivateAccessCode && d.State.CodeGeneration > 0 && !d.State.CodeExpiresAt.IsZero() && d.State.GuestLimit >= 1 && d.State.GuestLimit <= callrules.MaxPrivateRoomGuests
	ownerOnly := d.CodeDigest == "" && d.State.Access == callrules.PrivateAccessOwner && d.State.CodeGeneration == 0 && d.State.CodeExpiresAt.IsZero() && d.State.GuestLimit == 0 && d.State.CodeHint == ""
	if !code && !ownerOnly {
		return nil, privateRoomUnavailable()
	}
	return d, nil
}

// savePrivateRoom writes a saved room's next version (its first, when it has none).
func (s *Store) savePrivateRoom(ctx context.Context, d *privateRoomRow, now time.Time) error {
	data, err := json.Marshal(d.State)
	if err != nil || len(data) > 16384 {
		return privateRoomUnavailable()
	}
	version := memql.VersionTimeAfter(d.Version, now)
	if err := s.writePrivateRoomRow(ctx, d.State.OwnerUserID, d.AccountID, d.ID, d.SiteID, d.KeyID, privateRoomKindRoom, d.Status, string(data), d.CodeDigest, d.Version, version); err != nil {
		return err
	}
	d.Version = version
	return nil
}

// privateRoomIndexFor reads a Callkey's list of saved rooms, or an empty list not yet
// written for a Callkey that never saved one.
func (s *Store) privateRoomIndexFor(ctx context.Context, owner, siteAccount, siteID, keyID string) (*privateRoomIndex, error) {
	indexID := privateRoomIndexID(siteID, keyID)
	out := &privateRoomIndex{ID: indexID, SiteID: siteID, KeyID: keyID, AccountID: memql.BareShortId(siteAccount), OwnerUserID: owner, Rooms: []string{}}
	r, err := s.privateRoomRowByID(ctx, owner, siteAccount, indexID)
	if err != nil || r == nil {
		return out, err
	}
	var state struct {
		OwnerUserID string
		Rooms       []string
	}
	data := rowString(r, "stateData")
	if rowString(r, "kind") != privateRoomKindIndex || len(data) > 16384 || json.Unmarshal([]byte(data), &state) != nil ||
		memql.BareShortId(rowString(r, "siteId")) != siteID || memql.BareShortId(rowString(r, "keyId")) != keyID || state.OwnerUserID != owner ||
		len(state.Rooms) > 4*callrules.MaxPrivateRooms {
		return nil, privateRoomUnavailable()
	}
	out.AccountID, out.Version = memql.BareShortId(rowString(r, "accountId")), rowTime(r, "createdAt")
	for _, roomID := range state.Rooms {
		if !privateRoomIDShape.MatchString(roomID) || slices.Contains(out.Rooms, roomID) {
			return nil, privateRoomUnavailable()
		}
		out.Rooms = append(out.Rooms, roomID)
	}
	if out.AccountID == "" {
		out.AccountID = memql.BareShortId(siteAccount)
	}
	return out, nil
}

func (s *Store) savePrivateRoomIndex(ctx context.Context, d *privateRoomIndex, now time.Time) error {
	data, err := json.Marshal(struct {
		OwnerUserID string
		Rooms       []string
	}{d.OwnerUserID, d.Rooms})
	if err != nil || len(data) > 16384 {
		return privateRoomUnavailable()
	}
	version := memql.VersionTimeAfter(d.Version, now)
	if err := s.writePrivateRoomRow(ctx, d.OwnerUserID, d.AccountID, d.ID, d.SiteID, d.KeyID, privateRoomKindIndex, privateRoomActive, string(data), "", d.Version, version); err != nil {
		return err
	}
	d.Version = version
	return nil
}

// privateRoomsFor is a Callkey's saved rooms that still open something, in the order
// its list names them, with the list itself. A listed id with no row (a create cut
// short), a removed room (a removal cut short) and a row of another key are skipped.
func (s *Store) privateRoomsFor(ctx context.Context, owner, siteAccount, siteID, keyID string) (*privateRoomIndex, []*privateRoomRow, error) {
	index, err := s.privateRoomIndexFor(ctx, owner, siteAccount, siteID, keyID)
	if err != nil {
		return nil, nil, err
	}
	rooms := make([]*privateRoomRow, 0, len(index.Rooms))
	for _, roomID := range index.Rooms {
		room, err := s.privateRoom(ctx, owner, siteAccount, siteID, roomID)
		if err != nil {
			return nil, nil, err
		}
		if room.active() && room.KeyID == keyID {
			rooms = append(rooms, room)
		}
	}
	return index, rooms, nil
}

// ---------------------------------------------------------------------------
// who may act
// ---------------------------------------------------------------------------

func privateRoomsDisabled() error {
	return callrules.Refuse(callrules.ErrForbidden, callrules.ReasonPrivateRoomsDisabled, "private rooms are not turned on for this deployable")
}

// privateRefusal is the refusal of an act a private call never takes (ReasonPrivateRoom).
func privateRefusal() error {
	return callrules.Refuse(callrules.ErrForbidden, callrules.ReasonPrivateRoom, "a private room does not take this")
}

// ownAccountSession reports whether a session is a person's own account session of the
// named Callkey: signed in with a Passkey or the linked MemQL account
// (humanAccountSession), still usable, and the Callkey's own. A typed raw key's session
// and a link's carry no credential. An agent's delegated session carries its approver's
// credential but no sign-in stamp, and its request carries the grant, which is asked
// beside this and never inferred from it (callrules.PrivateSeatAsk.Delegated).
func ownAccountSession(row *sessionRow, keyID string, now time.Time) bool {
	return row.usable(now) && row.humanAccountSession() && keyID != "" && row.KeyID == keyID
}

// privateRoomHolder resolves who is asking to list, save or remove a saved room, or to
// quote a visit: a person's own account session of an active, claimed Callkey of this
// deployable, on a deployable whose privateRooms switch is on. The switch is asked first
// and of everybody, so a deployable that never turned private rooms on answers the same
// thing whoever asks.
func (s *Service) privateRoomHolder(ctx context.Context, site callrules.SiteRef, token string) (keyHolder, callrules.Policy, error) {
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return keyHolder{}, policy, err
	}
	if !policy.PrivateRooms {
		return keyHolder{}, policy, privateRoomsDisabled()
	}
	h, err := s.authenticatedKey(ctx, callrules.Session{Site: site, Token: token})
	if err != nil {
		return keyHolder{}, policy, err
	}
	if ctx.Value(agentCallContext{}) != nil || !ownAccountSession(h.row, h.row.KeyID, s.now()) {
		return keyHolder{}, policy, callrules.Refuse(callrules.ErrForbidden, "passkey_required", "sign in to this Callkey to use private rooms")
	}
	key, err := s.store.keyByID(ctx, site.OwnerUserID, site.AccountID, h.row.KeyID)
	if err != nil {
		return keyHolder{}, policy, err
	}
	if key == nil || key.SiteID != site.SiteID || !keyActive(key.Status) {
		return keyHolder{}, policy, accountRefusal("key_unavailable")
	}
	return h, policy, nil
}

// ---------------------------------------------------------------------------
// list, save, remove
// ---------------------------------------------------------------------------

// PrivateRoom is the workflows route's typed private room request (the file note): list
// the Callkey's saved rooms, save one, or remove one.
func (s *Service) PrivateRoom(ctx context.Context, site callrules.SiteRef, token string, req callrules.PrivateRoomRequest) (callrules.PrivateRoomResult, error) {
	empty := callrules.PrivateRoomResult{}
	site, err := checkSite(site)
	if err != nil {
		return empty, err
	}
	// The shape of each action, before anything is read: an action takes its own fields
	// and no others, as the route's other typed requests do.
	switch req.Action {
	case callrules.PrivateRoomList:
		if !reflect.DeepEqual(req, callrules.PrivateRoomRequest{Action: req.Action}) {
			return empty, callrules.ErrInvalid
		}
	case callrules.PrivateRoomSave:
		creating := req.ID == ""
		if req.Room == nil || creating != (req.RequestID != "") || creating != (req.ExpectedRevision == 0) ||
			creating && !fundingOperationID.MatchString(req.RequestID) || !creating && (!privateRoomIDShape.MatchString(req.ID) || req.ExpectedRevision < 1) {
			return empty, callrules.ErrInvalid
		}
	case callrules.PrivateRoomRemove:
		if req.Room != nil || req.RequestID != "" || !privateRoomIDShape.MatchString(req.ID) || req.ExpectedRevision < 1 || req.GuestLimit != 0 || req.Expiry != "" {
			return empty, callrules.ErrInvalid
		}
	case callrules.PrivateRoomCodeCreate, callrules.PrivateRoomCodeReplace, callrules.PrivateRoomCodeExpiry, callrules.PrivateRoomCodeDisable:
		if !validPrivateCodeRequest(req) {
			return empty, callrules.ErrInvalid
		}
	default:
		return empty, callrules.ErrInvalid
	}
	var spec callrules.PrivateRoomSpec
	if req.Room != nil {
		var ok bool
		if spec, ok = callrules.NormalPrivateRoomSpec(*req.Room); !ok {
			return empty, callrules.ErrInvalid
		}
	}
	h, _, err := s.privateRoomHolder(ctx, site, token)
	if err != nil {
		return empty, err
	}
	if req.Action == callrules.PrivateRoomList {
		return s.privateRoomAnswer(memql.ContextWithFreshRead(ctx), h)
	}
	release, err := s.gates(ctx, accountGate(h.row.KeyID), keyGate(h.row.KeyID))
	if err != nil {
		return empty, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	// Who is asking, again, from rows as they stand under the gates: a sign-out, a revoked
	// Passkey or a switch turned off since the first ask decides here.
	if h, _, err = s.privateRoomHolder(fresh, site, token); err != nil {
		return empty, err
	}
	keyID := h.row.KeyID
	now := s.now()
	if req.Action == callrules.PrivateRoomCodeCreate || req.Action == callrules.PrivateRoomCodeReplace || req.Action == callrules.PrivateRoomCodeExpiry || req.Action == callrules.PrivateRoomCodeDisable {
		return s.changePrivateRoomCode(fresh, h, req)
	}
	if req.Action == callrules.PrivateRoomSave && req.ID == "" {
		if err := s.createPrivateRoom(fresh, h, privateRoomID(site.SiteID, keyID, req.RequestID), spec, now); err != nil {
			return empty, err
		}
		return s.privateRoomAnswer(fresh, h)
	}
	room, err := s.store.privateRoom(fresh, site.OwnerUserID, site.AccountID, site.SiteID, req.ID)
	if err != nil {
		return empty, err
	}
	// A room of another Callkey, a removed one and one that never was are one answer.
	if !room.active() || room.KeyID != keyID {
		return empty, callrules.ErrNotFound
	}
	if room.State.Revision != req.ExpectedRevision {
		return empty, callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomRevision, "the room changed since it was read")
	}
	if open, err := s.privateVisitOpen(fresh, site, keyID, room.ID); err != nil {
		return empty, err
	} else if open != nil {
		return empty, callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomOpen, "close the room before changing or removing it")
	}
	if req.Action == callrules.PrivateRoomRemove {
		// The room first, so it opens nothing from this write on; then the list (the file note).
		room.Status, room.State.Revision, room.State.UpdatedAt = privateRoomRemoved, room.State.Revision+1, now
		if err := s.store.savePrivateRoom(fresh, room, now); err != nil {
			return empty, err
		}
		if err := s.dropFromPrivateRoomIndex(fresh, h, room.ID, now); err != nil {
			return empty, err
		}
		return s.privateRoomAnswer(fresh, h)
	}
	if reflect.DeepEqual(room.State.spec(), spec) {
		return s.privateRoomAnswer(fresh, h)
	}
	if err := s.privateRoomCamerasKnown(fresh, h, spec.Cameras); err != nil {
		return empty, err
	}
	room.State.Name, room.State.Cameras, room.State.VisitMinutes, room.State.Insights = spec.Name, spec.Cameras, spec.VisitMinutes, spec.Insights
	room.State.Revision, room.State.UpdatedAt = room.State.Revision+1, now
	if err := s.store.savePrivateRoom(fresh, room, now); err != nil {
		return empty, err
	}
	return s.privateRoomAnswer(fresh, h)
}

// createPrivateRoom makes one room at the id its request derives, under the Callkey's
// gates: the index first, then the room (the file note). A retry of the request that made
// it changes nothing; the same request id for another definition is a conflict.
func (s *Service) createPrivateRoom(ctx context.Context, h keyHolder, roomID string, spec callrules.PrivateRoomSpec, now time.Time) error {
	site, keyID := h.site, h.row.KeyID
	prior, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, roomID)
	if err != nil {
		return err
	}
	if prior != nil {
		// The room this request made: answered again while it stands as it was made, and a
		// conflict once it was edited, removed, or the request id is another key's.
		if prior.active() && prior.KeyID == keyID && prior.State.Revision == 1 && reflect.DeepEqual(prior.State.spec(), spec) {
			return nil
		}
		return callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomRequest, "that request id already made a room")
	}
	if err := s.privateRoomCamerasKnown(ctx, h, spec.Cameras); err != nil {
		return err
	}
	index, rooms, err := s.store.privateRoomsFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID, keyID)
	if err != nil {
		return err
	}
	if len(rooms) >= callrules.MaxPrivateRooms {
		return callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomLimit, "a Callkey keeps at most eight private rooms")
	}
	// The list as it should stand: the rooms that still open something, then this one. An
	// id a create or a removal cut short left behind is dropped here, unless it is this
	// request's own, which is the retry finishing what the first try began.
	listed := make([]string, 0, len(rooms)+1)
	for _, room := range rooms {
		listed = append(listed, room.ID)
	}
	listed = append(listed, roomID)
	if !slices.Equal(index.Rooms, listed) {
		index.Rooms = listed
		if err := s.store.savePrivateRoomIndex(ctx, index, now); err != nil {
			return err
		}
	}
	return s.store.savePrivateRoom(ctx, &privateRoomRow{
		ID: roomID, SiteID: site.SiteID, KeyID: keyID, Status: privateRoomActive, AccountID: site.AccountID,
		State: privateRoomState{
			OwnerUserID: site.OwnerUserID, Name: spec.Name, Cameras: spec.Cameras, VisitMinutes: spec.VisitMinutes,
			Access: spec.Access, Insights: spec.Insights, Revision: 1, CreatedAt: now, UpdatedAt: now,
		},
	}, now)
}

// dropFromPrivateRoomIndex writes a Callkey's list without one room, and without any id
// that no longer names a room that opens something.
func (s *Service) dropFromPrivateRoomIndex(ctx context.Context, h keyHolder, roomID string, now time.Time) error {
	index, rooms, err := s.store.privateRoomsFor(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID, h.row.KeyID)
	if err != nil {
		return err
	}
	listed := make([]string, 0, len(rooms))
	for _, room := range rooms {
		if room.ID != roomID {
			listed = append(listed, room.ID)
		}
	}
	if slices.Equal(index.Rooms, listed) {
		return nil
	}
	index.Rooms = listed
	return s.store.savePrivateRoomIndex(ctx, index, now)
}

// privateRoomCamerasKnown holds every camera a save names to a source of the Callkey's
// own library now. A camera is named by its id and nothing else: Callkey takes no camera
// address, password or pull URL here or anywhere.
func (s *Service) privateRoomCamerasKnown(ctx context.Context, h keyHolder, cameras []string) error {
	if len(cameras) == 0 {
		return nil
	}
	library, err := s.store.resourceState(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID, h.row.KeyID)
	if err != nil {
		return err
	}
	for _, camera := range cameras {
		if resourceSource(library, camera) == nil {
			return callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomCamera, "a camera must be a source of this Callkey's library")
		}
	}
	return nil
}

// privateRoomCameras is a saved room's cameras that are sources of the library now, in
// the room's order, each as the library lists it (its label, its revision, and its lease
// when one is live). A camera whose source left the library is not listed: it can no
// longer be started, so it is neither shown nor counted.
func privateRoomCameras(room *privateRoomRow, library *resourceRow) []callrules.ResourceInfo {
	listed := resourceAnswer(library).Resources
	out := make([]callrules.ResourceInfo, 0, len(room.State.Cameras))
	for _, camera := range room.State.Cameras {
		for _, source := range listed {
			if source.ID == camera {
				out = append(out, source)
				break
			}
		}
	}
	return out
}

// privateRoomAnswer is the Callkey's saved rooms as their owner reads them: each with its
// cameras as the library lists them now, and whether a visit of it is open.
func (s *Service) privateRoomAnswer(ctx context.Context, h keyHolder) (callrules.PrivateRoomResult, error) {
	out := callrules.PrivateRoomResult{Rooms: []callrules.PrivateRoomInfo{}, Limits: callrules.CurrentPrivateRoomLimits()}
	site, keyID := h.site, h.row.KeyID
	_, rooms, err := s.store.privateRoomsFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID, keyID)
	if err != nil || len(rooms) == 0 {
		return out, err
	}
	library, err := s.store.resourceState(ctx, site.OwnerUserID, site.AccountID, site.SiteID, keyID)
	if err != nil {
		return out, err
	}
	open, err := s.store.openRoomsForKey(ctx, site.OwnerUserID, site.AccountID, keyID)
	if err != nil {
		return out, err
	}
	for _, room := range rooms {
		info := callrules.PrivateRoomInfo{
			ID: room.ID, Name: room.State.Name, Cameras: privateRoomCameras(room, library), VisitMinutes: room.State.VisitMinutes,
			Access: room.State.Access, Insights: room.State.Insights, Revision: room.State.Revision, UpdatedAt: room.State.UpdatedAt,
		}
		for _, call := range open {
			if call.PrivateRoomID == room.ID && call.SiteID == site.SiteID {
				info.Open, info.CallID = true, call.ID
				if room.CodeDigest != "" {
					seats, err := s.store.seatsForRoom(ctx, site.OwnerUserID, site.AccountID, call.ID)
					if err != nil {
						return out, err
					}
					info.Code = privateRoomCodeInfo(room, seats)
				}
			}
		}
		if room.CodeDigest != "" && info.Code == nil {
			info.Code = privateRoomCodeInfo(room, nil)
		}
		out.Rooms = append(out.Rooms, info)
	}
	return out, nil
}

// privateVisitOpen is the open visit of a saved room, or nil: the open call of the
// Callkey whose room row names it. A Callkey has one open call, so it has at most one.
func (s *Service) privateVisitOpen(ctx context.Context, site callrules.SiteRef, keyID, privateRoomID string) (*roomRow, error) {
	open, err := s.store.openRoomsForKey(ctx, site.OwnerUserID, site.AccountID, keyID)
	if err != nil {
		return nil, err
	}
	for i := range open {
		if open[i].PrivateRoomID == privateRoomID && open[i].SiteID == site.SiteID && open[i].KeyID == keyID && open[i].open() {
			return &open[i], nil
		}
	}
	return nil, nil
}
