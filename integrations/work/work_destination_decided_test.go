package work

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// work_destination_decided_test.go -- recovery and the sweeps act where the
// stored row says, MemQL OS included, wherever they were standing before.
//
// auth.ContextWithAccess keeps a person's destination when their actor is
// rebuilt with none, so that a deployable's session cannot fall back to MemQL
// OS through code that builds an actor from a name and a role. These two
// places are the opposite case: they have READ the destination, and "none" is
// MemQL OS on purpose. They install it with ContextWithAccessAsGiven, and
// these fail if either goes back to the keeping call.

type recoveryScopeEngine struct {
	Engine
	stored string
}

func (e recoveryScopeEngine) WorkRunRecoveryScope(context.Context, string, string) (string, error) {
	return e.stored, nil
}

// standingSweep is the engine's sweep principal already acting in a
// destination, as it is while it handles one stored journal.
func standingSweep(scope string) context.Context {
	sweep := *auth.MaintenanceActor(auth.AutomationOriginEngine, "sweepWaitingWorkRuns")
	sweep.WorkScope = scope
	return auth.ContextWithAccessAsGiven(context.Background(), &sweep)
}

func TestARecoveredRunActsWhereItsRowSays(t *testing.T) {
	const owner = "v1:identity:user:recovered"
	for _, tc := range []struct{ name, standing, stored string }{
		{"a MemQL OS run, recovered while standing in a deployable", "site:studio:production", ""},
		{"a deployable's run, recovered from MemQL OS", "", "site:studio:production"},
		{"a run in another deployable", "site:studio:production", "site:other:sandbox"},
		{"a run in the same deployable", "site:studio:production", "site:studio:production"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := &Integration{engine: recoveryScopeEngine{stored: tc.stored}}
			bound, err := i.runOwnerActor(standingSweep(tc.standing), "run-1", owner)
			if err != nil {
				t.Fatal(err)
			}
			ac, ok := auth.AccessFromContext(bound)
			if !ok || ac.UserId != owner {
				t.Fatalf("actor = %+v, want the run's owner", ac)
			}
			if ac.WorkScope != tc.stored {
				t.Fatalf("the owner acts in %q, want %q, where the run is stored: its journal is unreadable anywhere else", ac.WorkScope, tc.stored)
			}
		})
	}
}

func TestTheSweepAdmitsEachJournalWhereItIsStored(t *testing.T) {
	for _, tc := range []struct{ name, standing, payload, want string }{
		{"a MemQL OS journal, while standing in a deployable", "site:studio:production", `{}`, ""},
		{"a deployable's journal, from MemQL OS", "", `{"workScope":"site:studio:production"}`, "site:studio:production"},
		{"another deployable's journal", "site:studio:production", `{"workScope":"site:other:sandbox"}`, "site:other:sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen, asked := "", false
			i := &Integration{admitRow: func(ctx context.Context, _ memorynodes.MemoryNode) bool {
				ac, _ := auth.AccessFromContext(ctx)
				seen, asked = ac.WorkScope, true
				return true
			}}
			if !i.admitSweepRow(standingSweep(tc.standing), memorynodes.MemoryNode{Payload: []byte(tc.payload)}) || !asked {
				t.Fatal("the row gate was not asked, or refused")
			}
			if seen != tc.want {
				t.Fatalf("the row gate was asked in destination %q, want %q", seen, tc.want)
			}
		})
	}
}
