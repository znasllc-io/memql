package procedure

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// replay_destination_test.go -- a replay acts where its goal is.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A goal's run is dispatched under its owner's actor IN THE RUN'S DESTINATION,
// which integrations/work reads from the stored run (runOwnerActor). A replay
// serving that run builds every context it uses from that one: the one its
// seams run under, and the one each of its own reads and writes of the run
// carries.
//
// The failure these tests exist for (review finding I4): a replayed step that
// calls back into MemQL reads rows, and under an actor with no destination it
// reads the person's MemQL OS work into a deployable's run. The same loss in
// the replay's own writes would refuse them, since a run is written only from
// its own destination.
//
// The last hop, from the dispatcher to the tool registry, is asked in
// app/procedure_utcp_caller_test.go.

// inDestination is the owner's actor acting in a destination, as the goal's
// dispatch hands it to the statement a replay is.
func inDestination(owner, destination string) context.Context {
	ctx := personCtx(owner)
	if destination == "" {
		return ctx
	}
	ac, _ := auth.AccessFromContext(ctx)
	scoped := *ac
	scoped.WorkScope = destination
	return auth.ContextWithAccessAsGiven(ctx, &scoped)
}

func TestAServedReplayActsInItsGoalsDestination(t *testing.T) {
	const canvas = "site:canvas:production"
	for _, tc := range []struct {
		name        string
		destination string
		// dispatched says the goal's work dispatch already bound the owner's
		// forwarded authority, which the replay keeps; without one it binds
		// its own. The two build the seam's context differently.
		dispatched bool
	}{
		{"a MemQL OS goal", "", false},
		{"a MemQL OS goal inside its work dispatch", "", true},
		{"a deployable's goal", canvas, false},
		{"a deployable's goal inside its work dispatch", canvas, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReplayWorld(t, "trusted")
			ctx := inDestination(replayOwner, tc.destination)
			if tc.dispatched {
				ctx = auth.ContextWithForwardedAuthority(ctx, auth.ForwardedAuthority{
					Subject: replayOwner, CredentialClass: auth.ForwardedClassUser,
				})
			}
			out, err := w.i.Replay(ctx, ReplayRequest{
				OwnerUserId: replayOwner, ConstructId: w.constructId, Mode: ReplayTrusted,
				GoalRunId: goalRunId, Input: map[string]any{"file": goalFile},
			})
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if !out.Served {
				t.Fatalf("the goal was not served (%s: %s), so nothing below was asked", out.Code, out.Diagnosis)
			}

			if len(w.p.destinations) != 1 || len(w.d.destinations) != 2 {
				t.Fatalf("probes %d, dispatches %d; want one probe and both steps", len(w.p.destinations), len(w.d.destinations))
			}
			for n, got := range append(append([]string(nil), w.p.destinations...), w.d.destinations...) {
				if got != tc.destination {
					t.Errorf("seam call %d acted in %q, want the goal's destination %q", n, got, tc.destination)
				}
			}

			calls := w.eng.recorded()
			if len(calls) == 0 {
				t.Fatal("the replay made no call to the engine, so its own reads and writes were not asked")
			}
			wrote := false
			for _, c := range calls {
				wrote = wrote || c.IsWrite()
				if c.Destination != tc.destination {
					t.Errorf("%s ran in %q, want the goal's destination %q", c.Name(), c.Destination, tc.destination)
				}
			}
			if !wrote {
				t.Fatal("the replay wrote nothing, so its writes were not asked")
			}
		})
	}
}
