package auth

import (
	"context"
	"testing"
)

// session_account_test.go -- the account a context acts in
// (session_account.go): bound to one person, answered only for them.

func TestASessionAccountAnswersForThePersonItWasBoundFor(t *testing.T) {
	base := ContextWithUserActor(context.Background(), "a")
	for _, who := range []string{"a", "v1:identity:user:a"} {
		for _, acct := range []string{"acme", "v1:accounts:account:acme"} {
			ctx := ContextWithSessionAccount(base, who, SessionAccount{Account: acct, SetBy: SessionAccountChosen})
			got, ok := SessionAccountFromContext(ctx)
			if !ok || got.Account != "acme" || got.SetBy != "chosen" {
				t.Fatalf("bound for %q with %q: got (%+v, %v)", who, acct, got, ok)
			}
		}
	}
	// A second borrow of the same person, in the other spelling, keeps it.
	ctx := ContextWithSessionAccount(base, "a", SessionAccount{Account: "acme", SetBy: SessionAccountDefault})
	if _, ok := SessionAccountFromContext(ContextWithUserActor(ctx, "v1:identity:user:a")); !ok {
		t.Fatal("a second borrow of the same person lost the binding")
	}
	if _, ok := SessionAccountFromContext(nil); ok { //nolint:staticcheck // a nil context is a caller error the reader must survive
		t.Fatal("a nil context read as bound")
	}
}

func TestASessionAccountAnswersNothingOnceTheActorIsAnotherPerson(t *testing.T) {
	bound := ContextWithSessionAccount(ContextWithUserActor(context.Background(), "a"), "a",
		SessionAccount{Account: "acme", SetBy: SessionAccountChosen})

	for name, ctx := range map[string]context.Context{
		"another person borrowed": ContextWithUserActor(bound, "b"),
		"an access context for B": ContextWithAccess(bound, &AccessContext{UserId: "b"}),
		"the cluster acting":      ContextWithSystemActor(bound, "x"),
	} {
		if got, ok := SessionAccountFromContext(ctx); ok {
			t.Errorf("%s: still bound, got %+v", name, got)
		}
	}
	if _, ok := SessionAccountFromContext(ContextWithUserActor(ContextWithUserActor(bound, "b"), "a")); !ok {
		t.Error("the first person does not read it again when they are the actor again")
	}
}

func TestTheInnermostSessionAccountWins(t *testing.T) {
	base := ContextWithUserActor(context.Background(), "a")
	outer := ContextWithSessionAccount(base, "a", SessionAccount{Account: "one", SetBy: SessionAccountChosen})
	inner := ContextWithSessionAccount(outer, "a", SessionAccount{Account: "two", SetBy: SessionAccountWork})
	if got, ok := SessionAccountFromContext(inner); !ok || got.Account != "two" || got.SetBy != "work" {
		t.Fatalf("inner: got (%+v, %v)", got, ok)
	}
	if got, ok := SessionAccountFromContext(outer); !ok || got.Account != "one" {
		t.Fatalf("outer changed: got (%+v, %v)", got, ok)
	}
	// An unusable inner binding does not erase the outer one.
	if got, _ := SessionAccountFromContext(ContextWithSessionAccount(outer, "a", SessionAccount{Account: "two", SetBy: "bogus"})); got.Account != "one" {
		t.Fatalf("an unusable inner binding erased the outer one: %+v", got)
	}
}

func TestNoAccountIsAValueDistinctFromNotBound(t *testing.T) {
	base := ContextWithUserActor(context.Background(), "a")
	if _, ok := SessionAccountFromContext(base); ok {
		t.Fatal("an unbound context read as bound")
	}
	ctx := ContextWithSessionAccount(base, "a", SessionAccount{Account: "", SetBy: SessionAccountDefault})
	got, ok := SessionAccountFromContext(ctx)
	if !ok || got.Account != "" || got.SetBy != "default" {
		t.Fatalf("no account: got (%+v, %v), want (empty account, true)", got, ok)
	}
	// An inner "no account" overrides an outer account.
	outer := ContextWithSessionAccount(base, "a", SessionAccount{Account: "acme", SetBy: SessionAccountChosen})
	got, ok = SessionAccountFromContext(ContextWithSessionAccount(outer, "a", SessionAccount{SetBy: SessionAccountChosen}))
	if !ok || got.Account != "" {
		t.Fatalf("inner no-account did not win: (%+v, %v)", got, ok)
	}
}

func TestAnEmptyActorOrAnUnknownSetByBindsNothing(t *testing.T) {
	base := ContextWithUserActor(context.Background(), "a")
	for name, tc := range map[string]struct {
		ctx   context.Context
		actor string
		by    string
	}{
		"empty actor":      {base, "", SessionAccountChosen},
		"blank actor":      {base, "  ", SessionAccountChosen},
		"unknown set by":   {base, "a", "admin"},
		"empty set by":     {base, "a", ""},
		"actorless ctx":    {context.Background(), "", SessionAccountChosen},
		"canonical prefix": {context.Background(), "v1:identity:user:", SessionAccountChosen},
	} {
		got := ContextWithSessionAccount(tc.ctx, tc.actor, SessionAccount{Account: "acme", SetBy: tc.by})
		if got != tc.ctx {
			t.Errorf("%s: returned a new context, want the one it was given", name)
		}
		if a, ok := SessionAccountFromContext(got); ok {
			t.Errorf("%s: bound, got %+v", name, a)
		}
	}
}
