package http

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/enrolment"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// routes_standing_test.go -- identity's own bearer routes act only for a
// session that still stands.
//
// THE FAULT. The identity node verifies its own tokens, so none of the other
// nodes' checks run in front of these handlers. Two of them verified the
// token's signature and went ahead:
//
//   - POST /pair/codes minted a pairing code, which a machine redeems for a
//     worker token that lives until somebody revokes it;
//   - POST /auth/webauthn/register/* registered a passkey, a new way into the
//     account that outlives the session it came from.
//
// So a token of a session the person had just ended with "sign out
// everywhere" could still, for the rest of its fifteen minutes, pair a
// machine or enrol a passkey. Measured on main before the fix: 200 and a
// pairing code written; 200 and a registration challenge issued.
//
// Every case below runs two tokens of ONE session where it matters: the
// session's first, and a later one. The fault this follows from was a check
// that found a session for its first token only.

// pairStandingEngine is the caller of POST /pair/codes as the store reads
// them: a session row and a person's row, both controllable, and every write
// recorded.
type pairStandingEngine struct {
	rows   badgeStubEngine
	writes []string
}

func (e *pairStandingEngine) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	empty := &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}
	switch {
	case strings.Contains(q, "authSessionByIdSystem"):
		return e.rows.Execute(ctx, q)
	case strings.Contains(q, "userByIdSystem"):
		if e.rows.standingFailure != nil {
			return nil, e.rows.standingFailure
		}
		if e.rows.personInactive {
			return empty, nil
		}
		// An owner: fleet enrolment is theirs to do, so nothing but the
		// session decides these cases.
		return e.rows.node(map[string]any{"id": badgeTerminalUser, "active": true, "role": "owner",
			"revocationEpoch": float64(e.rows.personEpoch)})
	case strings.HasPrefix(strings.TrimSpace(q), "mutation"):
		e.writes = append(e.writes, q)
		return empty, nil
	}
	return empty, nil
}

func drivePairCreate(s *Server, bearer string) (*httptest.ResponseRecorder, PairCreateResponse) {
	req := httptest.NewRequest(http.MethodPost, "https://identity.test/pair/codes", strings.NewReader(`{"clusterUrl":"https://api.test"}`))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	s.handlePairCreate(rec, req)
	var resp PairCreateResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp
}

// standingCases are the four refusals and the one non-answer, shared by the
// two routes. Each names what happened to the session, the status a caller
// gets and the code it can branch on.
var standingCases = []struct {
	name    string
	arrange func(*badgeStubEngine)
	status  int
	code    string
}{
	{"the session was revoked", func(e *badgeStubEngine) { e.sessionRevoked = true }, http.StatusUnauthorized, "session_revoked"},
	{"the token names a session no row has", func(e *badgeStubEngine) { e.sessionMissing = true }, http.StatusUnauthorized, "session_not_found"},
	{"the person was deactivated", func(e *badgeStubEngine) { e.personInactive = true }, http.StatusUnauthorized, "account_not_active"},
	{"the person's role changed since the token was minted", func(e *badgeStubEngine) { e.personEpoch = 1 }, http.StatusUnauthorized, "token_revoked"},
	// Not a verdict on the token, and not a pass either.
	{"the rows cannot be read", func(e *badgeStubEngine) { e.standingFailure = errors.New("statement timeout") }, http.StatusServiceUnavailable, "session_check_unavailable"},
}

func TestAPairingCodeIsMintedOnlyOnASessionThatStands(t *testing.T) {
	t.Run("a live session mints, on its first token and on a later one", func(t *testing.T) {
		s := newBadgeGrantTestServer(t, &badgeStubEngine{})
		e := &pairStandingEngine{}
		s.Store.Engine = e
		for _, bearer := range []string{mintTerminalBearer(t, s, "owner"), mintTerminalBearer(t, s, "owner")} {
			rec, resp := drivePairCreate(s, bearer)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.NotEmpty(t, resp.PlainCode)
		}
		require.Len(t, e.writes, 2)
	})

	for _, tc := range standingCases {
		t.Run(tc.name, func(t *testing.T) {
			s := newBadgeGrantTestServer(t, &badgeStubEngine{})
			e := &pairStandingEngine{}
			s.Store.Engine = e
			first, later := mintTerminalBearer(t, s, "owner"), mintTerminalBearer(t, s, "owner")
			require.NotEqual(t, first, later)
			tc.arrange(&e.rows)

			for name, bearer := range map[string]string{"the session's first token": first, "a later token": later} {
				rec, resp := drivePairCreate(s, bearer)
				require.Equal(t, tc.status, rec.Code, "%s: body=%s", name, rec.Body.String())
				require.Equal(t, tc.code, resp.ErrorCode, name)
				require.Empty(t, resp.PlainCode, "%s: a code left the server", name)
				if tc.status == http.StatusServiceUnavailable {
					require.NotEmpty(t, rec.Header().Get("Retry-After"), "a check that could not be made is retried, so the answer says when")
				}
			}
			require.Empty(t, e.writes, "a pairing code was written for a session that does not stand")
		})
	}
}

// drivePasskeyBegin starts a registration under a bearer and decodes the reply.
func drivePasskeyBegin(t *testing.T, s *Server, bearer string) (*httptest.ResponseRecorder, WebAuthnRegisterBeginResponse) {
	t.Helper()
	rec := drivePasskey(t, s, "/auth/webauthn/register/begin", bearer, WebAuthnRegisterBeginRequest{}, s.handleWebAuthnRegisterBegin)
	var resp WebAuthnRegisterBeginResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp
}

func arrangePasskeyRows(e *passkeyStubEngine, change func(*badgeStubEngine)) {
	var want badgeStubEngine
	change(&want)
	e.sessionRevoked, e.sessionMissing, e.standingFailure = want.sessionRevoked, want.sessionMissing, want.standingFailure
	e.noPerson = want.personInactive
	if want.personEpoch != 0 {
		e.user = map[string]any{"id": passkeyTestUserId, "revocationEpoch": float64(want.personEpoch)}
	}
}

func TestAPasskeyIsEnrolledOnlyOnASessionThatStands(t *testing.T) {
	t.Run("a live session begins, on its first token and on a later one", func(t *testing.T) {
		s := newPasskeyTestServer(t, &passkeyStubEngine{})
		for _, bearer := range []string{mintPasskeyBearer(t, s, passkeyTestUserId, "writer"), mintPasskeyBearer(t, s, passkeyTestUserId, "writer")} {
			rec, resp := drivePasskeyBegin(t, s, bearer)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.NotEmpty(t, resp.ChallengeId)
		}
	})

	for _, tc := range standingCases {
		t.Run(tc.name, func(t *testing.T) {
			engine := &passkeyStubEngine{}
			s := newPasskeyTestServer(t, engine)
			audit := &capturingAudit{}
			s.Audit = audit
			first, later := mintPasskeyBearer(t, s, passkeyTestUserId, "writer"), mintPasskeyBearer(t, s, passkeyTestUserId, "writer")
			arrangePasskeyRows(engine, tc.arrange)

			for name, bearer := range map[string]string{"the session's first token": first, "a later token": later} {
				rec, resp := drivePasskeyBegin(t, s, bearer)
				require.Equal(t, tc.status, rec.Code, "%s: body=%s", name, rec.Body.String())
				require.Equal(t, tc.code, resp.ErrorCode, name)
				require.Empty(t, resp.ChallengeId, "%s: a registration challenge was issued", name)
				require.Nil(t, resp.CreationOptions, name)
			}

			// A refusal is on the audit trail with its reason, like every
			// other refusal of this ceremony. A check that could not be made
			// decided nothing, so it is not recorded as a blocked attempt.
			blocked := 0
			for _, ev := range audit.all() {
				if ev.Action == "passkey_registration_challenge_denied" && ev.Outcome == identity.AuditOutcomeBlocked {
					require.Equal(t, tc.code, ev.FailureReason)
					require.Equal(t, passkeyTestUserId, ev.ActorUserId)
					blocked++
				}
			}
			if tc.status == http.StatusUnauthorized {
				require.Equal(t, 2, blocked, "each refused attempt is audited")
			} else {
				require.Zero(t, blocked, "an unreadable row is not a blocked attempt")
			}
		})
	}
}

// A CEREMONY HAS TWO STEPS AND BOTH ASK. A session revoked after the challenge
// was issued does not get to finish: begin and finish each come through the
// same gate, and no credential row is written.
func TestASessionRevokedMidCeremonyDoesNotFinishEnrolling(t *testing.T) {
	engine := &passkeyStubEngine{}
	s := newPasskeyTestServer(t, engine)
	bearer := mintPasskeyBearer(t, s, passkeyTestUserId, "writer")
	authenticator := newHTTPSoftwareAuthenticator(t)

	beginRec, begin := drivePasskeyBegin(t, s, bearer)
	require.Equal(t, http.StatusOK, beginRec.Code, beginRec.Body.String())

	// "Sign out everywhere", from another device, between the two steps.
	engine.sessionRevoked = true
	engine.mutations = nil

	rec := drivePasskey(t, s, "/auth/webauthn/register/finish", bearer, WebAuthnRegisterFinishRequest{
		ChallengeId: begin.ChallengeId,
		Credential:  authenticator.create(begin.CreationOptions.Response.Challenge.String()),
	}, s.handleWebAuthnRegisterFinish)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	var resp WebAuthnRegisterFinishResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "session_revoked", resp.ErrorCode)
	require.Empty(t, engine.mutations, "a passkey was written for a session that had been signed out")
}

// AN ENROLMENT TOKEN IS NOT A SESSION AND IS NOT ASKED ABOUT ONE. It is the
// authority for somebody who has no session yet, which is its whole purpose,
// so the session check must not reach that arm: a first passkey has to be
// obtainable with no sign-in at all.
func TestAnEnrolmentTokenIsNotAskedAboutASession(t *testing.T) {
	plain, hash, err := enrolment.Mint()
	require.NoError(t, err)
	engine := &passkeyStubEngine{
		user:      map[string]any{"id": passkeyTestUserId, "primaryEmail": "op@example.test"},
		enrolment: enrolmentRow(hash, nil),
		// Any session this could be asked about would be refused.
		sessionMissing: true,
	}
	s := newPasskeyTestServer(t, engine)

	rec := driveWithScheme(t, s, "/auth/webauthn/register/begin", "Enrolment "+plain,
		WebAuthnRegisterBeginRequest{}, s.handleWebAuthnRegisterBegin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, q := range engine.queries {
		require.NotContains(t, q, "authSessionByIdSystem", "an enrolment token was asked about a session it does not have")
	}
}

// EVERY BEARER ROUTE HERE ASKS, AND A NEW ONE CANNOT FORGET.
//
// requireBearer verifies a signature. Whether the session behind the token
// still stands is a second question, and the check went missing on two routes
// because asking it was something each caller had to remember. So this reads
// the package's source: a function that calls requireBearer must also call
// sessionStands, and nothing but requireBearer verifies an access token.
//
// One function is exempt by name, and the exemption is tied to the check it
// makes instead: remove that check and this fails too.
func TestEveryBearerRouteAsksWhetherTheSessionStands(t *testing.T) {
	// passkeyActorAt (behind browserPasskeyActor and pagePasskeyActor) asks
	// MORE than sessionStands does: the browser's own refresh cookie must
	// name the same unrevoked, unexpired session (browserSessionMatches), the
	// person must be active, and the token's counter must equal the row's.
	exempt := map[string]string{"passkeyActorAt": "browserSessionMatches"}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	var verifiers, askers []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			calls := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						calls[sel.Sel.Name] = true
					}
				}
				return true
			})
			if calls["VerifyAccessToken"] {
				verifiers = append(verifiers, fn.Name.Name)
			}
			if !calls["requireBearer"] {
				continue
			}
			askers = append(askers, fn.Name.Name)
			if instead, ok := exempt[fn.Name.Name]; ok {
				require.True(t, calls[instead], "%s (%s) is exempt because it calls %s, and no longer does", fn.Name.Name, name, instead)
				continue
			}
			require.True(t, calls["sessionStands"],
				"%s (%s) calls requireBearer and never asks whether the session still stands.\n"+
					"requireBearer checks a signature and nothing else: a token of a revoked session, of a deactivated\n"+
					"person, or one older than a role change passes it. Call requireStandingBearer instead, or call\n"+
					"sessionStands and write the route's own refusal (session_standing.go).", fn.Name.Name, name)
		}
	}
	sort.Strings(verifiers)
	sort.Strings(askers)
	require.Equal(t, []string{"requireBearer"}, verifiers,
		"an access token is verified in one place in this package, so that there is one place to ask what follows")
	// The routes as they stand. A new caller of requireBearer lands here; say
	// what it is in the comment above the handler, then add it.
	require.Equal(t, []string{"handleBadgeGrant", "passkeyActorAt", "requirePasskeyEnroller", "requireStandingBearer"}, askers)
}
