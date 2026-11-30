package shopify

import (
	"context"
	"reflect"
	"testing"

	"github.com/znasllc-io/memql/component/memql"
)

// connect_client_boundary_test.go -- step 8 of a first Connect asks the client
// boundary about the storefront's own account by name, before it reads anything
// as the person (personMayConnect). connect_client_boundary_db_test.go holds the
// same refusal against a real engine, where the person's own read of the site
// is cut by the boundary as well; here the fake engine answers that read for
// anybody, so the refusal measured is the question itself.

// boundaryConnectEngine is the connect engine with the client boundary's answer
// for one account (MayAccessAccountContent), recording what it was asked.
type boundaryConnectEngine struct {
	*connectEngine
	in    map[string]bool
	asked []string
}

func (e *boundaryConnectEngine) MayAccessAccountContent(_ context.Context, account string) bool {
	e.asked = append(e.asked, account)
	return e.in[memql.BareShortId(account)]
}

// MayChangeStoreBinding answers the store part as held. The real decision,
// asked of a client account with no database behind it, bars a primary person
// by the same boundary, and this test measures the question step 8 asks first.
func (e *boundaryConnectEngine) MayChangeStoreBinding(context.Context, string, string, string) bool {
	return true
}

func TestAFirstConnectAsksTheBoundaryAboutTheStorefrontsAccount(t *testing.T) {
	ctx := context.Background()
	h := newCallbackHarness(t)
	h.engine.setRows("siteById", []map[string]any{{
		"id": connectSiteID, "accountId": "v1:accounts:account:client-x", "kind": "shopify_storefront", "status": "draft",
		"ownerUserId": connectDev, "packageId": "v1:platform:package:p1", "packageDeployableName": "storefront",
	}})
	boundary := &boundaryConnectEngine{connectEngine: h.engine, in: map[string]bool{}}
	h.integ.connector.engine = boundary

	// A storefront of a client account that has not added the person: step 8
	// refuses before the code reaches Shopify and before anything is written.
	if _, result := h.integ.connector.AuthorizeShopifyConnect(ctx, callbackState(credentialSourcePending), callbackCode); result != connectReasonPermissionLost {
		t.Fatalf("a first Connect for a client account that has not added the person: %q", result)
	}
	if h.token.count() != 0 || len(h.engine.writes()) != 0 {
		t.Fatalf("a refused first Connect reached Shopify %d times and wrote %v", h.token.count(), h.engine.writes())
	}
	if want := []string{"client-x"}; !reflect.DeepEqual(boundary.asked, want) {
		t.Fatalf("the boundary was asked about %v, want the storefront's own account %v", boundary.asked, want)
	}

	// Once the account has added them, the same Connect passes step 8.
	boundary.in["client-x"] = true
	if _, result := h.integ.connector.AuthorizeShopifyConnect(ctx, callbackState(credentialSourcePending), callbackCode); result != "" {
		t.Fatalf("a first Connect by a person the client account added: %q", result)
	}
	if h.token.count() != 1 {
		t.Fatalf("the exchange: %d requests", h.token.count())
	}

	// A storefront of the primary account asks nothing: it is no client's.
	boundary.asked, boundary.in = nil, map[string]bool{}
	h.engine.setRows("siteById", []map[string]any{{
		"id": connectSiteID, "accountId": "self", "kind": "shopify_storefront", "status": "draft",
		"ownerUserId": connectDev, "packageId": "v1:platform:package:p1", "packageDeployableName": "storefront",
	}})
	if _, result := h.integ.connector.AuthorizeShopifyConnect(ctx, callbackState(credentialSourcePending), callbackCode); result != "" {
		t.Fatalf("a first Connect of the primary account's storefront: %q", result)
	}
	if len(boundary.asked) != 0 {
		t.Fatalf("the boundary was asked about the primary account: %v", boundary.asked)
	}
}
