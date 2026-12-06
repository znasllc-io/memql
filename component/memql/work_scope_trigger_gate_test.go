package memql

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// The authored-trigger gate judges every event of a window as the window's
// first borrow of the owner, the SAME actor: the client boundary keeps what it
// judged per actor pointer, so a new actor per event is two kept entries per
// event (authoredTriggerContext).
//
// auth.ContextWithAccess installs a copy when it keeps a destination for an
// actor that names none. The held actor is installed as given so that a later
// borrow standing in a deployable cannot turn the window's one actor into a
// new one per event.
func TestTheTriggerGateInstallsTheWindowsOwnActor(t *testing.T) {
	const owner = "v1:identity:user:trigger-owner"
	window := &accountScopeMemo{}

	first := auth.ContextWithUserActor(context.Background(), owner)
	firstActor, _ := auth.AccessFromContext(first)
	if got, _ := auth.AccessFromContext(authoredTriggerContext(first, firstActor, window)); got != firstActor {
		t.Fatal("the window's first event was not judged as its own borrow")
	}

	// A later event whose borrow stands in a deployable.
	standing := auth.ContextWithAccessAsGiven(context.Background(), &auth.AccessContext{UserId: owner, Role: auth.RoleWriter, WorkScope: "site:studio:production"})
	later := auth.ContextWithUserActor(standing, owner)
	laterActor, _ := auth.AccessFromContext(later)
	if laterActor == firstActor || laterActor.WorkScope == "" {
		t.Fatalf("the later borrow is %+v; this case no longer shows what it is for", laterActor)
	}
	if got, _ := auth.AccessFromContext(authoredTriggerContext(later, laterActor, window)); got != firstActor {
		t.Fatalf("a later event was judged as %p (%+v), want the window's first borrow %p: one actor per window", got, got, firstActor)
	}
}
