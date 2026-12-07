// component/edge/proxy.go
package edge

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"

	"github.com/znasllc-io/memql/component/edge/visit"
	"github.com/znasllc-io/memql/component/frontdoor"
	"github.com/znasllc-io/memql/core/httpstream"
)

// serveAPI forwards /_memql/* to the bff so a hosted site is same-origin with
// its own API.
//
// WHY THIS EXISTS. component/server/token_cookie.go sets the auth cookie
// SameSite=Lax, which is not sent on a cross-site request in any browser
// today -- before third-party cookie deprecation is even considered. A site
// on its own origin calling api.<domain> would therefore have no cookie, and
// would also need CORS and the cluster domain compiled into its bundle. Going
// through the site's own origin removes all three problems at once.
//
// OPT-IN PER SITE. A site that did not ask for an API path must not get one:
// otherwise every hosted site is an open relay to the cluster's API surface,
// including sites belonging to whoever else this cluster serves.
func (h *Handler) serveAPI(w http.ResponseWriter, r *http.Request, site *Site) {
	if !site.APIProxy || strings.TrimSpace(h.apiTarget) == "" {
		http.NotFound(w, r)
		return
	}

	// DEFENCE IN DEPTH, NOT THE PRIMARY CONTROL. The only reason
	// "/_memql/../admin" cannot reach this function today is
	// http.ServeMux.Handler(): it unconditionally 301-redirects any request
	// whose path does not survive its own cleanPath (dot-segments, doubled
	// slashes, a decoded %2e%2e) before ANY registered handler -- including
	// this one -- ever runs. That is a property of the router this Handler
	// happens to be mounted behind, not of this file. If the router is ever
	// swapped, or this Handler is ever wired up some other way that skips
	// ServeMux, that redirect disappears silently -- and Go's http.Client
	// never cleans dot-segments when it writes the request line, so a path
	// like "/memql/../admin" would go out to the bff VERBATIM: a path
	// traversal into the cluster's API surface.
	//
	// So this refuses rather than trusts the mux, and refuses rather than
	// sanitises: a request whose path needed repair was not a legitimate
	// request. Same call resolveAsset makes in handler.go via fs.ValidPath,
	// same reasoning ("there is no legitimate request outside the bundle to
	// repair") -- true here even more sharply, since there is no legitimate
	// /_memql/ request containing a dot-segment or a doubled slash at all.
	//
	// The comparison uses cleanPathLikeMux below, NOT bare path.Clean: the
	// two differ on a trailing slash (path.Clean("/_memql/ws/") strips it;
	// ServeMux's own cleanPath puts it back), and a guard that claims to
	// backstop the mux has to refuse exactly what the mux would have
	// rewritten -- no more, no less. Refusing a bare trailing slash too
	// would turn a client library's harmless URL-normalization choice into
	// a 400 about dot-segments the request never had.
	if cleaned := cleanPathLikeMux(r.URL.Path); cleaned != r.URL.Path {
		h.logger.Warn("edge: refusing a /_memql/* path that does not survive cleaning",
			"component", "edge", "site", site.ID, "path", r.URL.Path)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	proxy := h.newBFFProxy(site, nil)
	if proxy == nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// ReverseProxy handles the WebSocket upgrade itself when the request
	// carries Upgrade/Connection -- it detects a 101 and switches to a raw
	// byte pipe. TestAPIProxyPreservesTheUpgradeHeaders proves it rather than
	// trusting it, because a plain GET test would pass while every WebSocket
	// silently died.
	// Library downloads cross this connection as well as the BFF's. A fixed
	// 15-second response deadline truncates large files even while bytes flow.
	if treated, long := downloadTreatment(r.Method, r.URL.Path); treated {
		download := httpstream.Download
		if long {
			download = func(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request, context.CancelFunc, error) {
				return httpstream.DownloadWithin(w, r, httpstream.LongDownloadLimit)
			}
		}
		writer, request, finish, err := download(w, r)
		if err != nil {
			http.Error(w, "download unavailable", http.StatusServiceUnavailable)
			return
		}
		defer finish()
		w, r = writer, request
	}
	proxy.ServeHTTP(w, r)
}

// newBFFProxy builds the reverse proxy to the bff, optionally applying a
// caller's `stamp` to the outbound request AFTER the shared rewrite.
//
// ONE BUILDER FOR ALL FOUR CALLERS (serveAPI, the shopper surface, the access
// surface and the calls surface), because the rewrite is a contract with the
// bff -- the marker swap, X-Forwarded, the site's own Host, the WebSocket
// subprotocols, the removal of both surfaces' stamps and cookies -- and a second
// copy of a contract is wrong before it drifts. `stamp` runs LAST so it can delete
// a header the shared rewrite copied through, which is exactly what the shopper
// stamp does, or put back what the rewrite took out, which is what the access and
// calls stamps do, each with its own cookie only.
//
// Returns nil when MEMQL_EDGE_API_TARGET is not a URL; the caller decides
// what a person sees, because the callers owe them different answers.
func (h *Handler) newBFFProxy(site *Site, stamp func(*httputil.ProxyRequest)) *httputil.ReverseProxy {
	target, err := url.Parse(h.apiTarget)
	if err != nil {
		h.logger.Error("edge: MEMQL_EDGE_API_TARGET is not a URL",
			"component", "edge", "target", h.apiTarget, "err", err)
		return nil
	}
	siteID := ""
	if site != nil {
		siteID = site.ID
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = upstreamPath(pr.In.URL.Path)
			pr.Out.URL.RawPath = ""
			// SetXForwarded, plus the site's own Host, so the bff sees which
			// origin the request actually arrived on rather than the edge's
			// service name.
			pr.SetXForwarded()
			// THE BFF HEARS THE VISITOR, NOT THE INGRESS (2026-12-06;
			// TestTheBFFHearsTheVisitor). SetXForwarded puts this hop's peer in
			// X-Forwarded-For: the ingress controller pod. The bff's WebSocket
			// bridge reads the header to vouch for the address MemQL OS's
			// stream came from, and an admin action taken on that stream names
			// it on its audit record (component/grpc, streamSourceAddress).
			//
			// One entry, the address the edge's own limits use
			// (visit.ClientAddress: the right-most entry, the ingress's record,
			// else the peer), set the way identity's relay sets it
			// (identity_proxy.go): a caller cannot choose it whether the
			// ingress replaces the header or appends to it. Nothing else on the
			// bff reads the header (checked 2026-12-06).
			if addr, ok := visit.ClientAddress(pr.In); ok {
				pr.Out.Header.Set("X-Forwarded-For", addr.Unmap().String())
			}
			pr.Out.Host = pr.In.Host
			copyWebsocketSubprotocols(pr)
			// THE ACCESS STAMP IS THE EDGE'S ALONE, ON EVERY PATH THIS BUILDER
			// SERVES (deployable access codes). The bff reads the two headers as the
			// edge's pointer to the site a request arrived on, so a copy a client
			// wrote must not survive the hop on a route the access surface does not
			// own either: with the bff behind a base path it also answers the access
			// routes at /memql/access/..., and the marker swap above sends an
			// ordinary /_memql/access/unlock from an apiProxy site straight there.
			//
			// DELETED HERE, AHEAD OF `stamp`, which is the order that matters: the
			// access surface writes its own values in `stamp`, after this, and a
			// delete placed below it would take those with it.
			for _, name := range accessStampHeaders {
				pr.Out.Header.Del(name)
			}
			// THE DOOR'S ACCOUNT IS THE EDGE'S ALONE, ON EVERY PATH, by the same rule
			// as the access stamp. The account each sign-in session acts in starts in
			// the account whose front door it signed in through (account switching
			// design, section 2), and the edge is the one place that knows the door,
			// from its own resolution of the request host. A copy a client wrote never
			// survives the hop; the real one is set only for a site resolved through an
			// account's door. Before `stamp`, so a surface's stamp could still override
			// it (none does). The bff re-checks it against a live door row, because a
			// client can reach the bff's own API host directly.
			pr.Out.Header.Del(frontdoor.DoorAccountHeader)
			if site != nil && site.Account != nil && site.Account.ReservedName != "" {
				pr.Out.Header.Set(frontdoor.DoorAccountHeader, site.Account.ID)
			}
			// THE ACCESS COOKIE GOES NO FURTHER THAN THE FIVE ROUTES, and the access
			// surface puts it back in its own stamp. See accessStripCookie.
			accessStripCookie(pr.Out.Header)
			// THE CALLS STAMP AND THE CALLS COOKIE, by the same rule and in the same
			// place, ahead of `stamp`: the calls surface writes its own stamp and puts
			// its cookie back in callsStamp, and nothing else this builder serves
			// carries either. See callsStripRequest.
			callsStripRequest(pr.Out.Header)
			if stamp != nil {
				stamp(pr)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			h.logger.Error("edge: proxying to the API failed",
				"component", "edge", "site", siteID, "err", err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}
}

// bffRootPrefixes are the bff route roots that are NOT under its "/memql"
// multiplexed root, so the marker is stripped for them rather than swapped.
//
//   - "/artifacts"  -- the Library's byte-bearing endpoints
//     (server.ArtifactPaths(): POST /artifacts, GET /artifacts/{id}/content
//     and the chunked-session family, memql#4341). This is what puts the
//     knowledge pipeline within reach of a hosted surface: the MemQL OS
//     Training app uploads through it and the analyzer runs from there.
//
// "/spaces" was the second member until the space attachment endpoints went
// with the space concept (epic memql#4988). Named, not spelled inline, so the
// one place that has to agree with component/server says which.
//
// A LIST RATHER THAN A CONSTANT because the rule is one rule over a set, and
// the day a second bff root reappears the alternative is a second
// `strings.HasPrefix` pair somebody has to notice is the same test twice.
//   - "/forms" and "/reads" -- the SHOPPER SURFACE (epic memql#5532, issue
//     memql#5551). A pack's declared forms and reads are served at the bff's
//     own root, not under "/memql", because they are not part of the
//     multiplexed API: nothing about them speaks gRPC, and the caller is a
//     browser posting an ordinary HTML form with no MemQL identity at all.
//     Marker-stripped like "/artifacts" rather than swapped, so
//     "/_memql/forms/reviews/review" reaches the bff as
//     "/forms/reviews/review". A hosted site's OWN /forms page is untouched:
//     this rule only ever applies to a path that already carried the
//     "/_memql" marker, which is the one prefix a bundle may not claim.
var bffRootPrefixes = []string{"/artifacts", "/forms", "/reads"}

// isBffRootPath reports whether a marker-stripped path addresses one of the
// bff's own roots.
//
// The prefix must end the path or be followed by "/" -- never a bare
// HasPrefix. "/artifactsomething" is a different route from "/artifacts", and
// treating it as the same one would silently make any future
// "/memql/artifacts*" path unreachable through this proxy while every
// manifest looked correct.
func isBffRootPath(rest string) bool {
	for _, prefix := range bffRootPrefixes {
		if rest == prefix || strings.HasPrefix(rest, prefix+"/") {
			return true
		}
	}
	return false
}

// downloadTreatment reports whether a request is one of the two long downloads
// this proxy carries, and whether it takes the long ceiling.
//
// The Library's content route keeps httpstream.Download's default ceiling: the Library caps a file at
// 4 GiB. A finished account export has no such cap and can be many gigabytes,
// so its download takes httpstream.LongDownloadLimit, the same ceiling the bff
// handler uses (component/server/account_export_handler.go); a shorter ceiling
// on either hop would cut the transfer. The idle write deadline is the same for
// both. GET only, on the exact shapes and nothing wider.
func downloadTreatment(method, path string) (treated, long bool) {
	if method != http.MethodGet {
		return false, false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/_memql/"), "/")
	if len(parts) == 3 && parts[0] == "artifacts" && parts[1] != "" && parts[2] == "content" {
		return true, false
	}
	if isAccountExportDownloadPath(strings.TrimPrefix(path, "/_memql")) {
		return true, true
	}
	return false, false
}

// isAccountExportDownloadPath reports whether a marker-stripped path is exactly
// "/accounts/exports/{id}/content", the bff's account export download
// (server.AccountExportPaths(), account export design section G), which the
// bff serves at its own root.
//
// AN EXACT SHAPE, NOT A MEMBER OF bffRootPrefixes. Only this one route lives at
// the bff's root under "/accounts"; a prefix would also strip the marker from
// every other "/_memql/accounts..." path and change where it lands. One id
// segment, then the literal "content", and nothing wider.
func isAccountExportDownloadPath(rest string) bool {
	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	return len(parts) == 4 && parts[0] == "accounts" && parts[1] == "exports" &&
		parts[2] != "" && parts[3] == "content"
}

// upstreamPath maps the edge's same-origin marker onto the bff's real path
// space.
//
// TWO ROOTS, because the bff has two. The multiplexed API lives under
// "/memql" ("/_memql/ws" -> "/memql/ws"), and the marker is SWAPPED for it
// rather than deleted -- deleting it outright would make every proxied path
// lose its leading segment along with the marker. The Library's byte routes
// live at the bff's own root instead ("/artifacts", "/artifacts/{id}/content"),
// so for those the marker is stripped and nothing put back.
//
// WHY THE PORTAL CANNOT JUST CALL "/artifacts" DIRECTLY, which is the obvious
// question. It is served BY this handler, and a path that resolves to no file
// in the bundle takes the SPA fallback -- so a bare same-origin POST
// /artifacts would be answered with index.html and a 200, which is a silent
// success for an upload that stored nothing. Routing it through the marker is
// also what keeps a hosted site that has its own /artifacts page from having
// it swallowed by this proxy: the marker is the one prefix a bundle may not
// claim.
//
// Nothing new is EXPOSED by this. serveAPI already requires site.APIProxy, and
// every one of these routes is authenticated: the Library's two decide each
// read under the caller's own actor (component/server/artifact_handler.go),
// and the attachment handler checks space ownership BEFORE it parses a
// multipart body, answering a generic 404 rather than a 403 so probing cannot
// tell "not yours" from "not there" (component/server/attachment_handler.go).
// Strictly narrower, in both cases, than the "/memql/ws" bridge this proxy has
// always carried -- that one is the whole multiplexed API.
func upstreamPath(in string) string {
	rest := strings.TrimPrefix(in, "/_memql")
	if isBffRootPath(rest) || isAccountExportDownloadPath(rest) {
		return rest
	}
	return "/memql" + rest
}

// cleanPathLikeMux reproduces net/http's own unexported cleanPath
// (server.go, the helper behind ServeMux's path canonicalization) exactly,
// rather than relying on bare path.Clean. serveAPI's guard has to refuse
// precisely what the mux would have rewritten -- no stricter, no looser --
// or the comment describing it becomes false. The one place this departs
// from path.Clean alone: a trailing slash survives ("/_memql/ws/" stays
// "/_memql/ws/"), because path.Clean strips a trailing slash and ServeMux's
// cleanPath puts it back. Duplicated rather than imported because it is
// unexported.
func cleanPathLikeMux(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	// path.Clean removes a trailing slash except for root; restore it if
	// the original had one, exactly as net/http's cleanPath does.
	if p[len(p)-1] == '/' && np != "/" {
		if len(p) == len(np)+1 && strings.HasPrefix(p, np) {
			np = p
		} else {
			np += "/"
		}
	}
	return np
}

// copyWebsocketSubprotocols keeps the bearer/guest JWT pair on the
// hop to bff (memql#4160). Values(), not Get: browsers may send two
// Sec-WebSocket-Protocol lines.
func copyWebsocketSubprotocols(pr *httputil.ProxyRequest) {
	protos := pr.In.Header.Values("Sec-WebSocket-Protocol")
	if len(protos) == 0 {
		return
	}
	pr.Out.Header.Del("Sec-WebSocket-Protocol")
	for _, proto := range protos {
		pr.Out.Header.Add("Sec-WebSocket-Protocol", proto)
	}
}
