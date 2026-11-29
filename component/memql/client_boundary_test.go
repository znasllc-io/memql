package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// The client boundary's own functions (client_boundary.go), each measured
// directly and without a database: which kinds it covers, whom it judges, the
// one predicate the SQL filter and the row gate share, and what goes into a
// cache key. client_boundary_db_test.go holds what needs rows.

// boundaryTestContext is a request context for one actor whose memo already
// holds which client accounts each named person is in, so the allowed set can
// be measured without a database. The memo's engine has none: a stored role
// cannot be read through it, which is the "read that failed" case.
func boundaryTestContext(ac *auth.AccessContext, in map[string]map[string]auth.AccountRole) context.Context {
	memo := &accountScopeMemo{engine: &MemQLEngine{}}
	for user, roles := range in {
		entry := memo.clientRolesEntry(user)
		entry.once.Do(func() { entry.roles = roles })
	}
	ctx := context.WithValue(context.Background(), accountScopeMemoKey{}, memo)
	if ac != nil {
		ctx = auth.ContextWithAccess(ctx, ac)
	}
	return ctx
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

func TestWhoTheBoundaryJudges(t *testing.T) {
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(staffCatalog{})
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })

	own := func(id string, role auth.Role) context.Context {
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
		{"a person under their canonical id", own("v1:identity:user:u", auth.RoleOwner), true},
		{"a member of the primary account", own("u", auth.Role("user")), false},
		{"a viewer", own("u", auth.Role("viewer")), false},
		{"a role scoped to one client, whatever its rank", own("u", auth.Role("client-lead-350")), false},
		{"a role the cluster does not know", own("u", auth.Role("grand-vizier")), false},
		{"the cluster acting", auth.ContextWithSystemActor(context.Background(), "x"), false},
		{"a server actor that carries the owner role and no flag", own("system:edge-publish", auth.RoleOwner), false},
		{"the operator credential", own("cluster:operator", auth.RoleOwner), false},
		{"the local development shim", own("local-dev", auth.RoleOwner), false},
		{"nobody signed in", auth.ContextWithAccess(context.Background(), auth.AnonymousActor()), false},
		{"a connector", auth.ContextWithAccess(context.Background(), auth.ConnectorActor("shopify")), false},
		{"an actor with no id", own("", auth.RoleOwner), false},
		{"no actor", context.Background(), false},
		// Borrowed authority carries a stand-in role, so the stored role
		// decides, and with no engine it cannot be read: judged, so that a
		// failed read never lets a primary person through unjudged.
		{"a borrowed person whose role cannot be read", auth.ContextWithUserActor(context.Background(), "u"), true},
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
}

// A nested call under borrowed authority shares the request's memo with the
// caller that made it. The judged answer is kept per actor, so the inner
// actor is judged for itself and never inherits the outer one's answer.
func TestTheBoundaryJudgesANestedActorForItself(t *testing.T) {
	e := &MemQLEngine{}
	viewer := contextWithAccountScopeMemo(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "v", Role: auth.Role("viewer")}), e)
	require.False(t, e.humanContentOperator(viewer))
	require.True(t, e.humanContentOperator(auth.ContextWithUserActor(viewer, "u")), "a borrow inside a viewer's request took the viewer's answer")
	require.True(t, e.humanContentOperator(auth.ContextWithAccess(viewer, &auth.AccessContext{UserId: "o", Role: auth.RoleOwner})))
	require.False(t, e.humanContentOperator(viewer), "the outer actor's answer changed")
}

func TestTheLoweredBoundaryHasTheStatedShape(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}}
	owner := boundaryTestContext(&auth.AccessContext{UserId: "u", Role: auth.RoleOwner}, in)
	e := contentEngine(owner)
	require.NotNil(t, e)

	const (
		allowed  = "acme self v1:accounts:account:acme v1:accounts:account:self"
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

	// A person under their canonical id owns the same rows.
	canonical := boundaryTestContext(&auth.AccessContext{UserId: "v1:identity:user:u", Role: auth.RoleOwner}, in)
	require.Equal(t, "OR("+recorded+", "+mine+")", boundaryShape(e.contentPredicate(canonical, "v1:notes:note")))

	// Nobody the boundary does not judge is cut at all.
	viewer := boundaryTestContext(&auth.AccessContext{UserId: "u", Role: auth.Role("viewer")}, in)
	system := auth.ContextWithSystemActor(boundaryTestContext(nil, in), "sweep")
	for _, concept := range []string{"v1:commerce:quote", "v1:notes:note", "v1:work:goal", "v1:campaigns:delivery", "v1:pipelines:run", conceptPlatformSite} {
		require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(viewer, concept)), "%s for a viewer", concept)
		require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(system, concept)), "%s for the cluster acting", concept)
		require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(boundaryTestContext(nil, in), concept)), "%s for no actor", concept)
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
	ctx := boundaryTestContext(&auth.AccessContext{UserId: "u", Role: auth.RoleOwner},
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
	bare := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "u", Role: auth.RoleOwner})
	acme, err := json.Marshal(map[string]any{"accountId": "acme"})
	require.NoError(t, err)
	primary, err := json.Marshal(map[string]any{"accountId": "self"})
	require.NoError(t, err)
	require.False(t, contentRowAllowed(bare, "v1:commerce:quote", "row-1", acme))
	require.True(t, contentRowAllowed(bare, "v1:commerce:quote", "row-1", primary))
	require.True(t, contentRowAllowed(bare, "v1:commerce:quote", "row-1", []byte(`{}`)))
}

// The empty list is no account: a lowered account node that admits untied
// rows admits it, in the row gate and in the SQL it compiles to. A node that
// does not admit untied rows still matches nothing for it.
func TestAnAccountScopeMatchTakesAnEmptyListForNoAccount(t *testing.T) {
	row := func(payload string) memorynodes.MemoryNode {
		return memorynodes.MemoryNode{ID: "row-1", Payload: json.RawMessage(payload)}
	}
	orNone := &accountScopeMatch{field: "accountIds", accounts: []string{"acme"}, allowUntied: true}
	for payload, want := range map[string]bool{
		`{}`:                              true,
		`{"accountIds":null}`:             true,
		`{"accountIds":""}`:               true,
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

	// The SQL arm states the same four untied forms.
	compiled, ok := (&MemQLEngine{}).tryCompileCombinedFilter(context.Background(), orNone, "v1:work:goal")
	require.True(t, ok)
	for _, form := range []string{"IS NULL", "'null'::jsonb", `'""'::jsonb`, "'[]'::jsonb", "jsonb_exists_any"} {
		require.Contains(t, compiled.sql, form)
	}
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
	person := &auth.AccessContext{UserId: "u", Role: auth.RoleOwner}
	plain := boundaryTestContext(person, in)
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

	// The mark belongs to the borrow it was set on: another person acting
	// inside the marked work does not get its account.
	another := auth.ContextWithAccess(marked, &auth.AccessContext{UserId: "v", Role: auth.RoleOwner})
	require.Equal(t, []string{"self"}, e.approvedOperatorAccounts(another))
	require.False(t, e.MayAccessAccountContent(another, "beta"))
	require.False(t, contentRowAllowed(another, "v1:commerce:quote", "q", beta))

	// An account the person is already in is listed once.
	require.Equal(t, []string{"acme", "self"}, e.approvedOperatorAccounts(auth.ContextWithUnattendedAccount(plain, "acme")))

	// Nobody the boundary does not judge has an allowed set, marked or not.
	viewer := boundaryTestContext(&auth.AccessContext{UserId: "u", Role: auth.Role("viewer")}, in)
	require.Empty(t, e.approvedOperatorAccounts(viewer))
	require.Empty(t, e.approvedOperatorAccounts(auth.ContextWithUnattendedAccount(viewer, "beta")))
	require.Empty(t, e.approvedOperatorAccounts(boundaryTestContext(nil, in)))
}

// Who may put a row in an account: the allowed set for a judged person, and
// for everybody else exactly what the account stamp asked before the boundary
// existed (callerMayWriteAccount).
func TestAccessToAnAccountsContentFollowsTheAllowedSet(t *testing.T) {
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountViewer}}
	judged := boundaryTestContext(&auth.AccessContext{UserId: "u", Role: auth.RoleDeveloper}, in)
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
		"the cluster acting":      auth.ContextWithSystemActor(boundaryTestContext(nil, in), "sweep"),
		"the operator credential": boundaryTestContext(&auth.AccessContext{UserId: "cluster:operator", Role: auth.RoleOwner}, in),
		"a server owner actor":    boundaryTestContext(&auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner}, in),
	} {
		require.True(t, e.MayAccessAccountContent(ctx, "other"), "%s", name)
		require.False(t, e.MayAccessAccountContent(ctx, ""), "%s and no account", name)
	}

	// Anybody else is answered by their account scope. Here the memo's engine
	// has no database, so the scope is empty and nothing is admitted.
	member := boundaryTestContext(&auth.AccessContext{UserId: "m", Role: auth.Role("viewer")}, in)
	require.False(t, e.MayAccessAccountContent(member, "acme"))
	require.False(t, e.MayAccessAccountContent(boundaryTestContext(nil, in), "acme"), "no actor")
	var none *MemQLEngine
	require.False(t, none.MayAccessAccountContent(member, "acme"), "no engine")
	require.True(t, none.MayAccessAccountContent(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "u", Role: auth.RoleOwner}), "self"), "a judged person's primary account needs no engine")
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
	borrowed := auth.ContextWithUserActor(boundaryTestContext(nil, in), "u")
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
	fingerprint := func(ac *auth.AccessContext, in map[string]map[string]auth.AccountRole) string {
		ctx := boundaryTestContext(ac, in)
		return contentEngine(ctx).clientBoundaryFingerprint(ctx)
	}
	owner := func(id string) *auth.AccessContext { return &auth.AccessContext{UserId: id, Role: auth.RoleOwner} }
	as := func(role auth.AccountRole) map[string]map[string]auth.AccountRole {
		return map[string]map[string]auth.AccountRole{"u": {"acme": role}, "w": {"acme": role}}
	}

	// Nobody the boundary does not judge gets a term, so their cache keys are
	// what they were.
	require.Empty(t, fingerprint(&auth.AccessContext{UserId: "u", Role: auth.Role("viewer")}, as(auth.AccountDeveloper)))
	require.Empty(t, fingerprint(nil, as(auth.AccountDeveloper)))
	system := auth.ContextWithSystemActor(boundaryTestContext(nil, nil), "sweep")
	require.Empty(t, contentEngine(system).clientBoundaryFingerprint(system))

	viewer := fingerprint(owner("u"), as(auth.AccountViewer))
	developer := fingerprint(owner("u"), as(auth.AccountDeveloper))
	require.NotEmpty(t, viewer)
	require.NotEqual(t, viewer, developer, "a changed role in one account must move the key")
	require.Equal(t, developer, fingerprint(owner("u"), as(auth.AccountDeveloper)), "one answer, one key")
	require.Equal(t, developer, fingerprint(owner("v1:identity:user:u"), as(auth.AccountDeveloper)), "either spelling of the person is one person")
	require.NotEqual(t, developer, fingerprint(owner("w"), as(auth.AccountDeveloper)), "two people with one set must not share a key")

	inNothing := fingerprint(owner("u"), nil)
	require.NotEmpty(t, inNothing)
	require.NotEqual(t, inNothing, viewer, "being added to an account must move the key")
	require.NotEqual(t, developer, fingerprint(owner("u"), map[string]map[string]auth.AccountRole{"u": {"beta": auth.AccountDeveloper}}), "another account must move the key")

	// The mark is part of the answer, so it is part of the key: marked for an
	// account the person is not in, marked for one they are in, and unmarked
	// are three keys.
	plain := boundaryTestContext(owner("u"), as(auth.AccountDeveloper))
	e := contentEngine(plain)
	marked := e.clientBoundaryFingerprint(auth.ContextWithUnattendedAccount(plain, "beta"))
	require.NotEqual(t, developer, marked)
	require.NotEqual(t, marked, e.clientBoundaryFingerprint(auth.ContextWithUnattendedAccount(plain, "acme")))
	require.NotEqual(t, developer, e.clientBoundaryFingerprint(auth.ContextWithUnattendedAccount(plain, "acme")))

	// A person judged because their role could not be read has neither the
	// primary account nor a client account, and a key of their own.
	unread := auth.ContextWithUserActor(boundaryTestContext(nil, as(auth.AccountDeveloper)), "u")
	require.NotEmpty(t, e.clientBoundaryFingerprint(unread))
	require.NotEqual(t, developer, e.clientBoundaryFingerprint(unread))
	require.NotEqual(t, inNothing, e.clientBoundaryFingerprint(unread))
}

// The exported questions other packages ask answer "no" or "not judged"
// without an engine, and never panic.
func TestTheBoundarysExportedQuestionsAreSafeWithNoEngine(t *testing.T) {
	var none *MemQLEngine
	judged := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "u", Role: auth.RoleOwner})
	viewer := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "u", Role: auth.Role("viewer")})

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
