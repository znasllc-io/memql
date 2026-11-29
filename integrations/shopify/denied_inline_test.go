package shopify

import (
	"context"
	"strings"
	"testing"

	memqlsync "github.com/znasllc-io/memql/component/memql/sync"
	"github.com/znasllc-io/memql/integrations/shopify/generated"
)

// The generator writes a nested object whose selections fit on one line on
// that ONE line (`primaryDomain { host id ... marketWebPresence { id } ... }`).
// A field the grant refuses inside such a line could not be pruned: the line
// pruner only matched a line's first name, so the document asked for the
// field again on every retry, the denial repeated, nothing new was learned,
// and the shop read gave up (fylo-sandbox, 2026-11-29: marketWebPresence and
// usingShopifyBalance, on every boot of every node, and no shop row ever --
// so no currencyCode and no ianaTimezone for the store).
func TestPruneSelectionsReachesInsideAOneLineSelection(t *testing.T) {
	doc := strings.Join([]string{
		"query ShopifyFetchShop {",
		"  shop {",
		"    id",
		"    currencyCode",
		"    features { avalaraAvatax bundles { eligibleForBundles sellsBundles } giftCards usingShopifyBalance }",
		"    primaryDomain { host id localization { alternateLocales country } marketWebPresence { id } sslEnabled url }",
		"    entitlements { b2b { enabled } }",
		"    metafields(first: 50) { nodes { namespace key value } }",
		"    ianaTimezone",
		"  }",
		"}",
	}, "\n")
	got := pruneSelections(doc, []string{"usingShopifyBalance", "marketWebPresence", "enabled"})

	for _, gone := range []string{"usingShopifyBalance", "marketWebPresence", "entitlements", "b2b"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q survived pruning:\n%s", gone, got)
		}
	}
	for _, kept := range []string{
		"    features { avalaraAvatax bundles { eligibleForBundles sellsBundles } giftCards }",
		"    primaryDomain { host id localization { alternateLocales country } sslEnabled url }",
		"    metafields(first: 50) { nodes { namespace key value } }",
		"    currencyCode",
		"    ianaTimezone",
	} {
		if !strings.Contains(got, kept) {
			t.Errorf("%q was lost or mangled:\n%s", kept, got)
		}
	}
	// A name that only PREFIXES another selection is not that selection.
	if p := pruneSelections("    features { giftCards giftCardsEnabled }", []string{"giftCards"}); p != "    features { giftCardsEnabled }" {
		t.Errorf("prefix pruning = %q", p)
	}
	// An argument list belongs to its field and goes with it.
	if p := pruneSelections("    x { metafields(first: 5) { nodes { key } } name }", []string{"metafields"}); p != "    x { name }" {
		t.Errorf("argument pruning = %q", p)
	}
}

// End to end against the fake origin: the boot's shop read learns the nested
// denials, prunes them and records the shop.
func TestBootReadsAShopWhoseGrantRefusesNestedFields(t *testing.T) {
	h := newHarness(t)
	h.admin.reply(shopFetchOp, shopAnswer("EUR", "Europe/Madrid", "2026-08-01T00:00:00Z"))
	h.admin.denyField(shopFetchOp, "usingShopifyBalance", map[string]any{"shop": nil})
	h.admin.denyField(shopFetchOp, "marketWebPresence", map[string]any{"shop": nil})

	Bootstrap(context.Background(), NewIntegration(h.conn), nil)

	if writes := shopWritesIn(h.engine.calls()); len(writes) != 1 || !strings.Contains(writes[0], `"currencyCode":"EUR"`) {
		t.Fatalf("the boot wrote %v, want the store's shop row once its nested denials were pruned", writes)
	}
	if n := h.admin.countOp(shopFetchOp); n > maxDeniedPrunes+1 {
		t.Errorf("the read took %d calls, more than the prune bound allows", n)
	}
}

// When a denial still nulls the whole answer after the prune bound -- data
// null, so the singleton's key is absent rather than null -- the read ends on
// a REFUSAL carrying the origin's words. It ended on "ShopifyFetchShop
// answered no shop for " with none, which is what production logged.
func TestAShopAnswerNulledByADenialIsARefusalWithTheOriginsWords(t *testing.T) {
	h := newHarness(t)
	h.admin.reply(shopFetchOp, nil) // "data": null
	// A denial naming a selection the document does not spell, so pruning
	// cannot remove it and the bound is what ends the read.
	h.admin.fail(shopFetchOp, denied("ghostSetting", "shop", "ghostSetting"))
	_, _, _, err := h.conn.fetchAndMap(context.Background(), h.store(t), generated.Types["shop"], "")
	if err == nil {
		t.Fatal("a shop answer with no shop must be an error")
	}
	if !strings.Contains(err.Error(), "Access denied for ghostSetting field") {
		t.Errorf("the origin's own words were lost: %v", err)
	}
	if !memqlsync.IsNotGranted(err) || !memqlsync.IsPermanent(err) {
		t.Errorf("a denial is the grant, and permanent: %v", err)
	}
}
