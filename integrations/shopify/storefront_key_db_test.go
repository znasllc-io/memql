package shopify

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	identity "github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/memql"
)

// storefront_key_db_test.go -- the Storefront key across Connects through the
// shared app, over a real Postgres: each Connect reads the store row the one
// before it wrote.
//
// A store connected before the selling plans were asked for, whose staff then
// approve them in a Connect that ends before its key is minted. That Connect
// recorded the wider grant (step 12) and minted nothing (step 13), so nothing
// about the grant differs next time. The next Connect must still mint the key
// that carries the plans, because the store's record of its key says the key
// was minted without them; and the one after must keep it.
//
// Postgres-gated; MEMQL_REQUIRE_DB=1 turns the skip into a failure.
func TestAKeyMintedWithoutAGrantedScopeIsMintedAgainUntilOneCarriesIt(t *testing.T) {
	eng, db := authorityEngine(t)
	if eng == nil {
		return
	}
	t.Setenv("MEMQL_MASTER_KEY", strings.Repeat("cd", 32))
	t.Setenv("MEMQL_IDENTITY_BASE_URL", "https://identity.example.test")
	suffix := fmt.Sprint(time.Now().UnixNano())
	user := "storefront-key-" + suffix
	shop := "storefront-key-" + suffix + ".myshopify.com"
	must := func(ctx context.Context, q string) *memql.ExecuteResult {
		t.Helper()
		r, err := eng.Execute(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	data, _ := json.Marshal(map[string]any{"displayName": "Storefront key", "primaryEmail": user + "@example.test", "role": "developer", "active": true})
	must(seedCtx(), fmt.Sprintf("insert(%q,id=%q,payload=%s)", "v1:identity:user", user, data))
	must(seedCtx(), renderCall("setGlobalVariable", map[string]any{"id": variableRowID(managedClientID), "name": managedClientID, "value": "managed-client"}))
	must(seedCtx(), renderCall("setGlobalVariable", map[string]any{"id": variableRowID(managedInstallURL), "name": managedInstallURL, "value": "https://apps.shopify.com/memql-test"}))
	if _, err := seedSecret(seedCtx(), eng, managedClientSecret, "managed-secret", "test", user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, concept := range []string{"v1:identity:user", "v1:identity:githubConnectState", "v1:platform:externalConnection", "v1:shopify:store", "v1:platform:globalSecret", "v1:identity:auditEvent"} {
			_, _ = db.Exec(`DELETE FROM "MemoryNodes" WHERE concept=$1 AND (id LIKE $2 OR payload::text LIKE $2)`, concept, "%"+suffix+"%")
		}
		_, _ = db.Exec(`DELETE FROM "MemoryNodes" WHERE concept IN ('v1:platform:globalSecret','v1:platform:globalVariable') AND payload->>'name' IN ($1,$2,$3)`, managedClientID, managedClientSecret, managedInstallURL)
	})

	// What the shop's staff have approved, as Shopify's token answer says.
	granted := without(managedConnectScopes(), sellingPlansScope)
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-" + suffix, "refresh_token": "refresh-" + suffix,
			"expires_in": 3600, "refresh_token_expires_in": 86400, "scope": strings.Join(granted, ",")})
	}))
	defer token.Close()
	admin := newFakeAdmin(t)
	admin.reply("ShopifyConnectPlan", map[string]any{"shop": map[string]any{"plan": map[string]any{"publicDisplayName": "Basic", "partnerDevelopment": true}}})
	var minted atomic.Int32
	// interrupt, when set, runs as Shopify receives the mint: the request ends
	// there, before anything after the mint is written.
	var interrupt func()
	admin.replyWith("ShopifyStorefrontTokenCreate", func(map[string]any) any {
		n := minted.Add(1)
		if interrupt != nil {
			interrupt()
		}
		return map[string]any{"storefrontAccessTokenCreate": map[string]any{
			"storefrontAccessToken": map[string]any{"accessToken": fmt.Sprintf("storefront-%d-%s", n, suffix)}, "userErrors": []any{},
		}}
	})
	storefront := newFakeStorefront(t)
	c := NewConnector(eng, nil, NewStoreRegistry(eng, eng.ResolveSystemSecret), NewAdminClient())
	c.WithDatabase(func() *sql.DB { return db }).WithMaintenanceSession(privacySessionOf(db))
	c.background = func(func()) {}
	c.connectTokenURL = func(string) string { return token.URL }
	c.admin.endpoint = func(Store) string { return admin.server.URL + "/graphql" }
	c.storefrontEndpoint = func(string, string) (string, error) { return storefront.server.URL + "/api/graphql.json", nil }
	if err := eng.RegisterIntegration(NewIntegration(c)); err != nil {
		t.Fatal(err)
	}
	person := actorCtx("v1:identity:user:"+user, auth.RoleDeveloper)

	// Connect Shopify through the shared app, its write under ctx.
	connect := func(ctx context.Context) string {
		t.Helper()
		out := builtinReply(t, eng, person, renderCall("shopifyAccountConnectBegin", map[string]any{
			"signedQuery": signedQuery("managed-secret", map[string]string{"shop": shop, "timestamp": strconv.FormatInt(time.Now().Unix(), 10)}).Encode(),
			"returnPath":  "/?connect=connections",
		}))
		if out["reason"] != "ok" {
			t.Fatalf("begin: %v", out)
		}
		u, _ := url.Parse(out["authorizeUrl"].(string))
		state, err := (&identity.Store{Engine: eng}).LookupGithubConnectState(context.Background(), identity.HashConnectState(u.Query().Get("state")))
		if err != nil || state == nil || state.CredentialSource != managedCredentialSource {
			t.Fatalf("the shared app's state: %+v %v", state, err)
		}
		if !c.VerifyShopifyCallback(context.Background(), state, signedQuery("managed-secret", map[string]string{"shop": shop, "code": "code-" + suffix})) {
			t.Fatal("the callback did not verify")
		}
		grant, reason := c.AuthorizeShopifyConnect(context.Background(), state, "code-"+suffix)
		if reason != "" {
			t.Fatalf("authorize: %s", reason)
		}
		result, _ := c.WriteShopifyConnect(ctx, state, grant)
		return result
	}
	storeID, err := StoreIDForDomain(shop)
	if err != nil {
		t.Fatal(err)
	}
	readStore := func() map[string]any {
		t.Helper()
		rows := memql.MaterializeRows(must(memql.ContextWithFreshRead(ownerCtx()), renderCall("storeById", map[string]any{"storeId": storeID})))
		if len(rows) != 1 {
			t.Fatalf("storeById answered %d rows", len(rows))
		}
		return rows[0]
	}
	keyScopes := func() []string {
		health, _ := rowValue(readStore(), "health").(map[string]any)
		return stringsOf(health[storefrontKeyScopesKey])
	}
	sealedKey := func() string {
		t.Helper()
		v, err := eng.ResolveSystemSecret(memql.ContextWithFreshRead(ownerCtx()), storeSecretName(storeID, suffixStorefrontToken))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// 1. Connected before the selling plans were asked for: one key, recorded
	// as minted without them.
	if got := connect(context.Background()); got != connectResultConnected {
		t.Fatalf("first connect: %s", got)
	}
	if n := minted.Load(); n != 1 {
		t.Fatalf("the first connect minted %d keys, want 1", n)
	}
	if got := keyScopes(); !slices.Equal(got, without(StorefrontScopes, sellingPlansScope)) {
		t.Errorf("the first key is recorded with %v, want the Storefront scopes it was minted under", got)
	}

	// 2. The staff approve the selling plans, and the request ends as Shopify
	// receives the mint. Step 12 has recorded the wider grant.
	granted = managedConnectScopes()
	ctx, cancel := context.WithCancel(context.Background())
	interrupt = cancel
	if got := connect(ctx); got == connectResultConnected || got == connectResultReconnected {
		t.Fatalf("a connect that ended at the mint reports %q", got)
	}
	interrupt = nil
	if got := stringsOf(rowValue(readStore(), "scopesGranted")); !slices.Contains(got, sellingPlansScope) {
		t.Fatalf("the wider grant was not recorded: %v", got)
	}
	if sealedKey() != "storefront-1-"+suffix {
		t.Fatal("the interrupted connect replaced the store's key")
	}

	// 3. Connect again: the grant is the one recorded, and the key is still
	// the one minted without the plans. It is minted again.
	if got := connect(context.Background()); got != connectResultReconnected {
		t.Fatalf("third connect: %s", got)
	}
	if n := minted.Load(); n != 3 {
		t.Fatalf("after the third connect %d keys were minted, want 3: the store kept a key without the selling plans", n)
	}
	if got := sealedKey(); got != "storefront-3-"+suffix {
		t.Errorf("the store's key is %q, want the third", got)
	}
	if got := keyScopes(); !slices.Contains(got, sellingPlansScope) {
		t.Errorf("the new key is recorded with %v, want the selling plans among them", got)
	}

	// 4. And kept from then on.
	if got := connect(context.Background()); got != connectResultReconnected {
		t.Fatalf("fourth connect: %s", got)
	}
	if n := minted.Load(); n != 3 {
		t.Errorf("the fourth connect minted again (%d keys): the key carries every scope granted", n)
	}
}
