package shopify

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	componentIdentity "github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/shopify/generated"
)

// connect_write.go -- what the identity node's Connect Shopify callback keeps
// once Shopify has approved: steps 11 to 15 of design record
// 2026-09-23-connect-shopify, 12.6.
//
// Every write is keyed by the store id, so a callback that fails between two
// of them is repaired by pressing Connect again. The order is chosen so that is
// true at every step: the secrets are sealed before the row points at them,
// the row is written before the pending app is cleared (a failure between the
// two leaves the pending app to Connect with, not a store half-moved to it),
// and the Storefront token is minted only once the Admin connection is kept.
//
// The store's rows are the deployment's, so they are written under
// operatorContext -- never connectorContext, which the store concept refuses
// silently. The ATTACH is the one write judged as the person: the capability
// gate and the binding guards run against their real role (step 8's subject).
//
// Nothing here is read through the StoreRegistry (12.9): its 30-second cache on
// this replica can predate a change another replica made seconds ago.

// Descriptions the rows Connect writes carry about themselves.
const (
	connectSealDescription    = "Sealed by Connect Shopify after the shop's staff approved the app in Shopify."
	connectMintDescription    = "A Storefront API token Connect Shopify minted for the store's storefronts."
	connectClearedDescription = "Cleared by Connect Shopify: the pending app was approved and promoted."
)

// storefrontTokenTitle names the token Connect mints, so the shop's staff can
// tell it apart in Shopify's list (at most 100 per app per shop).
const storefrontTokenTitle = "MemQL storefront"

const shopPlanQuery = `query ShopifyConnectPlan { shop { plan { publicDisplayName partnerDevelopment } } }`

const storefrontTokenCreateMutation = `mutation ShopifyStorefrontTokenCreate($input: StorefrontAccessTokenInput!) {
  storefrontAccessTokenCreate(input: $input) {
    storefrontAccessToken { accessToken }
    userErrors { field message }
  }
}`

// WriteShopifyConnect is steps 11 to 15, asked only after
// AuthorizeShopifyConnect handed over a token. It answers the result the person
// is sent back with -- connected, reconnected, or the fixed refusal of the step
// that could not finish -- and what it kept: connected or reconnected once steps
// 11 and 12 landed, whatever ended it after them, else "".
func (c *Connector) WriteShopifyConnect(ctx context.Context, state *componentIdentity.GithubConnectStateRow, grant componentIdentity.ShopifyConnectGrant) (string, string) {
	if state == nil {
		return connectReasonStateInvalid, ""
	}
	if state.CredentialSource == managedCredentialSource {
		return c.writeManagedConnection(ctx, state, grant)
	}
	return c.writeConnect(ctx, state, grant)
}
func (c *Connector) writeConnect(ctx context.Context, state *componentIdentity.GithubConnectStateRow, grant componentIdentity.ShopifyConnectGrant) (string, string) {
	storeID, err := StoreIDForDomain(state.ShopDomain)
	managed := state.CredentialSource == managedCredentialSource
	promoted := state.CredentialSource == credentialSourcePending || managed
	if err != nil || grant.AccessToken == "" || (promoted && grant.ClientSecret == "") {
		return connectReasonExchangeFailed, ""
	}
	opCtx := operatorContext(ctx)
	person := state.UserId

	c.stores.Invalidate()
	defer c.stores.Invalidate()

	// FRESH, as well as by id (12.9): this node's result cache answers until a
	// sibling's broadcast evicts it, and an uninstall another replica just
	// recorded is what step 12b clears (memql#5638). Read stale, the reinstall
	// would leave the store disconnected.
	prior, found, err := c.storeByID(memql.ContextWithFreshRead(opCtx), storeID)
	if err != nil {
		c.logger.Warn("shopify: Connect could not read the store it was about to keep", "store", storeID, "error", err.Error())
		return connectReasonExchangeFailed, ""
	}
	result := connectResultConnected
	if found && prior.AdminTokenRef != "" {
		result = connectResultReconnected
	}

	// 11. The Admin token, and -- only on an approval of the PENDING app (D12)
	// -- its secret promoted to the name the first-boot seed uses. The secret
	// promoted is the grant's, the one the code was exchanged with, and never a
	// re-read of the pending row: a Save landing since the approval would
	// otherwise become the live webhook secret unapproved.
	tokenName, tokenValue := storeSecretName(storeID, suffixAdminToken), grant.AccessToken
	if managed {
		tokenName, tokenValue = storeSecretName(storeID, "OFFLINE_GRANT"), grant.OfflineGrant
	}
	adminRef, err := seedSecret(opCtx, c.engine, tokenName, tokenValue, connectSealDescription, person)
	if err != nil {
		c.logger.Warn("shopify: Connect could not seal the Admin token Shopify issued; nothing was kept", "store", storeID, "error", err.Error())
		return connectReasonExchangeFailed, ""
	}
	// Re-sealing an existing referenced token is already a credential change,
	// even if a later store-row write fails. Preserve that outcome in the audit.
	keptResult := ""
	if found && prior.AdminTokenRef == adminRef {
		keptResult = connectResultReconnected
	}
	scopes := grant.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	update := map[string]any{"storeId": storeID, "adminTokenRef": adminRef, "apiVersion": generated.APIVersion, "scopesGranted": scopes}
	if promoted {
		webhookRef, err := seedSecret(opCtx, c.engine, storeSecretName(storeID, suffixWebhookSecret), grant.ClientSecret, connectSealDescription, person)
		if err != nil {
			c.logger.Warn("shopify: Connect could not promote the approved app's secret; the store is unchanged", "store", storeID, "error", err.Error())
			return connectReasonExchangeFailed, keptResult
		}
		update["appClientId"], update["webhookSecretRef"] = state.ClientID, webhookRef
	}

	// 12. createStore only for a row that does not exist: it re-stamps status,
	// scopes and health. ownerUserId decides whose Library receives privacy
	// exports, so it is the person's only when the row names nobody.
	plan, development := c.shopPlan(opCtx, state.ShopDomain, storeID, grant.AccessToken)
	if plan != "" {
		update["plan"] = plan
	}
	if development != nil {
		update["isDevelopment"] = *development
	}
	if !found {
		create := map[string]any{"domain": state.ShopDomain, "ownerUserId": person}
		for k, v := range update {
			create[k] = v
		}
		if _, err := c.engine.Execute(opCtx, renderCall("createStore", create)); err != nil {
			c.logger.Warn("shopify: Connect could not create the store row", "store", storeID, "error", err.Error())
			return connectReasonExchangeFailed, keptResult
		}
	} else {
		if prior.OwnerUserID == "" {
			update["ownerUserId"] = person
		}
		if _, err := c.engine.Execute(opCtx, renderCall("updateStore", update)); err != nil {
			c.logger.Warn("shopify: Connect could not update the store row", "store", storeID, "error", err.Error())
			return connectReasonExchangeFailed, keptResult
		}
	}
	// The grant is on the row from here: the moment stampGrantRecorded keeps.
	grantAt := c.now().UTC()
	// 12a. The store's recording starts here when the connect starts it
	// afresh: the clock a late check is measured from. A connect that only
	// widens the grant keeps it. Through its own server-only write, so no
	// client-callable store write takes it; a failure is logged, and the
	// verdict then measures from the store's sweeps alone.
	if startsAfresh(prior, found) {
		if _, err := c.engine.Execute(opCtx, renderCall("markStoreConnected", map[string]any{
			"storeId": storeID, "connectedAt": c.now().UTC().Format(time.RFC3339),
		})); err != nil {
			c.logger.Warn("shopify: Connect could not record when the store's recording started", "store", storeID, "error", err.Error())
		}
	}
	if promoted && !managed {
		c.clearPendingApp(opCtx, storeID, state.ClientID, grant.ClientSecret, person)
	}

	// 12b. A verified reinstall of a store Shopify reported uninstalled, or one
	// shop/redact purged, is the shop's new consent, and the store works again
	// (memql#5638). What the uninstall and the purge recorded is cleared here,
	// once the fresh grant is on the row, and the reinstall is audited beside
	// the purge's own event. A failure leaves the store disconnected, which
	// Connect again repairs.
	if found && (prior.UninstalledAt != "" || prior.RedactedAt != "") {
		if err := c.markReconnected(ctx, opCtx, storeID, prior, person); err != nil {
			c.logger.Warn("shopify: Connect kept the new grant and could not clear the store's disconnection", "store", storeID, "error", err.Error())
			return connectReasonExchangeFailed, result
		}
	}

	// 12c. The store's past (U3). The grant is on the row, so what it reaches
	// is queued for the continuing pass, which reads it a page budget at a
	// time; nothing here waits on Shopify. Before step 13, so a failed mint
	// -- which keeps the Admin connection -- still has its backfills queued.
	written := prior
	written.ID, written.AdminTokenRef, written.APIVersion, written.ScopesGranted = storeID, adminRef, generated.APIVersion, scopes
	written.UninstalledAt, written.RedactedAt = "", ""
	if written.Domain == "" {
		written.Domain = state.ShopDomain
	}
	c.queueConnectBackfills(ctx, prior, found, written)
	c.stampGrantRecorded(ctx, storeID, grantAt)
	c.retryRefusedDomains(ctx, written)

	// 12d. The store as its status now stands, for the shop read in step 15's
	// job (shop.go): a store created here is configured (createStore), a
	// purged one reinstalled is configured again by markReconnected's own
	// rule (reconnectedStatus), and any other keeps its status, so a
	// reconnect of a store a person paused reads nothing.
	shopOf := written
	if !found {
		shopOf.Status = StatusConfigured
	} else if status := reconnectedStatus(prior); status != "" {
		shopOf.Status = status
	}

	// 13. A Storefront token for a store with none -- or with one the store
	// now refuses (memql#5638). An uninstall may have revoked the token Connect
	// minted, and a reconnect that kept it unchecked left the storefront
	// broken. A token is replaced only when it cannot serve: Shopify refused it,
	// the sealed value cannot be read, or the reference names a secret the edge
	// will not publish. A check that merely failed keeps it, because each mint
	// counts toward the shop's limit of 100 and only Shopify can delete one.
	//
	// It is also replaced, without asking Shopify, when it may lack a
	// Storefront scope this grant holds (storefrontKeyLacks): Shopify gives a
	// token the app's Storefront scopes when it is minted, and the kept one
	// would serve without the new scope. That is judged from the record of the
	// scopes the key was minted under, never from the recorded grant: step 12
	// has already written this grant, so a mint that failed, a request that
	// ended before this step, or a grant recorded by a release that kept the
	// old key would compare the grant with itself and keep it for good. If that
	// mint fails, the old key still serves, without the scope, and the connect
	// finishes (steps 14 and 15) and reports the failed mint; the record still
	// lacks the scope, so the next Connect mints again.
	storefrontRef := prior.StorefrontTokenRef
	lacks := storefrontRef != "" && storefrontKeyLacks(prior, scopes)
	if lacks {
		c.logger.Info("shopify: Connect was granted a Storefront scope the store's token may lack and mints another", "store", storeID)
	} else if storefrontRef != "" && !c.storefrontTokenUsable(opCtx, storeID, state.ShopDomain, prior, storefrontRef) {
		c.logger.Info("shopify: Connect found the store's Storefront token unusable and mints another", "store", storeID)
		storefrontRef = ""
	}
	remintFailed := false
	if storefrontRef == "" || lacks {
		ref, ok := c.mintStorefrontToken(opCtx, storeID, state.ShopDomain, grant.AccessToken, person)
		switch {
		case ok:
			storefrontRef = ref
			// After the pointer, so the record never describes a key the
			// store does not use; a record that fails leaves the key described
			// as lacking the scope, and the next Connect mints once more.
			// Detached: the key already counts toward the shop's limit.
			if err := c.recordStoreHealthKey(context.WithoutCancel(ctx), storeID, storefrontKeyScopesKey, toAny(storefrontScopesIn(scopes)), nil); err != nil {
				c.logger.Warn("shopify: Connect minted a Storefront token and could not record its scopes; the next Connect mints another", "store", storeID, "class", errorClass(err))
			}
		case storefrontRef == "":
			return connectReasonStorefrontTokenFailed, result
		default:
			remintFailed = true
		}
	}

	// 14.
	if !managed && !c.attachStore(ctx, opCtx, state, storeID, grant.Role) {
		return connectReasonPermissionLost, result
	}

	// 15. Off the request: every subscribed topic is one paced Admin call, and
	// the person's browser is parked on this redirect. A failure does not undo
	// the connection; it lands on the store's subscription health. The store's
	// shop is read first in the same job (12d, shop.go), bounded by its own
	// shopReadTimeout: the redirect does not wait on it, and a request that
	// ends does not take it along. A failure is logged, never the connect's.
	kept := prior
	kept.ID, kept.AdminTokenRef, kept.StorefrontTokenRef, kept.APIVersion = storeID, adminRef, storefrontRef, generated.APIVersion
	// Registration must use the same grant just written in step 12. Reusing
	// the prior scopes skips newly approved topics (or retains withdrawn ones)
	// until a later pass, even though this job already uses the new token.
	kept.ScopesGranted = scopes
	kept.UninstalledAt, kept.RedactedAt = "", ""
	if kept.Domain == "" {
		kept.Domain = state.ShopDomain
	}
	run := c.background
	if run == nil {
		run = func(f func()) { go f() }
	}
	detached := context.WithoutCancel(opCtx)
	run(func() {
		c.refreshShopLogged(detached, shopOf)
		ctx, cancel := context.WithTimeout(detached, connectWebhookTimeout)
		defer cancel()
		c.registerConnectWebhooks(ctx, kept)
	})
	if remintFailed {
		return connectReasonStorefrontTokenFailed, result
	}
	return result, result
}

// connectWebhookTimeout bounds step 15 once it no longer has a request to
// end with it.
const connectWebhookTimeout = 10 * time.Minute

// ordersWindowDays is how far back read_orders reaches: without
// read_all_orders, Shopify lists a store's last sixty days of orders.
const ordersWindowDays = 60

// queueConnectBackfills is step 12c: the bulk domains a connect makes
// readable, queued on the store's own partition. prior is the store as it was
// before the connect (found says whether it existed) and now the store as
// written.
//
// A store that is new, was uninstalled or purged, or had no Admin token has
// no past in the mirror that can be trusted, so every bulk domain of its
// connection is queued, in apply order, as a RESTART: a backfill left running
// when the store went away starts again from an empty cursor rather than
// resuming at one that counted rows the store no longer gave us. Otherwise
// only what the new grant
// unlocked is: the bulk domains the prior grant reached none of the scopes for
// and the new grant reaches. A domain inside the connection that Shopify
// refuses all the same is queued too; its refusal comes back as the origin's
// standing answer and is recorded on its row.
//
// When the orders are queued under a grant without read_all_orders, the
// store's orders begin sixty days before now, and the store's health says so
// once (ordersFrom): a later connect does not move it. A purge is the
// exception: it removed every mirrored order, so the mirror's orders now
// begin sixty days before the reconnect and ordersFrom is stamped anew.
//
// It queues through the sync runtime's builtin, under operatorContext: this
// integration does not import the runtime. A queue that fails is logged and
// the rest still queue; the boot pass (queueUnstartedBackfills) queues a
// domain that never got its row.
func (c *Connector) queueConnectBackfills(ctx context.Context, prior Store, found bool, now Store) {
	everything := startsAfresh(prior, found)
	for _, concept := range generated.ApplyOrder {
		spec := generated.Types[concept]
		if !bulkDomain(spec) || !domainInConnection(now, spec) {
			continue
		}
		if !everything && (len(scopesMissingFor(prior, spec)) == 0 || len(scopesMissingFor(now, spec)) > 0) {
			continue
		}
		if err := c.queueBackfill(ctx, now.ID, concept, everything); err != nil {
			c.logger.Warn("shopify: Connect could not queue a backfill; the next boot queues a domain that was never backfilled", "store", now.ID, "concept", concept, "error", err.Error())
			continue
		}
		if concept == "order" {
			c.stampOrdersFrom(ctx, now, found && prior.RedactedAt != "")
		}
	}
}

// startsAfresh reports whether a connect starts the store's recording from
// nothing: a new store, one Shopify reported uninstalled or purged, or one
// with no Admin token. Such a connect queues every domain, restarts a running
// backfill and stamps connectedAt; any other only widens what is recorded.
func startsAfresh(prior Store, found bool) bool {
	return !found || prior.UninstalledAt != "" || prior.RedactedAt != "" || prior.AdminTokenRef == ""
}

// bulkDomain reports whether a mirrored type is backfilled by a bulk
// operation: the domains a backfill reads at all (BackfillStore).
func bulkDomain(spec *generated.TypeSpec) bool {
	return spec != nil && spec.Bulk && len(spec.BulkOps) > 0
}

// queueBackfill asks the sync runtime to backfill one domain of one store.
// restart also resets a backfill left running to the start.
func (c *Connector) queueBackfill(ctx context.Context, storeID, concept string, restart bool) error {
	args := map[string]any{
		"connector":    ConnectorName,
		"conceptId":    generated.ConceptID(concept),
		"partitionKey": storeID,
	}
	if restart {
		args["restart"] = true
	}
	_, err := c.engine.Execute(operatorContext(ctx), "builtin "+renderCall("datasyncQueueBackfill", args))
	return err
}

// stampOrdersFrom records the day the store's mirrored orders begin, when its
// orders were just queued under a grant without read_all_orders: once, or
// anew when renew is set (a purge removed the orders it counted from).
func (c *Connector) stampOrdersFrom(ctx context.Context, store Store, renew bool) {
	if grantIncludes(store.ScopesGranted)["read_all_orders"] {
		return
	}
	storeID := store.ID
	fresh, _, err := c.storeByID(memql.ContextWithFreshRead(operatorContext(ctx)), storeID)
	if err == nil && !renew && mapString(fresh.Health, "ordersFrom") != "" {
		return
	}
	if err == nil {
		day := c.now().UTC().AddDate(0, 0, -ordersWindowDays).Format("2006-01-02")
		err = c.recordStoreHealthKey(ctx, storeID, "ordersFrom", day, nil)
	}
	if err != nil {
		c.logger.Warn("shopify: Connect could not record from when the store's orders are mirrored", "store", storeID, "error", err.Error())
	}
}

// registerConnectWebhooks is step 15: the store's subscriptions reconciled and
// the outcome recorded on its health, which the Store panel shows.
func (c *Connector) registerConnectWebhooks(ctx context.Context, store Store) {
	report, err := c.EnsureSubscriptionsForStore(ctx, store)
	if err != nil {
		c.logger.Warn("shopify: Connect could not read the store's webhook subscriptions", "store", store.ID)
		report.Failed = append(report.Failed, "subscriptions: the store's webhook subscriptions could not be read")
	}
	if err := c.recordSubscriptionHealth(ctx, store, report); err != nil {
		c.logger.Warn("shopify: Connect could not record the store's subscription health", "store", store.ID, "error", err.Error())
	}
}

// storeByID reads one store row by id, directly, as whoever ctx names.
func (c *Connector) storeByID(ctx context.Context, storeID string) (Store, bool, error) {
	res, err := c.engine.Execute(ctx, renderCall("storeById", map[string]any{"storeId": storeID}))
	if err != nil {
		return Store{}, false, err
	}
	if rows := memql.MaterializeRows(res); len(rows) > 0 {
		s, ok := storeFromRow(rows[0])
		return s, ok, nil
	}
	return Store{}, false, nil
}

// shopPlan is the shop's plan name, or "" when Shopify would not say: a label
// the store row shows, never a reason to refuse a connection.
func (c *Connector) shopPlan(ctx context.Context, shop, storeID, token string) (string, *bool) {
	resp, err := c.admin.Do(ctx, Store{ID: storeID, Domain: shop, APIVersion: generated.APIVersion}, token, shopPlanQuery, "ShopifyConnectPlan", nil)
	var out struct {
		Shop struct {
			Plan struct {
				PublicDisplayName  string `json:"publicDisplayName"`
				PartnerDevelopment *bool  `json:"partnerDevelopment"`
			} `json:"plan"`
		} `json:"shop"`
	}
	if err == nil {
		err = resp.DecodeInto(&out)
	}
	if err != nil {
		c.logger.Info("shopify: Connect could not read the shop's plan; the store keeps the one it had", "store", storeID)
		return "", nil
	}
	return strings.TrimSpace(out.Shop.Plan.PublicDisplayName), out.Shop.Plan.PartnerDevelopment
}

// clearPendingApp overwrites the pending pair with blanks at their own rows --
// component/identity/store_githubapp.go's removal, secret first so the pair
// stops reading as saved at the first statement. A failure is logged: the next
// Begin then asks Shopify to approve the app it just approved.
//
// Only the pair that was APPROVED is cleared: one that no longer names the
// state's client id and the promoted secret is a Save made since, which waits
// for its own approval rather than being wiped as though it had one.
func (c *Connector) clearPendingApp(ctx context.Context, storeID, clientID, clientSecret, person string) {
	release, err := c.acquireConnectApp(ctx, storeID)
	if err != nil {
		c.logger.Warn("shopify: pending app clear could not acquire its lock", "store", storeID)
		return
	}
	defer release()
	if !c.pendingIs(ctx, storeID, clientID, clientSecret) {
		c.logger.Info("shopify: Connect kept the store and left a newer pending app for its own approval", "store", storeID)
		return
	}
	secretName := storeSecretName(storeID, suffixPendingClientSecret)
	idName := storeSecretName(storeID, suffixPendingClientID)
	secretRow, err := namedRowID(ctx, c.engine, conceptGlobalSecret, secretName, secretRowID(secretName))
	if err == nil {
		_, err = c.engine.Execute(ctx, renderCall("setGlobalSecret", map[string]any{
			"id": secretRow, "name": secretName, "encryptedValue": "", "fingerprint": "", "kind": "vendor_api_key",
			"description": connectClearedDescription, "addedBy": person, "active": false,
		}))
	}
	var varRow string
	if err == nil {
		varRow, err = namedRowID(ctx, c.engine, conceptGlobalVariable, idName, variableRowID(idName))
	}
	if err == nil {
		_, err = c.engine.Execute(ctx, renderCall("setGlobalVariable", map[string]any{
			"id": varRow, "name": idName, "value": "", "description": connectClearedDescription, "active": false,
		}))
	}
	if err != nil {
		c.logger.Warn("shopify: Connect kept the store and could not clear the pending app", "store", storeID, "error", err.Error())
	}
}

// pendingIs reports whether the pending pair still names clientID and
// clientSecret. The secrets are compared as SHA-256 digests in constant time;
// neither value is logged. Any read that fails is a no, which keeps the pair.
func (c *Connector) pendingIs(ctx context.Context, storeID, clientID, clientSecret string) bool {
	id, err := c.pendingClientID(ctx, storeID)
	if err != nil || id == "" || id != clientID {
		return false
	}
	current, err := c.stores.Secret(ctx, storeSecretName(storeID, suffixPendingClientSecret))
	if err != nil || current == "" {
		return false
	}
	have, want := sha256.Sum256([]byte(current)), sha256.Sum256([]byte(clientSecret))
	return subtle.ConstantTimeCompare(have[:], want[:]) == 1
}

// markReconnected is step 12b: the store's disconnection cleared, and the
// reinstall audited with what it cleared. A purge left the store paused with
// nothing mirrored, so a purged store goes back to configured; a store that was
// only uninstalled keeps the status an operator gave it.
func (c *Connector) markReconnected(ctx, opCtx context.Context, storeID string, prior Store, person string) error {
	args := map[string]any{"storeId": storeID}
	if status := reconnectedStatus(prior); status != "" {
		args["status"] = status
	}
	if _, err := c.engine.Execute(opCtx, renderCall("markStoreReconnected", args)); err != nil {
		return err
	}
	// The delivery that carried the uninstall is deleted now that the store
	// is connected again: the same notice after another uninstall must be a
	// new delivery (compliance.go, forgetUninstallDelivery).
	c.forgetUninstallDelivery(ctx, prior)
	at := c.now().UTC()
	detail := map[string]any{"shopDomain": prior.Domain}
	if prior.UninstalledAt != "" {
		detail["uninstalledAt"] = prior.UninstalledAt
	}
	if prior.RedactedAt != "" {
		detail["redactedAt"] = prior.RedactedAt
	}
	call := renderCall("createAuditEvent", map[string]any{
		"eventId":     "aud" + MirrorRowID(storeID, "shopify_store_reinstalled\x00"+person+"\x00"+at.Format(time.RFC3339Nano)),
		"occurredAt":  at.Format(time.RFC3339),
		"category":    "configuration",
		"action":      "shopify_store_reinstalled",
		"actorUserId": person,
		"targetType":  "shopifyStore",
		"targetId":    storeID,
		"detail":      detail,
		"outcome":     "success",
	})
	if _, err := c.engine.Execute(operatorContext(ctx), call); err != nil {
		// Loud, and it does not undo the reinstall, for auditConnect's reason.
		c.logger.Error("shopify: could not write a reinstall audit event", "store", storeID, "error", err)
	}
	c.stores.Invalidate()
	return nil
}

// reconnectedStatus is the status a verified reinstall gives the store, or ""
// when it keeps the one it had: a purge left the store paused with nothing
// mirrored, and its reinstall starts it again, configured. A store that was
// only uninstalled keeps its status, which is what a reinstall returns to.
// markReconnected writes it, and writeConnect's shop read judges the store by
// it, so the two cannot disagree.
func reconnectedStatus(prior Store) string {
	if prior.RedactedAt != "" {
		return StatusConfigured
	}
	return ""
}

// storefrontTokenUsable is step 13's question about a token a reconnect would
// keep: can it still serve the store's storefronts? No when the reference names
// a secret the edge will not publish (only the store's own Storefront token
// name is published, memql#5626), when the sealed value cannot be read, or when
// the store REFUSES it. A check that fails any other way -- a timeout, a 5xx --
// says nothing about the token, so the token is kept rather than a mint spent.
// The token is sent in a header and never logged.
func (c *Connector) storefrontTokenUsable(ctx context.Context, storeID, shop string, prior Store, ref string) bool {
	if ref != storeSecretName(storeID, suffixStorefrontToken) {
		return false
	}
	token, err := c.stores.Secret(ctx, ref)
	if err != nil || strings.TrimSpace(token) == "" {
		return false
	}
	endpoint := c.storefrontEndpoint
	if endpoint == nil {
		endpoint = StorefrontEndpoint
	}
	store := storeWithVersion(prior)
	if store.Domain == "" {
		store.Domain = shop
	}
	url, err := endpoint(store.Domain, store.APIVersion)
	if err != nil {
		return true
	}
	var out struct {
		Shop struct {
			Name string `json:"name"`
		} `json:"shop"`
	}
	var refused storefrontRefusal
	return !errors.As(storefrontCall(ctx, url, token, `{ shop { name } }`, nil, &out), &refused)
}

// storefrontKeyLacks is whether the store's Storefront key may lack a
// Storefront scope the grant holds -- sellingPlansScope, for a store whose key
// was minted before it was asked for and whose staff have now approved it.
// Shopify documents that a Storefront token "inherits all of the unauthenticated
// access scopes from the app that creates it" (S19 in
// shopify-connection-investigation.md) and nothing that says a token minted
// earlier gains a scope approved later, so step 13 mints rather than relying on
// the kept key to have changed.
//
// What the key carries is the store's record of the scopes it was minted under
// (storefrontKeyScopesKey). A key with no record -- every key minted before
// the record existed, a pasted key (handleStorefrontTokenSet drops the record)
// or one an operator seeded -- is taken to carry unrecordedKeyScopes, so a
// grant holding the selling plans replaces it once.
func storefrontKeyLacks(prior Store, granted []string) bool {
	carried := unrecordedKeyScopes
	if recorded, ok := prior.Health[storefrontKeyScopesKey].([]any); ok {
		carried = stringsOf(recorded)
	}
	have := grantIncludes(carried)
	for _, s := range storefrontScopesIn(granted) {
		if !have[s] {
			return true
		}
	}
	return false
}

// storefrontScopesIn is the Storefront scopes a grant holds, in
// StorefrontScopes' order: what a key minted under it carries.
func storefrontScopesIn(granted []string) []string {
	have := grantIncludes(granted)
	var out []string
	for _, s := range StorefrontScopes {
		if have[s] {
			out = append(out, s)
		}
	}
	return out
}

// storefrontKeyScopesKey is the store health key that records the Storefront
// scopes of the key Connect last minted for the store, written once the store
// points at it. Health, not a field of the store concept: an older engine
// refuses to update a row carrying a field its schema does not declare, and
// health is an open object every release reads.
const storefrontKeyScopesKey = "storefrontTokenScopes"

// unrecordedKeyScopes is what a key with no record is taken to carry: the four
// Storefront scopes Connect asked for before keys were recorded (December
// 2026). Never add to it; a scope added to StorefrontScopes is what a key
// with no record must be minted again to carry.
var unrecordedKeyScopes = []string{
	"unauthenticated_read_product_listings",
	"unauthenticated_read_checkouts",
	"unauthenticated_write_checkouts",
	"unauthenticated_read_customers",
}

// mintStorefrontToken is step 13: mint, seal, and point the store at it
// straight away. The token is never logged; a failure after the mint is, because
// that token now counts toward the shop's cap and only Shopify can delete it.
func (c *Connector) mintStorefrontToken(ctx context.Context, storeID, shop, adminToken, person string) (string, bool) {
	resp, err := c.admin.Do(ctx, Store{ID: storeID, Domain: shop, APIVersion: generated.APIVersion}, adminToken,
		storefrontTokenCreateMutation, "ShopifyStorefrontTokenCreate", map[string]any{"input": map[string]any{"title": storefrontTokenTitle}})
	if err == nil {
		err = userErrorsFrom(resp, "storefrontAccessTokenCreate")
	}
	var out struct {
		Create struct {
			Token struct {
				AccessToken string `json:"accessToken"`
			} `json:"storefrontAccessToken"`
		} `json:"storefrontAccessTokenCreate"`
	}
	if err == nil {
		err = resp.DecodeInto(&out)
	}
	minted := strings.TrimSpace(out.Create.Token.AccessToken)
	if err != nil || minted == "" {
		// Shopify's own sentence is part of a response body, so it stays out.
		c.logger.Warn("shopify: Connect could not mint a Storefront token; the Admin connection is kept and Connect again retries only the mint", "store", storeID)
		return "", false
	}
	ref, err := seedSecret(ctx, c.engine, storeSecretName(storeID, suffixStorefrontToken), minted, connectMintDescription, person)
	if err == nil {
		err = c.setStorefrontTokenRef(ctx, storeID, ref)
	}
	if err != nil {
		c.logger.Error("shopify: Connect minted a Storefront token and could not keep it; it counts toward the shop's limit of 100 until it is deleted in Shopify",
			"store", storeID, "error", err.Error())
		return "", false
	}
	return ref, true
}

// attachStore is step 14: the site's serving binding names the store, written
// under the PERSON (step 8's subject) so the capability gate and the binding
// guards judge them. A binding already naming the store is left alone; the
// site's status is never touched, so a draft stays a draft.
func (c *Connector) attachStore(ctx, opCtx context.Context, state *componentIdentity.GithubConnectStateRow, storeID, role string) bool {
	if res, err := c.engine.Execute(opCtx, renderCall("siteById", map[string]any{"siteId": state.SiteID})); err == nil {
		if rows := memql.MaterializeRows(res); len(rows) > 0 {
			binding, _ := rowValue(rows[0], "binding").(map[string]any)
			if memql.BareShortId(mapString(binding, "storeId")) == storeID {
				return true
			}
		}
	}
	call := renderCall("updateSiteStoreBinding", map[string]any{"siteId": state.SiteID, "storeId": storeID})
	if _, err := c.engine.Execute(personContext(ctx, state.UserId, role), call); err != nil {
		c.logger.Warn("shopify: Connect kept the store and the storefront refused the attach", "store", storeID, "site", state.SiteID, "error", err.Error())
		return false
	}
	return true
}

// stampGrantRecorded records on the store's health when this connect recorded
// its grant (grantRecordedKey), before the refused domains are retried: a
// domain the runtime retried has no attempt on record while it waits for its
// check, and the verdict measures its lateness from this moment. A failure is
// logged; the verdict then judges such a domain by its last clean sweep, as it
// did before the key existed.
func (c *Connector) stampGrantRecorded(ctx context.Context, storeID string, at time.Time) {
	if err := c.recordStoreHealthKey(ctx, storeID, grantRecordedKey, at.UTC().Format(time.RFC3339), nil); err != nil {
		c.logger.Warn("shopify: Connect could not record when the store's grant was recorded", "store", storeID, "error", err.Error())
	}
}

// retryRefusedDomains is step 12c's second half (ledger ruling 17): every
// domain of the connection whose scopes the grant now recorded holds is
// offered a fresh try, through the sync runtime's builtin, under
// operatorContext. The runtime decides on the domain's row whether it stands
// refused as not granted and, only then, queues its backfill or clears the
// refusal and makes it due for the next pass of the periodic check; any other
// row it leaves as it is. So an owner who has just approved is not told to
// approve again until the refused domains' next sweeps, and a domain the
// origin refuses again reads refused again. This integration reads no domain
// row to decide and writes none. A retry that fails is logged and the rest
// still run; the domain then keeps its refusal until its next sweep.
func (c *Connector) retryRefusedDomains(ctx context.Context, store Store) {
	for _, id := range verdictDomains(store) {
		if len(scopesMissingFor(store, generated.Types[generated.ConceptFromID(id)])) > 0 {
			continue
		}
		_, err := c.engine.Execute(operatorContext(ctx), "builtin "+renderCall("datasyncRetryRefused", map[string]any{
			"connector":    ConnectorName,
			"conceptId":    id,
			"partitionKey": store.ID,
		}))
		if err != nil {
			c.logger.Warn("shopify: Connect could not ask for a refused domain to be tried again; it is tried at its next sweep", "store", store.ID, "concept", id, "error", err.Error())
		}
	}
}

// RetryableRefusal says, for the sync runtime's retry of a refused domain
// (datasyncRetryRefused), whether a not-granted refusal recorded on a domain's
// row is one a wider grant can answer. Shopify's protected-customer-data
// refusal is not: it is data_not_declared's, and a grant does not change it.
// Every other not-granted refusal names a scope, the store's or the origin's.
func (c *Connector) RetryableRefusal(_ string, lastError string) bool {
	return !protectedDataRefusal(lastError)
}

// BackfillsDomain says whether a domain's past is read by a bulk backfill,
// which is then what the runtime's retry queues.
func (c *Connector) BackfillsDomain(conceptID string) bool {
	return bulkDomain(generated.Types[generated.ConceptFromID(conceptID)])
}
