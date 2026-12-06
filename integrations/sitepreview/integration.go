package sitepreview

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/frontdoor"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// integration.go -- the three DSL-callable capabilities:
//
//	integration.sitePreview.open       mint a grant  (dsl builtin sitePreviewOpen)
//	integration.sitePreview.readiness  what is legal (dsl builtin sitePreviewReadiness)
//	integration.sitePreview.probe      run the three observations (dsl builtin sitePreviewProbe)
//
// # Why `readiness` exists at all
//
// Issue memql#5546 asks that an act which is not legal be ABSENT in the OS
// rather than drawn and disabled, and DESIGN.md rule 12 says the same thing for
// every surface in the shell. An absent control needs the refusal to be
// knowable BEFORE the click, and no amount of client-side reasoning can know it:
// whether the bound store is readable is decided under the caller on the server. So the engine answers the question, in the same words the guard
// would refuse in -- literally the same function, component/sitepreview.
//
// # What it deliberately does not do
//
// It does not decide anything. Every act it describes is still refused by the
// Go guard in component/memql if it is attempted anyway, because a check only
// one caller runs is not a check (integrations/customdomain's handleAdd note
// gives the same reasoning for the same shape of split). This is a READ of what
// the guard would say.

// resultConcept is the synthetic MemoryNode concept these capabilities return:
// an in-flight integration result, never persisted.
const resultConcept = "integration:sitePreview:result"

// Integration exposes the preview capabilities.
type Integration struct {
	store  *GraphStore
	engine Engine
	cfg    Config
	logger *slog.Logger
	// orders is the cheap path behind the fourth observation: the set of
	// stores with a preview open, refreshed on a TTL, so the automation that
	// fires on every mirrored order costs a map lookup rather than a query.
	// See order.go.
	orders *openPreviewStores
}

// NewIntegration builds the integration over an engine.
func NewIntegration(engine Engine, cfg Config, logger *slog.Logger) *Integration {
	return &Integration{store: NewGraphStore(engine), engine: engine, cfg: cfg, logger: logger, orders: newOpenPreviewStores()}
}

// IntegrationName implements memql.IntegrationProvider.
func (i *Integration) IntegrationName() string { return "sitePreview" }

// Capabilities implements memql.IntegrationProvider.
func (i *Integration) Capabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{Name: "authorizeBrowser", Description: "Authorize this browser for a sandbox through the owning account.", Handler: i.authorizeBrowser,
			ArgsSchema: map[string]string{"siteId": "string", "hostname": "string", "challenge": "string"}},
		{
			Name: "open",
			Description: "Open private storefront Testing on its separate hostname, or a non-storefront candidate preview. " +
				"Returns the URL once; the token is never readable again.",
			Handler:    i.handleOpen,
			ArgsSchema: map[string]string{"siteId": "string (required) -- the deployable to preview."},
		},
		{
			Name: "readiness",
			Description: "What is legal for a deployable right now: whether it may be previewed, promoted and taken live, " +
				"and the typed refusal with its remedy for each that is not.",
			Handler:    i.handleReadiness,
			ArgsSchema: map[string]string{"siteId": "string (required) -- the deployable to ask about."},
		},
		{
			Name: "noteOrder",
			Description: "Record that an order reached the mirror under a store a preview is open against -- the fourth and only passive observation. " +
				"Answers a count; an order on a store nobody is previewing records nothing and is not a failure.",
			Handler: i.handleNoteOrder,
			ArgsSchema: map[string]string{
				"storeId": "string (required) -- the v1:shopify:store the order was mirrored under.",
				"orderId": "string (optional) -- the mirrored order, for the observation's detail.",
			},
		},
		{
			Name: "probe",
			Description: "Run the three things the engine can observe of a preview against the store the " +
				"preview binding names, and record each on the grant.",
			Handler:    i.handleProbe,
			ArgsSchema: map[string]string{"grantId": "string (required) -- the preview to record the observations on."},
		},
	}
}

// handleOpen mints a grant.
//
// EVERY GATE RUNS BEFORE THE TOKEN IS MINTED, in the order a person would ask
// them: is there a deployable I can see, is it one this applies to, is there
// something to preview, and is there a safe store to preview it against. A
// refusal at any of them has written nothing and minted nothing.
//
// THE SITE AND STORE READS RUN UNDER THE CALLER, which is what makes them
// authorization rather than lookup -- see store.go's file note.
func (i *Integration) handleOpen(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return i.open(ctx, args, "", "")
}

func (i *Integration) sandboxMember(ctx context.Context, siteID string) bool {
	user, err := auth.RequirePersonSession(ctx)
	checker, ok := i.engine.(interface {
		SiteSandboxMember(context.Context, string, string) bool
	})
	return err == nil && auth.RoleIsOwnSession(ctx) && ok && checker.SiteSandboxMember(ctx, siteID, user)
}

func (i *Integration) authorizeBrowser(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !i.sandboxMember(ctx, asString(args["siteId"])) {
		return nil, fmt.Errorf("You are not authorized to view this sandbox.")
	}
	host, challenge := asString(args["hostname"]), asString(args["challenge"])
	if host == "" || len(challenge) != 64 {
		return nil, fmt.Errorf("Invalid sandbox sign-in request.")
	}
	return i.open(ctx, args, host, challenge)
}

func (i *Integration) open(ctx context.Context, args map[string]any, requestedHost, challenge string) ([]memorynodes.MemoryNode, error) {
	siteID := strings.TrimSpace(asString(args["siteId"]))
	if siteID == "" {
		return nil, fmt.Errorf("sitePreviewOpen: siteId is required")
	}

	read := ctx
	if challenge != "" {
		// Membership was checked against the current site before reading its
		// deployment and store configuration. The grant itself is written as the person.
		read = sandboxConfigurationContext(ctx)
	}
	site, ok, err := i.store.SiteByID(read, siteID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("sitePreviewOpen: no deployable %q is readable by this caller", siteID)
	}
	if site.SystemOwned {
		return nil, fmt.Errorf(
			"sitePreviewOpen: %q is the surface this cluster is managed through and is exempt from the preview axis, as it is from the status and settings axes",
			site.Hostname)
	}
	storefront := site.Kind == storefrontKind
	version := site.sandboxVersion()
	hostname, _, err := i.store.destinationHostsFor(read, site, requestedHost)
	if err != nil {
		return nil, err
	}
	if requestedHost != "" && requestedHost != hostname {
		return nil, fmt.Errorf("This hostname does not belong to the sandbox.")
	}
	if !frontdoor.WebSandboxKind(site.Kind) {
		return nil, fmt.Errorf("this deployable does not serve a website")
	}
	if strings.TrimSpace(version) == "" || hostname == "" {
		return nil, fmt.Errorf("sitePreviewOpen: publish a build with a valid website address before opening it")
	}
	if site.Status != "live" && site.Status != "draft" {
		return nil, fmt.Errorf("sitePreviewOpen: this website is %s; restore it before opening Testing", site.Status)
	}

	preview, err := i.boundStore(read, site.PreviewStoreID)
	if err != nil {
		return nil, err
	}
	if refusal := memql.SitePreviewBindingRefusal(storefront, preview); !refusal.Empty() {
		return nil, fmt.Errorf("sitePreviewOpen: %s %s", refusal.Message, refusal.Remedy)
	}

	actor := memql.BareShortId(strings.TrimSpace(callerUserID(ctx)))
	if actor == "" {
		return nil, fmt.Errorf("sitePreviewOpen: a preview belongs to the person who opened it, and this call resolves to no user")
	}

	token, digest, err := memql.MintPreviewToken()
	if err != nil {
		return nil, err
	}
	entryURL := "https://" + hostname + "/"
	if challenge != "" {
		digest = memql.SandboxGrantDigest(hostname, site.ID, challenge, token)
		if digest == "" {
			return nil, fmt.Errorf("Invalid sandbox sign-in request.")
		}
		entryURL = PreviewEnterURL(hostname, token)
	}
	now := time.Now().UTC()
	grant := Grant{
		ID:             id.NewShortId(),
		SiteID:         site.ID,
		OwnerUserID:    actor,
		CandidateRef:   version,
		PreviewStoreID: site.PreviewStoreID,
		IssuedAt:       now,
		ExpiresAt:      now.Add(memql.ClampPreviewGrantTTL(i.cfg.GrantTTL)),
	}
	if challenge != "" {
		claims, _ := auth.ClaimsFromContext(ctx)
		grant.IdentitySessionID, _ = claims["sid"].(string)
		if grant.IdentitySessionID == "" {
			return nil, fmt.Errorf("You are not authorized to view this sandbox.")
		}
		if epoch := claims["revocation_epoch"]; epoch != nil {
			grant.IdentityEpoch, err = strconv.ParseInt(fmt.Sprint(epoch), 10, 64)
			if err != nil || grant.IdentityEpoch < 0 {
				return nil, fmt.Errorf("Invalid sign-in session.")
			}
		}
	}
	if err := i.store.CreateGrant(ctx, grant, digest); err != nil {
		return nil, err
	}

	return i.node("open:"+grant.ID, map[string]any{
		"grantId":        grant.ID,
		"siteId":         grant.SiteID,
		"hostname":       hostname,
		"candidateRef":   grant.CandidateRef,
		"previewStoreId": grant.PreviewStoreID,
		// The domain is named only when the caller could read the store. See
		// boundStore: naming it otherwise would hand a site owner a fact about
		// a cluster-owner-tier row.
		"previewStoreDomain": preview.Domain,
		"expiresAt":          grant.ExpiresAt.Format(time.RFC3339),
		"ttlMinutes":         int(memql.ClampPreviewGrantTTL(i.cfg.GrantTTL) / time.Minute),
		// THE ONE TIME THE TOKEN IS READABLE. It is in this reply and in the
		// operator's browser, and nowhere else ever again.
		"url": entryURL,
	})
}

// handleReadiness answers what is legal, in the guard's own words.
func (i *Integration) handleReadiness(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	siteID := strings.TrimSpace(asString(args["siteId"]))
	if siteID == "" {
		return nil, fmt.Errorf("sitePreviewReadiness: siteId is required")
	}
	site, ok, err := i.store.SiteByID(ctx, siteID)
	if err != nil {
		return nil, err
	}
	member := i.sandboxMember(ctx, siteID)
	if !ok {
		unavailable := fmt.Errorf("sitePreviewReadiness: no deployable %q is readable by this caller", siteID)
		if !member {
			return nil, unavailable
		}
		// Visiting a website does not grant access to its deployment or store records.
		// A member who can only visit receives the address and its availability.
		read := sandboxConfigurationContext(ctx)
		site, found, err := i.store.SiteByID(read, siteID)
		if err != nil {
			return nil, err
		}
		if !found || !frontdoor.WebSandboxKind(site.Kind) || site.SystemOwned {
			return nil, unavailable
		}
		host, _, err := i.store.destinationHosts(read, site)
		if err != nil {
			return nil, err
		}
		store, err := i.boundStore(read, site.PreviewStoreID)
		if err != nil {
			return nil, err
		}
		url := ""
		if host != "" {
			url = "https://" + host + "/"
		}
		// sandboxCalls is admissible here too: it describes the address this
		// reply already gives the member, who sees the same answer by visiting.
		return i.node("visit:"+site.ID, withSandboxCalls(site, url, map[string]any{
			"siteId":          site.ID,
			"testingUrl":      url,
			"sandboxMember":   true,
			"visitOnly":       true,
			"canVisitSandbox": site.sandboxAvailable(host) && memql.SitePreviewBindingRefusal(site.Kind == storefrontKind, store).Empty(),
		}))
	}

	storefront := site.Kind == storefrontKind
	// THE SERVING STORE IS JUDGED AS THE GUARD JUDGES IT: from the
	// deployment's read, so a caller who may go live but not read the store
	// is told what the guard would tell them. Only what the answer DISCLOSES
	// -- the domain, and whether the caller can read the store at all -- comes
	// from the caller's own read.
	serving, err := memql.BoundStoreAsDeployment(ctx, i.engine.Execute, site.StoreID)
	if err != nil {
		return nil, err
	}
	seen, err := i.boundStore(ctx, site.StoreID)
	if err != nil {
		return nil, err
	}
	serving.Domain = seen.Domain
	preview, err := i.boundStore(ctx, site.PreviewStoreID)
	if err != nil {
		return nil, err
	}

	testingURL, productionURL := "", ""
	if frontdoor.WebSandboxKind(site.Kind) {
		host, public, err := i.store.destinationHosts(ctx, site)
		if err != nil {
			return nil, err
		}
		if public != "" {
			productionURL = "https://" + public + "/"
		}
		if host != "" {
			testingURL = "https://" + host + "/"
		}
	}

	goLive := memql.SiteGoLiveRefusal(storefront, serving)
	previewRefusal := memql.SitePreviewBindingRefusal(storefront, preview)
	promotion := memql.SitePromotionRefusal(site.CandidateRef, "")

	// PROMOTION IS REFUSED BY EITHER, and the order is the one an operator
	// would fix them in: there being nothing to promote is a simpler problem
	// than being bound to the wrong store, so it is reported first.
	promote := promotion
	if promote.Empty() {
		promote = goLive
	}
	// A SYSTEM-OWNED SITE IS EXEMPT FROM THE WHOLE AXIS, and saying so here is
	// what keeps the OS from drawing a preview panel on the console somebody is
	// reading it in.
	if site.SystemOwned {
		exempt := memql.PreviewRefusal{
			Code:    memql.PreviewRefusalSystemOwned,
			Message: "this is the surface the cluster is managed through, and it is exempt from the preview axis as it is from the status and settings axes.",
			Remedy:  "Nothing -- the platform's own site is deployed with the image.",
		}
		goLive, previewRefusal, promote = exempt, exempt, exempt
	}

	available := site.sandboxAvailable(testingURL)
	member = member && testingURL != ""
	canVisit := available && member && previewRefusal.Empty()
	if available && member && !previewRefusal.Empty() && !preview.Readable {
		// Membership authorizes the sandbox even when its store is managed by
		// someone else. Test the same binding the browser admission will use.
		configured, err := i.boundStore(sandboxConfigurationContext(ctx), site.PreviewStoreID)
		if err != nil {
			return nil, err
		}
		canVisit = memql.SitePreviewBindingRefusal(storefront, configured).Empty()
	}
	return i.node("readiness:"+site.ID, withSandboxCalls(site, testingURL, map[string]any{
		"siteId":             site.ID,
		"hostname":           site.Hostname,
		"kind":               site.Kind,
		"status":             site.Status,
		"storefront":         storefront,
		"bundleRef":          site.BundleRef,
		"candidateRef":       site.CandidateRef,
		"hasCandidate":       site.HasCandidate(),
		"storeId":            site.StoreID,
		"storeDomain":        serving.Domain,
		"storeReadable":      seen.Readable,
		"storeIsDevelopment": serving.Readable && serving.IsDevelopment,
		// WHETHER THE EDGE WILL SERVE EACH STORE'S STOREFRONT TOKEN
		// (memql#5626): the store names its OWN token, the one secret the edge
		// publishes. This, rather than a non-empty reference, is "connected";
		// the console reads it here and keeps no copy of the naming rule.
		"storeHasStorefrontToken":        serving.Readable && serving.HasStorefrontToken,
		"previewStoreId":                 site.PreviewStoreID,
		"previewStoreDomain":             preview.Domain,
		"previewStoreHasStorefrontToken": preview.Readable && preview.HasStorefrontToken,
		"testingUrl":                     testingURL, "productionUrl": productionURL,
		"canPreview":      available && previewRefusal.Empty(),
		"sandboxMember":   member,
		"canVisitSandbox": canVisit,
		"canPromote":      frontdoor.WebSandboxKind(site.Kind) && site.CandidateRef != site.BundleRef && promote.Empty(),
		"canGoLive":       goLive.Empty(),
		"previewRefusal":  refusalPayload(previewRefusal),
		"promoteRefusal":  refusalPayload(promote),
		"goLiveRefusal":   refusalPayload(goLive),
	}))
}

// withSandboxCalls adds `sandboxCalls`: whether the deployable's sandbox
// address opens calls.
//
// WHY THE ENGINE SAYS IT. On a sandbox address the edge asks
// Destinations.Runtime(site, sandbox=true) (component/edge/calls.go), which
// names a runtime only for the one website MEMQL_CALLS_DESTINATIONS maps. Every
// other website's sandbox answers its calls routes 404, deliberately, because a
// sandbox must never borrow production's sessions or wallet. Nothing the OS
// reads carries that mapping, so only the engine can tell a tester before the
// 404 does. calls.md requires the same mapping on the edge and on the nodes that
// run Calls, and this reply is answered on one of those (the bff), so the same
// function here gives the edge's answer. A mapping the edge refuses refuses
// every call, so it reads as false.
//
// ABSENT, NOT FALSE, when the calls switch is off or there is no sandbox
// address: there is nothing about calls to say then.
//
// LIMIT: it says whether the sandbox is routed to a runtime, not whether that
// runtime is set up as calls.md requires (same owner and account, calls on); a
// misconfigured runtime still answers 404 behind a true here.
//
// Tests: sandbox_calls_db_test.go.
func withSandboxCalls(site Site, sandboxURL string, reply map[string]any) map[string]any {
	if site.Calls && sandboxURL != "" {
		destinations, err := calls.InstalledDestinations()
		reply["sandboxCalls"] = err == nil && destinations.Runtime(site.ID, true) != ""
	}
	return reply
}

// boundStore resolves one side's store UNDER THE CALLER and folds the three
// states the rules need into one value.
//
// AN EMPTY ID IS NOT A FAILED READ. `Readable` stays false and `ID` stays
// empty, which is how the rules tell "nothing is bound" from "something is
// bound and I cannot see it" -- and those get different answers in both
// directions of the guard.
func (i *Integration) boundStore(ctx context.Context, storeID string) (memql.PreviewBoundStore, error) {
	storeID = strings.TrimSpace(storeID)
	if storeID == "" {
		return memql.PreviewBoundStore{}, nil
	}
	store, ok, err := i.store.StoreByID(ctx, storeID)
	if err != nil {
		return memql.PreviewBoundStore{}, err
	}
	if !ok {
		return memql.PreviewBoundStore{ID: storeID}, nil
	}
	return memql.PreviewBoundStore{
		ID:                 store.ID,
		Readable:           true,
		IsDevelopment:      store.IsDevelopment,
		Domain:             store.Domain,
		HasStorefrontToken: memql.NamesItsOwnStorefrontToken(store.ID, store.StorefrontTokenRef),
	}, nil
}

func refusalPayload(r memql.PreviewRefusal) map[string]any {
	return map[string]any{"code": r.Code, "message": r.Message, "remedy": r.Remedy}
}

// storefrontKind is the one site kind that carries a store binding. Spelled the
// same here as in component/edge and component/memql; it is the concept's own
// enum value.
const storefrontKind = "shopify_storefront"

func (i *Integration) node(suffix string, payload map[string]any) ([]memorynodes.MemoryNode, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("sitepreview: marshal result: %w", err)
	}
	return []memorynodes.MemoryNode{{
		ID:        "sitePreview:" + suffix,
		Concept:   resultConcept,
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   raw,
	}}, nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
