package auth

import (
	"context"
	"testing"
	"time"
)

// work_destination_actor_test.go -- an actor rebuilt for the person who is
// signed in keeps the destination their session acts in.
//
// A session for a deployable reads and writes that deployable's Work and no
// other. The destination rides on the actor (AccessContext.WorkScope), and
// server code replaces the actor all the time: the tools endpoint builds one
// from the token's subject and role, the durable authoring writes put
// `&AccessContext{UserId: owner, Role: RoleWriter}` on the caller's stream.
// Every one of those used to produce an actor with no destination, which is
// MemQL OS: the person's deployable session then read and wrote their MemQL
// OS work. These hold the rule that closed the class, and the three things
// it must not do.

const (
	destinationPerson     = "v1:identity:user:dana"
	destinationPersonBare = "dana"
	destinationStudio     = "site:studio:production"
)

// signedInAt is the context a verified sign-in leaves before any handler has
// built an actor: the token's claims, and nothing else. The tools endpoint's
// middleware leaves exactly this.
func signedInAt(sub, scope string) context.Context {
	claims := map[string]any{"sub": sub, "role": "writer"}
	if scope != "" {
		claims["work_scope"] = scope
	}
	return ContextWithClaims(context.Background(), claims)
}

func destinationOf(t *testing.T, ctx context.Context) string {
	t.Helper()
	ac, ok := AccessFromContext(ctx)
	if !ok {
		t.Fatal("no actor on the context")
	}
	return ac.WorkScope
}

func TestAnActorRebuiltForTheSignedInPersonKeepsTheirDestination(t *testing.T) {
	t.Run("built from the subject and the role on a verified sign-in", func(t *testing.T) {
		for _, tc := range []struct{ name, sub, actor string }{
			{"the same spelling", destinationPerson, destinationPerson},
			{"the token says the canonical id and the code the bare one", destinationPerson, destinationPersonBare},
			{"the token says the bare id and the code the canonical one", destinationPersonBare, destinationPerson},
		} {
			built := &AccessContext{UserId: tc.actor, Role: RoleWriter}
			ctx := ContextWithAccess(signedInAt(tc.sub, destinationStudio), built)
			if got := destinationOf(t, ctx); got != destinationStudio {
				t.Fatalf("%s: the actor acts in %q, want %q: it would read the person's MemQL OS work", tc.name, got, destinationStudio)
			}
			if built.WorkScope != "" {
				t.Fatalf("%s: the caller's own struct was changed to %q; a struct shared between requests would carry one request's destination into the next", tc.name, built.WorkScope)
			}
			installed, _ := AccessFromContext(ctx)
			if installed.UserId != tc.actor || installed.Role != RoleWriter {
				t.Fatalf("%s: the installed actor is %+v, want everything but the destination as it was built", tc.name, installed)
			}
		}
	})

	t.Run("replacing the actor the person already has on the context", func(t *testing.T) {
		ctx := ContextWithAccess(context.Background(), &AccessContext{UserId: destinationPerson, Role: RoleAdmin, WorkScope: destinationStudio})
		ctx = ContextWithAccess(ctx, &AccessContext{UserId: destinationPersonBare, Role: RoleWriter})
		if got := destinationOf(t, ctx); got != destinationStudio {
			t.Fatalf("the replacing actor acts in %q, want %q", got, destinationStudio)
		}
	})

	t.Run("after server code borrowed the person, whose claims are then synthetic", func(t *testing.T) {
		ctx := ContextWithAccess(signedInAt(destinationPerson, destinationStudio), &AccessContext{UserId: destinationPerson, Role: RoleAdmin})
		ctx = ContextWithUserActor(ctx, destinationPerson)
		if claims, _ := ClaimsFromContext(ctx); claims["work_scope"] != nil {
			t.Fatalf("the borrow's claims carry a destination (%v); this case no longer shows what it is for", claims["work_scope"])
		}
		ctx = ContextWithAccess(ctx, &AccessContext{UserId: destinationPerson, Role: RoleWriter})
		if got := destinationOf(t, ctx); got != destinationStudio {
			t.Fatalf("an actor rebuilt inside the borrow acts in %q, want %q", got, destinationStudio)
		}
	})

	t.Run("the actor on the context decides before the sign-in does", func(t *testing.T) {
		// A different principal stands on the context (the cluster acting for
		// itself); the person's verified sign-in is still what the request
		// carries, so their rebuilt actor is still theirs.
		ctx := ContextWithAccess(signedInAt(destinationPerson, destinationStudio), &AccessContext{UserId: "system:sweep", Role: RoleOwner, Synthetic: true})
		ctx = ContextWithAccess(ctx, &AccessContext{UserId: destinationPerson, Role: RoleWriter})
		if got := destinationOf(t, ctx); got != destinationStudio {
			t.Fatalf("the person's actor behind a system actor acts in %q, want %q", got, destinationStudio)
		}
	})
}

// What the rule must not do. Each of these was a way a broader rule (inherit
// whatever the context had) would have been wrong.
func TestTheDestinationRuleLeavesEveryOtherActorAsItWasBuilt(t *testing.T) {
	deployable := ContextWithAccess(signedInAt(destinationPerson, destinationStudio),
		&AccessContext{UserId: destinationPerson, Role: RoleAdmin})

	t.Run("somebody else", func(t *testing.T) {
		for _, other := range []*AccessContext{
			{UserId: "v1:identity:user:erin", Role: RoleWriter},
			{UserId: "system:work:run-authority", Role: RoleOwner, Synthetic: true, Unranked: true},
			{UserId: "", Role: RoleReader},
		} {
			ctx := ContextWithAccess(deployable, other)
			installed, _ := AccessFromContext(ctx)
			if installed != other {
				t.Fatalf("%q: a different struct was installed; only the signed-in person's own actor is ever copied", other.UserId)
			}
			if installed.WorkScope != "" {
				t.Fatalf("%q was given the destination %q of a session that is not theirs", other.UserId, installed.WorkScope)
			}
		}
	})

	t.Run("nobody", func(t *testing.T) {
		// An actor with no id is nobody, whatever the context says. Claims
		// with a destination and no subject cannot come from the verifier;
		// that they would otherwise match "no id" is why this is held.
		for _, ctx := range []context.Context{
			ContextWithClaims(context.Background(), map[string]any{"work_scope": destinationStudio}),
			ContextWithAccessAsGiven(context.Background(), &AccessContext{WorkScope: destinationStudio}),
		} {
			if got := destinationOf(t, ContextWithAccess(ctx, &AccessContext{Role: RoleReader})); got != "" {
				t.Fatalf("an actor with no id was given the destination %q", got)
			}
		}
	})

	t.Run("an actor that names its own destination", func(t *testing.T) {
		named := &AccessContext{UserId: destinationPerson, Role: RoleWriter, WorkScope: "site:studio:sandbox"}
		ctx := ContextWithAccess(deployable, named)
		if installed, _ := AccessFromContext(ctx); installed != named || installed.WorkScope != "site:studio:sandbox" {
			t.Fatalf("installed %+v, want the actor exactly as it was built", installed)
		}
	})

	t.Run("a MemQL OS session", func(t *testing.T) {
		built := &AccessContext{UserId: destinationPerson, Role: RoleWriter}
		ctx := ContextWithAccess(signedInAt(destinationPerson, ""), built)
		if installed, _ := AccessFromContext(ctx); installed != built || installed.WorkScope != "" {
			t.Fatalf("installed %+v, want the same struct with no destination: nothing changes for MemQL OS", installed)
		}
	})

	t.Run("claims that are not a string destination", func(t *testing.T) {
		for _, raw := range []any{nil, 7, []string{destinationStudio}, "  "} {
			claims := map[string]any{"sub": destinationPerson, "work_scope": raw}
			built := &AccessContext{UserId: destinationPerson, Role: RoleWriter}
			ctx := ContextWithAccess(ContextWithClaims(context.Background(), claims), built)
			if got := destinationOf(t, ctx); got != "" {
				t.Fatalf("work_scope=%#v produced the destination %q", raw, got)
			}
		}
	})
}

// Code that has read which destination to act in says so by name, and then
// the empty destination is a decision like any other. A run recovered by the
// cluster acts where its row says; a sweep visits each journal where it is
// stored.
func TestCodeThatDecidedTheDestinationInstallsItExactly(t *testing.T) {
	at := ContextWithAccess(signedInAt(destinationPerson, destinationStudio),
		&AccessContext{UserId: destinationPerson, Role: RoleAdmin, WorkScope: destinationStudio})

	decided := &AccessContext{UserId: destinationPerson, Role: RoleWriter}
	ctx := ContextWithAccessAsGiven(at, decided)
	if installed, _ := AccessFromContext(ctx); installed != decided || installed.WorkScope != "" {
		t.Fatalf("installed %+v, want the decided actor itself, at MemQL OS", installed)
	}

	// And what was decided stands for the actors built under it: the same
	// person's next actor follows the one on the context, not the sign-in.
	ctx = ContextWithAccess(ctx, &AccessContext{UserId: destinationPerson, Role: RoleReader})
	if got := destinationOf(t, ctx); got != "" {
		t.Fatalf("an actor built under a decided MemQL OS actor acts in %q; the decision did not hold", got)
	}

	if got := ContextWithAccessAsGiven(context.Background(), nil); got == nil {
		t.Fatal("a nil actor returned a nil context")
	} else if _, ok := AccessFromContext(got); ok {
		t.Fatal("a nil actor was installed")
	}
}

// A borrow keeps the destination of the call it is made in. With an actor on
// the context that was already true; a handler behind the tools endpoint's
// middleware has only the sign-in.
func TestABorrowOnASignInWithNoActorKeepsTheSessionsDestination(t *testing.T) {
	for _, tc := range []struct{ name, borrowed string }{
		{"the person themselves", destinationPerson},
		{"somebody the work is done for", "v1:identity:user:erin"},
	} {
		ctx := ContextWithUserActor(signedInAt(destinationPerson, destinationStudio), tc.borrowed)
		ac, ok := AccessFromContext(ctx)
		if !ok || ac.UserId != tc.borrowed {
			t.Fatalf("%s: actor = %+v", tc.name, ac)
		}
		if ac.WorkScope != destinationStudio {
			t.Fatalf("%s: the borrowed actor acts in %q, want %q", tc.name, ac.WorkScope, destinationStudio)
		}
	}

	if got := destinationOf(t, ContextWithUserActor(signedInAt(destinationPerson, ""), destinationPerson)); got != "" {
		t.Fatalf("a borrow on a MemQL OS sign-in acts in %q", got)
	}
}

// A forwarded call acts where its signed assertion says. The assertion is the
// receiver's only authorization input, so the context it is bound on has no
// say, in either direction.
func TestAForwardedCallActsWhereItsAssertionSays(t *testing.T) {
	bind := func(t *testing.T, on context.Context, scope string) string {
		t.Helper()
		now := time.Now()
		assertion, err := ForwardedAuthorityForUser(&AccessContext{UserId: destinationPerson, Role: RoleWriter, WorkScope: scope}, ForwardedClassUser, "", time.Time{}, now)
		if err != nil {
			t.Fatal(err)
		}
		verified, err := VerifyForwardedAuthority(assertion, now)
		if err != nil {
			t.Fatal(err)
		}
		return destinationOf(t, BindForwardedContext(on, assertion.Principal().Claims, verified, assertion))
	}
	standingIn := func(scope string) context.Context {
		return ContextWithAccessAsGiven(context.Background(), &AccessContext{UserId: destinationPerson, Role: RoleAdmin, WorkScope: scope})
	}

	if got := bind(t, standingIn(destinationStudio), ""); got != "" {
		t.Fatalf("a MemQL OS assertion bound where the person stands in a deployable acts in %q: it would read the deployable's Work on MemQL OS authority", got)
	}
	if got := bind(t, standingIn(""), destinationStudio); got != destinationStudio {
		t.Fatalf("a deployable's assertion acts in %q, want %q", got, destinationStudio)
	}
	if got := bind(t, context.Background(), destinationStudio); got != destinationStudio {
		t.Fatalf("a deployable's assertion on a bare context acts in %q, want %q", got, destinationStudio)
	}
}

// Work restored for its owner on a signed-in person's call is held to the
// destination that person is acting in, and one person has two spellings of
// their id: a token says the canonical one, a stored row may say the bare one.
// Compared as strings the two looked like different people, and a deployable's
// session was handed a context for a run recorded in MemQL OS.
func TestARestoredOwnerIsHeldToTheCallersDestinationInEitherSpelling(t *testing.T) {
	resolver := NewIdentityResolver(QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"id": destinationPerson, "role": "writer"}, nil
	}), nil)
	grantAt := func(scope string) map[string]any {
		grant := map[string]any{"roleCeiling": "writer", "credentialClass": ForwardedClassUser}
		if scope != "" {
			grant["workScope"] = scope
		}
		return grant
	}
	for _, tc := range []struct{ name, caller, owner string }{
		{"the same spelling", destinationPerson, destinationPerson},
		{"the caller canonical, the row bare", destinationPerson, destinationPersonBare},
		{"the caller bare, the row canonical", destinationPersonBare, destinationPerson},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inStudio := ContextWithAccessAsGiven(context.Background(), &AccessContext{UserId: tc.caller, Role: RoleWriter, WorkScope: destinationStudio})
			inOS := ContextWithAccessAsGiven(context.Background(), &AccessContext{UserId: tc.caller, Role: RoleWriter})

			if ctx, err := ContextWithPersistedOwner(inStudio, tc.owner, grantAt(""), resolver); err == nil {
				t.Fatalf("a deployable's session restored a run recorded in MemQL OS, and acts in %q", destinationOf(t, ctx))
			}
			if ctx, err := ContextWithPersistedOwner(inOS, tc.owner, grantAt(destinationStudio), resolver); err == nil {
				t.Fatalf("a MemQL OS session restored a deployable's run, and acts in %q", destinationOf(t, ctx))
			}
			for _, grant := range []map[string]any{nil, grantAt(destinationStudio)} {
				if grant != nil && tc.owner != destinationPerson {
					// A recorded grant is restored only for the canonical id
					// (LoadFromClaims); the bare one is refused whatever the
					// destination, which the two cases above already cover.
					continue
				}
				ctx, err := ContextWithPersistedOwner(inStudio, tc.owner, grant, resolver)
				if err != nil {
					t.Fatalf("grant %v: %v", grant, err)
				}
				if got := destinationOf(t, ctx); got != destinationStudio {
					t.Fatalf("grant %v: restored in %q, want %q", grant, got, destinationStudio)
				}
			}
			ctx, err := ContextWithPersistedOwner(inOS, tc.owner, nil, resolver)
			if err != nil || destinationOf(t, ctx) != "" {
				t.Fatalf("restored from MemQL OS with no grant: destination %q, err %v", destinationOf(t, ctx), err)
			}
		})
	}
}
