package app

// procedure_utcp_caller_test.go -- a replayed UTCP step is decided by every tool
// gate exactly as its recording was (memql#5438).
//
// A recording is an app session's tools/call on the UTCP surface, which calls a
// tool as a PERSON: the session's owner, holding the role its credential names
// -- none, for an app session (component/utcp's
// TestAnAppSessionActsAsItsOwnerHoldingNoRole). The replay used to run as the
// owner's reasoning AGENT, so a tool gated on an agent kind admitted a replay
// its recording was refused. Each gate is asked here of the REAL engine, once
// for the recording's caller and once for the context the replay actually
// reaches the registry under.

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// recordingCaller is the context the UTCP surface calls a tool under for an app
// session: its owner, holding no role, marked a person over UTCP -- what
// component/utcp's Server.withActorEnvelope and callUTCPTool build from an app
// session's configuration.
func recordingCaller(owner string) context.Context {
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: owner})
	return memql.WithUTCPHumanCaller(ctx, "")
}

// capturingProcedureTools is a registry of read tools that records the context
// a replayed call reaches it under.
type capturingProcedureTools struct {
	kinds map[string]string
	ctx   context.Context
}

func (c *capturingProcedureTools) kindOf(name string) (string, bool) {
	kind, ok := c.kinds[name]
	return kind, ok
}

func (c *capturingProcedureTools) execute(ctx context.Context, _ string, _ map[string]any) (string, error) {
	c.ctx = ctx
	return `{"content":[{"type":"text","text":"[]"}],"isError":false}`, nil
}

func testAReplayedUTCPToolIsDecidedAsItsRecordingWas(t *testing.T, engine *memql.MemQLEngine) {
	const owner = "v1:identity:user:owner"
	cases := []struct {
		tool     *memql.Tool
		admitted bool // what the recording's caller was answered
	}{
		// The reasoning agent's own kind: the replay used to be that agent.
		{&memql.Tool{Name: "discoverForAssistant", RequiresAgentRole: []string{"assistant"}}, false},
		{&memql.Tool{Name: "discoverForAnyAgent", RequiresAgentRole: []string{"assistant", "specialist"}}, false},
		// A rank floor: the recording's caller held no role.
		{&memql.Tool{Name: "listForReaders", RequiresRank: "reader"}, false},
		// The deprecated form, both kinds of list.
		{&memql.Tool{Name: "legacyAgentList", AllowedRoles: []string{"assistant"}}, false},
		{&memql.Tool{Name: "legacyPersonList", AllowedRoles: []string{"owner", "admin", "developer", "writer", "reader"}}, false},
		// An ungated read runs, as it did.
		{&memql.Tool{Name: "listOpen"}, true},
	}
	tools := &capturingProcedureTools{kinds: map[string]string{}}
	for _, c := range cases {
		tools.kinds[c.tool.Name] = "query"
	}
	d := newTestWorkbenchDispatcher(newFakeWorkbench(), tools)

	for _, c := range cases {
		tools.ctx = nil
		if _, err := d.Dispatch(context.Background(), workbenchStep("utcp", map[string]any{"tool": c.tool.Name})); err != nil {
			t.Fatalf("%s: the replay did not reach the registry: %v", c.tool.Name, err)
		}
		recorded := engine.ToolCallRefusal(recordingCaller(owner), c.tool)
		replayed := engine.ToolCallRefusal(tools.ctx, c.tool)
		if (recorded == nil) != c.admitted {
			t.Fatalf("%s: the recording's caller was answered %v; the fixture expects admitted=%v", c.tool.Name, recorded, c.admitted)
		}
		if (replayed == nil) != (recorded == nil) {
			t.Errorf("%s: the replay was answered %v, but its recording was answered %v", c.tool.Name, replayed, recorded)
		}
	}

	// FOR THE RIGHT REASON. With no principal table a stand-in role resolves
	// no role either, so a rank floor refuses a replay under borrowed
	// authority too -- by accident. The replay must hold the recording's
	// actor itself: the owner, no role, not a stand-in, a person over UTCP.
	ac, _ := auth.AccessFromContext(tools.ctx)
	if ac == nil || ac.UserId != owner || ac.Role != "" || ac.RoleStandIn || ac.Unranked {
		t.Errorf("the replay's actor is %+v, want the recording's: the owner, holding no role", ac)
	}
	if caller := memql.ToolCallerFromContext(tools.ctx); caller != (memql.ToolCaller{Kind: memql.ToolCallerUTCPHuman}) {
		t.Errorf("the replay called as %+v, want a person over UTCP holding no role", caller)
	}
}

// TestAReplayedUTCPToolReadsInTheDestinationItWasDispatchedIn: Work is kept
// apart by destination (MemQL OS, and each installed deployable), and a
// replayed call back into MemQL is a read of the owner's rows. The dispatcher
// replaces the actor with the recording's -- the owner, holding no role -- and
// the destination must survive that replacement: a recorded query tool that ran
// with no destination would read the person's MemQL OS work into a goal served
// in a deployable (review finding I4), and one that kept a deployable's
// destination for a MemQL OS goal would read the deployable's.
//
// The destination arrives on the actor the replay dispatches under
// (integrations/procedure's TestAServedReplayActsInItsGoalsDestination), in
// either of the two shapes a replay builds: the owner borrowed, or the owner
// restored with a forwarded authority.
func TestAReplayedUTCPToolReadsInTheDestinationItWasDispatchedIn(t *testing.T) {
	const (
		owner  = "v1:identity:user:owner"
		canvas = "site:canvas:production"
	)
	borrowed := func(destination string) context.Context {
		ctx := auth.ContextWithUserActor(context.Background(), owner)
		ac, _ := auth.AccessFromContext(ctx)
		scoped := *ac
		scoped.WorkScope = destination
		return auth.ContextWithAccessAsGiven(ctx, &scoped)
	}
	restored := func(destination string) context.Context {
		ctx, err := auth.ContextWithPersistedOwner(borrowed(destination), owner, nil, nil)
		if err != nil {
			t.Fatalf("restore the owner in %q: %v", destination, err)
		}
		return ctx
	}
	for _, tc := range []struct {
		name        string
		ctx         context.Context
		destination string
	}{
		{"a MemQL OS goal, the owner borrowed", borrowed(""), ""},
		{"a MemQL OS goal, the owner restored", restored(""), ""},
		{"a deployable's goal, the owner borrowed", borrowed(canvas), canvas},
		{"a deployable's goal, the owner restored", restored(canvas), canvas},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := &capturingProcedureTools{kinds: map[string]string{"listOpen": "query"}}
			d := newTestWorkbenchDispatcher(newFakeWorkbench(), tools)
			if _, err := d.Dispatch(tc.ctx, workbenchStep("utcp", map[string]any{"tool": "listOpen"})); err != nil {
				t.Fatalf("the replay did not reach the registry: %v", err)
			}
			ac, ok := auth.AccessFromContext(tools.ctx)
			if !ok || ac == nil {
				t.Fatal("the replayed call reached the registry with no actor")
			}
			if ac.WorkScope != tc.destination {
				t.Errorf("the replayed call read in %q, want the goal's destination %q", ac.WorkScope, tc.destination)
			}
			// Still the recording's actor: keeping the destination must not
			// bring the borrowed role back with it.
			if ac.UserId != owner || ac.Role != "" || ac.RoleStandIn || ac.Unranked {
				t.Errorf("the replay's actor is %+v, want the recording's: the owner, holding no role", ac)
			}
		})
	}
}
