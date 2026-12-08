package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/common"
)

// The client boundary's own functions (client_boundary.go), each measured
// directly and without a database: which kinds it covers, whom it judges, the
// one predicate the SQL filter and the row gate share, and what goes into a
// cache key. client_boundary_db_test.go holds what needs rows.

// ownSessionContext is a person's own signed-in session the way the stream
// builds one (component/grpc server.go, ensureAccess). It puts the verified
// sign-in's claims and TokenInfo on ctx, and the actor
// auth.IdentityResolver.LoadFromClaims resolves from them, here from a stub
// user row holding role. user may be bare or canonical. A sign-in's subject is
// always canonical, so the actor's id is.
//
// A BARE AccessContext IS NOT AN OWN SESSION ANY MORE. Only LoadFromClaims
// records the role a sign-in resolved (auth.RoleIsOwnSession). The boundary
// therefore judges an actor built any other way by the person's STORED role:
// a literal through auth.ContextWithAccess, rankActorCtx, FallbackFromClaims.
// It counts the role the actor carries only when that role is an operator's
// and no stand-in. A test that builds such an actor must seed the stored role
// (seedPrincipal), or expect the read to fail with no database, which answers
// judged with no account at all.
func ownSessionContext(t testing.TB, ctx context.Context, user string, role auth.Role) context.Context {
	t.Helper()
	claims := map[string]any{"sub": conceptIdentityUser + ":" + BareShortId(user)}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(role)}, nil
	}), nil)
	ac, err := resolver.LoadFromClaims(ctx, claims)
	require.NoError(t, err)
	ctx = auth.ContextWithClaims(ctx, claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, ac)
}

// boundaryTestRequest is a request context with no actor, whose memo already
// holds which client accounts each named person is in. That lets the allowed
// set be measured without a database. The memo's engine has no database
// either, so a stored role cannot be read through it: the "read that failed"
// case. Put a person's own session on it with ownSessionContext, or any other
// actor with auth.ContextWithAccess.
func boundaryTestRequest(in map[string]map[string]auth.AccountRole) context.Context {
	memo := &accountScopeMemo{engine: &MemQLEngine{}}
	for user, roles := range in {
		entry := memo.clientRolesEntry(user)
		entry.once.Do(func() { entry.roles = roles })
	}
	return context.WithValue(context.Background(), accountScopeMemoKey{}, memo)
}

// boundaryTestSession is user's own session at role on a boundaryTestRequest.
func boundaryTestSession(t testing.TB, user string, role auth.Role, in map[string]map[string]auth.AccountRole) context.Context {
	t.Helper()
	return ownSessionContext(t, boundaryTestRequest(in), user, role)
}

// withStoredRole makes the request memo on ctx answer user's STORED role as
// role, as if contentIdentityRole had already read it. It is how a
// no-database test states who a person is.
func withStoredRole(t testing.TB, ctx context.Context, user string, role auth.Role) {
	t.Helper()
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	require.NotNil(t, memo, "withStoredRole needs a request memo")
	entry := &contentIdentityEntry{}
	entry.once.Do(func() { entry.role, entry.found = role, true })
	memo.access.Store(contentIdentityKey(BareShortId(user)), entry)
}

// withNoUserRow makes the request memo on ctx answer that user has no user
// row at all, as a read that succeeded and found nothing would: the first
// sign-in racing the verifier's insert.
func withNoUserRow(t testing.TB, ctx context.Context, user string) {
	t.Helper()
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	require.NotNil(t, memo, "withNoUserRow needs a request memo")
	entry := &contentIdentityEntry{}
	entry.once.Do(func() {})
	memo.access.Store(contentIdentityKey(BareShortId(user)), entry)
}

// storedRoleAsked reports whether anything asked the request memo on ctx for
// user's stored role. contentIdentityRole creates the entry when it is first
// asked, read or not.
func storedRoleAsked(ctx context.Context, user string) bool {
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return false
	}
	_, asked := memo.access.Load(contentIdentityKey(BareShortId(user)))
	return asked
}

// boundaryShape renders a lowered boundary predicate so a test can state the
// tree it expects in one line.
func boundaryShape(n ExpressionNode) string {
	switch v := n.(type) {
	case nil:
		return "nil"
	case *constantBoolExpression:
		return fmt.Sprintf("const(%v)", v.value)
	case *accountScopeMatch:
		flags := ""
		if v.allowUntied {
			flags += " orNone"
		}
		if v.rowID {
			flags += " rowID"
		}
		if v.everyAccount {
			flags += " every"
		}
		return fmt.Sprintf("%s in [%s]%s", v.field, strings.Join(v.accounts, " "), flags)
	case *LogicalExpression:
		op := "AND"
		if v.Op == LogicalOr {
			op = "OR"
		}
		return fmt.Sprintf("%s(%s, %s)", op, boundaryShape(v.Left), boundaryShape(v.Right))
	case *NotExpression:
		return fmt.Sprintf("NOT(%s)", boundaryShape(v.Target))
	default:
		return fmt.Sprintf("%T", n)
	}
}

func TestTheBoundaryKindsAreTheAccountRecordedKinds(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range []string{
		conceptPlatformSite, "v1:library:file", "v1:work:goal", "v1:notes:note", "v1:commerce:quote",
		conceptIdentityGroup, conceptIdentityGroupMembership, "v1:agents:agent",
	} {
		require.True(t, accountContentConcept(concept), "%s records an account, so its rows are behind the boundary", concept)
	}
	for concept, why := range map[string]string{
		conceptAccount:               "the account row is administration: staff outside a client account still create, rename and archive it",
		"v1:rbac:role":               "a role with no account is a cluster-wide role, and roles keep their own rules",
		"v1:rbac:grant":              "it belongs to the cluster",
		conceptIdentityUser:          "it belongs to the cluster",
		"v1:cluster:node":            "it belongs to the cluster",
		"v1:skills:skill":            "it declares the public tier",
		"v1:calendar:calendarEvent":  "the calendar is not part of this step",
		"v1:nowhere:nothing":         "it is not a concept",
		"":                           "it names nothing",
		"  " + conceptAccount + "  ": "the account row, padded",
	} {
		require.False(t, accountContentConcept(concept), "%q is not a boundary kind: %s", concept, why)
	}
	// Whatever the registry holds, the three exclusions hold for every kind:
	// none under v1:calendar:, none that belongs to the cluster, none public.
	kinds := 0
	for _, concept := range sortedConceptNames() {
		if !accountContentConcept(concept) {
			continue
		}
		kinds++
		require.False(t, strings.HasPrefix(concept, "v1:calendar:"), "%s", concept)
		require.True(t, belongsToDeclFor(concept).AccountScoped(), "%s", concept)
	}
	require.Greater(t, kinds, 100, "the boundary covers the account-recorded kinds, about 150 of them; a count this low means the registry was not loaded")
	t.Logf("accountContentConcept is true for %d kinds", kinds)
}

func TestTheOwnRowKindsAreTheOwnedKindsThatAreNotOrganizationKinds(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range []string{
		"v1:notes:note", "v1:library:file", "v1:work:run", "v1:work:goal",
		"v1:library:artifact", "v1:compose:recipe", "v1:campaigns:singleSendReceipt",
		"v1:platform:sitePreviewGrant",
	} {
		field, own := ownRowField(concept)
		require.True(t, own, "%s is a person's own row", concept)
		require.Equal(t, "ownerUserId", field, "%s", concept)
	}
	for concept, why := range map[string]string{
		conceptPlatformSite:             "a built kind is the account's row whoever it names",
		conceptPlatformPackage:          "a built kind",
		"v1:campaigns:campaign":         "a built kind",
		"v1:pipelines:pipeline":         "a built kind",
		"v1:campaigns:delivery":         "a record kind is an organization kind too",
		"v1:campaigns:recipient":        "a record kind",
		"v1:platform:packageDeployment": "a record kind",
		"v1:pipelines:run":              "a record kind",
		"v1:calls:room":                 "the server's record of its site, written under the site owner's borrowed authority",
		"v1:platform:siteAccessSession": "the server's record of its site",
		"v1:commerce:quote":             "the cluster-owner tier names no owner",
		"v1:agents:agent":               "it declares no tier",
		"v1:nowhere:nothing":            "it is not a concept",
	} {
		field, own := ownRowField(concept)
		require.False(t, own, "%s has no owner arm: %s", concept, why)
		require.Empty(t, field, "%s", concept)
	}
	// The two definitions never overlap, so no kind is both the account's row
	// and a person's own.
	for _, concept := range sortedConceptNames() {
		if _, own := ownRowField(concept); own {
			require.False(t, organizationKind(concept), "%s is an organization kind and an own-row kind at once", concept)
		}
	}
}

// TestTheRowsThatFollowAnOrganizationRowAreClassified holds every kind whose
// rows follow an organization row and name a person to a decision (review
// item M7 of Task B2): each is the server's record of that row, which is never
// its owner's own row, or a row its owner makes for themselves, which always
// is (serverRecordOfAnOrganizationRow). A new such kind is on neither list and
// fails here until somebody decides which it is, and makes its declaration say
// so: a record is @serverWritten, and a row a person makes is not.
func TestTheRowsThatFollowAnOrganizationRowAreClassified(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	records := map[string]bool{"v1:platform:siteAccessSession": true}
	for _, kind := range []string{
		"agentAdmissionState", "agentPortrait", "bookingPage", "cameraReportAddress", "cameraViewing", "commerceState", "credential",
		"delegationBootstrap", "delegationState", "familyState", "history", "historyReceipt", "historySync",
		"invitationBudget", "invitationLink", "invitationReceipt", "key", "mediaSignalState",
		"messageReceipt", "observationState", "phoneRecord", "policy", "privateRoom", "processingRate", "processingReceipt",
		"processingState", "queueEntry", "reportAccessAudit", "reportCase", "resourceState",
		"room", "scheduledCall", "seat", "session", "simulatedWalletEntry", "transcriptDelivery",
		"transcriptSegment", "transcriptState", "workflowQuestion", "workflowState",
	} {
		records["v1:calls:"+kind] = true
	}
	ownRows := map[string]string{
		"v1:platform:sitePreviewGrant":       "the operator who asked mints it for themselves, in their own session",
		"v1:platform:sitePreviewObservation": "it records the exercise its owner ran, stamped from their own call",
	}
	seen := map[string]bool{}
	for _, concept := range sortedConceptNames() {
		c, err := memorynodes.Get(concept)
		if err != nil || c == nil || organizationKind(concept) {
			continue
		}
		parent := accountParentConcept(c)
		decl := rowAuthzDeclFor(concept)
		if parent == "" || !organizationKind(parent) || decl == nil || decl.Tier != langparser.RowAuthzOwned {
			continue
		}
		if owner := strings.TrimSpace(decl.Owner); owner == "" || owner == langparser.RowAuthzSelfOwnedField {
			continue
		}
		seen[concept] = true
		_, own := ownRowField(concept)
		switch {
		case records[concept]:
			require.True(t, c.ServerWritten, "%s is listed as the server's record of its %s, so its declaration must say @serverWritten", concept, parent)
			require.False(t, own, "%s is the server's record of its %s, never its owner's own row", concept, parent)
		case ownRows[concept] != "":
			require.False(t, c.ServerWritten, "%s is listed as a row its owner makes (%s), so it cannot be @serverWritten", concept, ownRows[concept])
			require.True(t, own, "%s stays its maker's own row: %s", concept, ownRows[concept])
		default:
			t.Errorf("%s follows a %s row and names a person, and nobody has decided what it is: if the server writes it for the row, declare it @serverWritten and list it in records; if a person makes it for themselves, list it in ownRows and say why", concept, parent)
		}
	}
	for concept := range records {
		require.True(t, seen[concept], "%s is listed as the server's record of an organization row but no longer follows one, or no longer names a person", concept)
	}
	for concept := range ownRows {
		require.True(t, seen[concept], "%s is listed as a row its owner makes under an organization row but no longer follows one", concept)
	}
	t.Logf("%d kinds follow an organization row and name a person: %d records, %d rows their owners make", len(seen), len(records), len(ownRows))
}

func TestWhoTheBoundaryJudges(t *testing.T) {
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(staffCatalog{})
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })

	// A person's own session is the one context whose role the boundary takes
	// as the person's own (ownSessionContext). Every other actor is built bare,
	// as the server builds them, and is decided by steps 1 and 2 or by a
	// stored role.
	own := func(id string, role auth.Role) context.Context {
		return ownSessionContext(t, context.Background(), id, role)
	}
	actor := func(id string, role auth.Role) context.Context {
		return auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: id, Role: role})
	}
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		judged bool
	}{
		{"an owner's own session", own("u", auth.RoleOwner), true},
		{"a developer's own session", own("u", auth.RoleDeveloper), true},
		{"an admin's own session", own("u", auth.RoleAdmin), true},
		{"a member of the primary account", own("u", auth.Role("user")), false},
		{"a viewer", own("u", auth.Role("viewer")), false},
		{"a role scoped to one client, whatever its rank", own("u", auth.Role("client-lead-350")), false},
		{"a role the cluster does not know", own("u", auth.Role("grand-vizier")), false},
		{"the cluster acting", auth.ContextWithSystemActor(context.Background(), "x"), false},
		{"a server actor that carries the owner role and no flag", actor("system:edge-publish", auth.RoleOwner), false},
		{"the operator credential", actor("cluster:operator", auth.RoleOwner), false},
		{"the local development shim", actor("local-dev", auth.RoleOwner), false},
		{"nobody signed in", auth.ContextWithAccess(context.Background(), auth.AnonymousActor()), false},
		{"a connector", auth.ContextWithAccess(context.Background(), auth.ConnectorActor("shopify")), false},
		{"an actor with no id", actor("", auth.RoleOwner), false},
		{"no actor", context.Background(), false},
		// Borrowed authority carries a stand-in role, so the stored role
		// decides, and with no engine it cannot be read: judged, so that a
		// failed read never lets a primary person through unjudged.
		{"a borrowed person whose role cannot be read", auth.ContextWithUserActor(context.Background(), "u"), true},
		// An actor that is not a session's is judged by the person's stored
		// role, and here that cannot be read: judged, whatever role the actor
		// holds. The one holding owner would be judged by that role as well,
		// because it is no stand-in.
		{"a bare actor holding the owner role, whose stored role cannot be read", actor("u", auth.RoleOwner), true},
		{"a bare actor holding the viewer role, whose stored role cannot be read", actor("u", auth.Role("viewer")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var none *MemQLEngine
			require.Equal(t, tc.judged, none.humanContentOperator(tc.ctx), "with no engine")
			// The request memo answers the same, and answers it again.
			memoised := contextWithAccountScopeMemo(tc.ctx, &MemQLEngine{})
			require.Equal(t, tc.judged, (&MemQLEngine{}).humanContentOperator(memoised), "with the request memo")
			require.Equal(t, tc.judged, (&MemQLEngine{}).humanContentOperator(memoised), "from the request memo")
		})
	}

	// Either spelling of a person's id is one person. An own session's id is
	// always canonical, so both spellings go on actors that are not sessions.
	// Their stored role, stubbed under the bare id the engine keys it by,
	// decides.
	for _, id := range []string{"u", "v1:identity:user:u"} {
		for stored, judged := range map[auth.Role]bool{auth.RoleOwner: true, auth.Role("viewer"): false} {
			ctx := auth.ContextWithAccess(boundaryTestRequest(nil), &auth.AccessContext{UserId: id, Role: auth.RoleWriter})
			withStoredRole(t, ctx, "u", stored)
			require.Equal(t, judged, contentEngine(ctx).humanContentOperator(ctx), "%s stored as %s", id, stored)
		}
	}
}

// A nested call under borrowed authority shares the request's memo with the
// caller that made it. The judged answer is kept per actor, so the inner
// actor is judged for itself and never inherits the outer one's answer.
func TestTheBoundaryJudgesANestedActorForItself(t *testing.T) {
	e := &MemQLEngine{}
	viewer := contextWithAccountScopeMemo(ownSessionContext(t, context.Background(), "v", auth.Role("viewer")), e)
	require.False(t, e.humanContentOperator(viewer))
	require.True(t, e.humanContentOperator(auth.ContextWithUserActor(viewer, "u")), "a borrow inside a viewer's request took the viewer's answer")
	// A plain actor put on the viewer's context is not a session of its own,
	// so its stored role decides, and with no database that read fails:
	// judged, not the viewer's answer.
	require.True(t, e.humanContentOperator(auth.ContextWithAccess(viewer, &auth.AccessContext{UserId: "o", Role: auth.RoleOwner})))
	// Another person's own session on the same request is judged by its role.
	require.True(t, e.humanContentOperator(ownSessionContext(t, viewer, "o", auth.RoleOwner)))
	require.False(t, e.humanContentOperator(viewer), "the outer actor's answer changed")
}

func TestTheLoweredBoundaryHasTheStatedShape(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}}
	owner := boundaryTestSession(t, "u", auth.RoleOwner, in)
	e := contentEngine(owner)
	require.NotNil(t, e)

	const (
		allowed  = "acme self v1:accounts:account:acme v1:accounts:account:self v1:identity:account:acme v1:identity:account:self"
		recorded = "accountId in [" + allowed + "] orNone"
		mine     = "ownerUserId in [u v1:identity:user:u]"
		shared   = "OR(accountId in [" + allowed + "], AND(accountId in [] orNone, accountIds in [" + allowed + "] orNone))"
	)
	for concept, want := range map[string]string{
		// The cluster-owner tier names no owner: the account decides alone.
		"v1:commerce:quote": recorded,
		// A person's own row passes whatever account it records.
		"v1:notes:note": "OR(" + recorded + ", " + mine + ")",
		// A kind shared by a list field: the recorded account decides, and
		// only a row that records none falls to the list.
		"v1:work:goal": "OR(" + shared + ", " + mine + ")",
		// An organization kind has no owner arm, built or record: the row is
		// the account's whoever it names.
		"v1:campaigns:delivery": recorded,
		"v1:pipelines:run":      recorded,
		conceptPlatformSite:     recorded,
		// A kind that declares no tier at all is still cut by its account.
		"v1:agents:agent": recorded,
		// Not a boundary kind: nothing is cut.
		conceptAccount:              "const(true)",
		"v1:calendar:calendarEvent": "const(true)",
		conceptIdentityUser:         "const(true)",
	} {
		require.Equal(t, want, boundaryShape(e.contentPredicate(owner, concept)), "%s", concept)
		require.Equal(t, want, boundaryShape(e.scopedContentPredicate(owner, concept)), "%s through the request memo", concept)
	}
	// The symbolic node lowers to the same tree, so the SQL filter and the row
	// gate are handed one expression.
	lowered := e.lowerAccountScope(owner, &AccountScopeExpression{ContentConcept: "v1:notes:note"})
	require.Equal(t, "OR("+recorded+", "+mine+")", boundaryShape(lowered))

	// Either spelling of the person owns the same rows. The owner above is an
	// own session, whose id is always canonical, so the bare spelling comes
	// from an actor that is not a session, judged by its stored role (stubbed).
	bare := auth.ContextWithAccess(boundaryTestRequest(in), &auth.AccessContext{UserId: "u", Role: auth.RoleWriter})
	withStoredRole(t, bare, "u", auth.RoleOwner)
	require.Equal(t, "OR("+recorded+", "+mine+")", boundaryShape(e.contentPredicate(bare, "v1:notes:note")))

	// Nobody the boundary does not judge is cut at all.
	viewer := boundaryTestSession(t, "u", auth.Role("viewer"), in)
	system := auth.ContextWithSystemActor(boundaryTestRequest(in), "sweep")
	for _, concept := range []string{"v1:commerce:quote", "v1:notes:note", "v1:work:goal", "v1:campaigns:delivery", "v1:pipelines:run", conceptPlatformSite} {
		require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(viewer, concept)), "%s for a viewer", concept)
		require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(system, concept)), "%s for the cluster acting", concept)
		require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(boundaryTestRequest(in), concept)), "%s for no actor", concept)
	}
}

// One expression is evaluated twice: compiled to SQL for the scan and run in
// Go by the row gate. This holds the Go half to the stated verdicts, row shape
// by row shape; TestTheBoundarySqlMatchesTheRowGate holds the SQL half to it
// against a database.
func TestTheBoundarySqlAndThePostFilterAgree(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	ctx := boundaryTestSession(t, "u", auth.RoleOwner,
		map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}})

	// The account shapes a stored row takes. listed says whether the row is
	// admitted by a kind that reads accountIds when accountId records nothing.
	shapes := []struct {
		name             string
		fields           map[string]any
		recorded, listed bool
	}{
		{"no accountId", map[string]any{}, true, true},
		{"accountId null", map[string]any{"accountId": nil}, true, true},
		{"accountId empty", map[string]any{"accountId": ""}, true, true},
		{"accountId acme", map[string]any{"accountId": "acme"}, true, true},
		{"accountId acme, canonical", map[string]any{"accountId": "v1:accounts:account:acme"}, true, true},
		{"accountId self", map[string]any{"accountId": "self"}, true, true},
		{"accountId other", map[string]any{"accountId": "other"}, false, false},
		{"accountIds empty, no accountId", map[string]any{"accountIds": []any{}}, true, true},
		{"accountIds other, no accountId", map[string]any{"accountIds": []any{"other"}}, true, false},
		{"accountIds acme, no accountId", map[string]any{"accountIds": []any{"acme"}}, true, true},
		{"accountIds acme and other, no accountId", map[string]any{"accountIds": []any{"other", "acme"}}, true, true},
		// The recorded account decides before the list is read.
		{"accountId other, accountIds acme", map[string]any{"accountId": "other", "accountIds": []any{"acme"}}, false, false},
		{"accountId acme, accountIds other", map[string]any{"accountId": "acme", "accountIds": []any{"other"}}, true, true},
		{"accountId empty, accountIds other", map[string]any{"accountId": "", "accountIds": []any{"other"}}, true, false},
	}
	kinds := []struct {
		concept string
		// list: the kind's account= names accountIds. own: it has an owner arm.
		list, own bool
	}{
		{"v1:commerce:quote", false, false},
		{"v1:notes:note", false, true},
		{"v1:work:goal", true, true},
	}
	for _, kind := range kinds {
		for _, shape := range shapes {
			for _, owner := range []string{"somebody", "u", "v1:identity:user:u"} {
				payload := map[string]any{"ownerUserId": owner, "title": "t"}
				for k, v := range shape.fields {
					payload[k] = v
				}
				raw, err := json.Marshal(payload)
				require.NoError(t, err)
				want := shape.recorded
				if kind.list {
					want = shape.listed
				}
				if kind.own && owner != "somebody" {
					want = true
				}
				got := contentRowAllowed(ctx, kind.concept, "row-1", raw)
				require.Equal(t, want, got, "%s, %s, owned by %s", kind.concept, shape.name, owner)
			}
		}
	}

	// A kind the boundary does not cover is never cut, whatever it records.
	other, err := json.Marshal(map[string]any{"accountId": "other"})
	require.NoError(t, err)
	require.True(t, contentRowAllowed(ctx, conceptAccount, "other", other))
	// A row whose payload cannot be read is not shown to a judged reader.
	require.False(t, contentRowAllowed(ctx, "v1:commerce:quote", "row-1", []byte(`{"accountId":`)))
	// Without a request memo there is no engine to ask who the person is in,
	// so only the primary account and rows that record none pass.
	bare := ownSessionContext(t, context.Background(), "u", auth.RoleOwner)
	acme, err := json.Marshal(map[string]any{"accountId": "acme"})
	require.NoError(t, err)
	primary, err := json.Marshal(map[string]any{"accountId": "self"})
	require.NoError(t, err)
	require.False(t, contentRowAllowed(bare, "v1:commerce:quote", "row-1", acme))
	require.True(t, contentRowAllowed(bare, "v1:commerce:quote", "row-1", primary))
	require.True(t, contentRowAllowed(bare, "v1:commerce:quote", "row-1", []byte(`{}`)))
}

// The empty list is no account, and so is a blank string: a lowered account
// node that admits untied rows admits both, in the row gate and in the SQL it
// compiles to. A node that does not admit untied rows still matches nothing
// for them.
func TestAnAccountScopeMatchTakesAnEmptyListForNoAccount(t *testing.T) {
	row := func(payload string) memorynodes.MemoryNode {
		return memorynodes.MemoryNode{ID: "row-1", Payload: json.RawMessage(payload)}
	}
	orNone := &accountScopeMatch{field: "accountIds", accounts: []string{"acme"}, allowUntied: true}
	for payload, want := range map[string]bool{
		`{}`:                              true,
		`{"accountIds":null}`:             true,
		`{"accountIds":""}`:               true,
		`{"accountIds":" \t\n"}`:          true,
		`{"accountIds":[]}`:               true,
		`{"accountIds":["acme"]}`:         true,
		`{"accountIds":["other"]}`:        false,
		`{"accountIds":[""]}`:             false,
		`{"accountIds":"other"}`:          false,
		`{"accountIds":["other","acme"]}`: true,
	} {
		require.Equal(t, want, accountScopeMatchesNode(row(payload), orNone, map[string]map[string]any{}), "%s", payload)
	}
	// The programmatic form of the same value.
	require.True(t, emptyAccountList([]string{}))
	require.True(t, emptyAccountList([]any{}))
	require.False(t, emptyAccountList([]string{"acme"}))
	require.False(t, emptyAccountList(""))
	require.False(t, emptyAccountList(nil))

	// Without allowUntied an empty list is still tied to nothing and matches
	// nothing, as before.
	strict := &accountScopeMatch{field: "accountIds", accounts: []string{"acme"}}
	require.False(t, accountScopeMatchesNode(row(`{"accountIds":[]}`), strict, map[string]map[string]any{}))

	// The SQL arm states the same four untied forms, the blank string trimmed
	// of the runes strings.TrimSpace removes (review R1, finding F3).
	compiled, ok := (&MemQLEngine{}).tryCompileCombinedFilter(context.Background(), orNone, "v1:work:goal")
	require.True(t, ok)
	for _, form := range []string{"IS NULL", "'null'::jsonb", "btrim(", "'[]'::jsonb", "jsonb_exists_any"} {
		require.Contains(t, compiled.sql, form)
	}
	require.Contains(t, compiled.args, accountBlankRunes, "the blank form trims exactly the runes strings.TrimSpace removes")
}

func TestTheBoundaryNodeIsNotAnAccountNode(t *testing.T) {
	account := &AccountScopeExpression{Field: "accountId"}
	boundary := &AccountScopeExpression{ContentConcept: "v1:notes:note"}
	plain := &ComparisonExpression{Field: FieldReference{Raw: "payload.title", Parts: []string{"payload", "title"}}, Operator: OpEq, Value: "t"}
	and := func(l, r ExpressionNode) ExpressionNode { return &LogicalExpression{Op: LogicalAnd, Left: l, Right: r} }

	for _, tc := range []struct {
		name              string
		tree              ExpressionNode
		account, boundary bool
	}{
		{"a plain comparison", plain, false, false},
		{"an account node", account, true, false},
		{"a boundary node", boundary, false, true},
		{"a boundary node beside a comparison", and(plain, boundary), false, true},
		{"both", and(account, and(plain, boundary)), true, true},
		{"a boundary node under a negation", &NotExpression{Target: and(plain, boundary)}, false, true},
		{"an account node under a negation", &NotExpression{Target: account}, true, false},
		{"nothing", nil, false, false},
	} {
		require.Equal(t, tc.account, treeHasAccountScope(tc.tree), "treeHasAccountScope: %s", tc.name)
		require.Equal(t, tc.boundary, treeHasClientBoundary(tc.tree), "treeHasClientBoundary: %s", tc.name)
	}
}

func TestAnUnattendedAccountJoinsTheAllowedSet(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}, "v": {}}
	plain := boundaryTestSession(t, "u", auth.RoleOwner, in)
	e := contentEngine(plain)
	beta, err := json.Marshal(map[string]any{"accountId": "beta"})
	require.NoError(t, err)

	require.Equal(t, []string{"acme", "self"}, e.approvedOperatorAccounts(plain))
	require.False(t, e.MayAccessAccountContent(plain, "beta"))
	require.False(t, contentRowAllowed(plain, "v1:commerce:quote", "q", beta))

	// The mark adds its account to the person's own set; it does not replace it.
	marked := auth.ContextWithUnattendedAccount(plain, "v1:accounts:account:beta")
	require.Equal(t, []string{"acme", "beta", "self"}, e.approvedOperatorAccounts(marked))
	require.True(t, e.MayAccessAccountContent(marked, "beta"))
	require.True(t, e.MayAccessAccountContent(marked, "acme"))
	require.True(t, contentRowAllowed(marked, "v1:commerce:quote", "q", beta))

	// The marked and the unmarked context carry ONE actor and one request
	// memo. The predicate memoised for the first must not answer the second.
	require.False(t, contentRowAllowed(plain, "v1:commerce:quote", "q", beta), "the unmarked context read the marked predicate from the memo")
	require.True(t, contentRowAllowed(marked, "v1:commerce:quote", "q", beta))
	gamma := auth.ContextWithUnattendedAccount(plain, "gamma")
	require.False(t, contentRowAllowed(gamma, "v1:commerce:quote", "q", beta), "a mark for another account read this account's predicate from the memo")

	// The mark belongs to the actor it was set for. Another person acting
	// inside the marked work, here in a session of their own, does not get
	// its account.
	another := ownSessionContext(t, marked, "v", auth.RoleOwner)
	require.Equal(t, []string{"self"}, e.approvedOperatorAccounts(another))
	require.False(t, e.MayAccessAccountContent(another, "beta"))
	require.False(t, contentRowAllowed(another, "v1:commerce:quote", "q", beta))

	// An account the person is already in is listed once.
	require.Equal(t, []string{"acme", "self"}, e.approvedOperatorAccounts(auth.ContextWithUnattendedAccount(plain, "acme")))

	// Nobody the boundary does not judge has an allowed set, marked or not.
	viewer := boundaryTestSession(t, "u", auth.Role("viewer"), in)
	require.Empty(t, e.approvedOperatorAccounts(viewer))
	require.Empty(t, e.approvedOperatorAccounts(auth.ContextWithUnattendedAccount(viewer, "beta")))
	require.Empty(t, e.approvedOperatorAccounts(boundaryTestRequest(in)))
}

// Who may put a row in an account: the allowed set for a judged person, and
// for everybody else exactly what the account stamp asked before the boundary
// existed (callerMayWriteAccount).
func TestAccessToAnAccountsContentFollowsTheAllowedSet(t *testing.T) {
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountViewer}}
	judged := boundaryTestSession(t, "u", auth.RoleDeveloper, in)
	e := contentEngine(judged)
	for account, want := range map[string]bool{
		"self": true, "v1:accounts:account:self": true,
		"acme": true, "v1:accounts:account:acme": true, "  acme  ": true,
		"other": false, "v1:accounts:account:other": false,
		"": false, "   ": false,
	} {
		require.Equal(t, want, e.MayAccessAccountContent(judged, account), "a judged person and %q", account)
	}

	// The cluster acting, the operator credential and a server actor with the
	// owner role are organization operators the boundary does not judge.
	for name, ctx := range map[string]context.Context{
		"the cluster acting":      auth.ContextWithSystemActor(boundaryTestRequest(in), "sweep"),
		"the operator credential": auth.ContextWithAccess(boundaryTestRequest(in), &auth.AccessContext{UserId: "cluster:operator", Role: auth.RoleOwner}),
		"a server owner actor":    auth.ContextWithAccess(boundaryTestRequest(in), &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner}),
	} {
		require.True(t, e.MayAccessAccountContent(ctx, "other"), "%s", name)
		require.False(t, e.MayAccessAccountContent(ctx, ""), "%s and no account", name)
	}

	// Anybody else is answered by their account scope. Here the memo's engine
	// has no database, so the scope is empty and nothing is admitted.
	member := boundaryTestSession(t, "m", auth.Role("viewer"), in)
	require.False(t, e.MayAccessAccountContent(member, "acme"))
	require.False(t, e.MayAccessAccountContent(boundaryTestRequest(in), "acme"), "no actor")
	var none *MemQLEngine
	require.False(t, none.MayAccessAccountContent(member, "acme"), "no engine")
	require.True(t, none.MayAccessAccountContent(ownSessionContext(t, context.Background(), "u", auth.RoleOwner), "self"), "a judged person's primary account needs no engine")
}

func TestAFailedRoleReadOpensNothing(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	// Borrowed authority on an engine with no database: the stored role cannot
	// be read. Nobody knows that this person is primary staff, so they are
	// judged and given neither the primary account nor any client account,
	// even one the memo says they are in.
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountOwner}}
	borrowed := auth.ContextWithUserActor(boundaryTestRequest(in), "u")
	e := contentEngine(borrowed)
	_, found, err := e.contentIdentityRole(borrowed, "u")
	require.Error(t, err)
	require.False(t, found)

	require.True(t, e.humanContentOperator(borrowed))
	require.Empty(t, e.approvedOperatorAccounts(borrowed))
	require.False(t, e.MayAccessAccountContent(borrowed, "self"))
	require.False(t, e.MayAccessAccountContent(borrowed, "acme"))

	row := func(fields map[string]any) []byte {
		raw, err := json.Marshal(fields)
		require.NoError(t, err)
		return raw
	}
	require.False(t, contentRowAllowed(borrowed, "v1:commerce:quote", "q", row(map[string]any{"accountId": "self"})), "a row under the primary account")
	require.False(t, contentRowAllowed(borrowed, "v1:commerce:quote", "q", row(map[string]any{"accountId": "acme"})))
	require.False(t, contentRowAllowed(borrowed, "v1:work:goal", "g", row(map[string]any{"ownerUserId": "somebody", "accountIds": []any{"acme"}})))
	// What this step never touches still passes: a row that records no
	// account, and the person's own row.
	require.True(t, contentRowAllowed(borrowed, "v1:commerce:quote", "q", row(map[string]any{})))
	require.True(t, contentRowAllowed(borrowed, "v1:notes:note", "n", row(map[string]any{"ownerUserId": "u", "accountId": "acme"})))

	// Marked unattended, the set is exactly the marked account.
	marked := auth.ContextWithUnattendedAccount(borrowed, "acme")
	require.Equal(t, []string{"acme"}, e.approvedOperatorAccounts(marked))
	require.True(t, e.MayAccessAccountContent(marked, "acme"))
	require.False(t, e.MayAccessAccountContent(marked, "self"))
	require.True(t, contentRowAllowed(marked, "v1:commerce:quote", "q", row(map[string]any{"accountId": "acme"})))
	require.False(t, contentRowAllowed(marked, "v1:commerce:quote", "q", row(map[string]any{"accountId": "self"})))

	// The same with no request memo at all, and with no engine.
	bare := auth.ContextWithUserActor(context.Background(), "u")
	var none *MemQLEngine
	require.True(t, none.humanContentOperator(bare))
	require.Empty(t, none.approvedOperatorAccounts(bare))
	require.Equal(t, []string{"acme"}, none.approvedOperatorAccounts(auth.ContextWithUnattendedAccount(bare, "acme")))
	require.False(t, contentRowAllowed(bare, "v1:commerce:quote", "q", row(map[string]any{"accountId": "self"})))
}

func TestTheBoundaryFingerprintFollowsTheAccountsAndTheRoles(t *testing.T) {
	fingerprint := func(ctx context.Context) string {
		return contentEngine(ctx).clientBoundaryFingerprint(ctx)
	}
	// owner is a cluster owner's own session, in the accounts in names, whose
	// stored role is the owner's (stubbed): whether a person acts in the owner
	// role by their stored role is part of the key (primaryOwnerActs), and in
	// their own session it is read only for the owner role.
	owner := func(id string, in map[string]map[string]auth.AccountRole) string {
		ctx := boundaryTestSession(t, id, auth.RoleOwner, in)
		withStoredRole(t, ctx, id, auth.RoleOwner)
		return fingerprint(ctx)
	}
	as := func(role auth.AccountRole) map[string]map[string]auth.AccountRole {
		return map[string]map[string]auth.AccountRole{"u": {"acme": role}, "w": {"acme": role}}
	}

	// Nobody the boundary does not judge gets a term, so their cache keys are
	// what they were.
	require.Empty(t, fingerprint(boundaryTestSession(t, "u", auth.Role("viewer"), as(auth.AccountDeveloper))))
	require.Empty(t, fingerprint(boundaryTestRequest(as(auth.AccountDeveloper))))
	system := auth.ContextWithSystemActor(boundaryTestRequest(nil), "sweep")
	require.Empty(t, contentEngine(system).clientBoundaryFingerprint(system))

	viewer := owner("u", as(auth.AccountViewer))
	developer := owner("u", as(auth.AccountDeveloper))
	require.NotEmpty(t, viewer)
	require.NotEqual(t, viewer, developer, "a changed role in one account must move the key")
	require.Equal(t, developer, owner("u", as(auth.AccountDeveloper)), "one answer, one key")
	// Either spelling of the person is one person. An own session's id is
	// always canonical, so the bare spelling comes from an actor that is not a
	// session, judged by its stored role (stubbed).
	bare := auth.ContextWithAccess(boundaryTestRequest(as(auth.AccountDeveloper)), &auth.AccessContext{UserId: "u", Role: auth.RoleWriter})
	withStoredRole(t, bare, "u", auth.RoleOwner)
	require.Equal(t, developer, fingerprint(bare), "either spelling of the person is one person")
	require.NotEqual(t, developer, owner("w", as(auth.AccountDeveloper)), "two people with one set must not share a key")

	inNothing := owner("u", nil)
	require.NotEmpty(t, inNothing)
	require.NotEqual(t, inNothing, viewer, "being added to an account must move the key")
	require.NotEqual(t, developer, owner("u", map[string]map[string]auth.AccountRole{"u": {"beta": auth.AccountDeveloper}}), "another account must move the key")

	// Demoted while the session still says owner: the same person, the same
	// places and the same role on the context, and the operator records of a
	// client account are no longer theirs (client_boundary_cluster_owner.go),
	// so the key must move. A primary developer's own session asks no stored
	// role for it and gets no owner answer.
	demoted := boundaryTestSession(t, "u", auth.RoleOwner, as(auth.AccountDeveloper))
	withStoredRole(t, demoted, "u", auth.RoleAdmin)
	require.NotEqual(t, developer, fingerprint(demoted), "the owner role's stored answer must move the key")
	asDeveloper := boundaryTestSession(t, "u", auth.RoleDeveloper, as(auth.AccountDeveloper))
	require.NotEmpty(t, fingerprint(asDeveloper))
	require.False(t, storedRoleAsked(asDeveloper, "u"), "a developer's own session asked for the stored role")
	require.Equal(t, fingerprint(demoted), fingerprint(asDeveloper), "neither acts in the owner role, and both hold the same places")

	// The mark is part of the answer, so it is part of the key: marked for an
	// account the person is not in, marked for one they are in, and unmarked
	// are three keys.
	plain := boundaryTestSession(t, "u", auth.RoleOwner, as(auth.AccountDeveloper))
	e := contentEngine(plain)
	marked := e.clientBoundaryFingerprint(auth.ContextWithUnattendedAccount(plain, "beta"))
	require.NotEqual(t, developer, marked)
	require.NotEqual(t, marked, e.clientBoundaryFingerprint(auth.ContextWithUnattendedAccount(plain, "acme")))
	require.NotEqual(t, developer, e.clientBoundaryFingerprint(auth.ContextWithUnattendedAccount(plain, "acme")))

	// A person judged because their role could not be read has neither the
	// primary account nor a client account, and a key of their own.
	unread := auth.ContextWithUserActor(boundaryTestRequest(as(auth.AccountDeveloper)), "u")
	require.NotEmpty(t, e.clientBoundaryFingerprint(unread))
	require.NotEqual(t, developer, e.clientBoundaryFingerprint(unread))
	require.NotEqual(t, inNothing, e.clientBoundaryFingerprint(unread))
}

// The exported questions other packages ask answer "no" or "not judged"
// without an engine, and never panic.
func TestTheBoundarysExportedQuestionsAreSafeWithNoEngine(t *testing.T) {
	var none *MemQLEngine
	judged := ownSessionContext(t, context.Background(), "u", auth.RoleOwner)
	viewer := ownSessionContext(t, context.Background(), "u", auth.Role("viewer"))

	require.Equal(t, auth.AccountRole(""), none.InClientAccount(judged, "u", "acme"))
	require.Empty(t, none.ClientAccountsOf(judged, "u"))
	require.True(t, reflect.DeepEqual(map[string]auth.AccountRole{}, none.ClientAccountsOf(judged, "u")), "an empty map the caller may write to, never nil")

	require.True(t, none.MayManageClientAccount(viewer, "acme"), "the boundary does not judge a viewer")
	require.True(t, none.MayManageClientAccount(judged, ""))
	require.True(t, none.MayManageClientAccount(judged, "self"))
	require.True(t, none.MayManageClientAccount(judged, "v1:accounts:account:self"))
	require.False(t, none.MayManageClientAccount(judged, "acme"))

	ok, err := none.MayManageClientPerson(viewer, "somebody")
	require.NoError(t, err)
	require.True(t, ok, "the boundary does not judge a viewer")
	ok, err = none.MayManageClientPerson(judged, "somebody")
	require.Error(t, err, "a judged caller and a target who cannot be read")
	require.False(t, ok)
}

// The role on a context decides whom the boundary judges only in the person's
// own session, on the actor their sign-in resolved (auth.RoleIsOwnSession).
// Every other context the server builds for a person is judged by that
// person's STORED role, stubbed here on the request memo. Its own role counts
// too, but only when it is an operator's and no stand-in. None of the shapes
// below holds one; TestAStaleOperatorRoleOnTheContextIsStillJudged covers
// those that do. Each shape carries the same roles for both people below.
// Only the stored role differs, and it alone decides. A person's own session
// is judged by its role, and nothing asks for the stored role.
func TestWhoTheBoundaryJudgesWhenTheContextIsNotTheirSession(t *testing.T) {
	// The compiled role ladder, so that the forwarded assertion and the
	// persisted owner accept every role used below, whatever catalog an
	// earlier test left installed.
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })

	const id = conceptIdentityUser + ":u"
	resolver := func(role auth.Role) *auth.IdentityResolver {
		return auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
			return map[string]any{"role": string(role)}, nil
		}), nil)
	}
	// signedIn is a sign-in the stream resolved (LoadFromClaims) whose extra
	// claims make it something other than the person's own session.
	signedIn := func(ctx context.Context, role auth.Role, extra map[string]any) context.Context {
		claims := map[string]any{"sub": id}
		for k, v := range extra {
			claims[k] = v
		}
		ac, err := resolver(role).LoadFromClaims(ctx, claims)
		require.NoError(t, err)
		return auth.ContextWithAccess(auth.ContextWithClaims(ctx, claims), ac)
	}
	assertion := func(role auth.Role) auth.ForwardedAuthority {
		a, err := auth.ForwardedAuthorityForUser(&auth.AccessContext{UserId: id, Role: role}, auth.ForwardedClassUser, "", time.Time{}, time.Now())
		require.NoError(t, err)
		return a
	}
	shapes := map[string]func(base context.Context) context.Context{
		// component/memql authoring_*.go and app/utcp_automation_runner.go: a
		// writer the server builds to write as a construct's author.
		"a writer the server built to write as an author": func(base context.Context) context.Context {
			return auth.ContextWithAccess(base, &auth.AccessContext{UserId: id, Role: auth.RoleWriter})
		},
		"an actor holding no role": func(base context.Context) context.Context {
			return auth.ContextWithAccess(base, &auth.AccessContext{UserId: id})
		},
		// component/utcp server.go: an app session's back-channel acts as its
		// owner with the role its configuration names.
		"an app session acting as its owner": func(base context.Context) context.Context {
			claims := map[string]any{"sub": id, "class": auth.ForwardedClassAppSession}
			return auth.ContextWithAccess(auth.ContextWithClaims(base, claims), &auth.AccessContext{UserId: id, Role: auth.Role("system")})
		},
		"a role test": func(base context.Context) context.Context {
			return signedIn(base, auth.RoleReader, map[string]any{"class": auth.RoleTestClass, "role_test_session": "session"})
		},
		// auth.ContextWithPersistedOwner with a recorded grant: the owner's role
		// cut to the recorded ceiling, no stand-in, the restored-work mark.
		"work restored under a recorded ceiling": func(base context.Context) context.Context {
			grant := map[string]any{"roleCeiling": string(auth.RoleWriter), "credentialClass": auth.ForwardedClassUser}
			ctx, err := auth.ContextWithPersistedOwner(base, id, grant, resolver(auth.RoleDeveloper))
			require.NoError(t, err)
			ac, _ := auth.AccessFromContext(ctx)
			require.Equal(t, auth.RoleWriter, ac.Role)
			require.False(t, ac.RoleStandIn)
			return ctx
		},
		// The durable authoring writes reached from the wire
		// (component/grpc authoring_handlers.go) put the writer over the
		// author's own sign-in, which says developer.
		"a writer the server built over the person's own sign-in": func(base context.Context) context.Context {
			return auth.ContextWithAccess(ownSessionContext(t, base, id, auth.RoleDeveloper), &auth.AccessContext{UserId: id, Role: auth.RoleWriter})
		},
		"the same with the stream's user assertion on it": func(base context.Context) context.Context {
			own := auth.ContextWithForwardedAuthority(ownSessionContext(t, base, id, auth.RoleDeveloper), assertion(auth.RoleDeveloper))
			return auth.ContextWithAccess(own, &auth.AccessContext{UserId: id, Role: auth.RoleWriter})
		},
		// app/procedure_dispatch.go replaces ContextWithUserActor's stand-in
		// with an actor holding no role.
		"a procedure replay": func(base context.Context) context.Context {
			return auth.ContextWithAccess(auth.ContextWithUserActor(base, id), &auth.AccessContext{UserId: id})
		},
		// An authenticated HTTP route, or the first sign-in racing the user row.
		"an actor built from the token's claims": func(base context.Context) context.Context {
			claims := map[string]any{"sub": id, "role": string(auth.RoleWriter)}
			return auth.ContextWithAccess(auth.ContextWithClaims(base, claims), auth.FallbackFromClaims(claims))
		},
		"a mesh receiver's actor": func(base context.Context) context.Context {
			a := assertion(auth.RoleWriter)
			verified, err := auth.VerifyForwardedAuthority(a, time.Now())
			require.NoError(t, err)
			return auth.BindForwardedContext(base, a.Principal().Claims, verified, a)
		},
	}
	for _, person := range []struct {
		stored auth.Role
		judged bool
	}{{auth.RoleDeveloper, true}, {auth.Role("viewer"), false}} {
		for name, shape := range shapes {
			base := boundaryTestRequest(nil)
			withStoredRole(t, base, "u", person.stored)
			ctx := shape(base)
			require.False(t, auth.RoleIsOwnSession(ctx), "%s is not the person's own session", name)
			require.Equal(t, person.judged, contentEngine(ctx).humanContentOperator(ctx), "%s, for a person stored as %s", name, person.stored)
		}
		// A personal access token's sign-in read the person's row too
		// (LoadFromClaims), so its actor holds the person's own role as of the
		// sign-in, on a call that is not their session. Here it read the row
		// the request reads.
		base := boundaryTestRequest(nil)
		withStoredRole(t, base, "u", person.stored)
		pat := signedIn(base, person.stored, map[string]any{"pat_id": "v1:identity:identity:pat"})
		require.False(t, auth.RoleIsOwnSession(pat), "a personal access token is not the person's own session")
		require.Equal(t, person.judged, contentEngine(pat).humanContentOperator(pat), "a personal access token, for a person stored as %s", person.stored)
	}
	// The same token, whose sign-in read a writer's role before the person was
	// promoted. The role is still the one their own sign-in resolved and is not
	// an operator's, so it is answered from that role and costs no read
	// (boundaryMayJudge): until a sign-in resolves them again they read what
	// that role read before the promotion, and no more.
	promoted := boundaryTestRequest(nil)
	withStoredRole(t, promoted, "u", auth.RoleDeveloper)
	stale := signedIn(promoted, auth.RoleWriter, map[string]any{"pat_id": "v1:identity:identity:pat"})
	require.False(t, contentEngine(stale).humanContentOperator(stale), "a sign-in that read a writer's role")

	// A person's own session is judged by the role its sign-in resolved.
	// Nothing asks for the stored role, judged or not, for the judged test or
	// for the allowed set.
	for role, judged := range map[auth.Role]bool{auth.RoleDeveloper: true, auth.Role("viewer"): false} {
		ctx := boundaryTestSession(t, "u", role, nil)
		e := contentEngine(ctx)
		require.True(t, auth.RoleIsOwnSession(ctx))
		require.Equal(t, judged, e.humanContentOperator(ctx), "an own session at %s", role)
		e.approvedOperatorAccounts(ctx)
		require.False(t, storedRoleAsked(ctx, "u"), "an own session at %s asked for the stored role", role)
	}
}

// A blank target names nobody, so a judged caller is refused rather than told
// the target is in no client account and therefore manageable.
func TestABlankPersonIsNotManagedByAJudgedCaller(t *testing.T) {
	var none *MemQLEngine
	judged := ownSessionContext(t, context.Background(), "u", auth.RoleDeveloper)
	for _, target := range []string{"", "   "} {
		ok, err := none.MayManageClientPerson(judged, target)
		require.NoError(t, err)
		require.False(t, ok, "%q with no engine", target)
		memoised := contextWithAccountScopeMemo(judged, &MemQLEngine{})
		ok, err = (&MemQLEngine{}).MayManageClientPerson(memoised, target)
		require.NoError(t, err)
		require.False(t, ok, "%q with the request memo", target)
	}
	// A caller the boundary does not judge is answered as for any target: the
	// rules that already bind them decide.
	ok, err := none.MayManageClientPerson(ownSessionContext(t, context.Background(), "u", auth.Role("viewer")), "")
	require.NoError(t, err)
	require.True(t, ok)
}

// A role that outlived its row still judges. Take a context that is not the
// person's own session. It is judged when the stored role is an operator's,
// OR when the role on the context is one and is no stand-in. So a person
// demoted while holding a live token that still says operator is held by the
// boundary, as the engine's other gates still treat them as an operator. A
// stand-in's role is not counted, and a person's own session still reads
// nothing.
func TestAStaleOperatorRoleOnTheContextIsStillJudged(t *testing.T) {
	// The compiled role ladder, as in the test above.
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })

	const id = conceptIdentityUser + ":u"
	// An authenticated HTTP route's actor, built from the token's claims.
	tokenActor := func(base context.Context, claimed auth.Role) context.Context {
		claims := map[string]any{"sub": id, "role": string(claimed)}
		return auth.ContextWithAccess(auth.ContextWithClaims(base, claims), auth.FallbackFromClaims(claims))
	}
	// A hop forwarded from a stream whose cached actor holds asserted.
	forwarded := func(base context.Context, asserted auth.Role) context.Context {
		a, err := auth.ForwardedAuthorityForUser(&auth.AccessContext{UserId: id, Role: asserted}, auth.ForwardedClassUser, "", time.Time{}, time.Now())
		require.NoError(t, err)
		verified, err := auth.VerifyForwardedAuthority(a, time.Now())
		require.NoError(t, err)
		return auth.BindForwardedContext(base, a.Principal().Claims, verified, a)
	}
	// demoted: the row now says viewer. unwritten: there is no row yet.
	demoted := func() context.Context {
		base := boundaryTestRequest(nil)
		withStoredRole(t, base, "u", auth.Role("viewer"))
		return base
	}
	unwritten := func() context.Context {
		base := boundaryTestRequest(nil)
		withNoUserRow(t, base, "u")
		return base
	}
	judged := func(ctx context.Context) bool { return contentEngine(ctx).humanContentOperator(ctx) }

	for name, ctx := range map[string]context.Context{
		"an HTTP route's actor from a token minted before a demotion": tokenActor(demoted(), auth.RoleDeveloper),
		"a hop forwarded from a stream that resolved them before it":  forwarded(demoted(), auth.RoleDeveloper),
		"a first sign-in whose token says owner and has no user row":  tokenActor(unwritten(), auth.RoleOwner),
		"an UTCP session whose role is pinned to an operator's":       auth.ContextWithAccess(demoted(), &auth.AccessContext{UserId: id, Role: auth.RoleAdmin}),
		"the same for a person with no user row":                      auth.ContextWithAccess(unwritten(), &auth.AccessContext{UserId: id, Role: auth.RoleAdmin}),
	} {
		require.True(t, judged(ctx), "%s", name)
	}
	// The same shapes holding no operator's role answer from the row alone.
	require.False(t, judged(tokenActor(demoted(), auth.RoleWriter)))
	require.False(t, judged(forwarded(demoted(), auth.RoleWriter)))
	require.False(t, judged(tokenActor(unwritten(), auth.RoleWriter)))

	// A stand-in's role says nothing about the person and is not counted:
	// a client's person borrowed (writer, stand-in) is not judged, and nor is
	// a stand-in or an unranked actor holding an operator's role.
	for name, ctx := range map[string]context.Context{
		"a client's person borrowed":               auth.ContextWithUserActor(demoted(), id),
		"a stand-in holding the owner role":        auth.ContextWithAccess(demoted(), &auth.AccessContext{UserId: id, Role: auth.RoleOwner, RoleStandIn: true}),
		"an unranked actor holding the owner role": auth.ContextWithAccess(demoted(), &auth.AccessContext{UserId: id, Role: auth.RoleOwner, Unranked: true}),
	} {
		require.False(t, judged(ctx), "%s", name)
	}

	// A client person's own session is not judged and still reads nothing.
	own := boundaryTestSession(t, "u", auth.Role("viewer"), nil)
	require.False(t, judged(own))
	require.False(t, storedRoleAsked(own, "u"))
}

// One request, one answer, in every context. A primary developer is asked
// first in a context that is not their own session (here a run bound on their
// request), and the read of their stored role fails: they are judged, with
// nothing known about them. Their own session in the same request carries the
// same actor and inherits that judged answer, so its allowed set must come
// from the same failed read. That is the marked account alone, never the
// primary account or the client accounts their rows place them in.
//
// A client's own member in the same place is never asked for a stored role:
// their sign-in resolved a role that is not an operator's, which reaches only
// their own account scope, so they are not judged in any context and there is
// no read to fail (boundaryMayJudge; until Task B6 they were, and one failure
// judged them with no account at all).
func TestAFailedRoleReadHoldsForTheOwnSessionOfTheSameRequest(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"d": {"acme": auth.AccountDeveloper}, "m": {"acme": auth.AccountViewer}}

	member := boundaryTestSession(t, "m", auth.Role("viewer"), in)
	memberInRun := common.ContextWithRun(member, common.RunContext{RunId: "v1:work:run:r"})
	require.False(t, contentEngine(member).humanContentOperator(memberInRun), "a client's member inside a run on their own request")
	require.False(t, storedRoleAsked(memberInRun, "m"), "the client's member's stored role was read")
	require.False(t, contentEngine(member).humanContentOperator(member))
	require.Empty(t, contentEngine(member).approvedOperatorAccounts(member))

	own := boundaryTestSession(t, "d", auth.RoleDeveloper, in)
	e := contentEngine(own)
	inRun := common.ContextWithRun(own, common.RunContext{RunId: "v1:work:run:r"})
	require.False(t, auth.RoleIsOwnSession(inRun), "a call inside a run is not the person's own session")

	// The run asks first. The memo's engine has no database, so the read
	// fails and the developer is judged, with no account at all.
	require.True(t, e.humanContentOperator(inRun))
	require.Empty(t, e.approvedOperatorAccounts(inRun))

	// The developer's own session, in the same request.
	require.True(t, e.humanContentOperator(own), "the judged answer is the request's, memoised for the actor")
	require.Empty(t, e.approvedOperatorAccounts(own), "the developer's own session was given an allowed set on a failed read")
	require.False(t, e.MayAccessAccountContent(own, "self"))
	require.False(t, e.MayAccessAccountContent(own, "acme"))
	primary, err := json.Marshal(map[string]any{"accountId": "self"})
	require.NoError(t, err)
	require.False(t, contentRowAllowed(own, "v1:commerce:quote", "q", primary), "a row under the primary account")
	// Marked unattended, the set is the marked account alone.
	require.Equal(t, []string{"beta"}, e.approvedOperatorAccounts(auth.ContextWithUnattendedAccount(own, "beta")))
	require.Equal(t, e.clientBoundaryFingerprint(inRun), e.clientBoundaryFingerprint(own), "one request's answer is one key in either context")
}

// One answer per actor feeds the cache key and the predicates (Task B2's
// addendum). The allowed set can change within a request: a stored-role read
// of the same person that fails part way leaves every context asked after it
// with the marked account alone. A predicate lowered before that keeps the
// earlier set, so a fingerprint built afterwards from a fresh answer would key
// the earlier set's rows under the narrow set's key. Each actor is therefore
// answered once, at its first ask, and the predicate, the fingerprint and
// MayAccessAccountContent all read that answer; a new actor of the same person
// asked after the failure gets the narrow set in all three.
func TestOneActorsKeyAndPredicateShareOneAllowedAccountSet(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	const folder = "v1:library:folder"
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}}
	first := boundaryTestSession(t, "u", auth.RoleDeveloper, in)
	e := contentEngine(first)

	// The person's own session asks first, before any read failed.
	wide := boundaryShape(e.scopedContentPredicate(first, folder))
	require.Contains(t, wide, "acme", "the own session's first answer holds the account the person is in")
	key := e.clientBoundaryFingerprint(first)
	require.True(t, e.MayAccessAccountContent(first, "acme"))

	// Later in the request the server borrows the same person: a new actor,
	// judged by the stored role, whose read fails on this engine.
	borrowed := auth.ContextWithUserActor(first, "u")
	require.True(t, e.humanContentOperator(borrowed))
	require.Empty(t, e.approvedOperatorAccounts(borrowed), "the borrow asked after the failure has the marked account alone")
	require.NotEqual(t, wide, boundaryShape(e.scopedContentPredicate(borrowed, folder)))

	// The first actor still answers from its first answer, all three ways.
	require.Equal(t, wide, boundaryShape(e.scopedContentPredicate(first, folder)), "the predicate lowered first is unchanged")
	require.Equal(t, key, e.clientBoundaryFingerprint(first), "the cache key still names the set the predicate was lowered from")
	require.True(t, e.MayAccessAccountContent(first, "acme"), "and so does the membership boundary")

	// A new actor of the same person, after the failure: the narrow set in
	// every answer.
	fresh := ownSessionContext(t, first, "u", auth.RoleDeveloper)
	require.True(t, e.humanContentOperator(fresh))
	require.Empty(t, e.approvedOperatorAccounts(fresh))
	require.NotEqual(t, wide, boundaryShape(e.scopedContentPredicate(fresh, folder)), "the new actor's predicate is the narrow set")
	require.NotEqual(t, key, e.clientBoundaryFingerprint(fresh), "and its key says so")
	require.Equal(t, e.clientBoundaryFingerprint(borrowed), e.clientBoundaryFingerprint(fresh), "the two narrow answers are one key")
	require.False(t, e.MayAccessAccountContent(fresh, "acme"))
	require.False(t, e.MayAccessAccountContent(fresh, "self"))
}

// A boundary node that the read's own owner term already decides lowers to the
// constant true for that read, and in no other case (boundaryImpliedByTheRead).
// It is what keeps a judged person's run feed on the newest-first walk, and
// every owner-scoped read of an own-row kind with the filter it had before. The
// fold must be exact: wherever it fires, the filter with the boundary
// predicate and the filter with true select the same rows.
func TestABoundaryTheReadsOwnOwnerTermDecidesLowersToTrue(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}}
	session := boundaryTestSession(t, "u", auth.RoleDeveloper, in)
	e := contentEngine(session)
	const note = "v1:notes:note"
	ownerIs := func(value string) ExpressionNode { return fieldCmp("payload.ownerUserId", OpEq, value) }
	lower := func(concept string, required ExpressionNode) ExpressionNode {
		t.Helper()
		root := &LogicalExpression{Op: LogicalAnd, Left: required, Right: &AccountScopeExpression{ContentConcept: concept}}
		lowered, ok := e.lowerAccountScope(session, root).(*LogicalExpression)
		require.True(t, ok)
		return lowered.Right
	}
	folded := func(n ExpressionNode) bool {
		constant, ok := n.(*constantBoolExpression)
		return ok && constant.value
	}

	require.True(t, folded(lower(note, ownerIs("v1:identity:user:u"))), "an own-row kind whose read pins the owner to the caller, canonical")
	require.True(t, folded(lower(note, ownerIs("u"))), "and bare")
	require.True(t, folded(lower(note, fieldCmp("payload.ownerUserId", OpIn, []any{"u", "v1:identity:user:u"}))), "a membership of the caller's spellings alone")

	require.False(t, folded(lower(note, ownerIs("v1:identity:user:w"))), "another person's rows")
	require.False(t, folded(lower(note, fieldCmp("payload.ownerUserId", OpIn, []any{"u", "w"}))), "a membership that names somebody else too")
	require.False(t, folded(lower(note, ownerIs("_system:v1:identity:user:u"))), "a spelling the owner arm does not match")
	require.False(t, folded(lower(conceptPlatformSite, ownerIs("v1:identity:user:u"))), "an organization kind has no owner arm to imply")
	require.False(t, folded(lower(note, &LogicalExpression{Op: LogicalOr, Left: ownerIs("u"), Right: fieldCmp("payload.title", OpEq, "x")})),
		"an owner term under OR is not required by the read")

	// Exact where it fires: every row the required term admits passes the
	// whole predicate too, in any account and in either spelling of the owner.
	predicate := e.scopedContentPredicate(session, note)
	for _, account := range []any{nil, "", "self", "acme", "beta", []any{"beta"}} {
		for _, owner := range []string{"u", "v1:identity:user:u"} {
			payload, err := json.Marshal(map[string]any{"ownerUserId": owner, "accountId": account})
			require.NoError(t, err)
			ok, err := nodeMatchesExpression(memorynodes.MemoryNode{ID: "n", Payload: payload}, predicate, map[string]map[string]any{})
			require.NoError(t, err)
			require.True(t, ok, "a row of the caller's under account %v fails the predicate the fold replaced", account)
		}
	}
}
