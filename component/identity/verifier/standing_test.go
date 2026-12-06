package verifier_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/metrics"
)

// standing_test.go -- whether a credential the verifier accepted still stands.
//
// What these pin is the decision and the two seams in this package that make
// it. The same decision over real rows, through a node's real chain and across
// two replicas, is in component/identity (the reads), component/grpc (rotation
// and open streams) and app (the node's wiring).

const (
	standingUser    = "v1:identity:user:harry"
	standingSession = "sess-1"
)

// standingRows is a StandingSource over two maps, counting what it is asked.
type standingRows struct {
	mu sync.Mutex

	revoked    map[string]bool  // session id -> revoked; absent = no such row
	epochs     map[string]int64 // user id -> counter; absent = no active person
	sessionErr error
	personErr  error

	sessionReads int
	personReads  int
}

func liveRows() *standingRows {
	return &standingRows{
		revoked: map[string]bool{standingSession: false},
		epochs:  map[string]int64{standingUser: 0},
	}
}

func (r *standingRows) SessionRevocation(_ context.Context, sessionId string) (bool, bool, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionReads++
	if r.sessionErr != nil {
		return false, false, "", r.sessionErr
	}
	revoked, found := r.revoked[sessionId]
	return found, revoked, "", nil
}

func (r *standingRows) PersonStanding(_ context.Context, userId string) (bool, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.personReads++
	if r.personErr != nil {
		return false, 0, r.personErr
	}
	epoch, found := r.epochs[userId]
	return found, epoch, nil
}

func (r *standingRows) reads() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionReads, r.personReads
}

func TestTheStandingDecision(t *testing.T) {
	credential := verifier.SessionCredential{UserId: standingUser, SessionId: standingSession, RevocationEpoch: 2}
	for _, tc := range []struct {
		name    string
		arrange func(*standingRows, *verifier.SessionCredential)
		want    error // nil = stands
		// unavailable: the check could not be made, which is neither.
		unavailable bool
	}{
		{name: "a live session of an active person at the current counter stands",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) { r.epochs[standingUser] = 2 }},
		{name: "a token minted AFTER the person's last change stands too",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) { r.epochs[standingUser] = 1 }},
		{name: "a revoked session is refused",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) { r.revoked[standingSession] = true },
			want:    verifier.ErrSessionRevoked},
		{name: "a session no row has is refused",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) { delete(r.revoked, standingSession) },
			want:    verifier.ErrSessionUnknown},
		{name: "a token that names no session is refused",
			arrange: func(_ *standingRows, c *verifier.SessionCredential) { c.SessionId = "  " },
			want:    verifier.ErrSessionUnknown},
		{name: "a person nobody can find active is refused",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) { delete(r.epochs, standingUser) },
			want:    verifier.ErrPersonInactive},
		{name: "a token minted before the person's role changed is refused",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) { r.epochs[standingUser] = 3 },
			want:    verifier.ErrTokenSuperseded},
		{name: "a revoked session is the reason given even when the person changed too",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) {
				r.revoked[standingSession] = true
				r.epochs[standingUser] = 9
			},
			want: verifier.ErrSessionRevoked},
		{name: "a session row that cannot be read is NOT a verdict",
			arrange:     func(r *standingRows, _ *verifier.SessionCredential) { r.sessionErr = errors.New("connection reset") },
			unavailable: true},
		{name: "a person row that cannot be read is NOT a verdict",
			arrange: func(r *standingRows, _ *verifier.SessionCredential) {
				r.epochs[standingUser] = 2
				r.personErr = errors.New("statement timeout")
			},
			unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, c := liveRows(), credential
			tc.arrange(rows, &c)
			err := verifier.SessionStanding{Source: rows}.Check(context.Background(), c)
			switch {
			case tc.unavailable:
				require.Error(t, err)
				assert.False(t, verifier.StandingRefused(err), "an unreadable row must never read as a refusal: %v", err)
				var unavailable *verifier.StandingUnavailableError
				assert.ErrorAs(t, err, &unavailable)
			case tc.want == nil:
				require.NoError(t, err)
			default:
				require.ErrorIs(t, err, tc.want)
				assert.True(t, verifier.StandingRefused(err))
			}
		})
	}

	t.Run("a token that names no session costs no read", func(t *testing.T) {
		rows := liveRows()
		err := verifier.SessionStanding{Source: rows}.Check(context.Background(), verifier.SessionCredential{UserId: standingUser})
		require.ErrorIs(t, err, verifier.ErrSessionUnknown)
		sessions, people := rows.reads()
		assert.Zero(t, sessions+people)
	})
	t.Run("a revoked session is not followed by a read of the person", func(t *testing.T) {
		rows := liveRows()
		rows.revoked[standingSession] = true
		require.ErrorIs(t, verifier.SessionStanding{Source: rows}.Check(context.Background(), credential), verifier.ErrSessionRevoked)
		_, people := rows.reads()
		assert.Zero(t, people)
	})
	t.Run("no source is a check that cannot be made", func(t *testing.T) {
		err := verifier.SessionStanding{}.Check(context.Background(), credential)
		require.Error(t, err)
		assert.False(t, verifier.StandingRefused(err))
	})
}

// A status a client can act on: a refusal tells it the credential is gone, an
// unreadable row tells it to try again. The two must never be confused, in
// either direction.
func TestAFailedCheckMapsToTwoDifferentAnswers(t *testing.T) {
	for _, refusal := range []error{verifier.ErrSessionRevoked, verifier.ErrSessionUnknown, verifier.ErrPersonInactive, verifier.ErrTokenSuperseded} {
		assert.Equal(t, codes.Unauthenticated, status.Code(verifier.StandingStatus(refusal)), "%v", refusal)
		assert.Contains(t, verifier.StandingStatus(refusal).Error(), refusal.Error())
		code, body := verifier.StandingHTTPStatus(refusal)
		assert.Equal(t, http.StatusUnauthorized, code)
		assert.Equal(t, refusal.Error(), body)
	}
	unreadable := &verifier.StandingUnavailableError{Err: errors.New("pool exhausted")}
	assert.Equal(t, codes.Unavailable, status.Code(verifier.StandingStatus(unreadable)))
	code, body := verifier.StandingHTTPStatus(unreadable)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.NotContains(t, body, "pool exhausted", "the read error is for the log, not the caller")

	assert.Equal(t, codes.Internal, status.Code(verifier.StandingStatus(verifier.ErrStandingNotConfigured)))
	assert.NoError(t, verifier.StandingStatus(nil))
}

// standingFixture is a real issuer and a real verifier over one signing key,
// with the rows the verifier's checker reads.
type standingFixture struct {
	iss  *identity.JWTIssuer
	v    *verifier.Verifier
	rows *standingRows
}

func newStandingFixture(t *testing.T) *standingFixture {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	km, iss := newIdentityIssuer(t, srv.URL)
	mux.Handle("/.well-known/jwks.json", jwksHandler(km))
	rows := liveRows()
	v := newVerifier(t, srv.URL)
	v.SetStanding(verifier.SessionStanding{Source: rows})
	return &standingFixture{iss: iss, v: v, rows: rows}
}

// session mints a person's session token at the given counter.
func (f *standingFixture) session(t *testing.T, epoch int64) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: standingUser, SessionId: standingSession, Role: "admin", RevocationEpoch: epoch,
	}, time.Now().UTC())
	require.NoError(t, err)
	return tok
}

// The credentials that carry no session pass without a read: they have no
// row to revoke and no counter to compare, on any node.
func TestStandingIsAskedOnlyOfAPersonsOwnSession(t *testing.T) {
	f := newStandingFixture(t)
	// Nothing below may be saved by the rows: there are none.
	f.rows.revoked, f.rows.epochs = map[string]bool{}, map[string]int64{}
	now := time.Now().UTC()

	machine, _, err := f.iss.IssueServiceAccountAccessToken(identity.ServiceAccountIssueInput{Subject: "system:deploy-gate", Label: "gate"}, now)
	require.NoError(t, err)
	appSession, _, err := f.iss.IssueAppSessionAccessToken(identity.ServiceAccountIssueInput{Subject: standingUser, Label: "run-1"}, now)
	require.NoError(t, err)
	badge, _, err := f.iss.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{UserId: standingUser, RoleCeiling: "writer"}, now)
	require.NoError(t, err)
	node, _, err := f.iss.IssueNodeAccessToken(identity.NodeIssueInput{IdentityId: "v1:identity:identity:n1", NodeId: "bff-1", NodeType: "bff"}, now)
	require.NoError(t, err)

	for name, token := range map[string]string{"service account": machine, "app session": appSession, "badge grant": badge, "node": node} {
		vc, err := f.v.VerifyBearer(context.Background(), token)
		require.NoError(t, err, name)
		assert.False(t, verifier.CarriesSession(vc), name)
		assert.NoError(t, f.v.CheckStanding(context.Background(), vc), name)
	}
	sessions, people := f.rows.reads()
	assert.Zero(t, sessions+people, "a credential with no session must cost no read")

	// The control: a person's own token, against the same empty rows.
	vc, err := f.v.VerifyBearer(context.Background(), f.session(t, 0))
	require.NoError(t, err)
	assert.True(t, verifier.CarriesSession(vc))
	assert.ErrorIs(t, f.v.CheckStanding(context.Background(), vc), verifier.ErrSessionUnknown)
}

// THE DEFAULT IS TO REFUSE. The check this replaces was an option, and no node
// switched it on. A verifier nobody gave a checker to admits no person.
func TestAVerifierWithNoCheckerRefusesEveryPerson(t *testing.T) {
	f := newStandingFixture(t)
	f.v.SetStanding(nil)
	token := f.session(t, 0)

	vc, err := f.v.VerifyBearer(context.Background(), token)
	require.NoError(t, err, "the signature is fine; that is the point")
	require.ErrorIs(t, f.v.CheckStanding(context.Background(), vc), verifier.ErrStandingNotConfigured)

	var reached bool
	err = verifier.StreamInterceptor(f.v, nil)(nil, &fakeStream{ctx: ctxWithToken(token)},
		&grpc.StreamServerInfo{FullMethod: "/test/Stream"},
		func(any, grpc.ServerStream) error { reached = true; return nil })
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.False(t, reached)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/memql/query", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	verifier.HTTPMiddleware(f.v, verifier.MiddlewareOptions{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached = true
	})).ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.False(t, reached)

	// Leaving the check out is something a caller has to write.
	f.v.SetStanding(verifier.StandingUnchecked)
	assert.NoError(t, f.v.CheckStanding(context.Background(), vc))
}

// standingCases are the states of the rows a stream open and an HTTP request
// are both judged against.
func standingCases() []struct {
	name    string
	arrange func(*standingRows)
	refusal error // nil with unavailable=false means admitted
	unavail bool
} {
	return []struct {
		name    string
		arrange func(*standingRows)
		refusal error
		unavail bool
	}{
		{name: "standing", arrange: func(*standingRows) {}},
		{name: "session revoked", arrange: func(r *standingRows) { r.revoked[standingSession] = true }, refusal: verifier.ErrSessionRevoked},
		{name: "session unknown", arrange: func(r *standingRows) { delete(r.revoked, standingSession) }, refusal: verifier.ErrSessionUnknown},
		{name: "person not active", arrange: func(r *standingRows) { delete(r.epochs, standingUser) }, refusal: verifier.ErrPersonInactive},
		{name: "role changed since the mint", arrange: func(r *standingRows) { r.epochs[standingUser] = 4 }, refusal: verifier.ErrTokenSuperseded},
		{name: "rows unreadable", arrange: func(r *standingRows) { r.sessionErr = errors.New("connection refused") }, unavail: true},
	}
}

func TestAStreamOpensOnlyOnACredentialThatStillStands(t *testing.T) {
	for _, tc := range standingCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newStandingFixture(t)
			tc.arrange(f.rows)
			var (
				reached  bool
				verified *verifier.VerifiedClaims
				claims   map[string]any
			)
			err := verifier.StreamInterceptor(f.v, nil)(nil, &fakeStream{ctx: ctxWithToken(f.session(t, 0))},
				&grpc.StreamServerInfo{FullMethod: "/test/Stream"},
				func(_ any, stream grpc.ServerStream) error {
					reached = true
					verified, _ = verifier.VerifiedFromContext(stream.Context())
					claims, _ = auth.ClaimsFromContext(stream.Context())
					return nil
				})
			switch {
			case tc.unavail:
				assert.Equal(t, codes.Unavailable, status.Code(err), "an unreadable row is the node's fault, and a client retries it")
				assert.False(t, reached)
			case tc.refusal != nil:
				assert.Equal(t, codes.Unauthenticated, status.Code(err))
				assert.Contains(t, err.Error(), tc.refusal.Error())
				assert.False(t, reached, "a credential that no longer stands must not reach a handler")
			default:
				require.NoError(t, err)
				require.True(t, reached)
				require.NotNil(t, verified, "the handler is given the credential it was admitted under")
				assert.Equal(t, standingSession, verified.SessionId)
				assert.Equal(t, standingUser, claims["sub"])
			}
		})
	}
}

func TestAnHTTPRequestIsServedOnlyOnACredentialThatStillStands(t *testing.T) {
	serve := func(f *standingFixture, path, token string, opts verifier.MiddlewareOptions) (*httptest.ResponseRecorder, bool) {
		reached := false
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		verifier.HTTPMiddleware(f.v, opts)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached = true
		})).ServeHTTP(recorder, request)
		return recorder, reached
	}

	for _, tc := range standingCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newStandingFixture(t)
			tc.arrange(f.rows)
			recorder, reached := serve(f, "/memql/query", f.session(t, 0), verifier.MiddlewareOptions{})
			switch {
			case tc.unavail:
				assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				assert.NotEmpty(t, recorder.Header().Get("Retry-After"))
				assert.False(t, reached)
			case tc.refusal != nil:
				assert.Equal(t, http.StatusUnauthorized, recorder.Code)
				assert.Contains(t, recorder.Body.String(), tc.refusal.Error(), "the refusal names itself")
				assert.False(t, reached)
			default:
				assert.Equal(t, http.StatusOK, recorder.Code)
				assert.True(t, reached)
			}
		})
	}

	t.Run("a refusal goes through the installer's own unauthorized handler", func(t *testing.T) {
		// The UTCP endpoint's adds the WWW-Authenticate hint its clients
		// re-authorize from; a revoked session is exactly when they should.
		f := newStandingFixture(t)
		f.rows.revoked[standingSession] = true
		recorder, reached := serve(f, "/utcp", f.session(t, 0), verifier.MiddlewareOptions{
			UnauthorizedHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://utcp.example/.well-known/oauth-protected-resource"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			},
		})
		assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		assert.NotEmpty(t, recorder.Header().Get("WWW-Authenticate"))
		assert.False(t, reached)
	})

	t.Run("a bearer nobody verified costs no read", func(t *testing.T) {
		f := newStandingFixture(t)
		opts := verifier.MiddlewareOptions{PublicPaths: []string{"/open"}, SelfAuthenticatedPaths: []string{"/inbound/"}}
		for _, path := range []string{"/open", "/healthz", "/inbound/shopify"} {
			recorder, reached := serve(f, path, f.session(t, 0), opts)
			assert.Equal(t, http.StatusOK, recorder.Code, path)
			assert.True(t, reached, path)
		}
		recorder, reached := serve(f, "/memql/query", "not-a-token", opts)
		assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		assert.False(t, reached)
		sessions, people := f.rows.reads()
		assert.Zero(t, sessions+people, "a path the verifier skips, and a token it refuses, must cost no read")
	})
}

// Each failed check is counted under its own reason, so "why are people being
// signed out" is a query and not a guess.
func TestAFailedStandingCheckIsCountedUnderItsReason(t *testing.T) {
	for _, tc := range []struct {
		err          error
		reason, code string
	}{
		{verifier.ErrSessionRevoked, metrics.ReasonSessionRevoked, metrics.CodeUnauthenticated},
		{verifier.ErrSessionUnknown, metrics.ReasonSessionUnknown, metrics.CodeUnauthenticated},
		{verifier.ErrPersonInactive, metrics.ReasonPersonInactive, metrics.CodeUnauthenticated},
		{verifier.ErrTokenSuperseded, metrics.ReasonTokenRevoked, metrics.CodeUnauthenticated},
		{&verifier.StandingUnavailableError{Err: errors.New("x")}, metrics.ReasonRevocationCheckError, metrics.CodeUnavailable},
	} {
		before := metrics.AuthRejectValue(metrics.SurfaceGRPC, tc.reason, tc.code)
		verifier.RecordStandingReject(metrics.SurfaceGRPC, tc.err)
		assert.Equal(t, before+1, metrics.AuthRejectValue(metrics.SurfaceGRPC, tc.reason, tc.code), "%v", tc.err)
	}
}
