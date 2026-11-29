package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/core/common"
)

const sessionPerson = "v1:identity:user:6b0f4c3e-2a51-4a8e-9b0c-8f2d0e7a1c55"

// session is a person's own signed-in browser session as the stream resolves it:
// the verified claims and the access context, naming the same person.
func session(class string, extra map[string]any) context.Context {
	claims := map[string]any{"sub": sessionPerson, "role": "owner"}
	if class != "" {
		claims["class"] = class
	}
	for k, v := range extra {
		claims[k] = v
	}
	ctx := ContextWithClaims(context.Background(), claims)
	return ContextWithAccess(ctx, &AccessContext{UserId: sessionPerson, Role: RoleOwner})
}

// A person's own session passes, and the gate answers who they are. A user token
// the identity service issues carries no class claim at all, which the verifier
// reads as a user's, so both spellings pass.
func TestRequirePersonSessionAdmitsAPersonsOwnSession(t *testing.T) {
	for _, class := range []string{"", "user"} {
		id, err := RequirePersonSession(session(class, nil))
		if err != nil {
			t.Fatalf("class %q: a person's own session was refused: %v", class, err)
		}
		if id != sessionPerson {
			t.Fatalf("class %q: answered %q, want %q", class, id, sessionPerson)
		}
	}
}

// Everything that is not a person's own session is refused with the one code,
// before any handler can read or write a row for it.
func TestRequirePersonSessionRefusesEverythingElse(t *testing.T) {
	withAccess := func(ac *AccessContext, claims map[string]any) context.Context {
		ctx := context.Background()
		if claims != nil {
			ctx = ContextWithClaims(ctx, claims)
		}
		return ContextWithAccess(ctx, ac)
	}
	cases := map[string]context.Context{
		"no access context":    context.Background(),
		"nil context":          nil,
		"claims but no access": ContextWithClaims(context.Background(), map[string]any{"sub": sessionPerson}),
		"access but no claims": withAccess(&AccessContext{UserId: sessionPerson, Role: RoleOwner}, nil),
		"claims for somebody else": withAccess(&AccessContext{UserId: sessionPerson, Role: RoleOwner},
			map[string]any{"sub": "v1:identity:user:someone-else"}),
		"anonymous":        ContextWithAnonymousActor(context.Background()),
		"system actor":     ContextWithSystemActor(context.Background(), "edge"),
		"maintenance":      withAccess(MaintenanceActor(AutomationOriginEngine, "auditEventRetentionSweep"), map[string]any{"sub": MaintenanceActor(AutomationOriginEngine, "auditEventRetentionSweep").UserId}),
		"borrowed":         ContextWithUserActor(context.Background(), sessionPerson),
		"connector":        ContextWithConnectorActor(context.Background(), "shopify"),
		"synthetic person": withAccess(&AccessContext{UserId: sessionPerson, Role: RoleOwner, Synthetic: true}, map[string]any{"sub": sessionPerson}),
		"unranked person":  withAccess(&AccessContext{UserId: sessionPerson, Role: RoleOwner, Unranked: true}, map[string]any{"sub": sessionPerson}),
		// The operator credential resolves to an owner with no Synthetic flag, so
		// only its subject says it is nobody.
		"operator credential": withAccess(&AccessContext{UserId: "cluster:operator", Role: RoleOwner},
			map[string]any{"sub": "cluster:operator", "role": "owner"}),
		// The no-auth troubleshooting shim admits every stream as this owner.
		"local-dev owner": withAccess(&AccessContext{UserId: LocalDevSubject, Role: RoleOwner},
			map[string]any{"sub": LocalDevSubject, "role": "owner"}),
		"forwarded local-dev":   session("", map[string]any{forwardedClaimLocalDev: "1"}),
		"service account":       session(ForwardedClassServiceAccount, nil),
		"app session":           session(ForwardedClassAppSession, nil),
		"worker token":          session(ForwardedClassWorkerToken, nil),
		"node":                  session(ForwardedClassNode, nil),
		"role test":             session(RoleTestClass, nil),
		"malformed class":       session("", map[string]any{"class": 7}),
		"unknown class":         session("tomorrow", nil),
		"personal access token": session("", map[string]any{"pat_id": "v1:identity:identity:pat"}),
		"delegated":             ContextWithDelegation(session("", nil), &DelegationContext{DelegationId: "v1:identity:delegation:d"}),
		"inside a run":          common.ContextWithRun(session("", nil), common.RunContext{RunId: "v1:work:run:r"}),
	}
	for name, ctx := range cases {
		t.Run(name, func(t *testing.T) {
			id, err := RequirePersonSession(ctx)
			if err == nil {
				t.Fatalf("admitted as %q", id)
			}
			if id != "" {
				t.Fatalf("a refusal answered an id: %q", id)
			}
			if !strings.HasPrefix(err.Error(), PersonSessionRequired+":") {
				t.Fatalf("refusal does not begin with the code: %v", err)
			}
			if !IsPersonSessionRequired(err) {
				t.Fatalf("IsPersonSessionRequired did not recognise its own refusal: %v", err)
			}
		})
	}
}

// forwardedSession is a person's request as a mesh receiver binds it: the
// claims rebuilt from the assertion carry no class, no pat_id and no
// delegation, so only the assertion itself says what credential it came from.
func forwardedSession(t *testing.T, class string, subject string, ceiling Role, expires time.Time) context.Context {
	t.Helper()
	ac := &AccessContext{UserId: subject, Role: RoleDeveloper}
	if class == RoleTestClass {
		ac.RoleTestSessionID = "session"
	}
	if ceiling != "" {
		ac.Role = ceiling
	}
	a, err := ForwardedAuthorityForUser(ac, class, ceiling, expires, time.Now())
	if err != nil {
		t.Fatalf("class %q: %v", class, err)
	}
	verified, err := VerifyForwardedAuthority(a, time.Now())
	if err != nil {
		t.Fatalf("class %q: %v", class, err)
	}
	return BindForwardedContext(context.Background(), a.Principal().Claims, verified, a)
}

// A forwarded hop is admitted only when the assertion says a user's session:
// the credential class travels on the assertion and nowhere else.
func TestRequirePersonSessionReadsTheForwardedAssertion(t *testing.T) {
	soon := time.Now().Add(time.Minute)
	id, err := RequirePersonSession(forwardedSession(t, ForwardedClassUser, sessionPerson, "", time.Time{}))
	if err != nil || id != sessionPerson {
		t.Fatalf("a person's forwarded session: id=%q err=%v", id, err)
	}
	persona := "v1:identity:user:" + RoleTestUserPrefix + "p"
	refused := map[string]context.Context{
		"pat":         forwardedSession(t, ForwardedClassPat, sessionPerson, "", time.Time{}),
		"app session": forwardedSession(t, ForwardedClassAppSession, sessionPerson, "", soon),
		"badge":       forwardedSession(t, ForwardedClassBadge, sessionPerson, RoleReader, soon),
		"role test":   forwardedSession(t, RoleTestClass, persona, "", soon),
		// What a refused binding leaves on the context (component/grpc
		// work_authority.go): an assertion present but zero.
		"zero assertion": ContextWithForwardedAuthority(session("", nil), ForwardedAuthority{}),
	}
	resolver := NewIdentityResolver(QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(RoleOwner)}, nil
	}), nil)
	persisted, err := ContextWithPersistedOwner(context.Background(), sessionPerson,
		map[string]any{"roleCeiling": string(RoleOwner), "credentialClass": ForwardedClassPat}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	refused["persisted pat"] = persisted
	ungranted, err := ContextWithPersistedOwner(context.Background(), sessionPerson, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	refused["persisted with no grant"] = ungranted
	for name, ctx := range refused {
		t.Run(name, func(t *testing.T) {
			id, err := RequirePersonSession(ctx)
			if err == nil || id != "" || !IsPersonSessionRequired(err) {
				t.Fatalf("id=%q err=%v", id, err)
			}
		})
	}
}

// A badge is a person signed in under a ceiling, not a machine, and the
// refusal says so.
func TestRequirePersonSessionNamesABadgeAsABadge(t *testing.T) {
	_, err := RequirePersonSession(session(ForwardedClassBadge, nil))
	if err == nil || strings.Contains(err.Error(), "machine") || !strings.Contains(err.Error(), "badge") {
		t.Fatalf("badge refusal = %v", err)
	}
	_, err = RequirePersonSession(forwardedSession(t, ForwardedClassBadge, sessionPerson, RoleReader, time.Now().Add(time.Minute)))
	if err == nil || !strings.Contains(err.Error(), "badge") {
		t.Fatalf("forwarded badge refusal = %v", err)
	}
}

// The ids are compared as they are: a subject or a user id with stray
// whitespace is not a person's own session trimmed into one.
func TestRequirePersonSessionComparesIdsExactly(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"padded subject": ContextWithAccess(ContextWithClaims(context.Background(), map[string]any{"sub": " " + sessionPerson}),
			&AccessContext{UserId: sessionPerson, Role: RoleOwner}),
		"padded user id": ContextWithAccess(ContextWithClaims(context.Background(), map[string]any{"sub": sessionPerson + " "}),
			&AccessContext{UserId: sessionPerson + " ", Role: RoleOwner}),
	} {
		if id, err := RequirePersonSession(ctx); err == nil {
			t.Errorf("%s: admitted as %q", name, id)
		}
	}
}

// Work restored from a persisted owner is carried on for a person later, not
// opened by them, so it is refused whatever class its recorded grant names.
// A person's own sessions, direct and forwarded, still pass beside it.
func TestRequirePersonSessionRefusesRestoredWork(t *testing.T) {
	resolver := NewIdentityResolver(QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(RoleOwner)}, nil
	}), nil)
	restored, err := ContextWithPersistedOwner(context.Background(), sessionPerson,
		map[string]any{"roleCeiling": string(RoleOwner), "credentialClass": ForwardedClassUser}, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if !restoredWork(restored) {
		t.Fatal("ContextWithPersistedOwner did not mark its context")
	}
	_, err = RequirePersonSession(restored)
	if err == nil || !strings.Contains(err.Error(), "work continued") {
		t.Fatalf("restored work with a user grant: err=%v", err)
	}
	for name, ctx := range map[string]context.Context{
		"direct":    session("", nil),
		"forwarded": forwardedSession(t, ForwardedClassUser, sessionPerson, "", time.Time{}),
	} {
		if restoredWork(ctx) {
			t.Errorf("%s: marked as restored work", name)
		}
		if id, err := RequirePersonSession(ctx); err != nil || id != sessionPerson {
			t.Errorf("%s: id=%q err=%v", name, id, err)
		}
	}
}

// ServerMadeClusterOwner knows the two cluster owners the server itself makes
// by what the server stamps on them, and nobody by a role a token claims.
func TestServerMadeClusterOwnerReadsOnlyWhatTheServerStamps(t *testing.T) {
	withAccess := func(id string, claims map[string]any) context.Context {
		ctx := context.Background()
		if claims != nil {
			ctx = ContextWithClaims(ctx, claims)
		}
		return ContextWithAccess(ctx, &AccessContext{UserId: id, Role: RoleOwner})
	}
	made := map[string]struct {
		ctx context.Context
		id  string
	}{
		"the local-dev shim":        {withAccess(LocalDevSubject, map[string]any{"sub": LocalDevSubject, "role": "owner"}), LocalDevSubject},
		"a forwarded local-dev hop": {withAccess(LocalDevSubject, map[string]any{"sub": LocalDevSubject, forwardedClaimLocalDev: "1"}), LocalDevSubject},
		"the operator credential": {withAccess(OperatorSubject, map[string]any{"sub": OperatorSubject, "role": "owner",
			OperatorClaimKey: map[string]any{"source": "operator_key"}}), OperatorSubject},
	}
	for name, tc := range made {
		if !ServerMadeClusterOwner(tc.ctx, tc.id) {
			t.Fatalf("%s: not recognised", name)
		}
	}
	notMade := map[string]struct {
		ctx context.Context
		id  string
	}{
		"a person whose token claims owner":        {session("", nil), sessionPerson},
		"the operator subject with no marker":      {withAccess(OperatorSubject, map[string]any{"sub": OperatorSubject, "role": "owner"}), OperatorSubject},
		"the marker on somebody else":              {withAccess(sessionPerson, map[string]any{"sub": sessionPerson, OperatorClaimKey: map[string]any{}}), sessionPerson},
		"a shim context asked about somebody else": {withAccess(LocalDevSubject, map[string]any{"sub": LocalDevSubject}), sessionPerson},
		"no access context":                        {ContextWithClaims(context.Background(), map[string]any{"sub": LocalDevSubject}), LocalDevSubject},
	}
	for name, tc := range notMade {
		if ServerMadeClusterOwner(tc.ctx, tc.id) {
			t.Fatalf("%s: recognised as a server-made owner", name)
		}
	}
}

// The claim alone recognises the forwarded no-auth shim: the subject here is a
// person's, and only the marker a peer node sets says otherwise
// (isLocalDevShim's second branch).
func TestServerMadeClusterOwnerRecognisesTheForwardedLocalDevClaimAlone(t *testing.T) {
	ctx := ContextWithClaims(context.Background(), map[string]any{"sub": sessionPerson, forwardedClaimLocalDev: "1"})
	ctx = ContextWithAccess(ctx, &AccessContext{UserId: sessionPerson, Role: RoleOwner})
	if !ServerMadeClusterOwner(ctx, sessionPerson) {
		t.Fatal("a forwarded context with the local-dev claim and a non-local-dev subject was not recognised")
	}
}

// ownSessionContext is a person's own signed-in session the way the stream
// builds one (component/grpc server.go, ensureAccess). It puts the verified
// sign-in's claims and TokenInfo on the context, and the actor
// IdentityResolver.LoadFromClaims resolves from them, here from a stub user
// row holding role. extra is merged into the claims (a class, a pat_id) for a
// call that is signed in but is not the person's own session.
//
// A BARE AccessContext IS NOT AN OWN SESSION ANY MORE, whatever claims sit
// beside it. Only LoadFromClaims records the role a sign-in resolved, so
// RoleIsOwnSession is false for an actor built any other way, session()
// above included. The client boundary (component/memql) then judges the
// person by their STORED role, counting the actor's own role only when that
// is an operator's and no stand-in.
func ownSessionContext(t *testing.T, id string, role Role, extra map[string]any) context.Context {
	t.Helper()
	claims := map[string]any{"sub": id}
	for k, v := range extra {
		claims[k] = v
	}
	ac, err := NewIdentityResolver(&stubRunner{role: string(role)}, nil).LoadFromClaims(context.Background(), claims)
	if err != nil {
		t.Fatalf("LoadFromClaims: %v", err)
	}
	ctx := ContextWithClaims(context.Background(), claims)
	ctx = ContextWithToken(ctx, BuildTokenInfo(claims))
	return ContextWithAccess(ctx, ac)
}

// Only the actor LoadFromClaims built for a person's own sign-in carries the
// role that sign-in resolved, so it is the only actor whose role
// RoleIsOwnSession calls the person's own. Every other actor the server puts
// on a context for the same person, over the same sign-in, is answered false.
// Whoever asks then reads the person's stored role.
func TestRoleIsOwnSessionAdmitsOnlyTheActorItsSignInResolved(t *testing.T) {
	own := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	for name, ctx := range map[string]context.Context{
		"a person's own session":        own,
		"a user token naming its class": ownSessionContext(t, sessionPerson, RoleDeveloper, map[string]any{"class": "user"}),
		"a client's own person":         ownSessionContext(t, sessionPerson, Role("viewer"), nil),
	} {
		if !RoleIsOwnSession(ctx) {
			t.Errorf("%s: not taken for the person's own session", name)
		}
	}

	ownActor, _ := AccessFromContext(own)
	assertion, err := ForwardedAuthorityForUser(ownActor, ForwardedClassUser, "", time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// A value copy keeps the sign-in's role. Unchanged, it is still the
	// person's own; with its Role changed, it is not.
	kept, changed := *ownActor, *ownActor
	changed.Role = RoleWriter
	if !RoleIsOwnSession(ContextWithAccess(own, &kept)) {
		t.Error("a copy of the sign-in's actor that keeps its role was not taken for the person's own session")
	}
	// The mark records whom the sign-in resolved as well as the role, compared
	// bare. A copy that spells the same person without the canonical prefix,
	// over a sign-in naming them that way, is still that person's.
	bare := strings.TrimPrefix(sessionPerson, "v1:identity:user:")
	respelled := *ownActor
	respelled.UserId = bare
	if !RoleIsOwnSession(ContextWithAccess(ContextWithClaims(context.Background(), map[string]any{"sub": bare}), &respelled)) {
		t.Error("a copy of the sign-in's actor that spells the same person bare was not taken for the person's own session")
	}
	// A copy moved to somebody else, over a sign-in naming them, passes every
	// session check and holds the role its sign-in resolved. Only the subject
	// recorded beside the role refuses it.
	const someoneElse = "v1:identity:user:someone-else"
	moved := *ownActor
	moved.UserId = someoneElse
	movedCtx := ContextWithAccess(ContextWithClaims(context.Background(), map[string]any{"sub": someoneElse}), &moved)
	if _, err := RequirePersonSession(movedCtx); err != nil {
		t.Fatalf("RequirePersonSession refused the moved copy (%v), so the case shows nothing about the subject", err)
	}
	claims := map[string]any{"sub": sessionPerson, "role": "developer"}
	notTheirs := map[string]context.Context{
		// The durable authoring writes (component/memql
		// authoring_promote_durable.go and its siblings, reached from
		// component/grpc authoring_handlers.go with the caller as the owner).
		"a writer the server built over the person's own sign-in": ContextWithAccess(own, &AccessContext{UserId: sessionPerson, Role: RoleWriter}),
		// The execute path puts the stream's own assertion on the context too
		// (component/grpc work_authority.go). Its role is not compared.
		"the same with the stream's user assertion on it": ContextWithAccess(ContextWithForwardedAuthority(own, assertion), &AccessContext{UserId: sessionPerson, Role: RoleWriter}),
		// A literal is never the sign-in's actor, whatever role it holds.
		"a literal holding the person's own role": ContextWithAccess(own, &AccessContext{UserId: sessionPerson, Role: RoleDeveloper}),
		// app/procedure_dispatch.go replaces ContextWithUserActor's stand-in
		// with a plain actor, under claims that look like a sign-in.
		"a procedure replay": ContextWithAccess(ContextWithUserActor(context.Background(), sessionPerson), &AccessContext{UserId: sessionPerson}),
	}
	for name, ctx := range notTheirs {
		// RequirePersonSession admits each of these, which is why it cannot
		// answer whether the role on the actor is the person's own.
		if _, err := RequirePersonSession(ctx); err != nil {
			t.Errorf("%s: RequirePersonSession refused it (%v), so the case shows nothing about RoleIsOwnSession", name, err)
		}
	}
	for name, ctx := range map[string]context.Context{
		// Its role is the token's claim, not a user row's: every authenticated
		// HTTP route, and the first sign-in racing the user row.
		"an actor built from the token's claims": ContextWithAccess(ContextWithClaims(context.Background(), claims), FallbackFromClaims(claims)),
		// Built from the origin node's actor, which may itself have been a
		// writer the server built there.
		"a mesh receiver's actor":                              forwardedSession(t, ForwardedClassUser, sessionPerson, "", time.Time{}),
		"a copy of the sign-in's actor whose role was changed": ContextWithAccess(own, &changed),
		"a copy of the sign-in's actor moved to somebody else": movedCtx,
		"a person whose user row holds no role":                ownSessionContext(t, sessionPerson, "", nil),
	} {
		notTheirs[name] = ctx
	}
	for name, ctx := range notTheirs {
		if RoleIsOwnSession(ctx) {
			t.Errorf("%s: taken for the person's own session", name)
		}
	}
}

// The sign-in's actor is not enough on its own. RoleIsOwnSession asks
// RequirePersonSession's checks, the one implementation both share, so every
// call RequirePersonSession refuses is not an own session, even when its
// actor is the one LoadFromClaims built and still holds the role it resolved.
func TestRoleIsOwnSessionSharesRequirePersonSessionsChecks(t *testing.T) {
	signedIn := func(extra map[string]any) context.Context {
		return ownSessionContext(t, sessionPerson, RoleDeveloper, extra)
	}
	own := signedIn(nil)
	if !RoleIsOwnSession(own) {
		t.Fatal("a person's own session was not taken for one")
	}
	ownActor, _ := AccessFromContext(own)
	unranked, standIn := *ownActor, *ownActor
	unranked.Unranked = true
	standIn.RoleStandIn = true
	pat, err := ForwardedAuthorityForUser(ownActor, ForwardedClassPat, "", time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]context.Context{
		"a personal access token": signedIn(map[string]any{"pat_id": "v1:identity:identity:pat"}),
		"an app session":          signedIn(map[string]any{"class": ForwardedClassAppSession}),
		// Its ceiling is the person's own role, so the actor holds the role
		// its sign-in resolved. Only the class refuses it.
		"a badge whose ceiling is the person's role": signedIn(map[string]any{"class": ForwardedClassBadge, "role_ceiling": string(RoleDeveloper)}),
		"a role-test persona": ownSessionContext(t, "v1:identity:user:"+RoleTestUserPrefix+"p", Role("viewer"),
			map[string]any{"class": RoleTestClass, "role_test_session": "session"}),
		"delegated":                         ContextWithDelegation(own, &DelegationContext{DelegationId: "v1:identity:delegation:d"}),
		"inside a run":                      common.ContextWithRun(own, common.RunContext{RunId: "v1:work:run:r"}),
		"restored work":                     context.WithValue(own, restoredWorkKey{}, true),
		"a zero assertion":                  ContextWithForwardedAuthority(own, ForwardedAuthority{}),
		"a forwarded personal access token": ContextWithForwardedAuthority(own, pat),
		"claims naming somebody else": ContextWithAccess(ContextWithClaims(context.Background(),
			map[string]any{"sub": "v1:identity:user:someone-else"}), ownActor),
		"no sign-in on the context": ContextWithAccess(context.Background(), ownActor),
		"unranked":                  ContextWithAccess(own, &unranked),
		"a stand-in":                ContextWithAccess(own, &standIn),
	}
	for name, ctx := range cases {
		t.Run(name, func(t *testing.T) {
			if ac, _ := AccessFromContext(ctx); ac == nil || ac.signIn.role == "" || ac.signIn.role != ac.Role || bareUserId(ac.signIn.subject) != bareUserId(ac.UserId) {
				t.Fatal("the actor does not hold the role its sign-in resolved, so the case does not isolate the shared checks")
			}
			if _, err := RequirePersonSession(ctx); err == nil {
				t.Fatal("RequirePersonSession admitted it")
			}
			if RoleIsOwnSession(ctx) {
				t.Fatal("taken for the person's own session")
			}
		})
	}
}

// The execute path's shape (component/grpc server.go handleExecuteQuery and
// work_authority.go bindQueryAuthority). It puts the stream's own user
// assertion and the execution-authority stamp on a person's own session, and
// server code beneath the request stamps internal origin. None of the three
// makes the session any less the person's own.
func TestRoleIsOwnSessionKeepsTheExecutePathsSession(t *testing.T) {
	own := ownSessionContext(t, sessionPerson, RoleDeveloper, nil)
	ownActor, _ := AccessFromContext(own)
	assertion, err := ForwardedAuthorityForUser(ownActor, ForwardedClassUser, "", time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithForwardedAuthority(own, assertion)
	ctx = ContextWithExecutionAuthority(ctx, assertion, nil)
	ctx = ContextWithInternalOrigin(ctx)
	if id, err := RequirePersonSession(ctx); err != nil || id != sessionPerson {
		t.Fatalf("RequirePersonSession: id=%q err=%v", id, err)
	}
	if !RoleIsOwnSession(ctx) {
		t.Fatal("the execute path's own session was not taken for the person's own session")
	}
}
