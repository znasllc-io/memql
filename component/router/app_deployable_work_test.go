package router

// IN A DEPLOYABLE, AN APP ANSWERS AND DOES NOT ACT. These are the router's
// half of that rule: what a chain walk does with it, and the words a decision
// row says.
//
// An app session runs under a credential that names the person and no
// destination, so an app running its tools reads and writes that person's
// MemQL OS work (memql.AppDeployableWorkReason). A TOOL-FREE turn runs none:
// the walk takes the app door for it exactly as it does in MemQL OS. For a
// turn that would have the app act, the walk passes the app with the reason
// and goes on down the route, and the call is never failed because of it:
//
//   - a TOOL turn, which an app serves by taking the whole step as a session;
//   - a VISION turn, whose images the app opens with a tool.
//
// The rule is the engine's (memql.AppDoorForDeployableWork).

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/common"
)

// personIn is a person's own actor acting in a Work destination ("" is MemQL
// OS), inside a run of theirs.
func personIn(person, destination string) context.Context {
	ctx := auth.ContextWithUserActor(context.Background(), person)
	standing, _ := auth.AccessFromContext(ctx)
	there := *standing
	there.WorkScope = destination
	ctx = auth.ContextWithAccessAsGiven(ctx, &there)
	return common.ContextWithRun(ctx, common.RunContext{RunId: "v1:work:run:r1", StepKey: "reason", OwnerUserId: person})
}

var deployableDestinations = []string{"site:canvas:production", "site:canvas:sandbox"}

// seeingCloud is a vendor that also takes a picture, so a vision turn has a
// next source to reach.
type seeingCloud struct {
	everyCloud
	seen int
}

func (c *seeingCloud) CallVision(context.Context, string, []common.VisionContent) (string, error) {
	c.seen++
	return "cloud sees", nil
}

// appFirstVisionRouter is appFirstRouter with a vendor behind the app that
// serves a vision turn.
func appFirstVisionRouter(t *testing.T) (*Router, *seeingCloud, *stubAppInference) {
	t.Helper()
	providers := registryOpenToEverybody()
	providers.SetFleetInference(&stubFleetInference{})
	apps := &stubAppInference{doors: []memql.AppDoor{openApp("claude-code")}}
	providers.SetAppInference(apps)
	cloud := &seeingCloud{}
	providers.RegisterWithParamsForTest("visionClaudeSonnet", "Anthropic", "claude-sonnet",
		map[string]any{"contextWindow": 200000}, cloud)
	policies := memql.NewPolicyRegistryForTest(map[string][]string{
		"appFirst": {memql.AppReferencePrefix + "claude-code", "visionClaudeSonnet"},
	})
	return New(providers, policies, testRules(t, defaultRule("appFirst")), nil, nil), cloud, apps
}

func aPicture() []common.VisionContent {
	return []common.VisionContent{{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
}

// A TOOL-FREE TURN TAKES THE APP DOOR, in a deployable as in MemQL OS, as the
// chat door and never as a session. (Resolved, not called, for the reason
// TestAPersonsCallStillTakesTheAppDoorFirst gives: a local call spends the
// rate ceiling this package's tests share. That the app's client then answers
// such a turn is the engine's test, TestAnAppAnswersADeployablesToolFreeTurn.)
func TestADeployablesToolFreeTurnTakesTheAppDoor(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, mod := range []airoute.Modality{airoute.ModalityChat, airoute.ModalityStructured} {
			t.Run(destination+"/"+string(mod), func(t *testing.T) {
				r, _, _, delegate := appFirstRouter(t)
				ctx := personIn("alice", destination)

				resolved, err := r.ResolveFor(ctx, ResolveRequest{
					UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
					Level: airoute.LevelFast, Modality: mod,
					Needs: airoute.Needs{MinContextTokens: 8000, Structured: mod == airoute.ModalityStructured},
				})
				if err != nil {
					t.Fatalf("a deployable's tool-free turn did not resolve: %v", err)
				}
				if resolved.Resolution.ProviderName != "app:claude-code" || resolved.Resolution.Decision.Door != DoorApp {
					t.Fatalf("served by %q through %q, want the app through %q",
						resolved.Resolution.ProviderName, resolved.Resolution.Decision.Door, DoorApp)
				}

				if delegate.runs != 0 {
					t.Errorf("%d step(s) were handed to the app for a tool-free turn", delegate.runs)
				}
			})
		}
	}
}

// A STEP IS NOT HANDED TO AN APP. The walk passes the app door with the reason
// and the route's next source serves the tool turn: the app is not taken as a
// session winner, which would have no chain behind it and park the step.
func TestADeployablesStepPassesTheAppDoorAndIsServedByTheNextSource(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			r, cloud, apps, delegate := appFirstRouter(t)
			ctx := personIn("alice", destination)

			resolved, err := r.ResolveFor(ctx, ResolveRequest{
				UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
				Level: airoute.LevelFast, Modality: airoute.ModalityTools,
				Needs: airoute.Needs{MinContextTokens: 8000, Tools: true},
			})
			if err != nil {
				t.Fatalf("a deployable's step was failed at the app door instead of moving on: %v", err)
			}
			if resolved.Resolution.ProviderName != "streamClaudeSonnet" {
				t.Fatalf("served by %q, want the next source after the app door", resolved.Resolution.ProviderName)
			}
			reason, ok := consideredReason(resolved.Resolution.Decision.Considered, "app:claude-code")
			if !ok {
				t.Fatalf("the decision does not say it passed the app door: %+v", resolved.Resolution.Decision.Considered)
			}
			if !strings.Contains(reason, memql.AppDeployableWorkReason) {
				t.Errorf("the recorded reason is %q, want it to name %q", reason, memql.AppDeployableWorkReason)
			}

			if _, err = resolved.Client.(common.ToolCallingChatAIProvider).CallChatWithTools(ctx,
				[]common.ChatMessage{{Role: "user", Content: "go"}}, []common.ToolDefinition{{Name: "t"}}); err != nil {
				t.Fatalf("the next source did not serve the step: %v", err)
			}
			if apps.calls != 0 || delegate.runs != 0 {
				t.Errorf("an app session was opened for a deployable's step: %d app call(s), %d handed-over step(s)", apps.calls, delegate.runs)
			}
			if cloud.calls != 1 {
				t.Errorf("the next source served %d call(s), want 1", cloud.calls)
			}
		})
	}
}

// A PICTURE IS NOT HANDED TO AN APP EITHER. A vision turn has no fallback
// behind its winner, so the walk itself must pass the app: taken as the
// winner, the app client would refuse the images and the call would fail with
// a vendor that serves it standing next in the route.
func TestADeployablesPictureTurnPassesTheAppDoorAndIsServedByTheNextSource(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			r, cloud, apps := appFirstVisionRouter(t)
			ctx := personIn("alice", destination)

			resolved, err := r.ResolveFor(ctx, ResolveRequest{
				UserId: "alice", Level: airoute.LevelFast, Modality: airoute.ModalityVision,
				Needs: airoute.Needs{MinContextTokens: 8000},
			})
			if err != nil {
				t.Fatalf("a deployable's picture turn was failed at the app door instead of moving on: %v", err)
			}
			if resolved.Resolution.ProviderName != "visionClaudeSonnet" {
				t.Fatalf("served by %q, want the next source after the app door", resolved.Resolution.ProviderName)
			}
			reason, ok := consideredReason(resolved.Resolution.Decision.Considered, "app:claude-code")
			if !ok {
				t.Fatalf("the decision does not say it passed the app door: %+v", resolved.Resolution.Decision.Considered)
			}
			if !strings.Contains(reason, memql.AppDeployableWorkReason) {
				t.Errorf("the recorded reason is %q, want it to name %q", reason, memql.AppDeployableWorkReason)
			}
			if _, err := resolved.Client.(common.VisionAIProvider).CallVision(ctx, "what is this", aPicture()); err != nil {
				t.Fatalf("the next source did not serve the picture turn: %v", err)
			}
			if apps.calls != 0 || cloud.seen != 1 {
				t.Errorf("%d app call(s), %d vendor picture call(s); want 0, 1", apps.calls, cloud.seen)
			}
		})
	}
}

// The same picture turn by the same person in MemQL OS takes the app door, so
// the walk above passed it for where the call acts and for nothing else.
// (Resolved, not called.)
func TestAMemQLOSPictureTurnStillTakesTheAppDoor(t *testing.T) {
	r, _, _ := appFirstVisionRouter(t)
	resolved, err := r.ResolveFor(personIn("alice", ""), ResolveRequest{
		UserId: "alice", Level: airoute.LevelFast, Modality: airoute.ModalityVision,
		Needs: airoute.Needs{MinContextTokens: 8000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Resolution.ProviderName != "app:claude-code" || resolved.Resolution.Decision.Door != DoorApp {
		t.Fatalf("served by %q through %q, want the app through %q",
			resolved.Resolution.ProviderName, resolved.Resolution.Decision.Door, DoorApp)
	}
}

// A LOOKUP BY NAME REACHES THE WALK'S ANSWER. The consented cloud chain and a
// fallback wrapper resolve an entry by name without walking. An app named
// there is passed for a deployable's picture turn exactly as the walk passes
// it, and still answers a tool-free turn.
func TestALookupByNamePassesTheAppForADeployablesPictureTurn(t *testing.T) {
	r, _, _ := appFirstVisionRouter(t)
	req := ResolveRequest{UserId: "alice", Level: airoute.LevelFast, Needs: airoute.Needs{MinContextTokens: 8000}}
	if _, _, found := r.providerLookup(personIn("alice", ""), req, "app:claude-code", modalityVision); !found {
		t.Fatal("the fixture's app does not serve a MemQL OS picture turn by name, so the refusal below would prove nothing")
	}
	for _, destination := range deployableDestinations {
		if _, _, found := r.providerLookup(personIn("alice", destination), req, "app:claude-code", modalityVision); found {
			t.Errorf("a lookup by name handed a picture turn of %s to the app", destination)
		}
		if _, _, found := r.providerLookup(personIn("alice", destination), req, "app:claude-code", modalityStructured); !found {
			t.Errorf("a lookup by name refused a tool-free turn of %s", destination)
		}
	}
}

// With nothing behind the app door a step has nowhere to go, and the refusal
// names where the work is kept as the reason rather than a machine to wake.
func TestADeployablesStepWithOnlyAnAppDoorSaysWhyItWasShut(t *testing.T) {
	r, _, apps, delegate := appFirstRouter(t, memql.AppReferencePrefix+"claude-code")
	_, err := r.ResolveFor(personIn("alice", "site:canvas:production"), ResolveRequest{
		UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
		Level: airoute.LevelFast, Modality: airoute.ModalityTools,
		Needs: airoute.Needs{MinContextTokens: 8000, Tools: true},
	})
	if err == nil {
		t.Fatal("a deployable's step with only an app door resolved")
	}
	if !strings.Contains(err.Error(), memql.AppDeployableWorkReason) {
		t.Errorf("refusal = %v, want it to name %q", err, memql.AppDeployableWorkReason)
	}
	if apps.calls != 0 || delegate.runs != 0 {
		t.Errorf("an app session was opened: %d app call(s), %d handed-over step(s)", apps.calls, delegate.runs)
	}
}

// A PIN SKIPS EVERY RULE, AND NOT THIS ONE. A pin says which source serves a
// call; it does not change what the call is. Pinned for a step, the app is
// refused with the reason and nothing else serves. Pinned for a tool-free
// turn, the app is the winner, which is what a product's own page asks of a
// person's app. (Resolved, not called.)
func TestAPinToAnAppFromADeployableOpensNoSessionDoor(t *testing.T) {
	pinned := func(mod airoute.Modality) ResolveRequest {
		return ResolveRequest{
			UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
			ExplicitProvider: memql.AppReferencePrefix + "claude-code", PinnedBy: "alice",
			Level: airoute.LevelFast, Modality: mod,
			Needs: airoute.Needs{MinContextTokens: 8000, Tools: mod == airoute.ModalityTools, Structured: mod == airoute.ModalityStructured},
		}
	}
	ctx := personIn("alice", "site:canvas:production")

	t.Run("a step", func(t *testing.T) {
		r, cloud, apps, delegate := appFirstRouter(t)
		_, err := r.ResolveFor(ctx, pinned(airoute.ModalityTools))
		if err == nil {
			t.Fatal("a pinned app took a deployable's step")
		}
		if !strings.Contains(err.Error(), memql.AppDeployableWorkReason) {
			t.Errorf("refusal = %v, want it to name %q", err, memql.AppDeployableWorkReason)
		}
		if apps.calls != 0 || delegate.runs != 0 || cloud.calls != 0 {
			t.Errorf("something served the pinned step: %d app call(s), %d handed-over step(s), %d vendor call(s)", apps.calls, delegate.runs, cloud.calls)
		}
	})

	t.Run("a tool-free turn", func(t *testing.T) {
		r, _, _, delegate := appFirstRouter(t)
		resolved, err := r.ResolveFor(ctx, pinned(airoute.ModalityStructured))
		if err != nil {
			t.Fatalf("a person's own pin to their app was refused for a tool-free turn: %v", err)
		}
		if resolved.Resolution.ProviderName != "app:claude-code" || resolved.Resolution.Decision.Door != DoorApp {
			t.Fatalf("served by %q through %q, want the pinned app through %q",
				resolved.Resolution.ProviderName, resolved.Resolution.Decision.Door, DoorApp)
		}
		if delegate.runs != 0 {
			t.Errorf("%d step(s) were handed to the pinned app for a tool-free turn", delegate.runs)
		}
	})
}

// THE SAME PERSON IN MEMQL OS IS UNCHANGED: the same chain, the same stub, the
// same helper, and the app door is the winner for a chat turn and takes the
// step for a tool turn. (Resolved, not called, for the reason
// TestAPersonsCallStillTakesTheAppDoorFirst gives.)
func TestTheSamePersonInMemQLOSStillTakesTheAppDoor(t *testing.T) {
	for mod, door := range map[airoute.Modality]string{
		airoute.ModalityStructured: DoorApp,
		airoute.ModalityTools:      DoorSession,
	} {
		t.Run(string(mod), func(t *testing.T) {
			r, _, _, _ := appFirstRouter(t)
			resolved, err := r.ResolveFor(personIn("alice", ""), ResolveRequest{
				UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
				Level: airoute.LevelFast, Modality: mod,
				Needs: airoute.Needs{MinContextTokens: 8000, Structured: mod == airoute.ModalityStructured, Tools: mod == airoute.ModalityTools},
			})
			if err != nil {
				t.Fatal(err)
			}
			if resolved.Resolution.ProviderName != "app:claude-code" || resolved.Resolution.Decision.Door != door {
				t.Fatalf("served by %q through %q, want the app through %q",
					resolved.Resolution.ProviderName, resolved.Resolution.Decision.Door, door)
			}
		})
	}
}

// THE DECISION ROW SAYS WHY, in a stable code and the router's words.
func TestADeployableWorkRefusalHasItsOwnCodeAndWords(t *testing.T) {
	want := "failed when called: app_deployable_work: " + memql.AppDeployableWorkReason
	if got := FailureReason(&memql.AppUnavailable{AppId: "claude-code", DeployableWork: true}); got != want {
		t.Errorf("FailureReason(deployable work) = %q, want %q", got, want)
	}
	// Found under whatever a door wrapped in front of it.
	wrapped := errors.Join(errors.New("app door"), &memql.AppUnavailable{AppId: "*", DeployableWork: true})
	if got := FailureReason(wrapped); got != want {
		t.Errorf("FailureReason(wrapped) = %q, want %q", got, want)
	}
	// And only that refusal: a shut door of the ordinary kind keeps its code.
	if got := FailureReason(&memql.AppUnavailable{AppId: "claude-code"}); !strings.HasPrefix(got, "failed when called: "+memql.AppRefusalCode) {
		t.Errorf("FailureReason(no machine) = %q, want the app refusal code", got)
	}
}
