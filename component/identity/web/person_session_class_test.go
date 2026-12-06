package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/devicecode"
	"github.com/znasllc-io/memql/component/identity/pat"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/identity/webauthn"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// person_session_class_test.go -- identity's own pages belong to a PERSON, and
// only that person's own signed-in session opens them.
//
// THE FAULT. Identity verifies its own tokens with JWTIssuer.VerifyAccessToken,
// which checks the signature, the issuer, the audience and the expiry and reads
// nothing about the token's class. The one function every page here asks next,
// sessionStanding, answered "stands" for every class but a person's own, on the
// reasoning that a class with no session row has nothing to check. That is the
// right answer on a mesh node, where another interceptor pins each machine
// class to its own narrow surface. Nothing pins them here. So a delegated
// app's eight-hour back-channel token (class app_session, whose subject is the
// person who started the run) and a shared terminal's badge grant (class badge,
// whose subject is the operator) were read as that person's signed-in session
// on /me/*, on the device approval page and by the single sign-on probe.
//
// Measured on main before the fix, with an app_session token for the person and
// a double-submit pair the caller chose itself (which is all the CSRF check
// asks of a caller that is not a browser): POST /me/tokens answered 200 and
// minted a personal access token for the person, which never expires. The same
// token changed their sign-in policy, signed them out everywhere (clearing the
// browser's cookie), revoked a passkey, approved a device and was handed a
// single sign-on code good for a thirty-day session.

const (
	classTestPasskey = "v1:identity:identity:laptop-key"
	classTestPAT     = "v1:identity:identity:pat-ci"
	// A client with no role floor (identity.CheckClientRoleFloor), so nothing
	// but the session gate stands between a caller and the approval.
	classTestDeviceClient = "some-connector"
)

// classTestEngine answers the two standing reads for a live session of an
// active person, lists that session as the person's own, and notes every
// statement that reaches the engine.
type classTestEngine struct {
	rows *standingTestEngine
	mu   sync.Mutex
	seen []string
}

func (e *classTestEngine) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.mu.Lock()
	e.seen = append(e.seen, q)
	e.mu.Unlock()
	if strings.HasPrefix(q, "query authSessionsForSelf(") {
		// The real read is scoped to the actor on the context, so this one
		// is too: nobody but the person is shown the person's session.
		if actorOf(ctx) != standingTestUser {
			return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}, nil
		}
		return oneNode(standingTestSession, map[string]*structpb.Value{
			"userId": structpb.NewStringValue(standingTestUser),
		})
	}
	return e.rows.Execute(ctx, q)
}

// writes are the statements that changed a row.
func (e *classTestEngine) writes() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, q := range e.seen {
		if strings.HasPrefix(q, "mutation ") {
			out = append(out, q)
		}
	}
	return out
}

// classTestTokens records what the personal-access-token store was asked.
type classTestTokens struct {
	mintedFor []string
	revoked   []string
}

func (f *classTestTokens) ListForUser(context.Context, string) ([]pat.PATRow, error) {
	return nil, nil
}

func (f *classTestTokens) ListForSelfPage(context.Context, string) ([]pat.PATRow, string, error) {
	return nil, "", nil
}

func (f *classTestTokens) Create(_ context.Context, _, userId, _, _ string) error {
	f.mintedFor = append(f.mintedFor, userId)
	return nil
}

func (f *classTestTokens) Revoke(_ context.Context, id string) error {
	f.revoked = append(f.revoked, id)
	return nil
}

func (f *classTestTokens) LookupById(_ context.Context, id string) (*pat.PATRow, error) {
	return &pat.PATRow{ID: id, UserId: standingTestUser, Label: "ci", Active: true}, nil
}

// classFixture is the web server with every page a person's session reaches
// mounted, and a record of everything those pages can change.
type classFixture struct {
	s        *Server
	mux      *http.ServeMux
	iss      *identity.JWTIssuer
	engine   *classTestEngine
	tokens   *classTestTokens
	passkeys *fakePasskeyAdapter
	device   *fakeDeviceAdapter
	ssoCodes []string
}

func newClassFixture(t *testing.T) *classFixture {
	t.Helper()
	dir := t.TempDir()
	km, err := identity.NewKeyManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := km.Load(); err != nil {
		t.Fatal(err)
	}
	cfg := identity.Config{Enabled: true, BaseURL: "https://identity.test", JWTAudience: "memql", KeyDir: dir}
	iss, err := identity.NewJWTIssuer(km, cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(cfg, slog.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &classFixture{
		s:      s,
		iss:    iss,
		engine: &classTestEngine{rows: &standingTestEngine{}},
		tokens: &classTestTokens{},
		passkeys: &fakePasskeyAdapter{
			rows: map[string][]webauthn.Row{
				standingTestUser: {{ID: classTestPasskey, UserId: standingTestUser, Label: "Laptop", Active: true}},
			},
			routes: map[string][]webauthn.SignInRoute{
				standingTestUser: {
					{ID: classTestPasskey, UserId: standingTestUser, IdentityType: "passkey", Active: true},
					{ID: "v1:identity:identity:mail", UserId: standingTestUser, IdentityType: "magic_link", Active: true},
				},
			},
		},
		device: &fakeDeviceAdapter{row: &devicecode.Row{
			ID:              "v1:identity:deviceCode:dc-class",
			ClientId:        classTestDeviceClient,
			UserCodeHash:    devicecode.HashUserCode(deviceTestUserCode),
			Status:          devicecode.StatusPending,
			ExpiresAt:       time.Now().UTC().Add(10 * time.Minute),
			IntervalSeconds: devicecode.DefaultIntervalSeconds,
			CreatedAt:       time.Now().UTC(),
		}},
	}
	audit := &recordingAudit{}
	s.Store = &identity.Store{Engine: f.engine, Logger: slog.Default()}
	s.SetMeTokens(&MeTokens{Adapter: f.tokens, Issuer: iss, Audit: audit})
	s.SetMePasskeys(&MePasskeys{Adapter: f.passkeys, Issuer: iss, Audit: audit})
	s.SetDeviceFlow(&DeviceFlow{Adapter: f.device, Issuer: iss, Audit: audit})
	s.SetMintSSOAuthCode(func(_ context.Context, in MintSSOAuthCodeInput) (MintSSOAuthCodeResult, error) {
		f.ssoCodes = append(f.ssoCodes, in.UserId)
		return MintSSOAuthCodeResult{Code: "sso-code"}, nil
	})
	f.mux = http.NewServeMux()
	s.Mount(f.mux)
	return f
}

// personToken is a token of the person's own live session.
func (f *classFixture) personToken(t *testing.T) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: standingTestUser, SessionId: standingTestSession, Email: "owner@example.com", Role: "owner",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// adoptIssuer makes this fixture verify another fixture's tokens, for a test
// that mints its tokens once and gives every class a server of its own.
func (f *classFixture) adoptIssuer(iss *identity.JWTIssuer) {
	f.iss = iss
	f.s.meTokens.Issuer, f.s.mePasskeys.Issuer, f.s.deviceFlow.Issuer = iss, iss, iss
}

// classToken is one token of a class that is not a person's own session, and
// the words a failure names it by.
type classToken struct {
	name  string
	token string
}

// otherClassTokens mints one token of every class that is not a person's own
// session, each as favourable to the caller as its class allows.
//
// The two classes whose subject is a person (app_session, badge) name the
// fixture's person, as the real mints do. The two that name a machine name
// one. The last is a class nobody defined, carrying the person's id, an owner
// role and the id of their live session: a route that reads anything but the
// class would take it for them.
func otherClassTokens(t *testing.T, iss *identity.JWTIssuer) []classToken {
	t.Helper()
	now := time.Now().UTC()
	var out []classToken
	keep := func(name, tok string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("mint %s: %v", name, err)
		}
		out = append(out, classToken{name: name, token: tok})
	}
	tok, _, err := iss.IssueAppSessionAccessToken(identity.ServiceAccountIssueInput{
		Subject: standingTestUser, Label: "app-session:run-1",
	}, now)
	keep("an app_session token", tok, err)
	tok, _, err = iss.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{
		UserId: standingTestUser, RoleCeiling: "owner", BadgeIdentityId: "v1:identity:identity:badge-1",
	}, now)
	keep("a badge token", tok, err)
	tok, _, err = iss.IssueServiceAccountAccessToken(identity.ServiceAccountIssueInput{
		Subject: "system:deploy-gate", Label: "deploy-gate",
	}, now)
	keep("a service_account token", tok, err)
	tok, _, err = iss.IssueNodeAccessToken(identity.NodeIssueInput{
		IdentityId: "v1:identity:identity:node-token-1", NodeId: "v1:cluster:node:bff-1", NodeType: "bff",
	}, now)
	keep("a node token", tok, err)
	tok, _, err = iss.IssueAccessToken(identity.IssueInput{
		UserId: standingTestUser, SessionId: standingTestSession, Email: "owner@example.com", Role: "owner",
		Class: "a-class-nobody-defined",
	}, now)
	keep("a token of a class nobody defined", tok, err)
	return out
}

// send drives one request through the mounted routes as a caller that is not a
// browser would: the token as a bearer, and a double-submit pair it chose
// itself. The person's own cookie rides along, as it would if the request came
// from their browser, so a test can say whether the answer touched it.
func (f *classFixture) send(t *testing.T, method, path string, form url.Values, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(CSRFHeader, "chosen-by-the-caller")
	req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: "chosen-by-the-caller"})
	req.AddCookie(&http.Cookie{Name: "memql_admin", Value: f.personToken(t)})
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

// sendSignedOut drives the same request as a visitor with no token at all:
// the double-submit pair, and no bearer and no session cookie. Its answer is
// what a refused token must look like.
func (f *classFixture) sendSignedOut(t *testing.T, method, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set(CSRFHeader, "chosen-by-the-caller")
	req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: "chosen-by-the-caller"})
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

// changed says what the pages changed, or "" when they changed nothing.
func (f *classFixture) changed() string {
	var out []string
	note := func(what string, items []string) {
		if len(items) > 0 {
			out = append(out, what+" "+strings.Join(items, ", "))
		}
	}
	note("minted a personal access token for", f.tokens.mintedFor)
	note("revoked personal access token", f.tokens.revoked)
	note("revoked passkey", f.passkeys.revokes)
	for _, r := range f.passkeys.renames {
		out = append(out, "renamed passkey "+r.ID+" to "+r.Label)
	}
	if f.device.approvedId != "" {
		out = append(out, "approved device "+f.device.approvedId+" as "+f.device.actorAt)
	}
	if f.device.deniedId != "" {
		out = append(out, "denied device "+f.device.deniedId+" as "+f.device.actorAt)
	}
	note("minted a single sign-on code for", f.ssoCodes)
	note("wrote", f.engine.writes())
	return strings.Join(out, "; ")
}

// touchedSessionCookies names the session cookies a response rewrote.
func touchedSessionCookies(rec *httptest.ResponseRecorder) []string {
	var out []string
	for _, c := range rec.Result().Cookies() {
		if c.Name == "memql_admin" || c.Name == "memql_refresh" {
			out = append(out, c.Name)
		}
	}
	return out
}

// EVERY ROUTE THAT CHANGES A PERSON'S ACCOUNT IS CLOSED TO EVERY OTHER CLASS.
func TestOnlyAPersonsOwnSessionChangesTheirAccount(t *testing.T) {
	routes := []struct {
		name string
		path string
		form url.Values
	}{
		{"minting a personal access token", "/me/tokens", url.Values{"label": {"ci"}}},
		{"revoking a personal access token", "/me/tokens/revoke", url.Values{"id": {classTestPAT}}},
		{"ending one session", "/me/devices/sessions/revoke", url.Values{"id": {standingTestSession}}},
		{"signing out everywhere", "/me/devices/revoke-all", url.Values{}},
		{"switching to passkey-only sign-in", "/me/settings/sign-in-policy", url.Values{"policy": {identity.SignInPolicyPasskeyOnly}}},
		{"marking the mailbox shared", "/me/settings/shared-mailbox", url.Values{"shared": {"true"}}},
		{"renaming a passkey", "/me/devices/passkeys/rename", url.Values{"id": {classTestPasskey}, "label": {"renamed"}}},
		{"revoking a passkey", "/me/devices/passkeys/revoke", url.Values{"id": {classTestPasskey}, "confirm": {"yes"}}},
		{"approving a device", "/device", url.Values{"user_code": {deviceTestUserCode}, "action": {"approve"}}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			// The person's own session does it, so a refusal below is the
			// class being refused and not a route that does nothing.
			own := newClassFixture(t)
			own.send(t, http.MethodPost, route.path, route.form, own.personToken(t))
			if own.changed() == "" {
				t.Fatalf("the person's own session changed nothing through POST %s; the fixture proves nothing", route.path)
			}
			signedOut := newClassFixture(t).sendSignedOut(t, http.MethodPost, route.path, route.form)
			if signedOut.Code != http.StatusSeeOther || !strings.HasPrefix(signedOut.Header().Get("Location"), "/login?") {
				t.Fatalf("a visitor with no token got status %d Location %q; the comparison below needs the bounce to sign in",
					signedOut.Code, signedOut.Header().Get("Location"))
			}

			for _, other := range otherClassTokens(t, own.iss) {
				// A fixture of its own, so one class's damage is not read as
				// the next one's. Its issuer is the first fixture's: the
				// tokens were minted before it existed.
				f := newClassFixture(t)
				f.adoptIssuer(own.iss)
				rec := f.send(t, http.MethodPost, route.path, route.form, other.token)
				if did := f.changed(); did != "" {
					t.Errorf("%s, POST %s: status %d, and it %s", other.name, route.path, rec.Code, did)
					continue
				}
				if loc, want := rec.Header().Get("Location"), signedOut.Header().Get("Location"); rec.Code != signedOut.Code || loc != want {
					t.Errorf("%s, POST %s: status %d Location %q, want the bounce to sign in that a signed-out visitor gets (%d %q)",
						other.name, route.path, rec.Code, loc, signedOut.Code, want)
				}
				if touched := touchedSessionCookies(rec); len(touched) > 0 {
					t.Errorf("%s, POST %s: the answer rewrote %v; refusing somebody else's token must not sign the person out",
						other.name, route.path, touched)
				}
			}
		})
	}
}

// THE PAGES THAT SHOW A PERSON'S OWN ROWS ARE CLOSED TO EVERY OTHER CLASS.
//
// The native representation is what MemQL OS asks for, and it carries the rows
// in the answer rather than in a page a browser would have to render.
func TestOnlyAPersonsOwnSessionReadsTheirAccountPages(t *testing.T) {
	f := newClassFixture(t)
	origin := f.s.nativeOrigin(httptest.NewRequest(http.MethodGet, "/me/", nil))
	read := func(path, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", NativeMediaType)
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		return rec
	}
	pages := map[string]string{
		"/me/":        "owner@example.com", // the profile
		"/me/devices": "Laptop",            // their passkeys
		"/device?user_code=" + url.QueryEscape(deviceTestUserCode): classTestDeviceClient, // the approval panel
	}
	for path, theirs := range pages {
		if body := read(path, f.personToken(t)).Body.String(); !strings.Contains(body, theirs) {
			t.Fatalf("GET %s as the person does not show %q; the fixture proves nothing.\nbody=%s", path, theirs, body)
		}
		for _, other := range otherClassTokens(t, f.iss) {
			rec := read(path, other.token)
			body := rec.Body.String()
			if strings.Contains(body, theirs) {
				t.Errorf("%s, GET %s: the page was served, showing %q", other.name, path, theirs)
				continue
			}
			if !strings.Contains(body, `"redirect":"/login?`) {
				t.Errorf("%s, GET %s: status %d body %s, want the bounce to sign in", other.name, path, rec.Code, body)
			}
		}
	}
}

// THE TWO PROBES ANSWER "NOBODY" FOR EVERY OTHER CLASS.
//
// optionalUser decides whether a page that renders either way draws the
// caller's cards. sessionClaims decides whether a visitor to a sign-in page is
// already signed in, and its answer feeds the single sign-on fast path, which
// mints an auth code that redeems into a session with a thirty-day refresh
// window.
func TestTheSignedInProbesAreFalseForEveryOtherClass(t *testing.T) {
	f := newClassFixture(t)
	if f.s.optionalUser(present(f.personToken(t), false)) == nil || !f.s.hasValidSession(present(f.personToken(t), false)) {
		t.Fatal("the person's own session does not read as signed in; the fixture proves nothing")
	}
	for _, other := range otherClassTokens(t, f.iss) {
		for _, asCookie := range []bool{false, true} {
			how := "as a bearer"
			if asCookie {
				how = "as the cookie"
			}
			if claims := f.s.optionalUser(present(other.token, asCookie)); claims != nil {
				t.Errorf("%s %s: the page was given a caller (%s), so it draws that caller's cards", other.name, how, claims.Subject)
			}
			if f.s.hasValidSession(present(other.token, asCookie)) {
				t.Errorf("%s %s: the probe says signed in", other.name, how)
			}
		}
	}
}

// SINGLE SIGN-ON MINTS NOTHING FOR ANOTHER CLASS.
func TestSingleSignOnMintsNoCodeForAnotherClass(t *testing.T) {
	authorize := func(f *classFixture, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, authorizeURL(map[string]string{
			"response_type":         "code",
			"client_id":             dcrClientID,
			"redirect_uri":          dcrRedirectURI,
			"state":                 dcrOAuthState,
			"code_challenge":        ssoCodeChallenge,
			"code_challenge_method": "S256",
		}), nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		f.s.redirectIfAuthenticated("/", f.s.handleAuthorize)(rec, req)
		return rec
	}
	// The relying party is one the store knows, as in sso_authorize_test.go.
	withClient := func(t *testing.T) *classFixture {
		f := newClassFixture(t)
		f.s.Store = &identity.Store{Engine: clientAndStanding{
			client:   &dcrFakeEngine{clientId: dcrClientID, redirectURIs: `["` + dcrRedirectURI + `"]`},
			standing: f.engine,
		}, Logger: slog.Default()}
		return f
	}

	own := withClient(t)
	if rec := authorize(own, own.personToken(t)); len(own.ssoCodes) != 1 || !strings.HasPrefix(rec.Header().Get("Location"), dcrRedirectURI) {
		t.Fatalf("the person's own session was not signed on (status %d, Location %q, codes %v); the fixture proves nothing",
			rec.Code, rec.Header().Get("Location"), own.ssoCodes)
	}

	for _, other := range otherClassTokens(t, own.iss) {
		f := withClient(t)
		f.adoptIssuer(own.iss)
		rec := authorize(f, other.token)
		if len(f.ssoCodes) != 0 {
			t.Errorf("%s: an auth code was minted for %v (status %d, Location %q)", other.name, f.ssoCodes, rec.Code, rec.Header().Get("Location"))
			continue
		}
		if strings.HasPrefix(rec.Header().Get("Location"), dcrRedirectURI) {
			t.Errorf("%s: sent on to the relying party at %q", other.name, rec.Header().Get("Location"))
		}
	}
}

// clientAndStanding answers the registered-client read from one engine and
// everything else, the standing reads among it, from another.
type clientAndStanding struct {
	client   identity.EngineExecutor
	standing identity.EngineExecutor
}

func (e clientAndStanding) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	if strings.HasPrefix(q, "query authSessionByIdSystem(") || strings.HasPrefix(q, "query userByIdSystem(") {
		return e.standing.Execute(ctx, q)
	}
	return e.client.Execute(ctx, q)
}

// THE DECISION, STATED ONCE: sessionStanding refuses every class but a
// person's own, and what it says is a refusal, never "could not check".
func TestSessionStandingRefusesEveryClassButAPersonsOwn(t *testing.T) {
	f := newClassFixture(t)
	verify := func(tok string) *identity.AccessTokenClaims {
		t.Helper()
		claims, err := f.iss.VerifyAccessToken(tok, time.Now().UTC())
		if err != nil {
			t.Fatalf("the test issuer does not verify its own token: %v", err)
		}
		return claims
	}

	if err := f.s.sessionStanding(context.Background(), verify(f.personToken(t))); err != nil {
		t.Fatalf("the person's own live session was refused: %v", err)
	}
	for _, other := range otherClassTokens(t, f.iss) {
		err := f.s.sessionStanding(context.Background(), verify(other.token))
		if err == nil {
			t.Errorf("%s stands as a person's session", other.name)
			continue
		}
		if !verifier.StandingRefused(err) {
			t.Errorf("%s: %v is not a refusal, so a page would answer 503 and invite a retry", other.name, err)
		}
	}

	// AN EMPTY CLASS IS A PERSON'S, AND IT IS THEN HELD TO THE ROWS. Every
	// token identity mints for a person omits the claim, so refusing it would
	// lock everybody out; what makes reading it as a person's safe is that it
	// must then name a live session of an active person.
	t.Run("an empty class is read as a person's and must still name a live session", func(t *testing.T) {
		noSession, _, err := f.iss.IssueAccessToken(identity.IssueInput{UserId: standingTestUser, Role: "owner"}, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		claims := verify(noSession)
		if claims.Class != "" {
			t.Fatalf("a person's token carries class %q; this test is about the omitted claim", claims.Class)
		}
		if err := f.s.sessionStanding(context.Background(), claims); err == nil || !verifier.StandingRefused(err) {
			t.Errorf("a classless token naming no session answered %v, want a refusal", err)
		}
	})

	// A refusal for the class is decided before any row is read: there is no
	// row to read for it, and a slow database must not turn it into a 503.
	t.Run("the class is refused without reading a row", func(t *testing.T) {
		g := newClassFixture(t)
		g.engine.rows.set(func(e *standingTestEngine) { e.unreadable = context.DeadlineExceeded })
		for _, other := range otherClassTokens(t, g.iss) {
			claims, err := g.iss.VerifyAccessToken(other.token, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			if err := g.s.sessionStanding(context.Background(), claims); !verifier.StandingRefused(err) {
				t.Errorf("%s with the rows unreadable: %v, want a refusal", other.name, err)
			}
		}
		if len(g.engine.seen) != 0 {
			t.Errorf("rows were read for a class that has none: %v", g.engine.seen)
		}
	})
}
