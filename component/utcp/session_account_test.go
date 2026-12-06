package utcp

import (
	"context"
	"errors"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

type accountEngine struct {
	answer auth.SessionAccount
	err    error
	asked  [][3]string
}

func (e *accountEngine) BoundSessionAccount(_ context.Context, sid, user, door string) (auth.SessionAccount, error) {
	e.asked = append(e.asked, [3]string{sid, user, door})
	return e.answer, e.err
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
