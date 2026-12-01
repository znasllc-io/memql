package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/releasewire"
)

// Declares which HTTP routes may be reachable without authentication, and on
// what grounds (znasllc-io/memql#2939).
//
// On a verifier-consuming node, public is opt-in: the verifier middleware is
// installed with PublicPaths() and a route is unauthenticated only because
// someone put it on that list. On a binary with no verifier middleware -- the
// identity binary, and any node running MEMQL_IDENTITY_ENABLED=false -- that
// middleware is not configured differently, it is skipped entirely. PublicPaths
// is then never consulted, so public stops being a declared list and becomes
// the default, with no opt-out.
//
// That is how POST /automations/{name}/trigger and POST /automations/resume came
// to be unauthenticated on identity (#2937, #2908). Both now carry their own
// owner-or-admin checks (#2938), so the live exposure is closed. The defect this
// file addresses is the one that outlives them: the NEXT route registered in
// HandlerWithOptions is unauthenticated on those binaries by default, and its
// author has no reason to notice.
//
// The rule enforced at boot is that every route the contract registers must be
// accounted for by exactly one of two declarations:
//
//   - PublicPaths()            -- genuinely public on EVERY node.
//   - HandlerAuthorizedPaths() -- not public, but authorizes internally, so it
//     is safe where no middleware runs ahead of it.
//
// A new route belongs to one of those or the node refuses to boot. The point is
// not that the boot check authenticates anything new -- it does not -- but that
// leaving a route unauthenticated becomes an explicit, reviewable act instead of
// an omission.

// HandlerAuthorizedPaths returns routes that are NOT public but perform their
// own authorization inside the handler, and may therefore be registered on a
// binary that installs no auth middleware.
//
// These deliberately do NOT go in PublicPaths(): that list is consulted by the
// verifier middleware on every verifier-consuming node, so adding them there
// would make them unauthenticated everywhere -- the exact opposite of the fix.
//
// A route qualifies here only if it fails CLOSED with no credentials. Both
// entries below check for an owner-or-admin actor and reject when the request
// carries no claims at all, so the unauthenticated tier is rejected rather than
// admitted (#2908, #2938). "The handler looks at the actor" is not sufficient;
// it has to reject when there is no actor.
func HandlerAuthorizedPaths() []string {
	paths := []string{
		// POST /automations/{name}/trigger -- registered as a prefix by
		// registerAutomationTriggerRoute; owner-or-admin enforced in the
		// handler (#2937, #2938).
		"/automations/",
		// POST /automations/resume -- owner-or-admin enforced in the handler
		// (#2908, #2938).
		"/automations/resume",
		// GET /memql/ws -- the WebSocket upgrade itself performs no auth check,
		// and it is deliberately NOT in PublicPaths(): on a verifier-consuming
		// node the middleware gates it, extracting the bearer from the WS
		// subprotocol. It is listed here because this list is consulted ONLY on
		// a binary with no verifier, and there the bridge tunnels to
		// MemqlService.Stream, whose interceptor is OperatorAware(RejectAll)
		// (app/transport.go) -- every stream without an operator credential is
		// refused, so the surface fails closed at the next hop rather than in
		// the handler.
		//
		// Recorded plainly because it is weaker than the two entries above:
		// this declares a known posture, not a claim that the upgrade
		// authenticates. If identity's gRPC chain ever stops rejecting by
		// default, this entry stops being true.
		"/memql/ws",
		// POST /memql/query -- the gRPC gateway, served from MIDDLEWARE ahead
		// of the mux (component/grpc/gateway.go, memqlgrpc.InterceptedPaths).
		// Declared as of memql#3004; before that it was a registration channel
		// nothing modelled, so it appeared in no list and failed no check.
		//
		// Same posture as /memql/ws above and recorded with the same honesty:
		// the middleware performs no auth check of its own. It forwards the
		// request's Authorization header into gRPC metadata, so on identity the
		// call lands on MemqlService.Stream behind OperatorAware(RejectAll)
		// (app/transport.go) -- a request with no operator credential is
		// refused at the next hop rather than in the handler.
		//
		// This is a known posture, not a claim that the gateway authenticates.
		// If identity's gRPC chain ever stops rejecting by default, this entry
		// stops being true -- exactly as the /memql/ws entry says of itself.
		"/memql/query",
	}
	// POST /inbound/{source} -- the inbound-delivery receiver (memql#2957).
	// Appended rather than written inline because the prefix has to agree with
	// what the mount uses, base path included, and InboundWebhookPaths() is the
	// one place that is decided.
	//
	// It qualifies under the rule above: with no credentials it fails CLOSED
	// twice over. An unlisted source is 404 (the allowlist is empty unless an
	// operator populates it), and a listed one without a matching HMAC
	// signature is 401. There is no path through the handler that reaches the
	// graph on a request that FAILS a check it was configured to make --
	// component/inbound's TestHandlerRefusesWithoutStaging asserts exactly that,
	// for every refusal branch, by checking nothing was executed.
	//
	// One qualification, and it is a real one rather than pedantry: this holds
	// for every source configured with a signature scheme. A source configured
	// SIGNATURE_SCHEME=none is a LISTED source that accepts an unsigned request
	// and stages the row -- verify() returns (false, nil) for SchemeNone, so the
	// handler proceeds. That is a deliberate per-source opt-in which fatals if
	// the scheme is unset and logs "source accepts UNVERIFIED requests" at boot,
	// so it is loud rather than silent; but it means the fail-closed property is
	// operator-configuration-dependent, not a property of the code. A
	// certification that is unqualified where a shipped configuration
	// contradicts it is worse than none.
	//
	// The credential is a per-source shared secret rather than a MemQL
	// identity, which is why this cannot be an ordinary authenticated route:
	// the caller is a third party and has no user.
	// Only Identity mounts this bounded PAT reader. It rejects missing/revoked
	// credentials before its four fixed read operations; it is not a public or
	// general query route and does not change the BFF's PAT rejection.
	paths = append(paths, InstallationReadPaths()...)
	paths = append(paths, InboundWebhookPaths()...)
	// GET+POST /unsubscribe -- authorized by the HMAC-signed token in the
	// request, never by a bearer (memql#3348). Fails closed with no
	// credentials in the only sense available to it: a request with no
	// token, or with one whose tag does not verify, renders the
	// "not valid" page and performs no write. There is no unauthenticated
	// path through the handler that reaches a mutation.
	// POST /forms/{pack}/{name} + GET /reads/{pack}/{name} -- a pack's
	// declared SHOPPER SURFACE (epic memql#5532, issue memql#5551). The
	// caller is a member of the public posting a plain HTML form on a
	// merchant's storefront, with no JavaScript and no MemQL identity, so
	// this cannot be an ordinary authenticated route.
	//
	// It qualifies under the rule above: with no credentials it fails
	// CLOSED, and "credentials" here means the edge's stamp naming a site
	// and an owner. A request without one reaches no read and no write --
	// readShopperStamp refuses before resolveSite is called, and resolveSite
	// re-reads the site row UNDER the named owner and takes it only when the
	// row's own owner is that person, so a forged owner finds no site and
	// refuses itself. There is no path through the handler
	// that reaches a mutation on a request that failed a check it was
	// configured to make.
	//
	// One qualification, and it is a real one rather than pedantry: the
	// stamp is TRUSTED because the route is classified
	// servedButNotExternallyRouted, so no front door rule reaches it and the
	// edge is the only way in. That is a property of the generated ingress
	// rather than of this code. If a rule for /forms/ is ever added, this
	// entry stops being true -- which is why TestFrontDoorPathsAreNotStale
	// and the classification map are where that change would be caught.
	paths = append(paths, ShopperSurfacePaths()...)
	// POST /access/unlock, GET /access/session, POST /access/leave, POST /access/call +
	// POST /access/guest -- a deployable's ACCESS SURFACE (design record 2026-10-29,
	// section 6, and 2026-11-08, section 6, for the guest route). The caller is a visitor
	// with a code, or a guest with none, and no MemQL identity, so this cannot be an
	// ordinary authenticated route.
	//
	// It qualifies under the rule above: with no credentials it fails CLOSED, and
	// "credentials" here means the edge's stamp and then the session's cookie. A request
	// with no stamp reaches no read and no write, and neither does one with no cookie or
	// a body that could not hold a code. Past a digest that found a row, the stamp is
	// COMPARED with the row of the site it names, read as the cluster, so a forged owner
	// gets nothing from naming somebody real. Nothing runs without a session the store
	// still honours, minted from a code an operator made, and a construct runs only once
	// the site's own owner has been shown able to read the site and its package.
	//
	// THE GUEST ROUTE NEEDS NO CODE, and it is the one place a stamped request with no
	// credential of its own costs a read: the site's guest pass, by the site's own digest.
	// It opens a session only on a pass an operator made, for one gate, with an end, so it
	// fails closed on every deployable whose operator has not let guests in.
	//
	// The same qualification as the entry above, and it is as real: the stamp is
	// trusted because the route is classified servedButNotExternallyRouted, which is a
	// property of the generated ingress rather than of this code.
	paths = append(paths, AccessSurfacePaths()...)
	// POST /calls/unlock, GET /calls/session, POST /calls/start, POST /calls/schedule, POST
	// /calls/reschedule, POST /calls/cancel, POST /calls/join, GET /calls/queue, POST
	// /calls/host + POST /calls/leave -- a deployable's CALLS SURFACE (owner-approved
	// 2026-11-17). The caller is a person joining or hosting a call, with a key, a call's link
	// or the session one of those opened, and no MemQL identity, so this cannot be an
	// ordinary authenticated route.
	//
	// It qualifies under the rule above: with no credentials it fails CLOSED, and
	// "credentials" here means the edge's stamp and then a key, a link or the session's
	// cookie. A request with no stamp reaches no read and no write, and neither does one
	// whose key, link or cookie could not have been issued. Past those, the site is read
	// again UNDER the stamped owner, the row's own owner has to equal the stamp and its calls
	// switch has to be on, so a forged owner reads nothing; and the service opens nothing
	// without a key, a link or a session it still honours, on that site and no other.
	//
	// The same qualification as the two entries above, and it is as real: the stamp is
	// trusted because the routes are classified servedButNotExternallyRouted, which is a
	// property of the generated ingress rather than of this code.
	paths = append(paths, CallsSurfacePaths()...)
	// Fixed provider signalling accepts only a verified native media admission.
	paths = append(paths, MediaSignalPaths()...)
	paths = append(paths, UnsubscribePaths()...)
	// GET /t/o/{token} + GET /t/c/{token} -- the campaign open- and
	// click-tracking endpoints (memql#4823). Authorized by the HMAC-signed
	// token in the PATH, never by a bearer, which is the same posture the
	// /unsubscribe entry above records and the reason the two are listed
	// together. Fails closed in the only sense available to a route a mail
	// client dials: a request with no token, or with one whose tag does not
	// verify, records nothing. There is no unauthenticated path through the
	// handler that reaches a mutation.
	//
	// The two shapes of "nothing" differ by endpoint on purpose, and neither
	// is a leak. The pixel ALWAYS answers the 1x1 GIF, valid signature or
	// not, because a mail client that gets a 404 renders a broken-image icon
	// in somebody's inbox -- and because an answer that varied with
	// signature validity would turn the endpoint into an oracle for probing
	// tokens. The click endpoint 302s only on a valid signature and
	// otherwise renders the plain "link not valid" page, never a 500.
	//
	// The signature is also what makes the redirect safe: the destination
	// URL is inside the signed payload rather than in a query parameter, so
	// there is no unsigned input for an open redirect to aim.
	paths = append(paths, TrackingPaths()...)
	// Recipient email pages verify a page-specific sealed capability before any
	// read or write. The token supplies identity; unsigned callers reach no rows.
	// GET is read-only and only a deliberate POST can change subscription state.
	paths = append(paths, EmailLinkPaths()...)
	paths = append(paths, AzureEmailFeedbackPaths()...)
	// POST /sites/{id}/bundles -- the atomic bundle-publish endpoint
	// (memql#3713). Appended rather than written inline for the same
	// reason as the two entries above: the prefix has to agree with what
	// the mount uses, base path included, and SitesBundlePaths() is the
	// one place that is decided -- see its doc comment (nethttp.go) for
	// what the route is and why it is HTTP at all. SiteBundleHandler
	// verifies a class="service_account" identity-issued JWT itself
	// before calling Publish -- that is what HandlerAuthorizedPaths
	// membership means here, so this deliberately does NOT go in
	// PublicPaths() (which would admit every bearer, not just a
	// service-account one) and NOT in SelfAuthenticatedPaths() either
	// (the credential IS a MemQL identity, just a narrower class of one,
	// so there is no third-party-HMAC reason to make the bearer verifier
	// step aside).
	//
	// The matching rule this entry relies on is worth being explicit
	// about, because it is EASY to reach for the wrong one by analogy to
	// /inbound/: verifier.isSelfAuthenticated's "exact match, or exactly
	// one further segment under a mount" rule governs
	// SelfAuthenticatedPaths() ONLY, and this route is not on that list.
	// surfaceDeclaredBy (below) is what actually matches
	// HandlerAuthorizedPaths() entries, and it treats a trailing-slash
	// entry as an OPEN prefix with NO depth limit -- so "/sites/" covers
	// the full two-segment "{id}/bundles" tail the same way
	// "/automations/" already covers the two-segment "{name}/trigger"
	// tail above. That distinction ends up mattering less than it might:
	// HandlerAuthorizedPaths() has NO runtime bypass effect on a
	// verifier-consuming node at all (HTTPMiddleware only ever reads
	// PublicPaths / SelfAuthenticatedPaths); this list only feeds the
	// boot-time completeness check AssertUnauthenticatedSurfaceDeclared
	// runs. So on the bff the ordinary bearer verifier still runs ahead
	// of the handler and requires SOME valid identity regardless of this
	// entry's shape; the handler's own class check is what narrows that
	// down to the service-account credential specifically, and it must
	// reject a request with no claims at all -- the same fail-closed bar
	// the two /automations/ entries above meet.
	return append(paths, SitesBundlePaths()...)
}

// SelfAuthenticatedPaths returns routes that must remain reachable on a
// verifier-consuming node because they authenticate themselves with a
// credential that is NOT a MemQL identity (memql#3062).
//
// This is the third tier, and it exists because the first two cannot express
// this route:
//
//   - PublicPaths() is consulted by the verifier middleware, but it is matched
//     with an open PREFIX walk, so "/inbound/" there would exempt anything
//     mounted beneath it later -- and it would make the route unauthenticated
//     rather than differently-authenticated.
//   - HandlerAuthorizedPaths() is consulted ONLY on a binary with no verifier,
//     so on the bff -- which installs one -- it never runs, and a third-party
//     webhook is 401'd before the handler's allowlist and HMAC execute.
//
// Membership means the bearer middleware steps aside, NOT that the route is
// unauthenticated. A route qualifies only if it fails CLOSED with no
// credentials, exactly as HandlerAuthorizedPaths() requires; the matching is
// bounded to one path segment; and it applies only to a path the mux will
// actually route to the exempting handler -- an encoded separator, or any
// spelling normalization would rewrite, is refused (see
// verifier.isSelfAuthenticated, memql#3128).
func SelfAuthenticatedPaths() []string {
	// POST /inbound/{source} -- verified by a per-source HMAC over the body.
	// Fails closed twice with no credentials: an unlisted source is 404 (the
	// allowlist is empty unless an operator populates it) and a listed one
	// without a matching signature is 401 -- for every source configured with a
	// signature scheme. A source configured SIGNATURE_SCHEME=none accepts an
	// unsigned request by design; see the qualification on
	// AssertSelfAuthenticatedRoutesFailClosed.
	//
	// GET+POST /unsubscribe -- the mail client that POSTs here holds no
	// MemQL credential and never will, so the verifier has to step aside
	// for the same reason it does for a third-party webhook. The
	// authorization is the HMAC-signed token: it is verified before any
	// row is read, and the identity the handler then impersonates comes
	// out of the signed payload rather than out of a parameter, so an
	// unsigned request cannot aim it anywhere (memql#3348).
	// GET /t/o/{token} + GET /t/c/{token} -- the campaign tracking pair
	// (memql#4823), here for exactly the reason /unsubscribe is. The mail
	// client that fetches the pixel, and the browser that follows a
	// rewritten link, hold no MemQL credential and never will, so the
	// bearer verifier has to step aside or the request is 401'd before the
	// handler's own check runs. The authorization is the HMAC-signed token:
	// it is verified before any row is read, and the delivery and campaign
	// the handler then records against come out of the signed payload
	// rather than out of a parameter, so an unsigned request cannot aim it
	// anywhere.
	//
	// The one-segment bound this tier is matched with (see
	// verifier.isSelfAuthenticated) is not incidental here -- it is what
	// the token has to be encoded to fit. TrackingPaths' own comment says
	// so, because this is the layer that would silently 401 a token
	// carrying a slash.
	paths := append(InboundWebhookPaths(), UnsubscribePaths()...)
	paths = append(paths, TrackingPaths()...)
	// Recipient email pages verify a page-specific sealed capability before any
	// read or write. The token supplies identity; unsigned callers reach no rows.
	// GET is read-only and only a deliberate POST can change subscription state.
	paths = append(paths, EmailLinkPaths()...)
	paths = append(paths, AzureEmailFeedbackPaths()...)
	paths = append(paths, AccessSelfAuthenticatedPaths()...)
	paths = append(paths, CallsSelfAuthenticatedPaths()...)
	paths = append(paths, MediaSignalPaths()...)
	return append(paths, ShopperSelfAuthenticatedPaths()...)
}

// CallsSelfAuthenticatedPaths returns the ten exact routes of the calls surface.
//
// WITHOUT THIS LIST THE SURFACE DOES NOT EXIST, for AccessSelfAuthenticatedPaths' reason: the
// bff installs a verifier ahead of its mux, a person joining a call carries no MemQL
// credential and never will, and HandlerAuthorizedPaths() is read only where no verifier
// runs, so every request from a browser would be a 401 that names nothing. The bearer
// verifier steps aside so the calls handler can check the edge's stamp, the site and the
// key, link or session itself, which is the certification the third tier asks for.
//
// EXACT ROUTES, and no prefix: anything mounted beneath /calls/ later stays protected until
// somebody decides otherwise. They come off the handler's own table, so the routes it
// answers and the routes exempted for it cannot be two lists.
func CallsSelfAuthenticatedPaths() []string {
	var paths []string
	seen := map[string]bool{}
	for _, route := range callsRoutes {
		for _, path := range pathsWithBase(route.path) {
			if !seen[path] {
				paths = append(paths, path)
				seen[path] = true
			}
		}
	}
	return paths
}

// AccessSelfAuthenticatedPaths returns the five exact routes of the access surface.
//
// WITHOUT THIS LIST THE SURFACE DOES NOT EXIST. The bff installs a verifier ahead of
// its mux and a visitor carries no MemQL credential and never will
// (app/auth_mode_edge.go), and HandlerAuthorizedPaths() is read only where no verifier
// runs, so every request from a browser would be a 401 that names nothing. The bearer
// verifier steps aside so AccessHandler can check the edge's stamp and the session
// itself, which is the certification the third tier asks for.
//
// EXACT ROUTES, as ShopperSelfAuthenticatedPaths has, and no prefix: anything mounted
// beneath /access/ later stays protected until somebody decides otherwise. They come
// off the handler's own table, so the routes it answers and the routes exempted for it
// cannot be two lists.
func AccessSelfAuthenticatedPaths() []string {
	var paths []string
	for _, route := range accessRoutes {
		paths = append(paths, pathsWithBase(route.path)...)
	}
	return paths
}

// ShopperSelfAuthenticatedPaths returns only the exact routes declared by packs.
// The bearer verifier steps aside so ShopperHandler can validate the edge stamp
// against the site's owner, enabled surface and store bindings. No prefix is
// exempted: a new route must first be declared, and deeper paths stay protected.
// This registry is populated during pack anchoring; take the snapshot only after
// that boot phase, when the HTTP middleware is applied to the completed mux.
func ShopperSelfAuthenticatedPaths() []string {
	var paths []string
	for _, entry := range memql.ShopperSurface() {
		var prefix string
		switch entry.Kind {
		case "form":
			prefix = memql.ShopperFormPathPrefix
		case "read":
			prefix = memql.ShopperReadPathPrefix
		default:
			continue // An extension uses its form's existing route.
		}
		paths = append(paths, pathsWithBase(prefix+entry.Pack+"/"+entry.Name)...)
	}
	return paths
}

// ContractRoutes returns the request paths HandlerWithOptions registers.
//
// Hand-maintained lists drift, so this one is verified rather than trusted:
// TestContractRoutesMatchesRegistration registers the real handler against a
// recording ServeMux and asserts this set equals what was actually registered.
// A sixth route therefore fails that test before it can reach the boot check.
//
// Paths are the un-prefixed canonical forms. A configured base path is applied
// uniformly by joinPath at registration and by PublicPaths at comparison, so it
// cannot change whether a route is declared.
func ContractRoutes() []string {
	return append([]string(nil), contractRoutes...)
}

var contractRoutes = []string{
	"/healthz",
	"/readyz",
	"/livez",
	"/automations/",
	"/automations/resume",
}

// AssertUnauthenticatedSurfaceDeclared reports whether every supplied route is
// accounted for by PublicPaths() or HandlerAuthorizedPaths().
//
// Call it on a binary that installs no auth middleware, passing the routes that
// binary actually serves. It authenticates nothing; it refuses to let a route
// be unauthenticated by omission.
//
// Patterns may carry a leading method verb ("GET /memql/ws"); it is stripped
// before comparison, since the declarations are about paths.
func AssertUnauthenticatedSurfaceDeclared(routes []string) error {
	return assertSurfaceDeclared(routes, PublicPaths(), HandlerAuthorizedPaths())
}

// AssertSelfAuthenticatedRoutesFailClosed reports whether every route granted
// the third-tier exemption is also certified as failing closed (memql#3062).
//
// SelfAuthenticatedPaths() is the only declaration that makes the verifier
// middleware STEP ASIDE on a node that installs it, which is a strictly
// stronger power than the other two lists hold. PublicPaths() also bypasses the
// middleware, but it says the route is genuinely public everywhere -- a claim a
// reviewer reads as such. HandlerAuthorizedPaths() is consulted ONLY where no
// verifier runs, so it cannot open a hole on a verifier-consuming node at all.
//
// So an entry added to the third tier removes bearer verification on every
// verifier-consuming node, the bff included. That tier's own contract says a
// route qualifies "only if it fails CLOSED with no credentials", and this turns
// that sentence into something checked at boot rather than promised in a
// comment.
//
// Be honest about the strength of the check, because it is weaker than
// "certified". HandlerAuthorizedPaths() membership does not uniformly mean the
// route authenticates itself: two of its entries say so in their own comments --
// /memql/ws "declares a known posture, not a claim that the upgrade
// authenticates", and /memql/query likewise -- and both derive their
// fail-closed argument from the IDENTITY binary's OperatorAware(RejectAll)
// chain, which is a property of a node where no verifier runs. That is exactly
// the case the third tier is not about. So this check proves membership of a
// reviewed list, not that a handler authenticates; it stops a route being
// exempted by omission, which is the drift that actually happens, and it would
// not stop someone deliberately adding an inappropriate route to both lists.
//
// It holds today only BY CONSTRUCTION: SelfAuthenticatedPaths() and the tail of
// HandlerAuthorizedPaths() both return InboundWebhookPaths(). Two lists that
// agree by construction are the pair that drifts, and this drift would be
// silent and one-directional -- toward a route nothing authenticates.
func AssertSelfAuthenticatedRoutesFailClosed() error {
	return assertSelfAuthenticatedFailClosed(SelfAuthenticatedPaths(), HandlerAuthorizedPaths())
}

// AssertSelfAuthenticatedFailClosedFor is the same rule over caller-supplied
// lists, exported so a test outside this package can prove the rule REPORTS.
//
// Without it the only reachable assertion from app/ is "the live tree is clean
// today", which an always-nil function satisfies identically -- and that is
// exactly how a `return nil` rewrite of the wrapper above went uncaught.
func AssertSelfAuthenticatedFailClosedFor(selfAuth, handlerAuthorized []string) error {
	return assertSelfAuthenticatedFailClosed(selfAuth, handlerAuthorized)
}

// assertSelfAuthenticatedFailClosed holds the rule, separated from the live
// lists so it can be exercised against fixtures. Asserting only the real lists
// would prove the tree is clean today without proving the check would catch a
// route that is not -- the same split assertSurfaceDeclared makes, for the same
// reason.
func assertSelfAuthenticatedFailClosed(selfAuth, handlerAuthorized []string) error {
	if len(selfAuth) == 0 {
		return nil
	}
	certified := make([]string, 0, 2*len(handlerAuthorized))
	for _, p := range handlerAuthorized {
		certified = append(certified, surfacePathForms(p)...)
	}

	var undeclared []string
	for _, route := range selfAuth {
		if !surfaceDeclaredBy(surfacePathForms(route), certified) {
			undeclared = append(undeclared, route)
		}
	}
	if len(undeclared) == 0 {
		return nil
	}
	sort.Strings(undeclared)
	return fmt.Errorf(
		"self-authenticated route(s) not certified as failing closed: %s listed in "+
			"SelfAuthenticatedPaths() but not in HandlerAuthorizedPaths(). The third tier makes "+
			"the verifier middleware step aside on EVERY verifier-consuming node, so a route may "+
			"take it only if it authenticates itself and fails closed with no credentials -- "+
			"which is what HandlerAuthorizedPaths() membership certifies. Add it there with the "+
			"reason it fails closed, or remove the exemption "+
			"(see component/server/unauthenticated_surface.go, memql#3062)",
		strings.Join(undeclared, ", "))
}

// stripMethod removes a leading HTTP verb from a ServeMux pattern.
func stripMethod(pattern string) string {
	if i := strings.IndexByte(strings.TrimSpace(pattern), ' '); i >= 0 {
		return strings.TrimSpace(strings.TrimSpace(pattern)[i+1:])
	}
	return strings.TrimSpace(pattern)
}

// assertSurfaceDeclared holds the rule itself, separated from the live lists so
// the rule can be exercised against fixtures. Testing only the real lists would
// prove the current tree is clean without proving the check would catch a route
// that is not.
func assertSurfaceDeclared(routes, public, handlerAuthorized []string) error {
	declared := make([]string, 0, 2*(len(public)+len(handlerAuthorized)))
	for _, p := range append(append([]string(nil), public...), handlerAuthorized...) {
		declared = append(declared, surfacePathForms(p)...)
	}

	var undeclared []string
	for _, route := range routes {
		if !surfaceDeclaredBy(surfacePathForms(stripMethod(route)), declared) {
			undeclared = append(undeclared, route)
		}
	}
	if len(undeclared) == 0 {
		return nil
	}
	sort.Strings(undeclared)
	return fmt.Errorf(
		"unauthenticated HTTP surface is not declared: %s reachable without authentication "+
			"on a binary that installs no auth middleware, and listed in neither PublicPaths() "+
			"nor HandlerAuthorizedPaths(). Add it to PublicPaths() if it is public on every "+
			"node, or to HandlerAuthorizedPaths() if it authorizes internally and fails closed "+
			"with no credentials (see component/server/unauthenticated_surface.go, memql#2939)",
		strings.Join(undeclared, ", "))
}

// surfaceDeclaredBy reports whether route is covered by any declaration.
//
// A trailing slash makes a declaration a PREFIX -- it covers the path and
// everything beneath it -- matching how registerAutomationTriggerRoute mounts
// "/automations/". Without one the declaration is EXACT.
//
// This is deliberately STRICTER than verifier.shouldBypassAuth, which is not
// the same rule: normalizePath strips the trailing slash from both the request
// path and every declaration, so the verifier treats EVERY PublicPaths() entry
// as a prefix whether or not it ends in one. What this function covers is
// therefore a strict subset of what the verifier bypasses. The asymmetry is
// safe in the only direction that matters -- this check can refuse to bless a
// route the verifier would let through, never the reverse -- so it fails
// closed, as a loud boot fatal rather than a silent exposure.
//
// The distinction is load-bearing. An earlier version normalized trailing
// slashes away, which conflated the two: the prefix declaration "/automations/"
// then also covered the exact path "/automations", so a new `GET /automations`
// route -- the most obvious next route on that subtree -- inherited a blessing
// whose justification is the trigger handler's owner-or-admin check, which it
// does not have. It passed every gate.
//
// Root is never a prefix declaration. "/" is a prefix of every absolute path,
// so honouring it here would bless the entire surface from a single declaration
// and make this whole check pass vacuously -- it would fail OPEN, which is the
// one direction a security assertion must not fail. verifier.shouldBypassAuth
// skips `allowed == "/"` for the same reason; this mirrors it. Exact equality
// against "/" still matches, so a genuinely-declared root route is unaffected.
func surfaceDeclaredBy(routeForms []string, declarations []string) bool {
	for _, route := range routeForms {
		for _, d := range declarations {
			if d == route {
				return true
			}
			if d == "/" {
				continue
			}
			if strings.HasSuffix(d, "/") && strings.HasPrefix(route, d) {
				return true
			}
		}
	}
	return false
}

// surfacePathForms returns every spelling a path may legitimately take: as
// written, and with a configured base path stripped.
//
// BOTH forms are kept rather than reducing to one. An earlier version stripped
// the base from declarations as well as routes, which silently broke whenever
// the base was a path-prefix of a declared path: with MEMQL_SERVER_PUBLIC_PATH=/memql
// the declaration "/memql/ws" reduced to "/ws" while the registered route
// "/memql/memql/ws" reduced to "/memql/ws", so they no longer matched and the
// identity binary fatally refused to boot. Comparing every form against every
// form cannot produce that mismatch.
//
// The base is trimmed as a path SEGMENT, not a substring: trimming "/heal" off
// "/healthz" would otherwise yield "thz". Trailing slashes are PRESERVED --
// they carry the prefix-vs-exact distinction (see surfaceDeclaredBy).
//
// A stripped form that reduces to "/" is DROPPED rather than emitted, because
// surfaceDeclaredBy honours a trailing-slash declaration as a prefix and "/"
// prefixes every absolute path -- one such declaration blessed the entire
// surface and the whole assertion passed vacuously.
//
// Two spellings produced it, and they were fixed by two different edits:
//
//	p == base            -> "/"   e.g. base=/metrics, /healthz, /readyz,
//	                              /livez, /memql/ws. Fixed by deleting the
//	                              p == base branch that appended "/" outright.
//	p == base + "/"      -> "/"   e.g. base=/automations against the prefix
//	                              declaration "/automations/". Fixed by the
//	                              rest != "" guard below.
//
// Nothing is lost by dropping the form: the as-written spelling is kept on
// both sides and still matches. surfaceDeclaredBy independently refuses "/" as
// a prefix, so the two are belt-and-braces; each is tested on its own, since a
// guard whose only coverage comes from the other guard is not covered at all.
func surfacePathForms(p string) []string {
	p = strings.TrimSpace(p)
	if p == "" {
		return []string{"/"}
	}
	forms := []string{p}
	if base := sanitizeBaseURLFromEnv(); base != "" {
		if rest := strings.TrimPrefix(p, base+"/"); rest != p && rest != "" {
			forms = append(forms, "/"+rest)
		}
	}
	return forms
}

// InstallationReadPaths is an exact authenticated Identity path, not an open
// prefix. Its handler requires a fresh active PAT and an identified privileged
// actor; component/releasecatalog's HTTP tests exercise refusal before queries.
func InstallationReadPaths() []string { return []string{releasewire.ReadPath} }
