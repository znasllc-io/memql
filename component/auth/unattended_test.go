package auth

import (
	"context"
	"testing"
)

// unattended_test.go -- the mark on work the server does for one account's row
// with nobody reading (unattended.go). Nothing reads the mark yet; what these
// pin is the two properties a reader will rely on: one spelling of the account,
// and a blank account marking nothing.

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
