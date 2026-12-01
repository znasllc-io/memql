package http

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/magiclink"
	"github.com/znasllc-io/memql/component/identity/oidc"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// oidc_arrival_test.go -- a directory sign-in that nothing places waits
// (client approval design, step 4, "Arrivals with no invitation"; open
// question 3; Task E2).
//
// Under the `directory` mode the provider used to be the whole gate: anybody it
// authenticated got a user row. Now the mode is the first question, and the
// second is the one the magic-link issuer asks -- does anything place this
// person in an account? When nothing does they wait in the access-request
// queue, as a stranger on the magic-link path does, with no user row, no
// upstream link and no session.

// oidcArrivalEngine answers the policy read and records every write. Its
// settings row names a reviewer no other run uses, so the reviewers' notice is
// observable without touching anybody else's throttle row.
type oidcArrivalEngine struct {
	mu       sync.Mutex
	mode     string
	reviewer string
	writes   []string
	unknown  []string
}

func (e *oidcArrivalEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if q == "query clusterSettingsCurrent()" {
		return memqlengine.NewResultWithOutput([]any{map[string]any{
			"id": "settings", "registrationMode": e.mode, "registrationDomains": "allowed.test",
			"internalDomains": "team.test", "internalDefaultRole": "writer",
			"accessRequestNotifyEmails": e.reviewer,
		}}), nil
	}
	if strings.HasPrefix(q, "mutation ") {
		e.writes = append(e.writes, q)
		return memqlengine.NewResultWithOutput([]any{}), nil
	}
	if strings.HasPrefix(q, "query pendingAccessRequestsForEmail(") {
		// No address here is already waiting: each test files its first
		// request (an address's later attempts are the store's and the
		// issuer's tests, Task FX1).
		return memqlengine.NewResultWithOutput([]any{}), nil
	}
	e.unknown = append(e.unknown, q)
	return nil, fmt.Errorf("unexpected construct: %s", q)
}

func (e *oidcArrivalEngine) written(mutation string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, w := range e.writes {
		if strings.HasPrefix(w, "mutation "+mutation+"(") {
			out = append(out, w)
		}
	}
	return out
}

type oidcNoticeSender struct {
	mu      sync.Mutex
	notices []string
}

func (s *oidcNoticeSender) SendMagicLink(context.Context, magiclink.SendInput) error { return nil }
func (s *oidcNoticeSender) SendSignInDisabledNotice(context.Context, magiclink.NoticeInput) error {
	return nil
}
func (s *oidcNoticeSender) SendAccessRequestNotice(_ context.Context, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, to)
	return nil
}

type oidcArrivalRig struct {
	srv    *Server
	engine *oidcArrivalEngine
	sender *oidcNoticeSender
	audit  *capturingAudit
	asked  []string
}

// newOIDCArrivalRig builds a directory-mode server whose placement check
// answers `answer`, and whose access requests go through a real magic-link
// issuer over the same store, as the identity node wires it.
func newOIDCArrivalRig(t *testing.T, mode string, answer func(email, role string) (bool, error)) *oidcArrivalRig {
	t.Helper()
	r := &oidcArrivalRig{
		engine: &oidcArrivalEngine{mode: mode, reviewer: fmt.Sprintf("reviewer-%d@example.test", time.Now().UnixNano())},
		sender: &oidcNoticeSender{},
		audit:  &capturingAudit{},
	}
	store := &identity.Store{Engine: r.engine, Logger: slog.Default()}
	cfg := identity.Config{
		Enabled:          true,
		BaseURL:          "https://identity.test",
		JWTAudience:      "memql",
		RegistrationMode: identity.RegistrationModeInviteOnly, // the saved row wins
		OIDC:             oidc.Config{GroupRoles: oidc.GroupRoleMap{"eng": "developer"}},
	}
	r.srv = &Server{
		Cfg:   cfg,
		Store: store,
		Audit: r.audit,
		MLIssuer: &magiclink.Issuer{
			Cfg: cfg, Store: store, Sender: r.sender, Audit: r.audit, Logger: slog.Default(),
		},
		ArrivalPlaced: func(_ context.Context, email, role string) (bool, error) {
			r.asked = append(r.asked, email+"|"+role)
			return answer(email, role)
		},
	}
	return r
}

func staffClaims(email string, groups ...string) oidc.Claims {
	return oidc.Claims{
		Issuer: "https://idp.test", Subject: "sub-" + email, Name: "Staff Person",
		Email: email, EmailVerified: true, Groups: groups,
	}
}

// openNoticeTable is the shared notice-throttle table NotifyAccessRequests
// claims a row of per recipient; the reviewers' notice cannot go out without
// it.
func openNoticeTable(t *testing.T, reviewer string) *sql.DB {
	t.Helper()
	reachable, err := dbtest.EnsureSchema(context.Background())
	require.NoError(t, err)
	if !reachable {
		dbtest.Unreachable(t, "directory arrival access-request notice", dbtest.DSN(), sql.ErrConnDone)
	}
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM memql_access_request_notices WHERE recipient = $1`, reviewer)
		_ = db.Close()
	})
	return db
}

func TestADirectorySignInWithNoAccountWaits(t *testing.T) {
	r := newOIDCArrivalRig(t, "directory", func(string, string) (bool, error) { return false, nil })
	db := openNoticeTable(t, r.engine.reviewer)
	r.srv.Store.DirectDB = func() *sql.DB { return db }

	from := arrivalOrigin{sourceIP: "198.51.100.9", userAgent: "test-agent"}
	userID, err := r.srv.provisionOidcUser(t.Context(), staffClaims("staff@corp.test"), from)
	require.ErrorIs(t, err, ErrAwaitingPlacement,
		"the directory authenticated a person nothing places; they wait rather than get a user row in no account")
	require.Empty(t, userID)
	require.Empty(t, r.engine.written("createUserOnFirstLogin"), "no user row is written for a waiting arrival")
	requests := r.engine.written("createAccessRequest")
	require.Len(t, requests, 1, "exactly one access request is filed: %v", r.engine.writes)
	require.Contains(t, requests[0], `"staff@corp.test"`)
	require.Contains(t, requests[0], `name: "Staff Person"`, "the request keeps the name the provider asserted")
	require.Contains(t, requests[0], `sourceIP: "198.51.100.9"`)
	require.Equal(t, []string{"staff@corp.test|reader"}, r.asked, "asked once, about the role the user row would carry")
	require.Equal(t, []string{r.engine.reviewer}, r.sender.notices, "the reviewers are told, as for a waitlist request")
	var created *identity.AuditEvent
	for _, ev := range r.audit.all() {
		if ev.Action == "access_request_created" {
			created = &ev
		}
	}
	require.NotNil(t, created, "no access_request_created audit row")
	require.Equal(t, "awaiting_placement", created.Detail["reason"])
	require.Empty(t, r.engine.unknown)

	// The whole seam the callback calls: it hands the waiting answer back
	// unchanged, before any upstream link or session is written.
	km, err := identity.NewKeyManager(t.TempDir(), "")
	require.NoError(t, err)
	require.NoError(t, km.Load())
	r.srv.Issuer, err = identity.NewJWTIssuer(km, r.srv.Cfg)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "https://identity.test/auth/oidc/callback", nil)
	err = r.srv.DefaultOIDCSignIn(rec, req, staffClaims("again@corp.test"), oidc.LinkDecision{Action: oidc.LinkRegister})
	require.ErrorIs(t, err, ErrAwaitingPlacement)
	require.Empty(t, r.engine.written("createOidcIdentity"), "a waiting arrival is linked to nothing")
	require.Empty(t, r.engine.written("createUserOnFirstLogin"))
	require.Empty(t, rec.Result().Cookies(), "a waiting arrival is given no session")
}

// A placed arrival signs in as before, and the question names the role the
// row will carry: the directory group's role, else the internal default, else
// reader. An unset seam -- a test's server -- admits as before.
func TestADirectorySignInThatIsPlacedSignsIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims oidc.Claims
		role   string
	}{
		{"a directory group mapped to developer", staffClaims("dev@corp.test", "eng"), "developer"},
		{"the cluster's own domain", staffClaims("colleague@team.test"), "writer"},
		{"anybody else", staffClaims("client@corp.test"), "reader"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOIDCArrivalRig(t, "directory", func(string, string) (bool, error) { return true, nil })
			userID, err := r.srv.provisionOidcUser(t.Context(), tc.claims, arrivalOrigin{})
			require.NoError(t, err)
			require.NotEmpty(t, userID)
			require.Len(t, r.engine.written("createUserOnFirstLogin"), 1)
			require.Empty(t, r.engine.written("createAccessRequest"))
			require.Equal(t, []string{tc.claims.Email + "|" + tc.role}, r.asked)
		})
	}

	t.Run("no seam wired", func(t *testing.T) {
		r := newOIDCArrivalRig(t, "directory", nil)
		r.srv.ArrivalPlaced = nil
		_, err := r.srv.provisionOidcUser(t.Context(), staffClaims("anyone@corp.test"), arrivalOrigin{})
		require.NoError(t, err)
		require.Len(t, r.engine.written("createUserOnFirstLogin"), 1)
	})
}

// The mode is still the first question: a mode that refuses the address
// refuses it before anything asks where they would go.
func TestADirectorySignInTheModeRefusesIsNotAskedAbout(t *testing.T) {
	r := newOIDCArrivalRig(t, "invite_only", func(string, string) (bool, error) { return true, nil })
	_, err := r.srv.provisionOidcUser(t.Context(), staffClaims("stranger@corp.test"), arrivalOrigin{})
	require.ErrorContains(t, err, "registration mode does not admit")
	require.Empty(t, r.asked)
	require.Empty(t, r.engine.writes)
}

// A check that fails creates nobody and files nothing.
func TestAFailedDirectoryArrivalCheckCreatesNobody(t *testing.T) {
	cause := errors.New("groups: accountForDomainJoin: connection reset")
	r := newOIDCArrivalRig(t, "directory", func(string, string) (bool, error) { return false, cause })
	_, err := r.srv.provisionOidcUser(t.Context(), staffClaims("staff@corp.test"), arrivalOrigin{})
	require.ErrorIs(t, err, cause)
	require.ErrorContains(t, err, "oidc sign-in: could not tell whether this address joins an account")
	require.NotErrorIs(t, err, ErrAwaitingPlacement)
	require.Empty(t, r.engine.writes)

	// With no issuer to file the request through, a person nothing places is
	// refused outright: a user row would be the one thing worse.
	r = newOIDCArrivalRig(t, "directory", func(string, string) (bool, error) { return false, nil })
	r.srv.MLIssuer = nil
	_, err = r.srv.provisionOidcUser(t.Context(), staffClaims("staff@corp.test"), arrivalOrigin{})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAwaitingPlacement)
	require.Empty(t, r.engine.writes)
}

// The callback renders a waiting arrival as the page a waitlist request gets,
// and records no failure; anything else is still a failed sign-in.
func TestTheCallbackShowsAWaitingArrivalTheRequestReceivedPage(t *testing.T) {
	s := &Server{Audit: &capturingAudit{}}
	audit := s.Audit.(*capturingAudit)
	claims := staffClaims("staff@corp.test")
	req := httptest.NewRequest(http.MethodGet, "https://identity.test/auth/oidc/callback", nil)

	rec := httptest.NewRecorder()
	s.oidcSignInDidNotFinish(rec, req, claims, oidc.LinkDecision{Action: oidc.LinkRegister}, fmt.Errorf("wrapped: %w", ErrAwaitingPlacement))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	location, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/check-email", location.Path)
	require.Equal(t, "access_request_created", location.Query().Get("action"))
	require.Equal(t, "staff@corp.test", location.Query().Get("email"))
	for _, ev := range audit.all() {
		require.NotEqual(t, "oidc_sign_in_failed", ev.Action, "waiting for placement is not a failed sign-in")
	}

	rec = httptest.NewRecorder()
	s.oidcSignInDidNotFinish(rec, req, claims, oidc.LinkDecision{Action: oidc.LinkRegister}, errors.New("create user: database unavailable"))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	require.Equal(t, "/login?oidc_error=provision_failed", rec.Header().Get("Location"))
	failed := false
	for _, ev := range audit.all() {
		failed = failed || ev.Action == "oidc_sign_in_failed"
	}
	require.True(t, failed, "an ordinary provisioning failure is still audited as one")
}
