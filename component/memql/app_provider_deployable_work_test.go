package memql

// IN A DEPLOYABLE, AN APP ANSWERS AND DOES NOT ACT.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// An app session runs on the person's own machine with a back-channel
// credential whose subject is that person and which names no destination, so
// everything the app reads and writes through it is the person's MemQL OS
// work. Handed a step of a deployable's goal, the app would feed MemQL OS work
// into the deployable's run and could record nothing into that run: the tools
// it calls back with are refused as coming from another destination (review
// finding I3).
//
// A TOOL-FREE TURN USES NONE OF THAT. It is one model call with no tools, no
// images and no files, on a machine that declares it runs the app that way:
// the app is given a prompt and returns an answer, and the credential is never
// used. So that turn is served, and everything else an app door does is
// refused with a reason the chain walk records:
//
//   - the SESSION door (a whole step, with tools) is shut, and says so before
//     the walk takes it as a winner, so the route's next source is tried;
//   - a turn that carries IMAGES or FILES is refused by the app client before
//     any machine is asked.
//
// The machine's own declaration is asked on the agent, where the stream is
// (integrations/agent/worker, AppGateDeployableWork and appToolFreeRefusal).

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

func aPicture() []common.VisionContent {
	return []common.VisionContent{{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
}

// THE RULE, as the one function every place asks. It reads where the ACTOR
// stands and the shape of the turn, and nothing else.
func TestInADeployableAnAppDoorOpensOnlyForAToolFreeTurn(t *testing.T) {
	for _, tc := range []struct {
		name              string
		ctx               context.Context
		toolFree          bool
		shut, onADeclared bool
	}{
		{"nobody acting, a step", context.Background(), false, false, false},
		{"nobody acting, a tool-free turn", context.Background(), true, false, false},
		{"a person in MemQL OS, a step", inDeployable("alice", ""), false, false, false},
		{"a person in MemQL OS, a tool-free turn", inDeployable("alice", ""), true, false, false},
		{"a person in a deployable, a step", inDeployable("alice", "site:canvas:production"), false, true, false},
		{"a person in a deployable, a tool-free turn", inDeployable("alice", "site:canvas:production"), true, false, true},
		{"a person in a sandbox, a step", inDeployable("alice", "site:canvas:sandbox"), false, true, false},
		{"a person in a sandbox, a tool-free turn", inDeployable("alice", "site:canvas:sandbox"), true, false, true},
	} {
		shut, onADeclared := AppDoorForDeployableWork(tc.ctx, tc.toolFree)
		if shut != tc.shut || onADeclared != tc.onADeclared {
			t.Errorf("%s: shut = %v, only on a machine that declares it = %v; want %v, %v",
				tc.name, shut, onADeclared, tc.shut, tc.onADeclared)
		}
	}
}

// A TOOL-FREE TURN IS ONE THAT HANDS THE APP NOTHING TO OPEN. The agent sends
// AppSessionStart.inference_only on the same test, so the two cannot disagree
// about a turn.
func TestATurnWithImagesOrFilesIsNotToolFree(t *testing.T) {
	text := AppCallRequest{Messages: []common.ChatMessage{{Role: "user", Content: "classify"}}}
	structured := text
	structured.Schema = &common.StructuredSchema{Name: "s"}
	withImages := text
	withImages.Images = aPicture()
	withFiles := text
	withFiles.Inputs = []string{"v1:library:artifact:a1"}
	// A step handed to an app carries no image and no file of its own, and is
	// the opposite of tool-free: the app takes the whole step and drives its
	// tools. Only the session door builds one, for choosing an app.
	handedOver := text
	handedOver.handover = true
	for _, tc := range []struct {
		name string
		req  AppCallRequest
		want bool
	}{
		{"a text turn", text, true},
		{"a structured turn", structured, true},
		{"a turn with an image", withImages, false},
		{"a turn with a file", withFiles, false},
		{"a step handed over", handedOver, false},
	} {
		if got := tc.req.ToolFree(); got != tc.want {
			t.Errorf("%s: tool-free = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// THE REGISTRY: the entry the walk reads is the chat door's, and it is open to
// a deployable's call exactly as it is in MemQL OS. The session door is asked
// separately, answers with the reason, and reads no machine to do it.
func TestADeployablesCallFindsTheChatDoorOpenAndTheSessionDoorShut(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}}}
			r := newProviderRegistry()
			r.SetAppInference(apps)
			ctx := inDeployable("alice", destination)

			for _, ref := range []string{AppReferencePrefix + appIdClaudeCode, AppWildcard, AppReferencePrefix + appIdClaudeCode + ":sonnet"} {
				entry, ok := r.EntryForUser(ctx, "alice", ref)
				if !ok || !entry.Available {
					t.Fatalf("%s is shut to a call acting in %s (%v): a tool-free turn has to reach it", ref, destination, entry.Err())
				}
			}

			asked := apps.doorsCalls
			for _, appId := range []string{appIdClaudeCode, AppWildcardId} {
				if why := r.AppSessionRefusalHere(ctx, "alice", appId); why != AppDeployableWorkReason {
					t.Errorf("the session door for %s answers %q to a deployable's step, want %q", appId, why, AppDeployableWorkReason)
				}
			}
			if apps.doorsCalls != asked {
				t.Errorf("the machines were asked %d time(s) about a step no session door takes", apps.doorsCalls-asked)
			}
		})
	}
}

// The same person in MemQL OS is untouched: only where the call acts decides.
func TestAMemQLOSCallStillReachesBothAppDoors(t *testing.T) {
	apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}}}
	r := newProviderRegistry()
	r.SetAppInference(apps)
	ctx := inDeployable("alice", "")
	entry, _ := r.EntryForUser(ctx, "alice", AppReferencePrefix+appIdClaudeCode)
	if !entry.Available {
		t.Fatalf("a person's runnable app door must be open in MemQL OS: %v", entry.Err())
	}
	if why := r.AppSessionRefusalHere(ctx, "alice", appIdClaudeCode); why != "" {
		t.Fatalf("the session door is shut to a MemQL OS step: %s", why)
	}
}

// AN UNAVAILABLE APP IS EXPLAINED BY ITS MACHINES, in a deployable as anywhere:
// where the call acts is no longer why a chat door is shut, so the detail the
// walk attaches must not say it is.
func TestADeployablesShutChatDoorIsExplainedByItsMachines(t *testing.T) {
	asleep := runnableDoor(appIdClaudeCode)
	asleep.Machines[0].Online = false
	apps := &countingApps{stubApps: stubApps{doors: []AppDoor{asleep}}}
	r := newProviderRegistry()
	r.SetAppInference(apps)
	ctx := inDeployable("alice", "site:canvas:production")

	entry, ok := r.EntryForUser(ctx, "alice", AppReferencePrefix+appIdClaudeCode)
	if !ok || entry.Available {
		t.Fatal("an app whose only machine is offline resolved as available")
	}
	if err := entry.Err(); err == nil || strings.Contains(err.Error(), AppDeployableWorkReason) {
		t.Errorf("the entry's reason is %v, want the machine's and not where the call acts", err)
	}
	refusal := r.AppRefusal(ctx, "alice", appIdClaudeCode)
	if refusal == nil || refusal.DeployableWork {
		t.Fatalf("AppRefusal = %+v, want the ordinary per-machine refusal", refusal)
	}
	if refusal.Total != 1 || len(refusal.Considered) != 1 {
		t.Errorf("AppRefusal looked at %d app(s) and ruled out %v, want the one offline machine's app", refusal.Total, refusal.Considered)
	}
}

// THE APP CLIENT serves a deployable's tool-free turn: the machine is asked
// once, with a request that hands the app nothing to open, and the answer comes
// back.
func TestAnAppAnswersADeployablesToolFreeTurn(t *testing.T) {
	turns := []struct {
		name string
		call func(ctx context.Context, client any) (string, error)
	}{
		{"structured", func(ctx context.Context, client any) (string, error) {
			return client.(common.ChatStructuredProvider).CallChatStructured(ctx,
				[]common.ChatMessage{{Role: "user", Content: "classify"}}, common.StructuredSchema{Name: "s"})
		}},
		{"chat", func(ctx context.Context, client any) (string, error) {
			return client.(common.ChatAIProvider).CallChat(ctx, []common.ChatMessage{{Role: "user", Content: "summarize"}})
		}},
	}
	for _, destination := range deployableDestinations {
		for _, turn := range turns {
			t.Run(destination+"/"+turn.name, func(t *testing.T) {
				apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}, answer: "an answer"}}
				r := newProviderRegistry()
				r.SetAppInference(apps)
				ctx := inDeployable("alice", destination)
				entry, _ := r.EntryForUser(ctx, "alice", AppReferencePrefix+appIdClaudeCode)
				if !entry.Available {
					t.Fatalf("the app door is shut to a deployable's call: %v", entry.Err())
				}

				got, err := turn.call(ctx, entry.Client)
				if err != nil {
					t.Fatalf("a deployable's tool-free turn was refused: %v", err)
				}
				if got != "an answer" {
					t.Errorf("answer = %q, want the app's", got)
				}
				if apps.callCalls != 1 {
					t.Fatalf("the machine was asked %d time(s), want 1", apps.callCalls)
				}
				if !apps.lastReq.ToolFree() {
					t.Errorf("the machine was handed a turn that is not tool-free: %d image(s), %d file(s)",
						len(apps.lastReq.Images), len(apps.lastReq.Inputs))
				}
			})
		}
	}
}

// A TURN THAT CARRIES IMAGES IS NOT TOOL-FREE: the app opens them with a tool,
// and an app running its tools acts in MemQL OS. It is refused before any
// machine is asked, and reads as a shut door so the route's next source serves.
// The control is the same call by the same person in MemQL OS, which reaches
// the machine.
func TestAnAppIsNotHandedADeployablesImages(t *testing.T) {
	newClient := func(t *testing.T, ctx context.Context) (*countingApps, common.VisionAIProvider) {
		t.Helper()
		apps := &countingApps{stubApps: stubApps{doors: []AppDoor{runnableDoor(appIdClaudeCode)}, answer: "a cat"}}
		r := newProviderRegistry()
		r.SetAppInference(apps)
		entry, _ := r.EntryForUser(ctx, "alice", AppReferencePrefix+appIdClaudeCode)
		if !entry.Available {
			t.Fatalf("the app door is shut, so the call below would prove nothing: %v", entry.Err())
		}
		return apps, entry.Client.(common.VisionAIProvider)
	}

	osCtx := inDeployable("alice", "")
	apps, client := newClient(t, osCtx)
	if _, err := client.CallVision(osCtx, "what is this", aPicture()); err != nil || apps.callCalls != 1 {
		t.Fatalf("the control did not reach the machine in MemQL OS (%d call(s)): %v", apps.callCalls, err)
	}

	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			ctx := inDeployable("alice", destination)
			apps, client := newClient(t, ctx)
			_, err := client.CallVision(ctx, "what is this", aPicture())
			var refusal *AppUnavailable
			if !errors.As(err, &refusal) || !refusal.DeployableWork || !strings.Contains(err.Error(), AppDeployableWorkReason) {
				t.Fatalf("err = %v, want the typed refusal naming %q", err, AppDeployableWorkReason)
			}
			if !errors.Is(err, ErrAppUnavailable) {
				t.Error("the refusal must read as a shut door, so a chain moves on")
			}
			if apps.callCalls != 0 {
				t.Errorf("a machine was asked to open a deployable's images (%d call(s))", apps.callCalls)
			}
			if got, _ := refusal.AsMap()["reason"].(string); got != AppDeployableWorkReason {
				t.Errorf("the park card's reason is %q, want %q", got, AppDeployableWorkReason)
			}
		})
	}
}

// The SESSION door hands a whole step to the app, which then drives its own
// tools: it refuses a deployable's step before the delegate is reached.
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
// is refused because it is nobody, at every place: that is the fact that stays
// true wherever the sweep stands, and a reader told "deployable work" would go
// looking for a destination to change. The turn with images is the one a
// deployable would refuse on its own, so it shows which answer comes first.
func TestNobodyActingInADeployableIsStillToldThereIsNoOwner(t *testing.T) {
	const sweep = "system:automation:workerAppSessionStaleSweep"
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: sweep, Role: auth.RoleReader, Unranked: true, Synthetic: true, WorkScope: "site:canvas:production",
	})
	if shut, _ := AppDoorForDeployableWork(ctx, false); !shut {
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
	_, err := entry.Client.(common.VisionAIProvider).CallVision(ctx, "what is this", aPicture())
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
