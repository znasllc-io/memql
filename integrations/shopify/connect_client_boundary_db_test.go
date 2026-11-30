package shopify

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	componentIdentity "github.com/znasllc-io/memql/component/identity"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// connect_client_boundary_db_test.go -- a first Connect of a storefront recorded
// under a client account asks the client boundary at step 8, before anything is
// sealed (client approval design, step 1; Task B3, the B2 review's item M8).
//
// The cast, built here because this package has none of component/memql's
// fixtures: a cluster owner who is primary staff, and a client account made with
// dbtest.SeedClientAccount whose owner is a client's own person (a viewer row).
// The storefront, its package and its publishing run are recorded under the
// client account, seeded as the cluster acting for itself. The owner is placed in
// the account to save the app and begin, the way he would have been, and then
// removed, demoted to Viewer and placed again before each callback.
//
// Postgres-gated; MEMQL_REQUIRE_DB=1 turns the skip into a failure.

func TestAFirstConnectAsksTheClientBoundaryBeforeAnyWrite(t *testing.T) {
	eng, raw := authorityEngine(t)
	if eng == nil {
		return
	}
	t.Setenv("MEMQL_MASTER_KEY", strings.Repeat("cd", 32))
	t.Setenv("MEMQL_IDENTITY_BASE_URL", "https://identity.connect.example.test")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)

	conn := NewConnector(eng, slog.New(slog.DiscardHandler), NewStoreRegistry(eng, eng.ResolveSystemSecret), NewAdminClient())
	conn.WithDatabase(func() *sql.DB { return raw })
	if err := eng.RegisterIntegration(NewIntegration(conn)); err != nil {
		t.Fatalf("register the shopify integration: %v", err)
	}
	token := newFakeTokenEndpoint(t)
	conn.connectTokenURL = func(string) string { return token.server.URL + "/admin/oauth/access_token" }

	owner := "cbb-owner-" + suffix
	clientOwner := "cbb-client-owner-" + suffix
	account := "cbb-client-" + suffix
	shop := "cbb-" + suffix + ".myshopify.com"
	storeID := "cbb-" + suffix
	pkg := "cbb-pkg-" + suffix
	site := "cbb-sf-" + suffix
	member := "v1:identity:groupMembership:acct-" + account + "-" + owner

	var cleanup []string
	t.Cleanup(func() {
		ctx := context.Background()
		for _, id := range append(cleanup, member) {
			_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = $1`, id)
		}
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept IN ('v1:platform:globalSecret','v1:platform:globalVariable') AND payload->>'name' LIKE $1`,
			"SHOPIFY_CBB-"+suffix+"%")
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:auditEvent' AND payload->>'targetId' = $1`, storeID)
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:githubConnectState' AND payload->>'userId' LIKE $1`, "%"+owner)
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:shopify:store' AND payload->>'domain' = $1`, shop)
	})
	// The cluster acting for itself, which the organization rules let file a
	// row in any account as given: the fixture's rows are the client's.
	cluster := auth.ContextWithToken(auth.ContextWithInternalOrigin(auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "cbb-seeder", Role: auth.RoleOwner, Unranked: true, Synthetic: true,
	})), &auth.TokenInfo{Subject: "cbb-seeder"})
	seed := func(ctx context.Context, concept, id string, payload map[string]any) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		q := fmt.Sprintf(`insert(%s, id=%s, payload=%s)`, langparser.QuoteString(concept), langparser.QuoteString(id), string(body))
		if _, err := eng.Execute(ctx, q); err != nil {
			t.Fatalf("seed %s %s: %v", concept, id, err)
		}
		cleanup = append(cleanup, concept+":"+id)
	}
	seed(seedCtx(), "v1:identity:user", owner, map[string]any{
		"displayName": "Boundary Owner", "primaryEmail": owner + "@connect.example.test", "role": string(auth.RoleOwner), "active": true,
	})
	seed(seedCtx(), "v1:identity:user", clientOwner, map[string]any{
		"displayName": "Client Owner", "primaryEmail": clientOwner + "@connect.example.test", "role": "viewer", "active": true,
	})
	dbtest.SeedClientAccount(t, raw, account, "Boundary client", clientOwner, "app:deployables")
	seed(cluster, "v1:platform:site", site, map[string]any{
		"ownerUserId": owner, "title": site, "hostname": site + ".connect.example.test", "status": "draft",
		"kind": "shopify_storefront", "bundleRef": "blob://sites/" + site + "/v1/",
		"packageId": "v1:platform:package:" + pkg, "packageDeployableName": "storefront", "accountId": account,
	})
	seed(cluster, "v1:platform:package", pkg, map[string]any{
		"ownerUserId": owner, "name": "storefront", "sourceKind": "artifact", "status": "active", "accountId": account,
	})
	seed(cluster, "v1:platform:packageDeployment", "cbb-run-"+suffix, map[string]any{
		"ownerUserId": owner, "packageId": "v1:platform:package:" + pkg, "status": "succeeded", "accountId": account,
		"report": map[string]any{"deployables": []any{map[string]any{
			"name": "storefront", "kind": "shopify_storefront", "binding": map[string]any{"store": shop},
		}}},
		"deployables": []any{map[string]any{"name": "storefront", "siteId": "v1:platform:site:" + site}},
	})

	// place writes a new version of the owner's membership of the account's
	// own group, approved by the account's owner: a role, or "" for removed.
	// Directly, as dbtest.SeedClientAccount writes its rows, because this
	// package has no account access management to call and the rule that
	// decides who is in an account reads exactly this row.
	place := func(role string) {
		t.Helper()
		payload := map[string]any{
			"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + owner,
			"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": "active",
			"organizationRole": role, "addedBy": clientOwner, "clientApprovedBy": clientOwner,
		}
		if role == "" {
			payload["status"], payload["organizationRole"] = "removed", "developer"
			delete(payload, "clientApprovedBy")
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(context.Background(),
			`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture','v1:identity:groupMembership','object','{}',$3,'{"kind":"system","name":"test-fixture"}')`,
			member, time.Now().UTC().Truncate(time.Microsecond), string(body)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// The save and the begin, as the owner placed in the account as its
	// Developer: both read and write the storefront as him.
	place("developer")
	ownerCtx := actorCtx(owner, auth.RoleOwner)
	if out := builtinReply(t, eng, ownerCtx, fmt.Sprintf(`builtin shopifyStoreAppSave(siteId: %s, clientId: "cbb-client", clientSecret: "cbb-app-secret")`,
		langparser.QuoteString(site))); out["reason"] != connectReasonOK {
		t.Fatalf("save: %v", out)
	}
	out := builtinReply(t, eng, ownerCtx, fmt.Sprintf(`builtin shopifyConnectBegin(siteId: %s, returnPath: "/")`, langparser.QuoteString(site)))
	if out["reason"] != connectReasonOK {
		t.Fatalf("begin: %v", out)
	}
	authorize, err := url.Parse(out["authorizeUrl"].(string))
	if err != nil {
		t.Fatal(err)
	}
	row, err := (&componentIdentity.Store{Engine: eng}).LookupGithubConnectState(context.Background(), componentIdentity.HashConnectState(authorize.Query().Get("state")))
	if err != nil || row == nil {
		t.Fatalf("lookup: row=%v err=%v", row, err)
	}
	authorizeAs := func() string {
		var result string
		_ = asIdentityCallback(func(ctx context.Context) error {
			_, result = conn.AuthorizeShopifyConnect(ctx, row, "cbb-code")
			return nil
		})
		return result
	}
	nothingWritten := func(when string) {
		t.Helper()
		if token.count() != 0 {
			t.Fatalf("%s: the code reached Shopify", when)
		}
		var stores, sealed int
		if err := raw.QueryRowContext(context.Background(),
			`SELECT count(*) FROM "MemoryNodes" WHERE concept = 'v1:shopify:store' AND payload->>'domain' = $1`, shop).Scan(&stores); err != nil {
			t.Fatal(err)
		}
		if err := raw.QueryRowContext(context.Background(),
			`SELECT count(*) FROM "MemoryNodes" WHERE concept = 'v1:platform:globalSecret' AND payload->>'name' IN ($1, $2)`,
			storeSecretName(storeID, suffixAdminToken), storeSecretName(storeID, suffixWebhookSecret)).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		if stores != 0 || sealed != 0 {
			t.Fatalf("%s: a refused first Connect wrote %d store rows and %d live credential rows", when, stores, sealed)
		}
		if pending, err := conn.pendingClientID(context.Background(), storeID); err != nil || pending != "cbb-client" {
			t.Fatalf("%s: the pending app did not stay pending: %q %v", when, pending, err)
		}
	}

	// Removed from the account before the callback: he is primary staff in no
	// client account, and the storefront is the client's.
	place("")
	if got := authorizeAs(); got != connectReasonPermissionLost {
		t.Fatalf("a primary person outside the storefront's client account finished a first Connect's checks: %q", got)
	}
	nothingWritten("outside the account")

	// Added back as a Viewer: he reads the storefront, and a Viewer does not
	// change a client's data, so the attach would refuse him after the seal.
	place("viewer")
	if got := authorizeAs(); got != connectReasonPermissionLost {
		t.Fatalf("a Viewer of the storefront's client account finished a first Connect's checks: %q", got)
	}
	nothingWritten("a Viewer")

	// The reachable positive over the same rows: placed as the account's
	// Developer, the same person passes step 8 and the code is exchanged.
	place("developer")
	if got := authorizeAs(); got != "" {
		t.Fatalf("a Developer of the storefront's client account: %q", got)
	}
	if token.count() != 1 {
		t.Fatalf("the exchange: %d requests", token.count())
	}
}
