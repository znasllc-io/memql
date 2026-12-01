package memql

// AN AUTHORED AUTOMATION AND THE ROWS THAT FIRE IT (client approval step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md). An event hands
// an authored automation the triggering row's fields before its author's
// authority is asked anything, so the scheduler asks AuthoredTriggerAllowed
// first: for an owner the client boundary judges, the row must pass the
// boundary for them, or be recorded under the account the automation belongs
// to. These tests hold that rule, the window its answers are kept for, a read
// that fails, and the people it never touches.
//
// THE CAST is boundaryCast's (client_boundary_reads_db_test.go): dev, adm and
// own2 are primary staff in no account; primary-owner is a Developer of
// "client"; member is a client's own person; "third" is a client account
// nobody from the primary side is in. The triggering rows are payloads, as an
// event carries them, and are never stored: the gate does not read the row.

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// triggerSite is a site's payload as a graph event carries it, recorded under
// account ("" records none).
func triggerSite(account string) map[string]any {
	row := map[string]any{
		"ownerUserId": userRef("client-owner"), "title": "Storefront",
		"hostname": "storefront.memql.localhost", "status": "live", "kind": "spa",
	}
	if account != "" {
		row[accountField] = account
	}
	return row
}

// handedOn asks the gate whether owner's automation, armed from bundle, is
// handed a site recorded under account, on ctx.
func handedOn(ctx context.Context, e *MemQLEngine, owner, bundle, account string) bool {
	return e.AuthoredTriggerAllowed(ctx, owner, bundle, conceptPlatformSite, conceptPlatformSite+":site-"+account, triggerSite(account))
}

// handed is handedOn on a context of the node's own, as the scheduler asks.
func handed(e *MemQLEngine, owner, bundle, account string) bool {
	return handedOn(context.Background(), e, owner, bundle, account)
}

// authoredWindow is the memo the gate answers owner's events from now, and
// when it was made: the child of the owner's memo (recentAccountScopeMemo).
// Nil when no event has reached the owner's automations yet.
func authoredWindow(t *testing.T, e *MemQLEngine, owner string) (*accountScopeMemo, time.Time) {
	t.Helper()
	held, ok := e.authoredTrigger.owners.Load(BareShortId(owner))
	if !ok {
		return nil, time.Time{}
	}
	parent := held.(*accountScopeMemo)
	parent.recentMu.Lock()
	defer parent.recentMu.Unlock()
	return parent.recent, parent.recentAt
}

// bundleReads is how many reads of a row's recorded account the log holds:
// RecordedAccountOfRow reads in a read-only transaction whose statement runs
// on database/sql directly and so reaches no query hook, but its BEGIN does.
// Nothing else the gate asks opens a transaction.
func bundleReads(log *streamStatements) int {
	n := 0
	for _, s := range log.all() {
		if s == "BEGIN" {
			n++
		}
	}
	return n
}

// A primary developer in no client account: their automation is handed the
// primary account's rows and rows with no account, and not a client's. The
// primary owner, a Developer of one client, is handed that client's rows and
// no other client's. Either spelling of the owner and of the account is one.
func TestAnOutsideAuthorsAutomationIsNotHandedAClientsRow(t *testing.T) {
	e := boundaryCast(t)

	require.False(t, handed(e, "dev", "b1", "third"), "dev is in no client account, and the automation belongs to none")
	require.False(t, handed(e, "dev", "b1", conceptAccount+":third"), "the canonical spelling of the account is the same account")
	require.False(t, handed(e, userRef("dev"), "b1", "third"), "the canonical spelling of the owner is the same person")
	require.True(t, handed(e, "dev", "b1", "self"), "a row of the primary account")
	require.True(t, handed(e, "dev", "b1", ""), "a row that records no account fires as it does today")

	require.True(t, handed(e, "primary-owner", "b1", "client"), "primary-owner is a Developer of client")
	require.False(t, handed(e, "primary-owner", "b1", "third"), "and in no other client account")
	require.True(t, handed(e, "primary-owner", "b1", "self"))
}

// An automation whose bundle is recorded under a client account keeps
// receiving that account's rows, whoever authored it, and no other client's.
func TestAnAutomationOfAClientAccountKeepsReceivingItsRows(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, conceptAuthoringBundle, "b2", "ownerUserId", userRef("dev"), "third", map[string]any{"title": "Third's follow-up", "status": "active"})

	require.True(t, handed(e, "dev", "b2", "third"), "the automation belongs to third, so third's rows are its to see")
	require.True(t, handed(e, "dev", conceptAuthoringBundle+":b2", "third"), "either spelling of the bundle id")
	require.False(t, handed(e, "dev", "b2", "other"), "and another client's are not")
	require.True(t, handed(e, "dev", "b2", "self"), "the owner's own allowed set still counts")
}

// An integration that generated an automation for a row of an account says
// which account that is (Task B9 registers the email rule's). The first
// resolver to answer, asked in name order, decides; one that does not know the
// bundle leaves it to the bundle's own row; a second registration under a name
// replaces the first at once, and nil removes it.
func TestAResolverNamesTheAccountOfAGeneratedAutomation(t *testing.T) {
	e := boundaryCast(t)
	type ask struct{ owner, bundle string }
	var mu sync.Mutex
	var asked []ask
	answering := func(bundle, account string) AuthoredAccountResolver {
		return func(_ context.Context, owner, b string) (string, bool) {
			mu.Lock()
			asked = append(asked, ask{owner, b})
			mu.Unlock()
			if BareShortId(b) == bundle {
				return account, true
			}
			return "", false
		}
	}
	calls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(asked)
	}

	e.SetAuthoredAccountResolver("t", answering("b3", "third"))
	require.True(t, handed(e, "dev", "b3", "third"), "the resolver says the automation belongs to third")
	require.False(t, handed(e, "dev", "b1", "third"), "and says nothing of another bundle")
	mu.Lock()
	require.Contains(t, asked, ask{"dev", "b3"}, "the resolver is asked with the owner and the bundle as the scheduler names them")
	mu.Unlock()
	before := calls()
	require.True(t, handed(e, "dev", "b3", "third"))
	require.Equal(t, before, calls(), "the answer is kept for the window, not asked for every event")

	e.SetAuthoredAccountResolver("t", answering("b3", conceptAccount+":other"))
	require.False(t, handed(e, "dev", "b3", "third"), "a second registration under t replaced the first, at once")
	require.True(t, handed(e, "dev", "b3", "other"), "and its answer, in either spelling, is the account")

	e.SetAuthoredAccountResolver("z", answering("b4", "third"))
	e.SetAuthoredAccountResolver("a", answering("b4", "other"))
	require.True(t, handed(e, "dev", "b4", "other"), "a is asked before z, whatever order they were registered in")
	require.False(t, handed(e, "dev", "b4", "third"))

	seedRowIn(t, e, conceptAuthoringBundle, "b5", "ownerUserId", userRef("dev"), "third", map[string]any{"title": "Planted", "status": "active"})
	require.True(t, handed(e, "dev", "b5", "third"), "no resolver knows b5, so its own row decides")

	e.SetAuthoredAccountResolver("t", nil)
	require.False(t, handed(e, "dev", "b3", "other"), "a removed resolver answers nothing")
}

// A client's own member is never judged, so their automation is handed every
// row it is handed on main, another client's among them (Task B16 puts that
// to the owner), and costs one read of their role per window and nothing else.
func TestAClientsOwnMembersAutomationIsUntouched(t *testing.T) {
	e := boundaryCast(t)
	log := &streamStatements{}
	e.database().AddQueryHook(log)
	ctx := log.on(context.Background())

	for _, account := range []string{"third", "other", "self", "client", ""} {
		require.True(t, handedOn(ctx, e, "member", "b1", account), "member's automation and a row under %q", account)
	}
	require.Equal(t, 1, log.storedRoleReads(), "one read of who the member is")
	require.Equal(t, 1, len(log.all()), "and nothing else: not where they are placed, not the bundle")
}

// A person's own row is never hidden from them: an automation is handed its
// owner's own note, recorded under a client account they are not in, and not
// somebody else's.
func TestAnOwnRowFiresItsOwnersAutomation(t *testing.T) {
	e := boundaryCast(t)
	note := func(owner string) map[string]any {
		return map[string]any{"ownerUserId": owner, accountField: "third", "title": "Mine", "body": "kept"}
	}
	ask := func(owner string, row map[string]any) bool {
		return e.AuthoredTriggerAllowed(context.Background(), owner, "b1", "v1:notes:note", "v1:notes:note:n1", row)
	}

	require.True(t, ask("dev", note(userRef("dev"))), "dev's own note, recorded under third")
	require.True(t, ask("dev", note("dev")), "the owner field in the bare spelling")
	require.False(t, ask("own2", note(userRef("dev"))), "somebody else's note under third")
}

// One window, one read of each thing the gate needs, however many events
// arrive in it: who the owner is (the stored role, and where they are placed,
// which reads the user row again), the owner's memberships, and the bundle's
// account. Before any of it, a row with no account reads nothing at all.
func TestTheTriggerGateReadsAtMostOncePerWindowPerOwner(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, conceptAuthoringBundle, "b2", "ownerUserId", userRef("dev"), "third", map[string]any{"title": "Third's follow-up", "status": "active"})
	log := &streamStatements{}
	e.database().AddQueryHook(log)
	ctx := log.on(context.Background())

	for i := 0; i < 200; i++ {
		require.True(t, handedOn(ctx, e, "dev", "b2", ""))
	}
	require.Empty(t, log.all(), "a row with no account read something")
	window, _ := authoredWindow(t, e, "dev")
	require.Nil(t, window, "a row with no account made the owner a memo")

	start := time.Now()
	for i := 0; i < 200; i++ {
		require.True(t, handedOn(ctx, e, "dev", "b2", "third"))
	}
	if time.Since(start) >= subscriptionBoundaryMaxAge {
		t.Fatalf("the 200 events took %s, more than one window, so the counts below would not measure one", time.Since(start))
	}
	require.Equal(t, 1, log.storedRoleReads(), "dev's stored role, once")
	require.Equal(t, 2, log.naming(conceptIdentityUser), "the stored role and where dev is placed, once each")
	require.Equal(t, 1, log.naming(conceptIdentityGroupMembership), "dev's memberships, once")
	require.Equal(t, 1, bundleReads(log), "the bundle's account, once")

	// And what the window holds stays one entry per question, not one per
	// event: every event of the window is judged as one borrowed actor.
	window, _ = authoredWindow(t, e, "dev")
	require.NotNil(t, window)
	actors, predicates := 0, 0
	window.access.Range(func(key, _ any) bool {
		switch key.(type) {
		case judgedActorKey:
			actors++
		case contentPredicateKey:
			predicates++
		}
		return true
	})
	require.Equal(t, 1, actors, "200 events left %d judged actors in the window", actors)
	require.Equal(t, 1, predicates, "200 events left %d lowered predicates in the window", predicates)
}

// A place given on one replica opens the gate on another within seconds, and a
// place taken closes it: the gate's answers are read from rows, and kept two
// seconds.
func TestBeingAddedOpensTheGateOnAnotherReplica(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	gate := func() bool { return handed(b, "dev", "b1", "client") }

	require.False(t, gate(), "dev is in no client account")

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	gateWithin(t, true, "the client's row after dev was placed on the other replica", gate)

	_, err = accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	gateWithin(t, false, "the client's row after dev was removed on the other replica", gate)
}

// gateWithin asks the gate every 100ms until it answers want, for at most five
// seconds.
func gateWithin(t *testing.T, want bool, what string, gate func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for gate() != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the gate still did not answer %v after five seconds", what, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// One read that fails refuses the events of one window and no more (Task B2's
// review, I3): the gate's memo per owner lives as long as the node, as a
// stream's lives as long as the stream, so a failure kept on it would refuse
// the owner's events until a restart. Nobody knows who the owner is in the failed window, so not even
// the primary account's rows are handed over, and it is said once.
func TestAFailedReadRefusesTheEventsOfOneWindowAndNoMore(t *testing.T) {
	e := boundaryCast(t)
	var warned lockedBuffer
	e.Logger = slog.New(slog.NewTextHandler(&warned, &slog.HandlerOptions{Level: slog.LevelWarn}))
	warnings := func() int {
		return strings.Count(warned.String(), "authored automation not handed an event")
	}
	log := &streamStatements{}
	e.database().AddQueryHook(log)
	ctx := log.on(context.Background())

	log.arm(conceptIdentityUser)
	require.False(t, handedOn(ctx, e, "primary-owner", "b1", "client"), "the event whose read failed")
	require.Equal(t, 1, log.failures(), "precondition: exactly one read of the owner failed")
	window, at := authoredWindow(t, e, "primary-owner")
	require.NotNil(t, window)
	for i := 0; i < 5; i++ {
		if time.Since(at) >= subscriptionBoundaryMaxAge {
			t.Fatal("the window ended before the events meant to fall in it were asked")
		}
		require.False(t, handedOn(ctx, e, "primary-owner", "b1", "client"), "an event in the failed window")
		require.False(t, handedOn(ctx, e, "primary-owner", "b1", "self"), "not even the primary account's rows: nobody knows who the owner is")
	}
	require.Equal(t, 1, warnings(), "the failed window is said once")

	time.Sleep(time.Until(at.Add(subscriptionBoundaryMaxAge + 100*time.Millisecond)))
	require.True(t, handedOn(ctx, e, "primary-owner", "b1", "client"), "the first event after the window reads again")
	require.True(t, handedOn(ctx, e, "primary-owner", "b1", "self"))
	require.Equal(t, 1, warnings(), "a window with no failure says nothing")
}

// WHOM THE GATE JUDGES (Task B7 addendum). The automation's owner, by their
// STORED role: the scheduler runs an automation under a borrow of its owner
// (automations.AuthorContext), never the session it was authored from, so the
// person's own session is not there to vouch for a role and the row decides,
// read again every window. The actor on the context the gate is asked on is
// never the one judged, and the cluster's own actors and the operator
// credential are not judged at all and cost nothing.
func TestTheTriggerGateJudgesTheOwnerByTheirStoredRole(t *testing.T) {
	e := boundaryCast(t)
	seedPrincipal(t, e, "author", auth.RoleDeveloper)

	require.False(t, handedOn(ownSession(t, e, "member", clientOwnerRole), e, "author", "b1", "third"),
		"the author is judged, not the client member whose session the gate was asked on")
	require.True(t, handedOn(ownSession(t, e, "primary-owner", auth.RoleOwner), e, "member", "b1", "third"),
		"and a client member's automation is not judged, whoever asks")

	seedPrincipal(t, e, "author", auth.Role("viewer"))
	gateWithin(t, true, "the author's row now says viewer", func() bool { return handed(e, "author", "b1", "third") })
	seedPrincipal(t, e, "author", auth.RoleAdmin)
	gateWithin(t, false, "the author's row says admin again", func() bool { return handed(e, "author", "b1", "third") })

	log := &streamStatements{}
	e.database().AddQueryHook(log)
	ctx := log.on(context.Background())
	for _, owner := range []string{auth.OperatorSubject, "system:edge-publish", auth.LocalDevSubject} {
		require.True(t, handedOn(ctx, e, owner, "b1", "third"), "%s is not a person the boundary judges", owner)
		window, _ := authoredWindow(t, e, owner)
		require.Nil(t, window, "%s was given a memo", owner)
	}
	require.Empty(t, log.all(), "nobody the boundary never judges costs a read")

	// A context that refuses a borrow keeps its own actor: a role test's keeps
	// the tester, here a client member, whom the boundary would not judge.
	// The owner cannot be judged on it, so nothing with an account is handed
	// over. The scheduler never asks on such a context; this is the gate not
	// trusting that.
	claims := map[string]any{"sub": userRef("member"), "class": auth.RoleTestClass}
	roleTest := auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), &auth.AccessContext{UserId: userRef("member"), Role: clientOwnerRole})
	require.True(t, auth.IsRoleTestContext(roleTest), "precondition: a role test's context")
	require.False(t, handedOn(roleTest, e, "dev", "b1", "third"), "the tester was judged in the owner's place")
}

// THE GATE FORGETS AN OWNER WHOSE WINDOW HAS PASSED (Task FX1, Task B7's
// report). An owner's memo answers nothing once its window has passed (their
// next event replaces its child), so keeping it would only grow a long-lived
// node by one memo, and the last window's answers, for every person whose
// automation an event ever reached. The next sweep drops exactly those memos
// and keeps one whose window has not passed; forgetting changes no answer, as
// the owner's next event reads from rows again, which it would have done
// anyway.
func TestTheTriggerGateForgetsAnOwnerWhoseWindowHasPassed(t *testing.T) {
	e := boundaryCast(t)

	require.False(t, handed(e, "dev", "b1", "third"), "dev is in no client account")
	devWindow, devAt := authoredWindow(t, e, "dev")
	require.NotNil(t, devWindow)
	time.Sleep(time.Until(devAt.Add(800 * time.Millisecond)))
	require.True(t, handed(e, "primary-owner", "b1", "client"), "primary-owner is a Developer of client")
	ownerWindow, ownerAt := authoredWindow(t, e, "primary-owner")
	require.NotNil(t, ownerWindow)

	// Past dev's window and inside primary-owner's: the next event, anybody's,
	// sweeps.
	time.Sleep(time.Until(devAt.Add(subscriptionBoundaryMaxAge + 300*time.Millisecond)))
	require.True(t, handed(e, "adm", "b1", "self"), "a row of the primary account")
	if time.Since(ownerAt) >= subscriptionBoundaryMaxAge {
		t.Fatalf("primary-owner's window passed before the sweep this test asks about (%s); the machine was too slow for its timing", time.Since(ownerAt))
	}
	window, _ := authoredWindow(t, e, "dev")
	require.Nil(t, window, "dev's memo outlived its window")
	window, _ = authoredWindow(t, e, "primary-owner")
	require.Same(t, ownerWindow, window, "primary-owner's window has not passed, and its answers were dropped")

	// Forgetting changed no answer.
	require.False(t, handed(e, "dev", "b1", "third"))
	require.True(t, handed(e, "dev", "b1", "self"))
	require.True(t, handed(e, "primary-owner", "b1", "client"))
}
