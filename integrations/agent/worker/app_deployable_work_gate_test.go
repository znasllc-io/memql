//go:build agent

package worker

// IN A DEPLOYABLE, AN APP ANSWERS AND DOES NOT ACT: the agent's half.
//
// The rule is the engine's (memqlengine.AppDoorForDeployableWork), and the
// engine's router and app client apply it before a call gets here. The gate in
// this package is the last check in front of a machine, and the only one a
// forwarded call meets on the replica holding the machine, whose context
// carries the caller's verified authority and with it where the caller acts.
//
// What it has to hold, for a call whose actor stands in a deployable:
//
//   - a whole step (the session door, a routed Task) is refused: the app would
//     drive its tools through a credential that names no Work destination;
//   - a chat-door turn with a picture or a file is refused: the app opens the
//     file with a tool;
//   - a TOOL-FREE turn is admitted, on the condition the gate reports and every
//     caller applies: the machine must declare that it runs the app without
//     tools. A machine that does not is refused by name, and that is not a
//     gate refusal: the walk goes on, which for a call selection gave a
//     machine means the route's next source. Selection is what gives such a
//     turn a machine that declares it (WHICH MACHINE, at the end);
//   - everything else the gate asks still applies to that turn.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/router"
	workerservice "github.com/znasllc-io/memql/component/worker"
	"github.com/znasllc-io/memql/core/common"
)

// standingIn is a person's own actor acting in a Work destination ("" is MemQL
// OS).
func standingIn(person, destination string) context.Context {
	ctx := auth.ContextWithUserActor(context.Background(), person)
	standing, _ := auth.AccessFromContext(ctx)
	there := *standing
	there.WorkScope = destination
	return auth.ContextWithAccessAsGiven(ctx, &there)
}

var deployableDestinations = []string{"site:canvas:production", "site:canvas:sandbox"}

// stepDoors are the two ways an app is handed a whole step to act on.
var stepDoors = []struct {
	name string
	run  func(t *testing.T, ctx context.Context, f *appGateFixture, writes *journalWrites) error
}{
	{"the session door", func(t *testing.T, ctx context.Context, f *appGateFixture, writes *journalWrites) error {
		_, err := f.delegate(t, writes).RunStep(ctx, sessionHandover(memqlengine.AppDoorPin{}))
		return err
	}},
	{"a routed task", func(t *testing.T, ctx context.Context, f *appGateFixture, _ *journalWrites) error {
		_, err := f.executor(t, nil).Run(ctx, handedOverStep(), nil)
		return err
	}},
}

func pictureTurn() memqlengine.AppCallRequest {
	req := chatTurn()
	req.Images = []common.VisionContent{{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
	return req
}

func fileTurn() memqlengine.AppCallRequest {
	req := chatTurn()
	req.Inputs = []string{"v1:library:artifact:a1"}
	return req
}

// actingTurns are the chat-door turns that hand the app something to open.
var actingTurns = []struct {
	name string
	turn func() memqlengine.AppCallRequest
}{
	{"a picture", pictureTurn},
	{"a file", fileTurn},
}

// chatEntries are the two ways a chat-door turn reaches this gate: asked on
// the node that resolved it, and served for another node on the replica
// holding the machine. refusedBeforeStart is the forwarded entry's own word
// for "nothing opened, try the next machine"; the local entry has none.
var chatEntries = []struct {
	name string
	call func(ctx context.Context, f *appGateFixture, req memqlengine.AppCallRequest) (refusedBeforeStart bool, err error)
}{
	{"the chat door", func(ctx context.Context, f *appGateFixture, req memqlengine.AppCallRequest) (bool, error) {
		_, err := f.inference(nil).Call(ctx, req)
		return true, err
	}},
	{"a forwarded call", func(ctx context.Context, f *appGateFixture, req memqlengine.AppCallRequest) (bool, error) {
		_, refusedBeforeStart, err := f.inference(nil).ServeForwardedAppCall(ctx, "reg-app", req)
		return refusedBeforeStart, err
	}},
}

// whereSessionsOpen records the Work destination of the actor each session on
// w is opened under ("no actor" when the context carries none), in front of
// the machine's own hook. A session's recording is written under that same
// context (component/worker SessionRunner.Run), so this is where it is kept.
func whereSessionsOpen(w *workerservice.Worker, next workerservice.AppSessionFunc) func() []string {
	var mu sync.Mutex
	var scopes []string
	w.SetAppSessionFunc(func(ctx context.Context, req workerservice.AppSessionRequest) (*workerservice.AppSessionHandle, error) {
		scope := "no actor"
		if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
			scope = ac.WorkScope
		}
		mu.Lock()
		scopes = append(scopes, scope)
		mu.Unlock()
		return next(ctx, req)
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), scopes...)
	}
}

// NO STEP OF A DEPLOYABLE'S WORK IS HANDED TO AN APP, on either way in, under
// the gate's own code, with nothing opened on the machine and no child run
// left behind.
//
// The fixture's machine is the person's own, online on this replica, with the
// app allowed and signed in, and it declares that it runs the app without
// tools: only the kind of call can be what stops it. The control further down
// opens the same step for the same person in MemQL OS.
func TestInADeployableNoStepIsHandedToAnApp(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, door := range stepDoors {
			t.Run(destination+"/"+door.name, func(t *testing.T) {
				f := newAppGateFixture(t, "user-1")
				f.declareToolFree(true)
				writes := &journalWrites{}
				err := door.run(t, standingIn("user-1", destination), f, writes)
				if code := refusalCode(err); code != AppGateDeployableWork {
					t.Fatalf("refusal %q (err: %v), want %q", code, err, AppGateDeployableWork)
				}
				if !strings.Contains(err.Error(), memqlengine.AppDeployableWorkReason) {
					t.Fatalf("err = %v, want it to name %q", err, memqlengine.AppDeployableWorkReason)
				}
				if got := f.capture.started(); len(got) != 0 {
					t.Fatalf("a session was started on the machine for a deployable's step: %+v", got)
				}
				if writes.count() != 0 {
					t.Fatalf("a child run was opened for a deployable's step (%d journal write(s))", writes.count())
				}
			})
		}
	}
}

// AN APP IS GIVEN NO PICTURE AND NO FILE OF A DEPLOYABLE'S WORK. The app opens
// either with a tool, so the turn is not tool-free, and it is refused on both
// entries before a machine is chosen. The refusal reads as a shut door, so a
// chat chain moves on to the route's next source.
func TestInADeployableAnAppIsGivenNoPictureAndNoFile(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, acting := range actingTurns {
			for _, entry := range chatEntries {
				t.Run(destination+"/"+acting.name+"/"+entry.name, func(t *testing.T) {
					f := newAppGateFixture(t, "user-1")
					f.declareToolFree(true)
					refusedBeforeStart, err := entry.call(standingIn("user-1", destination), f, acting.turn())
					if code := refusalCode(err); code != AppGateDeployableWork {
						t.Fatalf("refusal %q (err: %v), want %q", code, err, AppGateDeployableWork)
					}
					if !errors.Is(err, memqlengine.ErrAppUnavailable) {
						t.Fatalf("err = %v, want it to read as a shut door", err)
					}
					if !refusedBeforeStart {
						t.Fatal("the refusal must say nothing was started")
					}
					if got := f.capture.started(); len(got) != 0 {
						t.Fatalf("a session was started on the machine: %+v", got)
					}
				})
			}
		}
	}
}

// A TOOL-FREE TURN OF A DEPLOYABLE'S WORK IS ANSWERED, on a machine that
// declares it runs the app without tools. It starts inference-only, and it
// opens under the caller's own actor still standing in the deployable, which
// is the actor the session's recording is written under.
//
// No run is named and no destination is refused here, so the Auto waiver
// (TestAToolFreeTurnInAnAutoGoalRunsOnAMachineThatDeclaresIt) is not what
// asks for the declaration: where the call acts is.
func TestInADeployableAToolFreeTurnIsAnsweredOnAMachineThatDeclaresIt(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, entry := range chatEntries {
			t.Run(destination+"/"+entry.name, func(t *testing.T) {
				f := newAppGateFixture(t, "user-1")
				f.declareToolFree(true)
				opened := whereSessionsOpen(f.machine, f.capture.open)

				_, err := entry.call(standingIn("user-1", destination), f, chatTurn())
				if !reachedMachine(err) {
					t.Fatalf("a tool-free turn of a deployable's work must reach a machine that runs it without tools: %v", err)
				}
				started := f.capture.started()
				if len(started) != 1 || !started[0].InferenceOnly {
					t.Fatalf("the turn must start once, inference-only: %+v", started)
				}
				if got := opened(); len(got) != 1 || got[0] != destination {
					t.Fatalf("the session opened with the caller standing in %q, want %q", got, destination)
				}
			})
		}
	}
}

// A MACHINE THAT MAY RUN ITS TOOLS IS PASSED OVER, by name: a Cockpit that
// says it cannot run the app without tools, and one that predates the
// declaration and says nothing. That is the machine's answer and not the
// gate's, so it carries no gate code and the walk goes on past it.
func TestInADeployableAToolFreeTurnPassesOverAMachineThatMayRunTools(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, declaresNo := range []bool{false, true} {
			for _, entry := range chatEntries {
				name := fmt.Sprintf("%s/declares-no=%v/%s", destination, declaresNo, entry.name)
				t.Run(name, func(t *testing.T) {
					f := newAppGateFixture(t, "user-1")
					if declaresNo {
						f.declareToolFree(false)
					} // else no descriptor at all
					refusedBeforeStart, err := entry.call(standingIn("user-1", destination), f, chatTurn())
					if err == nil || !errors.Is(err, memqlengine.ErrAppUnavailable) || !strings.Contains(err.Error(), "without tools") {
						t.Fatalf("a machine that may run its tools must be passed over by name: %v", err)
					}
					if code := refusalCode(err); code != "" {
						t.Fatalf("the machine's answer came back as the gate's (%q), which would stop a forwarded call at this machine", code)
					}
					if !refusedBeforeStart {
						t.Fatal("the refusal must say nothing was started")
					}
					if got := f.capture.started(); len(got) != 0 {
						t.Fatalf("a session started on a machine that may run its tools: %+v", got)
					}
				})
			}
		}
	}
}

// THE SAME PERSON IN MEMQL OS IS UNCHANGED, on a machine that declares
// nothing: a step reaches it on both ways in, and so does a chat-door turn
// with or without a file. A picture passes the gate too; what stops it in this
// fixture is the node having nowhere to stage one, which is not the gate.
func TestTheSamePersonInMemQLOSStillReachesTheMachine(t *testing.T) {
	ctx := standingIn("user-1", "")
	for _, door := range stepDoors {
		t.Run(door.name, func(t *testing.T) {
			f := newAppGateFixture(t, "user-1")
			err := door.run(t, ctx, f, &journalWrites{})
			if code := refusalCode(err); code != "" {
				t.Fatalf("the gate refused a MemQL OS step with %q: %v", code, err)
			}
			if got := f.capture.started(); len(got) != 1 {
				t.Fatalf("%d session(s) reached the machine (err: %v), want 1", len(got), err)
			}
		})
	}
	for _, turn := range []struct {
		name string
		req  memqlengine.AppCallRequest
	}{{"a tool-free turn", chatTurn()}, {"a file", fileTurn()}} {
		for _, entry := range chatEntries {
			t.Run(turn.name+"/"+entry.name, func(t *testing.T) {
				f := newAppGateFixture(t, "user-1")
				if _, err := entry.call(ctx, f, turn.req); !reachedMachine(err) {
					t.Fatalf("a MemQL OS turn did not reach the machine: %v", err)
				}
				if got := f.capture.started(); len(got) != 1 {
					t.Fatalf("%d session(s) reached the machine, want 1", len(got))
				}
			})
		}
	}
	t.Run("a picture", func(t *testing.T) {
		f := newAppGateFixture(t, "user-1")
		_, err := f.inference(nil).Call(ctx, pictureTurn())
		if code := refusalCode(err); code != "" {
			t.Fatalf("the gate refused a MemQL OS picture turn with %q: %v", code, err)
		}
		var staging *memqlengine.AppVisionStagingFailed
		if !errors.As(err, &staging) {
			t.Fatalf("err = %v, want the turn past the gate and stopped only where its picture is staged", err)
		}
	})
}

// WHERE THE CALL ACTS IS ASKED IN THE GATE'S OWN ORDER. Nobody to act for is
// asked first and keeps its own code. For a call the deployable shuts, where
// it acts is asked before the pin, the run's execution destination and the
// kill switch, none of which could change the answer and two of which read
// rows.
func TestWhereTheCallActsIsAskedBeforeAnyRead(t *testing.T) {
	ctx := standingIn("user-1", "site:canvas:production")

	f := newAppGateFixture(t, "user-1")
	f.store.prefsErr = errors.New("user lookup: statement timeout")
	f.store.destinationErr = errors.New("execution destination requires an accessible work run")
	_, refusal := admitAppSession(ctx, f.store, testLogger(), "user-1",
		memqlengine.AppDoorPin{Pinned: true, By: "v1:identity:user:mallory"}, "v1:work:run:ask-1", false)
	if refusal == nil || refusal.Code() != AppGateDeployableWork {
		t.Fatalf("refusal = %v, want %q ahead of the pin, the destination and the switch", refusal, AppGateDeployableWork)
	}

	// Nobody to act for stays the first answer, whatever the turn.
	for _, toolFree := range []bool{false, true} {
		_, refusal = admitAppSession(ctx, f.store, testLogger(), sweepActor, memqlengine.AppDoorPin{}, "", toolFree)
		if refusal == nil || refusal.Code() != AppGateNoOwner {
			t.Fatalf("tool-free=%v: refusal = %v, want %q for a call that acts for nobody", toolFree, refusal, AppGateNoOwner)
		}
	}
}

// A TOOL-FREE TURN IN A DEPLOYABLE STILL MEETS THE REST OF THE GATE. Being
// admitted past where it acts waives nothing else: a pin somebody else made,
// a goal that must stay in the Workbench, and the owner's kill switch, engaged
// or unreadable, each refuse it under their own code.
func TestAToolFreeTurnInADeployableStillMeetsTheRestOfTheGate(t *testing.T) {
	for _, destination := range deployableDestinations {
		ctx := standingIn("user-1", destination)
		ownPin := memqlengine.AppDoorPin{Pinned: true, By: "user-1"}
		for _, tc := range []struct {
			name  string
			setup func(*gateStore)
			pin   memqlengine.AppDoorPin
			runID string
			want  string
		}{
			{name: "a pin somebody else made", pin: memqlengine.AppDoorPin{Pinned: true, By: "v1:identity:user:mallory"}, want: AppGateNotNamedByOwner},
			{name: "a Workbench goal", runID: "v1:work:run:ask-1", pin: ownPin, want: AppGateDestination,
				setup: func(s *gateStore) {
					s.destinationErr = &memqlengine.ExecutionDestinationRequired{From: "workbench", To: "computer"}
				}},
			{name: "the kill switch engaged", pin: ownPin, want: AppGateKillSwitchEngaged,
				setup: func(s *gateStore) { s.prefs = Preferences{KillSwitchEngaged: true} }},
			{name: "the kill switch unreadable", pin: ownPin, want: AppGateKillSwitchUnreadable,
				setup: func(s *gateStore) { s.prefsErr = errors.New("user lookup: statement timeout") }},
		} {
			t.Run(destination+"/"+tc.name, func(t *testing.T) {
				f := newAppGateFixture(t, "user-1")
				if tc.setup != nil {
					tc.setup(f.store)
				}
				_, refusal := admitAppSession(ctx, f.store, testLogger(), "user-1", tc.pin, tc.runID, true)
				if refusal == nil || refusal.Code() != tc.want {
					t.Fatalf("refusal = %v, want %q", refusal, tc.want)
				}
			})
		}
	}
}

// THE CONDITION IS THE GATE'S ANSWER, and it is about where the call acts: an
// admitted tool-free turn needs a machine that declares it in a deployable,
// with no run named and no destination refused, and needs none in MemQL OS.
func TestAnAdmittedToolFreeTurnNeedsADeclaredMachineOnlyInADeployable(t *testing.T) {
	for _, tc := range []struct {
		destination string
		want        bool
	}{
		{"", false},
		{"site:canvas:production", true},
		{"site:canvas:sandbox", true},
	} {
		f := newAppGateFixture(t, "user-1")
		needsToolFreeMachine, refusal := admitAppSession(standingIn("user-1", tc.destination), f.store, testLogger(),
			"user-1", memqlengine.AppDoorPin{}, "", true)
		if refusal != nil {
			t.Fatalf("destination %q: a tool-free turn was refused: %v", tc.destination, refusal)
		}
		if needsToolFreeMachine != tc.want {
			t.Errorf("destination %q: needs a machine that declares tool-free turns = %v, want %v", tc.destination, needsToolFreeMachine, tc.want)
		}
	}
}

// THE CODE IS ONE OF THE GATE'S, which is what stops a forwarded call at the
// holder's answer instead of trying the owner's next machine, and it has words
// on the decision row.
func TestTheDeployableWorkRefusalIsAGateCodeWithWords(t *testing.T) {
	if !isAppGateCode(AppGateDeployableWork) {
		t.Fatalf("%q is not one of the app gate's codes, so a forwarded call would try the next machine", AppGateDeployableWork)
	}
	refusal := &appGateRefusal{code: AppGateDeployableWork, message: memqlengine.AppDeployableWorkReason}
	line := router.FailureReason(fmt.Errorf("%w: %w", memqlengine.ErrAppUnavailable, refusal))
	if want := "failed when called: " + AppGateDeployableWork + ": " + memqlengine.AppDeployableWorkReason; line != want {
		t.Errorf("the decision row's line is %q, want %q", line, want)
	}
}

// -----------------------------------------------------------------------------
// THE HOP. A call made on a node that holds no stream (a planner; a product's
// own server is the same case) is forwarded to the agent holding the machine,
// and carries the caller's authority and with it where the caller acts. The
// holder decides, on its own live registration.
// -----------------------------------------------------------------------------

// toolFreeLaptop is a Cockpit saying whether it runs Claude Code without
// tools.
func toolFreeLaptop(on bool) []workerservice.AppDescriptor {
	return []workerservice.AppDescriptor{{
		Id: workerservice.AppIdClaudeCode, Harness: workerservice.HarnessClaudeHeadless,
		StructuredResult: true, FollowUps: true, InferenceOnly: on,
	}}
}

// laptopRowDeclares sets what the persisted row, the only thing the sender
// reads, says; laptopDeclares what the stream the holder holds says.
func (h *appHop) laptopRowDeclares(on bool) {
	row := laptopRow()
	row.AppDescriptors = toolFreeLaptop(on)
	h.senderStore.machines = []Candidate{row}
}

func (h *appHop) laptopDeclares(on bool) {
	h.registry.WorkerById(hopMachine).SetAppDescriptors(toolFreeLaptop(on))
}

// callerCtx is the context a call runs under on the node that forwards it: the
// person's own actor standing in destination, bound as the persisted owner the
// hop re-asserts, inside a run whose step is named by key.
//
// It is on the background lane, as failedCallCtx is and for its reason. A call
// resolved through the router passes the process-wide rate ceiling on the node
// that makes it, and the interactive lane's 20 calls in 10 seconds are shared by
// every test in this package, which spends 17 of them without these. The lane
// chooses the bucket a call is counted in and nothing else: no gate reads it.
func callerCtx(t *testing.T, destination string) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, err := auth.ContextWithPersistedOwner(standingIn(hopOwner, destination), hopOwner, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ac, _ := auth.AccessFromContext(ctx); ac == nil || ac.WorkScope != destination {
		t.Fatalf("the caller's context stands in %+v, so the hop below would prove nothing", ac)
	}
	ctx = common.ContextWithRun(ctx, common.RunContext{RunId: "v1:work:run:goal-1", StepKey: "triage", OwnerUserId: hopOwner})
	return context.WithTimeout(memqlengine.ContextWithBackgroundLane(ctx), 10*time.Second)
}

func hopTurn(content string) memqlengine.AppCallRequest {
	return memqlengine.AppCallRequest{
		ActingUserId: hopOwner, AppId: workerservice.AppIdClaudeCode,
		Messages: []common.ChatMessage{{Role: "user", Content: content}},
	}
}

// ownTurn is the prompt one routed call in this file sends.
//
// EVERY ROUTED CALL IN THIS FILE SENDS ITS OWN. A routed call goes through the
// app client, which asks the engine's LLM guard before anything is sent; a
// call a test makes on h.remote does not. The guard is one per process. Its
// repeat breaker counts identical calls by caller, app, conversation, schema
// and images (memqlengine.AppCallFingerprint) and blocks the ninth within a
// minute, and the route's next source then answers in the app's place. Seven
// routed calls here once shared one prompt with the hop's acceptance test
// (TestAPlannerStructuredCallPreferringClaudeCodeIsServedThroughTheForward),
// eight identical calls in one pass, and these tests failed when run twice in
// one process.
//
// THE PACKAGE IS STILL RUN ONCE PER PROCESS, as CI runs it (-count=1). The
// same guard holds a rate ceiling, twenty guarded calls in ten seconds on the
// interactive lane, which no prompt avoids, and other files in this package
// repeat their own prompts: run twice in one process, the whole package fails
// by that ceiling.
func ownTurn(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("classify: rename a file (%s, turn %d)", t.Name(), turnsSent.Add(1))
}

var turnsSent atomic.Int64

// THE ACCEPTANCE: a structured, tool-free call made from a deployable, whose
// route prefers the app, is answered by the app on the laptop through the
// agent holding the laptop's stream. It crosses through every place that asks
// the rule: the router's walk, the app client, the forward, and the holder's
// gate with its live machine.
func TestADeployablesToolFreeCallIsAnsweredThroughTheHop(t *testing.T) {
	const destination = "site:canvas:production"
	h := newAppHop(t)
	h.laptopRowDeclares(true)
	h.laptopDeclares(true)
	opened := whereSessionsOpen(h.registry.WorkerById(hopMachine), h.harness.open)
	rtr, _, backup := h.plannerRouter(t)
	ctx, cancel := callerCtx(t, destination)
	defer cancel()

	text, resolved, err := triage(t, ctx, rtr, ownTurn(t))
	if err != nil {
		t.Fatalf("the deployable's call failed: %v", err)
	}
	if resolved.Resolution.ProviderName != memqlengine.AppReferencePrefix+workerservice.AppIdClaudeCode {
		t.Fatalf("the route resolved %q, want the app it prefers", resolved.Resolution.ProviderName)
	}
	if text != `{"complexity":"trivial"}` {
		t.Fatalf("answer = %q, want the app's structured result", text)
	}
	if backup.count() != 0 {
		t.Fatalf("the backup source was called %d time(s); the app served the call", backup.count())
	}
	sessions, actors := h.harness.sessions()
	if len(sessions) != 1 || !sessions[0].InferenceOnly {
		t.Fatalf("the holder must open exactly one session, inference-only: %+v", sessions)
	}
	if actors[0] != hopOwner {
		t.Fatalf("the session ran as %q; the caller's authority did not reach the holder", actors[0])
	}
	if got := opened(); len(got) != 1 || got[0] != destination {
		t.Fatalf("the session opened on the holder with the caller standing in %q, want %q: the destination did not cross the hop", got, destination)
	}
}

// The same call when the laptop's Cockpit does not say it runs the app without
// tools: the holder passes the machine over before anything opens, and the
// route's next source answers. The row the sender read says otherwise, and
// does not decide.
func TestADeployablesToolFreeCallMovesOnFromALaptopThatMayRunTools(t *testing.T) {
	h := newAppHop(t)
	h.laptopRowDeclares(true) // stale: an older Cockpit reconnected since
	rtr, _, backup := h.plannerRouter(t)
	ctx, cancel := callerCtx(t, "site:canvas:production")
	defer cancel()

	text, _, err := triage(t, ctx, rtr, ownTurn(t))
	if err != nil {
		t.Fatalf("the deployable's call failed instead of moving on: %v", err)
	}
	if text != `{"complexity":"from-the-backup"}` || backup.count() != 1 {
		t.Fatalf("answer = %q after %d backup call(s), want the route's next source to answer once", text, backup.count())
	}
	if sessions, _ := h.harness.sessions(); len(sessions) != 0 {
		t.Fatalf("a session opened on a laptop that may run its tools: %+v", sessions)
	}
	if _, envelopes, _ := h.link.sent(); len(envelopes) != 1 {
		t.Fatalf("%d envelope(s) crossed the hop, want 1: the holder is the one that knows its machine, so it is asked", len(envelopes))
	}
}

// THE CALL A PRODUCT MAKES: the person's own pin to the app, with paid sources
// excluded, so nothing stands behind it. The pin crosses with the call, and
// the holder's gate takes it as the person's own. On a laptop that may run its
// tools the call fails by name, and no other source is tried in its place.
func TestADeployablesOwnPinnedToolFreeCallIsAnsweredThroughTheHop(t *testing.T) {
	h := newAppHop(t)
	h.laptopRowDeclares(true)
	rtr, _, backup := h.plannerRouter(t)
	ctx, cancel := callerCtx(t, "site:canvas:production")
	defer cancel()

	pinned := triageRequest()
	pinned.ExplicitProvider = memqlengine.AppReferencePrefix + workerservice.AppIdClaudeCode
	pinned.PinnedBy = hopOwner
	pinned.NoPaidProviders = true
	ask := func() (string, error) {
		t.Helper()
		resolved, err := rtr.ResolveFor(ctx, pinned)
		if err != nil {
			t.Fatalf("the person's own pin to the app did not resolve from a deployable: %v", err)
		}
		client, ok := resolved.Client.(common.ChatStructuredProvider)
		if !ok {
			t.Fatalf("the pinned client %T does not serve structured output", resolved.Client)
		}
		return client.CallChatStructured(ctx, []common.ChatMessage{{Role: "user", Content: ownTurn(t)}}, triageSchema)
	}

	if _, err := ask(); err == nil || !strings.Contains(err.Error(), "without tools") {
		t.Fatalf("a laptop that may run its tools must fail the pinned call by name: %v", err)
	}
	if sessions, _ := h.harness.sessions(); len(sessions) != 0 {
		t.Fatalf("a session opened on a laptop that may run its tools: %+v", sessions)
	}

	h.laptopDeclares(true)
	text, err := ask()
	if err != nil {
		t.Fatalf("the pinned call failed on a laptop that declares tool-free turns: %v", err)
	}
	if text != `{"complexity":"trivial"}` {
		t.Fatalf("answer = %q, want the app's structured result", text)
	}
	if sessions, _ := h.harness.sessions(); len(sessions) != 1 || !sessions[0].InferenceOnly {
		t.Fatalf("the holder must open exactly one session, inference-only: %+v", sessions)
	}
	if backup.count() != 0 {
		t.Fatalf("another source was called %d time(s) behind a pin", backup.count())
	}
	_, requests, _ := h.link.sent()
	if len(requests) != 2 {
		t.Fatalf("%d envelope(s) crossed the hop, want one per call", len(requests))
	}
	for _, req := range requests {
		if !req.GetPin().GetPinned() || req.GetPin().GetBy() != hopOwner {
			t.Fatalf("the pin did not cross with the call: %+v", req.GetPin())
		}
	}
}

// THE HOLDER'S GATE, asked directly by a sender that skipped the engine's app
// client (which refuses such a turn itself and sends nothing): a turn with a
// picture or a file from a deployable is refused under the gate's code, nothing
// opens on the laptop, and the sender gets that refusal back from the one
// holder it asked rather than a list of machines it tried.
func TestTheHoldersAppGateRefusesAForwardedDeployableTurnThatActs(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, acting := range actingTurns {
			t.Run(destination+"/"+acting.name, func(t *testing.T) {
				h := newAppHop(t)
				h.laptopRowDeclares(true)
				h.laptopDeclares(true)
				ctx, cancel := callerCtx(t, destination)
				defer cancel()

				req := acting.turn()
				req.ActingUserId = hopOwner
				_, err := h.remote.Call(ctx, req)
				if code := refusalCode(err); code != AppGateDeployableWork {
					t.Fatalf("err = %v (code %q), want the holder's %s refusal", err, code, AppGateDeployableWork)
				}
				if !errors.Is(err, memqlengine.ErrAppUnavailable) {
					t.Fatalf("a gate refusal must read as a shut door so the chain moves on: %v", err)
				}
				if sessions, _ := h.harness.sessions(); len(sessions) != 0 {
					t.Fatal("a session opened on the laptop for a deployable's turn that acts")
				}
				if _, envelopes, _ := h.link.sent(); len(envelopes) != 1 {
					t.Fatalf("%d envelope(s) crossed the hop, want 1: the refusal must come from the holder, and stop there", len(envelopes))
				}
			})
		}
	}
}

// A forwarded tool-free turn from a deployable is the holder's to place: it
// opens inference-only on a laptop whose live Cockpit declares it, and is
// refused before start, by name and under no gate code, on one that does not.
// No run's destination is refused here, so the declaration is asked for because
// of where the call acts and for no other reason.
func TestTheHolderPlacesAForwardedDeployableToolFreeTurn(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			h := newAppHop(t)
			h.laptopRowDeclares(true)
			ctx, cancel := callerCtx(t, destination)
			defer cancel()

			_, err := h.remote.Call(ctx, hopTurn("a deployable's triage"))
			if err == nil || !errors.Is(err, memqlengine.ErrAppUnavailable) || !strings.Contains(err.Error(), "without tools") {
				t.Fatalf("the holder's own machine does not say it runs the turn without tools, and that decides: %v", err)
			}
			if code := refusalCode(err); code != "" {
				t.Fatalf("the machine's answer came back as the gate's (%q)", code)
			}
			if sessions, _ := h.harness.sessions(); len(sessions) != 0 {
				t.Fatal("a session opened on a laptop that may run its tools")
			}

			h.laptopDeclares(true)
			if _, err := h.remote.Call(ctx, hopTurn("a deployable's triage")); err != nil {
				t.Fatalf("a laptop that declares tool-free turns takes it: %v", err)
			}
			if sessions, _ := h.harness.sessions(); len(sessions) != 1 || !sessions[0].InferenceOnly {
				t.Fatalf("the turn must open once, inference-only, on the holder: %+v", sessions)
			}
		})
	}
}

// The same hop for the same person in MemQL OS opens the session on a laptop
// that declares nothing, so everything above is about where the call acts.
func TestAForwardedMemQLOSCallStillOpensTheSession(t *testing.T) {
	h := newAppHop(t)
	ctx, cancel := callerCtx(t, "")
	defer cancel()

	if _, err := h.remote.Call(ctx, hopTurn("triage")); err != nil {
		t.Fatalf("a MemQL OS call was not served through the hop: %v", err)
	}
	if sessions, _ := h.harness.sessions(); len(sessions) != 1 {
		t.Fatalf("%d session(s) opened on the laptop, want 1", len(sessions))
	}
}

// -----------------------------------------------------------------------------
// WHICH MACHINE. The gate refuses a machine that does not declare tool-free
// turns by name, and for a call selection already gave a machine, nothing
// after that tries the person's other machines: the route's next source is
// tried. So the machine is chosen at selection, from what each machine's row
// says about running the app without tools.
// -----------------------------------------------------------------------------

// What selection is told about each machine is read off the machine's row.
// Whether its Cockpit runs the app without tools is on that row, and a row
// with no descriptor says nothing, which is not a yes.
func TestTheDoorsSayWhichMachinesRunTheAppWithoutTools(t *testing.T) {
	signedIn := func(c *Candidate) {
		c.OwnerUserId = hopOwner
		c.Apps = []workerservice.AppInfo{{Id: workerservice.AppIdClaudeCode, Version: "2.1.283", Allowed: true, SignedIn: true}}
	}
	machines := []Candidate{
		machine("declares", signedIn, func(c *Candidate) { c.AppDescriptors = toolFreeLaptop(true) }),
		machine("runs-tools", signedIn, func(c *Candidate) { c.AppDescriptors = toolFreeLaptop(false) }),
		machine("says-nothing", signedIn),
	}
	want := map[string]bool{"declares": true, "runs-tools": false, "says-nothing": false}
	offered := 0
	for _, door := range projectAppDoors(machines, fleetNow(), func(Candidate) (bool, bool) { return true, false }) {
		if door.AppId != workerservice.AppIdClaudeCode {
			continue
		}
		for _, m := range door.Machines {
			offered++
			if declares, known := want[m.RegistrationId]; !known || m.InferenceOnly != declares {
				t.Errorf("machine %q is offered to selection as running the app without tools = %v, want %v", m.RegistrationId, m.InferenceOnly, declares)
			}
		}
	}
	if offered != len(want) {
		t.Fatalf("%d of %d machines were offered to selection, so the rest were not checked", offered, len(want))
	}
}

// A store that is not the engine's orders machines itself (an embedded store,
// and every fixture in this package). It makes the engine's choice
// (MemQLEngine.SelectAppForCall): a deployable's tool-free turn goes to a
// machine that declares it when the person has one. The same turn in MemQL OS,
// and a deployable's turn when no machine declares it, keep the order the
// machines come in.
func TestSelectionOutsideTheEngineGivesADeployablesToolFreeTurnAMachineThatDeclaresIt(t *testing.T) {
	doors := func(secondDeclares bool) []memqlengine.AppDoor {
		return []memqlengine.AppDoor{{AppId: workerservice.AppIdClaudeCode, Machines: []memqlengine.AppMachine{
			{RegistrationId: "first", Online: true, LocalStream: true, StructuredResult: true},
			{RegistrationId: "second", Online: true, LocalStream: true, StructuredResult: true, InferenceOnly: secondDeclares},
		}}}
	}
	pick := func(destination string, secondDeclares bool) string {
		t.Helper()
		selected, err := selectAppWithStore(standingIn(hopOwner, destination), struct{}{}, hopTurn("classify"), true, nil, doors(secondDeclares), nil)
		if err != nil {
			t.Fatalf("selection in %q failed: %v", destination, err)
		}
		return selected.RegistrationId
	}
	for _, destination := range deployableDestinations {
		if got := pick(destination, true); got != "second" {
			t.Errorf("in %s the turn was given %q, want the machine that declares it runs the app without tools", destination, got)
		}
		if got := pick(destination, false); got != "first" {
			t.Errorf("in %s with no machine declaring, the turn was given %q, want the first machine: the gate in front of it is what says why it cannot run", destination, got)
		}
	}
	if got := pick("", true); got != "first" {
		t.Errorf("in MemQL OS the turn was given %q, want the first machine: a call that may use the app's tools is not ordered by what a machine says about running without them", got)
	}
}

// TWO MACHINES, through the hop, both held by the same agent. The person's
// desktop comes first and its Cockpit does not say it runs the app without
// tools; the laptop's does. A call in MemQL OS opens on the desktop, which is
// the order the machines come in. The deployable's call is answered by the app
// on the laptop.
//
// The sender here chooses in the order an embedded store keeps
// (selectAppWithStore). A cluster's nodes choose through the engine's store,
// which is handed the same doors: TestTheSelectionStoreIsHandedWhatEachForwardedMachineDeclares.
func TestADeployablesToolFreeCallIsGivenTheMachineThatDeclaresItThroughTheHop(t *testing.T) {
	h := newAppHop(t)
	desktop := laptopRow()
	desktop.RegistrationId, desktop.Name = "desktop", "desktop"
	desktop.AppDescriptors = toolFreeLaptop(false)
	laptop := laptopRow()
	laptop.AppDescriptors = toolFreeLaptop(true)
	h.senderStore.machines = []Candidate{desktop, laptop}
	// The holder holds both streams, so each machine is served or passed over
	// for what its own Cockpit says, and never for being unknown to the holder.
	h.holderStore.machines = []Candidate{desktop, laptop}
	onDesktop := &workerservice.Worker{
		RegistrationId: "desktop", OwnerUserId: hopOwner, Name: "desktop",
		Capabilities: []string{workerservice.CapabilityHeadless},
	}
	onDesktop.SetApps([]workerservice.AppInfo{{Id: workerservice.AppIdClaudeCode, Version: "2.1.283", Allowed: true, SignedIn: true}})
	onDesktop.SetAppDescriptors(toolFreeLaptop(false))
	h.registry.Add(onDesktop)
	h.laptopDeclares(true)
	var mu sync.Mutex
	var opened []string
	for _, w := range []*workerservice.Worker{onDesktop, h.registry.WorkerById(hopMachine)} {
		name := w.Name
		w.SetAppSessionFunc(func(ctx context.Context, req workerservice.AppSessionRequest) (*workerservice.AppSessionHandle, error) {
			mu.Lock()
			opened = append(opened, name)
			mu.Unlock()
			return h.harness.open(ctx, req)
		})
	}
	where := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), opened...)
	}
	rtr, _, backup := h.plannerRouter(t)

	inOS, cancelOS := callerCtx(t, "")
	defer cancelOS()
	// THE MACHINE IS CHOSEN, AND NOT REACHED BY A WALK. A call that named no
	// machine would be walked across both, and the deployable's would still
	// end on the laptop once the holder had passed the desktop over. One
	// envelope a call, naming its machine, is what tells the two apart.
	crossed := func() []string {
		_, envelopes, _ := h.link.sent()
		var machines []string
		for _, envelope := range envelopes {
			machines = append(machines, envelope.GetRegistrationId())
		}
		return machines
	}
	if _, _, err := triage(t, inOS, rtr, ownTurn(t)); err != nil {
		t.Fatalf("the call in MemQL OS failed: %v", err)
	}
	if got := where(); len(got) != 1 || got[0] != "desktop" {
		t.Fatalf("the call in MemQL OS opened on %v, want the desktop: unless it comes first, the deployable's call below shows nothing", got)
	}
	if got := crossed(); len(got) != 1 || got[0] != "desktop" {
		t.Fatalf("the call in MemQL OS crossed the hop for %v, want one envelope, naming the desktop", got)
	}

	ctx, cancel := callerCtx(t, "site:canvas:production")
	defer cancel()
	text, _, err := triage(t, ctx, rtr, ownTurn(t))
	if err != nil {
		t.Fatalf("the deployable's call failed: %v", err)
	}
	if text != `{"complexity":"trivial"}` || backup.count() != 0 {
		t.Fatalf("answer = %q after %d call(s) to the route's next source, want the app on the laptop, which declares tool-free turns", text, backup.count())
	}
	if got := where(); len(got) != 2 || got[1] != "laptop" {
		t.Fatalf("sessions opened on %v, want the deployable's on the laptop", got)
	}
	if got := crossed(); len(got) != 2 || got[1] != hopMachine {
		t.Fatalf("envelopes crossed the hop for %v, want one more, naming the laptop: selection gives the deployable's call its machine, and the desktop is never asked", got)
	}
	if sessions, _ := h.harness.sessions(); len(sessions) != 2 || !sessions[1].InferenceOnly {
		t.Fatalf("the deployable's session must open inference-only: %+v", sessions)
	}
}

// selectingStore is a fleet store that also chooses, as the engine's store
// does (EngineStore.SelectAppForCall), and keeps what it was asked.
type selectingStore struct {
	*fakeFleet
	asked     int
	localOnly bool
	doors     []memqlengine.AppDoor
}

func (s *selectingStore) SelectAppForCall(_ context.Context, req memqlengine.AppCallRequest, localOnly bool, _ []string, doors []memqlengine.AppDoor) (memqlengine.AppSelection, error) {
	s.asked++
	s.localOnly, s.doors = localOnly, doors
	return memqlengine.AppSelection{AppId: req.AppId, RegistrationId: hopMachine}, nil
}

// WHAT A STORE THAT CHOOSES IS HANDED, ON A NODE THAT FORWARDS. Every node of a
// cluster chooses through the engine's store, which chooses among the doors it
// is handed. On a node that holds no stream those doors are read off the
// persisted rows, and a machine whose row names another node as its holder is
// one to forward to. What each row says about running the app without tools
// has to arrive with them: the engine's preference
// (TestAppSelectionDBGivesADeployablesToolFreeTurnAMachineThatDeclaresIt,
// which includes machines another replica holds) reads nothing else.
//
// The store here is a stand-in that records what it was asked and chooses
// nothing by it, so this is about the hand-over and not about the engine's
// choice. The destination is not read on the way: a call in MemQL OS is handed
// the same doors.
func TestTheSelectionStoreIsHandedWhatEachForwardedMachineDeclares(t *testing.T) {
	for _, destination := range []string{"site:canvas:production", ""} {
		t.Run("a call acting in "+destinationName(destination), func(t *testing.T) {
			h := newAppHop(t)
			desktop := laptopRow()
			desktop.RegistrationId, desktop.Name = "desktop", "desktop"
			desktop.AppDescriptors = toolFreeLaptop(false)
			laptop := laptopRow()
			laptop.AppDescriptors = toolFreeLaptop(true)
			store := &selectingStore{fakeFleet: &fakeFleet{machines: []Candidate{desktop, laptop}, owner: hopOwner}}
			remote := NewRemoteAppInference(store, nil, h.link.router, hopPlanner, testLogger())
			remote.clock = fleetNow
			ctx, cancel := callerCtx(t, destination)
			defer cancel()

			if _, err := remote.SelectApp(ctx, hopTurn("classify"), false, nil); err != nil {
				t.Fatalf("selection failed: %v", err)
			}
			if store.asked != 1 || store.localOnly {
				t.Fatalf("the store that chooses was asked %d time(s), local only = %v; want once, with machines on other replicas allowed", store.asked, store.localOnly)
			}
			want := map[string]bool{"desktop": false, hopMachine: true}
			handed := 0
			for _, door := range store.doors {
				if door.AppId != workerservice.AppIdClaudeCode {
					continue
				}
				for _, m := range door.Machines {
					handed++
					declares, known := want[m.RegistrationId]
					if !known || m.InferenceOnly != declares {
						t.Errorf("machine %q was handed to the store that chooses as running the app without tools = %v, want %v", m.RegistrationId, m.InferenceOnly, declares)
					}
					if m.LocalStream || !m.Forwardable {
						t.Errorf("machine %q was handed over as local = %v, forwardable = %v; on this node every machine is reached through its holder", m.RegistrationId, m.LocalStream, m.Forwardable)
					}
				}
			}
			if handed != len(want) {
				t.Fatalf("%d of %d machines were handed to the store that chooses, so the rest were not checked", handed, len(want))
			}
		})
	}
}

func destinationName(destination string) string {
	if destination == "" {
		return "MemQL OS"
	}
	return destination
}

// THE SENDER AND THE HOLDER MUST AGREE ON WHERE THE CALL ACTS. The node that
// forwards a call applies the rule to the actor on its context; the replica
// holding the machine builds its actor from the authority that crosses. A
// context whose actor stands in one destination and whose bound authority
// names another is refused before anything is sent: forwarded, the holder
// would admit the turn under the other destination's rule and file the
// session's recording there.
func TestAnAppCallIsNotForwardedWhenItsAuthorityNamesAnotherDestination(t *testing.T) {
	const deployable = "site:canvas:production"
	for _, c := range []struct{ name, bound, standing string }{
		{"the actor in a deployable, the authority in MemQL OS", "", deployable},
		{"the actor in MemQL OS, the authority in a deployable", deployable, ""},
		{"the actor in the sandbox, the authority in what the deployable serves", deployable, "site:canvas:sandbox"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newAppHop(t)
			h.laptopRowDeclares(true)
			h.laptopDeclares(true)
			rtr, _, backup := h.plannerRouter(t)
			bound, cancel := callerCtx(t, c.bound)
			defer cancel()
			actor, _ := auth.AccessFromContext(bound)
			moved := *actor
			moved.WorkScope = c.standing
			ctx := auth.ContextWithAccessAsGiven(bound, &moved)

			text, _, err := triage(t, ctx, rtr, ownTurn(t))
			if err != nil {
				t.Fatalf("the call failed instead of moving to the route's next source: %v", err)
			}
			if text != `{"complexity":"from-the-backup"}` || backup.count() != 1 {
				t.Fatalf("answer = %q after %d call(s) to the route's next source, want that source to answer once", text, backup.count())
			}
			// WHY the laptop was passed over, as the call's record keeps it:
			// this node's own refusal under its own code, and nobody's answer.
			// A context that had lost its authority altogether would be stopped
			// one check earlier and read the same above.
			_, err = h.remote.Call(ctx, hopTurn(ownTurn(t)))
			var unavailable *memqlengine.AppUnavailable
			if !errors.As(err, &unavailable) {
				t.Fatalf("the call was not refused as unavailable: %v", err)
			}
			why := unavailable.Considered[hopMachine]
			if !strings.HasPrefix(why, "work_destination_mismatch: ") {
				t.Fatalf("the laptop was passed over for %q, want this node's refusal of a call whose authority does not name where it acts", why)
			}
			if strings.Contains(why, "answered by") {
				t.Fatalf("the record says the holder answered (%q), and nothing was sent to it", why)
			}
			if _, envelopes, _ := h.link.sent(); len(envelopes) != 0 {
				t.Fatalf("%d envelope(s) crossed the hop for a call whose authority names another destination than its actor", len(envelopes))
			}
			if sessions, _ := h.harness.sessions(); len(sessions) != 0 {
				t.Fatalf("a session opened on the holder: %+v", sessions)
			}
		})
	}
}
