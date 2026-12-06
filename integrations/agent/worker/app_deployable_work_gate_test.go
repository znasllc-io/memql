//go:build agent

package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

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

// appSessionDoors are the three ways into an app session, each driven with the
// context it is handed.
var appSessionDoors = []struct {
	name string
	run  func(t *testing.T, ctx context.Context, f *appGateFixture, writes *journalWrites) error
}{
	{"the chat door", func(_ *testing.T, ctx context.Context, f *appGateFixture, _ *journalWrites) error {
		_, err := f.inference(nil).Call(ctx, chatTurn())
		return err
	}},
	{"the session door", func(t *testing.T, ctx context.Context, f *appGateFixture, writes *journalWrites) error {
		_, err := f.delegate(t, writes).RunStep(ctx, sessionHandover(memqlengine.AppDoorPin{}))
		return err
	}},
	{"a routed task", func(t *testing.T, ctx context.Context, f *appGateFixture, _ *journalWrites) error {
		_, err := f.executor(t, nil).Run(ctx, handedOverStep(), nil)
		return err
	}},
}

// AN APP SESSION FOR A DEPLOYABLE'S WORK NEVER REACHES A MACHINE, on any of
// the three ways in. The engine's router already passes the app door for such a
// call (component/memql AppDeployableWorkReason); this is the agent refusing on
// its own, under its own code, so a caller that reaches it some other way meets
// the same answer.
//
// The fixture's machine is the person's own, online on this replica, with the
// app allowed and signed in, and the control below opens a session on it for
// the same person in MemQL OS: only where the call acts can be what stops it.
func TestAnAppSessionForADeployablesWorkNeverReachesAMachine(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, door := range appSessionDoors {
			t.Run(destination+"/"+door.name, func(t *testing.T) {
				f := newAppGateFixture(t, "user-1")
				writes := &journalWrites{}
				err := door.run(t, standingIn("user-1", destination), f, writes)
				if code := refusalCode(err); code != AppGateDeployableWork {
					t.Fatalf("refusal %q (err: %v), want %q", code, err, AppGateDeployableWork)
				}
				if !strings.Contains(err.Error(), memqlengine.AppDeployableWorkReason) {
					t.Fatalf("err = %v, want it to name %q", err, memqlengine.AppDeployableWorkReason)
				}
				if got := f.capture.started(); len(got) != 0 {
					t.Fatalf("a session was started on the machine for a deployable's work: %+v", got)
				}
				if writes.count() != 0 {
					t.Fatalf("a child run was opened for a deployable's work (%d journal write(s))", writes.count())
				}
			})
		}
	}
}

// The chat door's refusal reads as a shut door, so a chat chain moves on to the
// route's next source rather than failing the call.
func TestTheChatDoorsDeployableWorkRefusalReadsAsAShutDoor(t *testing.T) {
	f := newAppGateFixture(t, "user-1")
	_, err := f.inference(nil).Call(standingIn("user-1", "site:canvas:production"), chatTurn())
	if code := refusalCode(err); code != AppGateDeployableWork {
		t.Fatalf("refusal %q (err: %v), want %q", code, err, AppGateDeployableWork)
	}
	if !errors.Is(err, memqlengine.ErrAppUnavailable) {
		t.Fatalf("err = %v, want it to read as a shut door", err)
	}
}

// THE SAME PERSON IN MEMQL OS IS UNCHANGED: the same fixture, the same helper,
// and every way in reaches the machine.
func TestTheSamePersonInMemQLOSStillReachesTheMachine(t *testing.T) {
	for _, door := range appSessionDoors {
		t.Run(door.name, func(t *testing.T) {
			f := newAppGateFixture(t, "user-1")
			err := door.run(t, standingIn("user-1", ""), f, &journalWrites{})
			if code := refusalCode(err); code != "" {
				t.Fatalf("the gate refused a MemQL OS call with %q: %v", code, err)
			}
			if got := f.capture.started(); len(got) != 1 {
				t.Fatalf("%d session(s) reached the machine (err: %v), want 1", len(got), err)
			}
		})
	}
}

// THE REFUSAL IS THE GATE'S, IN THE GATE'S OWN ORDER: nobody to act for is
// asked first and keeps its own code, and where the call acts is asked before
// the pin, the run's execution destination and the kill switch, none of which
// could change the answer and two of which read rows.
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

	// Nobody to act for stays the first answer.
	_, refusal = admitAppSession(ctx, f.store, testLogger(), sweepActor, memqlengine.AppDoorPin{}, "", false)
	if refusal == nil || refusal.Code() != AppGateNoOwner {
		t.Fatalf("refusal = %v, want %q for a call that acts for nobody", refusal, AppGateNoOwner)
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

// THE HOP. A call forwarded to the agent holding the machine carries the
// caller's authority, and with it where the caller acts: the holder's gate
// refuses a deployable's work under the same code, nothing opens on the
// laptop, and the sender gets the gate's own refusal back rather than a list
// of machines it tried.
//
// The sender here is the planner's RemoteAppInference asked DIRECTLY. Behind
// the provider registry the app client refuses first and sends nothing
// (component/memql); this is what a caller that skipped it meets.
func TestTheHoldersAppGateRefusesAForwardedDeployableCall(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			h := newAppHop(t)
			ctx, err := auth.ContextWithPersistedOwner(standingIn(hopOwner, destination), hopOwner, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ac, _ := auth.AccessFromContext(ctx); ac == nil || ac.WorkScope != destination {
				t.Fatalf("the planner's context stands in %+v, so the hop below would prove nothing", ac)
			}
			ctx = common.ContextWithRun(ctx, common.RunContext{RunId: "v1:work:run:goal-1", StepKey: "triage", OwnerUserId: hopOwner})

			_, err = h.remote.Call(ctx, memqlengine.AppCallRequest{
				ActingUserId: hopOwner, AppId: workerservice.AppIdClaudeCode,
				Messages: []common.ChatMessage{{Role: "user", Content: "a deployable's triage"}},
			})
			if code := refusalCode(err); code != AppGateDeployableWork {
				t.Fatalf("err = %v (code %q), want the holder's %s refusal", err, code, AppGateDeployableWork)
			}
			if !errors.Is(err, memqlengine.ErrAppUnavailable) {
				t.Fatalf("a gate refusal must read as a shut door so the chain moves on: %v", err)
			}
			if sessions, _ := h.harness.sessions(); len(sessions) != 0 {
				t.Fatal("a session opened on the laptop for a deployable's work")
			}
			if _, envelopes, _ := h.link.sent(); len(envelopes) != 1 {
				t.Fatalf("%d envelope(s) crossed the hop, want 1: the refusal must come from the holder, and stop there", len(envelopes))
			}
		})
	}
}

// The same hop for the same person in MemQL OS opens the session, so the
// refusal above is about where the call acts and nothing else.
func TestAForwardedMemQLOSCallStillOpensTheSession(t *testing.T) {
	h := newAppHop(t)
	ctx, err := auth.ContextWithPersistedOwner(standingIn(hopOwner, ""), hopOwner, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx = common.ContextWithRun(ctx, common.RunContext{RunId: "v1:work:run:goal-1", StepKey: "triage", OwnerUserId: hopOwner})

	if _, err := h.remote.Call(ctx, memqlengine.AppCallRequest{
		ActingUserId: hopOwner, AppId: workerservice.AppIdClaudeCode,
		Messages: []common.ChatMessage{{Role: "user", Content: "triage"}},
	}); err != nil {
		t.Fatalf("a MemQL OS call was not served through the hop: %v", err)
	}
	if sessions, _ := h.harness.sessions(); len(sessions) != 1 {
		t.Fatalf("%d session(s) opened on the laptop, want 1", len(sessions))
	}
}
