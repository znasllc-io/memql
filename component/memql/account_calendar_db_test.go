package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/metrics"
)

// The shared account calendar (account_calendar.go) against a real database:
// who reads and writes an account's shared events, on every path a row leaves
// by, on another replica, in the cache, on a live stream and in an authored
// automation's trigger.
//
// THE CAST is boundaryCast's (client approval tests): the cluster owner
// primary-owner, who holds the previous owner's Developer place in "client";
// client-owner, the owner of "client" and "third"; and the primary people dev,
// adm and own2, who are in no account. calendarCast adds:
//
//   - "client" lists Calendar among its apps; "third" and "other" do not;
//   - developer-a and developer-b are Developers of "client";
//   - member is a Member of "client" whose apps the account listed: Calendar;
//   - stranger is a Member of "client" whose apps the account listed without
//     Calendar;
//   - dev is placed in "client" as a Developer, adm as a Viewer;
//   - dev2, a primary developer, is in no account;
//   - teammate (cluster role writer) is in a custom group of "client" and
//     holds no place in it: the account is in their scope, and their own role
//     opens Calendar and its data, so of every rule that decides an account's
//     rows only the calendar's own (a role in the account) holds them back.

const (
	calendarWindowStart = "2026-11-10T00:00:00Z"
	calendarWindowEnd   = "2026-11-11T00:00:00Z"
)

func calendarCast(t *testing.T) *MemQLEngine {
	t.Helper()
	e, _, _ := hierarchyFixture(t)
	seedCalendarCast(t, e)
	return e
}

// seedCalendarCast writes calendarCast's additions through e, so a test over
// two engines can seed through one and read through the other.
func seedCalendarCast(t *testing.T, e *MemQLEngine) {
	t.Helper()
	seedBoundaryCast(t, e)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	_, err := accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "apps", "apps": []string{"app:deployables", "app:email", calendarApp}})
	require.NoError(t, err, "the primary owner lists Calendar among the client's apps")
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"developer-a", "developer-b"}, "role": "developer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member", "apps": []string{calendarApp}})
	require.NoError(t, err)
	// A manager brings a person from outside the cluster's staff in through an
	// invitation, so stranger's place is written directly: a Member of client
	// whose apps the account listed, without Calendar.
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-stranger", map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":stranger",
		"accountId": conceptAccount + ":client", "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(auth.AccountMember), "addedBy": "client-owner", "allowedApps": []string{"app:email"},
	})
	placeStaff(t, e, "client", "dev", auth.AccountDeveloper)
	placeStaff(t, e, "client", "adm", auth.AccountViewer)
	seedPrincipal(t, e, "teammate", auth.RoleWriter)
	seedGroup(t, e, "client-team", "Client team", "custom", "client")
	seedMembership(t, e, "client-team", "teammate", "active")
}

// calendarCall runs one named construct (kind is query, mutation or builtin)
// as ctx and returns its rows.
func calendarCall(t *testing.T, e *MemQLEngine, ctx context.Context, kind, name string, args map[string]any) ([]map[string]any, error) {
	t.Helper()
	call, err := langparser.RenderCall(name, args)
	require.NoError(t, err)
	res, err := e.Execute(ctx, kind+" "+call)
	if err != nil {
		return nil, err
	}
	return MaterializeRows(res.OutputPayload()), nil
}

// publishCalendarEvent creates one event in account's shared calendar as ctx.
func publishCalendarEvent(t *testing.T, e *MemQLEngine, ctx context.Context, account, id, title string) error {
	t.Helper()
	_, err := calendarCall(t, e, ctx, "mutation", "createAccountCalendarEvent", map[string]any{
		"accountId": account, "eventId": id, "title": title, "startsAt": "2026-11-10T09:00:00Z",
	})
	return err
}

// calendarWindow is the bare ids of the events a bound read of account's
// calendar for the test's day returns to ctx.
func calendarWindow(t *testing.T, e *MemQLEngine, ctx context.Context, account string) map[string]bool {
	t.Helper()
	call, err := langparser.RenderCall("accountCalendarEventsInWindow", map[string]any{
		"accountId": account, "windowStart": calendarWindowStart, "windowEnd": calendarWindowEnd, "includeSeries": true,
	})
	require.NoError(t, err)
	return rootsVisibleTo(t, e, ctx, "query "+call)
}

// calendarDetail is the event a by-id read of account's calendar returns to ctx, nil for none.
func calendarDetail(t *testing.T, e *MemQLEngine, ctx context.Context, account, id string) map[string]any {
	t.Helper()
	rows, err := calendarCall(t, e, ctx, "query", "accountCalendarEventById", map[string]any{"accountId": account, "eventId": id})
	require.NoError(t, err)
	require.LessOrEqual(t, len(rows), 1)
	if len(rows) == 0 {
		return nil
	}
	return rows[0]
}

// calendarOccurrences pages account's calendar for the test's day through the
// OS's builtin, as ctx: the occurrence ids, or the refusal.
func calendarOccurrences(t *testing.T, e *MemQLEngine, ctx context.Context, account string) (map[string]bool, error) {
	t.Helper()
	rows, err := calendarCall(t, e, ctx, "builtin", "calendarOccurrencesInWindow", map[string]any{
		"accountId": account, "windowStart": calendarWindowStart, "windowEnd": calendarWindowEnd,
	})
	if err != nil {
		return nil, err
	}
	require.Len(t, rows, 1)
	out := map[string]bool{}
	occurrences, _ := rows[0]["occurrences"].([]any)
	for _, raw := range occurrences {
		occurrence, _ := raw.(map[string]any)
		out[BareShortId(stringFromAny(occurrence["id"]))] = true
	}
	return out, nil
}

// storedCalendarEvent is the stored newest payload of one event, read around
// every rule.
func storedCalendarEvent(t *testing.T, e *MemQLEngine, id string) map[string]any {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), accountCalendarConcept, id)
	require.NoError(t, err)
	require.True(t, found, "%s was not stored", id)
	return accountRowPayload(row)
}

// rawCalendarWrite is a raw insert onto an event's id: the write that names
// no construct, an update when the id already has a row.
func rawCalendarWrite(t *testing.T, e *MemQLEngine, ctx context.Context, id string, payload map[string]any) error {
	t.Helper()
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	_, err = e.Execute(ctx, fmt.Sprintf(`insert(%s, id=%s, payload=%s)`, langparser.QuoteString(accountCalendarConcept), langparser.QuoteString(id), string(encoded)))
	return err
}

// hasCalendarTerm reports whether a result-cache key carries the shared
// calendar's term (planCacheSignature). The term leads a key or follows
// another term's separator; the plan text itself names the concept, whose id
// also contains "calendar:".
func hasCalendarTerm(signature string) bool {
	return strings.HasPrefix(signature, "calendar:") || strings.Contains(signature, "\x1fcalendar:")
}

func operatorCredential() context.Context {
	claims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	return auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims))
}

// A person reads and writes an account's shared calendar exactly where the
// account gave them Calendar: a client's own people by the role and apps the
// account gave them, primary staff only where the account placed them. The
// cluster-owner arm of the tier and a primary person's rank open nothing.
func TestTheSharedCalendarIsReadAndWrittenByTheAccountsCalendarUsers(t *testing.T) {
	e := calendarCast(t)
	owner := ownSession(t, e, "client-owner", clientOwnerRole)
	require.NoError(t, publishCalendarEvent(t, e, owner, "client", "e-owner", "Client review"))

	for _, c := range []struct {
		who          string
		role         auth.Role
		reads, write bool
		why          string
	}{
		{"client-owner", clientOwnerRole, true, true, "the account's owner, with Calendar among its apps"},
		{"developer-a", clientOwnerRole, true, true, "a Developer of the account receives its apps"},
		{"member", clientOwnerRole, true, true, "a Member whose listed apps hold Calendar"},
		{"stranger", clientOwnerRole, false, false, "a Member whose listed apps leave Calendar out"},
		{"dev", auth.RoleDeveloper, true, true, "a primary developer the account placed as a Developer"},
		{"adm", auth.RoleAdmin, true, false, "a primary admin the account placed as a Viewer reads and changes nothing"},
		{"primary-owner", auth.RoleOwner, true, true, "the cluster owner, in the account by the previous owner's Developer place"},
		{"dev2", auth.RoleDeveloper, false, false, "a primary developer the account did not place"},
		{"own2", auth.RoleOwner, false, false, "an owner-role person the account did not place: the tier's cluster-owner arm opens nothing"},
		{"teammate", auth.RoleWriter, false, false, "in a group of the account but holding no place in it"},
	} {
		t.Run(c.who, func(t *testing.T) {
			ctx := ownSession(t, e, c.who, c.role)
			require.Equal(t, c.reads, calendarWindow(t, e, ctx, "client")["e-owner"], "the day's events: %s", c.why)
			require.Equal(t, c.reads, calendarDetail(t, e, ownSession(t, e, c.who, c.role), "client", "e-owner") != nil, "the event's detail: %s", c.why)
			require.Equal(t, c.reads, rootsVisibleTo(t, e, ownSession(t, e, c.who, c.role), rawRead(accountCalendarConcept))["e-owner"], "an unbound read: %s", c.why)
			occurrences, err := calendarOccurrences(t, e, ownSession(t, e, c.who, c.role), "client")
			if c.reads {
				require.NoError(t, err, "the agenda: %s", c.why)
				require.True(t, occurrences["e-owner"], "the agenda: %s", c.why)
			} else {
				require.ErrorIs(t, err, ErrOrganizationRowForbidden, "the agenda refuses a calendar that is not theirs: %s", c.why)
			}
			err = publishCalendarEvent(t, e, ownSession(t, e, c.who, c.role), "client", "e-by-"+c.who, "By "+c.who)
			if c.write {
				require.NoError(t, err, "publishing: %s", c.why)
				require.Equal(t, c.who, BareShortId(stringFromAny(storedCalendarEvent(t, e, "e-by-"+c.who)["ownerUserId"])), "the author is the publisher")
			} else {
				require.Error(t, err, "publishing: %s", c.why)
			}
			_, err = calendarCall(t, e, ownSession(t, e, c.who, c.role), "mutation", "updateAccountCalendarEvent", map[string]any{
				"accountId": "client", "eventId": "e-owner", "payload": map[string]any{"location": "Room " + c.who},
			})
			if c.write {
				require.NoError(t, err, "editing: %s", c.why)
				require.Equal(t, "Room "+c.who, storedCalendarEvent(t, e, "e-owner")["location"])
			} else {
				require.Error(t, err, "editing: %s", c.why)
			}
		})
	}

	// An account that does not list Calendar has no calendar for its people,
	// its owner included, and its events reach nobody but the cluster.
	seedRowIn(t, e, accountCalendarConcept, "e-third", "ownerUserId", userRef("client-owner"), conceptAccount+":third", map[string]any{
		"title": "Third planning", "startsAt": "2026-11-10T11:00:00Z", "source": "native", "deleted": false,
	})
	require.False(t, calendarWindow(t, e, owner, "third")["e-third"], "third lists no Calendar")
	require.Error(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "third", "e-third-2", "Not here"))

	// The primary account has no shared calendar.
	require.Error(t, publishCalendarEvent(t, e, ownSession(t, e, "primary-owner", auth.RoleOwner), "self", "e-self", "Primary"))

	// An event recording no account is shared through no calendar: the engine
	// never stores one, and one inserted around it is read by nobody the rule
	// binds, its author included.
	seedRowIn(t, e, accountCalendarConcept, "e-untied", "ownerUserId", userRef("client-owner"), "", map[string]any{
		"title": "Untied", "startsAt": "2026-11-10T12:00:00Z", "source": "native", "deleted": false,
	})
	require.False(t, rootsVisibleTo(t, e, ownSession(t, e, "client-owner", clientOwnerRole), rawRead(accountCalendarConcept))["e-untied"], "its author")
	require.True(t, rootsVisibleTo(t, e, operatorCredential(), rawRead(accountCalendarConcept))["e-untied"], "the operator credential, whom the rule does not bind")
}

// A page of a read that spans accounts comes back full: the rule is in the
// SQL, so the rows of a calendar the reader may not open are cut before the
// page's window, not after it. teammate may open "aardvark"'s calendar and
// not "client"'s, although "client" is in their account scope, so no other
// rule cuts client's events in SQL for them.
func TestAPageOfTheSharedCalendarComesBackFull(t *testing.T) {
	e := calendarCast(t)
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "aardvark", "Aardvark")
	seedGroup(t, e, "acct-aardvark", "Aardvark", "account", "aardvark")
	seedMembership(t, e, "acct-aardvark", "client-owner", "active")
	_, err := accessChange(t, e, "primary-owner", auth.RoleOwner, "aardvark", map[string]any{"operation": "apps", "apps": []string{calendarApp}})
	require.NoError(t, err)
	placeStaff(t, e, "aardvark", "teammate", auth.AccountMember)

	readable := map[string]bool{}
	for i := 0; i < 15; i++ {
		seedRowIn(t, e, accountCalendarConcept, fmt.Sprintf("e-client-%02d", i), "ownerUserId", userRef("client-owner"), conceptAccount+":client", map[string]any{
			"title": fmt.Sprintf("Sync %02d", i), "startsAt": "2026-11-10T09:00:00Z", "source": "native", "deleted": false,
		})
		if i < 12 {
			id := fmt.Sprintf("e-aardvark-%02d", i)
			readable[id] = true
			seedRowIn(t, e, accountCalendarConcept, id, "ownerUserId", userRef("client-owner"), conceptAccount+":aardvark", map[string]any{
				"title": fmt.Sprintf("Sync %02d", i), "startsAt": "2026-11-10T09:00:00Z", "source": "native", "deleted": false,
			})
		}
	}
	reader := func() context.Context { return ownSession(t, e, "teammate", auth.RoleWriter) }
	first, next := searchPage(t, e, reader(), accountCalendarConcept, "Sync", "")
	require.Len(t, first, 10, "a full first page: client's events were cut in SQL, before the window")
	require.NotEmpty(t, next)
	second, after := searchPage(t, e, reader(), accountCalendarConcept, "Sync", next)
	require.Len(t, second, 2)
	require.Empty(t, after)
	for _, id := range append(first, second...) {
		require.True(t, readable[id], "%s is not an event of a calendar teammate may open", id)
		delete(readable, id)
	}
	require.Empty(t, readable, "every readable event once")
}

// Two Calendar users editing one event at once never silently undo each
// other: every edit is a read-merge of the whole row, and the write fence
// makes the loser of a race fail loudly instead of storing a row merged from a
// stale read.
func TestRacingEditsOfASharedEventNeverUndoEachOther(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-race", "Race"))
	edit := func(user, field, value string) error {
		_, err := calendarCall(t, e, ownSession(t, e, user, clientOwnerRole), "mutation", "updateAccountCalendarEvent", map[string]any{
			"accountId": "client", "eventId": "e-race", "payload": map[string]any{field: value},
		})
		return err
	}
	const rounds = 40
	var lost, fenced int
	for round := 0; round < rounds; round++ {
		location, notes := fmt.Sprintf("Room %d", round), fmt.Sprintf("Agenda %d", round)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() { defer wg.Done(); <-start; errA = edit("developer-a", "location", location) }()
		go func() { defer wg.Done(); <-start; errB = edit("developer-b", "notes", notes) }()
		close(start)
		wg.Wait()
		for _, err := range []error{errA, errB} {
			if err != nil {
				require.ErrorIs(t, err, ErrRowVersionChanged, "an edit failed for a reason other than losing the race")
				fenced++
			}
		}
		stored := storedCalendarEvent(t, e, "e-race")
		if errA == nil && stored["location"] != location {
			lost++
		}
		if errB == nil && stored["notes"] != notes {
			lost++
		}
	}
	t.Logf("%d rounds, %d edits refused by the fence", rounds, fenced)
	require.Zero(t, lost, "%d edits were reported successful and the stored event does not show them", lost)
}

// Publishing to the account's calendar shares the event with the account's
// Calendar users: the developer-peer privacy that keeps one Developer's rows
// from another does not hide a peer's event, in SQL or in the row gate.
func TestAPeersEventIsSharedWithTheWholeAccount(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "developer-b", clientOwnerRole), "client", "e-peer", "Peer standup"))
	reader := ownSession(t, e, "developer-a", clientOwnerRole)
	require.True(t, calendarWindow(t, e, reader, "client")["e-peer"], "the bound read, cut in SQL")
	require.True(t, gateAdmitsStored(t, e, ownSession(t, e, "developer-a", clientOwnerRole), accountCalendarConcept, "e-peer"), "the row gate")
	_, err := calendarCall(t, e, ownSession(t, e, "developer-a", clientOwnerRole), "mutation", "updateAccountCalendarEvent", map[string]any{
		"accountId": "client", "eventId": "e-peer", "payload": map[string]any{"location": "Room 4"},
	})
	require.NoError(t, err, "a Developer edits a peer's event")
	require.Equal(t, "developer-b", BareShortId(stringFromAny(storedCalendarEvent(t, e, "e-peer")["ownerUserId"])), "the edit keeps its author")
}

// The person who published an event and then lost Calendar, and then their
// place, reads nothing of it on any path and cannot change it; the account's
// Calendar users still read it.
func TestAuthorshipConfersNoResidualAccess(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "member", clientOwnerRole), "client", "e-member", "Member's review"))
	stored := storedCalendarEvent(t, e, "e-member")
	raw, err := json.Marshal(stored)
	require.NoError(t, err)
	access := func() *auth.AccessContext {
		ac, _ := auth.AccessFromContext(ownSession(t, e, "member", clientOwnerRole))
		return ac
	}
	requireNothing := func(when string) {
		t.Helper()
		ctx := func() context.Context { return ownSession(t, e, "member", clientOwnerRole) }
		require.False(t, calendarWindow(t, e, ctx(), "client")["e-member"], "%s: the day's events", when)
		require.Nil(t, calendarDetail(t, e, ctx(), "client", "e-member"), "%s: the detail", when)
		require.False(t, rootsVisibleTo(t, e, ctx(), rawRead(accountCalendarConcept))["e-member"], "%s: an unbound read", when)
		_, err := calendarOccurrences(t, e, ctx(), "client")
		require.ErrorIs(t, err, ErrOrganizationRowForbidden, "%s: the agenda", when)
		require.False(t, gateAdmitsStored(t, e, ctx(), accountCalendarConcept, "e-member"), "%s: the row gate", when)
		require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(e.SubscriptionRankContext(ownSessionContext(t, context.Background(), "member", clientOwnerRole)), access(), accountCalendarConcept, "e-member", raw), "%s: a live event", when)
		_, err = calendarCall(t, e, ctx(), "mutation", "updateAccountCalendarEvent", map[string]any{
			"accountId": "client", "eventId": "e-member", "payload": map[string]any{"title": "Still mine?"},
		})
		require.Error(t, err, "%s: an edit", when)
		_, err = calendarCall(t, e, ctx(), "mutation", "deleteAccountCalendarEvent", map[string]any{"accountId": "client", "eventId": "e-member"})
		require.Error(t, err, "%s: a removal", when)
		require.Equal(t, "Member's review", storedCalendarEvent(t, e, "e-member")["title"])
		require.NotEqual(t, true, storedCalendarEvent(t, e, "e-member")["deleted"])
		require.True(t, calendarWindow(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client")["e-member"], "%s: the account's Calendar users still read it", when)
	}

	require.True(t, calendarWindow(t, e, ownSession(t, e, "member", clientOwnerRole), "client")["e-member"], "precondition: the author reads it")
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member", "apps": []string{"app:email"}})
	require.NoError(t, err)
	requireNothing("Calendar taken away")
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "remove": true})
	require.NoError(t, err)
	requireNothing("the place taken away")
}

// An event's account and author are fixed when it is published, for every
// writer, a raw insert onto an existing id included, and its source is
// native.
func TestAnEventsAccountAndAuthorNeverChange(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-fixed", "Fixed"))
	// primary-owner is in "other" too, as its owner, so a move there is not
	// refused for want of a place in the destination.
	requireUnmoved := func(when string) {
		t.Helper()
		stored := storedCalendarEvent(t, e, "e-fixed")
		require.Equal(t, "client", BareShortId(stringFromAny(stored[accountField])), "%s: the account", when)
		require.Equal(t, "client-owner", BareShortId(stringFromAny(stored["ownerUserId"])), "%s: the author", when)
		require.Equal(t, "native", stored["source"], "%s: the source", when)
	}

	owner := func() context.Context { return ownSession(t, e, "client-owner", clientOwnerRole) }
	cluster := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }

	// A named edit that names another author keeps the stored one.
	_, _ = calendarCall(t, e, owner(), "mutation", "updateAccountCalendarEvent", map[string]any{
		"accountId": "client", "eventId": "e-fixed", "payload": map[string]any{"ownerUserId": "member"},
	})
	requireUnmoved("a named edit naming another author")
	// A named edit that names another calendar is refused.
	_, err := calendarCall(t, e, owner(), "mutation", "updateAccountCalendarEvent", map[string]any{
		"accountId": "other", "eventId": "e-fixed", "payload": map[string]any{"location": "Elsewhere"},
	})
	require.Error(t, err, "a named edit naming another calendar")
	requireUnmoved("a named edit naming another calendar")
	// A raw insert onto the id, by the cluster owner, who may name any owner on
	// a raw write, and who is in both accounts.
	require.Error(t, rawCalendarWrite(t, e, cluster(), "e-fixed", map[string]any{accountField: conceptAccount + ":other"}), "a raw move to another account")
	requireUnmoved("a raw move to another account")
	_ = rawCalendarWrite(t, e, cluster(), "e-fixed", map[string]any{"ownerUserId": userRef("member")})
	requireUnmoved("a raw change of author")
	// Internal origin says trusted Go is writing; the actor is still the person.
	require.Error(t, rawCalendarWrite(t, e, auth.ContextWithInternalOrigin(cluster()), "e-fixed", map[string]any{accountField: conceptAccount + ":other"}), "an internal-origin move")
	requireUnmoved("an internal-origin move")
	require.Error(t, rawCalendarWrite(t, e, owner(), "e-fixed", map[string]any{"source": "externalSync"}), "a change of source")
	requireUnmoved("a change of source")

	// A new event's author is the person creating it, even for the cluster
	// owner, who may name any owner on a raw write.
	err = rawCalendarWrite(t, e, cluster(), "e-forged", map[string]any{
		accountField: conceptAccount + ":client", "ownerUserId": userRef("member"), "title": "Forged",
		"startsAt": "2026-11-10T10:00:00Z", "source": "native", "deleted": false,
	})
	require.Error(t, err, "a new event authored in somebody else's name")
	_, found, readErr := authorityRow(context.Background(), e.database(), accountCalendarConcept, "e-forged")
	require.NoError(t, readErr)
	require.False(t, found, "nothing was stored")
}

// Removing an event is its own verb: setting deleted needs delete on the
// account's data, where an edit needs update.
func TestRemovingAnEventNeedsDelete(t *testing.T) {
	e := calendarCast(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	e.InstallGrantResolution()
	t.Cleanup(func() {
		auth.SetGrantSource(previousGrants)
		auth.SetMembershipSource(previousMembers)
	})
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-remove", "Remove me"))
	writeGrant(t, e, auth.SubjectKindUser, "developer-a", auth.VerbDelete, auth.ResourceData, auth.GrantDeny)
	as := func(user string) context.Context {
		return auth.ContextWithGrantMemo(ownSession(t, e, user, clientOwnerRole))
	}
	_, err := calendarCall(t, e, as("developer-a"), "mutation", "updateAccountCalendarEvent", map[string]any{
		"accountId": "client", "eventId": "e-remove", "payload": map[string]any{"location": "Room 9"},
	})
	require.NoError(t, err, "a person denied delete still edits")
	_, err = calendarCall(t, e, as("developer-a"), "mutation", "deleteAccountCalendarEvent", map[string]any{"accountId": "client", "eventId": "e-remove"})
	require.ErrorIs(t, err, ErrOrganizationRowForbidden, "and does not remove")
	_, err = calendarCall(t, e, as("developer-a"), "mutation", "updateAccountCalendarEvent", map[string]any{
		"accountId": "client", "eventId": "e-remove", "payload": map[string]any{"deleted": true},
	})
	require.ErrorIs(t, err, ErrOrganizationRowForbidden, "nor removes through an edit that sets deleted")
	require.NotEqual(t, true, storedCalendarEvent(t, e, "e-remove")["deleted"])
	rows, err := calendarCall(t, e, as("developer-a"), "builtin", "calendarAccountChoices", nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, []any{true, true, false}, []any{rows[0]["canWrite"], rows[0]["canUpdate"], rows[0]["canDelete"]}, "the OS offers no removal")
	_, err = calendarCall(t, e, as("developer-b"), "mutation", "deleteAccountCalendarEvent", map[string]any{"accountId": "client", "eventId": "e-remove"})
	require.NoError(t, err, "a Developer holding delete removes it")
	require.Equal(t, true, storedCalendarEvent(t, e, "e-remove")["deleted"])
	require.Nil(t, calendarDetail(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-remove"), "a removed event is read by nobody")
}

// The cluster acting for itself and the operator credential are not bound by
// the calendar's rule: they read every account's shared events, as the tier
// lets them read any account's rows, and their keys carry no calendar term.
// They write none of it: an event's author is the person who published it in
// the account.
func TestTheClusterActingAndTheOperatorCredentialAreUnchanged(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-client", "Client"))
	seedRowIn(t, e, accountCalendarConcept, "e-third", "ownerUserId", userRef("client-owner"), conceptAccount+":third", map[string]any{
		"title": "Third", "startsAt": "2026-11-10T11:00:00Z", "source": "native", "deleted": false,
	})
	plan, err := e.parseWithFunctions(`query accountCalendarEventsInWindow(accountId: "client", windowStart: "2026-11-10T00:00:00Z", windowEnd: "2026-11-11T00:00:00Z")`, e.functions, nil, false)
	require.NoError(t, err)
	for _, actor := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"the cluster acting for itself", func() context.Context { return auth.ContextWithSystemActor(context.Background(), "calendar-test") }},
		{"the operator credential", operatorCredential},
		{"a server actor holding the owner role", func() context.Context {
			return auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner})
		}},
	} {
		t.Run(actor.name, func(t *testing.T) {
			require.False(t, calendarRuleBinds(actor.ctx()), "the rule does not bind %s", actor.name)
			seen := rootsVisibleTo(t, e, actor.ctx(), rawRead(accountCalendarConcept))
			require.True(t, seen["e-client"] && seen["e-third"], "%s reads every account's events: %v", actor.name, sortedIDs(seen))
			require.True(t, calendarWindow(t, e, actor.ctx(), "client")["e-client"], "%s, a bound read", actor.name)
			require.False(t, hasCalendarTerm(e.planCacheSignature(contextWithAccountScopeMemo(actor.ctx(), e), plan)), "%s keys as before", actor.name)
			require.Error(t, publishCalendarEvent(t, e, actor.ctx(), "client", "e-by-cluster", "Cluster"), "%s publishes nothing", actor.name)
			require.Error(t, rawCalendarWrite(t, e, auth.ContextWithInternalOrigin(actor.ctx()), "e-client", map[string]any{"title": "Changed by " + actor.name}), "%s changes nothing", actor.name)
			require.Equal(t, "Client", storedCalendarEvent(t, e, "e-client")["title"])
		})
	}
}

// calendarAccountChoices lists the active client calendars a person may open,
// sorted by name, with what they may do there; the OS offers exactly these.
func TestCalendarChoicesListTheCalendarsAPersonMayOpen(t *testing.T) {
	e := calendarCast(t)
	// A client account as one is made (dbtest.SeedClientAccount): its owner is
	// a member of its own group, which is what puts it in their account scope.
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "aardvark", "Aardvark")
	seedGroup(t, e, "acct-aardvark", "Aardvark", "account", "aardvark")
	seedMembership(t, e, "acct-aardvark", "client-owner", "active")
	_, err := accessChange(t, e, "primary-owner", auth.RoleOwner, "aardvark", map[string]any{"operation": "apps", "apps": []string{calendarApp}})
	require.NoError(t, err)
	choices := func(user string, role auth.Role) []map[string]any {
		t.Helper()
		rows, err := calendarCall(t, e, ownSession(t, e, user, role), "builtin", "calendarAccountChoices", nil)
		require.NoError(t, err)
		return rows
	}
	type flags struct{ write, update, remove bool }
	requireChoice := func(row map[string]any, account, name string, want flags) {
		t.Helper()
		require.Equal(t, conceptAccount+":"+account, canonicalAccountID(stringFromAny(row["accountId"])), "the choice names the account")
		require.Equal(t, name, row["name"])
		require.Equal(t, want, flags{row["canWrite"] == true, row["canUpdate"] == true, row["canDelete"] == true}, "%s's flags", name)
	}

	owner := choices("client-owner", clientOwnerRole)
	require.Len(t, owner, 2, "client-owner owns third too, which lists no Calendar")
	requireChoice(owner[0], "aardvark", "Aardvark", flags{true, true, true})
	requireChoice(owner[1], "client", "Client", flags{true, true, true})

	viewer := choices("adm", auth.RoleAdmin)
	require.Len(t, viewer, 1)
	requireChoice(viewer[0], "client", "Client", flags{false, false, false})

	require.Empty(t, choices("stranger", clientOwnerRole), "a Member without Calendar")
	require.Empty(t, choices("dev2", auth.RoleDeveloper), "a primary developer in no account")
	require.Empty(t, choices("own2", auth.RoleOwner), "an owner-role person in no account")

	rows, err := calendarCall(t, e, operatorCredential(), "builtin", "calendarAccountChoices", nil)
	require.NoError(t, err)
	require.Empty(t, rows, "the operator credential opens no shared calendar")

	// Archived, the account offers no calendar to anybody.
	seedAuthorityFixture(t, e, conceptAccount, "aardvark", map[string]any{"ownerUserId": "client-owner", "name": "Aardvark", "status": "archived", "domainStatus": "unverified", "allowedApps": []string{calendarApp}})
	owner = choices("client-owner", clientOwnerRole)
	require.Len(t, owner, 1)
	requireChoice(owner[0], "client", "Client", flags{true, true, true})
}

// canonicalAccountID is the canonical spelling of an account id the wire may
// hand back bare, for the assertion above.
func canonicalAccountID(raw string) string {
	if bare, err := BareAccountID(raw); err == nil {
		return conceptAccount + ":" + bare
	}
	return raw
}

// Two engines over one database give one answer: an event published on one is
// read on the other, and Calendar taken away on one closes it on the other at
// the next request, with nothing to invalidate.
func TestTheCalendarAnswerCrossesReplicas(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedCalendarCast(t, a)
	require.NoError(t, publishCalendarEvent(t, a, ownSession(t, a, "member", clientOwnerRole), "client", "e-replica", "Replica"))

	onB := func(user string, role auth.Role) bool {
		t.Helper()
		return calendarWindow(t, b, ownSession(t, b, user, role), "client")["e-replica"]
	}
	require.True(t, onB("developer-a", clientOwnerRole), "read on the other replica")
	require.True(t, onB("member", clientOwnerRole), "its author reads it there too")
	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member", "apps": []string{"app:email"}})
	require.NoError(t, err)
	require.False(t, onB("member", clientOwnerRole), "Calendar taken away on one replica closes it on the other at the next read")
	_, err = calendarCall(t, b, ownSession(t, b, "member", clientOwnerRole), "mutation", "updateAccountCalendarEvent", map[string]any{
		"accountId": "client", "eventId": "e-replica", "payload": map[string]any{"title": "Mine"},
	})
	require.Error(t, err, "and refuses their edit there")
	require.False(t, onB("dev2", auth.RoleDeveloper))
	placeStaff(t, a, "client", "dev2", auth.AccountMember)
	require.True(t, onB("dev2", auth.RoleDeveloper), "a place given on one replica opens it on the other")
}

// The result cache keeps a reader's answer apart from what the calendar's rule
// gives them now. A bound read's key names the calendars they may read, which
// a place in the account's own group changes although their account scope does
// not; an unbound read's key asks app:calendar of every account in their scope.
func TestTheCalendarKeyNamesTheCalendarsAPersonMayRead(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-cached", "Cached"))
	plan, err := e.parseWithFunctions(`query accountCalendarEventsInWindow(accountId: "client", windowStart: "2026-11-10T00:00:00Z", windowEnd: "2026-11-11T00:00:00Z")`, e.functions, nil, false)
	require.NoError(t, err)
	require.True(t, treeHasCalendarRule(plan.Root), "precondition: the bound read carries the calendar's node")
	key := func(user string, role auth.Role) string {
		return e.planCacheSignature(contextWithAccountScopeMemo(ownSessionContext(t, context.Background(), user, role), e), plan)
	}

	// teammate is in the account's scope and holds no place in it; their
	// cluster role opens Calendar and its data wherever an account they are in
	// lists it, so nothing about their apps or their scope changes when they
	// are placed: only the calendar's rule sees the place.
	require.False(t, calendarWindow(t, e, ownSession(t, e, "teammate", auth.RoleWriter), "client")["e-cached"], "precondition: no place, no calendar")
	before := key("teammate", auth.RoleWriter)
	require.True(t, hasCalendarTerm(before), "a person the rule binds: %q", before)
	placeStaff(t, e, "client", "teammate", auth.AccountMember)
	require.True(t, calendarWindow(t, e, ownSession(t, e, "teammate", auth.RoleWriter), "client")["e-cached"], "placed, they read it")
	require.NotEqual(t, before, key("teammate", auth.RoleWriter), "the bound read's key moved with the place")

	// An unbound read is cached, and Calendar taken away must miss it.
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("", true) }
	raw := rawRead(accountCalendarConcept)
	require.True(t, rootsVisibleTo(t, e, ownSession(t, e, "member", clientOwnerRole), raw)["e-cached"])
	start := hits()
	require.True(t, rootsVisibleTo(t, e, ownSession(t, e, "member", clientOwnerRole), raw)["e-cached"])
	require.Equal(t, start+1, hits(), "precondition: the second unbound read is answered from the cache")
	// Calendar alone is taken away: member keeps their place and their role,
	// and no other app changes, so only the key's app:calendar decision moves.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member", "apps": []string{}})
	require.NoError(t, err)
	start = hits()
	require.False(t, rootsVisibleTo(t, e, ownSession(t, e, "member", clientOwnerRole), raw)["e-cached"], "Calendar taken away, the unbound read returns nothing")
	require.Equal(t, start, hits(), "and was not answered from the cache")
}

// An unbound read of the shared calendar carries no calendar node, and the
// rule still decides its rows in the row gate, so its key carries the
// calendar's term as a bound read's does (review R1, finding F2; final fix
// wave FW-A, item 2). teammate is in the account's scope through a custom
// group of it and holds no place in it: being placed changes the calendar's
// answer and neither their scope nor any decision the organization fingerprint
// asks, so before the term an unbound read cached without the event was served
// after the place, still without it, until the entry expired.
func TestAnUnboundReadOfTheSharedCalendarMissesOnceAPlaceIsGiven(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-unbound", "Unbound"))
	raw := rawRead(accountCalendarConcept)
	plan, err := e.parseWithFunctions(raw, e.functions, nil, false)
	require.NoError(t, err)
	require.True(t, planIsUnbound(plan), "precondition: the raw read binds no concept")
	require.False(t, treeHasCalendarRule(plan.Root), "precondition: so it carries no calendar node")
	key := func(ctx context.Context) string {
		return e.planCacheSignature(contextWithAccountScopeMemo(ctx, e), plan)
	}
	teammate := func() context.Context { return ownSession(t, e, "teammate", auth.RoleWriter) }
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("", true) }

	before := key(ownSessionContext(t, context.Background(), "teammate", auth.RoleWriter))
	require.False(t, rootsVisibleTo(t, e, teammate(), raw)["e-unbound"], "precondition: no place, no calendar")
	start := hits()
	require.False(t, rootsVisibleTo(t, e, teammate(), raw)["e-unbound"])
	require.Equal(t, start+1, hits(), "precondition: the second unbound read is answered from the cache")

	placeStaff(t, e, "client", "teammate", auth.AccountMember)
	require.True(t, calendarWindow(t, e, teammate(), "client")["e-unbound"], "placed, a bound read shows the event")
	start = hits()
	require.True(t, rootsVisibleTo(t, e, teammate(), raw)["e-unbound"], "placed, the unbound read shows the event, not the entry cached before the place")
	require.Equal(t, start, hits(), "and was not answered from the cache")

	// The key: the calendar's term, moving with the place, for a person the
	// rule binds; an actor the rule does not bind keeps the key it had.
	require.True(t, hasCalendarTerm(before), "an unbound read by a person the rule binds carries the calendar's term: %q", before)
	require.NotEqual(t, before, key(ownSessionContext(t, context.Background(), "teammate", auth.RoleWriter)), "the unbound read's key moved with the place")
	require.False(t, hasCalendarTerm(key(operatorCredential())), "the operator credential's unbound read gains no calendar term")
}

// A live event of the shared calendar reaches a stream only when its person
// may read the event now.
func TestALiveCalendarEventReachesOnlyItsCalendarUsers(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-live", "Live"))
	raw, err := json.Marshal(storedCalendarEvent(t, e, "e-live"))
	require.NoError(t, err)
	admit := func(stream context.Context) SubscriptionAdmission {
		t.Helper()
		ac, _ := auth.AccessFromContext(stream)
		return AdmitSubscriptionRow(e.SubscriptionRankContext(stream), ac, accountCalendarConcept, "e-live", raw)
	}
	for user, role := range map[string]auth.Role{"developer-a": clientOwnerRole, "member": clientOwnerRole, "dev": auth.RoleDeveloper, "adm": auth.RoleAdmin} {
		require.Equal(t, SubscriptionAdmit, admit(ownSessionContext(t, context.Background(), user, role)), "%s has Calendar in the account", user)
	}
	for user, role := range map[string]auth.Role{"stranger": clientOwnerRole, "dev2": auth.RoleDeveloper, "own2": auth.RoleOwner, "teammate": auth.RoleWriter} {
		require.Equal(t, SubscriptionDeny, admit(ownSessionContext(t, context.Background(), user, role)), "%s does not", user)
	}
	require.Equal(t, SubscriptionAdmit, admit(operatorCredential()), "the operator credential is not bound by the rule")
}

// An authored automation is handed an event of the shared calendar only when
// the person it runs as may read it.
func TestAnAuthoredAutomationIsHandedOnlyCalendarEventsItsAuthorMayRead(t *testing.T) {
	e := calendarCast(t)
	require.NoError(t, publishCalendarEvent(t, e, ownSession(t, e, "client-owner", clientOwnerRole), "client", "e-trigger", "Trigger"))
	stored := storedCalendarEvent(t, e, "e-trigger")
	// The author is judged as the run is made, under a borrow of them, which
	// reads their stored role: the cast's client people carry "viewer", which
	// this test catalog does not resolve for a borrow, so the client authors
	// here carry writer (the boundary's trigger tests do the same).
	seedPrincipal(t, e, "writer-in", auth.RoleWriter)
	placeStaff(t, e, "client", "writer-in", auth.AccountMember)
	seedPrincipal(t, e, "writer-out", auth.RoleWriter)
	seedPrincipal(t, e, "writer-no-calendar", auth.RoleWriter)
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-writer-no-calendar", map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":writer-no-calendar",
		"accountId": conceptAccount + ":client", "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(auth.AccountMember), "addedBy": "client-owner", "allowedApps": []string{"app:email"},
	})
	allowed := func(owner string) bool {
		return e.AuthoredTriggerAllowed(context.Background(), owner, "", accountCalendarConcept, "e-trigger", stored)
	}
	require.True(t, allowed("writer-in"), "an author with Calendar in the account")
	require.True(t, allowed("dev"), "a primary author the account placed")
	require.False(t, allowed("writer-no-calendar"), "an author in the account without Calendar")
	require.False(t, allowed("writer-out"), "an author in no account")
	require.False(t, allowed("teammate"), "an author in a group of the account who holds no place in it")
	require.False(t, allowed("dev2"), "a primary author the account did not place")
	require.False(t, allowed("own2"), "an owner-role author the account did not place")
	require.True(t, allowed("system:calendar-test"), "the cluster's own actors are not bound by the rule")
}

// Steps 3 and 4 leave the kind alone, and the client boundary does not take it:
// the calendar's own rule decides it.
func TestTheSharedCalendarIsItsOwnRule(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	require.False(t, unplacedRuleConcept(accountCalendarConcept), "the rule for rows with no account leaves a stated kind alone")
	require.False(t, belongsToDeclFor(accountCalendarConcept).EngineManaged(), "the event states its own account")
	require.False(t, accountContentConcept(accountCalendarConcept), "the calendar is not a client boundary kind")
	require.True(t, organizationOwnedConcept(accountCalendarConcept), "the organization rules hold its account and keep its author")
	require.True(t, organizationKind(accountCalendarConcept))
	_, record := recordKinds[accountCalendarConcept]
	require.True(t, record, "a record of what a person published, never something the one-time pass places people for")
	require.False(t, builtKind(accountCalendarConcept))
	_, own := ownRowField(accountCalendarConcept)
	require.False(t, own, "its author has no row of their own here")
	require.Equal(t, calendarApp, organizationApp(accountCalendarConcept))
}
