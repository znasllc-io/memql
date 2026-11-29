package auth

import (
	"context"
	"testing"
	"time"
)

// badge_credential_test.go -- the mark that says the acting person signed in
// with a shared-terminal badge (AccessContext.badgeCredential, BadgeCredential).
//
// A badge's role is its terminal's ceiling, not the person's own, so the client
// boundary must read the person's stored role to know whether they are primary
// staff. It can only do that if every way a badge reaches an AccessContext sets
// the mark: the two resolvers on the node the stream opened on, and the
// forwarded assertion on a node behind a mesh hop.

func TestABadgeCredentialIsMarkedByTheResolverAndTheForwardedAssertion(t *testing.T) {
	carrying := func(ac *AccessContext) context.Context {
		return ContextWithAccess(context.Background(), ac)
	}

	// The fallback resolver: a first request racing the user row.
	badge := badgeClaims("reader")
	badge["role"] = "admin"
	if !BadgeCredential(carrying(FallbackFromClaims(badge))) {
		t.Error("FallbackFromClaims did not mark a class=badge token: the boundary would take the " +
			"terminal's ceiling for the person's own role")
	}
	if BadgeCredential(carrying(FallbackFromClaims(map[string]any{"sub": "v1:identity:user:op-1", "class": "user", "role": "admin"}))) {
		t.Error("FallbackFromClaims marked a class=user token as a badge")
	}
	if BadgeCredential(carrying(FallbackFromClaims(map[string]any{"sub": "v1:identity:user:op-1", "role": "admin"}))) {
		t.Error("FallbackFromClaims marked a token with no class as a badge")
	}

	// The ordinary resolver: the user row is there.
	resolver := NewIdentityResolver(&stubRunner{role: "admin"}, nil)
	loaded, err := resolver.LoadFromClaims(context.Background(), badgeClaims("reader"))
	if err != nil {
		t.Fatalf("LoadFromClaims: %v", err)
	}
	if !BadgeCredential(carrying(loaded)) {
		t.Error("LoadFromClaims did not mark a class=badge token")
	}
	plain, err := resolver.LoadFromClaims(context.Background(), map[string]any{"sub": "v1:identity:user:op-1"})
	if err != nil {
		t.Fatalf("LoadFromClaims: %v", err)
	}
	if BadgeCredential(carrying(plain)) {
		t.Error("LoadFromClaims marked an ordinary session as a badge")
	}

	// The forwarded assertion: a node that never saw the token.
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	forwarded, err := VerifyForwardedAuthority(liveBadge(now), now)
	if err != nil {
		t.Fatalf("VerifyForwardedAuthority: %v", err)
	}
	if !BadgeCredential(carrying(forwarded)) {
		t.Error("a forwarded badge assertion was bound without the mark: behind a mesh hop the " +
			"boundary would not know the role is a ceiling")
	}
	user := liveBadge(now)
	user.CredentialClass, user.RoleCeiling, user.ExpiresAt = ForwardedClassUser, "", time.Time{}
	bound, err := VerifyForwardedAuthority(user, now)
	if err != nil {
		t.Fatalf("VerifyForwardedAuthority: %v", err)
	}
	if BadgeCredential(carrying(bound)) {
		t.Error("a forwarded user assertion was bound as a badge")
	}

	// Nothing outside this package can set it: an actor built by hand, or one
	// borrowed for somebody, is no badge.
	if BadgeCredential(carrying(&AccessContext{UserId: "v1:identity:user:op-1", Role: RoleAdmin})) {
		t.Error("a hand-built AccessContext read as a badge")
	}
	if BadgeCredential(ContextWithUserActor(carrying(FallbackFromClaims(badge)), "somebody-else")) {
		t.Error("borrowing another person under a badge session kept the badge mark on the borrowed actor")
	}
	if BadgeCredential(context.Background()) {
		t.Error("a context with no actor read as a badge")
	}
}
