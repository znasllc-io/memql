package shopify

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	componentIdentity "github.com/znasllc-io/memql/component/identity"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// connect_reconnect_member_db_test.go -- who may begin a Settings -> Connections
// Connect (shopifyAccountConnectBegin) for a store that already has a row
// (mayReconnectStore).
//
// The store is recorded under a client account and owned by one primary
// developer. Another primary developer begins a Connect for it: refused while
// the account has not added them, refused as its Member or Viewer, admitted as
// its Admin or Developer. The owner is admitted throughout. A store recorded
// under no client account stays its owner's, and an ownerless one is refused
// unless the client account it records added the caller as a manager.
//
// Then the uninstall half: a manager who connected is recorded on the store's
// health (recordConnectedPerson), and an uninstall marks their saved
// connection disconnected along with the owner's.
//
// Postgres-gated; MEMQL_REQUIRE_DB=1 turns the skip into a failure.
func TestReconnectingAStoreIsForItsOwnerAndItsAccountsManagers(t *testing.T) {
	eng, raw := authorityEngine(t)
	if eng == nil {
		return
	}
	t.Setenv("MEMQL_MASTER_KEY", strings.Repeat("cd", 32))
	t.Setenv("MEMQL_IDENTITY_BASE_URL", "https://identity.reconnect.example.test")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)

	conn := NewConnector(eng, nil, NewStoreRegistry(eng, eng.ResolveSystemSecret), NewAdminClient())
	if err := eng.RegisterIntegration(NewIntegration(conn)); err != nil {
		t.Fatalf("register the shopify integration: %v", err)
	}

	storeOwner := "rcm-owner-" + suffix
	colleague := "rcm-colleague-" + suffix
	clientOwner := "rcm-client-owner-" + suffix
	account := "rcm-client-" + suffix
	member := "v1:identity:groupMembership:acct-" + account + "-" + colleague
	shops := map[string]string{
		"owned":           "rcm-owned-" + suffix,
		"ownerless":       "rcm-ownerless-" + suffix,
		"ownerlessClient": "rcm-ownerless-client-" + suffix,
		"primary":         "rcm-primary-" + suffix,
	}

	var cleanup []string
	t.Cleanup(func() {
		ctx := context.Background()
		for _, id := range append(cleanup, member) {
			_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = $1`, id)
		}
		for _, store := range shops {
			_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:shopify:store' AND id IN ($1, $2)`, store, "v1:shopify:store:"+store)
		}
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:githubConnectState' AND (payload->>'userId' LIKE $1 OR payload->>'userId' LIKE $2)`, "%"+colleague, "%"+storeOwner)
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:platform:externalConnection' AND payload->>'resourceId' LIKE $1`, "%"+suffix+"%")
		_, _ = raw.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept IN ('v1:platform:globalSecret','v1:platform:globalVariable') AND payload->>'name' IN ($1,$2)`, managedClientID, managedClientSecret)
	})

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
	for _, u := range []struct{ id, role string }{{storeOwner, "developer"}, {colleague, "developer"}, {clientOwner, "viewer"}} {
		seed(seedCtx(), "v1:identity:user", u.id, map[string]any{
			"displayName": u.id, "primaryEmail": u.id + "@reconnect.example.test", "role": u.role, "active": true,
		})
	}
	dbtest.SeedClientAccount(t, raw, account, "Reconnect client", clientOwner, "app:deployables")

	// The shared app, as the operator registers it.
	if _, err := eng.Execute(seedCtx(), renderCall("setGlobalVariable", map[string]any{"id": variableRowID(managedClientID), "name": managedClientID, "value": "managed-client"})); err != nil {
		t.Fatal(err)
	}
	if _, err := seedSecret(seedCtx(), eng, managedClientSecret, "managed-secret", "test", storeOwner); err != nil {
		t.Fatal(err)
	}

	store := func(id, owner, accountID string) {
		payload := map[string]any{
			"domain": id + ".myshopify.com", "name": id, "appClientId": "managed-client", "status": "live",
			"ownerUserId": owner, "scopesGranted": []string{}, "health": map[string]any{},
		}
		if accountID != "" {
			payload["accountId"] = accountID
		}
		// Directly, as place writes memberships: an insert through the engine
		// files the row under the caller's own account, and this fixture's
		// stores are the client's (the Fylo sandbox's row records Fylo's).
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		rowID := "v1:shopify:store:" + id
		if _, err := raw.ExecContext(context.Background(),
			`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture','v1:shopify:store','object','{}',$3,'{"kind":"system","name":"test-fixture"}')`,
			rowID, time.Now().UTC().Truncate(time.Microsecond), string(body)); err != nil {
			t.Fatal(err)
		}
		cleanup = append(cleanup, rowID)
	}
	store(shops["owned"], "v1:identity:user:"+storeOwner, account)
	store(shops["ownerless"], "", "")
	store(shops["ownerlessClient"], "", account)
	store(shops["primary"], "v1:identity:user:"+storeOwner, "")
	for _, id := range []string{shops["owned"], shops["ownerlessClient"]} {
		got, found, err := eng.RecordedAccountOfRow(context.Background(), conceptShopifyStore, id)
		if err != nil || !found || got != account {
			t.Fatalf("the engine reads store %s as recorded under %q (found %v, %v), want the client account %q", id, got, found, err, account)
		}
	}

	// place writes a new version of the colleague's membership of the
	// account's own group, approved by its owner: a role, or "" for removed.
	place := func(role string) {
		t.Helper()
		payload := map[string]any{
			"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + colleague,
			"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": "active",
			"organizationRole": role, "addedBy": clientOwner, "clientApprovedBy": clientOwner,
		}
		if role == "" {
			payload["status"], payload["organizationRole"] = "removed", "admin"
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

	begin := func(who, shop string) string {
		t.Helper()
		q := signedQuery("managed-secret", map[string]string{"shop": shop + ".myshopify.com", "timestamp": strconv.FormatInt(time.Now().Unix(), 10)}).Encode()
		out := builtinReply(t, eng, actorCtx("v1:identity:user:"+who, auth.RoleDeveloper), renderCall("shopifyAccountConnectBegin", map[string]any{
			"signedQuery": q, "returnPath": "/?connect=connections&connectApp=settings",
		}))
		reason, _ := out["reason"].(string)
		return reason
	}
	expect := func(step, who, shop, want string) {
		t.Helper()
		if got := begin(who, shop); got != want {
			t.Fatalf("%s: begin for %s by %s answered %q, want %q", step, shop, who, got, want)
		}
	}

	expect("the owner, as before", storeOwner, shops["owned"], connectReasonOK)
	expect("a primary developer the account has not added", colleague, shops["owned"], connectReasonPermissionLost)
	expect("an ownerless store in the client account, caller not added", colleague, shops["ownerlessClient"], connectReasonPermissionLost)
	expect("an ownerless store in no client account", colleague, shops["ownerless"], connectReasonPermissionLost)
	expect("another person's store in no client account", colleague, shops["primary"], connectReasonPermissionLost)

	place("member")
	expect("the account's Member", colleague, shops["owned"], connectReasonPermissionLost)
	place("viewer")
	expect("the account's Viewer", colleague, shops["owned"], connectReasonPermissionLost)
	place("admin")
	expect("the account's Admin", colleague, shops["owned"], connectReasonOK)
	expect("an ownerless store in the client account, caller its Admin", colleague, shops["ownerlessClient"], connectReasonOK)
	place("developer")
	expect("the account's Developer", colleague, shops["owned"], connectReasonOK)
	place("")
	expect("removed from the account again", colleague, shops["owned"], connectReasonPermissionLost)
	expect("the owner, still", storeOwner, shops["owned"], connectReasonOK)
	expect("another person's store in no client account, still", colleague, shops["primary"], connectReasonPermissionLost)

	// The uninstall half. Both people hold a saved connection to the store, as
	// savePersonalConnection leaves one after each Connect; the colleague is
	// recorded as having connected it, the owner is not listed twice.
	storeID := shops["owned"]
	for _, who := range []string{storeOwner, colleague} {
		state := &componentIdentity.GithubConnectStateRow{UserId: "v1:identity:user:" + who, ShopDomain: storeID + ".myshopify.com"}
		if !conn.savePersonalConnection(context.Background(), state, storeID, "developer") {
			t.Fatalf("save %s's connection", who)
		}
		conn.recordConnectedPerson(context.Background(), storeID, "v1:identity:user:"+who)
	}
	conn.recordConnectedPerson(context.Background(), storeID, "v1:identity:user:"+colleague)
	saved, found, err := conn.storeByID(operatorContext(context.Background()), storeID)
	if err != nil || !found {
		t.Fatalf("read the store back: %v", err)
	}
	if got := connectedPeople(saved); len(got) != 1 || memql.BareShortId(got[0]) != colleague {
		t.Fatalf("connected people = %v, want only the colleague", got)
	}
	if err := conn.disconnectPersonalConnections(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{storeOwner, colleague} {
		res, err := eng.Execute(auth.ContextWithInternalOrigin(auth.ContextWithUserActor(context.Background(), "v1:identity:user:"+who)), "query externalConnectionsMine()")
		if err != nil {
			t.Fatal(err)
		}
		var status string
		for _, row := range memql.MaterializeRows(res) {
			if memql.BareShortId(mapString(row, "resourceId")) == storeID {
				status = mapString(row, "status")
			}
		}
		if status != "disconnected" {
			t.Fatalf("%s's saved connection after the uninstall reads %q, want disconnected", who, status)
		}
	}
}
