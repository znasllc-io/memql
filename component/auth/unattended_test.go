package auth

import (
	"context"
	"testing"
)

// unattended_test.go -- the mark on work the server does for one account's row
// with nobody reading (unattended.go). These pin the three properties its
// readers rely on: one spelling of the account, a blank account marking
// nothing, and a mark that holds only for the person whose borrow it was set
// on.

// Either spelling of an account reads back bare, so a later comparison against
// a stored `accountId` (canonical on most concepts, bare on a few) cannot see
// one account as two.
func TestAnUnattendedAccountIsCarriedBare(t *testing.T) {
	for _, in := range []string{"v1:accounts:account:acme", "acme", "  acme  "} {
		got, ok := UnattendedAccountFromContext(ContextWithUnattendedAccount(context.Background(), in))
		if !ok || got != "acme" {
			t.Fatalf("ContextWithUnattendedAccount(%q) read back (%q, %v), want (\"acme\", true)", in, got, ok)
		}
	}
}

// A site with no account marks nothing: the work is then outside every
// account's boundary, and a mark naming "" would claim an account that does not
// exist. The context comes back unchanged, so an outer mark survives.
func TestABlankUnattendedAccountMarksNothing(t *testing.T) {
	base := context.Background()
	for _, in := range []string{"", "   "} {
		ctx := ContextWithUnattendedAccount(base, in)
		if ctx != base {
			t.Fatalf("ContextWithUnattendedAccount(%q) returned a new context, want the one it was given", in)
		}
		if got, ok := UnattendedAccountFromContext(ctx); ok {
			t.Fatalf("a blank account marked the context with %q", got)
		}
	}

	outer := ContextWithUnattendedAccount(base, "acme")
	if got, ok := UnattendedAccountFromContext(ContextWithUnattendedAccount(outer, "")); !ok || got != "acme" {
		t.Fatalf("a blank inner mark erased the outer one: got (%q, %v)", got, ok)
	}

	if _, ok := UnattendedAccountFromContext(nil); ok { //nolint:staticcheck // a nil context is a caller error the reader must survive
		t.Fatal("a nil context read as marked")
	}
}

// The mark belongs to one borrow. It is set on a context that already carries
// the borrowed person, and it holds only while that person is the actor: the
// boundary gives a marked actor the marked account, so a mark that outlived its
// borrow would give that account to whoever the work borrowed next (a pack
// acting as another person inside a shopper's form).
//
// The test is made where the mark is read, so every way of changing the actor
// is covered without any of them knowing about the mark.
func TestTheMarkHoldsOnlyForThePersonItWasSetFor(t *testing.T) {
	marked := ContextWithUnattendedAccount(ContextWithUserActor(context.Background(), "a"), "acme")

	holds := func(name string, ctx context.Context, want bool) {
		t.Helper()
		account, ok := UnattendedAccountFromContext(ctx)
		if ok != want || (want && account != "acme") || (!want && account != "") {
			t.Errorf("%s: UnattendedAccountFromContext = (%q, %v), want held=%v", name, account, ok, want)
		}
		markAccount, markActor, markOk := UnattendedMarkFromContext(ctx)
		if markOk != want || (want && (markAccount != "acme" || markActor != "a")) || (!want && (markAccount != "" || markActor != "")) {
			t.Errorf("%s: UnattendedMarkFromContext = (%q, %q, %v), want held=%v for (acme, a)", name, markAccount, markActor, markOk, want)
		}
	}

	holds("the borrow it was set on", marked, true)
	holds("a second borrow of the same person", ContextWithUserActor(marked, "a"), true)
	holds("the same person in the canonical spelling", ContextWithUserActor(marked, "v1:identity:user:a"), true)

	holds("another person borrowed inside the marked work", ContextWithUserActor(marked, "b"), false)
	holds("the cluster acting inside the marked work", ContextWithSystemActor(marked, "x"), false)
	holds("an access context put on by hand", ContextWithAccess(marked, &AccessContext{UserId: "b"}), false)

	// The mark answers for its own person and for nobody else, so it is there
	// again once that person is the actor again.
	holds("the first person borrowed back", ContextWithUserActor(ContextWithUserActor(marked, "b"), "a"), true)

	// Either spelling at the time of marking is the same person afterwards.
	canonical := ContextWithUnattendedAccount(ContextWithUserActor(context.Background(), "v1:identity:user:a"), "acme")
	holds("marked under the canonical spelling", canonical, true)
	holds("marked canonical, read bare", ContextWithUserActor(canonical, "a"), true)

	// A borrow made inside marked work takes a mark of its own, and that mark
	// is the context's from then on: it does not answer for the outer person.
	inner := ContextWithUnattendedAccount(ContextWithUserActor(marked, "b"), "beta")
	if account, actor, ok := UnattendedMarkFromContext(inner); !ok || account != "beta" || actor != "b" {
		t.Errorf("an inner borrow's own mark read (%q, %q, %v), want (beta, b, true)", account, actor, ok)
	}
	if account, ok := UnattendedAccountFromContext(ContextWithUserActor(inner, "a")); ok {
		t.Errorf("the outer person read the inner borrow's mark (%q)", account)
	}
}

// A mark set where the context carries no actor is the mark of nobody's
// borrow: it holds while there is still no actor, and for no person who is put
// on the context afterwards. Marking first and borrowing second therefore
// marks nothing, which is why the rule is "the borrow comes first".
func TestAMarkSetWithNoActorHoldsOnlyWhileThereIsNone(t *testing.T) {
	marked := ContextWithUnattendedAccount(context.Background(), "acme")
	if account, ok := UnattendedAccountFromContext(marked); !ok || account != "acme" {
		t.Fatalf("a mark on a context with no actor read (%q, %v), want (acme, true)", account, ok)
	}
	if account, actor, ok := UnattendedMarkFromContext(marked); !ok || account != "acme" || actor != "" {
		t.Fatalf("UnattendedMarkFromContext = (%q, %q, %v), want (acme, \"\", true)", account, actor, ok)
	}
	if account, ok := UnattendedAccountFromContext(ContextWithUserActor(marked, "a")); ok {
		t.Fatalf("a person borrowed after the mark was set read it (%q): the mark was nobody's", account)
	}
	if _, _, ok := UnattendedMarkFromContext(ContextWithSystemActor(marked, "sweep")); ok {
		t.Fatal("the cluster acting after the mark was set read it")
	}
}

// The mark is not the call's account. A context that states its account for
// the row it writes is not thereby unattended: a person's own call states one
// too, and the boundary must judge that person.
func TestTheCallAccountIsNotAnUnattendedMark(t *testing.T) {
	ctx := ContextWithCallAccount(context.Background(), "acme")
	if got, ok := UnattendedAccountFromContext(ctx); ok {
		t.Fatalf("a stated call account read as an unattended mark (%q)", got)
	}
	if _, ok := CallAccountFromContext(ContextWithUnattendedAccount(context.Background(), "acme")); ok {
		t.Fatal("an unattended mark read as a stated call account")
	}
}
