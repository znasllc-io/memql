package memql

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

type myAccessUserLookup func(context.Context, string) (any, error)

func (lookup myAccessUserLookup) ExecuteShaped(ctx context.Context, query string) (any, error) {
	return lookup(ctx, query)
}

// myAccessSessionUser is the person the streams below sign in as.
const myAccessSessionUser = "v1:identity:user:my-access-session"

// askMyAccessOverTheStream asks MyAccess twice on one stream session, the way
// a signed-in client does, and returns both replies. The stream starts with
// claims and no actor. The first request resolves the actor through the real
// identity resolver, whose user row holds storedRole; the second reuses the
// actor the session cached. Both must pass that actor to the engine's
// context-based grant resolver, and the user row is read exactly once.
func askMyAccessOverTheStream(t *testing.T, eng *memqlengine.MemQLEngine, storedRole auth.Role, claims map[string]any) []*memqlv1.MyAccessResult {
	t.Helper()
	s, stream := gateTestSession(t, eng, storedRole)
	// Force the real ensureAccess resolution, not the helper's cached actor.
	s.access, s.accessLoaded = nil, false
	stream.ctx = auth.ContextWithClaims(context.Background(), claims)
	if ac, ok := auth.AccessFromContext(stream.Context()); ok || ac != nil {
		t.Fatal("fixture must start without an actor in the stream context")
	}
	lookups := 0
	s.service.identityResolver = auth.NewIdentityResolver(myAccessUserLookup(func(ctx context.Context, query string) (any, error) {
		lookups++
		if query != `query userByIdSystem(userId: "v1:identity:user:my-access-session")` {
			t.Fatalf("unexpected identity lookup: %s", query)
		}
		if auth.OriginFromContext(ctx) != auth.OriginInternal {
			t.Fatal("identity resolver did not stamp its server-only read")
		}
		return []map[string]any{{"role": string(storedRole), "displayName": "Resolved caller"}}, nil
	}), s.logger)

	var replies []*memqlv1.MyAccessResult
	for _, requestID := range []string{"first-access", "cached-access"} {
		replies = append(replies, askMyAccess(t, s, stream, requestID))
	}
	if lookups != 1 {
		t.Fatalf("identity lookups = %d, want one per stream session", lookups)
	}
	return replies
}

// askMyAccess sends one MyAccess request on s and returns its reply.
func askMyAccess(t *testing.T, s *streamSession, stream *captureStream, requestID string) *memqlv1.MyAccessResult {
	t.Helper()
	msg := &memqlv1.MyAccessMsg{RequestId: requestID}
	envelope := &memqlv1.MemqlClientMessage{MessageId: requestID, Payload: &memqlv1.MemqlClientMessage_MyAccess{MyAccess: msg}}
	if err := s.handleMyAccess(envelope, msg); err != nil {
		t.Fatalf("handleMyAccess: %v", err)
	}
	result := stream.lastSent().GetMyAccessResult()
	if result == nil {
		t.Fatalf("expected MyAccessResult, got %v", stream.lastSent())
	}
	if result.GetRequestId() != requestID {
		t.Fatalf("request identity lost: %+v", result)
	}
	return result
}

// The stream authenticates claims before ensureAccess resolves the actor. Its
// original context need not contain that actor, even after the session caches
// it. Exercise the actual identity resolver and engine grant resolver across
// this seam; testing applyAccessGrant alone cannot catch a missing context.
//
// A primary person whose user row outranks a stale claim is
// TestMyAccessNamesAPrimaryPersonsAccounts.
func TestMyAccessResolvesGrantFromSessionActor(t *testing.T) {
	eng := gateTestEngine(t)
	for _, tc := range []struct {
		name         string
		storedRole   auth.Role
		claimedRole  auth.Role
		badgeCeiling auth.Role
		wantRole     auth.Role
		wantPrimary  bool
	}{
		{"reader overrides stale owner claim", auth.RoleReader, auth.RoleOwner, "", auth.RoleReader, false},
		// A badge bounds what the session may do, which is why its role reads
		// as the ceiling, and not who the person is. primary_staff is the
		// client boundary's judged test, which reads a badge holder's STORED
		// role: an owner's in a cluster. This engine has no database to read
		// it from, and a stored role that cannot be read is judged too.
		{"operator constrained by badge", auth.RoleOwner, auth.RoleOwner, auth.RoleReader, auth.RoleReader, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := map[string]any{"sub": myAccessSessionUser, "role": string(tc.claimedRole), "sid": "v1:identity:session:session-my-access"}
			if tc.badgeCeiling != "" {
				claims["class"] = "badge"
				claims["role_ceiling"] = string(tc.badgeCeiling)
			}
			for _, result := range askMyAccessOverTheStream(t, eng, tc.storedRole, claims) {
				if result.GetUserId() != "my-access-session" || result.GetSessionId() != "session-my-access" {
					t.Fatalf("caller identity lost: %+v", result)
				}
				if result.GetRole() != string(tc.wantRole) || result.GetDisplayName() != "Resolved caller" {
					t.Fatalf("reply did not use the resolved user row and badge ceiling: %+v", result)
				}
				if result.GetEveryAccount() {
					t.Fatalf("every_account is set for a person (resolved role %q): %+v", tc.wantRole, result)
				}
				if result.GetPrimaryStaff() != tc.wantPrimary {
					t.Fatalf("primary_staff = %v, want %v for stored role %q", result.GetPrimaryStaff(), tc.wantPrimary, tc.storedRole)
				}
				if len(result.GetAccountIds()) != 0 || len(result.GetGroups()) != 0 {
					t.Fatalf("DB-less fixture invented memberships: %+v", result)
				}
			}
		})
	}
}

// A primary person's MyAccess names the accounts they reach (client approval
// design, step 1). Primary staff, a person whose role is unscoped at admin
// rank or above, reach the primary account and the client accounts that
// admitted them, never every account: primary_staff says who they are,
// account_ids says what they reach, and every_account stays false. The user
// row's role decides, not the role a token was minted with. This engine has
// no database, so no client account has admitted anybody and the primary
// account is all they reach.
//
// It was the "operator from user row" case of
// TestMyAccessResolvesGrantFromSessionActor, which expected every_account.
func TestMyAccessNamesAPrimaryPersonsAccounts(t *testing.T) {
	eng := gateTestEngine(t)
	stale := func() map[string]any {
		return map[string]any{"sub": myAccessSessionUser, "role": string(auth.RoleReader), "sid": "v1:identity:session:session-my-access"}
	}
	for _, stored := range []auth.Role{auth.RoleOwner, auth.RoleDeveloper, auth.RoleAdmin} {
		t.Run(string(stored), func(t *testing.T) {
			for _, result := range askMyAccessOverTheStream(t, eng, stored, stale()) {
				if result.GetRole() != string(stored) {
					t.Fatalf("role = %q, want the user row's %q", result.GetRole(), stored)
				}
				if !result.GetPrimaryStaff() {
					t.Fatalf("primary_staff is false for a person whose user row says %q: %+v", stored, result)
				}
				if result.GetEveryAccount() {
					t.Fatalf("every_account is set for a person: %+v", result)
				}
				if got := result.GetAccountIds(); len(got) != 1 || got[0] != "self" {
					t.Fatalf("account_ids = %v, want [self]: a primary person reaches the primary account", got)
				}
				if len(result.GetGroups()) != 0 {
					t.Fatalf("DB-less fixture invented memberships: %+v", result)
				}
			}
		})
	}
	// The control: the same seam and the same stale claim for a person whose
	// row says user. Nothing in the fixture makes everybody primary staff.
	for _, result := range askMyAccessOverTheStream(t, eng, auth.RoleWriter, stale()) {
		if result.GetPrimaryStaff() || result.GetEveryAccount() || len(result.GetAccountIds()) != 0 {
			t.Fatalf("a writer's reply says primary staff or names accounts: %+v", result)
		}
	}
}

// every_account is the cluster acting for itself, never a person (client
// approval design, step 1). Two kinds of actor reach every account by rule:
// the cluster's own owner-role actors, which are Synthetic, and the operator
// credential, whose subject names no person. Neither is primary staff, and
// account_ids stays empty because there is nothing to enumerate.
func TestMyAccessReportsEveryAccountForTheClusterItself(t *testing.T) {
	eng := gateTestEngine(t)
	wantCluster := func(t *testing.T, result *memqlv1.MyAccessResult) {
		t.Helper()
		if !result.GetEveryAccount() {
			t.Fatalf("every_account is false for the cluster acting for itself: %+v", result)
		}
		if result.GetPrimaryStaff() {
			t.Fatalf("primary_staff is set for an actor that is not a person: %+v", result)
		}
		if len(result.GetAccountIds()) != 0 {
			t.Fatalf("account_ids = %v, want empty beside every_account", result.GetAccountIds())
		}
	}

	t.Run("a synthetic owner on the session", func(t *testing.T) {
		s, stream := gateTestSession(t, eng, auth.RoleOwner)
		// The same id and role as a person's session; only the flag differs,
		// so the flag is what this case measures.
		s.access.Synthetic = true
		wantCluster(t, askMyAccess(t, s, stream, "synthetic-access"))
	})

	t.Run("the operator credential", func(t *testing.T) {
		s, stream := gateTestSession(t, eng, auth.RoleOwner)
		s.access, s.accessLoaded = nil, false
		// The claims the operator credential's interceptor stamps
		// (operator_stream_interceptor.go). Its subject is not a user id, so
		// ensureAccess builds the actor from these claims and reads no row.
		stream.ctx = auth.ContextWithClaims(context.Background(), map[string]any{
			"sub":                OperatorSubject,
			"role":               "owner",
			"roles":              []string{"owner"},
			"name":               "Cluster Operator",
			OperatorAuthClaimKey: map[string]any{"source": "operator_key"},
		})
		s.service.identityResolver = auth.NewIdentityResolver(myAccessUserLookup(func(context.Context, string) (any, error) {
			t.Fatal("the operator credential names no user row to read")
			return nil, nil
		}), s.logger)
		for _, requestID := range []string{"operator-access", "operator-cached"} {
			wantCluster(t, askMyAccess(t, s, stream, requestID))
		}
	})
}

// The MyAccess grant mapping (epic memql#5165, section H).
//
// The interesting case is THE CLUSTER ITSELF, where account_ids is EMPTY and
// empty means "all" rather than "none" -- a mapping that dropped the flag
// would be indistinguishable on the wire from a caller who belongs to
// nothing. A primary person is the other flag: they reach exactly the
// accounts named.

func TestApplyAccessGrantCarriesTheStaffFlag(t *testing.T) {
	result := &memqlv1.MyAccessResult{}
	applyAccessGrant(result, memqlengine.AccessGrant{EveryAccount: true})
	if !result.GetEveryAccount() {
		t.Fatal("every_account was dropped -- on the wire the cluster acting for itself " +
			"would be indistinguishable from somebody who belongs to nothing")
	}
	if len(result.GetAccountIds()) != 0 {
		t.Fatalf("account_ids = %v, want empty beside every_account", result.GetAccountIds())
	}
	if result.GetPrimaryStaff() {
		t.Fatal("primary_staff is set for a grant that did not say so")
	}
}

func TestApplyAccessGrantCarriesThePrimaryStaffFlag(t *testing.T) {
	result := &memqlv1.MyAccessResult{}
	applyAccessGrant(result, memqlengine.AccessGrant{PrimaryStaff: true, AccountIDs: []string{"self", "v1:accounts:account:acme"}})
	if !result.GetPrimaryStaff() {
		t.Fatal("primary_staff was dropped -- on the wire a primary person would read as a client's " +
			"member, and the shell would take their staff surfaces away")
	}
	if result.GetEveryAccount() {
		t.Fatal("every_account is set beside primary_staff -- a primary person reaches the accounts named, not every account")
	}
	if got := result.GetAccountIds(); len(got) != 2 || got[0] != "self" || got[1] != "acme" {
		t.Fatalf("account_ids = %v, want [self acme]", got)
	}
}

func TestApplyAccessGrantCarriesGroupsAndScope(t *testing.T) {
	result := &memqlv1.MyAccessResult{}
	applyAccessGrant(result, memqlengine.AccessGrant{
		Groups: []memqlengine.AccessGrantGroup{
			{ID: "v1:identity:group:acct-acme", Name: "Acme", Kind: "account", AccountID: "v1:accounts:account:acme", AccountName: "Acme Ltd"},
			{ID: "g-1", Name: "Reviewers", Kind: "custom"},
		},
		AccountIDs: []string{"v1:accounts:account:acme"},
	})
	if got := len(result.GetGroups()); got != 2 {
		t.Fatalf("groups = %d, want 2", got)
	}
	first := result.GetGroups()[0]
	if first.GetId() != "acct-acme" || first.GetAccountId() != "acme" || first.GetKind() != "account" || first.GetAccountName() != "Acme Ltd" {
		t.Fatalf("the first group lost fields: %+v", first)
	}
	// A custom group tied to no account carries empty strings rather than
	// being dropped: it is a real membership, and a client that renders
	// groups would otherwise show a person in fewer groups than they are in.
	second := result.GetGroups()[1]
	if second.GetId() != "g-1" || second.GetAccountId() != "" {
		t.Fatalf("the untied group was mangled: %+v", second)
	}
	if len(result.GetAccountIds()) != 1 || result.GetAccountIds()[0] != "acme" {
		t.Fatalf("account_ids = %v", result.GetAccountIds())
	}
	if result.GetEveryAccount() {
		t.Fatal("every_account is set for a non-staff caller")
	}
}

func TestApplyAccessGrantOnAnEmptyGrant(t *testing.T) {
	// The negative control: a caller in no groups must produce an EMPTY
	// list rather than a nil the mapping never touched -- otherwise the
	// tests above could pass against a function that only ever appends.
	result := &memqlv1.MyAccessResult{}
	applyAccessGrant(result, memqlengine.AccessGrant{})
	if result.GetGroups() == nil {
		t.Fatal("groups is nil rather than an empty list")
	}
	if len(result.GetGroups()) != 0 || len(result.GetAccountIds()) != 0 || result.GetEveryAccount() || result.GetPrimaryStaff() {
		t.Fatalf("an empty grant produced %+v", result)
	}
	// And a nil result is not a panic.
	applyAccessGrant(nil, memqlengine.AccessGrant{EveryAccount: true, PrimaryStaff: true})
}

// MyAccess names the account this connection's session acts in and how it was
// set (account switching, Task 1.4). The stream binds the account on the
// context (a later task); the handler reads it back, bare, only for the person
// it was bound for. A connection with nothing bound answers empty for both.
func TestMyAccessNamesTheSessionsAccountAndHowItWasSet(t *testing.T) {
	eng := gateTestEngine(t)
	ask := func(bind func(context.Context) context.Context) *memqlv1.MyAccessResult {
		s, stream := gateTestSession(t, eng, auth.RoleReader)
		s.access, s.accessLoaded = nil, false
		stream.ctx = bind(auth.ContextWithClaims(context.Background(), map[string]any{"sub": myAccessSessionUser, "sid": "v1:identity:session:session-my-access"}))
		s.service.identityResolver = auth.NewIdentityResolver(myAccessUserLookup(func(context.Context, string) (any, error) {
			return []map[string]any{{"role": string(auth.RoleReader), "displayName": "Resolved caller"}}, nil
		}), s.logger)
		return askMyAccess(t, s, stream, "session-account")
	}

	for _, setBy := range []string{auth.SessionAccountDefault, auth.SessionAccountChosen, auth.SessionAccountDoor} {
		got := ask(func(ctx context.Context) context.Context {
			return auth.ContextWithSessionAccount(ctx, myAccessSessionUser, auth.SessionAccount{Account: "v1:accounts:account:client", SetBy: setBy})
		})
		if got.GetSessionAccountId() != "client" || got.GetSessionAccountSetBy() != setBy {
			t.Fatalf("set by %q: %+v", setBy, got)
		}
	}

	if got := ask(func(ctx context.Context) context.Context { return ctx }); got.GetSessionAccountId() != "" || got.GetSessionAccountSetBy() != "" {
		t.Fatalf("an unbound connection named an account: %+v", got)
	}
	// A binding made for somebody else is not this person's.
	got := ask(func(ctx context.Context) context.Context {
		return auth.ContextWithSessionAccount(ctx, "v1:identity:user:somebody-else", auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen})
	})
	if got.GetSessionAccountId() != "" || got.GetSessionAccountSetBy() != "" {
		t.Fatalf("another person's binding was read: %+v", got)
	}
}
