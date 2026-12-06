package utcp

import (
	"context"
	"errors"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

type accountEngine struct {
	*fakeEngine
	answer auth.SessionAccount
	err    error
	asked  [][3]string

	manualSeen auth.SessionAccount
	callSeen   auth.SessionAccount
}

func (e *accountEngine) BoundSessionAccount(_ context.Context, sid, user, door string) (auth.SessionAccount, error) {
	e.asked = append(e.asked, [3]string{sid, user, door})
	return e.answer, e.err
}

func (e *accountEngine) ToolListed(ctx context.Context, tool *memql.Tool) bool {
	e.manualSeen, _ = auth.SessionAccountFromContext(ctx)
	return e.fakeEngine.ToolListed(ctx, tool)
}

func (e *accountEngine) ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error) {
	e.callSeen, _ = auth.SessionAccountFromContext(ctx)
	return e.fakeEngine.ExecuteToolByName(ctx, name, args)
}

// An OAuth session is a person's own sign-in: the account its session acts in
// rides every request, read by the token's sid and never from a front door.
func TestAnMcpSessionCarriesTheSessionsAccount(t *testing.T) {
	const user = "v1:identity:user:mcp-account"
	eng := &accountEngine{answer: auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen}}
	s := NewServer(nil, "memql-mcp", "0", eng, Config{Tier: TierAuthoring, ActingUser: user, ActingRole: "writer"})
	ctx := func(claims map[string]any) context.Context {
		return s.withSessionAccount(s.withActorEnvelope(auth.ContextWithClaims(context.Background(), claims)))
	}

	got, ok := auth.SessionAccountFromContext(ctx(map[string]any{"sub": user, "role": "writer", "sid": "sess-m"}))
	if !ok || got.Account != "client" {
		t.Fatalf("carried %+v (bound %v)", got, ok)
	}
	if len(eng.asked) != 1 || eng.asked[0] != [3]string{"sess-m", user, ""} {
		t.Fatalf("asked %+v", eng.asked)
	}

	eng.asked = nil
	for name, claims := range map[string]map[string]any{
		"no sid":             {"sub": user, "role": "writer"},
		"an app session":     {"sub": user, "role": "writer", "sid": "sess-m", "class": "app_session"},
		"a different person": {"sub": "v1:identity:user:someone-else", "role": "writer", "sid": "sess-m"},
	} {
		if got, ok := auth.SessionAccountFromContext(ctx(claims)); ok {
			t.Fatalf("%s: bound %+v", name, got)
		}
	}
	if len(eng.asked) != 0 {
		t.Fatalf("asked the engine for what is not a person's session: %+v", eng.asked)
	}

	eng.err = errors.New("database unreachable")
	if got, ok := auth.SessionAccountFromContext(ctx(map[string]any{"sub": user, "role": "writer", "sid": "sess-m"})); ok {
		t.Fatalf("a failed read bound %+v", got)
	}
}

// Exercise the actual UTCP entry points, not only withSessionAccount directly:
// discovery's catalog and the tool invocation must both carry the account.
func TestActualUTCPEntryPointsBindTheSessionAccount(t *testing.T) {
	const user = "v1:identity:user:utcp-account"
	eng := &accountEngine{
		fakeEngine: newFakeEngine(),
		answer:     auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen},
	}
	s := NewServer(nil, "memql-utcp", "0", eng, Config{Tier: TierAuthoring, ActingUser: user, ActingRole: "writer"})
	ctx := auth.ContextWithClaims(context.Background(), map[string]any{"sub": user, "role": "writer", "sid": "sess-entry"})
	if _, err := s.Manual(ctx, "https://utcp.example.test"); err != nil {
		t.Fatalf("Manual: %v", err)
	}
	if eng.manualSeen.Account != "client" || eng.manualSeen.SetBy != auth.SessionAccountChosen {
		t.Fatalf("Manual carried %+v", eng.manualSeen)
	}
	if _, err := s.Call(ctx, "openTool", map[string]any{}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if eng.callSeen.Account != "client" || eng.callSeen.SetBy != auth.SessionAccountChosen {
		t.Fatalf("Call carried %+v", eng.callSeen)
	}
	if len(eng.asked) != 2 {
		t.Fatalf("BoundSessionAccount calls = %d, want Manual and Call", len(eng.asked))
	}
	for i, asked := range eng.asked {
		if asked != [3]string{"sess-entry", user, ""} {
			t.Errorf("call %d asked %v", i, asked)
		}
	}
}

func TestADeployableSessionBindsItsAccountAtUTCPEntryPoints(t *testing.T) {
	const user = "v1:identity:user:utcp-deployable"
	eng := &accountEngine{fakeEngine: newFakeEngine(), answer: auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen}}
	s := NewServer(nil, "memql-utcp", "0", eng, Config{Tier: TierAuthoring, ActingUser: user, ActingRole: "writer"})
	ctx := auth.ContextWithClaims(context.Background(), map[string]any{
		"sub": user, "role": "writer", "sid": "sess-deployable", "work_scope": "site:canvas:production",
	})
	if _, err := s.Manual(ctx, "https://utcp.example.test"); err != nil {
		t.Fatalf("Manual: %v", err)
	}
	if _, err := s.Call(ctx, "openTool", map[string]any{}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if eng.manualSeen.Account != "client" || eng.callSeen.Account != "client" {
		t.Fatalf("Manual=%+v Call=%+v, want client on both", eng.manualSeen, eng.callSeen)
	}
	if len(eng.asked) != 2 {
		t.Fatalf("BoundSessionAccount calls = %d, want Manual and Call", len(eng.asked))
	}
	for i, asked := range eng.asked {
		if asked != [3]string{"sess-deployable", user, ""} {
			t.Errorf("call %d asked %v", i, asked)
		}
	}
}
