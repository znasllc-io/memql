package wholesalepack_test

// client_boundary_db_test.go -- THE PACK'S OWN WORK FOR A CLIENT'S ROW, IN ITS
// MERCHANT'S NAME (client approval design, step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md, rows 27 and 29),
// against a real database and a real engine.
//
// Nothing changes a row's owner, so an application and everything the pack
// writes about it (its entitlement, its links, its acceptance) name the person
// who owned the store's site when it arrived. That person can be a primary
// developer the client account never admitted, or one it removed, and the
// client boundary judges such a person by their stored role. The pack still
// acts for the row in that person's name, so without a mark the boundary
// refuses the client's own row and the store's buyers and staff see a refusal
// that names somebody else. merchantContext marks the borrow as the server's
// own work for the row's account; that is what these tests pin.
//
// Each marked path is shown in two halves: the work is done, and the same
// write made under merchantContext with a blank account (the mark removed by
// hand) is refused.
//
// THE CAST (clientStore): dev, a person with the cluster role developer in no
// client account; clientOwner, the owner of acme, with the cluster role reader
// (the viewer rung); acme, a client account holding its owner's membership
// (dbtest.SeedClientAccount). Rows that name dev under acme are planted through
// the seeding identity, the way every database test of this pack plants rows.
//
// Postgres-gated like every *_db_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/memql"
	wholesalepack "github.com/znasllc-io/memql/packs/wholesalepack"
)

// boundaryAdapterName is the route the tests below grant through.
const boundaryAdapterName = "clientBoundaryTestFake"

// boundaryCall is one Provision as the route saw it: who it ran as, and the
// account its context was marked for ("" when it carried no mark).
type boundaryCall struct{ actor, marked string }

// boundaryAdapter reaches no store and records every Provision, by the
// canonical application id an adapter is handed (ruling 28).
type boundaryAdapter struct {
	mu    sync.Mutex
	calls map[string][]boundaryCall
}

func (a *boundaryAdapter) Name() string           { return boundaryAdapterName }
func (a *boundaryAdapter) Available(string) error { return nil }

func (a *boundaryAdapter) Provision(ctx context.Context, _ wholesalepack.Caller, g wholesalepack.Grant) (wholesalepack.Outcome, error) {
	call := boundaryCall{}
	if ac, ok := auth.AccessFromContext(ctx); ok {
		call.actor = ac.UserId
	}
	call.marked, _ = auth.UnattendedAccountFromContext(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls[g.ApplicationID] = append(a.calls[g.ApplicationID], call)
	return wholesalepack.Outcome{Reference: "boundary-" + g.ApplicationID, Detail: "granted by the boundary test route"}, nil
}

func (a *boundaryAdapter) Revoke(context.Context, wholesalepack.Caller, wholesalepack.Grant) (wholesalepack.Outcome, error) {
	return wholesalepack.Outcome{}, nil
}

func (a *boundaryAdapter) callsFor(applicationID string) []boundaryCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]boundaryCall(nil), a.calls["v1:wholesale:application:"+bareID(applicationID)]...)
}

var (
	boundaryAdapterOnce sync.Once
	theBoundaryAdapter  = &boundaryAdapter{calls: map[string][]boundaryCall{}}
)

// clientStore is one store of acme and the people the tests act as. Every id
// is unique per run, because the database tests do not clean up.
type clientStore struct {
	n                 string
	dev, clientOwner  string // bare user ids
	acme, store, site string // bare ids
	siteOwner         string // the bare id of the person the site names
	storedSiteOwner   string // the site's ownerUserId as stored, which the edge stamps
}

// newClientStore seeds the cast, acme, and a site of acme bound to a fresh
// store whose settings are tied to acme and route grants through the boundary
// test route. The site names dev, or clientOwner when siteOwnedByClient.
func newClientStore(t *testing.T, eng *memql.MemQLEngine, label string, siteOwnedByClient bool) clientStore {
	t.Helper()
	boundaryAdapterOnce.Do(func() { wholesalepack.RegisterAdapter(theBoundaryAdapter) })
	n := label + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	c := clientStore{n: n, dev: "user-b9d-dev-" + n, clientOwner: "user-b9d-acme-owner-" + n,
		acme: "acme-" + n, store: "store-b9d-" + n, site: "site-b9d-" + n}
	seedBoundaryPerson(t, eng, c.dev, auth.RoleDeveloper)
	// READER, the viewer rung's compiled name: this engine installs no role
	// catalog, so the catalog's slug for the rung would hold nothing here.
	seedBoundaryPerson(t, eng, c.clientOwner, auth.RoleReader)
	dbtest.SeedClientAccount(t, nil, c.acme, "Acme", c.clientOwner, "app:email", "app:pipelines", "app:deployables")
	// The rows above were inserted around the engine, so nothing it holds may
	// answer for them from before.
	for _, concept := range []string{"v1:accounts:account", "v1:identity:group", "v1:identity:groupMembership"} {
		eng.InvalidateCacheForConcept(concept)
	}
	c.siteOwner = c.dev
	if siteOwnedByClient {
		c.siteOwner = c.clientOwner
	}
	seedSiteIn(t, eng, c.site, userRef(c.siteOwner), c.store, c.acme)
	c.storedSiteOwner = asString(latestPayload(t, "v1:platform:site", c.site)["ownerUserId"])
	plantRow(t, eng, "v1:wholesale:wholesaleSettings", wholesalepack.SettingsRowID(c.store), map[string]any{
		"ownerUserId": userRef(c.siteOwner), "storeId": c.store, "accountId": c.acme, "siteId": c.site,
		"applicationsOpen": true, "entitlementAdapter": boundaryAdapterName, "termsRequired": true,
	})
	return c
}

// seedBoundaryPerson writes an active person's user row holding role.
func seedBoundaryPerson(t *testing.T, eng *memql.MemQLEngine, userID string, role auth.Role) {
	t.Helper()
	plantRow(t, eng, "v1:identity:user", userID, map[string]any{
		"displayName": userID, "primaryEmail": userID + "@example.test", "role": string(role), "active": true,
	})
}

// plantRow writes one row through the seeding identity, which no rule judges.
func plantRow(t *testing.T, eng *memql.MemQLEngine, concept, id string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	wsExec(t, eng, seedCtx(), `insert(`+quote(concept)+`, id=`+quote(id)+`, payload=`+string(raw)+`)`)
}

// plantApplication writes a submitted application of the store that names
// owner, recorded under account ("" records none), and answers its bare id.
func (c clientStore) plantApplication(t *testing.T, eng *memql.MemQLEngine, label, owner, account string) string {
	t.Helper()
	id := "b9d-app-" + label + "-" + c.n
	app := map[string]any{
		"ownerUserId": userRef(owner), "storeId": c.store, "siteId": c.site, "companyName": "Kestrel Cycles " + label,
		"applicantName": "Ada Example", "applicantEmail": "ada@" + label + ".example.com", "source": "storefront",
		"submittedAt": wholesalepack.HappenedStamp(time.Now()),
	}
	if account != "" {
		app["accountId"] = account
	}
	plantRow(t, eng, applicationConcept, id, app)
	return id
}

// plantApproval writes the approve decision the store's person recorded.
func (c clientStore) plantApproval(t *testing.T, eng *memql.MemQLEngine, app, owner, account string) {
	t.Helper()
	decision := map[string]any{
		"applicationId": applicationConcept + ":" + app, "storeId": c.store, "transition": wholesalepack.TransitionApprove,
		"decidedBy": userRef(c.clientOwner), "ownerUserId": userRef(owner), "principalKind": "client",
		"note": "known to us", "decidedAt": wholesalepack.HappenedStamp(time.Now()),
	}
	if account != "" {
		decision["accountId"] = account
	}
	plantRow(t, eng, "v1:wholesale:applicationDecision", "b9d-decision-"+app, decision)
}

// applicationRow is an application as the pack reads it: its stored payload
// and its id.
func applicationRow(t *testing.T, app string) map[string]any {
	t.Helper()
	row := latestPayload(t, applicationConcept, app)
	row["id"] = applicationConcept + ":" + app
	return row
}

// automationContext is the store's own automation calling the pack: the
// scheduler's system actor, at internal origin.
func automationContext() context.Context {
	return auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "client-boundary-automation"))
}

// shopperBorrow is the context component/server builds for a shopper's form on
// a site of account (shopperContext): the site owner's borrowed authority, the
// site's account, a visitor's borrow, and the mark of unattended work for that
// account, which belongs to the site owner's borrow alone.
func shopperBorrow(owner, account string) context.Context {
	return auth.ContextWithUnattendedAccount(auth.ContextWithVisitorBorrow(
		auth.ContextWithCallAccount(auth.ContextWithUserActor(context.Background(), owner), account)), account)
}

// unmarkedMerchant is the mark removed by hand: merchantContext with a blank
// account, at internal origin as every write of the pack is.
func unmarkedMerchant(ctx context.Context, owner string) context.Context {
	return auth.ContextWithInternalOrigin(wholesalepack.MerchantContextForTest(ctx, userRef(owner), ""))
}

// refusedOutsideTheAccount fails unless err is the boundary's placement refusal
// of a new row under a client account its writer is not in.
func refusedOutsideTheAccount(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, memql.ErrClientAccountNotJoined) {
		t.Fatalf("%s under the unmarked borrow: %v, want %v", what, err, memql.ErrClientAccountNotJoined)
	}
}

// AN APPROVAL GRANTS AND MINTS AS THE APPLICATION'S MERCHANT, who is not in
// the account (row 27: applyEntitlement and mintLink through asMerchant).
func TestAnApplicationIsApprovedWhenItsMerchantIsNotInTheAccount(t *testing.T) {
	eng := liveWholesaleEngine(t)
	c := newClientStore(t, eng, "approve", false)
	app := c.plantApplication(t, eng, "tied", c.dev, c.acme)
	c.plantApproval(t, eng, app, c.dev, c.acme)
	untied := c.plantApplication(t, eng, "untied", c.dev, "")
	c.plantApproval(t, eng, untied, c.dev, "")
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// THE MARK REMOVED BY HAND: the entitlement and the link the pack writes
	// for acme's application, under merchantContext with a blank account.
	// dev is judged and not in acme, so each new row is refused by placement.
	unmarked := unmarkedMerchant(context.Background(), c.dev)
	_, err := eng.Execute(unmarked, `writeEntitlementRow(entitlementId: `+quote(wholesalepack.EntitlementRowID(app))+
		`, ownerUserId: `+quote(userRef(c.dev))+`, applicationId: `+quote(applicationConcept+":"+app)+
		`, storeId: `+quote(c.store)+`, buyerEmail: "ada@tied.example.com", adapter: `+quote(boundaryAdapterName)+
		`, state: "granted", accountId: `+quote(c.acme)+`, attemptedAt: `+quote(now)+`)`)
	refusedOutsideTheAccount(t, "the entitlement", err)
	_, err = eng.Execute(unmarked, `putPrivateLinkRow(linkId: `+quote(wholesalepack.PrivateLinkRowID(wholesalepack.LinkPurposeTerms, app))+
		`, ownerUserId: `+quote(userRef(c.dev))+`, storeId: `+quote(c.store)+`, accountId: `+quote(c.acme)+
		`, siteId: `+quote(c.site)+`, applicationId: `+quote(applicationConcept+":"+app)+`, purpose: "terms", tokenHash: `+
		quote(sha256Text("unmarked-"+c.n))+`, issuedAt: `+quote(now)+`)`)
	refusedOutsideTheAccount(t, "the terms link", err)
	if n := versionCount(t, "v1:wholesale:entitlement", wholesalepack.EntitlementRowID(app)); n != 0 {
		t.Fatalf("a refused entitlement wrote %d versions", n)
	}

	// THE PACK'S OWN WORK: the client's automation provisions the approval.
	wsExec(t, eng, automationContext(), `builtin wholesaleProvisionEntitlement(applicationId: `+quote(app)+`)`)
	calls := theBoundaryAdapter.callsFor(app)
	if len(calls) != 1 || calls[0].actor != userRef(c.dev) || calls[0].marked != c.acme {
		t.Fatalf("the route was called %+v, want once, as %s, marked for %s", calls, userRef(c.dev), c.acme)
	}
	ent := latestPayload(t, "v1:wholesale:entitlement", wholesalepack.EntitlementRowID(app))
	if ent["state"] != wholesalepack.EntitlementGranted || ent["ownerUserId"] != userRef(c.dev) || bareID(asString(ent["accountId"])) != c.acme {
		t.Fatalf("the entitlement is %+v, want granted, naming %s, under %s", ent, userRef(c.dev), c.acme)
	}
	if n := versionCount(t, "v1:wholesale:entitlement", wholesalepack.EntitlementRowID(app)); n != 1 {
		t.Fatalf("one approval wrote %d entitlement versions", n)
	}

	// The resolver that mails the terms link mints it as the same merchant.
	token, err := wholesalepack.MintLinkForTest(context.Background(), eng, app, wholesalepack.LinkPurposeTerms)
	if err != nil || token == "" {
		t.Fatalf("minting acme's terms link: %q, %v", token, err)
	}
	link := latestPayload(t, "v1:wholesale:privateLink", wholesalepack.PrivateLinkRowID(wholesalepack.LinkPurposeTerms, app))
	if link["ownerUserId"] != userRef(c.dev) || bareID(asString(link["accountId"])) != c.acme || link["tokenHash"] != sha256Text(token) {
		t.Fatalf("the minted link is %+v, want dev's, under %s, holding the token's hash", link, c.acme)
	}

	// AN APPLICATION THAT RECORDS NO ACCOUNT is written as on main: nothing is
	// marked, and nothing is refused.
	wsExec(t, eng, automationContext(), `builtin wholesaleProvisionEntitlement(applicationId: `+quote(untied)+`)`)
	if calls := theBoundaryAdapter.callsFor(untied); len(calls) != 1 || calls[0].actor != userRef(c.dev) || calls[0].marked != "" {
		t.Fatalf("the untied application's route was called %+v, want once, as %s, unmarked", calls, userRef(c.dev))
	}
	if ent := latestPayload(t, "v1:wholesale:entitlement", wholesalepack.EntitlementRowID(untied)); ent["state"] != wholesalepack.EntitlementGranted ||
		ent["ownerUserId"] != userRef(c.dev) || asString(ent["accountId"]) != "" {
		t.Fatalf("the untied entitlement is %+v, want granted, naming %s, under no account", ent, userRef(c.dev))
	}
	if token, err := wholesalepack.MintLinkForTest(context.Background(), eng, untied, wholesalepack.LinkPurposeTerms); err != nil || token == "" {
		t.Fatalf("minting the untied terms link: %q, %v", token, err)
	}
	untiedMerchant, err := wholesalepack.AsMerchantForTest(context.Background(), applicationRow(t, untied))
	if err != nil {
		t.Fatal(err)
	}
	if account, marked := auth.UnattendedAccountFromContext(untiedMerchant); marked {
		t.Fatalf("an application with no account marked its merchant's borrow for %q", account)
	}

	// WHAT A MARK DOES NOT DO: it makes nobody a reader. dev, signed in as
	// themselves, reads their untied entitlement and none of acme's.
	if rows := wsRows(t, eng, signedIn(c.dev), `query entitlementForApplication(applicationId: `+quote(applicationConcept+":"+app)+`)`); len(rows) != 0 {
		t.Fatalf("dev, signed in, reads acme's entitlement: %+v", rows)
	}
	if rows := wsRows(t, eng, signedIn(c.dev), `query entitlementForApplication(applicationId: `+quote(applicationConcept+":"+untied)+`)`); len(rows) != 1 {
		t.Fatalf("dev, signed in, reads %d of their untied entitlements, want 1", len(rows))
	}
}

// AN ACCEPTANCE POSTED THROUGH A SHOPPER'S FORM is written as the
// application's merchant, and the form's own mark does not cover them: it
// belongs to the borrow of the site's owner (row 27: acceptTerms through
// asMerchant).
func TestAnAcceptanceThroughAShopperFormRestsOnThePacksOwnMark(t *testing.T) {
	eng := liveWholesaleEngine(t)
	c := newClientStore(t, eng, "accept", true)
	app := c.plantApplication(t, eng, "accept", c.dev, c.acme)
	docs := map[string]string{}
	for kind, body := range map[string]string{"terms": "Net 30 for Kestrel Cycles.", "map": "Advertise at list.", "priceSheet": "Frame 410.00"} {
		plantRow(t, eng, "v1:wholesale:documentVersion", "b9d-doc-"+kind+"-"+c.n, map[string]any{
			"ownerUserId": userRef(c.siteOwner), "storeId": c.store, "accountId": c.acme, "kind": kind, "label": kind + " 2026",
			"body": body, "sha256": sha256Text(body), "publishedBy": userRef(c.clientOwner),
			"publishedAt": time.Now().UTC().Format(time.RFC3339Nano),
		})
		docs[kind] = sha256Text(body)
	}
	token := "b9d-terms-token-" + c.n + "-0123456789abcdefghijklmnop"
	issued := time.Now().UTC()
	plantRow(t, eng, "v1:wholesale:privateLink", wholesalepack.PrivateLinkRowID(wholesalepack.LinkPurposeTerms, app), map[string]any{
		"ownerUserId": userRef(c.dev), "storeId": c.store, "accountId": c.acme, "siteId": c.site,
		"applicationId": applicationConcept + ":" + app, "purpose": wholesalepack.LinkPurposeTerms, "tokenHash": sha256Text(token),
		"issuedAt": issued.Format(time.RFC3339Nano), "expiresAt": issued.Add(14 * 24 * time.Hour).Format(time.RFC3339Nano),
	})

	// The form borrows clientOwner, the site's owner, marked for acme. The mark
	// holds for that borrow only. asMerchant's borrow of dev holds a mark of its
	// own, and the same borrow with a blank account holds none, although the
	// outer context is marked.
	// These are Errorf, not Fatalf, so that the acceptance below still says
	// whether the real path stands without the mark.
	outer := shopperBorrow(c.storedSiteOwner, c.acme)
	if account, marked := auth.UnattendedAccountFromContext(outer); !marked || account != c.acme {
		t.Fatalf("the shopper's form is marked for %q (%v), want %s", account, marked, c.acme)
	}
	merchant, err := wholesalepack.AsMerchantForTest(outer, applicationRow(t, app))
	if err != nil {
		t.Fatal(err)
	}
	if account, marked := auth.UnattendedAccountFromContext(merchant); !marked || account != c.acme {
		t.Errorf("the application's merchant is marked for %q (%v), want %s", account, marked, c.acme)
	}
	if account, marked := auth.UnattendedAccountFromContext(wholesalepack.MerchantContextForTest(outer, userRef(c.dev), "")); marked {
		t.Errorf("the merchant borrowed with a blank account inside the form is marked for %q", account)
	}

	// THE MARK REMOVED BY HAND: the acceptance the pack writes, borrowed inside
	// the form with a blank account, is refused, and nothing is stored.
	_, err = eng.Execute(unmarkedMerchant(outer, c.dev), `putAcceptanceRow(acceptanceId: `+quote(wholesalepack.AcceptanceRowID(app))+
		`, ownerUserId: `+quote(userRef(c.dev))+`, storeId: `+quote(c.store)+`, accountId: `+quote(c.acme)+
		`, applicationId: `+quote(applicationConcept+":"+app)+`, applicantEmail: "ada@accept.example.com", signedName: "Ada Example"`+
		`, acceptedAt: `+quote(time.Now().UTC().Format(time.RFC3339Nano))+`, termsVersionId: "terms", termsSha256: `+quote(docs["terms"])+
		`, mapVersionId: "map", mapSha256: `+quote(docs["map"])+`, statement: `+quote(wholesalepack.DefaultAcceptanceText)+`)`)
	refusedOutsideTheAccount(t, "the acceptance", err)
	if n := versionCount(t, "v1:wholesale:acceptance", wholesalepack.AcceptanceRowID(app)); n != 0 {
		t.Fatalf("a refused acceptance wrote %d versions", n)
	}

	// THE BUYER ACCEPTS through the real shopper handler, on the site the edge
	// stamped with its stored owner.
	form := url.Values{"requestToken": {token}, "acceptTerms": {"on"}, "acceptMap": {"on"}, "signedName": {"Ada Example"},
		"termsSha256": {docs["terms"]}, "mapSha256": {docs["map"]}, "statementSha256": {sha256Text(wholesalepack.DefaultAcceptanceText)}}
	rec := postAcceptance(t, eng, accessStore{store: c.store, site: c.site, owner: c.storedSiteOwner}, form)
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != "/wholesale/accepted" {
		t.Fatalf("the acceptance answered %d %q, want 303 to the accepted page", rec.Code, loc)
	}
	accepted := latestPayload(t, "v1:wholesale:acceptance", wholesalepack.AcceptanceRowID(app))
	if accepted["ownerUserId"] != userRef(c.dev) || bareID(asString(accepted["accountId"])) != c.acme || accepted["signedName"] != "Ada Example" {
		t.Fatalf("the acceptance is %+v, want Ada's, naming %s, under %s", accepted, userRef(c.dev), c.acme)
	}
	used := latestPayload(t, "v1:wholesale:privateLink", wholesalepack.PrivateLinkRowID(wholesalepack.LinkPurposeTerms, app))
	if strings.TrimSpace(asString(used["usedAt"])) == "" || used["ownerUserId"] != userRef(c.dev) {
		t.Fatalf("the link was not marked used as dev's: %+v", used)
	}
}

// THE STORE'S PEOPLE ACT ON A SITE WHOSE OWNER IS NOT IN THE ACCOUNT. A person
// of acme publishes the store's documents and adds a buyer, each written as the
// site's owner, and the store's sends run as that owner (row 27:
// publishDocument, addBuyer and asStoreMerchant through merchantContext).
func TestTheStoresPeopleActOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T) {
	eng := liveWholesaleEngine(t)
	c := newClientStore(t, eng, "staff", false)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// THE MARK REMOVED BY HAND: a document version and an added buyer's
	// application, written as the site's owner under merchantContext with a
	// blank account, are refused, and nothing is stored.
	unmarked := unmarkedMerchant(context.Background(), c.dev)
	_, err := eng.Execute(unmarked, `appendWholesaleDocumentVersion(ownerUserId: `+quote(userRef(c.dev))+`, storeId: `+quote(c.store)+
		`, accountId: `+quote(c.acme)+`, kind: "terms", label: "terms unmarked", body: "Unmarked.", sha256: `+quote(sha256Text("Unmarked."))+
		`, publishedBy: `+quote(userRef(c.clientOwner))+`, publishedAt: `+quote(now)+`)`)
	refusedOutsideTheAccount(t, "a document version", err)
	_, err = eng.Execute(unmarked, `createApplicationRow(applicationId: `+quote("wholesale-staff-unmarked-"+c.n)+
		`, ownerUserId: `+quote(userRef(c.dev))+`, storeId: `+quote(c.store)+`, siteId: `+quote(c.site)+
		`, companyName: "Unmarked Trading", applicantName: "Ada Example", applicantEmail: "ada@unmarked.example.com", accountId: `+quote(c.acme)+
		`, source: "staff", addedBy: `+quote(userRef(c.clientOwner))+`, submittedAt: `+quote(now)+`)`)
	refusedOutsideTheAccount(t, "an added buyer's application", err)
	if n := versionCount(t, applicationConcept, "wholesale-staff-unmarked-"+c.n); n != 0 {
		t.Fatalf("a refused application wrote %d versions", n)
	}

	// THE MARK IS THE BORROW'S, NOT THE CALLER'S: dev, the site's owner,
	// signed in as themselves and holding the part, is refused before
	// anything is written in the site owner's name, although that write
	// would be marked. Today the organization gate refuses first
	// (capability_not_held), and publishAdmission's read of the site as dev
	// would refuse next; a placement refusal here would mean the borrowed
	// write had been tried. The count of versions below holds the three the
	// store's person publishes, and no fourth.
	if _, err := eng.Execute(asDecider(t, eng, c.dev), `builtin wholesalePublishDocument(siteId: `+quote(c.site)+`, storeId: `+quote(c.store)+
		`, kind: "terms", label: "terms by dev", body: "Mine.")`); err == nil || errors.Is(err, memql.ErrClientAccountNotJoined) {
		t.Fatalf("dev, signed in, published acme's document: %v, want dev refused before the write", err)
	}

	// THE STORE'S PERSON PUBLISHES the three documents the store's terms rule
	// needs, then adds a buyer by hand.
	staff := asDecider(t, eng, c.clientOwner)
	for kind, body := range map[string]string{"terms": "Net 30 for Kestrel Cycles.", "map": "Advertise at list.", "priceSheet": "Frame 410.00"} {
		answerOf(t, eng, staff, `builtin wholesalePublishDocument(siteId: `+quote(c.site)+`, storeId: `+quote(c.store)+
			`, kind: `+quote(kind)+`, label: `+quote(kind+" 2026")+`, body: `+quote(body)+`)`)
	}
	var owners, accounts []string
	rows, err := wholesaleTableRows(t, `SELECT coalesce(payload->>'ownerUserId',''), coalesce(payload->>'accountId','') FROM "MemoryNodes" WHERE concept = 'v1:wholesale:documentVersion' AND payload->>'storeId' = $1`, c.store)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		owners, accounts = append(owners, row[0]), append(accounts, bareID(row[1]))
	}
	if len(owners) != 3 {
		t.Fatalf("the store holds %d document versions, want the three published", len(owners))
	}
	for i := range owners {
		if owners[i] != userRef(c.dev) || accounts[i] != c.acme {
			t.Fatalf("document version %d names %s under %s, want %s under %s", i, owners[i], accounts[i], userRef(c.dev), c.acme)
		}
	}
	added := answerOf(t, eng, staff, addBuyerCall(c.site, c.store, "Kestrel Cycles", "Ada Example", "ada@staff.example.com"))
	app := latestPayload(t, applicationConcept, bareID(asString(added["applicationId"])))
	if app["ownerUserId"] != userRef(c.dev) || bareID(asString(app["accountId"])) != c.acme || app["addedBy"] != userRef(c.clientOwner) {
		t.Fatalf("the added buyer's application is %+v, want dev's, under %s, added by %s", app, c.acme, userRef(c.clientOwner))
	}

	// THE STORE'S SENDS run as the owner of the site that serves it, marked
	// for that site's account.
	merchant, nobody, err := wholesalepack.AsStoreMerchantForTest(context.Background(), eng, c.store)
	if err != nil || nobody != "" {
		t.Fatalf("the store's merchant: %q, %v", nobody, err)
	}
	ac, _ := auth.AccessFromContext(merchant)
	account, marked := auth.UnattendedAccountFromContext(merchant)
	if ac == nil || ac.UserId != c.storedSiteOwner || !marked || account != c.acme {
		t.Fatalf("the store's sends run as %+v, marked for %q (%v), want %s marked for %s", ac, account, marked, c.storedSiteOwner, c.acme)
	}
}

// AN APPLICATION'S EMAIL IS RECORDED AS ITS MERCHANT, who is not in the
// account (row 27: sendEmail through asMerchant). The store's automation sends
// the terms email of acme's application; the store chose no terms template, so
// the store's own check declines it, and the attempt is still recorded through
// the same fenced write every attempt takes, as the application's merchant.
// The record is the one write of sendEmail that asMerchant guards, and the
// lane's own tests do not reach it with a merchant outside the account.
func TestAnApplicationsEmailIsRecordedWhenItsMerchantIsNotInTheAccount(t *testing.T) {
	eng := liveWholesaleEngine(t)
	c := newClientStore(t, eng, "email", false)
	app := c.plantApplication(t, eng, "email", c.dev, c.acme)

	// THE MARK REMOVED BY HAND: the record written under merchantContext with
	// a blank account is refused by placement, and nothing is stored.
	unmarkedRow := wholesalepack.EmailSendRowID(wholesalepack.EmailTerms, app, 9)
	_, err := eng.Execute(unmarkedMerchant(context.Background(), c.dev), `putEmailSendRow(emailSendId: `+quote(unmarkedRow)+
		`, ownerUserId: `+quote(userRef(c.dev))+`, storeId: `+quote(c.store)+`, accountId: `+quote(c.acme)+
		`, applicationId: `+quote(applicationConcept+":"+app)+`, kind: "terms", attempt: 9, requestId: `+
		quote(wholesalepack.LaneRequestID(wholesalepack.EmailTerms, app, 9))+`, state: "skipped", reason: "Unmarked.")`)
	refusedOutsideTheAccount(t, "the email's record", err)
	if n := versionCount(t, "v1:wholesale:emailSend", unmarkedRow); n != 0 {
		t.Fatalf("a refused record wrote %d versions", n)
	}

	// THE PACK'S OWN WORK: the client's automation sends the terms email.
	wsExec(t, eng, automationContext(), `builtin wholesaleSendTermsEmail(applicationId: `+quote(app)+`)`)
	row := latestPayload(t, "v1:wholesale:emailSend", wholesalepack.EmailSendRowID(wholesalepack.EmailTerms, app, 1))
	if row["ownerUserId"] != userRef(c.dev) || bareID(asString(row["accountId"])) != c.acme ||
		row["state"] != wholesalepack.SendSkipped || row["reason"] != "No terms email template is chosen." {
		t.Fatalf("the terms email's record is %+v, want dev's, under %s, skipped for the missing template", row, c.acme)
	}
}

// A BLANK OWNER BORROWS NOBODY AND MARKS NOTHING: merchantContext hands the
// context back as it came, so the mark never lands on whoever it carried.
func TestMerchantContextMarksOnlyABorrow(t *testing.T) {
	person := signedIn("user-b9d-store-person")
	got := wholesalepack.MerchantContextForTest(person, "", "acme-b9d")
	if account, marked := auth.UnattendedAccountFromContext(got); marked {
		t.Fatalf("a blank owner marked the store's person for %q", account)
	}
	if ac, _ := auth.AccessFromContext(got); ac == nil || ac.UserId != userRef("user-b9d-store-person") {
		t.Fatalf("a blank owner changed the actor to %+v", ac)
	}
	borrowed := wholesalepack.MerchantContextForTest(person, userRef("user-b9d-merchant"), "acme-b9d")
	if account, marked := auth.UnattendedAccountFromContext(borrowed); !marked || account != "acme-b9d" {
		t.Fatalf("the merchant's borrow is marked for %q (%v), want acme-b9d", account, marked)
	}
}

// wholesaleTableRows reads text columns straight from the table, with the
// driver's own $n placeholders.
func wholesaleTableRows(t *testing.T, query string, args ...any) ([][]string, error) {
	t.Helper()
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer db.Close()
	rows, err := db.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]string
	for rows.Next() {
		row := make([]string, len(cols))
		dest := make([]any, len(cols))
		for i := range row {
			dest[i] = &row[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
