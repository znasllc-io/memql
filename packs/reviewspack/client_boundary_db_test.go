package reviewspack_test

// client_boundary_db_test.go -- THE PACK'S OWN WORK FOR A CLIENT'S ROW, IN ITS
// MERCHANT'S NAME (client approval design, step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md, row 28),
// against a real database and a real engine.
//
// The daily ask writes each buyer's link as the owner of the store's site, and
// an erasure rewrites the link as the person the link names. Nothing changes a
// row's owner, so both can be a primary developer the client account never
// admitted, or one it removed, and the client boundary judges such a person by
// their stored role. Without a mark it refuses the client's own link: no
// buyer is asked for a review, and an erasure returns before either redaction,
// which leaves the reviewer's data in the database. merchantContext marks the
// borrow as the server's own work for the row's account; that is what this
// test pins, in two halves: the work is done, and the same write made under
// merchantContext with a blank account (the mark removed by hand) is refused.
//
// THE CAST: dev, a person with the cluster role developer in no client
// account; clientOwner, the owner of acme, with the cluster role reader (the
// viewer rung), the store's named owner who approves removals; acme, a client
// account holding its owner's membership (dbtest.SeedClientAccount). Rows that
// name dev under acme are planted through the seeding identity.
//
// Postgres-gated: skips when no database is reachable; MEMQL_REQUIRE_DB=1
// turns that skip into a failure.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/packs/reviewspack"
)

// plantReviewsRow writes one row through the seeding identity, which no rule
// judges.
func plantReviewsRow(t *testing.T, eng *memql.MemQLEngine, concept, id string, payload map[string]any) {
	t.Helper()
	if _, err := eng.Execute(seedCtx(), rawReviewsInsert(concept, id, payload)); err != nil {
		t.Fatalf("plant %s %s: %v", concept, id, err)
	}
}

// requestCall is the pack's own write of one buyer's link (putReviewRequest),
// over the fields of row.
func requestCall(row map[string]any) string {
	raw, _ := json.Marshal(row)
	args := map[string]any{}
	_ = json.Unmarshal(raw, &args)
	call := "putReviewRequest("
	first := true
	for _, key := range []string{"requestId", "storeId", "accountId", "siteId", "orderGid", "productHandle", "email", "tokenHash",
		"issuedAt", "expiresAt", "erasedAt", "sendState", "sendNote"} {
		value, ok := args[key]
		if !ok {
			continue
		}
		if !first {
			call += ", "
		}
		first = false
		call += key + ": " + quote(asText(value))
	}
	return call + ")"
}

// unmarkedMerchant is the mark removed by hand: merchantContext with a blank
// account, at internal origin as every write of the pack is.
func unmarkedMerchant(owner string) context.Context {
	return auth.ContextWithInternalOrigin(reviewspack.MerchantContextForTest(context.Background(), owner, ""))
}

// reviewsClientStore is one store of acme, a client account, whose site names
// dev, and a paid order of it that a review link is due for. Every id is
// unique per run, because the database tests do not clean up.
type reviewsClientStore struct {
	eng                       *memql.MemQLEngine
	n                         string
	dev, clientOwner          string // bare user ids
	acme, store, site, handle string
	owner                     string // the site's ownerUserId as stored: dev, canonical
	orderGid                  string
}

// newReviewsClientStore seeds the cast, acme, dev's site of acme bound to a
// fresh store whose settings are tied to acme and name clientOwner as the
// owner who approves removals, and the mirrored order the daily ask finds.
func newReviewsClientStore(t *testing.T) reviewsClientStore {
	t.Helper()
	// A retryable request seals its bearer before writing it.
	t.Setenv(secret.EnvMasterKey, strings.Repeat("17", 32))
	n := strconv.FormatInt(time.Now().UnixNano(), 36)
	c := reviewsClientStore{eng: livePackEngine(t), n: n, dev: "user-b9d-dev-" + n, clientOwner: "user-b9d-acme-owner-" + n,
		acme: "acme-reviews-" + n, store: "store-reviews-b9d-" + n, site: "site-reviews-b9d-" + n, handle: "floss-picks-" + n,
		orderGid: "gid://shopify/Order/b9d" + n}
	// READER, the viewer rung's compiled name: this engine installs no role
	// catalog, so the catalog's slug for the rung would hold nothing here.
	for user, role := range map[string]auth.Role{c.dev: auth.RoleDeveloper, c.clientOwner: auth.RoleReader} {
		plantReviewsRow(t, c.eng, "v1:identity:user", user, map[string]any{"displayName": user,
			"primaryEmail": user + "@example.test", "role": string(role), "active": true})
	}
	dbtest.SeedClientAccount(t, nil, c.acme, "Acme", c.clientOwner, "app:email", "app:pipelines", "app:deployables")
	c.forgetAuthority()
	seedSiteIn(t, c.eng, c.site, "v1:identity:user:"+c.dev, c.store, c.acme)
	c.owner = siteOwnerOf(t, c.site)
	plantReviewsRow(t, c.eng, "v1:reviews:reviewSettings", reviewspack.SettingsRowID(c.store), map[string]any{
		"ownerUserId": c.owner, "storeId": c.store, "accountId": c.acme, "publicDisplay": false, "requestsEnabled": true,
		"requestTemplateId": "tmpl-b9d", "requestSenderIdentityId": "si-b9d", "removalApproverUserId": c.clientOwner,
	})
	processed := time.Now().UTC().Add(-14*24*time.Hour - time.Hour).Format(time.RFC3339)
	money := map[string]any{"shopMoney": map[string]any{"amount": "24.00", "currencyCode": "USD"}}
	seedMirror(t, c.eng, "v1:shopify:order", "order-b9d-"+n, map[string]any{"storeId": c.store, "gid": c.orderGid,
		"email": "buyer@example.com", "name": "#1009", "displayFinancialStatus": "PAID", "totalPriceSet": money, "processedAt": processed})
	seedMirror(t, c.eng, "v1:shopify:orderLineItem", "line-b9d-"+n, map[string]any{"storeId": c.store, "gid": "gid://shopify/LineItem/b9d" + n,
		"parentGid": c.orderGid, "productGid": "gid://shopify/Product/b9d" + n, "priceAfterAllDiscountsBeforeTaxesSet": money, "title": "Floss Picks"})
	seedMirror(t, c.eng, "v1:shopify:product", "product-b9d-"+n, map[string]any{"storeId": c.store, "gid": "gid://shopify/Product/b9d" + n,
		"handle": c.handle, "title": "Floss Picks"})
	return c
}

// forgetAuthority drops what the engine holds of accounts, groups and
// memberships: the fixture inserts those rows around the engine.
func (c reviewsClientStore) forgetAuthority() {
	for _, concept := range []string{"v1:accounts:account", "v1:identity:group", "v1:identity:groupMembership"} {
		c.eng.InvalidateCacheForConcept(concept)
	}
}

// placeInAcme gives user an active place in acme at role, approved by acme's
// owner: the membership of acme's own group that account access management
// writes, inserted directly as dbtest.SeedClientAccount inserts its own.
func (c reviewsClientStore) placeInAcme(t *testing.T, user, role string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"ownerUserId": "", "accountId": "v1:accounts:account:" + c.acme,
		"groupId": "v1:identity:group:acct-" + c.acme, "userId": "v1:identity:user:" + user, "status": "active", "origin": "added",
		"organizationRole": role, "addedBy": c.clientOwner, "clientApprovedBy": c.clientOwner})
	id := "v1:identity:groupMembership:acct-" + c.acme + "-" + user
	at := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := liveDB.DB.ExecContext(context.Background(), `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture','v1:identity:groupMembership','object','{}',$3,'{"kind":"system","name":"test-fixture"}')`,
		id, at, string(payload)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = liveDB.DB.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = $1 AND "createdAt" = $2`, id, at)
	})
	c.forgetAuthority()
}

// requestOfOrder is the stored id of the newest link of the store's order, ""
// when there is none.
func (c reviewsClientStore) requestOfOrder(t *testing.T) string {
	t.Helper()
	var id string
	err := liveDB.DB.QueryRowContext(context.Background(),
		`SELECT id FROM "MemoryNodes" WHERE concept = 'v1:reviews:reviewRequest' AND payload->>'orderGid' = $1 ORDER BY "createdAt" DESC LIMIT 1`,
		c.orderGid).Scan(&id)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(id, "v1:reviews:reviewRequest:")
}

// THE DAILY ASK ISSUES A CLIENT'S LINK AS THE SITE'S OWNER, and the store's
// named owner erases a reviewer's data, when that site's owner is not in the
// account (row 28: due.go and erase.go through merchantContext).
func TestAReviewIsRequestedAndAReviewerErasedWhenTheOwnerIsNotInTheAccount(t *testing.T) {
	c := newReviewsClientStore(t)
	eng, owner := c.eng, c.owner
	now := time.Now().UTC()

	// THE MARK REMOVED BY HAND: a link the daily ask writes for acme, under
	// merchantContext with a blank account. dev is judged and not in acme, so
	// the new row is refused by placement.
	_, err := eng.Execute(unmarkedMerchant(owner), requestCall(map[string]any{"requestId": "request-b9d-unmarked-" + c.n,
		"storeId": c.store, "accountId": c.acme, "siteId": c.site, "orderGid": c.orderGid, "productHandle": c.handle,
		"email": "buyer@example.com", "tokenHash": reviewspack.TokenHashForTest("unmarked-" + c.n),
		"issuedAt": now.Format(time.RFC3339Nano), "expiresAt": now.Add(14 * 24 * time.Hour).Format(time.RFC3339Nano), "sendState": "pending"}))
	if !errors.Is(err, memql.ErrClientAccountNotJoined) {
		t.Fatalf("a link written under the unmarked borrow: %v, want %v", err, memql.ErrClientAccountNotJoined)
	}
	if got := versionsOf(t, "v1:reviews:reviewRequest", "request-b9d-unmarked-"+c.n); got != 0 {
		t.Fatalf("a refused link wrote %d versions", got)
	}

	// THE PACK'S OWN WORK: the store's automation runs the daily ask. The order
	// mail route is not linked into this engine, so the send fails and the
	// link is recorded as failed, ready for the next run to ask again.
	automation := auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "client-boundary-automation"))
	summary := payloadOf(t, eng, automation, `builtin reviewsSendDueRequests(storeId: `+quote(c.store)+`)`)
	if summary["considered"] != float64(1) {
		t.Fatalf("summary = %v, want the one due line considered", summary)
	}
	requestID := c.requestOfOrder(t)
	if requestID == "" {
		t.Fatal("the daily ask issued no link for acme's order")
	}
	issued := latestOf(t, "v1:reviews:reviewRequest", requestID)
	if issued["ownerUserId"] != owner || bareAccount(asText(issued["accountId"])) != c.acme || issued["sendState"] != "failed" ||
		asText(issued["email"]) != "buyer@example.com" {
		t.Fatalf("the issued link is %+v, want the buyer's, naming %s, under %s, failed (no mail route here)", issued, owner, c.acme)
	}

	// The buyer wrote a review through it, and edited it once.
	reviewID := reviewspack.ReviewIDForRequestForTest(requestID)
	for revision, body := range []string{"My first words.", "My edited words."} {
		plantReviewsRow(t, eng, "v1:reviews:review", reviewID, map[string]any{"ownerUserId": owner, "storeId": c.store,
			"siteId": c.site, "productHandle": c.handle, "title": "Great picks", "body": body, "rating": 5,
			"authorName": "Bea Buyer", "authorEmail": "buyer@example.com", "accountId": c.acme, "requestId": requestID,
			"verifiedBuyer": true, "revision": revision + 1})
	}

	// THE MARK REMOVED BY HAND, again: the erasure's rewrite of the link under
	// merchantContext with a blank account is refused, and the link is as it
	// was.
	erased := map[string]any{}
	for key, value := range issued {
		erased[key] = value
	}
	erased["requestId"], erased["email"], erased["erasedAt"] = requestID, "", now.Format(time.RFC3339Nano)
	erased["sendState"], erased["sendNote"] = "skipped", "reviewer data erased"
	if _, err := eng.Execute(unmarkedMerchant(owner), requestCall(erased)); !errors.Is(err, memql.ErrOrganizationRowForbidden) {
		t.Fatalf("the erasure's rewrite under the unmarked borrow: %v, want %v", err, memql.ErrOrganizationRowForbidden)
	}
	if got := latestOf(t, "v1:reviews:reviewRequest", requestID); asText(got["erasedAt"]) != "" || asText(got["email"]) == "" {
		t.Fatalf("a refused rewrite changed the link: %+v", got)
	}

	// THE STORE'S NAMED OWNER ERASES the reviewer's data. The link is rewritten
	// as dev, marked for acme, and both redactions run.
	grantReviewsPart(t, eng, c.clientOwner)
	if _, err := eng.Execute(asPerson(c.clientOwner, auth.RoleReader),
		`builtin reviewsEraseReviewer(reviewId: `+quote(reviewID)+`, note: "asked by email")`); err != nil {
		t.Fatalf("the store's named owner could not erase: %v", err)
	}
	final := latestOf(t, "v1:reviews:reviewRequest", requestID)
	if asText(final["erasedAt"]) == "" || asText(final["email"]) != "" || final["ownerUserId"] != owner {
		t.Fatalf("the link after the erasure is %+v, want erased, with no email, still naming %s", final, owner)
	}
	var leftInRequests, leftInReviews, reviewVersions int
	if err := liveDB.DB.QueryRowContext(context.Background(),
		`SELECT count(*) FROM "MemoryNodes" WHERE concept = 'v1:reviews:reviewRequest' AND id = $1 AND (coalesce(payload->>'email','') <> '' OR coalesce(payload->>'erasedAt','') = '')`,
		"v1:reviews:reviewRequest:"+requestID).Scan(&leftInRequests); err != nil {
		t.Fatal(err)
	}
	if err := liveDB.DB.QueryRowContext(context.Background(),
		`SELECT count(*) FILTER (WHERE coalesce(payload->>'body','') <> '' OR coalesce(payload->>'authorName','') <> '' OR coalesce(payload->>'authorEmail','') <> '' OR coalesce(payload->>'erasedAt','') = ''), count(*) FROM "MemoryNodes" WHERE concept = 'v1:reviews:review' AND id = $1`,
		"v1:reviews:review:"+reviewID).Scan(&leftInReviews, &reviewVersions); err != nil {
		t.Fatal(err)
	}
	if leftInRequests != 0 || leftInReviews != 0 || reviewVersions < 2 {
		t.Fatalf("after the erasure %d link versions and %d of %d review versions still hold the reviewer's data",
			leftInRequests, leftInReviews, reviewVersions)
	}
}

// A LINK ISSUED BY HAND is written as the site's owner, who is not in the
// account. The operator who issues it is judged first, by the organization
// gate and their own read of the site: refused before acme places them, and
// served once it has (row 28: request.go through merchantContext).
//
// The operator is an ADMIN: a developer placed in acme would not read dev's
// rows through the account at all, because a developer's peers' rows stay
// their own (developerPeerOwners), which is not what this test is about.
func TestALinkIssuedByHandIsWrittenAsTheSitesOwnerWhoIsNotInTheAccount(t *testing.T) {
	c := newReviewsClientStore(t)
	op := "user-b9d-operator-" + c.n
	plantReviewsRow(t, c.eng, "v1:identity:user", op, map[string]any{"displayName": op,
		"primaryEmail": op + "@example.test", "role": string(auth.RoleAdmin), "active": true})
	grantReviewsPart(t, c.eng, op)
	issue := `builtin reviewsIssueRequest(storeId: ` + quote(c.store) + `, orderGid: ` + quote(c.orderGid) +
		`, productHandle: ` + quote(c.handle) + `, siteId: ` + quote(c.site) + `)`

	// THE MARK IS THE BORROW'S, NOT THE CALLER'S: before acme places the
	// operator, the operator is refused before anything is written in the
	// site owner's name, although that write would be marked. Today the
	// organization gate refuses first (capability_not_held), and the
	// handler's own read of the site as the operator would refuse next; a
	// placement refusal here would mean the borrowed write had been tried.
	if _, err := c.eng.Execute(asPerson(op, auth.RoleAdmin), issue); err == nil || errors.Is(err, memql.ErrClientAccountNotJoined) {
		t.Fatalf("an operator acme has not placed issued a link: %v, want the operator refused before the write", err)
	}
	if id := c.requestOfOrder(t); id != "" {
		t.Fatalf("a refused issue stored the link %s", id)
	}

	c.placeInAcme(t, op, "developer")
	issued := payloadOf(t, c.eng, asPerson(op, auth.RoleAdmin), issue)
	if asText(issued["url"]) == "" {
		t.Fatalf("the hand-issued link answered %+v, want its url", issued)
	}
	requestID := c.requestOfOrder(t)
	if requestID == "" {
		t.Fatal("no link was stored for the order")
	}
	stored := latestOf(t, "v1:reviews:reviewRequest", requestID)
	if stored["ownerUserId"] != c.owner || bareAccount(asText(stored["accountId"])) != c.acme || stored["sendNote"] != "issued by hand" {
		t.Fatalf("the hand-issued link is %+v, want the site owner's %s, under %s, issued by hand", stored, c.owner, c.acme)
	}
}

// A BLANK OWNER BORROWS NOBODY AND MARKS NOTHING: merchantContext hands the
// context back as it came, so the mark never lands on whoever it carried.
func TestMerchantContextMarksOnlyABorrow(t *testing.T) {
	person := asPerson("user-b9d-store-owner", auth.RoleReader)
	got := reviewspack.MerchantContextForTest(person, "", "acme-b9d")
	if account, marked := auth.UnattendedAccountFromContext(got); marked {
		t.Fatalf("a blank owner marked the person erasing for %q", account)
	}
	if ac, _ := auth.AccessFromContext(got); ac == nil || ac.UserId != "user-b9d-store-owner" {
		t.Fatalf("a blank owner changed the actor to %+v", ac)
	}
	borrowed := reviewspack.MerchantContextForTest(person, "v1:identity:user:user-b9d-merchant", "acme-b9d")
	if account, marked := auth.UnattendedAccountFromContext(borrowed); !marked || account != "acme-b9d" {
		t.Fatalf("the merchant's borrow is marked for %q (%v), want acme-b9d", account, marked)
	}
}
