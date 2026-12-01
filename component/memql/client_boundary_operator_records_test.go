package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// The owner role's operator records, with no database (the owner's decision
// "Option A"; client_boundary_cluster_owner.go). A stored role is stated with
// withStoredRole; a stored role nobody stated cannot be read on these engines,
// which is a read that failed. client_boundary_operator_records_db_test.go
// holds what the rule does to reads and writes against a database.

func TestOnlyAPureClusterOwnerTierKindIsAnOperatorRecord(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for concept, want := range map[string]bool{
		"v1:shopify:store":         true, // the cluster-owner tier with a read floor
		"v1:shopify:product":       true, // mirrored from the store
		"v1:commerce:quote":        true,
		"v1:campaigns:sendJob":     true,
		"v1:campaigns:suppression": true,
		"v1:library:folder":        false, // the owned tier with the cluster-owner arm
		"v1:work:goal":             false,
		"v1:notes:note":            false, // the owned tier alone
		"v1:pipelines:run":         false, // owned, with a read floor
		conceptPlatformSite:        false, // an organization kind
		"v1:agents:agent":          false, // declares no tier
		conceptAccount:             false, // administration, no boundary kind
		"v1:calendar:bookingHours": false, // held by the cluster-owner rule, owned
	} {
		require.Equal(t, want, operatorRecordConcept(concept), "%s", concept)
	}
}

func TestTheOwnerRoleIsTheStoredRole(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountViewer}}
	const quote, folder = "v1:commerce:quote", "v1:library:folder"
	allowed := "acme self v1:accounts:account:acme v1:accounts:account:self v1:identity:account:acme v1:identity:account:self"

	// The owner's own session, his row saying owner: an operator record is not
	// cut and the cluster-owner arm is not held on it; a client member's
	// folder is cut and held as before.
	owner := boundaryTestSession(t, "u", auth.RoleOwner, in)
	withStoredRole(t, owner, "u", auth.RoleOwner)
	e := contentEngine(owner)
	require.True(t, e.primaryOwnerActs(owner))
	require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(owner, quote)))
	require.Equal(t, "const(true)", boundaryShape(e.clusterOwnerArmPredicate(owner, quote)))
	require.NotEqual(t, "const(true)", boundaryShape(e.contentPredicate(owner, folder)))
	require.NotEqual(t, "const(true)", boundaryShape(e.clusterOwnerArmPredicate(owner, folder)))

	// The same session after a demotion: the session still says owner, the
	// row does not, and nothing is exempt.
	demoted := boundaryTestSession(t, "u", auth.RoleOwner, in)
	withStoredRole(t, demoted, "u", auth.RoleAdmin)
	require.False(t, e.primaryOwnerActs(demoted))
	require.Equal(t, "accountId in ["+allowed+"] orNone", boundaryShape(e.contentPredicate(demoted, quote)))
	require.NotEqual(t, "const(true)", boundaryShape(e.clusterOwnerArmPredicate(demoted, quote)))

	// A borrow of him (a writer's stand-in): his row decides, as in his own
	// session. The tier then reads the writer's role, which has no arm.
	borrowed := auth.ContextWithUserActor(boundaryTestRequest(in), "u")
	withStoredRole(t, borrowed, "u", auth.RoleOwner)
	require.True(t, e.primaryOwnerActs(borrowed))
	require.Equal(t, "const(true)", boundaryShape(e.contentPredicate(borrowed, quote)))
	borrowedDemoted := auth.ContextWithUserActor(boundaryTestRequest(in), "u")
	withStoredRole(t, borrowedDemoted, "u", auth.RoleDeveloper)
	require.False(t, e.primaryOwnerActs(borrowedDemoted))

	// A session whose own role is lower is not acting in the owner role, and
	// asks for no stored role to say so.
	developer := boundaryTestSession(t, "u", auth.RoleDeveloper, in)
	require.False(t, e.primaryOwnerActs(developer))
	require.False(t, storedRoleAsked(developer, "u"), "a developer's own session asked for the stored role")

	// Nobody the boundary does not judge is asked: a client's own person, the
	// operator credential, the cluster acting for itself.
	viewer := boundaryTestSession(t, "u", auth.Role("viewer"), in)
	require.False(t, e.primaryOwnerActs(viewer))
	require.False(t, storedRoleAsked(viewer, "u"))
	claims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	operator := contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims)), e)
	require.False(t, e.primaryOwnerActs(operator))
	system := auth.ContextWithSystemActor(boundaryTestRequest(in), "sweep")
	require.False(t, e.primaryOwnerActs(system))
}

// In the owner's own session the judged test reads nothing, and his allowed set
// must not come to depend on the read the owner role's question makes: asked
// first, a read that fails withholds the exemption and nothing else. (With a
// read the judged test needed, off his session, the existing rule holds: a
// failed read gives the marked account alone, TestAFailedRoleReadOpensNothing.)
func TestAFailedOwnerRoleReadInTheOwnSessionNarrowsNothing(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	in := map[string]map[string]auth.AccountRole{"u": {"acme": auth.AccountDeveloper}}
	own := boundaryTestSession(t, "u", auth.RoleOwner, in)
	e := contentEngine(own)

	require.False(t, e.primaryOwnerActs(own), "the read fails on this engine: no exemption")
	require.True(t, storedRoleAsked(own, "u"), "the owner role's own session asks for its stored role")
	require.True(t, e.storedRoleReadFailed(own, "u"))
	require.Equal(t, []string{"acme", "self"}, e.approvedOperatorAccounts(own), "the set the sign-in vouches for, as if nothing had been read")
	require.NotEqual(t, "const(true)", boundaryShape(e.contentPredicate(own, "v1:commerce:quote")), "and the boundary cuts the operator record")
}
