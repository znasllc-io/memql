package memql

// session_subject_spellings_db_test.go -- a session row names its person in
// one of two spellings, and every read keyed on `subject` finds both.
//
// # Where the two spellings come from
//
// `v1:identity:authSession.subject` is a plain string: it declares no
// @relationship, so neither the write nor a filter canonicalizes it, and the
// row keeps exactly what the writer passed. The one writer
// (component/identity/http/session_row.go) passes the signed-in person's user
// id, and for every sign-in of an existing person that id comes off a stored
// row, so it is canonical (`v1:identity:user:<id>`). A person's FIRST sign-in
// is the exception: the magic-link verifier and OIDC registration mint the new
// person's id bare (identity.NewRandomId("")) and hand that to the session
// seam, so from memql#4303 (2026-08-23, when the browser-cookie path started
// writing rows) the session that created an account stored a BARE subject.
// The local cluster read on 2026-12-07 shows exactly that: one bare row, the
// person's first, 79 ms after their user row, and 30 canonical ones after it.
//
// # What went wrong
//
// Each read compared one spelling. The MemQL OS person page sends the bare id
// (clients never compose a canonical one), so sessionsForSubjectAdmin listed
// the one bare row and none of the canonical ones: production on 2026-12-07
// answered 1 row for the owner's bare id and a full page of 50 for the
// canonical. authSessionsForSelfIncludingRevoked compared against
// actor.userId, which is canonical once a sign-in resolves its user row, so
// the revoke handlers could not see the bare first session at all: "sign out
// everywhere" left it live. A first session's first token resolves to the
// bare id instead (the claims fallback), and saw only that one row.
//
// Both reads now ask for the canonical AND the bare spelling of the id they
// are given, so either spelling of the argument finds every row, whichever
// spelling the row was written in.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/id"
)

// writeSessionSpelledAs writes a live session for person whose `subject` is
// spelled exactly as given, with `userId` canonical, as the identity service
// writes one (userId declares a @relationship, so the engine stores it
// canonical whichever spelling arrives).
func writeSessionSpelledAs(t *testing.T, eng *MemQLEngine, person, subject string) string {
	t.Helper()
	sessionID := "v1:identity:authSession:" + id.NewShortId()
	ctx := auth.ContextWithInternalOrigin(auth.ContextWithUserActor(nil, person))
	_, err := eng.Execute(ctx, fmt.Sprintf(
		`createAuthSession(sessionId: %s, subject: %s, userId: %s, tokenHash: %s, source: "oidc_cookie", expiresAt: %s)`,
		langparser.QuoteString(sessionID), langparser.QuoteString(subject), langparser.QuoteString(person),
		langparser.QuoteString(id.NewShortId()), langparser.QuoteString(time.Now().Add(time.Hour).UTC().Format(time.RFC3339)),
	))
	require.NoError(t, err, "createAuthSession must persist a row with subject %q", subject)
	return sessionID
}

// sessionIDsOf runs a session read and returns the ids it answered.
func sessionIDsOf(t *testing.T, eng *MemQLEngine, ctx context.Context, query string) map[string]bool {
	t.Helper()
	res, err := eng.Execute(ctx, query)
	require.NoError(t, err, "%s", query)
	require.NotNil(t, res)
	require.NotNil(t, res.Bundle, "the read must return a bundle for Go callers to walk")
	got := map[string]bool{}
	for _, node := range res.Bundle.Nodes {
		if node != nil {
			got[node.Id] = true
		}
	}
	return got
}

// The read behind the MemQL OS person page's Sessions panel and its count
// (clients/os/src/apps/users/useSessions.ts). The client sends the BARE id it
// was given; the canonical spelling is asked for too, because a server
// caller holds that one.
func TestSessionsForSubjectAdmin_ListsEverySessionOfThePersonInBothSpellings(t *testing.T) {
	eng, _, _ := sharedReadMergeEngine(t)
	if eng == nil {
		return // skipped: no database
	}

	short := id.NewShortId()
	person := "v1:identity:user:" + short
	other := "v1:identity:user:" + id.NewShortId()

	later := writeSessionSpelledAs(t, eng, person, person) // every sign-in of an existing person
	first := writeSessionSpelledAs(t, eng, person, short)  // the sign-in that created the account
	theirs := writeSessionSpelledAs(t, eng, other, other)  // somebody else, live, in the same table

	// An operator holding `update principal`, as the person page requires.
	operator := auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:" + id.NewShortId(),
		Role:   auth.RoleOwner,
	})

	for _, asked := range []struct{ name, subject string }{
		{"the bare id a client sends", short},
		{"the canonical id a server caller holds", person},
	} {
		t.Run(asked.name, func(t *testing.T) {
			got := sessionIDsOf(t, eng, operator, fmt.Sprintf(`query sessionsForSubjectAdmin(subject: %s)`, langparser.QuoteString(asked.subject)))
			require.True(t, got[later],
				"session %s stores the canonical subject and was not listed for %q: the person page "+
					"shows no current session for anybody whose account it was not created in", later, asked.subject)
			require.True(t, got[first],
				"session %s stores the bare subject (the sign-in that created the account) and was not listed for %q",
				first, asked.subject)
			require.False(t, got[theirs],
				"session %s belongs to %s and was listed for %q", theirs, other, asked.subject)
		})
	}
}

// The read the revoke handlers resolve against
// (component/grpc/auth_session_handlers.go listOwnSessions): "sign out
// everywhere" revokes what it answers, and "end this session" refuses an id
// it does not answer. The actor is canonical for every resolved sign-in; a
// token whose `sub` is bare (the first session's, until its first refresh)
// resolves through auth.FallbackFromClaims to a bare actor, so both are
// asked.
func TestAuthSessionsForSelfIncludingRevoked_FindsTheCallersSessionsInBothSpellings(t *testing.T) {
	eng, _, _ := sharedReadMergeEngine(t)
	if eng == nil {
		return // skipped: no database
	}

	short := id.NewShortId()
	person := "v1:identity:user:" + short
	other := "v1:identity:user:" + id.NewShortId()

	later := writeSessionSpelledAs(t, eng, person, person)
	first := writeSessionSpelledAs(t, eng, person, short)
	theirs := writeSessionSpelledAs(t, eng, other, other)
	theirsBare := writeSessionSpelledAs(t, eng, other, BareShortId(other))

	for _, actor := range []struct{ name, userID string }{
		{"a resolved sign-in (canonical actor)", person},
		{"a token whose sub is bare (claims fallback actor)", short},
	} {
		t.Run(actor.name, func(t *testing.T) {
			got := sessionIDsOf(t, eng, auth.ContextWithUserActor(nil, actor.userID), `query authSessionsForSelfIncludingRevoked()`)
			require.True(t, got[later], "the caller's canonical-subject session %s must come back", later)
			require.True(t, got[first],
				"the caller's bare-subject session %s (the sign-in that created the account) must come back: "+
					"sign out everywhere revokes only what this read answers", first)
			require.False(t, got[theirs], "session %s belongs to %s", theirs, other)
			require.False(t, got[theirsBare], "session %s belongs to %s", theirsBare, other)
		})
	}
}
