package web

import (
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/znasllc-io/memql/component/identity"

	webtempl "github.com/znasllc-io/memql/component/identity/web/templ"
)

// PasskeyWindowPath is identity's passkey window (memql#6233; owner-approved
// HTTP exception, CLAUDE.md). MemQL OS runs every passkey request against
// identity's RP ID from its own origin, which Related Origin Requests make
// legal -- until a browser refuses them: Safari leaves the check to Apple's
// AuthenticationServices, which never fetches /.well-known/webauthn on a
// *.localhost cluster, and a password manager that intercepts WebAuthn may not
// implement related origins at all. OS then opens this page, where the RP ID
// is the page's own host and no browser has anything to refuse. Only the
// prompt runs here; OS keeps begin and finish on its own origin, where
// identity's host-only cookies live (edge's identity proxy).
//
// It renders HERE rather than redirecting to OS like every other identity page
// (nativeUI): being on identity's origin is its whole job.
const PasskeyWindowPath = "/passkey"

func (s *Server) handlePasskeyWindow(w http.ResponseWriter, r *http.Request) {
	noStoreHTMLHeaders(w)
	data := webtempl.PasskeyWindowData{
		Layout:        s.LayoutData(r, "Passkey", false, nil, []string{s.assetURL("/static/passkey-window.js")}),
		OpenerOrigins: strings.Join(s.passkeyWindowOpeners(r), " "),
	}
	s.render(w, r, "passkey_window", webtempl.PasskeyWindow(data), data)
}

// passkeyWindowOpeners is who the window answers: the shell that renders this
// issuer's screens, and nobody else. MemQL OS for the cluster, an account's
// own app origin for its door.
//
// NOT EVERY PASSKEY CLIENT. The window hands its opener an assertion made on
// identity's origin, for whatever request the opener prepared, and a sign-in
// trusts an assertion made there to name any client
// (webauthn.Ceremony.IssuersOwnPage). The list used to be
// Config.PasskeyClientOrigins, which also holds a product's front page when
// the installation names one: that page could begin a sign-in as MemQL OS,
// have the prompt run here, and finish it with an assertion that reads as
// identity's own. A product's page prompts on its own page, where the
// assertion says whose page it was.
//
// An installation that cannot name its shell answers nobody; the script stops
// on an empty list.
//
// Regression test: TestThePasskeyWindowDoesNotAnswerAProductsPage.
func (s *Server) passkeyWindowOpeners(r *http.Request) []string {
	if r != nil {
		if doors := identity.Doors(); doors != nil {
			if _, ok := doors.ReservedNameFor(r.Context(), r.Host); ok {
				return []string{s.nativeOrigin(r)}
			}
		}
	}
	if shell := s.Cfg.ShellOrigin(); shell != "" {
		return []string{shell}
	}
	return nil
}

// The frame has one purpose: accept a trusted press for a prepared work
// approval. No account, login, enrollment, credential or challenge is in the URL.
const PlanPasskeyPath = "/passkey/goal-plan"

var planPasskeyPage = template.Must(template.New("plan-passkey").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Approve with passkey</title>
<link rel="stylesheet" href="{{.CSS}}"><script defer src="{{.JS}}"></script></head>
<body data-parent-origin="{{.Parent}}"><button type="button" disabled>Approve with passkey</button></body></html>`))

func (s *Server) handlePlanPasskey(w http.ResponseWriter, r *http.Request) {
	parent := s.Cfg.PlanFrameOrigin
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if selected, present := query["parentOrigin"]; present {
		if len(selected) != 1 || selected[0] == "" || !slices.Contains(s.Cfg.PlanFrameParents(), selected[0]) {
			http.NotFound(w, r)
			return
		}
		parent = selected[0]
	}
	if doors := identity.Doors(); doors != nil {
		if _, account := doors.ReservedNameFor(r.Context(), r.Host); account {
			parent = ""
		}
	}
	if parent == "" {
		http.NotFound(w, r)
		return
	}
	noStoreHTMLHeaders(w)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors "+parent)
	h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=(), publickey-credentials-create=(), publickey-credentials-get=(self)")
	h.Del("X-Frame-Options")
	if err := planPasskeyPage.Execute(w, struct{ Parent, JS, CSS string }{parent, s.assetURL("/static/plan-passkey.js"), s.assetURL("/static/plan-passkey.css")}); err != nil {
		s.Logger.Warn("render plan passkey button", "error", err)
	}
}
