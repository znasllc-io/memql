package router

// A call acting in a DEPLOYABLE'S Work destination never selects an app door:
// the chain walk passes it with a recorded reason and goes on down the route,
// and the call is never failed because of it.
//
// An app session runs under a credential that names the person and no
// destination, so it reads and writes that person's MemQL OS work
// (memql.AppDeployableWorkReason). The rule is the engine's; these are the
// router's half: what a walk does with it, and the words a decision row says.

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

func TestADeployablesCallSkipsTheAppDoorAndIsServedByTheNextSource(t *testing.T) {
	for _, destination := range deployableDestinations {
		for _, mod := range []airoute.Modality{airoute.ModalityChat, airoute.ModalityStructured, airoute.ModalityTools} {
			t.Run(destination+"/"+string(mod), func(t *testing.T) {
				r, cloud, apps, delegate := appFirstRouter(t)
				ctx := personIn("alice", destination)

				resolved, err := r.ResolveFor(ctx, ResolveRequest{
					UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
					Level: airoute.LevelFast, Modality: mod,
					Needs: airoute.Needs{MinContextTokens: 8000, Structured: mod == airoute.ModalityStructured, Tools: mod == airoute.ModalityTools},
				})
				if err != nil {
					t.Fatalf("a deployable's call was failed at the app door instead of moving on: %v", err)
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

				switch mod {
				case airoute.ModalityChat:
					_, err = resolved.Client.(common.ChatAIProvider).CallChat(ctx, []common.ChatMessage{{Role: "user", Content: "go"}})
				case airoute.ModalityStructured:
					_, err = resolved.Client.(common.ChatStructuredProvider).CallChatStructured(ctx,
						[]common.ChatMessage{{Role: "user", Content: "go"}}, common.StructuredSchema{Name: "s"})
				case airoute.ModalityTools:
					_, err = resolved.Client.(common.ToolCallingChatAIProvider).CallChatWithTools(ctx,
						[]common.ChatMessage{{Role: "user", Content: "go"}}, []common.ToolDefinition{{Name: "t"}})
				}
				if err != nil {
					t.Fatalf("the next source did not serve the call: %v", err)
				}
				if apps.calls != 0 || delegate.runs != 0 {
					t.Errorf("an app session was opened for a deployable's work: %d app call(s), %d handed-over step(s)", apps.calls, delegate.runs)
				}
				if cloud.calls != 1 {
					t.Errorf("the next source served %d call(s), want 1", cloud.calls)
				}
			})
		}
	}
}

// With nothing behind the app door the call has nowhere to go, and the refusal
// names where the work is kept as the reason rather than a machine to wake.
func TestADeployablesCallWithOnlyAnAppDoorSaysWhyItWasShut(t *testing.T) {
	for _, mod := range []airoute.Modality{airoute.ModalityStructured, airoute.ModalityTools} {
		t.Run(string(mod), func(t *testing.T) {
			r, _, apps, delegate := appFirstRouter(t, memql.AppReferencePrefix+"claude-code")
			_, err := r.ResolveFor(personIn("alice", "site:canvas:production"), ResolveRequest{
				UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
				Level: airoute.LevelFast, Modality: mod,
				Needs: airoute.Needs{MinContextTokens: 8000, Structured: mod == airoute.ModalityStructured, Tools: mod == airoute.ModalityTools},
			})
			if err == nil {
				t.Fatal("a deployable's call with only an app door resolved")
			}
			if !strings.Contains(err.Error(), memql.AppDeployableWorkReason) {
				t.Errorf("refusal = %v, want it to name %q", err, memql.AppDeployableWorkReason)
			}
			if apps.calls != 0 || delegate.runs != 0 {
				t.Errorf("an app session was opened: %d app call(s), %d handed-over step(s)", apps.calls, delegate.runs)
			}
		})
	}
}

// A PIN SKIPS EVERY RULE, AND NOT THIS ONE. A person who pinned an app, in a
// deployable, is refused with the same reason: the pin says which source, and
// where the work is kept is not the pin's to change.
func TestAPinToAnAppFromADeployableIsRefusedWithTheReason(t *testing.T) {
	for _, mod := range []airoute.Modality{airoute.ModalityChat, airoute.ModalityTools} {
		t.Run(string(mod), func(t *testing.T) {
			r, cloud, apps, delegate := appFirstRouter(t)
			_, err := r.ResolveFor(personIn("alice", "site:canvas:production"), ResolveRequest{
				UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
				ExplicitProvider: memql.AppReferencePrefix + "claude-code", PinnedBy: "alice",
				Level: airoute.LevelFast, Modality: mod,
				Needs: airoute.Needs{MinContextTokens: 8000, Tools: mod == airoute.ModalityTools},
			})
			if err == nil {
				t.Fatal("a pinned app served a deployable's call")
			}
			if !strings.Contains(err.Error(), memql.AppDeployableWorkReason) {
				t.Errorf("refusal = %v, want it to name %q", err, memql.AppDeployableWorkReason)
			}
			if apps.calls != 0 || delegate.runs != 0 || cloud.calls != 0 {
				t.Errorf("something served the pinned call: %d app call(s), %d handed-over step(s), %d vendor call(s)", apps.calls, delegate.runs, cloud.calls)
			}
		})
	}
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

// A client resolved in MemQL OS and CALLED from a deployable's context is
// refused by the app client itself, and the walk carries on: the next source
// serves, and the app's line says why in the router's own words.
func TestAnAppResolvedInMemQLOSAndCalledForADeployableFallsThrough(t *testing.T) {
	r, cloud, apps, _ := appFirstRouter(t)
	resolved, err := r.ResolveFor(personIn("alice", ""), ResolveRequest{
		UserId: "alice", RunId: "v1:work:run:r1", StepId: "reason",
		Level: airoute.LevelFast, Modality: airoute.ModalityStructured,
		Needs: airoute.Needs{MinContextTokens: 8000, Structured: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Resolution.ProviderName != "app:claude-code" {
		t.Fatalf("the fixture resolved %q, so the call below would prove nothing", resolved.Resolution.ProviderName)
	}
	_, err = resolved.Client.(common.ChatStructuredProvider).CallChatStructured(personIn("alice", "site:canvas:production"),
		[]common.ChatMessage{{Role: "user", Content: "go"}}, common.StructuredSchema{Name: "s"})
	if err != nil {
		t.Fatalf("the call was failed at the app door instead of moving on: %v", err)
	}
	if apps.calls != 0 {
		t.Errorf("an app session was opened for a deployable's work (%d call(s))", apps.calls)
	}
	if cloud.calls != 1 {
		t.Errorf("the next source served %d call(s), want 1", cloud.calls)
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
