package auth

import (
	"context"
	"testing"
	"time"

	"github.com/znasllc-io/memql/core/common"
)

// A person's own session carried to a context the server builds later for the
// same actor (CarryOwnSession): what the subscription fan-out does for a
// stream a person's own sign-in opened (component/grpc rankScopeContext,
// component/memql subscriptionReadContext).

// fanOut is the context the fan-out decides an event on: a context of its own
// with the stream's actor on it and no sign-in, over base.
func fanOut(base context.Context, ac *AccessContext) context.Context {
	return ContextWithAccess(base, ac)
}

// Carried from a person's own session, the fact holds on the fan-out's
// context for the same actor. It answers whether the role is the person's
// own and nothing more: RequirePersonSession, the gate of the acts only a
// person deciding may take, still refuses that context.
func TestCarryOwnSessionCarriesAPersonsOwnSession(t *testing.T) {
	own := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	actor, _ := AccessFromContext(own)
	if RoleIsOwnSession(fanOut(context.Background(), actor)) {
		t.Fatal("precondition: the fan-out's own context, carrying nothing, is taken for the person's session")
	}
	carried := fanOut(CarryOwnSession(context.Background(), own), actor)
	if !RoleIsOwnSession(carried) {
		t.Fatal("the stream's own session was not carried to the fan-out")
	}
	if _, err := RequirePersonSession(carried); err == nil {
		t.Fatal("a carried session was admitted as a person's own decision")
	}
	// A nil base is a background one.
	//nolint:staticcheck // the nil context is what is being tested.
	if !RoleIsOwnSession(fanOut(CarryOwnSession(nil, own), actor)) {
		t.Fatal("a nil base dropped the carried session")
	}
}

// IT NEVER MINTS. From anything that is not a person's own session, dst comes
// back unchanged, whatever actor is later put on it.
func TestCarryOwnSessionNeverMintsASession(t *testing.T) {
	own := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	actor, _ := AccessFromContext(own)
	assertion, err := ForwardedAuthorityForUser(actor, ForwardedClassPat, "", time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"sub": sessionPerson, "role": "developer"}
	for name, src := range map[string]context.Context{
		"no context":                        nil,
		"no actor":                          context.Background(),
		"a sign-in's actor with no sign-in": ContextWithAccess(context.Background(), actor),
		"a writer the server built over the person's own sign-in": ContextWithAccess(own, &AccessContext{UserId: sessionPerson, Role: RoleWriter}),
		"an actor built from the token's claims":                  ContextWithAccess(ContextWithClaims(context.Background(), claims), FallbackFromClaims(claims)),
		"a mesh receiver's actor":                                 forwardedSession(t, ForwardedClassUser, sessionPerson, "", time.Time{}),
		"a personal access token":                                 ownSessionContext(t, sessionPerson, RoleDeveloper, map[string]any{"pat_id": "v1:identity:identity:pat"}),
		"a forwarded personal access token":                       ContextWithForwardedAuthority(own, assertion),
		"a badge": ownSessionContext(t, sessionPerson, RoleDeveloper,
			map[string]any{"class": ForwardedClassBadge, "role_ceiling": string(RoleDeveloper)}),
		"inside a run":  common.ContextWithRun(own, common.RunContext{RunId: "v1:work:run:r"}),
		"delegated":     ContextWithDelegation(own, &DelegationContext{DelegationId: "v1:identity:delegation:d"}),
		"restored work": context.WithValue(own, restoredWorkKey{}, true),
		"borrowed":      ContextWithUserActor(own, sessionPerson),
	} {
		t.Run(name, func(t *testing.T) {
			if RoleIsOwnSession(src) {
				t.Fatal("precondition: the source is taken for the person's own session")
			}
			dst := context.Background()
			carried := CarryOwnSession(dst, src)
			if carried != dst {
				t.Fatal("dst did not come back unchanged")
			}
			srcActor, _ := AccessFromContext(src)
			for _, ac := range []*AccessContext{actor, srcActor} {
				if ac != nil && RoleIsOwnSession(fanOut(carried, ac)) {
					t.Fatal("a session was made that its source did not carry")
				}
			}
		})
	}
}

// What is carried is the source's actor itself, and only while nothing the
// later context gained makes it something other than the person's session.
func TestACarriedSessionHoldsOnlyForItsOwnActor(t *testing.T) {
	own := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	actor, _ := AccessFromContext(own)
	base := CarryOwnSession(context.Background(), own)
	copied := *actor
	rotated := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	rotatedActor, _ := AccessFromContext(rotated)
	for name, ctx := range map[string]context.Context{
		// A copy keeps the mark and the role, but is not the actor the
		// session resolved: the fan-out passes the stream's own pointer.
		"an equal copy of the actor": fanOut(base, &copied),
		// RotateAuth installs a new actor for the same person.
		"the actor a later sign-in resolved": fanOut(base, rotatedActor),
		"somebody else":                      fanOut(base, &AccessContext{UserId: "v1:identity:user:someone-else", Role: RoleDeveloper}),
		"a borrow of the person":             ContextWithUserActor(base, sessionPerson),
		"inside a run":                       common.ContextWithRun(fanOut(base, actor), common.RunContext{RunId: "v1:work:run:r"}),
		"delegated":                          ContextWithDelegation(fanOut(base, actor), &DelegationContext{DelegationId: "v1:identity:delegation:d"}),
		"restored work":                      context.WithValue(fanOut(base, actor), restoredWorkKey{}, true),
		// A context with a sign-in of its own is decided by it alone.
		"claims naming somebody else": ContextWithClaims(fanOut(base, actor), map[string]any{"sub": "v1:identity:user:someone-else"}),
		"a zero assertion":            ContextWithForwardedAuthority(fanOut(base, actor), ForwardedAuthority{}),
	} {
		if RoleIsOwnSession(ctx) {
			t.Errorf("%s: taken for the person's own session", name)
		}
	}
	if !RoleIsOwnSession(fanOut(base, actor)) {
		t.Fatal("control: the carried actor itself")
	}
	if !RoleIsOwnSession(fanOut(CarryOwnSession(context.Background(), rotated), rotatedActor)) {
		t.Fatal("control: the new actor, carried from its own session")
	}
}

// RoleIsFromSignIn reads the sign-in's mark off the actor alone: the actor
// LoadFromClaims built for a sign-in, or a copy whose UserId and Role were not
// changed. It says nothing about the call the actor is on.
func TestRoleIsFromSignInReadsTheActorAlone(t *testing.T) {
	own := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	actor, _ := AccessFromContext(own)
	kept, changed := *actor, *actor
	changed.Role = RoleWriter
	claims := map[string]any{"sub": sessionPerson, "role": "developer"}
	clamped, _ := AccessFromContext(ownSessionContext(t, sessionPerson, RoleDeveloper,
		map[string]any{"class": ForwardedClassBadge, "role_ceiling": string(RoleWriter)}))
	pat, _ := AccessFromContext(ownSessionContext(t, sessionPerson, RoleDeveloper, map[string]any{"pat_id": "v1:identity:identity:pat"}))
	forwarded, _ := AccessFromContext(forwardedSession(t, ForwardedClassUser, sessionPerson, "", time.Time{}))
	noRole, _ := AccessFromContext(ownSessionContext(t, sessionPerson, "", nil))
	for name, tc := range map[string]struct {
		ac   *AccessContext
		want bool
	}{
		"the sign-in's actor":                         {actor, true},
		"an unchanged copy":                           {&kept, true},
		"a personal access token's actor":             {pat, true},
		"a copy whose role was changed":               {&changed, false},
		"a badge clamped below the person's own role": {clamped, false},
		"an actor built from the token's claims":      {FallbackFromClaims(claims), false},
		"a mesh receiver's actor":                     {forwarded, false},
		"a literal":                                   {&AccessContext{UserId: sessionPerson, Role: RoleDeveloper}, false},
		"borrowed authority":                          {&AccessContext{UserId: sessionPerson, Role: RoleWriter, Unranked: true, RoleStandIn: true}, false},
		"a sign-in whose user row holds no role":      {noRole, false},
		"no actor":                                    {nil, false},
	} {
		if got := tc.ac.RoleIsFromSignIn(); got != tc.want {
			t.Errorf("%s: RoleIsFromSignIn() = %v, want %v", name, got, tc.want)
		}
	}
}
