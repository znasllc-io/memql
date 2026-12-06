package utcp

import (
	"context"
	"github.com/znasllc-io/memql/component/auth"
	"testing"
)

func TestReflectedToolGetsActorEnvelope(t *testing.T) {
	eng := newFakeEngine()
	const user = "v1:identity:user:96377b35"
	s := NewServer(nil, "memql-utcp", "0", eng, Config{
		Tier:       TierAuthoring,
		ActingUser: user,
		ActingRole: "owner",
	})

	_, err := s.Call(context.Background(), "openTool", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if eng.actorUserSeen != user {
		t.Errorf("actor.userId on the engine context = %q, want %q (the session's acting user)", eng.actorUserSeen, user)
	}
	if eng.actorRoleSeen != "owner" {
		t.Errorf("actor.role = %q, want %q", eng.actorRoleSeen, "owner")
	}
}

// TestActorEnvelopeNotClobbered: when the inbound context already carries a
// real authenticated AccessContext (e.g. a richer envelope from the transport),
// the server does not overwrite it with the coarse cfg-derived one.
func TestActorEnvelopeNotClobbered(t *testing.T) {
	eng := newFakeEngine()
	s := NewServer(nil, "memql-utcp", "0", eng, Config{Tier: TierAuthoring, ActingUser: "cfg-user", ActingRole: "owner"})

	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "real-user", Role: auth.RoleWriter})
	_, err := s.Call(ctx, "openTool", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if eng.actorUserSeen != "real-user" {
		t.Errorf("actor.userId = %q, want %q (existing envelope must not be clobbered)", eng.actorUserSeen, "real-user")
	}
}
