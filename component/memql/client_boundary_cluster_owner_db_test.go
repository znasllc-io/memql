package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/metrics"
)

// The cluster-owner arm and escape inside a client account
// (client_boundary_cluster_owner.go; the controller's ruling on review R2's
// first finding, final fix wave FW-A item 1). Inside a client account a primary
// person has exactly the role the account gave them, so the tier's
// cluster-owner read arm and the write guard's cluster-owner escape do not
// apply to them on a row recorded under a client account: they read and change
// what a client's own member at that role reads and changes. On the primary
// account and on rows with no account both apply as before, and nobody the
// boundary does not judge sees a change. The one exception is the owner
// role's operator records, the pure cluster-owner tier's kinds (the owner's
// decision "Option A"), which client_boundary_operator_records_db_test.go
// holds; the quotes below are such records.
//
// THE CAST is boundaryCast's: primary-owner (the cluster owner, a Developer of
// "client" after the transfer, the owner of "other"), own2 (a second
// owner-role person in no client account), and the client's own people, all
// Viewers of "client": developer-a, developer-b and member. Each test places
// people as it says.

// tierRowsSelectedBySQL compiles the read a bound query over concept carries
// (the tier enforceRowAuthzOnPlan injects, with the boundary's and the rule's
// nodes beside it), through the plan path's rewrite and lowered for ctx the way
// evaluateExpressionSetWithContext lowers a read, and returns the bare ids,
// among stored, that the compiled filter selects.
func tierRowsSelectedBySQL(t *testing.T, e *MemQLEngine, ctx context.Context, concept string, stored []string) map[string]bool {
	t.Helper()
	plan := &QueryPlan{Root: &constantBoolExpression{value: true}, BoundConcept: concept}
	require.NoError(t, enforceRowAuthzOnPlan(plan))
	require.True(t, plan.RowAuthzInjected, "%s declares a tier", concept)
	require.NoError(t, rewriteFilterFieldRefs(plan.Root))
	ctx = contextWithAccountScopeMemo(contextWithRankScopeMemo(ctx, e), e)
	expr, err := resolveActorReferences(ctx, plan.Root)
	require.NoError(t, err)
	expr = e.resolveCanonicalIdComparisons(ctx, expr)
	expr = e.canonicalizeRelationshipComparisons(ctx, expr, concept)
	expr = e.lowerAccountScope(ctx, e.lowerRankScope(ctx, expr))
	filter, ok := e.tryCompileCombinedFilter(ctx, expr, concept)
	require.True(t, ok, "the injected tier for %s must compile to one SQL filter, or a page is cut after the scan", concept)
	ids := make([]string, 0, len(stored))
	for _, id := range stored {
		ids = append(ids, concept+":"+id)
	}
	var rows []memorynodes.MemoryNode
	q := e.database().NewSelect().Model(&rows).Where("concept = ?", concept).Where("id IN (?)", bun.In(ids))
	if filter.sql != "" {
		q = q.Where(filter.sql, filter.args...)
	}
	require.NoError(t, q.Scan(ctx))
	out := map[string]bool{}
	for _, row := range rows {
		out[BareShortId(row.ID)] = true
	}
	return out
}

// tierRowsAdmittedByTheGate is the bare ids, among stored, the row gate of a
// filtered read admits over the rows as stored (gateAdmitsStored).
func tierRowsAdmittedByTheGate(t *testing.T, e *MemQLEngine, ctx context.Context, concept string, stored []string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, id := range stored {
		if gateAdmitsStored(t, e, ctx, concept, id) {
			out[id] = true
		}
	}
	return out
}

// clusterOwnerArmRows writes the rows this file reads, each owned by member:
// for each kind, one recorded under "client", one under the primary account and
// one recording none, and for the goals one shared with "client" by its list.
// It returns the stored ids by kind.
func clusterOwnerArmRows(t *testing.T, e *MemQLEngine) map[string][]string {
	t.Helper()
	const folder, quote, goal = "v1:library:folder", "v1:commerce:quote", "v1:work:goal"
	for _, row := range []struct{ id, account string }{{"f-client", "client"}, {"f-self", "self"}, {"f-none", ""}} {
		seedRowIn(t, e, folder, row.id, "ownerUserId", userRef("member"), row.account, map[string]any{"name": row.id})
	}
	for _, row := range []struct{ id, account string }{{"q-client", "client"}, {"q-self", "self"}, {"q-none", ""}} {
		seedRowIn(t, e, quote, row.id, "", "", row.account, map[string]any{"status": "draft"})
	}
	for _, row := range []struct {
		id, account string
		list        []string
	}{{"g-client", "client", nil}, {"g-client-shared", "", []string{"client"}}, {"g-self", "self", nil}, {"g-none", "", nil}} {
		extra := map[string]any{"status": "open", "title": row.id}
		if row.list != nil {
			extra["accountIds"] = row.list
		}
		seedRowIn(t, e, goal, row.id, "ownerUserId", userRef("member"), row.account, extra)
	}
	return map[string][]string{
		folder: {"f-client", "f-self", "f-none"},
		quote:  {"q-client", "q-self", "q-none"},
		goal:   {"g-client", "g-client-shared", "g-self", "g-none"},
	}
}

// clientRecorded is the subset of a read's answer recorded under "client".
func clientRecorded(read map[string]bool) map[string]bool {
	out := map[string]bool{}
	for id, ok := range read {
		if ok && (id == "f-client" || id == "q-client" || id == "g-client" || id == "g-client-shared") {
			out[id] = true
		}
	}
	return out
}

// readsOf is what ctx reads of the rows, through the SQL half and the row gate,
// after requiring that the two halves agree on every kind.
func readsOf(t *testing.T, e *MemQLEngine, ctx func() context.Context, who string, rows map[string][]string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for concept, stored := range rows {
		bySQL := tierRowsSelectedBySQL(t, e, ctx(), concept, stored)
		byGate := tierRowsAdmittedByTheGate(t, e, ctx(), concept, stored)
		require.Equal(t, sortedIDs(byGate), sortedIDs(bySQL), "%s, %s: the SQL half and the row gate disagree, so a page would come back short or a row would leak", who, concept)
		for id := range bySQL {
			out[id] = true
		}
	}
	return out
}

func TestAPlacedPrimaryPersonReadsWhatAClientsOwnMemberAtTheSameRoleReads(t *testing.T) {
	e := boundaryCast(t)
	rows := clusterOwnerArmRows(t, e)
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }

	// What a client's own person reads of the client's rows at Member and at
	// Viewer, and what the primary owner reads placed at the same role. A
	// member's private folder and goal and the account's quotes are no row of
	// theirs; the goal the list shares with the account is read through the
	// tier's account arm.
	wantClient := map[string]bool{"g-client-shared": true}
	// The quote is an OPERATOR RECORD (the pure cluster-owner tier), which
	// stays with the owner role at whatever role the account gave him and
	// with no place at all (the owner's decision "Option A";
	// client_boundary_operator_records_db_test.go). So the primary owner reads
	// of the client's rows what its own member at his role reads, and the
	// account's quote besides.
	wantOwnerRole := map[string]bool{"g-client-shared": true, "q-client": true}
	// The primary account's rows and rows that record no account: the
	// cluster-owner arm applies to him as on main. A client's own person is
	// no cluster owner and reads none of them.
	wantPrimary := map[string]bool{"f-self": true, "f-none": true, "q-self": true, "q-none": true, "g-self": true, "g-none": true}

	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner", "developer-b"}, "role": "member"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "primary-owner"), "fixture: the account made him a Member")
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "developer-b"), "fixture: and its own developer-b")
	clientMember := readsOf(t, e, func() context.Context { return ownSession(t, e, "developer-b", clientOwnerRole) }, "a client's own Member", rows)
	require.Equal(t, wantClient, clientMember, "precondition: what a client's own Member reads")
	asMember := readsOf(t, e, owner, "the primary owner, a Member", rows)
	require.Equal(t, wantOwnerRole, clientRecorded(asMember), "placed as a Member, he reads of the client's rows what its own Member reads, and the account's quote")
	for id := range wantPrimary {
		require.True(t, asMember[id], "the primary owner reads %s, a row of the primary account or of none, as on main", id)
	}

	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "viewer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "primary-owner"), "fixture: the account made him a Viewer")
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "developer-a"), "fixture: developer-a is its own Viewer")
	clientViewer := readsOf(t, e, func() context.Context { return ownSession(t, e, "developer-a", clientOwnerRole) }, "a client's own Viewer", rows)
	require.Equal(t, wantClient, clientViewer, "precondition: what a client's own Viewer reads")
	asViewer := readsOf(t, e, owner, "the primary owner, a Viewer", rows)
	require.Equal(t, wantOwnerRole, clientRecorded(asViewer), "placed as a Viewer, he reads of the client's rows what its own Viewer reads, and the account's quote")
	for id := range wantPrimary {
		require.True(t, asViewer[id], "a Viewer of a client account still reads %s as on main", id)
	}

	// A live event is decided by the same row gate (AdmitSubscriptionRow): a
	// member's folder in the client account does not reach his own stream,
	// the primary account's does, and so does the account's quote.
	stream := ownSessionContext(t, context.Background(), "primary-owner", auth.RoleOwner)
	streamActor, _ := auth.AccessFromContext(stream)
	event := func(concept, id string) SubscriptionAdmission {
		t.Helper()
		row, found, err := authorityRow(context.Background(), e.database(), concept, id)
		require.NoError(t, err)
		require.True(t, found)
		return AdmitSubscriptionRow(e.SubscriptionRankContext(stream), streamActor, concept, id, row.Payload)
	}
	require.Equal(t, SubscriptionDeny, event("v1:library:folder", "f-client"), "a client member's folder on his stream")
	require.Equal(t, SubscriptionAdmit, event("v1:commerce:quote", "q-client"), "the client's quote, an operator record, on his stream")
	require.Equal(t, SubscriptionAdmit, event("v1:library:folder", "f-self"), "the primary account's folder on his stream, as on main")

	// The same person borrowed by the server: a borrow carries the writer
	// role, which never had the cluster-owner arm, so it reads the shared goal
	// through the account arm and nothing else, as on main.
	require.Equal(t, wantClient, readsOf(t, e, func() context.Context { return borrowedRequest(e, "primary-owner") }, "the primary owner borrowed", rows))

	// Nobody the boundary does not judge sees a change: the operator
	// credential and the cluster acting for itself read every row, as on main.
	every := map[string]bool{}
	for _, stored := range rows {
		for _, id := range stored {
			every[id] = true
		}
	}
	require.Equal(t, every, readsOf(t, e, operatorCredential, "the operator credential", rows))
	require.Equal(t, every, readsOf(t, e, func() context.Context { return auth.ContextWithSystemActor(context.Background(), "arm-reads") }, "the cluster acting for itself", rows))

	// An owner-role person in no client account: the boundary refuses the
	// client's people's rows, as before, and the arm still opens the primary
	// account's. The account's quote is the owner role's, his too.
	own2 := readsOf(t, e, func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }, "own2", rows)
	require.Equal(t, map[string]bool{"q-client": true}, clientRecorded(own2))
	for id := range wantPrimary {
		require.True(t, own2[id], "own2 reads %s as on main", id)
	}
}

func TestAPlacedPrimaryPersonChangesWhatAClientsOwnMemberAtTheSameRoleChanges(t *testing.T) {
	e := boundaryCast(t)
	const folder, quote, agenda, hours = "v1:library:folder", "v1:commerce:quote", "v1:calendar:calendarEvent", "v1:calendar:bookingHours"
	for _, row := range []struct{ id, owner, account string }{
		{"f-client", "member", "client"}, {"f-client-viewer", "member", "client"}, {"f-own-client", "primary-owner", "client"},
		{"f-self", "member", "self"}, {"f-none", "member", ""},
		{"f-client-operator", "member", "client"}, {"f-client-edge", "member", "client"}, {"f-client-server", "member", "client"},
	} {
		seedRowIn(t, e, folder, row.id, "ownerUserId", userRef(row.owner), row.account, map[string]any{"name": "Folder " + row.id})
	}
	seedRowIn(t, e, quote, "q-client", "", "", "client", map[string]any{
		"status": "draft", "storeId": "store-client", "quoteNumber": "Q-1", "companyGid": "gid://shopify/Company/1", "currencyCode": "USD",
	})
	seedRowIn(t, e, conceptNote, "note-client", "ownerUserId", userRef("member"), "client", map[string]any{"title": "Member's note", "body": "private"})
	for _, row := range []struct{ id, account string }{{"cal-client", "client"}, {"cal-self", "self"}} {
		seedRowIn(t, e, agenda, row.id, "ownerUserId", userRef("member"), row.account, map[string]any{"title": "Dentist", "startsAt": "2026-12-01T10:00:00Z", "source": "native"})
	}
	seedRowIn(t, e, hours, "hours-client", "ownerUserId", userRef("member"), "client", map[string]any{
		"weekday": "mon", "startLocal": "09:00", "endLocal": "17:00", "timezone": "America/Phoenix", "published": true,
	})
	rename := func(ctx context.Context, id, name string) error { return writeOn(e, ctx, renameFolderCall(id, name)) }
	nameOf := func(id string) any { return storedVersionOf(t, e, folder, id)["name"] }
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	clientMember := func() context.Context { return ownSession(t, e, "developer-b", clientOwnerRole) }
	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }

	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner", "developer-b"}, "role": "member"})
	require.NoError(t, err)

	// A row of the client's that is not theirs: refused to both, by the tier,
	// as a client's own Member is refused it. He is told the cluster-owner
	// escape does not apply in the account; nothing is written.
	require.Error(t, rename(clientMember(), "f-client", "By a client's own Member"), "precondition: a client's own Member does not rename another member's folder")
	require.ErrorIs(t, rename(owner(), "f-client", "By the primary owner, a Member"), ErrClientAccountRoleBinds)
	require.Equal(t, "Folder f-client", nameOf("f-client"))
	require.Error(t, writeOn(e, clientMember(), rawInsertOf(t, quote, "q-client", map[string]any{"status": "sent"})), "precondition: nor a quote of the account")
	require.Equal(t, "draft", storedVersionOf(t, e, quote, "q-client")["status"])
	// The quote is an operator record (the pure cluster-owner tier), which
	// stays with the owner role at whatever role the account gave him (the
	// owner's decision "Option A"; client_boundary_operator_records_db_test.go):
	// the escape applies to it, as on the primary account's rows.
	require.NoError(t, writeOn(e, owner(), rawInsertOf(t, quote, "q-client", map[string]any{"status": "sent"})))
	require.Equal(t, "sent", storedVersionOf(t, e, quote, "q-client")["status"])
	// A note is on the owner-only tier, which has no read arm: the escape let
	// him change it blind, by its id (review R2, finding 1).
	require.Error(t, writeOn(e, clientMember(), rawInsertOf(t, conceptNote, "note-client", map[string]any{"title": "Changed"})), "precondition: nor another member's note")
	require.ErrorIs(t, writeOn(e, owner(), rawInsertOf(t, conceptNote, "note-client", map[string]any{"title": "Changed"})), ErrClientAccountRoleBinds)
	require.Equal(t, "Member's note", storedVersionOf(t, e, conceptNote, "note-client")["title"])

	// His own row in the account stays his to change, as a client's own
	// Member's does.
	require.NoError(t, rename(owner(), "f-own-client", "Mine, renamed"))
	require.Equal(t, "Mine, renamed", nameOf("f-own-client"))

	// On the primary account and on a row with no account the escape applies
	// as on main. A client's own person is no cluster owner and has no escape.
	require.NoError(t, rename(owner(), "f-self", "Renamed in the primary account"))
	require.NoError(t, rename(owner(), "f-none", "Renamed with no account"))
	require.Equal(t, "Renamed in the primary account", nameOf("f-self"))
	require.Error(t, rename(clientMember(), "f-none", "By a client's own Member"))

	// A person's own agenda, booking hours and bookings are outside the
	// boundary's kinds, and the escape rewrote them by id (review R2, finding
	// 3): an owner-role person in no client account, and the primary owner
	// placed in it, are refused a client member's entries there; the primary
	// account's entry is changed as before.
	agendaEdit := map[string]any{"title": "Moved", "startsAt": "2026-12-01T10:00:00Z", "source": "native"}
	require.ErrorIs(t, writeOn(e, own2(), rawInsertOf(t, agenda, "cal-client", agendaEdit)), ErrClientAccountRoleBinds)
	require.ErrorIs(t, writeOn(e, owner(), rawInsertOf(t, agenda, "cal-client", agendaEdit)), ErrClientAccountRoleBinds)
	require.Equal(t, "Dentist", storedVersionOf(t, e, agenda, "cal-client")["title"])
	require.ErrorIs(t, writeOn(e, own2(), rawInsertOf(t, hours, "hours-client", map[string]any{"published": false})), ErrClientAccountRoleBinds)
	require.Equal(t, true, storedVersionOf(t, e, hours, "hours-client")["published"])
	require.NoError(t, writeOn(e, own2(), rawInsertOf(t, agenda, "cal-self", agendaEdit)), "the primary account's agenda entry, as on main")
	require.Equal(t, "Moved", storedVersionOf(t, e, agenda, "cal-self")["title"])

	// Nobody the boundary does not judge sees a change: the operator
	// credential and the server's own owner-role actor rename the client's
	// folder, and so does trusted Go stamping internal origin for one write of
	// the placed Member (the guard keeps that escape; the boundary and the
	// role still bind him, a Member may change the account's data).
	require.NoError(t, rename(operatorCredential(), "f-client-operator", "By the operator credential"))
	require.NoError(t, rename(edgePublishContext(), "f-client-edge", "By the edge publisher"))
	require.NoError(t, rename(auth.ContextWithInternalOrigin(owner()), "f-client-server", "By his server code"))

	// As a Viewer the role refuses first, in the Viewer's words, internal
	// origin included, and his own row is still his.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "viewer"})
	require.NoError(t, err)
	require.ErrorIs(t, rename(owner(), "f-client-viewer", "By a Viewer"), ErrClientAccountViewer)
	require.ErrorIs(t, rename(auth.ContextWithInternalOrigin(owner()), "f-client-viewer", "By a Viewer's server code"), ErrClientAccountViewer)
	require.Equal(t, "Folder f-client-viewer", nameOf("f-client-viewer"))
	require.NoError(t, rename(owner(), "f-own-client", "Mine, as a Viewer"))
}

// The arm's lowered answer turns on two facts about the caller: whether the
// boundary judges them, and the role on the context. The result cache key
// carries both (the `boundary:` term is there exactly when the boundary judges
// the caller, and the `actor:` term names the role), so a cached read follows
// the arm without a term of its own. This test changes the judged answer alone:
// one person, on a context whose role the boundary does not take for theirs
// (a stand-in, so their stored role decides), with every other key term held
// still. No constructor makes an owner-role stand-in; it is built here to
// isolate the key.
//
// On an operator record (a quote is one) a third fact decides: whether the
// judged person acts in the owner role by their stored role (the owner's
// decision "Option A", primaryOwnerActs), which the `boundary:` term carries
// too. So the stored role goes writer (not judged), developer (judged, held)
// and owner (judged, the owner role's), and each answer has a key of its own.
func TestTheClusterOwnerArmsKeyMovesWithTheJudgedAnswer(t *testing.T) {
	e := boundaryCast(t)
	const quote = "v1:commerce:quote"
	seedPrincipal(t, e, "flip", auth.RoleWriter)
	placeStaff(t, e, "client", "flip", auth.AccountMember)
	seedRowIn(t, e, quote, "q-flip", "", "", "client", map[string]any{"status": "draft"})
	call := `query quoteById(quoteId: "v1:commerce:quote:q-flip")`
	flip := func() context.Context {
		return contextWithAccountScopeMemo(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "flip", Role: auth.RoleOwner, RoleStandIn: true}), e)
	}
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("quoteById", true) }
	plan, err := e.parseWithFunctions(call, e.functions, nil, false)
	require.NoError(t, err)

	// Stored as a writer, flip is not judged: the arm applies, and the
	// owner-role context reads the client's quote through it, as on main.
	require.False(t, e.humanContentOperator(flip()), "precondition: a writer's stand-in is not judged")
	unjudged := e.planCacheSignature(flip(), plan)
	require.True(t, rootsVisibleTo(t, e, flip(), call)["q-flip"], "not judged, the arm opens the quote")
	start := hits()
	require.True(t, rootsVisibleTo(t, e, flip(), call)["q-flip"])
	require.Equal(t, start+1, hits(), "precondition: the read is answered from the cache")

	// The stored role becomes a developer's: the same context is judged now,
	// placed in "client", and the arm does not apply to the client's quote.
	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, e, "flip", auth.RoleDeveloper)
	require.True(t, e.humanContentOperator(flip()), "precondition: an operator's stand-in is judged by the stored role")
	judged := e.planCacheSignature(flip(), plan)
	require.NotEqual(t, unjudged, judged, "the key moved with the judged answer")
	start = hits()
	require.False(t, rootsVisibleTo(t, e, flip(), call)["q-flip"], "judged, the arm does not open the client's quote, and the entry cached before was not served")
	require.Equal(t, start, hits(), "the judged read was not answered from the cache")

	// And an owner's: the quote is an operator record, which stays with the
	// owner role, so the arm applies again; the key moved once more, and
	// neither earlier entry answers.
	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, e, "flip", auth.RoleOwner)
	require.True(t, e.humanContentOperator(flip()))
	asOwner := e.planCacheSignature(flip(), plan)
	require.NotEqual(t, judged, asOwner, "the key moved with the owner role's answer")
	require.NotEqual(t, unjudged, asOwner)
	start = hits()
	require.True(t, rootsVisibleTo(t, e, flip(), call)["q-flip"], "the owner role reads the client's quote")
	require.Equal(t, start, hits(), "not answered from an entry cached for another answer")
}

// A read floor still reaches inside a client account: it names a rank, not the
// cluster owner, and the rule withdraws only the cluster-owner arm and escape.
// A stated limit, pinned so that changing it is a decision: a primary
// developer the account made a Viewer reads its store row from the developer
// floor of v1:shopify:store, which the account's own Viewer does not, in SQL
// and in the row gate alike. (The primary owner reads it at every role and
// with no place, by another rule: a store is an operator record, which stays
// with the owner role, the owner's decision "Option A";
// client_boundary_operator_records_db_test.go.)
func TestAReadFloorStillReachesInsideAClientAccount(t *testing.T) {
	e := boundaryCast(t)
	const store = "v1:shopify:store"
	seedRowIn(t, e, store, "store-client", "", "", "client", map[string]any{"shopDomain": "client-shop.myshopify.com"})
	placeStaff(t, e, "client", "dev", auth.AccountViewer)
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "dev"), "fixture: the account made dev a Viewer")
	stored := []string{"store-client"}
	for _, reader := range []struct {
		name string
		ctx  func() context.Context
		want bool
	}{
		{"a primary developer, a Viewer", func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }, true},
		{"the account's own Viewer", func() context.Context { return ownSession(t, e, "developer-a", clientOwnerRole) }, false},
	} {
		require.Equal(t, reader.want, tierRowsSelectedBySQL(t, e, reader.ctx(), store, stored)["store-client"], "%s: the SQL half", reader.name)
		require.Equal(t, reader.want, tierRowsAdmittedByTheGate(t, e, reader.ctx(), store, stored)["store-client"], "%s: the row gate", reader.name)
	}
}
