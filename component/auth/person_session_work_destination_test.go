package auth

// A PERSON-ONLY ACT IS DONE FROM MEMQL OS.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A session for a deployable is the person's own sign-in, and everything
// personSession asks of it holds. But the acts RequirePersonSession gates are
// administration of the installation and of a person's own account -- placing
// people, exporting an account, moving rows between accounts, testing a role,
// a person's vendor keys, letting a browser into a sandbox -- and each of them
// reaches past the deployable the session is for: an export carries every
// destination's work, and a move changes the account of rows kept anywhere
// (review finding I8). A page served by a deployable is not where those are
// decided, so the gate refuses the session and says where to go.

import (
	"context"
	"strings"
	"testing"
	"time"
)

var sessionDestinations = []string{"site:canvas:production", "site:canvas:sandbox"}

// deployableSignIn is the claims of a person's own sign-in for a deployable.
func deployableSignIn(destination string) map[string]any {
	return map[string]any{"sub": sessionPerson, "role": "owner", "work_scope": destination}
}

func TestRequirePersonSessionRefusesADeployablesSession(t *testing.T) {
	for _, destination := range sessionDestinations {
		stream := ownSessionContext(t, sessionPerson, RoleOwner, map[string]any{"work_scope": destination})
		streamActor, _ := AccessFromContext(stream)
		if streamActor == nil || streamActor.WorkScope != destination {
			t.Fatalf("the fixture's session stands in %+v, so the refusals below would prove nothing", streamActor)
		}
		if _, why := personSession(stream); why != "" {
			t.Fatalf("the fixture is not a person's own session (%s), so the refusals below would prove nothing", why)
		}

		// A mesh receiver binds the caller's assertion, which says where the
		// caller acts.
		assertion, err := ForwardedAuthorityForUser(streamActor, ForwardedClassUser, "", time.Time{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		verified, err := VerifyForwardedAuthority(assertion, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		forwarded := BindForwardedContext(context.Background(), assertion.Principal().Claims, verified, assertion)
		// The claims a receiver rebuilds carry no destination, so once server
		// code there stands the actor in MemQL OS only the assertion says it.
		forwardedInOS := *verified
		forwardedInOS.WorkScope = ""
		forwardedMovedToOS := ContextWithAccessAsGiven(forwarded, &forwardedInOS)

		// Server code that stood the same person's actor somewhere else over
		// the sign-in: the sign-in still says which session is asking.
		inOS := *streamActor
		inOS.WorkScope = ""
		movedToOS := ContextWithAccessAsGiven(stream, &inOS)
		movedToDeployable := ContextWithAccessAsGiven(session("", nil),
			&AccessContext{UserId: sessionPerson, Role: RoleOwner, WorkScope: destination})

		claims := deployableSignIn(destination)
		for name, ctx := range map[string]context.Context{
			"as a stream resolves it":                                 stream,
			"as an HTTP route resolves it":                            ContextWithAccess(ContextWithClaims(context.Background(), claims), FallbackFromClaims(claims)),
			"forwarded to another node":                               forwarded,
			"forwarded, then its actor stood in MemQL OS":             forwardedMovedToOS,
			"its actor stood in MemQL OS":                             movedToOS,
			"a MemQL OS sign-in whose actor stands in the deployable": movedToDeployable,
		} {
			t.Run(destination+"/"+name, func(t *testing.T) {
				id, err := RequirePersonSession(ctx)
				if err == nil || id != "" || !IsPersonSessionRequired(err) {
					t.Fatalf("id=%q err=%v, want the person-session refusal", id, err)
				}
				if !strings.Contains(err.Error(), "MemQL OS") {
					t.Fatalf("refusal = %v, want it to say where the act is done", err)
				}
			})
		}
	}
}

// THE SAME PERSON IN MEMQL OS IS UNCHANGED, on each of the three ways a
// request arrives.
func TestRequirePersonSessionStillAdmitsAMemQLOSSession(t *testing.T) {
	stream := ownSessionContext(t, sessionPerson, RoleOwner, nil)
	claims := map[string]any{"sub": sessionPerson, "role": "owner"}
	for name, ctx := range map[string]context.Context{
		"as a stream resolves it":      stream,
		"as an HTTP route resolves it": ContextWithAccess(ContextWithClaims(context.Background(), claims), FallbackFromClaims(claims)),
		"forwarded to another node":    forwardedSession(t, ForwardedClassUser, sessionPerson, "", time.Time{}),
	} {
		if id, err := RequirePersonSession(ctx); err != nil || id != sessionPerson {
			t.Errorf("%s: id=%q err=%v, want the person admitted", name, id, err)
		}
	}
}

// WHOSE ROLE IT IS DOES NOT CHANGE. The refusal is RequirePersonSession's
// alone: a deployable's session is still the person's own sign-in, so the role
// on it is still the one that sign-in read, and the client boundary's judged
// test (RoleIsOwnSession) answers it from the context as before, with no read
// of the stored role.
func TestADeployablesSessionStillCarriesThePersonsOwnRole(t *testing.T) {
	for _, destination := range sessionDestinations {
		ctx := ownSessionContext(t, sessionPerson, RoleDeveloper, map[string]any{"work_scope": destination})
		if !RoleIsOwnSession(ctx) {
			t.Errorf("%s: the role on a deployable's session is not taken for the person's own", destination)
		}
	}
}

// EVERY OTHER REFUSAL KEEPS ITS OWN REASON: what is wrong with a machine
// credential, a run or a borrow is that it is not a person deciding, wherever
// it stands, and a reader told to go to MemQL OS would be sent the wrong way.
func TestWhoIsAskingIsRefusedBeforeWhereTheyAsk(t *testing.T) {
	const destination = "site:canvas:production"
	inDeployable := func(ctx context.Context) context.Context {
		ac, _ := AccessFromContext(ctx)
		there := *ac
		there.WorkScope = destination
		return ContextWithAccessAsGiven(ctx, &there)
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"an app session":           {inDeployable(session(ForwardedClassAppSession, map[string]any{"work_scope": destination})), "machine credential"},
		"a personal access token":  {inDeployable(session("", map[string]any{"pat_id": "p1", "work_scope": destination})), "personal access token"},
		"a borrow":                 {inDeployable(ContextWithUserActor(context.Background(), sessionPerson)), "cluster acting"},
		"a sweep standing there":   {ContextWithAccess(context.Background(), &AccessContext{UserId: "system:automation:sweep", Role: RoleReader, Synthetic: true, Unranked: true, WorkScope: destination}), "cluster acting"},
		"nobody with a sign-in on": {ContextWithClaims(context.Background(), deployableSignIn(destination)), "no signed-in person"},
	} {
		_, err := RequirePersonSession(tc.ctx)
		if err == nil || !IsPersonSessionRequired(err) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: refusal = %v, want its own reason (%q)", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "MemQL OS") {
			t.Errorf("%s: refusal = %v, sends the reader to MemQL OS for something that is not about where they are", name, err)
		}
	}
}

func TestPersonSessionForAccountBindingAdmitsDeployableSessions(t *testing.T) {
	for _, destination := range sessionDestinations {
		ctx := ownSessionContext(t, sessionPerson, RoleOwner, map[string]any{"work_scope": destination})
		id, err := PersonSessionForAccountBinding(ctx)
		if err != nil || id != sessionPerson {
			t.Errorf("%s: id=%q err=%v, want the deployable session admitted for binding", destination, id, err)
		}
		if _, err := RequirePersonSession(ctx); err == nil {
			t.Errorf("%s: RequirePersonSession admitted a deployable session for administration", destination)
		}
	}
}
