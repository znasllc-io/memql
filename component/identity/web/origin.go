package web

import (
	"net/http"
)

// ONLY IDENTITY'S OWN ORIGIN AND MEMQL OS MAY CHANGE ANYTHING THROUGH THESE
// PAGES (2026-12-06; foreign_origin_test.go).
//
// Every unsafe request identity's pages accept comes from one of three places:
// MemQL OS, which draws these pages itself and sends each action from its own
// origin (native.go, clients/os/src/auth/nativeIdentity.ts); a page identity
// serves on its own origin (identityHostedPages); or a program with no browser
// around it. refuseOtherOrigins refuses a request a browser makes from any
// other page, before the double-submit check and before the handler, on every
// unsafe route Mount wraps, the routes the CSRF middleware exempts included.
//
// WHY THE DOUBLE-SUBMIT PAIR WAS NOT ENOUGH. A site under the cluster's domain
// (a deployable at <slug>.<domain>, whose pages anybody who can publish a site
// writes) is the same SITE as identity, so the person's memql_admin cookie
// (SameSite=Lax) goes with its requests. A script there can also set a
// memql_csrf cookie of its own for the parent domain. With a longer path the
// browser lists that cookie first (RFC 6265, section 5.4), r.Cookie returns
// the first, and the script posts the same value, so the pair matches. Measured
// before this check: through such a request every page that changes a
// person's account did what the script asked, /device among them, which
// approved the script author's device code as the person.
//
// WHY THE ROUTES WITH NO TOKEN ARE COVERED TOO. /login and /auth/landing take
// no pair, because the person arriving there has none yet. A page on ANY site
// could post its author's own address to /login from the person's browser, and
// identity issued a link bound to that browser (the memql_ml cookie). The
// author holds that link's token in their own mailbox, and /auth/landing
// finishes a link for the browser holding its binding cookie, which goes with a
// sibling site's post: the sibling could sign the person's browser in as the
// author (login CSRF). So could its post to /auth/magic-link/finish once the
// author had approved the link, with a pair of the sibling's own, as above.
// Measured: the link issued and bound, /auth/landing running for a post from
// another site, and the sibling's finish signing the browser in; the whole
// sign-in was not run in one piece.
//
// WHAT DECIDES. net/http's CrossOriginProtection first: Sec-Fetch-Site
// same-origin or none; without that header, an Origin naming this host; or
// neither header, which is a program, since a current browser sends at least
// one of the two with a POST from another origin. Then MemQL OS: an Origin
// equal to s.nativeOrigin(r), the installed origin nativeUI already requires
// of a native request. A page cannot forge either header, and older browsers
// that send no Sec-Fetch-Site are still decided by their Origin.
//
// WHAT IT LEAVES ALONE. Safe methods (Check passes GET, HEAD and OPTIONS); the
// double-submit check, which still runs after it, with its exemptions still
// skipping only the token; and the admin chain (component/identity/admin),
// whose /admin/establish checks its own origin and whose /admin/logout only
// clears this browser's cookie.
var crossOriginProtection = http.NewCrossOriginProtection()

// refuseOtherOrigins answers 403 to an unsafe request from any origin but
// identity's own and MemQL OS's, and passes everything else to next.
func (s *Server) refuseOtherOrigins(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := crossOriginProtection.Check(r); err != nil {
			if shell := s.nativeOrigin(r); shell == "" || r.Header.Get("Origin") != shell {
				if s.Logger != nil {
					s.Logger.Warn("identity-web: refusing a request from another origin",
						"method", r.Method,
						"path", r.URL.Path,
						"origin", r.Header.Get("Origin"),
						"secFetchSite", r.Header.Get("Sec-Fetch-Site"),
						"remote", clientIP(r),
					)
				}
				http.Error(w, "This request came from another site, so it was refused.", http.StatusForbidden)
				return
			}
		}
		next(w, r)
	}
}
