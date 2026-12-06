package memql

// A DEPLOYABLE'S WORK OPENS NO APP SESSION.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// An app session runs on the person's own machine with a back-channel
// credential whose subject is that person and which names no destination, so
// everything the app reads and writes through it is the person's MemQL OS
// work. Opened for a deployable's goal, the session would feed MemQL OS work
// into the deployable's run and could record nothing into that run: the tools
// it calls back with are refused as coming from another destination (review
// finding I3).
//
// So every app door is shut to a call acting in a deployable, with a reason the
// chain walk records, and the walk moves on to the route's next source. The
// rule is asked wherever the ownerless rule is (app_provider_owner_test.go),
// for the same reason: it needs no machine read and is true on every node.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/common"
)

// inDeployable is a person's own actor acting in a Work destination ("" is
// MemQL OS).
func inDeployable(person, destination string) context.Context {
	ctx := auth.ContextWithUserActor(context.Background(), person)
	standing, _ := auth.AccessFromContext(ctx)
	there := *standing
	there.WorkScope = destination
	return auth.ContextWithAccessAsGiven(ctx, &there)
}

var deployableDestinations = []string{"site:canvas:production", "site:canvas:sandbox"}

func TestADeployablesCallFindsEveryAppDoorShutAndSaysWhy(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}}}
			r := newProviderRegistry()
			r.SetAppInference(apps)
			ctx := inDeployable("alice", destination)

			for _, ref := range []string{AppReferencePrefix + appIdClaudeCode, AppWildcard, AppReferencePrefix + appIdClaudeCode + ":sonnet"} {
				entry, ok := r.EntryForUser(ctx, "alice", ref)
				if !ok {
					t.Fatalf("%s must still resolve to an entry, so the chain walk can say why it passed it", ref)
				}
				if entry.Available {
					t.Fatalf("%s is available to a call acting in %s", ref, destination)
				}
				if err := entry.Err(); err == nil || !strings.Contains(err.Error(), AppDeployableWorkReason) {
					t.Errorf("%s: reason = %v, want %q", ref, err, AppDeployableWorkReason)
				}
			}
			if apps.doorsCalls != 0 {
				t.Errorf("the machines were asked %d time(s) about a call no app door serves", apps.doorsCalls)
			}

			// The refusal the walk attaches as detail says the same, and names
			// no machine and no app: neither is why.
			refusal := r.AppRefusal(ctx, "alice", appIdClaudeCode)
			if refusal == nil || !strings.Contains(refusal.Error(), AppDeployableWorkReason) {
				t.Errorf("AppRefusal = %v, want it to name %q", refusal, AppDeployableWorkReason)
			}
			if len(refusal.Considered) != 0 {
				t.Errorf("AppRefusal.Considered = %v, want no per-app line: where the work is kept, not an app, is why", refusal.Considered)
			}
			if got, _ := refusal.AsMap()["reason"].(string); got != AppDeployableWorkReason {
				t.Errorf("the park card's reason is %q, want %q", got, AppDeployableWorkReason)
			}
			if apps.doorsCalls != 0 {
				t.Errorf("AppRefusal asked the machines about a call no app door serves")
			}
		})
	}
}

// The same person in MemQL OS is untouched: only where the call acts decides.
func TestAMemQLOSCallStillReachesTheAppDoor(t *testing.T) {
	apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}}}
	r := newProviderRegistry()
	r.SetAppInference(apps)
	entry, _ := r.EntryForUser(inDeployable("alice", ""), "alice", AppReferencePrefix+appIdClaudeCode)
	if !entry.Available {
		t.Fatalf("a person's runnable app door must be open in MemQL OS: %v", entry.Err())
	}
	if refusal := r.AppRefusal(inDeployable("alice", ""), "alice", appIdClaudeCode); refusal.DeployableWork {
		t.Fatal("a MemQL OS call was refused as a deployable's work")
	}
}

// DEFENCE IN DEPTH: a client obtained in MemQL OS and used for a deployable's
// call is refused before any machine is asked, with the same reason.
func TestAnAppClientCalledForADeployablesWorkIsRefusedBeforeAnyMachine(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}, answer: "hi"}}
			r := newProviderRegistry()
			r.SetAppInference(apps)
			entry, _ := r.EntryForUser(inDeployable("alice", ""), "alice", AppReferencePrefix+appIdClaudeCode)
			if !entry.Available {
				t.Fatalf("the fixture's door is shut in MemQL OS, so the refusal below would prove nothing: %v", entry.Err())
			}

			_, err := entry.Client.(common.ChatStructuredProvider).CallChatStructured(inDeployable("alice", destination),
				[]common.ChatMessage{{Role: "user", Content: "classify"}}, common.StructuredSchema{Name: "s"})
			var refusal *AppUnavailable
			if !errors.As(err, &refusal) || !refusal.DeployableWork || !strings.Contains(err.Error(), AppDeployableWorkReason) {
				t.Fatalf("err = %v, want the typed refusal naming %q", err, AppDeployableWorkReason)
			}
			if !errors.Is(err, ErrAppUnavailable) {
				t.Error("the refusal must read as a shut door, so a chain moves on")
			}
			if apps.callCalls != 0 {
				t.Errorf("a machine was asked to run a session for a deployable's work (%d call(s))", apps.callCalls)
			}
		})
	}
}

// The SESSION door hands a whole step to the app, which then drives its own
// tools: it refuses the same call before the delegate is reached.
func TestASessionDoorForADeployablesWorkNeverReachesTheDelegate(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			d := &fakeDelegate{}
			p := sessionRegistry(d).SessionProvider(appIdClaudeCode, "", SessionRequest{
				ActingUserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
			})
			_, err := p.(common.ToolCallingChatAIProvider).CallChatWithTools(inDeployable("alice", destination),
				[]common.ChatMessage{{Role: "user", Content: "go"}}, nil)
			var refusal *AppUnavailable
			if !errors.As(err, &refusal) || !refusal.DeployableWork || !strings.Contains(err.Error(), AppDeployableWorkReason) {
				t.Fatalf("err = %v, want the typed refusal naming %q", err, AppDeployableWorkReason)
			}
			if d.got.AppId != "" {
				t.Fatalf("the delegate was handed a step of a deployable's work: %+v", d.got)
			}
		})
	}
}

// NOBODY TO ACT FOR IS STILL THE FIRST ANSWER. A sweep standing in a deployable
// is refused because it is nobody, at every one of the four places: that is
// the fact that stays true wherever the sweep stands, and a reader told
// "deployable work" would go looking for a destination to change.
func TestNobodyActingInADeployableIsStillToldThereIsNoOwner(t *testing.T) {
	const sweep = "system:automation:workerAppSessionStaleSweep"
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: sweep, Role: auth.RoleReader, Unranked: true, Synthetic: true, WorkScope: "site:canvas:production",
	})
	if !AppDoorShutToDeployableWork(ctx) {
		t.Fatal("the fixture's actor does not stand in a deployable, so the order below would prove nothing")
	}
	apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}, answer: "hi"}}
	r := newProviderRegistry()
	r.SetAppInference(apps)

	entry, ok := r.EntryForUser(ctx, sweep, AppReferencePrefix+appIdClaudeCode)
	if !ok || entry.Available || entry.Err() == nil || entry.Err().Error() != AppNoOwnerReason {
		t.Fatalf("the entry's reason is %v, want %q", entry.Err(), AppNoOwnerReason)
	}
	if refusal := r.AppRefusal(ctx, sweep, appIdClaudeCode); !refusal.NoOwner || refusal.DeployableWork {
		t.Fatalf("AppRefusal = %+v, want the no-owner refusal alone", refusal)
	}
	_, err := entry.Client.(common.ChatStructuredProvider).CallChatStructured(ctx,
		[]common.ChatMessage{{Role: "user", Content: "classify"}}, common.StructuredSchema{Name: "s"})
	var refusal *AppUnavailable
	if !errors.As(err, &refusal) || !refusal.NoOwner || refusal.DeployableWork {
		t.Fatalf("the client's refusal is %v, want the no-owner refusal alone", err)
	}
	d := &fakeDelegate{}
	p := sessionRegistry(d).SessionProvider(appIdClaudeCode, "", SessionRequest{ActingUserId: sweep, RunId: "v1:work:run:r1", StepId: "reason"})
	_, err = p.(common.ToolCallingChatAIProvider).CallChatWithTools(ctx, []common.ChatMessage{{Role: "user", Content: "go"}}, nil)
	refusal = nil
	if !errors.As(err, &refusal) || !refusal.NoOwner || refusal.DeployableWork {
		t.Fatalf("the session door's refusal is %v, want the no-owner refusal alone", err)
	}
	if apps.doorsCalls != 0 || apps.callCalls != 0 || d.got.AppId != "" {
		t.Fatal("a machine or the delegate was asked about a call that acts for nobody")
	}
}

// The exported predicate is the one rule the registry, the client, the session
// door and the agent's gate share.
func TestTheAppDoorRuleReadsWhereTheCallActs(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		shut bool
	}{
		{"nobody acting", context.Background(), false},
		{"a person in MemQL OS", inDeployable("alice", ""), false},
		{"a person in a deployable", inDeployable("alice", "site:canvas:production"), true},
		{"a person in a deployable's sandbox", inDeployable("alice", "site:canvas:sandbox"), true},
	} {
		if got := AppDoorShutToDeployableWork(tc.ctx); got != tc.shut {
			t.Errorf("%s: shut = %v, want %v", tc.name, got, tc.shut)
		}
	}
}
