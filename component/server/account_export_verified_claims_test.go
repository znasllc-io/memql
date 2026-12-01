package server

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// account_export_verified_claims_test.go -- the account export download on the
// context production builds for it, which is the one thing the route's first
// tests did not do.
//
// THE CONTEXT UNDER TEST IS THE ONE THE BFF BUILDS. verifier.HTTPMiddleware
// verifies a bearer and attaches CLAIMS + TokenInfo through
// verifier.AttachToContext, and nothing else: no HTTP middleware anywhere
// attaches an AccessContext (http_access.go says why none is global). The
// handler's first gate, auth.RequirePersonSession, needs that actor, so before
// the handler resolved one at its entry (requestWithResolvedAccess, as the
// Library's does) it found nobody on EVERY real request and answered the
// route's one 404 to everyone, a cluster owner included.
//
// The suite did not see it because personContext (account_export_handler_test.go)
// stamped auth.ContextWithAccess beside the claims, a three-surface context that
// only server-side on-behalf-of code builds. The requests below carry exactly
// what the middleware leaves, the way http_access_verified_claims_test.go
// carries the Library's.

// verifiedClaimsOf is what the verifier hands the middleware for a JWT whose
// body is claims, the fields production fills from them.
func verifiedClaimsOf(claims map[string]any) *verifier.VerifiedClaims {
	sub, _ := claims["sub"].(string)
	role, _ := claims["role"].(string)
	class, _ := claims["class"].(string)
	return &verifier.VerifiedClaims{
		UserId:    sub,
		Role:      role,
		Source:    verifier.SourceJWT,
		Class:     class,
		ClaimsMap: claims,
	}
}

// verifiedExportRequest is a download request as the middleware leaves it: the
// verified claims and the token info built from them, and no AccessContext.
// claims == nil is a request the middleware never touched.
func verifiedExportRequest(claims map[string]any, rangeHeader string) *http.Request {
	r := exportRequest(nil, http.MethodGet, "/accounts/exports/exp-done/content", rangeHeader)
	if claims == nil {
		return r
	}
	return r.WithContext(verifier.AttachToContext(r.Context(), verifiedClaimsOf(claims)))
}

// A person who holds `execute app:accounts/export` is served the file when the
// only thing on their request is what the middleware verified. The part is
// seeded on owner and developer, the two roles asserted here, and the actor the
// audit event names is the person the token's subject names.
func TestAccountExportServesAPersonBehindVerifiedClaims(t *testing.T) {
	for _, role := range []auth.Role{auth.RoleOwner, auth.RoleDeveloper} {
		t.Run(string(role), func(t *testing.T) {
			fake := newFakeExports()
			rec := serveExport(newTestExportHandler(fake),
				verifiedExportRequest(map[string]any{"sub": exportPerson, "role": string(role)}, ""))
			if rec.Code != http.StatusOK {
				t.Fatalf("a %s, who holds %s, answered %d %q, want 200: the route must resolve the caller "+
					"from the verified claims itself, since the middleware attaches no actor",
					role, accountExportPart, rec.Code, rec.Body.String())
			}
			if !bytes.Equal(rec.Body.Bytes(), exportBytes) {
				t.Fatalf("body %q, want the file %q", rec.Body.Bytes(), exportBytes)
			}
			if len(fake.recorded) != 1 || fake.recorded[0] != (fakeRecorded{"exp-done", exportPerson, ""}) {
				t.Fatalf("audit events %v, want one naming the person the token's subject names", fake.recorded)
			}
			if len(fake.opened) != 1 || fake.opened[0] != (fakeOpened{0, -1}) {
				t.Fatalf("opened %v, want the whole object once", fake.opened)
			}
		})
	}
}

// Resolving the caller must admit nobody the route already refused. The handler
// now builds an actor for whatever the middleware verified, so each credential
// that is not a person's own session is asserted here to reach the same 404 as
// an unknown id, with nothing opened and no audit event: the personal access
// token and every machine class (named by the claims, whatever role they claim),
// the ids that name no person, and a subject that is not exactly the one the
// session carries.
//
// The class names come from the credential families the verifier knows
// (component/identity/verifier) plus the role-test persona's; an unknown one
// resolves no actor at all (httpResolvableClass fails closed), and a known one
// that does resolve is refused by RequirePersonSession.
func TestAccountExportBehindVerifiedClaimsStillRefusesWhatItRefused(t *testing.T) {
	owner := func(extra map[string]any) map[string]any {
		claims := map[string]any{"sub": exportPerson, "role": "owner"}
		for k, v := range extra {
			claims[k] = v
		}
		return claims
	}
	cases := map[string]map[string]any{
		"an admin, who does not hold the part": {"sub": exportPerson, "role": "admin"},
		"a role the cluster does not know":     {"sub": exportPerson, "role": "no-such-role"},
		"a personal access token":              owner(map[string]any{"pat_id": "pat-1"}),
		"a service account":                    owner(map[string]any{"class": verifier.ClassServiceAccount}),
		"a voice agent":                        owner(map[string]any{"class": "voice_agent"}),
		"an app session":                       owner(map[string]any{"class": verifier.ClassAppSession}),
		"a role-test persona":                  owner(map[string]any{"class": auth.RoleTestClass}),
		// A badge's role is clamped to its ceiling (none is reader), so it is given
		// an owner's: what refuses it is the person gate, not a missing part.
		"a badge":                              owner(map[string]any{"class": "badge", "role_ceiling": "owner"}),
		"a class nobody has adjudicated":       owner(map[string]any{"class": "something_nobody_adjudicated"}),
		"the operator credential's subject":    {"sub": auth.OperatorSubject, "role": "owner"},
		"the local development shim's subject": {"sub": auth.LocalDevSubject, "role": "owner"},
		"a system actor's subject":             {"sub": "system:automation:sweep", "role": "owner"},
		"a subject with stray whitespace":      {"sub": " " + exportPerson, "role": "owner"},
		"no subject":                           {"role": "owner"},
	}

	fake := newFakeExports()
	h := newTestExportHandler(fake)
	// The answer for an id that names no export: every refusal must read as it.
	// Asked with a request that, by the first test, is let through.
	unknown := verifiedExportRequest(map[string]any{"sub": exportPerson, "role": "owner"}, "")
	unknown.URL.Path = "/accounts/exports/exp-nope/content"
	want := serveExport(h, unknown)
	if want.Code != http.StatusNotFound {
		t.Fatalf("an unknown id answered %d, want 404", want.Code)
	}

	for name, claims := range cases {
		rec := serveExport(h, verifiedExportRequest(claims, ""))
		if rec.Code != http.StatusNotFound || rec.Body.String() != want.Body.String() {
			t.Errorf("%s: answered %d %q, want 404 %q", name, rec.Code, rec.Body.String(), want.Body.String())
		}
	}
	if rec := serveExport(h, verifiedExportRequest(nil, "")); rec.Code != http.StatusNotFound || rec.Body.String() != want.Body.String() {
		t.Errorf("a request with no claims answered %d %q, want 404 %q", rec.Code, rec.Body.String(), want.Body.String())
	}
	if len(fake.recorded) != 0 || len(fake.opened) != 0 {
		t.Fatalf("a refusal audited or opened something: recorded=%v opened=%v", fake.recorded, fake.opened)
	}
}
