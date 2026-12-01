package memql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/metrics"
)

// The pure cluster-owner tier inside a client account (the owner's decision
// "Option A", 2026-12-01; client_boundary_cluster_owner.go). The kinds that
// declare @rowAuthz(clusterOwner), with or without a read floor (a Shopify
// store, its mirrored shop data, the commerce records, a campaign's send job),
// stay with the owner ROLE acting as himself, inside and outside client
// accounts, whether or not a client placed him and at whatever role: for him
// they are exempt from the client boundary's read and write halves and from
// the hold that keeps a judged person inside a client account to the role it
// gave them. "The owner role" is read from the person's STORED role, so a
// demoted owner whose session still says owner gets nothing. Everything else
// is as built: a client member's private row (the owned tier with the
// cluster-owner second arm) keeps the boundary and the hold, a primary
// developer's read floor stays under the boundary, and a client's own people
// gain nothing.
//
// THE CAST is boundaryCast's: primary-owner (the cluster owner, a Developer of
// "client" after the transfer, the owner of "other"), own2 (a second
// owner-role person in no client account), dev and adm (primary staff in no
// account), the client's own people (client-owner, its Owner; developer-a,
// developer-b and member, its Viewers; all with the cluster role viewer), and
// "third", a client account nobody from the primary side is in.

const (
	opStore       = "v1:shopify:store"
	opProduct     = "v1:shopify:product"
	opSendJob     = "v1:campaigns:sendJob"
	opSuppression = "v1:campaigns:suppression"
	opQuote       = "v1:commerce:quote"
)

// operatorRecords writes, recorded under account, a Shopify store, a product
// of that store (a mirror row) and a campaign send job, every field each
// concept requires present so a write the rules admit over them validates, and
// returns the stored ids by kind.
func operatorRecords(t *testing.T, e *MemQLEngine, account string) map[string][]string {
	t.Helper()
	store, product, job := "store-"+account, "product-"+account, "job-"+account
	seedRowIn(t, e, opStore, store, "", "", account, map[string]any{"domain": account + "-shop.myshopify.com", "name": "Shop of " + account, "status": "live"})
	seedRowIn(t, e, opProduct, product, "", "", account, map[string]any{
		"storeId": store, "gid": "gid://shopify/Product/" + account, "title": "Mug",
		"updatedAt": "2026-11-30T10:00:00Z", "syncedAt": "2026-11-30T10:00:00Z",
	})
	seedRowIn(t, e, opSendJob, job, "", "", account, map[string]any{
		"campaignId": "v1:campaigns:campaign:camp-" + account, "campaignOwnerUserId": userRef("client-owner"),
		"audienceId": "v1:campaigns:audience:aud-" + account, "templateId": "v1:campaigns:template:tpl-" + account, "status": "paused",
	})
	return map[string][]string{opStore: {store}, opProduct: {product}, opSendJob: {job}}
}

// allOf is every id rows holds, as a read's answer.
func allOf(rows map[string][]string) map[string]bool {
	out := map[string]bool{}
	for _, stored := range rows {
		for _, id := range stored {
			out[id] = true
		}
	}
	return out
}

func storeStatusCall(id, status string) string {
	return fmt.Sprintf(`mutation setStoreStatus(storeId: %s, status: %s)`, langparser.QuoteString(id), langparser.QuoteString(status))
}

// changesOperatorRecords changes account's store through its mutation and its
// send job through the raw insert, as ctx, and requires each to be stored.
func changesOperatorRecords(t *testing.T, e *MemQLEngine, ctx func() context.Context, who, account, storeStatus, jobStatus string) {
	t.Helper()
	require.NoError(t, writeOn(e, ctx(), storeStatusCall("store-"+account, storeStatus)), "%s changes %s's store", who, account)
	require.Equal(t, storeStatus, storedVersionOf(t, e, opStore, "store-"+account)["status"], "%s: the store's status", who)
	require.NoError(t, writeOn(e, ctx(), rawInsertOf(t, opSendJob, "job-"+account, map[string]any{"status": jobStatus})), "%s changes %s's send job", who, account)
	require.Equal(t, jobStatus, storedVersionOf(t, e, opSendJob, "job-"+account)["status"], "%s: the send job's status", who)
}

// refusedOperatorRecords requires both writes of changesOperatorRecords to be
// refused, and nothing stored.
func refusedOperatorRecords(t *testing.T, e *MemQLEngine, ctx func() context.Context, who, account string) {
	t.Helper()
	before := storedVersionOf(t, e, opStore, "store-"+account)["status"]
	require.Error(t, writeOn(e, ctx(), storeStatusCall("store-"+account, "error")), "%s changed %s's store", who, account)
	require.Equal(t, before, storedVersionOf(t, e, opStore, "store-"+account)["status"])
	job := storedVersionOf(t, e, opSendJob, "job-"+account)["status"]
	require.Error(t, writeOn(e, ctx(), rawInsertOf(t, opSendJob, "job-"+account, map[string]any{"status": "failed"})), "%s changed %s's send job", who, account)
	require.Equal(t, job, storedVersionOf(t, e, opSendJob, "job-"+account)["status"])
}

// storeEvent is a live event of a stored row on a stream ctx's own sign-in
// opened, decided as AdmitSubscriptionRow decides it at fan-out.
func storeEvent(t *testing.T, e *MemQLEngine, stream context.Context, concept, id string) SubscriptionAdmission {
	t.Helper()
	actor, _ := auth.AccessFromContext(stream)
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s was not stored", concept, id)
	return AdmitSubscriptionRow(e.SubscriptionRankContext(stream), actor, concept, id, row.Payload)
}

func TestTheOwnerRoleReadsAndChangesAClientsOperatorRecordsWithNoPlace(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "third")
	seedRowIn(t, e, "v1:library:folder", "f-third", "ownerUserId", userRef("member"), "third", map[string]any{"name": "A member's folder"})
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	require.Empty(t, inAccountOf(t, e, "third", "primary-owner"), "fixture: no place in third")

	// Through the SQL half and the row gate, which must agree (readsOf), a
	// bound read by id, the unbound browse, and a live event on his stream.
	require.Equal(t, allOf(rows), readsOf(t, e, owner, "the primary owner, not placed", rows))
	require.True(t, rootsVisibleTo(t, e, owner(), `query storeById(storeId: "store-third")`)["store-third"], "storeById")
	require.True(t, rootsVisibleTo(t, e, owner(), `query sendJobById(sendJobId: "job-third")`)["job-third"], "sendJobById")
	require.True(t, rootsVisibleTo(t, e, owner(), rawRead(opProduct))["product-third"], "the unbound browse of the mirror")
	stream := ownSessionContext(t, context.Background(), "primary-owner", auth.RoleOwner)
	require.Equal(t, SubscriptionAdmit, storeEvent(t, e, stream, opStore, "store-third"), "the store's event on his own stream")
	require.Equal(t, SubscriptionAdmit, storeEvent(t, e, stream, opSendJob, "job-third"), "the send job's event on his own stream")

	// He changes the store through its mutation and the send job through the
	// raw insert, the escape the tier gives the cluster owner applying.
	changesOperatorRecords(t, e, owner, "the primary owner, not placed", "third", "paused", "cancelled")
	// A mirrored row is written by its connector alone, whoever asks: that
	// rule (mirror_write_guard.go) refuses the write before any other is asked,
	// the cluster owner included, so changing one is no rule's to give here.
	err := writeOn(e, owner(), rawInsertOf(t, opProduct, "product-third", map[string]any{"title": "Cup"}))
	require.ErrorIs(t, err, ErrMirrorWriteRefused)
	require.NotErrorIs(t, err, ErrOrganizationRowForbidden)

	// A second owner-role person is the owner role too.
	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }
	require.Equal(t, allOf(rows), readsOf(t, e, own2, "own2", rows))
	changesOperatorRecords(t, e, own2, "own2", "third", "live", "paused")

	// Only these kinds: a member's private folder in the same account is
	// still behind the boundary, for reading and for changing.
	folder := map[string][]string{"v1:library:folder": {"f-third"}}
	require.Empty(t, readsOf(t, e, owner, "the primary owner, a member's folder", folder))
	require.ErrorIs(t, writeOn(e, owner(), renameFolderCall("f-third", "Renamed")), ErrOrganizationRowForbidden)
	require.Equal(t, "A member's folder", storedVersionOf(t, e, "v1:library:folder", "f-third")["name"])
}

func TestTheOwnerRolePlacedAsAViewerStillReadsAndChangesThem(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "client")
	demoteToViewer(t, e)
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }

	require.Equal(t, allOf(rows), readsOf(t, e, owner, "the primary owner, a Viewer", rows))
	require.True(t, rootsVisibleTo(t, e, owner(), `query storeById(storeId: "store-client")`)["store-client"])
	// A Viewer changes none of the account's data, and placement holds a new
	// row to accounts the writer is in at Member or above: neither binds him
	// on these kinds, nor does the hold of the tier's escape.
	changesOperatorRecords(t, e, owner, "the primary owner, a Viewer", "client", "paused", "cancelled")
	changesOperatorRecords(t, e, func() context.Context { return auth.ContextWithInternalOrigin(owner()) }, "a Viewer's server code", "client", "live", "paused")
	require.NoError(t, writeOn(e, owner(), rawInsertOf(t, opSuppression, "sup-viewer", map[string]any{
		"accountId": "client", "reason": "manual", "suppressedAt": "2026-12-01T10:00:00Z", "emailDigest": "digest-viewer",
	})), "a Viewer files a new operator record in the account")
	require.Equal(t, "client", bareAccount(storedVersionOf(t, e, opSuppression, "sup-viewer")["accountId"]))
}

// Placement, for a new operator record of an account he is not in. A stated
// kind keeps the account a write names while recording is off, so the
// placement rule is what decides; the stamp's own check is the next test's.
func TestTheOwnerRoleFilesANewOperatorRecordInAClientAccountWithNoPlace(t *testing.T) {
	e := boundaryCast(t)
	suppression := func(id, account string) string {
		return rawInsertOf(t, opSuppression, id, map[string]any{
			"accountId": account, "reason": "manual", "suppressedAt": "2026-12-01T10:00:00Z", "emailDigest": "digest-" + id,
		})
	}
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	require.NoError(t, writeOn(e, owner(), suppression("sup-owner", "third")))
	require.Equal(t, "third", bareAccount(storedVersionOf(t, e, opSuppression, "sup-owner")["accountId"]))

	// Only operator records: a site is the account's data, and the owner files
	// none in an account that has not added him, as before.
	site := rawInsertOf(t, conceptPlatformSite, "site-owner-third", map[string]any{
		"ownerUserId": "primary-owner", "title": "site-owner-third", "hostname": "site-owner-third.memql.localhost", "kind": "spa", "status": "draft",
		"bundleRef": "blob://sites/site-owner-third/v1/", "accountId": "third",
	})
	require.ErrorContains(t, writeOn(e, owner(), site), notAMemberOfTheOrganization)
	require.Nil(t, storedVersionOf(t, e, conceptPlatformSite, "site-owner-third"))

	// Demoted, with a session that still says owner: the tier still lets the
	// session's owner role create the row, and placement, decided by the
	// stored role, holds it to the accounts he is in.
	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, e, "primary-owner", auth.RoleAdmin)
	require.ErrorIs(t, writeOn(e, owner(), suppression("sup-demoted", "third")), ErrClientAccountNotJoined)
	require.Nil(t, storedVersionOf(t, e, opSuppression, "sup-demoted"))
}

// The stamp asks an account a person's write names before placement does
// (callerMayWriteAccount); on an operator record it gives the owner role the
// answer placement gives. With recording on, so the stamp keeps the account.
func TestTheStampLetsTheOwnerRoleNameAClientAccountOnAnOperatorRecord(t *testing.T) {
	f := newStampFixture(t, "stamp-operator-record")
	owner := "stamp-oprec-owner-" + f.suffix
	seedPrincipal(t, f.engine, owner, auth.RoleOwner)
	quote := func() map[string]any {
		return map[string]any{
			"storeId": "stamp-oprec-store-" + f.suffix, "quoteNumber": "Q-1", "companyGid": "gid://shopify/Company/1",
			"currencyCode": "USD", "status": "draft", "accountId": f.beta,
		}
	}
	stored := f.mustInsert(f.person(owner, auth.RoleOwner), opQuote, f.id("quote"), quote())
	require.Equal(t, f.beta, f.accountOf(opQuote, stored), "the quote is filed under the account the owner named")

	// A goal is no operator record: the account it names is still held to
	// the accounts the owner is in.
	goal := goalPayload()
	goal["accountIds"] = []string{f.beta}
	_, err := f.insert(f.person(owner, auth.RoleOwner), conceptGoal, f.id("goal"), goal)
	require.ErrorContains(t, err, "organization_forbidden")

	// Demoted, with a session that still says owner: the stored role decides.
	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, f.engine, owner, auth.RoleAdmin)
	_, err = f.insert(f.person(owner, auth.RoleOwner), opQuote, f.id("quote"), quote())
	require.ErrorContains(t, err, "organization_forbidden")
}

// Placed at any role, he holds that role and nothing more on a client member's
// private row; the operator records stay his at every role.
func TestAtEveryPlaceTheOwnerHoldsOnlyItsRoleOnAMembersPrivateRow(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "client")
	seedRowIn(t, e, "v1:library:folder", "f-member", "ownerUserId", userRef("member"), "client", map[string]any{"name": "A member's folder"})
	seedRowIn(t, e, conceptNote, "note-member", "ownerUserId", userRef("member"), "client", map[string]any{"title": "A member's note", "body": "private"})
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	folder := map[string][]string{"v1:library:folder": {"f-member"}}

	for i, place := range []struct {
		role auth.AccountRole
		err  error
	}{
		{auth.AccountViewer, ErrClientAccountViewer},
		{auth.AccountMember, ErrClientAccountRoleBinds},
		{auth.AccountDeveloper, ErrClientAccountRoleBinds},
		{auth.AccountAdmin, ErrClientAccountRoleBinds},
	} {
		_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": string(place.role)})
		require.NoError(t, err)
		require.Equal(t, place.role, inAccountOf(t, e, "client", "primary-owner"), "fixture: the account made him %s", place.role)

		require.Empty(t, readsOf(t, e, owner, "the primary owner, "+string(place.role)+", a member's folder", folder))
		require.ErrorIs(t, writeOn(e, owner(), renameFolderCall("f-member", "Renamed")), place.err, "the folder, as %s", place.role)
		require.ErrorIs(t, writeOn(e, owner(), rawInsertOf(t, conceptNote, "note-member", map[string]any{"title": "Changed"})), place.err, "the note, as %s", place.role)

		require.Equal(t, allOf(rows), readsOf(t, e, owner, "the primary owner, "+string(place.role), rows))
		status := []string{"paused", "live", "paused", "live"}[i]
		changesOperatorRecords(t, e, owner, "the primary owner, "+string(place.role), "client", status, []string{"cancelled", "paused", "queued", "paused"}[i])
	}
	require.Equal(t, "A member's folder", storedVersionOf(t, e, "v1:library:folder", "f-member")["name"])
	require.Equal(t, "A member's note", storedVersionOf(t, e, conceptNote, "note-member")["title"])
}

// The read floor names a rank, and the owner's decision is for the owner role
// alone: a primary developer nobody placed reads no client's store through it.
func TestAPrimaryDeveloperWithNoPlaceStillReadsNoClientStore(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "third")
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }
	require.Empty(t, readsOf(t, e, dev, "dev, not placed", rows))
	require.False(t, rootsVisibleTo(t, e, dev(), `query storeById(storeId: "store-third")`)["store-third"])
	require.False(t, rootsVisibleTo(t, e, dev(), rawRead(opStore))["store-third"])
	stream := ownSessionContext(t, context.Background(), "dev", auth.RoleDeveloper)
	require.Equal(t, SubscriptionDeny, storeEvent(t, e, stream, opStore, "store-third"))
	refusedOperatorRecords(t, e, dev, "dev, not placed", "third")
	// The primary account's store is read from the floor as before.
	seedRowIn(t, e, opStore, "store-self", "", "", "self", map[string]any{"domain": "self-shop.myshopify.com"})
	require.True(t, rootsVisibleTo(t, e, dev(), `query storeById(storeId: "store-self")`)["store-self"])
}

func TestAClientsOwnOwnerReachesNoOperatorRecord(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "client")
	clientOwner := func() context.Context { return ownSession(t, e, "client-owner", clientOwnerRole) }
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, "client", "client-owner"), "fixture: the account's own Owner")
	require.Empty(t, readsOf(t, e, clientOwner, "the client's own Owner", rows))
	require.False(t, rootsVisibleTo(t, e, clientOwner(), `query storeById(storeId: "store-client")`)["store-client"])
	stream := ownSessionContext(t, context.Background(), "client-owner", clientOwnerRole)
	require.Equal(t, SubscriptionDeny, storeEvent(t, e, stream, opStore, "store-client"))
	refusedOperatorRecords(t, e, clientOwner, "the client's own Owner", "client")

	// A token that still says owner, for a person whose row says viewer, is
	// judged by the boundary and is no owner role to the decision: the stored
	// role is not the owner's. In "other", an account the person is not in,
	// it reads and changes nothing. (In their own accounts such a token keeps
	// what the role on the context reaches there, the read floor among them,
	// which is the stated limit of the read floor and not this rule's.)
	other := operatorRecords(t, e, "other")
	claims := map[string]any{"sub": conceptIdentityUser + ":client-owner", "role": string(auth.RoleOwner)}
	stale := func() context.Context {
		return contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims)), e)
	}
	require.Empty(t, readsOf(t, e, stale, "the client's Owner with a token that says owner", other))
	refusedOperatorRecords(t, e, stale, "the client's Owner with a token that says owner", "other")
}

// "The owner role" is the person's stored role, read once per request as the
// boundary reads it, in his own session and in a borrow of him alike: a person
// demoted from owner whose session still says owner gets nothing, and a read
// cached while he was the owner is not served to him after.
func TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "third")
	clientRows := operatorRecords(t, e, "client")
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	borrowedServer := func() context.Context { return auth.ContextWithInternalOrigin(borrowedRequest(e, "primary-owner")) }
	call := `query storeById(storeId: "store-third")`
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("storeById", true) }

	// The owner: read twice, the second answered from the cache. A borrow of
	// him, under internal origin, changes the send job.
	require.True(t, rootsVisibleTo(t, e, owner(), call)["store-third"])
	start := hits()
	require.True(t, rootsVisibleTo(t, e, owner(), call)["store-third"])
	require.Equal(t, start+1, hits(), "precondition: the read is answered from the cache")
	require.NoError(t, writeOn(e, borrowedServer(), rawInsertOf(t, opSendJob, "job-third", map[string]any{"status": "cancelled"})), "a borrow of the owner")
	keyAsOwner := e.planCacheSignature(owner(), mustPlan(t, e, call))

	// Demoted to admin; his session still carries the owner role.
	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, e, "primary-owner", auth.RoleAdmin)
	require.NotEqual(t, keyAsOwner, e.planCacheSignature(owner(), mustPlan(t, e, call)), "the key moved with the stored role")
	start = hits()
	require.False(t, rootsVisibleTo(t, e, owner(), call)["store-third"], "demoted, he reads no client store, and the entry cached before was not served")
	require.Equal(t, start, hits(), "the demoted read was not answered from the cache")
	require.Empty(t, readsOf(t, e, owner, "the demoted owner", rows))
	stream := ownSessionContext(t, context.Background(), "primary-owner", auth.RoleOwner)
	require.Equal(t, SubscriptionDeny, storeEvent(t, e, stream, opStore, "store-third"), "nor on his stream")
	refusedOperatorRecords(t, e, owner, "the demoted owner", "third")
	require.Error(t, writeOn(e, borrowedServer(), rawInsertOf(t, opSendJob, "job-third", map[string]any{"status": "queued"})), "a borrow of the demoted owner")
	require.Equal(t, "cancelled", storedVersionOf(t, e, opSendJob, "job-third")["status"])
	// Where he is placed (a Developer of client) he holds that role: no send
	// job of the account, the tier being the cluster owner's alone.
	require.False(t, readsOf(t, e, owner, "the demoted owner in client", map[string][]string{opSendJob: clientRows[opSendJob]})["job-client"])

	// The owner again: the next request reads it.
	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, e, "primary-owner", auth.RoleOwner)
	require.True(t, rootsVisibleTo(t, e, owner(), call)["store-third"])
	require.Equal(t, allOf(rows), readsOf(t, e, owner, "the owner again", rows))
}

// mustPlan is the parsed plan of one call, for its cache signature.
func mustPlan(t *testing.T, e *MemQLEngine, call string) *QueryPlan {
	t.Helper()
	plan, err := e.parseWithFunctions(call, e.functions, nil, false)
	require.NoError(t, err)
	return plan
}

// The trigger gate of authored automations asks the boundary of a row for the
// automation's owner, as a read of theirs would, on a borrow of them: the
// owner role's automation is handed a client's operator record, and not a
// client member's folder; a primary developer's is handed neither.
func TestAnOwnerRolesAutomationIsHandedAClientsOperatorRecord(t *testing.T) {
	e := boundaryCast(t)
	store := map[string]any{"domain": "third-shop.myshopify.com", accountField: "third"}
	folder := map[string]any{"ownerUserId": userRef("member"), accountField: "third", "name": "A member's folder"}
	ask := func(owner, concept, id string, row map[string]any) bool {
		return e.AuthoredTriggerAllowed(context.Background(), owner, "b1", concept, concept+":"+id, row)
	}
	for _, owner := range []string{"primary-owner", "own2"} {
		require.True(t, ask(owner, opStore, "store-third", store), "%s's automation and a client's store", owner)
		require.False(t, ask(owner, "v1:library:folder", "f-third", folder), "%s's automation and a client member's folder", owner)
	}
	require.False(t, ask("dev", opStore, "store-third", store), "a primary developer's automation and a client's store")
}

// Nobody the boundary does not judge sees a change.
func TestTheClusterAndTheOperatorCredentialStillReachEveryOperatorRecord(t *testing.T) {
	e := boundaryCast(t)
	rows := operatorRecords(t, e, "third")
	for _, actor := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"the operator credential", operatorCredential},
		{"the cluster acting for itself", func() context.Context { return auth.ContextWithSystemActor(context.Background(), "operator-records") }},
		{"the edge publisher", edgePublishContext},
	} {
		require.Equal(t, allOf(rows), readsOf(t, e, actor.ctx, actor.name, rows))
	}
	changesOperatorRecords(t, e, operatorCredential, "the operator credential", "third", "paused", "cancelled")
	changesOperatorRecords(t, e, edgePublishContext, "the edge publisher", "third", "live", "paused")
}

// Two replicas over one database agree: the stored role is read per request,
// so a demotion written on one is the answer on the other at its next request,
// and the other's cache does not serve the answer it gave before.
func TestTwoReplicasAgreeOnTheOwnerRolesOperatorRecords(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	operatorRecords(t, a, "third")
	call := `query storeById(storeId: "store-third")`
	readOnB := func() bool {
		t.Helper()
		return rootsVisibleTo(t, b, ownSession(t, b, "primary-owner", auth.RoleOwner), call)["store-third"]
	}
	require.True(t, readOnB(), "the owner role reads a client's store on the other replica")
	require.True(t, readOnB())

	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, a, "primary-owner", auth.RoleAdmin)
	require.False(t, readOnB(), "demoted on one replica, the other's next read does not open it")

	time.Sleep(2 * time.Millisecond)
	seedPrincipal(t, a, "primary-owner", auth.RoleOwner)
	require.True(t, readOnB(), "and the owner again is the answer at the next read")
	require.NoError(t, writeOn(b, ownSession(t, b, "primary-owner", auth.RoleOwner), storeStatusCall("store-third", "paused")))
	require.Equal(t, "paused", storedVersionOf(t, a, opStore, "store-third")["status"])
}
