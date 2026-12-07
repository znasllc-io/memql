// Package edge serves this cluster's web surfaces: every hosted SPA and
// static website. It resolves a request's Host to a v1:platform:site row
// (resolve.go) and serves the bundle that row names (bundle.go, blob.go),
// with the same headers for every one of them (csp.go, handler.go).
//
// MemQL OS is the platform's own site -- its row's bundleRef is
// file:///app/os, the directory the image ships -- and it takes no special
// path through this package to get served; see
// TestPlatformSiteHasNoSpecialCaseInTheServingPath in dogfood_test.go, which
// fails the build the day that stops being true. (It was the MemQL Portal at
// file:///app/portal until epic memql#4984; the gate is the same one, and it
// still bans the old name as well as the new so a special case cannot return
// under either.)
//
// It is component/portal generalized (component/portal is retired; this
// package absorbed its serving responsibility, memql#3711). That package
// served exactly one bundle, named by an env var, mounted at a hardcoded
// `/portal/` prefix on the bff. This one resolves ANY number of hostnames to
// ANY number of bundles, each served at its own origin's root.
//
// # Why a directory on disk (file://) and not go:embed
//
// The obvious shape for "serve a built SPA from Go" is //go:embed over the
// built output, the way component/identity/web embeds its static assets.
// That does not work here, for a reason that is structural rather than
// stylistic: //go:embed requires the embedded tree to EXIST AT GO BUILD
// TIME. A site's bundle -- the portal's included -- is produced by a
// frontend build step (`vite build`) the Go build knows nothing about, so
// embedding it would force one of two bad outcomes --
//
//   - commit the built output to git, which means every UI change lands as
//     a diff of minified bundles and hashed filenames; or
//   - make every Go build depend on Node, which reddens every Go lane in CI
//     (go-checks, go-tests, build-node-tags, module-boundaries, govulncheck,
//     codeql -- none of them install Node) and every `go build ./...` on a
//     machine that has no Node installed.
//
// Resolving bundleRef to a directory AT RUNTIME (bundle.go's file:// opener)
// keeps the Go build Node-free and mirrors how the engine already delivers a
// product's DSL at runtime (MEMQL_DSL_PATH -> an init-container copies a
// data-only image into a shared volume the node reads). The image build
// copies a baked-in site's bundle onto disk under the path its bundleRef
// names; the Go build knows nothing about how it got there. blob.go's
// blob:// opener is the other half of the same idea: a bundle that changes
// on its own clock, uploaded to object storage instead of baked into an
// image (see dsl/platform/concepts.memql's `site.bundleRef` for the usages the
// scheme distinguishes).
//
// # Why this is an allowed HTTP exception
//
// The engine is gRPC-first and new HTTP endpoints need justification (root
// CLAUDE.md, "Endpoint Protocol Policy"). A browser cannot fetch its own
// bundle over gRPC -- the request that loads the application is made by the
// browser before any application code exists to speak a protocol. This is
// the same category as the /memql/ws upgrade and identity's web UI, and it
// is recorded in CLAUDE.md's Allowed HTTP Exceptions table.
//
// The ASSETS are public -- this package answers any Host it can resolve to
// a live site with no auth check of its own. The DATA a site's own
// application reads is not: for the portal that is the gRPC/WebSocket auth
// the bundle dials at /_memql/ws; for a site with apiProxy=true it is
// whatever auth the proxied API applies (the /_memql/* reverse proxy,
// memql#3712). Serving a bundle to an unauthenticated browser grants
// nothing -- the bundle is the same bytes for everyone who resolves that
// hostname.
//
// # The access surface
//
// Five method and path pairs on a deployable's own origin are answered ahead of
// the bundle and of the generic /_memql/* proxy, whatever the site's apiProxy
// says (access.go). They are how a visitor holding an access code gets in, stays
// in and leaves, and each is forwarded to the bff's /access family:
//
//	POST /_memql/access        ->  POST /access/unlock
//	GET  /_memql/access        ->  GET  /access/session
//	POST /_memql/access/leave  ->  POST /access/leave
//	POST /_memql/access/call   ->  POST /access/call
//	POST /_memql/access/guest  ->  POST /access/guest
//
// Anything else under the same prefix is not this surface's and reaches the
// generic proxy as it always did. A visitor's browser has no MemQL identity to
// open a stream with, and only an HTTP response can set an HttpOnly cookie, so
// this is an owner-approved HTTP exception (2026-10-29). The edge routes, caps,
// rate-limits and stamps the site and owner it resolved; it never reads the
// session cookie's value and never decides access, which the bff does on every
// request (design record docs/superpowers/specs/2026-10-29-deployable-access-codes-design.md).
// It does read the cookie's name: a __Host- cookie reaches every path on the origin,
// so these five routes forward it and no other credential, and every other way out
// of this package removes it.
//
// # The calls surface
//
// Ten method and path pairs under /_memql/calls on a deployable whose calls switch
// is on (site.Calls), answered ahead of the bundle and of the generic /_memql/*
// proxy whatever the site's apiProxy says, and each forwarded to the bff's /calls/
// family under the same name (calls.go): unlock, session, start, schedule,
// reschedule, cancel, join, queue, host and leave. With the switch off the ten
// answer the one 404 and nothing is forwarded; anything else under the prefix
// reaches the generic proxy as it always did. People in a call hold a key, a link
// or a session and no MemQL identity, so this is an owner-approved HTTP exception
// (2026-11-17). The edge routes, owns the switch, checks the shape of a POST, caps,
// rate-limits and stamps the site and owner it resolved, with the calls surface's
// own stamp, cookie and budgets; the bff decides everything about a call and checks
// the switch again on the row it reads. A calls page's policy also admits the media
// servers, lets the page ask for the camera and lets it compile WebAssembly, never
// eval JavaScript (csp_calls.go). An explicitly mapped Calls sandbox serves the
// static candidate and these self-authenticated routes without a MemQL preview
// grant; generic MemQL APIs, runtime configuration and member review controls stay
// behind the ordinary Testing grant (calls_sandbox_test.go).
//
// # The page-change ping
//
// Two exact paths on a deployable's own origin are answered by the edge itself,
// ahead of the generic /_memql/* proxy, and are never forwarded (view.go):
//
//	GET  /_memql/view.js  ->  the page-change script, cached for a day
//	POST /_memql/view     ->  a page change the script reported; 204 always
//
// A single-page app navigates once, and every page after the first is a
// history.pushState the edge never sees. The script reports those and never
// the first load, which the navigation already counted, and the edge inserts
// it into every HTML document of a live, non-system deployable, beside the
// refresh script (handler.go). A ping from the site's own origin, naming a path
// within its address's budget, becomes a page view in the request log
// (requestlog.go). A beacon is a plain POST that cannot open a stream, so this
// is an owner-approved HTTP exception (2026-11-08). The script reads no cookie
// and stores nothing in the browser; the edge reads no visitor cookie on these
// routes, only an operator's preview grant (previewGrantFor), which makes a
// previewed page's ping no page view; and every outcome is answered with the
// same 204 so a refusal discloses nothing.
package edge
