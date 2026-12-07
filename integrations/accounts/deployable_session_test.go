package accounts

// THE ACCOUNTS TOOLS ARE ANSWERED IN MEMQL OS ONLY.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// These tools administer an account's rows in bulk, and read and write them
// directly: the part and the account are their wall, with no per-row
// admission, so they see an account's work in every destination. That is what
// administering an account means, and it is done from MemQL OS. A page a
// deployable serves must not reach another destination's work through them, so
// every call of this plug-in is refused to a call acting in a deployable,
// reads and previews included (review finding I8). The acts that write were
// already a person's decision; auth.RequirePersonSession refuses a deployable's
// session for those wherever they live.

import (
	"context"
	"errors"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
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

// EVERY CALL THE PLUG-IN REGISTERS, read off the list the engine is handed, so
// a call added later is covered without a change here. The halves are empty on
// purpose: a call that reached its handler would fail some other way, or
// panic, and the refusal must come before any of that.
func TestEveryAccountsCallIsRefusedToACallActingInADeployable(t *testing.T) {
	p := &Provider{Integration: &Integration{}, Exports: &Exports{}, Moves: &Moves{}, Approval: &Approval{}, Notices: &Notices{}, Placement: &Placement{}}
	calls := p.Capabilities()
	if len(calls) < 20 {
		t.Fatalf("the plug-in lists %d call(s), so this is not the whole surface", len(calls))
	}
	for _, destination := range []string{"site:canvas:production", "site:canvas:sandbox"} {
		for _, call := range calls {
			t.Run(destination+"/"+call.Name, func(t *testing.T) {
				rows, err := call.Handler(standingIn("v1:identity:user:alice", destination), map[string]any{}, 0)
				if !errors.Is(err, errAccountsInMemQLOS) {
					t.Fatalf("err = %v, want the refusal that says where accounts are administered", err)
				}
				if len(rows) != 0 {
					t.Fatalf("a refused call answered %d row(s)", len(rows))
				}
			})
		}
	}
}

// THE SAME CALL IN MEMQL OS REACHES ITS HANDLER, with the context and the
// arguments it was given, and so does the cluster acting for itself (the pass
// that sends the account notices runs with no person).
func TestAnAccountsCallInMemQLOSReachesItsHandler(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"a person in MemQL OS":    standingIn("v1:identity:user:alice", ""),
		"the cluster's own pass":  auth.ContextWithSystemActor(context.Background(), "accountNotices"),
		"a context with no actor": context.Background(),
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			var gotLimit int
			var gotCtx context.Context
			guarded := inMemQLOSOnly(func(ctx context.Context, args map[string]any, limit int) ([]memorynodes.MemoryNode, error) {
				got, gotLimit, gotCtx = args, limit, ctx
				return []memorynodes.MemoryNode{{ID: "answer"}}, nil
			})
			rows, err := guarded(ctx, map[string]any{"accountId": "acme"}, 7)
			if err != nil || len(rows) != 1 || rows[0].ID != "answer" {
				t.Fatalf("rows=%v err=%v, want the handler's own answer", rows, err)
			}
			if got["accountId"] != "acme" || gotLimit != 7 || gotCtx != ctx {
				t.Fatalf("the handler was given args=%v limit=%d and a different context=%v", got, gotLimit, gotCtx != ctx)
			}
		})
	}
}

// A refused call never runs its handler: the refusal is not a check the
// handler makes after it has read.
func TestARefusedAccountsCallNeverRunsItsHandler(t *testing.T) {
	ran := false
	guarded := inMemQLOSOnly(func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
		ran = true
		return nil, nil
	})
	if _, err := guarded(standingIn("v1:identity:user:alice", "site:canvas:production"), nil, 0); !errors.Is(err, errAccountsInMemQLOS) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if ran {
		t.Fatal("the handler ran for a call acting in a deployable")
	}
}
