package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/badge"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/identity/webauthn"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// person_session_class_test.go -- identity's bearer routes act only for a
// person's OWN signed-in session.
//
// THE FAULT. The identity node verifies its own tokens, and its signature
// check reads nothing about a token's class. sessionStands, the one question
// every bearer route here asks after the signature, answered "stands" for
// every class but a person's own: such a token "has no row to read and
// passes ... whether such a class may use a given route is that route's own
// decision". Three routes made that decision themselves (passkey enrolment,
// the badge grant, a Callkey approval). POST /pair/codes did not, so a token
// that is not a session at all was a session there.
//
// Measured on main before the fix, with an app-session token whose subject is
// an owner (the credential a local app runs under: read/query-pinned, eight
// hours at most) and with a badge grant for the same person: 200, a pairing
// code in the body and the code's row written. A machine redeems that code for
// a worker token that lives until somebody revokes it, so a pinned short-lived
// credential became a standing one.
//
// The other three routes already refused; their cases below are regression
// tests, and they say so.

// classToken is one token that is NOT a person's own session, named for a
// failure message.
type classToken struct {
	name  string
	token string
}

// otherClassTokens mints one token of each class that is not a person's own
// session, every one of them a token this issuer signed and VerifyAccessToken
// accepts. person is the subject where the class carries a person's id:
//
//   - an app session's subject is the person who owns the machine;
//   - a badge grant's subject is the operator who tapped;
//   - a service account and a node carry ids of their own;
//   - the last is a class nobody defined, carrying everything a person's token
//     carries (their id, their live session id, a role). No mint produces it
//     today. It is here so that a class added later is refused until somebody
//     decides otherwise.
func otherClassTokens(t *testing.T, iss *identity.JWTIssuer, person, session string) []classToken {
	t.Helper()
	now := time.Now().UTC()
	must := func(token string, _ time.Time, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return token
	}
	return []classToken{
		{"an app_session token", must(iss.IssueAppSessionAccessToken(identity.ServiceAccountIssueInput{
			Subject: person, Label: "app-session:run-1"}, now))},
		{"a badge token", must(iss.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{
			UserId: person, RoleCeiling: "owner", BadgeIdentityId: "v1:identity:identity:bdg-class"}, now))},
		{"a service_account token", must(iss.IssueServiceAccountAccessToken(identity.ServiceAccountIssueInput{
			Subject: "system:deploy-gate", Label: "deploy-gate"}, now))},
		{"a node token", must(iss.IssueNodeAccessToken(identity.NodeIssueInput{
			IdentityId: "v1:identity:identity:node-token-1", NodeId: "bff-1", NodeType: "bff"}, now))},
		{"a token of a class nobody defined", must(iss.IssueAccessToken(identity.IssueInput{
			UserId: person, SessionId: session, Role: "owner", Class: "a-class-nobody-defined"}, now))},
	}
}

// setsNoCookie fails when a refusal set a cookie. These routes answer JSON and
// set none, so a Set-Cookie on a refusal could only rewrite the person's own:
// it would sign their browser out because somebody else's token was refused,
// which is what the admin console's refusals used to do. It passes on main;
// it is here so a later change to how these routes refuse cannot start.
func setsNoCookie(t *testing.T, who string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if set := rec.Header().Values("Set-Cookie"); len(set) != 0 {
		t.Errorf("%s: the refusal set %v; refusing somebody else's token must leave the person's cookies alone", who, set)
	}
}

// classPairEngine is pairStandingEngine with one thing made honest for these
// cases: a person's row is found only by that person's id. The embedded stub
// answers an owner whoever is asked for, which would let a service account's
// or a node's subject read as an owner and say nothing about the class.
type classPairEngine struct {
	pairStandingEngine
	reads []string
}

func (e *classPairEngine) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	if !strings.HasPrefix(strings.TrimSpace(q), "mutation") {
		e.reads = append(e.reads, q)
	}
	if strings.Contains(q, "userByIdSystem") && !strings.Contains(q, "kiosk-7") {
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}, nil
	}
	return e.pairStandingEngine.Execute(ctx, q)
}

func newClassPairServer(t *testing.T) (*Server, *classPairEngine) {
	t.Helper()
	s := newBadgeGrantTestServer(t, &badgeStubEngine{})
	e := &classPairEngine{}
	s.Store.Engine = e
	return s, e
}

func TestAPairingCodeIsMintedOnlyOnAPersonsOwnSession(t *testing.T) {
	t.Run("the person's own session mints", func(t *testing.T) {
		s, e := newClassPairServer(t)
		rec, resp := drivePairCreate(s, mintTerminalBearer(t, s, "owner"))
		if rec.Code != http.StatusOK || resp.PlainCode == "" || len(e.writes) != 1 {
			t.Fatalf("status %d, code %q, %d writes: the control must mint, or the cases below prove nothing (body %s)",
				rec.Code, resp.PlainCode, len(e.writes), rec.Body.String())
		}
	})

	s, _ := newClassPairServer(t)
	for _, tok := range otherClassTokens(t, s.Issuer, badgeTerminalUser, badgeTerminalSession) {
		t.Run(tok.name, func(t *testing.T) {
			s2, e := newClassPairServer(t)
			s2.Issuer = s.Issuer
			rec, resp := drivePairCreate(s2, tok.token)
			if resp.PlainCode != "" {
				t.Errorf("%s: status %d and a pairing code left the server", tok.name, rec.Code)
			}
			if len(e.writes) != 0 {
				t.Errorf("%s: it wrote %s", tok.name, strings.Join(e.writes, "; "))
			}
			if rec.Code != http.StatusForbidden || resp.ErrorCode != "caller_class_rejected" {
				t.Errorf("%s: status %d code %q, want 403 caller_class_rejected (body %s)",
					tok.name, rec.Code, resp.ErrorCode, rec.Body.String())
			}
			if len(e.reads) != 0 {
				t.Errorf("%s: the class is on the token, so refusing it reads no row; it read %s",
					tok.name, strings.Join(e.reads, "; "))
			}
			setsNoCookie(t, tok.name, rec)
		})
	}
}

// Regression: this route already refused every other class, with its own code
// (requirePasskeyEnroller). Kept so the refusal survives the shared check.
func TestAPasskeyIsEnrolledOnlyOnAPersonsOwnSession(t *testing.T) {
	engine := &passkeyStubEngine{}
	s := newPasskeyTestServer(t, engine)
	audit := &capturingAudit{}
	s.Audit = audit

	rec, resp := drivePasskeyBegin(t, s, mintPasskeyBearer(t, s, passkeyTestUserId, "writer"))
	if rec.Code != http.StatusOK || resp.ChallengeId == "" {
		t.Fatalf("status %d: the person's own session must begin a registration (body %s)", rec.Code, rec.Body.String())
	}

	for _, tok := range otherClassTokens(t, s.Issuer, passkeyTestUserId, passkeyTestSession) {
		t.Run(tok.name, func(t *testing.T) {
			for _, step := range []struct {
				path    string
				handler http.HandlerFunc
				body    any
			}{
				{"/auth/webauthn/register/begin", s.handleWebAuthnRegisterBegin, WebAuthnRegisterBeginRequest{}},
				{"/auth/webauthn/register/finish", s.handleWebAuthnRegisterFinish, WebAuthnRegisterFinishRequest{ChallengeId: "any"}},
			} {
				before := len(engine.mutations)
				rec := drivePasskey(t, s, step.path, tok.token, step.body, step.handler)
				var resp WebAuthnRegisterBeginResponse
				_ = json.Unmarshal(rec.Body.Bytes(), &resp)
				if rec.Code != http.StatusForbidden || resp.ErrorCode != "caller_class_rejected" {
					t.Errorf("%s, POST %s: status %d code %q, want 403 caller_class_rejected (body %s)",
						tok.name, step.path, rec.Code, resp.ErrorCode, rec.Body.String())
				}
				if resp.ChallengeId != "" {
					t.Errorf("%s, POST %s: a registration challenge was issued", tok.name, step.path)
				}
				if len(engine.mutations) != before {
					t.Errorf("%s, POST %s: it wrote %s", tok.name, step.path, strings.Join(engine.mutations[before:], "; "))
				}
				setsNoCookie(t, tok.name+", POST "+step.path, rec)
			}
		})
	}
}

// Regression: this route already refused every other class, with its own code
// (handleBadgeGrant: no chaining of grants, no machine class at a station).
func TestABadgeGrantIsMintedOnlyOnAPersonsOwnSession(t *testing.T) {
	const badgeId = "04:A3:1B:9C"
	hash := badge.HashBadgeId(badgeId)
	rows := map[string]map[string]any{hash: badgeRow("v1:identity:identity:bdg-1", "v1:identity:user:op-1", true, hash)}

	s := newBadgeGrantTestServer(t, &badgeStubEngine{rows: rows})
	rec := driveBadgeGrant(t, s, mintTerminalBearer(t, s, "writer"), BadgeGrantRequest{BadgeId: badgeId})
	if rec.Code != http.StatusOK || decodeBadgeGrant(t, rec).AccessToken == "" {
		t.Fatalf("status %d: the terminal's own session must mint a grant (body %s)", rec.Code, rec.Body.String())
	}

	for _, tok := range otherClassTokens(t, s.Issuer, badgeTerminalUser, badgeTerminalSession) {
		t.Run(tok.name, func(t *testing.T) {
			rec := driveBadgeGrant(t, s, tok.token, BadgeGrantRequest{BadgeId: badgeId})
			resp := decodeBadgeGrant(t, rec)
			if rec.Code != http.StatusForbidden || resp.ErrorCode != "terminal_class_rejected" {
				t.Errorf("%s: status %d code %q, want 403 terminal_class_rejected (body %s)",
					tok.name, rec.Code, resp.ErrorCode, rec.Body.String())
			}
			if resp.AccessToken != "" {
				t.Errorf("%s: an operator grant left the server", tok.name)
			}
			setsNoCookie(t, tok.name, rec)
		})
	}
}

// Regression: a Callkey approval already refused every other class
// (browserPasskeyActor), even on the person's own browser with their session
// cookie on the request, which is the strongest position such a token can be
// presented from.
func TestACallkeyApprovalIsBegunOnlyOnAPersonsOwnSession(t *testing.T) {
	a := newHTTPSoftwareAuthenticator(t)
	a.origin = "https://os.test"
	s, e := newPasskeyLoginServer(t, loginPasskeyRow(a, passkeyTestUserId, 0, true))
	e.user["active"] = true
	s.Store.Engine = callkeyBrowserEngine{e}
	c, err := s.webauthnCeremony()
	if err != nil {
		t.Fatalf("ceremony: %v", err)
	}
	begin := func(token string) *httptest.ResponseRecorder {
		id, err := c.StartCallkeyRequest(webauthn.CallkeyHandoff{Action: "access", Origin: "https://calls.example", SiteID: "test-site"})
		if err != nil {
			t.Fatalf("start a Callkey request: %v", err)
		}
		raw, _ := json.Marshal(map[string]string{"requestId": id})
		req := httptest.NewRequest(http.MethodPost, "https://os.test/auth/webauthn/callkey", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", "https://os.test")
		req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: "local-fixture-cookie"})
		rec := httptest.NewRecorder()
		s.handleCallkeyBegin(rec, req)
		return rec
	}

	own, _, err := s.Issuer.IssueAccessToken(identity.IssueInput{UserId: passkeyTestUserId, SessionId: "fixture-session"}, time.Now().UTC())
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if rec := begin(own); rec.Code != http.StatusOK {
		t.Fatalf("status %d: the person's own session must begin an approval (body %s)", rec.Code, rec.Body.String())
	}

	for _, tok := range otherClassTokens(t, s.Issuer, passkeyTestUserId, "fixture-session") {
		t.Run(tok.name, func(t *testing.T) {
			rec := begin(tok.token)
			var resp struct {
				ErrorCode   string `json:"errorCode"`
				ChallengeId string `json:"challengeId"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "session_required") {
				t.Errorf("%s: status %d, want 403 session_required (body %s)", tok.name, rec.Code, rec.Body.String())
			}
			if resp.ChallengeId != "" {
				t.Errorf("%s: an approval challenge was issued", tok.name)
			}
			setsNoCookie(t, tok.name, rec)
		})
	}
}

// The shared question itself. Every bearer route in this package asks it
// (TestEveryBearerRouteAsksWhetherTheSessionStands), so what it answers for a
// class is what a route added later gets without deciding anything.
func TestSessionStandsRefusesEveryClassButAPersonsOwn(t *testing.T) {
	s, e := newClassPairServer(t)
	ctx := context.Background()
	verify := func(token string) *identity.AccessTokenClaims {
		t.Helper()
		claims, err := s.Issuer.VerifyAccessToken(token, time.Now().UTC())
		if err != nil {
			t.Fatalf("the issuer must accept its own token: %v", err)
		}
		return claims
	}

	if err := s.sessionStands(ctx, verify(mintTerminalBearer(t, s, "owner"))); err != nil {
		t.Fatalf("a person's own live session must stand: %v", err)
	}

	for _, tok := range otherClassTokens(t, s.Issuer, badgeTerminalUser, badgeTerminalSession) {
		err := s.sessionStands(ctx, verify(tok.token))
		if err == nil {
			t.Errorf("%s: sessionStands says it stands", tok.name)
			continue
		}
		if !verifier.StandingRefused(err) {
			t.Errorf("%s: %v, want a refusal, not a check that could not be made", tok.name, err)
		}
	}

	t.Run("the class is refused without reading a row, readable or not", func(t *testing.T) {
		e.reads = nil
		e.rows.standingFailure = errors.New("statement timeout")
		defer func() { e.rows.standingFailure = nil }()
		for _, tok := range otherClassTokens(t, s.Issuer, badgeTerminalUser, badgeTerminalSession) {
			if err := s.sessionStands(ctx, verify(tok.token)); !verifier.StandingRefused(err) {
				t.Errorf("%s: %v; a class this route never admits is not a reason to retry", tok.name, err)
			}
		}
		if len(e.reads) != 0 {
			t.Errorf("refusing a class read %s", strings.Join(e.reads, "; "))
		}
	})

	t.Run("an empty class is a person's, and is still held to the rows", func(t *testing.T) {
		// Every token minted for a person omits the claim, so empty cannot
		// mean "refuse". What keeps that from being a way in is the row check
		// that follows: a token with no class and no session names no session
		// on record.
		claims := verify(mintTerminalBearer(t, s, "owner"))
		if claims.Class != "" {
			t.Fatalf("a person's token carries class %q; the decision below is about the empty one", claims.Class)
		}
		noSession, _, err := s.Issuer.IssueAccessToken(identity.IssueInput{UserId: badgeTerminalUser, Role: "owner"}, time.Now().UTC())
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		if err := s.sessionStands(ctx, verify(noSession)); !errors.Is(err, verifier.ErrSessionUnknown) {
			t.Errorf("no class and no session: %v, want the refusal for a session no row has", err)
		}
		e.rows.sessionRevoked = true
		defer func() { e.rows.sessionRevoked = false }()
		if err := s.sessionStands(ctx, claims); !errors.Is(err, verifier.ErrSessionRevoked) {
			t.Errorf("no class and a revoked session: %v, want the revocation", err)
		}
	})
}
