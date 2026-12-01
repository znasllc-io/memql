package calls

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// Drive the built-in skills through the same persisted requests and per-seat read
// projections as the player. Only the SFU track inventory and ingress are simulated.
//
// The CURRENT version of every skill is walked until each of its steps has been
// reached: a decision the facilitator makes takes its next choice on each visit, an
// observed decision is answered both ways, and every approved alternative is taken
// once, after its waiting period. A superseded version is walked once, straight
// through: it stays startable for the bookings and approvals that pin it.
//
// Skills share a room, in groups, because this package's time is budgeted in the
// pipeline (scripts/ci/db-test-budgets.yaml) and a room of its own for each record
// cost more than the walks themselves. A group ends before its waiting periods add
// up to the room's funded half hour.
func TestWorkflowCatalogDatabaseFacilitatorAndParticipant(t *testing.T) {
	definitions, err := workflowCatalog()
	require.NoError(t, err)
	require.NotEmpty(t, definitions)
	latest := map[string]int{}
	for _, d := range definitions {
		latest[d.ID] = max(latest[d.ID], d.Version)
	}
	type shelf struct {
		name    string
		waited  time.Duration
		members []callrules.WorkflowDefinition
	}
	shelves := []*shelf{}
	for _, d := range definitions {
		name, wait := "superseded", time.Duration(0)
		if latest[d.ID] == d.Version {
			name = d.Category
			for _, node := range d.Nodes {
				if node.Readiness != nil && node.Readiness.FallbackNodeID != "" {
					wait += time.Duration(node.Readiness.TimeoutSeconds+1) * time.Second
				}
			}
		}
		var open *shelf
		for _, candidate := range shelves {
			if candidate.name == name && candidate.waited+wait <= 12*time.Minute {
				open = candidate
			}
		}
		if open == nil {
			open = &shelf{name: name}
			shelves = append(shelves, open)
		}
		open.waited += wait
		open.members = append(open.members, d)
	}
	for i, group := range shelves {
		// A room, and the installation it stands in, belongs to its group's subtest:
		// it is taken down before the next group builds its own.
		t.Run(fmt.Sprintf("%02d %s", i+1, group.name), func(t *testing.T) {
			room := newCatalogRoom(t, fmt.Sprintf("catalog-%d", i+1))
			if room == nil {
				return
			}
			for _, d := range group.members {
				t.Run(fmt.Sprintf("%s/v%d", d.ID, d.Version), func(t *testing.T) { room.walk(t, d, latest[d.ID] == d.Version) })
			}
		})
	}
}

// catalogRoom is one funded call with a host and two guests in it.
type catalogRoom struct {
	cw       *callWorld
	key      accountTestKey
	start    callrules.StartResult
	hostSeat string
	guests   []callrules.Session
	people   []MediaParticipant
	last     *callrules.WorkflowRun
	nonce    int
}

func newCatalogRoom(t *testing.T, name string) *catalogRoom {
	t.Helper()
	cw, key, start, _ := workflowResourceFixture(t, name)
	if cw == nil {
		return nil
	}
	host, err := cw.svc.hostOf(context.Background(), *key.result.Session)
	require.NoError(t, err)
	firstJoin, first, err := cw.join(start.Call.GuestToken, "First participant")
	require.NoError(t, err)
	secondJoin, second, err := cw.join(start.Call.GuestToken, "Second participant")
	require.NoError(t, err)
	room := &catalogRoom{cw: cw, key: key, start: start, hostSeat: host.seat.ID, guests: []callrules.Session{first, second}}
	for i, id := range []string{start.Join.Identity, firstJoin.Identity, secondJoin.Identity} {
		p := person(id, MediaTrack{SID: fmt.Sprintf("microphone-%d", i), Source: "microphone"}, MediaTrack{SID: fmt.Sprintf("camera-%d", i), Source: "camera"}, MediaTrack{SID: fmt.Sprintf("screen-%d", i), Source: "screen_share"})
		p.SID = fmt.Sprintf("participant-%d", i)
		room.people = append(room.people, p)
	}
	return room
}

func (room *catalogRoom) id(label string) string {
	room.nonce++
	return fmt.Sprintf("catalog-walk-%s-%06d", label, room.nonce)
}

// catalogWalk is one skill's walk in a room.
type catalogWalk struct {
	t            *testing.T
	room         *catalogRoom
	d            callrules.WorkflowDefinition
	bindings     map[string]string
	sources      map[string]callrules.ResourceInfo
	refs         map[string]callrules.WorkflowResourceRef
	publications map[string]string
	live         string
	visited      map[string]bool
	shown        map[string]bool
	turns        map[string]int
}

func (room *catalogRoom) walk(t *testing.T, d callrules.WorkflowDefinition, exhaustive bool) {
	ctx := context.Background()
	w := &catalogWalk{t: t, room: room, d: d, bindings: map[string]string{}, sources: map[string]callrules.ResourceInfo{}, refs: map[string]callrules.WorkflowResourceRef{}, publications: map[string]string{}, visited: map[string]bool{}, shown: map[string]bool{}, turns: map[string]int{}}
	speakers := []string{room.guests[0].SeatID, room.guests[1].SeatID}
	slot := 0
	for _, role := range d.Roles {
		if role.ID == "facilitator" || role.ID == "supervisor" {
			w.bindings[role.ID] = room.hostSeat
			continue
		}
		w.bindings[role.ID] = speakers[slot%len(speakers)]
		slot++
	}
	for _, source := range d.Resources {
		spec := resourceTestSpec()
		spec.Label = fmt.Sprintf("%s %d %s", d.ID, d.Version, source.ID)
		spec.Kind = source.Kind
		reg, err := room.cw.svc.Resource(ctx, room.cw.ref, room.key.result.Session.Token, callrules.ResourceRequest{Action: "register", RequestID: room.id("register"), Resource: &spec})
		require.NoError(t, err)
		require.NotEmpty(t, reg.Resources)
		info := reg.Resources[len(reg.Resources)-1]
		w.sources[source.ID] = info
		w.refs[source.ID] = callrules.WorkflowResourceRef{ResourceID: info.ID, Revision: info.Revision}
	}
	// The room is shared: leave it with no live source and everybody's media back,
	// whatever this skill's walk did. A live source counts against the installation.
	t.Cleanup(func() {
		if w.live != "" {
			_, _ = room.cw.svc.Resource(ctx, room.cw.ref, room.key.result.Session.Token, callrules.ResourceRequest{Action: "stop", RoomID: room.start.Call.ID, ResourceID: w.sources[w.live].ID})
			w.live = ""
		}
		w.present()
	})
	// One source is live in a room at a time. A skill with one source has it live
	// from the start; a skill with several brings each up when a step asks for it.
	if len(d.Resources) == 1 {
		w.goLive(d.Resources[0].ID)
	}
	w.present()
	runs := 1
	if exhaustive {
		runs = 8
	}
	for run := 0; run < runs; run++ {
		w.once(run, exhaustive)
		if !exhaustive || w.complete() {
			break
		}
	}
	if exhaustive {
		missing := []string{}
		for _, node := range d.Nodes {
			if !w.visited[node.ID] {
				missing = append(missing, node.ID)
			}
		}
		require.Empty(t, missing, "steps no run reached")
	}
}

func (w *catalogWalk) complete() bool {
	for _, node := range w.d.Nodes {
		if !w.visited[node.ID] {
			return false
		}
	}
	return true
}

// goLive makes one of the skill's sources the room's live source, ending any other.
func (w *catalogWalk) goLive(slotID string) {
	w.t.Helper()
	info := w.sources[slotID]
	out, err := w.room.cw.svc.Resource(context.Background(), w.room.cw.ref, w.room.key.result.Session.Token, callrules.ResourceRequest{Action: "switch", RoomID: w.room.start.Call.ID, ResourceID: info.ID, ExpectedRevision: info.Revision, RequestID: w.room.id("live")})
	require.NoError(w.t, err)
	require.NotNil(w.t, out.Publication)
	w.publications[slotID] = out.Publication.Identity
	w.live = slotID
}

// present sets what the media server reports: everybody's tracks, less the named
// track sources, and the live source unless it is named as "source".
func (w *catalogWalk) present(without ...string) {
	inventory := []MediaParticipant{}
	for _, p := range w.room.people {
		p.Tracks = slices.DeleteFunc(slices.Clone(p.Tracks), func(track MediaTrack) bool { return slices.Contains(without, track.Source) })
		inventory = append(inventory, p)
	}
	if w.live != "" && !slices.Contains(without, "source") {
		for _, source := range w.d.Resources {
			if source.ID == w.live {
				inventory = append(inventory, MediaParticipant{Identity: w.publications[source.ID], SID: "ingress-" + source.ID, Tracks: []MediaTrack{{SID: "source-" + source.ID, Source: source.Source}}})
			}
		}
	}
	w.room.cw.media.setPresent(w.room.start.Call.ID, inventory...)
}

func (w *catalogWalk) snapshot() *callrules.WorkflowRun {
	w.t.Helper()
	return workflowDo(w.t, w.room.cw, w.room.key, callrules.WorkflowRequest{Action: "snapshot"}).Run
}

// unmet names what to take away so a step's requirement is not met, or nothing
// when the step asks for a source that is already not the live one.
func (w *catalogWalk) unmet(node callrules.WorkflowNode) []string {
	without := []string{}
	if node.Requirements.Video {
		without = append(without, "camera")
	}
	if node.Requirements.ScreenShare {
		without = append(without, "screen_share")
	}
	if w.live != "" && slices.Contains(node.Requirements.ResourceIDs, w.live) {
		without = append(without, "source")
	}
	return without
}

// alternative reports whether a step has an approved alternative no run has taken.
func (w *catalogWalk) alternative(id string) bool {
	node, _ := callrules.WorkflowNodeByID(w.d, id)
	return node.Readiness != nil && node.Readiness.FallbackNodeID != "" && !w.visited[node.Readiness.FallbackNodeID]
}

func (w *catalogWalk) once(run int, exhaustive bool) {
	t, room, ctx := w.t, w.room, context.Background()
	label := fmt.Sprintf("run-%d", run)
	req := callrules.WorkflowRequest{Action: "start", SkillID: w.d.ID, Version: w.d.Version, Bindings: w.bindings, ResourceBindings: w.refs, IdempotencyKey: room.id(label + "-start")}
	if previous := room.last; previous != nil {
		if !slices.Contains([]string{"completed", "cancelled"}, previous.Status) {
			// A walk that failed left its run open; the next skill starts from a clean room.
			previous = workflowDo(t, room.cw, room.key, workflowCommand(w.snapshot(), "cancel", room.id(label+"-clear"))).Run
		}
		req.RunID, req.ExpectedRevision, req.ExpectedEpoch = previous.ID, previous.Revision, previous.ControlEpoch
	}
	if exhaustive && w.alternative(w.d.EntryNodeID) {
		entry, _ := callrules.WorkflowNodeByID(w.d, w.d.EntryNodeID)
		w.present(w.unmet(entry)...)
	}
	current := workflowDo(t, room.cw, room.key, req).Run
	require.NotNil(t, current)
	require.Equal(t, w.d.Version, current.DefinitionVersion)
	seen := []string{}
	defer func() { room.last = current }()
	for step := 0; step < 400; step++ {
		w.visited[current.NodeID] = true
		seen = append(seen, current.NodeID)
		if current.Parallel != nil {
			for _, branch := range current.Parallel.Branches {
				w.visited[branch.NodeID] = true
			}
		}
		if exhaustive && !w.shown[current.NodeID] {
			w.shown[current.NodeID] = true
			if shown, _ := callrules.WorkflowNodeByID(w.d, current.NodeID); len(w.shown) == 1 || w.guestReadDiffers(shown) {
				w.participantSees(room.guests[len(w.shown)%len(room.guests)], current)
			}
		}
		if current.Status == "completed" {
			break
		}
		node, _ := callrules.WorkflowNodeByID(w.d, current.NodeID)
		if current.Status == "blocked" {
			if exhaustive && w.alternative(current.NodeID) {
				current = w.takeAlternative(current, node)
				continue
			}
			// A step asking for a source that is not the live one waits for its owner.
			require.True(t, workflowResourceResumeCheckable(current.Blockers) && len(node.Requirements.ResourceIDs) == 1, "%s blockers %v", current.NodeID, current.Blockers)
			w.goLive(node.Requirements.ResourceIDs[0])
			w.present()
			current = workflowDo(t, room.cw, room.key, workflowCommand(w.snapshot(), "resume", room.id(label+"-resume"))).Run
			require.Equal(t, "running", current.Status, "%s blockers %v", current.NodeID, current.Blockers)
			continue
		}
		require.Equal(t, "running", current.Status, "%s blockers %v", current.NodeID, current.Blockers)
		if slices.Contains(current.AllowedActions, "evaluate_condition") {
			require.NotNil(t, node.Condition)
			require.NotContains(t, current.AllowedActions, "next")
			require.NotContains(t, current.AllowedActions, "end_turn")
			expected := node.Condition.YesNodeID
			if w.turns[node.ID]%2 == 1 {
				expected = node.Condition.NoNodeID
				source := "screen_share"
				if node.Condition.Test == "camera_published" {
					source = "camera"
				}
				w.present(source)
			}
			w.turns[node.ID]++
			current = workflowDo(t, room.cw, room.key, workflowCommand(current, "evaluate_condition", room.id(label))).Run
			w.present()
			require.Equal(t, expected, current.NodeID)
			continue
		}
		next, actor, target := w.forward(current, room.id(label))
		if target != "" && exhaustive && w.alternative(target) {
			// Enter the step with its requirement unmet, so its waiting period starts.
			destination, _ := callrules.WorkflowNodeByID(w.d, target)
			w.present(w.unmet(destination)...)
		}
		if actor == nil {
			current = workflowDo(t, room.cw, room.key, next).Run
			continue
		}
		_, err := room.cw.svc.Workflow(ctx, room.cw.ref, actor.Token, next)
		require.NoError(t, err, "action %s on %s", next.Action, current.NodeID)
		current = w.snapshot()
	}
	require.Equal(t, "completed", current.Status, "visits %v", seen)
	t.Logf("%s v%d run %d completed; visits %v", w.d.Title, w.d.Version, run+1, seen)
}

// takeAlternative waits out a step's waiting period and takes its approved
// alternative, then gives the room its media back.
func (w *catalogWalk) takeAlternative(current *callrules.WorkflowRun, node callrules.WorkflowNode) *callrules.WorkflowRun {
	t, room := w.t, w.room
	require.NotNil(t, current.Readiness, "%s is blocked without a waiting period", current.NodeID)
	require.NotContains(t, current.AllowedActions, "fallback", "an alternative is offered only after the waiting period")
	room.cw.clock.Advance(time.Duration(node.Readiness.TimeoutSeconds+1) * time.Second)
	waited := w.snapshot()
	require.Contains(t, waited.AllowedActions, "fallback")
	out := workflowDo(t, room.cw, room.key, workflowCommand(waited, "fallback", room.id("alternative"))).Run
	require.Equal(t, node.Readiness.FallbackNodeID, out.NodeID)
	require.Equal(t, "running", out.Status)
	w.present()
	return out
}

// guestReadDiffers names the steps where a guest's read is not simply the host's
// without the controls: a private step, a step somebody is assigned to or must
// acknowledge, a step that features a source, and every gate.
func (w *catalogWalk) guestReadDiffers(node callrules.WorkflowNode) bool {
	return node.Visibility != "all" || node.RoleID != "" || !callrules.EmptyWorkflowRequirements(node.Requirements) ||
		slices.Contains([]string{"acknowledgment", "condition", "repeat", "parallel", "presentation", "finish"}, node.Type)
}

// participantSees checks one guest's projection of a step the first time it is reached.
func (w *catalogWalk) participantSees(guest callrules.Session, host *callrules.WorkflowRun) {
	t := w.t
	out, err := w.room.cw.svc.Workflow(context.Background(), w.room.cw.ref, guest.Token, callrules.WorkflowRequest{Action: "snapshot"})
	require.NoError(t, err)
	require.NotNil(t, out.Run)
	require.Equal(t, host.NodeID, out.Run.NodeID)
	require.Equal(t, host.VisitID, out.Run.VisitID)
	require.Equal(t, host.Status, out.Run.Status)
	for _, forbidden := range []string{"next", "seek", "pause", "end_turn_mute", "arm_turn_timer", "evaluate_condition", "fallback", "resume", "cancel"} {
		require.NotContains(t, out.Run.AllowedActions, forbidden)
	}
	require.Empty(t, out.Run.ResourceBindings)
	node, _ := callrules.WorkflowNodeByID(w.d, host.NodeID)
	if host.Status == "running" && len(node.Requirements.ResourceIDs) == 1 {
		require.Equal(t, w.publications[node.Requirements.ResourceIDs[0]], out.Run.FeaturedResourceIdentity)
	}
	if node.Visibility == "host" {
		projected, _ := callrules.WorkflowNodeByID(out.Run.Definition, host.NodeID)
		require.Equal(t, "Private step", projected.Label)
		require.Empty(t, projected.Instructions)
	}
}

// forward chooses the next request, who sends it (nil for the host) and, for an
// ordinary move, the step it leads to. A decision takes its next choice each visit.
// An acknowledgment is sent by whoever holds the step's role, from the host's own
// read: the run, its revision and a group's visit are the same for every seat.
func (w *catalogWalk) forward(host *callrules.WorkflowRun, nonce string) (callrules.WorkflowRequest, *callrules.Session, string) {
	t := w.t
	owed := func(id string, acknowledged []string) (bool, *callrules.Session) {
		node, _ := callrules.WorkflowNodeByID(w.d, id)
		if node.Type != "acknowledgment" && !node.Requirements.Acknowledgment {
			return false, nil
		}
		if node.RoleID == "" {
			return len(acknowledged) == 0, nil
		}
		seat := w.bindings[node.RoleID]
		for i := range w.room.guests {
			if w.room.guests[i].SeatID == seat {
				return !slices.Contains(acknowledged, seat), &w.room.guests[i]
			}
		}
		return !slices.Contains(acknowledged, seat), nil
	}
	if host.Parallel != nil && !workflowParallelJoined(host) {
		for _, branch := range host.Parallel.Branches {
			if branch.Status == "joined" {
				continue
			}
			if due, actor := owed(branch.NodeID, branch.AcknowledgedSeatIDs); due {
				req := parallelCommand(host, branch.ID, "ack", nonce)
				req.Acknowledged = true
				return req, actor, ""
			}
			if slices.Contains(branch.AllowedActions, "next") {
				return parallelCommand(host, branch.ID, "next", nonce), nil, ""
			}
		}
		t.Fatalf("no group can move at %s", host.NodeID)
	}
	if due, actor := owed(host.NodeID, host.AcknowledgedSeatIDs); due && host.Parallel == nil {
		req := workflowCommand(host, "ack", nonce)
		req.Acknowledged = true
		return req, actor, ""
	}
	if slices.Contains(host.AllowedActions, "next") {
		req := workflowCommand(host, "next", nonce)
		targets := workflowForwardTargets(host)
		require.NotEmpty(t, targets)
		req.NodeID = targets[w.turns[host.NodeID]%len(targets)]
		if len(targets) > 1 {
			w.turns[host.NodeID]++
		}
		return req, nil, req.NodeID
	}
	t.Fatalf("no allowed path at %s (actions %v)", host.NodeID, host.AllowedActions)
	return callrules.WorkflowRequest{}, nil, ""
}
