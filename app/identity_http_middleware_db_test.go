package app

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// A SESSION IS REFUSED BY WHAT ITS ROWS SAY, ON EVERY TOKEN OF IT.
//
// These drive the node's own HTTP middleware and its own stream chain, built
// by the functions boot calls, over a real engine and database. Each asserts
// a fault that was live on main and that no test saw, because every test of
// the check minted ONE token per session and stored that token's hash:
//
//   - a session's REFRESHED token was served after the session was revoked
//     (the row was looked up by the bearer's hash and holds only the first
//     token's);
//   - a token minted BEFORE a role change was served for its whole life (the
//     check that compares the revocation counter was never installed);
//   - a deactivated person's token was served, as whatever role it carried.
//
// See component/identity/verifier/standing.go for the decision itself.

// TestSessionStandingOnANode runs every case below against ONE node, wired as
// boot wires it. They share the node because booting an engine is the
// expensive part and none of them needs its own: each signs in its own person
// and session, and the two that change the node itself put it back.
func TestSessionStandingOnANode(t *testing.T) {
	cluster := newStandingCluster(t)
	node := newStandingNode(t, cluster)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *standingCluster, *standingNode)
	}{
		{"a revoked session is refused on every token of it", aRevokedSessionIsRefusedOnEveryTokenOfIt},
		{"a bearer nobody verified costs no read", theStandingCheckReadsNothingForABearerNobodyVerified},
		{"a token minted before a role change is refused", aTokenMintedBeforeARoleChangeIsRefused},
		{"a deactivated person's token is refused", aDeactivatedPersonsTokenIsRefused},
		{"a verifier the node did not adopt admits no person", aVerifierTheNodeDidNotAdoptAdmitsNoPerson},
		{"the check is unavailable until the node has an engine", theStandingCheckIsUnavailableUntilTheNodeHasAnEngine},
		{"a revoked session is refused through the gateway on a public prefix", aRevokedSessionIsRefusedThroughTheGatewayOnAPublicPrefix},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, cluster, node) })
	}
}

// carriers is every way a request can present a bearer, the set the
// verifier's extraction walks.
var carriers = []struct {
	name  string
	carry func(*http.Request, string)
}{
	{"authorization header", carryInHeader},
	{"websocket subprotocol", func(r *http.Request, token string) { r.Header.Set("Sec-WebSocket-Protocol", "bearer, "+token) }},
	{"auth cookie", func(r *http.Request, token string) { r.AddCookie(&http.Cookie{Name: "memql_auth", Value: token}) }},
	{"token query parameter", func(r *http.Request, token string) { setQueryValue(r, "token", token) }},
	{"bearer_token query parameter", func(r *http.Request, token string) { setQueryValue(r, "bearer_token", token) }},
}

func setQueryValue(r *http.Request, name, value string) {
	query := r.URL.Query()
	query.Set(name, value)
	r.URL.RawQuery = query.Encode()
}

func aRevokedSessionIsRefusedOnEveryTokenOfIt(t *testing.T, cluster *standingCluster, node *standingNode) {
	session := node.signIn(t, cluster, node.person(t, "writer"))
	refreshed := node.refresh(t, cluster, session)
	if refreshed == session.first {
		t.Fatal("the fixture minted the same token twice, so this would test the one case that always worked")
	}
	tokens := map[string]string{
		"the first token (the one whose hash is on the row)": session.first,
		"a refreshed token (every token after the first)":    refreshed,
	}

	for name, token := range tokens {
		if got, reached := node.get("/memql/query", token, nil); got.Code != http.StatusOK || !reached {
			t.Fatalf("before the revocation, %s: status %d, want 200", name, got.Code)
		}
		if opened, err := node.open(token); !opened || err != nil {
			t.Fatalf("before the revocation, %s: a stream did not open: %v", name, err)
		}
	}

	node.revoke(t, session.sid)

	for name, token := range tokens {
		t.Run(name, func(t *testing.T) {
			for _, carrier := range carriers {
				got, reached := node.get("/memql/query", token, carrier.carry)
				if got.Code != http.StatusUnauthorized || reached {
					t.Errorf("HTTP, carried as %s: status %d, handler reached=%v -- a revoked session was served", carrier.name, got.Code, reached)
				}
				if !strings.Contains(got.Body.String(), "session revoked") {
					t.Errorf("HTTP, carried as %s: the refusal does not say why: %q", carrier.name, got.Body)
				}
			}
			opened, err := node.open(token)
			if opened || status.Code(err) != codes.Unauthenticated {
				t.Errorf("stream: opened=%v err=%v -- a revoked session opened a stream", opened, err)
			}
			if err != nil && !strings.Contains(err.Error(), "session revoked") {
				t.Errorf("stream: the refusal does not say why: %v", err)
			}
		})
	}

	t.Run("a session nobody can find is refused too", func(t *testing.T) {
		// A token identity signed, naming a session no row holds: a database
		// restored behind live tokens, or a session that was never written.
		// It cannot be shown not to be revoked.
		orphan := node.mint(t, cluster, session.user, "0f0e0d0c-0b0a-4908-8706-050403020100")
		got, reached := node.get("/memql/query", orphan, nil)
		if got.Code != http.StatusUnauthorized || reached {
			t.Errorf("HTTP: status %d, want 401", got.Code)
		}
		if opened, err := node.open(orphan); opened || status.Code(err) != codes.Unauthenticated {
			t.Errorf("stream: opened=%v err=%v", opened, err)
		}
	})
}

// A BEARER NOBODY VERIFIED COSTS NO READ, and a verified one costs one.
//
// The check reads a session only for a bearer the verifier accepted. A public
// or self-authenticated path is skipped before any token is read, so
// `Authorization: Bearer x` on /healthz, or a `?token=` on an email link,
// reads nothing. That used to be a database statement for any bearer on any
// path: 1.1 s at 120,000 sessions for a request with no credential at all.
func theStandingCheckReadsNothingForABearerNobodyVerified(t *testing.T, cluster *standingCluster, node *standingNode) {
	session := node.signIn(t, cluster, node.person(t, "reader"))
	node.revoke(t, session.sid)
	node.reads.take()

	for _, carrier := range carriers {
		for _, token := range []string{"not-a-token", session.first} {
			// A public path: served to everyone, a revoked session's bearer
			// included, because nothing there reads the bearer.
			if got, reached := node.get("/healthz", token, carrier.carry); got.Code != http.StatusOK || !reached {
				t.Errorf("/healthz carried as %s: status %d", carrier.name, got.Code)
			}
		}
		// A gated path with a token the verifier refuses.
		if got, reached := node.get("/memql/query", "not-a-token", carrier.carry); got.Code != http.StatusUnauthorized || reached {
			t.Errorf("a junk bearer on a gated path, carried as %s: status %d", carrier.name, got.Code)
		}
	}
	if got := node.reads.take(); got != 0 {
		t.Fatalf("bearers nobody verified cost %d session reads, want none", got)
	}

	if got, _ := node.get("/memql/query", session.first, nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("a revoked session on a gated path: status %d, want 401", got.Code)
	}
	if got := node.reads.take(); got != 1 {
		t.Fatalf("a verified bearer cost %d session reads, want 1", got)
	}
}

// A TOKEN MINTED BEFORE A ROLE CHANGE IS REFUSED, AND A REFRESH PUTS IT RIGHT.
//
// A token is a snapshot: it carries the role the person had when it was minted
// and the value of their revocation counter then. Changing the role raises the
// counter. The check that compares the two existed, as a variant of the
// stream interceptor no node installed, so on main the old token was served
// for its whole life: this test's first two assertions both failed there.
func aTokenMintedBeforeARoleChangeIsRefused(t *testing.T, cluster *standingCluster, node *standingNode) {
	user := node.person(t, "admin")
	session := node.signIn(t, cluster, user)
	minted := node.refresh(t, cluster, session)

	if got, reached := node.get("/memql/query", minted, nil); got.Code != http.StatusOK || !reached {
		t.Fatalf("before the change: status %d", got.Code)
	}

	// The role change. Nothing here touches the counter.
	node.change(t, user, map[string]any{"role": "reader"})

	got, reached := node.get("/memql/query", minted, nil)
	if got.Code != http.StatusUnauthorized || reached {
		t.Errorf("HTTP: status %d, handler reached=%v -- a token minted as an admin was served after the person became a reader", got.Code, reached)
	}
	if !strings.Contains(got.Body.String(), "token revoked") {
		t.Errorf("HTTP: the refusal does not say why: %q", got.Body)
	}
	opened, err := node.open(minted)
	if opened || status.Code(err) != codes.Unauthenticated {
		t.Errorf("stream: opened=%v err=%v -- a token minted before the role change opened a stream", opened, err)
	}

	// What a client does with that answer is refresh. The new token carries
	// the new role and the current counter, and stands.
	current := node.refresh(t, cluster, session)
	if got, reached := node.get("/memql/query", current, nil); got.Code != http.StatusOK || !reached {
		t.Errorf("after a refresh: status %d, want 200 -- a role change must not end the session, only its stale tokens", got.Code)
	}
	if opened, err := node.open(current); !opened || err != nil {
		t.Errorf("after a refresh: a stream did not open: %v", err)
	}

	t.Run("a change that is not a role change refuses nothing", func(t *testing.T) {
		node.change(t, user, map[string]any{"displayName": "Renamed"})
		if got, reached := node.get("/memql/query", current, nil); got.Code != http.StatusOK || !reached {
			t.Errorf("a profile edit refused the person's token: status %d", got.Code)
		}
	})
}

// A DEACTIVATED PERSON'S TOKEN IS REFUSED AT ONCE, NOT WHEN IT EXPIRES.
//
// On main the stream opened: the lookup that builds the caller found nobody,
// and the stream fell back to the claims, so a suspended admin was an admin
// for as long as the token lasted. Lifting the suspension restores the same
// token for whatever life it has left.
func aDeactivatedPersonsTokenIsRefused(t *testing.T, cluster *standingCluster, node *standingNode) {
	user := node.person(t, "admin")
	session := node.signIn(t, cluster, user)
	token := node.refresh(t, cluster, session)

	node.deactivate(t, user)

	got, reached := node.get("/memql/query", token, nil)
	if got.Code != http.StatusUnauthorized || reached {
		t.Errorf("HTTP: status %d, handler reached=%v -- a deactivated person was served", got.Code, reached)
	}
	if !strings.Contains(got.Body.String(), "account not active") {
		t.Errorf("HTTP: the refusal does not say why: %q", got.Body)
	}
	if opened, err := node.open(token); opened || status.Code(err) != codes.Unauthenticated {
		t.Errorf("stream: opened=%v err=%v -- a deactivated person opened a stream", opened, err)
	}

	node.change(t, user, map[string]any{"active": true, "suspendedAt": "", "suspendedReason": ""})
	if got, reached := node.get("/memql/query", token, nil); got.Code != http.StatusOK || !reached {
		t.Errorf("after the suspension is lifted: status %d, want 200", got.Code)
	}
}

// THE CHECK IS THE VERIFIER'S, AND A VERIFIER NOBODY GAVE IT TO ADMITS NOBODY.
//
// The fault this guards against is the one that happened: a check that exists
// and is not installed. A node whose verifier was assigned without being
// adopted does not skip the check, it refuses every person, on both surfaces.
func aVerifierTheNodeDidNotAdoptAdmitsNoPerson(t *testing.T, cluster *standingCluster, node *standingNode) {
	session := node.signIn(t, cluster, node.person(t, "writer"))

	if got, reached := node.get("/memql/query", session.first, nil); got.Code != http.StatusOK || !reached {
		t.Fatalf("control: an adopted verifier serves a live session, got %d", got.Code)
	}

	// The same node, with a verifier that boot never adopted. Put back
	// afterwards: the cases after this one share the node.
	adopted := node.app.identityVerifier
	defer func() { node.app.identityVerifier = adopted }()
	node.app.identityVerifier = cluster.verifierFor(t, node.app.Logger)

	got, reached := node.get("/memql/query", session.first, nil)
	if got.Code != http.StatusInternalServerError || reached {
		t.Errorf("HTTP: status %d, handler reached=%v, want 500 and no handler", got.Code, reached)
	}
	if opened, err := node.open(session.first); opened || status.Code(err) != codes.Internal {
		t.Errorf("stream: opened=%v err=%v, want Internal and no handler", opened, err)
	}

	// A machine credential has no session and is not a person: it is not
	// what the check is for, and is unaffected.
	machine, _, err := cluster.issuer.IssueServiceAccountAccessToken(identityServiceAccount("standing-gate"), nowUTC())
	if err != nil {
		t.Fatal(err)
	}
	if got, reached := node.get("/memql/query", machine, nil); got.Code != http.StatusOK || !reached {
		t.Errorf("a service-account token: status %d, want 200", got.Code)
	}
}

// BEFORE THE NODE HAS AN ENGINE THE CHECK CANNOT BE MADE, AND SAYS SO.
//
// The verifier is built in the config phase and the engine later. A request
// in between is not let through on its signature; it is told to come back.
func theStandingCheckIsUnavailableUntilTheNodeHasAnEngine(t *testing.T, cluster *standingCluster, node *standingNode) {
	session := node.signIn(t, cluster, node.person(t, "writer"))

	early := &App{Logger: node.app.Logger}
	early.adoptVerifier(cluster.verifierFor(t, early.Logger))
	handler := early.identityHTTPMiddleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request was served by a node that could not check its session")
	}))
	request := httptest.NewRequest(http.MethodGet, "/memql/query", nil)
	request.Header.Set("Authorization", "Bearer "+session.first)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: a check that cannot be made is neither a pass nor a sign-out", recorder.Code)
	}
	if recorder.Header().Get("Retry-After") == "" {
		t.Error("a 503 with no Retry-After")
	}
	vc, err := early.identityVerifier.VerifyBearer(request.Context(), session.first)
	if err != nil {
		t.Fatal(err)
	}
	if err := early.identityVerifier.CheckStanding(request.Context(), vc); err == nil || verifier.StandingRefused(err) {
		t.Fatalf("the check answered %v; it must report that it could not be made", err)
	}
}

// A PUBLIC PREFIX REACHES THE GATEWAY, AND ONLY THE STREAM CHAIN REFUSES THERE.
//
// The verifier matches public paths by prefix and the gateway claims any POST
// ending in /memql/query, so POST /healthz/memql/query skips the verifier and
// still forwards its bearer to MemqlService.Stream. With no claims on the
// request the HTTP check never runs, which leaves the stream chain as the only
// thing between a revoked session and a query. So this drives the node's own
// HTTP middleware and its own stream chain, over a real gRPC connection, and
// would fail if a later change dropped the check at stream open because the
// HTTP one looks sufficient.
//
// It presents the session's REFRESHED token: with the first token this passed
// on main while every other token of the session was let through.
func aRevokedSessionIsRefusedThroughTheGatewayOnAPublicPrefix(t *testing.T, cluster *standingCluster, node *standingNode) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opened := &atomic.Int32{}
	server := grpc.NewServer(grpc.StreamInterceptor(node.app.verifiedStreamChain()))
	memqlv1.RegisterMemqlServiceServer(server, &gatewayHopService{opened: opened})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	gateway, err := memqlgrpc.NewGateway(memqlgrpc.GatewayOptions{Logger: node.app.Logger, Endpoint: listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gateway.Close)
	handler := node.app.identityHTTPMiddleware()(gateway.Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the gateway did not claim the path, so this no longer tests the hop it names")
	})))
	post := func(token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/healthz"+memqlgrpc.GatewayPath, strings.NewReader(`{"query":"query anything()"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}

	// The control: this spelling really does skip the verifier's refusal and open
	// a stream, for a session nothing is wrong with.
	session := node.signIn(t, cluster, node.person(t, "reader"))
	token := node.refresh(t, cluster, session)
	if got := post(token).Code; got != http.StatusOK || opened.Load() != 1 {
		t.Fatalf("a live session through the gateway: status %d, %d streams opened; want 200 and 1", got, opened.Load())
	}

	node.revoke(t, session.sid)
	node.reads.take()
	// Not asserted to a status: a refusal at stream open can reach the gateway
	// through its first send as a bare EOF, which it answers as a 500. What matters
	// is that no stream opened.
	refused := post(token)
	if opened.Load() != 1 {
		t.Fatalf("a revoked session opened a stream through the gateway: status %d body %q", refused.Code, refused.Body)
	}
	if refused.Code == http.StatusOK {
		t.Fatalf("a revoked session through the gateway got a 200: %q", refused.Body)
	}
	if got := node.reads.take(); got != 1 {
		t.Fatalf("the refusal cost %d session reads, want the one at stream open", got)
	}
}

// gatewayHopService counts the streams the chain admitted and answers any query
// with an empty result.
type gatewayHopService struct {
	memqlv1.UnimplementedMemqlServiceServer
	opened *atomic.Int32
}

func (s *gatewayHopService) Stream(stream memqlv1.MemqlService_StreamServer) error {
	s.opened.Add(1)
	for {
		message, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if query := message.GetExecuteQuery(); query != nil {
			return stream.Send(&memqlv1.MemqlServerMessage{Payload: &memqlv1.MemqlServerMessage_QueryResult{
				QueryResult: &memqlv1.QueryResultChunk{RequestId: query.GetRequestId(), Result: &memqlv1.Result{}, Done: true},
			}})
		}
	}
}
