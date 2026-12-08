package identity

import (
	"context"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// sessions_for_self_db_test.go -- the read behind /me/devices: the panel a
// person reads, the ownership check of its per-session sign-out, and the set
// its "sign out everywhere" ends (component/identity/web/me_sessions.go).
//
// POSTGRES-GATED for the reason session_standing_db_test.go gives: what is
// under test is what the rows say.

// selfSessionRow writes one session of a person the way identity's session
// seam does, with the subject and userId spelled as the caller says.
func selfSessionRow(t *testing.T, store *Store, db *bun.DB, subject, userId string, expires time.Time) string {
	t.Helper()
	sid, _ := NewRandomId("")
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:authSession' AND id IN (?, ?)`,
			sid, "v1:identity:authSession:"+sid)
	})
	system := ContextWithSystemActor(context.Background())
	if err := store.CreateAuthSession(system, sid, subject, HashSessionToken("first-token-"+sid), "oidc_cookie", userId, "", "test",
		expires.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	return sid
}

func selfSessionIDs(t *testing.T, store *Store, actor string) map[string]bool {
	t.Helper()
	rows, err := store.SessionsForSelf(auth.ContextWithUserActor(context.Background(), actor))
	if err != nil {
		t.Fatalf("sessions for %s: %v", actor, err)
	}
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		out[memqlengine.BareShortId(row.ID)] = true
	}
	return out
}

// EVERY LIVE SESSION, NOT THE FIRST PAGE OF THEM.
//
// The read pages at 50, and SessionsForSelf took its first page as the whole
// set. /me/devices' "sign out everywhere" revokes exactly that set, so a
// person with more than 50 live sessions kept the oldest of them through it,
// on a page that then said they had been signed out everywhere. Long-lived
// device and app sign-ins are what reach that count.
func TestSessionsForSelfListsEveryLiveSessionPastTheFirstPage(t *testing.T) {
	store, _, db := standingReplica(t)
	if store == nil {
		return
	}
	user := standingPerson(t, store, db, "writer")
	want := make([]string, 0, 55)
	for i := 0; i < 55; i++ {
		want = append(want, selfSessionRow(t, store, db, user, user, time.Now().Add(time.Hour)))
	}

	got := selfSessionIDs(t, store, user)
	if len(got) != len(want) {
		t.Errorf("listed %d of the person's %d live sessions", len(got), len(want))
	}
	for _, sid := range want {
		if !got[sid] {
			t.Errorf("live session %s is not listed, so sign out everywhere leaves it standing", sid)
		}
	}
}

// THE SESSION A PERSON SIGNED UP WITH IS LISTED, WHICHEVER SPELLING THE
// CALLER'S TOKEN CARRIES.
//
// The sign-in that creates a person writes the bare id identity just minted as
// both the row's subject and its userId; every later sign-in writes the
// canonical id. This read keys on userId, which the engine stores canonical
// whatever spelling it was handed (the field is a @relationship to the user)
// and compares against the actor's id made canonical the same way. So it never
// had the subject read's fault (authSessionsForSelfIncludingRevoked). Pinned
// so that a change of key to `subject`, or of userId's declaration, cannot
// quietly bring it here.
func TestSessionsForSelfListsTheSessionThePersonSignedUpWith(t *testing.T) {
	store, _, db := standingReplica(t)
	if store == nil {
		return
	}
	user := standingPerson(t, store, db, "writer")
	bare := memqlengine.BareShortId(user)
	signUp := selfSessionRow(t, store, db, bare, bare, time.Now().Add(time.Hour))
	later := selfSessionRow(t, store, db, user, user, time.Now().Add(time.Hour))

	for _, actor := range []string{user, bare} {
		got := selfSessionIDs(t, store, actor)
		if !got[signUp] {
			t.Errorf("for actor %q: the session the person signed up with is not listed", actor)
		}
		if !got[later] {
			t.Errorf("for actor %q: a later sign-in is not listed", actor)
		}
	}
}
