package web

import (
	"context"
	"errors"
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
	"github.com/znasllc-io/memql/component/identity/verifier"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// session_standing_test.go -- identity's OWN pages ask whether a session
// still stands (memql#4303, memql#4306).
//
// Identity verifies its own tokens, so none of the mesh nodes' checks run
// here: every /me/* page and the single sign-on fast path ask the question
// themselves (sessionStanding). They asked it wrongly. The session was looked
// up by the BEARER'S HASH, and the row holds the hash of the session's first
// access token only, so the check found a session for the cookie stamped at
// sign-in and for no later token -- and the /me pages' own script calls them
// with a refreshed bearer. A miss, and a failed read, both counted as "not
// revoked".
//
// These replace TestRevokedSessionIsRejectedOnMePages and
// TestRevokedCookieCannotMintAFreshSession, which pinned that behaviour: one
// token per session, and "an unreadable store is not a revocation, so let it
// through".

const (
	standingTestUser    = "v1:identity:user:u1"
	standingTestSession = "sess-web-1"
)

// standingTestEngine answers the two reads the check makes.
type standingTestEngine struct {
	mu             sync.Mutex
	sessionMissing bool
	sessionRevoked bool
	personInactive bool
	personEpoch    int64
	unreadable     error
	hashLookups    int
}

func (e *standingTestEngine) set(change func(*standingTestEngine)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(e)
}

// reset puts the rows back to a live session of an active person.
func (e *standingTestEngine) reset() {
	e.set(func(e *standingTestEngine) {
		e.sessionMissing, e.sessionRevoked, e.personInactive = false, false, false
		e.personEpoch, e.unreadable = 0, nil
	})
}

func (e *standingTestEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	empty := &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}
	node := func(id string, fields map[string]*structpb.Value) (*memqlengine.ExecuteResult, error) {
		fields["id"] = structpb.NewStringValue(id)
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{
			Nodes: []*memqlv1.MemoryNode{{Id: id, Payload: &structpb.Struct{Fields: fields}}},
		}}, nil
	}
	switch {
	case strings.HasPrefix(q, "query authSessionByTokenHash("):
		// The lookup that found a session for its first token only. Counted,
		// so a test can say nothing on this path makes it any more.
		e.hashLookups++
		return empty, nil
	case strings.HasPrefix(q, "query authSessionByIdSystem("):
		if e.unreadable != nil {
			return nil, e.unreadable
		}
		if e.sessionMissing || !strings.Contains(q, standingTestSession) {
			return empty, nil
		}
		fields := map[string]*structpb.Value{"userId": structpb.NewStringValue(standingTestUser)}
		if e.sessionRevoked {
			fields["revokedAt"] = structpb.NewStringValue(time.Now().UTC().Format(time.RFC3339Nano))
		}
		return node("v1:identity:authSession:"+standingTestSession, fields)
	case strings.HasPrefix(q, "query userByIdSystem("):
		if e.unreadable != nil {
			return nil, e.unreadable
		}
		if e.personInactive {
			return empty, nil
		}
		return node(standingTestUser, map[string]*structpb.Value{
			"primaryEmail":    structpb.NewStringValue("owner@example.com"),
			"role":            structpb.NewStringValue("owner"),
			"active":          structpb.NewBoolValue(true),
			"revocationEpoch": structpb.NewNumberValue(float64(e.personEpoch)),
		})
	}
	return empty, nil
}

type standingWebFixture struct {
	s      *Server
	iss    *identity.JWTIssuer
	engine *standingTestEngine
}

func newStandingWebFixture(t *testing.T) *standingWebFixture {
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
	engine := &standingTestEngine{}
	s.Store = &identity.Store{Engine: engine, Logger: slog.Default()}
	s.SetMeTokens(&MeTokens{Issuer: iss})
	return &standingWebFixture{s: s, iss: iss, engine: engine}
}

// token mints one more token of the fixture's session. Every call returns a
// different token; all of them name the same session.
func (f *standingWebFixture) token(t *testing.T) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: standingTestUser, SessionId: standingTestSession, Email: "owner@example.com", Role: "owner",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// present builds a /me request carrying a token either way a browser can.
func present(token string, asCookie bool) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/me/devices", nil)
	if asCookie {
		req.AddCookie(&http.Cookie{Name: "memql_admin", Value: token})
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// EVERY TOKEN OF A REVOKED SESSION IS TURNED AWAY FROM /me, however it arrives.
func TestMePagesTurnAwayEveryTokenOfARevokedSession(t *testing.T) {
	f := newStandingWebFixture(t)
	// The cookie stamped at sign-in, and the bearer the page's script holds
	// after its first refresh: two tokens, one session.
	cookieToken, refreshedBearer := f.token(t), f.token(t)
	if cookieToken == refreshedBearer {
		t.Fatal("the fixture minted the same token twice")
	}
	cases := map[string]*http.Request{
		"the cookie stamped at sign-in":          present(cookieToken, true),
		"a refreshed bearer in the header":       present(refreshedBearer, false),
		"a refreshed token replayed as a cookie": present(refreshedBearer, true),
	}

	for name, req := range cases {
		rec := httptest.NewRecorder()
		if claims, err := f.s.requireUser(rec, req); err != nil || claims == nil {
			t.Fatalf("before the revocation, %s was turned away: %v", name, err)
		}
	}

	f.engine.set(func(e *standingTestEngine) { e.sessionRevoked = true })

	for name, req := range cases {
		rec := httptest.NewRecorder()
		claims, err := f.s.requireUser(rec, req)
		if claims != nil || !errors.Is(err, verifier.ErrSessionRevoked) {
			t.Errorf("%s: requireUser = (%v, %v) -- a revoked session was let onto a /me page", name, claims, err)
			continue
		}
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login?") {
			t.Errorf("%s: status %d Location %q, want a bounce to /login", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if f.engine.hashLookups != 0 {
		t.Errorf("the session was looked up by a bearer's hash %d time(s); that finds a session's first token only", f.engine.hashLookups)
	}
}

// The same decision every other node makes about the same token: a role that
// changed since the mint, and a person who was deactivated, end it here too.
func TestMePagesAskTheWholeQuestion(t *testing.T) {
	// The page says what happened: a role change is not a sign-out.
	const signedOut, accessChanged = "That session was signed out", "Your access changed. Sign in again to continue."
	for _, tc := range []struct {
		name    string
		arrange func(*standingTestEngine)
		want    error
		told    string
	}{
		{"the person's role changed since the token was minted", func(e *standingTestEngine) { e.personEpoch = 1 }, verifier.ErrTokenSuperseded, accessChanged},
		{"the person was deactivated", func(e *standingTestEngine) { e.personInactive = true }, verifier.ErrPersonInactive, signedOut},
		{"the token names a session no row has", func(e *standingTestEngine) { e.sessionMissing = true }, verifier.ErrSessionUnknown, signedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStandingWebFixture(t)
			f.engine.set(tc.arrange)
			rec := httptest.NewRecorder()
			claims, err := f.s.requireUser(rec, present(f.token(t), false))
			if claims != nil || !errors.Is(err, tc.want) {
				t.Fatalf("requireUser = (%v, %v), want %v", claims, err, tc.want)
			}
			if rec.Code != http.StatusSeeOther {
				t.Errorf("status %d, want a bounce to /login", rec.Code)
			}
			to, perr := url.Parse(rec.Header().Get("Location"))
			if perr != nil || to.Path != "/login" || to.Query().Get("flash") != tc.told {
				t.Errorf("bounced to %q, want /login saying %q", rec.Header().Get("Location"), tc.told)
			}
		})
	}

	// It used to pass, "as it does on every node": a badge grant has no session
	// row, so there was nothing to read. On this node nothing pins a class to
	// its surfaces before this question, and every page that asks it acts for
	// the person, so a credential that is not a person's own session is
	// refused (person_session_class_test.go has every class and every page).
	t.Run("a credential that is not a person's session is refused", func(t *testing.T) {
		f := newStandingWebFixture(t)
		f.engine.set(func(e *standingTestEngine) { e.sessionMissing = true; e.personInactive = true })
		badge, _, err := f.iss.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{UserId: standingTestUser, RoleCeiling: "writer"}, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		claims, err := f.iss.VerifyAccessToken(badge, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		err = f.s.sessionStanding(context.Background(), claims)
		if !errors.Is(err, identity.ErrNotAPersonsSession) || !verifier.StandingRefused(err) {
			t.Errorf("a badge grant on a person's page: %v, want the refusal that it is not a person's session", err)
		}
	})
}

// A CHECK THAT CANNOT BE MADE IS NOT A PASS AND NOT A SIGN-OUT.
//
// It used to be a pass: "a database blip must not sign everybody out of their
// own settings page". Nobody is signed out now either -- no cookie is touched
// and there is no bounce to /login -- but the page is not served on the
// strength of a session nobody could check, because failing open means the
// check stops existing exactly when the database is slow.
func TestMePagesNeitherServeNorSignOutWhenTheSessionCannotBeChecked(t *testing.T) {
	f := newStandingWebFixture(t)
	f.engine.set(func(e *standingTestEngine) { e.unreadable = context.DeadlineExceeded })

	rec := httptest.NewRecorder()
	claims, err := f.s.requireUser(rec, present(f.token(t), true))
	if claims != nil || err == nil {
		t.Fatalf("requireUser = (%v, %v): the page was served on a session nobody could check", claims, err)
	}
	if verifier.StandingRefused(err) {
		t.Fatalf("an unreadable row was reported as a refusal: %v", err)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", rec.Code)
	}
	if rec.Header().Get("Location") != "" {
		t.Errorf("bounced to %q: a failed read must not send a signed-in person to sign in", rec.Header().Get("Location"))
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "memql_admin" || c.Name == "memql_refresh" {
			t.Errorf("cookie %s was rewritten on a failed read", c.Name)
		}
	}

	// With no store wired at all there is nothing to ask, which is the same
	// answer: it is not a reason to skip the question.
	f.s.Store = nil
	if err := f.s.sessionStanding(context.Background(), &identity.AccessTokenClaims{SessionId: standingTestSession}); err == nil || verifier.StandingRefused(err) {
		t.Errorf("a server with no store answered %v; it must say the check could not be made", err)
	}
}

// THE SINGLE SIGN-ON FAST PATH DOES NOT MINT FOR A SESSION THAT IS OVER.
//
// redirectIfAuthenticated feeds sessionClaims into the fast path, which mints
// a fresh auth code -- and that code redeems into a relying-party session with
// a 30-day refresh window. A browser holding a revoked but unexpired token
// could therefore convert it into a session LONGER-LIVED than the one it just
// lost, touching neither a mailbox nor a passkey. So the probe answers "not
// signed in" for anything but a session that stands, the unreadable case
// included: declining to skip the sign-in form is the safe reading of "could
// not tell".
func TestTheSignedInProbeIsFalseForAnySessionThatDoesNotStand(t *testing.T) {
	f := newStandingWebFixture(t)
	probe := func() bool { return f.s.hasValidSession(present(f.token(t), true)) }

	if !probe() {
		t.Fatal("a live session does not read as signed in")
	}
	for name, arrange := range map[string]func(*standingTestEngine){
		"revoked":             func(e *standingTestEngine) { e.sessionRevoked = true },
		"no such session":     func(e *standingTestEngine) { e.sessionMissing = true },
		"person deactivated":  func(e *standingTestEngine) { e.personInactive = true },
		"role changed":        func(e *standingTestEngine) { e.personEpoch = 3 },
		"rows cannot be read": func(e *standingTestEngine) { e.unreadable = context.DeadlineExceeded },
	} {
		f.engine.reset()
		f.engine.set(arrange)
		if probe() {
			t.Errorf("%s: the probe still says signed in, so /authorize would mint a fresh session from it", name)
		}
	}
	f.engine.reset()
	if !probe() {
		t.Error("the probe did not recover once the session stood again")
	}
}

// THE CARDS A PAGE RENDERS "IF THERE IS A CALLER" ARE NOT RENDERED FOR A
// SESSION THAT IS OVER.
//
// /me/ and /me/settings render either way and carry cards drawn from the
// caller's own row: who can enter the account, and what they agreed to.
// optionalUser decides whether there is a caller. It verified the token's
// signature and nothing else, so a revoked session's cookie kept drawing
// those cards for the rest of the token's life, on the page a person opens to
// confirm that "sign out everywhere" worked.
//
// An unreadable row reads as no caller too: the page still renders, without
// the cards, which is what it does for somebody whose token has expired.
func TestTheOptionalCallerIsNobodyWhenTheSessionDoesNotStand(t *testing.T) {
	f := newStandingWebFixture(t)
	caller := func() *identity.AccessTokenClaims { return f.s.optionalUser(present(f.token(t), true)) }

	if caller() == nil {
		t.Fatal("a live session has no caller")
	}
	for name, arrange := range map[string]func(*standingTestEngine){
		"revoked":             func(e *standingTestEngine) { e.sessionRevoked = true },
		"no such session":     func(e *standingTestEngine) { e.sessionMissing = true },
		"person deactivated":  func(e *standingTestEngine) { e.personInactive = true },
		"role changed":        func(e *standingTestEngine) { e.personEpoch = 2 },
		"rows cannot be read": func(e *standingTestEngine) { e.unreadable = context.DeadlineExceeded },
	} {
		f.engine.reset()
		f.engine.set(arrange)
		if claims := caller(); claims != nil {
			t.Errorf("%s: the page was given a caller (%s), so it draws that person's cards", name, claims.Subject)
		}
	}
	f.engine.reset()
	if caller() == nil {
		t.Error("the caller did not come back once the session stood again")
	}
}
