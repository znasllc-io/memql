---
title: Storefront Testing and Production
audience: public
status: stable
area: operate
sinceVersion: 0.23.0
owner: znas
---

# Storefront Testing and Production

A Shopify storefront has two destinations on the same cluster. Production serves its published bundle. The sandbox serves its candidate, falling back to the published bundle when it has no candidate yet. Each destination selects its own Shopify store.

| Destination | Example address | Store selection |
|---|---|---|
| Production website | `https://graceful-fjord.example.com` | Production in the Store page |
| Testing website | `https://test--graceful-fjord.example.com` | Testing in the Store page |

Either destination can use a sandbox or a live store, and both may select the
same store. An unconnected destination displays design preview. Store selection
does not copy data between stores and does not depend on the app developer's
own Shopify store. Merchants authorize the stores they control through
[Connections](shopify-connect.md).

## Connect stores and visit

1. Open the storefront's **Store** panel in Deployables.
2. Select a connected store independently for **Testing** and **Production**.
3. Choose **Visit → Sandbox** or **Visit → Production**.

Open the sandbox address and sign in with MemQL OS. Owners and developers of the storefront’s account receive a browser session for that hostname. Sandbox responses use private caching and discourage indexing. Production reads its own store on every request. Choose **Publish this build** to promote the exact reviewed bundle.

## Declare the stores in a package

```yaml
formatVersion: 1
name: storefront-package
deployables:
  - name: storefront
    path: clients/storefront
    kind: shopify_storefront
    deployment:
      slug: graceful-fjord
    binding:
      store: merchant.myshopify.com
    testing:
      binding:
        store: sandbox.myshopify.com
```

`deployment.slug` and the existing `binding` continue to describe Production.
`testing.binding` is optional and applies only to `shopify_storefront`.
The Testing address is derived; it needs no second deployable, independent
build, hostname allocation, DNS record, or certificate under the cluster's
existing wildcard. The `test--` prefix is reserved for these aliases.

Package analysis carries both bindings through review. Changing the declared
Testing store changes the plan fingerprint. Publishing resolves and authorizes
each store independently. A missing or inaccessible declared store is reported;
an existing connection is retained. Omitting a binding leaves a selection made
in the Store page intact. See [Packages](packages.md).

## Access and serving contract

The underlying site row keeps `binding.storeId` for Production and
`previewBinding.storeId` for Testing. Both point to an authorized Shopify store
row. Existing store-attachment and deployable permissions still apply; store
type does not grant access. A nonempty unreadable binding is refused, while an
empty binding permits design preview.

Visit uses `sitePreviewOpen(siteId)` to mint a short-lived site-scoped credential.
The returned entry URL establishes a Secure, HttpOnly, host-only cookie and
redirects to the stable Testing root. Tokens are not stored in readable rows;
only their digest is persisted. The edge checks the grant's site, expiry and
revocation, with its existing bounded 15-second grant cache. A missing or
invalid grant on Testing returns 401 and never falls through to Production.
Publishing a shared design does not invalidate an otherwise authorized Testing
session. Disabled and archived storefronts are not served through Testing.

A website explicitly mapped to a separate Calls runtime is the exception: its
static candidate application and exact Calls routes are public so external agents
and invitation-only guests can use their Calls credentials. Generic MemQL APIs,
runtime configuration, review notes and sandbox controls remain member-only. See
[Calls lifecycle and agent contract](calls.md#purchase-first-adult-verification-and-provider-test-modes)
for the destination mapping and its isolation boundary.

The sandbox serves the candidate and falls back to the published build. It selects
its own store and public runtime settings. Runtime
configuration, public Storefront token resolution, Shopify content-security
policy origins, and shopper-form store context follow that selected store.
Admin tokens and webhook secrets never enter the browser configuration.

`sitePreviewReadiness(siteId)` reports the Testing URL and availability, and
whether each destination's store names its own Storefront token
(`storeHasStorefrontToken`, `previewStoreHasStorefrontToken`) -- the one secret
the edge publishes for a store, so the console never treats a store as
connected while it serves nothing.

A sandbox deployment updates the candidate. Manual promotion makes those bytes public while preserving each destination's store binding. [Web deployment workflow](deployables.md#publishing-the-candidate-version-instead).

Use **Runtime settings → Environment** to set public app values independently for each destination. Values that belong to
ONE STORE -- the Customer Account API client of that store's Headless channel,
the wholesale adapter configured for it -- go in the deployable's
`storeSettings`, keyed by store id, and travel with the store each destination
selects (memql#5602): the edge merges the entry of the in-force binding's store
over `settings`, so Testing hands the testing store its own client and
Production hands the live store its own. The document keeps its shape: a bundle
reads `config.settings.customerAccountClientId` either way. See
[Deployables](deployables.md#settings-that-belong-to-one-store).

## Store connection state

For storefronts, `runtime-config.json` includes `storefront.connectionState`:
`unbound` means no store is assigned and the website may offer a clearly marked
local design-preview catalog/cart with checkout disabled. `unavailable` means a
store is assigned but its configuration could not be read; display a connection
error, never substitute demonstration products. `connected` means the domain and
public Storefront credential are available; Shopify API failures still remain
errors. This state is independent for Testing and Production. It exposes no
backend error details or private credentials.
