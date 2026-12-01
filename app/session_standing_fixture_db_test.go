package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/core/id"
)

// session_standing_fixture_db_test.go -- what the node-level session tests
// stand on: one identity signing key, and nodes that each verify against it
// with their own engine over one shared database.
//
// Nothing here is a stand-in for the thing under test. The verifier is the
// real one over a real key, adopted by the node exactly as boot adopts it
// (adoptVerifier); the rows are written and read through real engines; and
// the sessions and tokens are minted the way identity mints them, including
// the detail the faults turned on: a session's row keeps the hash of its
// FIRST token, and every later token is a different token of the same
// session.

// standingCluster is one identity service's signing key and JWKS feed: what
// every node of a cluster trusts.
type standingCluster struct {
	issuer  *identity.JWTIssuer
	feedURL string
}

func newStandingCluster(t *testing.T) *standingCluster {
	t.Helper()
	dir := t.TempDir()
	keys, err := identity.NewKeyManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Load(); err != nil {
		t.Fatal(err)
	}
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(identity.BuildJWKS(keys, time.Now().UTC()))
	}))
	t.Cleanup(feed.Close)
	issuer, err := identity.NewJWTIssuer(keys, identity.Config{Enabled: true, BaseURL: feed.URL, JWTAudience: "memql", KeyDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return &standingCluster{issuer: issuer, feedURL: feed.URL}
}

// verifierFor builds one node's verifier against the cluster's key. It has no
// standing check until a node adopts it.
func (c *standingCluster) verifierFor(t *testing.T, logger *slog.Logger) *verifier.Verifier {
	t.Helper()
	config := verifier.Config{BaseURL: c.feedURL, ExpectedAudience: "memql", JWKSRefreshInterval: time.Hour, JWKSFetchTimeout: 5 * time.Second}
	cache, err := verifier.NewJWKSCache(config, logger)
	if err != nil {
		t.Fatal(err)
	}
	v, err := verifier.New(config, cache, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// standingNode is one node of the cluster: its own pool, its own engine and
// caches, its own verifier, wired as boot wires them.
type standingNode struct {
	app   *App
	db    *bun.DB
	store *identity.Store
	reads *standingReads
}

func newStandingNode(t *testing.T, cluster *standingCluster) *standingNode {
	t.Helper()
	engine, db := workTemplateDBEngineAndDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	engine.Logger = logger
	reads := &standingReads{}
	db.AddQueryHook(reads)
	node := &App{Logger: logger, engine: engine}
	// The call boot makes. A test that assigned identityVerifier itself would
	// be testing a node no boot path produces.
	node.adoptVerifier(cluster.verifierFor(t, logger))
	return &standingNode{app: node, db: db, store: &identity.Store{Engine: engine, Logger: logger}, reads: reads}
}

// person creates an active person with the given cluster role.
func (n *standingNode) person(t *testing.T, role string) string {
	t.Helper()
	user := "v1:identity:user:" + id.NewShortId()
	t.Cleanup(func() {
		_, _ = n.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:user' AND id=?`, user)
	})
	if err := n.store.CreateUserOnFirstLogin(standingWriter(), user, "Standing", "standing-"+id.NewShortId()+"@example.test", role, false, identity.UserProfileSeed{}); err != nil {
		t.Fatal(err)
	}
	return user
}

func standingWriter() context.Context {
	return auth.ContextWithInternalOrigin(identity.ContextWithSystemCredentialActor(context.Background()))
}

// change writes fields of a person's row through this node, the way the
// admin operations do (identity.updateUser). A change of `role` is what moves
// the revocation counter, and nothing here names the counter: the store
// raises it.
func (n *standingNode) change(t *testing.T, user string, payload map[string]any) {
	t.Helper()
	templateMutation(t, n.app.engine, standingWriter(), "identity.updateUser", map[string]any{"userId": user, "payload": payload})
}

func (n *standingNode) deactivate(t *testing.T, user string) {
	t.Helper()
	n.change(t, user, map[string]any{"active": false, "suspendedAt": time.Now().UTC().Format(time.RFC3339Nano), "suspendedReason": "left"})
}

// signedIn is one session and the tokens minted for it so far.
type signedIn struct {
	user string
	sid  string
	// first is the token the sign-in handed out. Its hash is the one on the
	// session row, and it is the only token the old check could find.
	first string
}

// signIn mints a session through this node as identity does: a bare session
// id, a row holding the first access token's hash, then the refresh hash.
func (n *standingNode) signIn(t *testing.T, cluster *standingCluster, user string) signedIn {
	t.Helper()
	sid, _ := identity.NewRandomId("")
	t.Cleanup(func() {
		_, _ = n.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:authSession' AND id IN (?, ?)`,
			sid, "v1:identity:authSession:"+sid)
	})
	first := n.mint(t, cluster, user, sid)
	system := identity.ContextWithSystemActor(context.Background())
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if err := n.store.CreateAuthSession(system, sid, user, identity.HashSessionToken(first), "bff_exchange", user, "", "test", expires); err != nil {
		t.Fatal(err)
	}
	if err := n.store.RotateAuthSession(system, sid, identity.HashSessionToken("refresh-"+sid), "", expires); err != nil {
		t.Fatal(err)
	}
	return signedIn{user: user, sid: sid, first: first}
}

// refresh mints the token a refresh would: the same session, a different
// token, the session id as the row reads back, and the role and counter the
// person's row holds NOW.
func (n *standingNode) refresh(t *testing.T, cluster *standingCluster, s signedIn) string {
	t.Helper()
	row, err := n.store.LookupAuthSessionById(context.Background(), s.sid)
	if err != nil || row == nil {
		t.Fatalf("session %s: %v %v", s.sid, row, err)
	}
	return n.mint(t, cluster, s.user, row.ID)
}

// mint issues an access token for the session, carrying what the person's row
// says at this moment. That is what both of identity's mint functions and its
// refresh do, and it is why a token is a snapshot.
func (n *standingNode) mint(t *testing.T, cluster *standingCluster, user, sid string) string {
	t.Helper()
	row, err := n.store.LookupUserById(context.Background(), user)
	if err != nil || row == nil {
		t.Fatalf("mint for %s: no active person (%v)", user, err)
	}
	token, _, err := cluster.issuer.IssueAccessToken(identity.IssueInput{
		UserId: user, SessionId: sid, Email: row.PrimaryEmail, Name: row.DisplayName,
		Role: row.Role, RevocationEpoch: row.RevocationEpoch,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (n *standingNode) revoke(t *testing.T, sid string) {
	t.Helper()
	if err := n.store.RevokeAuthSession(identity.ContextWithSystemActor(context.Background()), sid, "user_action"); err != nil {
		t.Fatal(err)
	}
}

// get sends one request through the node's own HTTP middleware.
func (n *standingNode) get(path, token string, carry func(*http.Request, string)) (*httptest.ResponseRecorder, bool) {
	reached := false
	handler := n.app.identityHTTPMiddleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if carry == nil {
		carry = carryInHeader
	}
	carry(request, token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder, reached
}

func carryInHeader(r *http.Request, token string) { r.Header.Set("Authorization", "Bearer "+token) }

// open opens a stream through the node's own stream chain and reports whether
// the handler behind it was reached.
func (n *standingNode) open(token string) (bool, error) {
	opened := false
	err := n.app.verifiedStreamChain()(nil,
		&standingStream{ctx: metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token))},
		&grpc.StreamServerInfo{FullMethod: "/memql.v1.MemqlService/Stream"},
		func(any, grpc.ServerStream) error { opened = true; return nil })
	return opened, err
}

// standingStream is the minimum a stream interceptor is handed.
type standingStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *standingStream) Context() context.Context { return s.ctx }

// standingReads counts the reads of a session row by id: what the standing
// check costs, and what a request it does not apply to must not cost.
type standingReads struct {
	mu    sync.Mutex
	count int
}

func (h *standingReads) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *standingReads) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	// One read of one row is a scan through memql_latest_node and a reload of
	// the row it found; the scan is the statement that carries the alias.
	if strings.Contains(event.Query, "memql_latest_node('v1:identity:authSession:") && strings.Contains(event.Query, " AS mn ") {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.count++
	}
}

func (h *standingReads) take() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := h.count
	h.count = 0
	return count
}

func identityServiceAccount(label string) identity.ServiceAccountIssueInput {
	return identity.ServiceAccountIssueInput{Subject: "system:" + label, Label: label}
}

func nowUTC() time.Time { return time.Now().UTC() }

// refreshUnchecked mints a token for the session without consulting the
// session row's state: the token a client would still be holding, or an
// attacker replaying, after the session was revoked. A real refresh would be
// refused; this is the token from before.
func (n *standingNode) refreshUnchecked(t *testing.T, cluster *standingCluster, s signedIn) string {
	t.Helper()
	return n.mint(t, cluster, s.user, "v1:identity:authSession:"+s.sid)
}
