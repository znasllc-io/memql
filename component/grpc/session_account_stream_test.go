package memql

// The session's account on a person's stream (account switching, Task 1.5;
// session_account_stream.go). The engine's answer is a stand-in that records
// what it was asked, so these tests pin the WIRING: which streams bind, from
// what, on which contexts, and when it is read again. The engine's own answer
// is component/memql session_account_db_test.go.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/frontdoor"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

const accountStreamUser = "v1:identity:user:account-stream"

// fakeSessionAccounts answers per session id and records every question.
type fakeSessionAccounts struct {
	mu        sync.Mutex
	answers   map[string]auth.SessionAccount // by bare session id
	err       error
	asked     []fakeSessionAsk
	doorHosts map[string]string // exact request host -> bare account
}

type fakeSessionAsk struct{ sid, user, door string }

func (f *fakeSessionAccounts) SessionAccountFor(_ context.Context, sid, user, door string) (auth.SessionAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, fakeSessionAsk{sid, user, door})
	if f.err != nil {
		return auth.SessionAccount{}, f.err
	}
	return f.answers[sid], nil
}

func (f *fakeSessionAccounts) DoorAccountForHost(_ context.Context, host string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.doorHosts[host]
}

func (f *fakeSessionAccounts) calls() []fakeSessionAsk {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSessionAsk(nil), f.asked...)
}

func (f *fakeSessionAccounts) fail(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

// accountStream is a stream whose first request has not resolved its actor:
// the verified claims are on the stream context and the identity resolver
// reads a user row (role writer) for anybody, so ensureAccess runs for real.
func accountStream(t *testing.T, src *fakeSessionAccounts, claims map[string]any, md metadata.MD) *streamSession {
	t.Helper()
	s, stream := gateTestSession(t, nil, auth.RoleWriter)
	s.access, s.accessLoaded = nil, false
	ctx := auth.ContextWithClaims(context.Background(), claims)
	if md != nil {
		ctx = metadata.NewIncomingContext(ctx, md)
	}
	stream.ctx = ctx
	s.service.sessionAccountSource = src
	s.service.identityResolver = auth.NewIdentityResolver(myAccessUserLookup(func(context.Context, string) (any, error) {
		return []map[string]any{{"role": "writer", "displayName": "Account stream"}}, nil
	}), s.logger)
	return s
}

func ownClaims(sid string) map[string]any {
	claims := map[string]any{"sub": accountStreamUser, "role": "writer"}
	if sid != "" {
		claims["sid"] = sid
	}
	return claims
}

func boundAccount(t *testing.T, ctx context.Context) (auth.SessionAccount, bool) {
	t.Helper()
	return auth.SessionAccountFromContext(ctx)
}

// Every request context a stream builds carries the account, whichever helper
// built it, and the row is read once for the stream.
func TestAStreamsRequestsCarryTheSessionsAccount(t *testing.T) {
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{"sess-1": {Account: "client", SetBy: auth.SessionAccountChosen}}}
	s := accountStream(t, src, ownClaims("v1:identity:authSession:sess-1"), nil)
	s.service.engine = gateTestEngine(t) // the fan-out context needs one
	want := auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen}

	callerCtx, actor := s.callerContext()
	if actor == nil {
		t.Fatal("the stream resolved no actor")
	}
	if got, ok := boundAccount(t, callerCtx); !ok || got != want {
		t.Fatalf("callerContext carried %+v (bound %v), want %+v", got, ok, want)
	}
	if got, ok := boundAccount(t, s.toolCallerContext(s.stream.Context(), nil)); !ok || got != want {
		t.Fatalf("toolCallerContext carried %+v (bound %v)", got, ok)
	}
	if got, ok := boundAccount(t, s.callerScopedContext()); !ok || got != want {
		t.Fatalf("callerScopedContext carried %+v (bound %v)", got, ok)
	}
	if got, ok := boundAccount(t, s.moduleCtx()); !ok || got != want {
		t.Fatalf("moduleCtx carried %+v (bound %v)", got, ok)
	}
	// The fan-out's context carries it too, for an account-narrowed admission.
	// The admission is handed the actor beside the context
	// (AdmitSubscriptionRow), so the binding answers once it is attached.
	if got, ok := boundAccount(t, auth.ContextWithAccess(s.rankScopeContext(), actor)); !ok || got != want {
		t.Fatalf("the subscription admission context carried %+v (bound %v)", got, ok)
	}
	// A borrowed actor never inherits it.
	if _, ok := boundAccount(t, auth.ContextWithUserActor(callerCtx, "v1:identity:user:somebody-else")); ok {
		t.Fatal("somebody else's authority inherited the session's account")
	}
	if n := len(src.calls()); n != 1 {
		t.Fatalf("the row was read %d times for one stream, want 1: %+v", n, src.calls())
	}
	if c := src.calls()[0]; c.sid != "sess-1" || c.user != "account-stream" || c.door != "" {
		t.Fatalf("asked %+v", c)
	}
}

// MyAccess reports what the stream is bound to.
func TestAStreamsMyAccessShowsTheBoundAccount(t *testing.T) {
	eng := gateTestEngine(t)
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{"sess-2": {Account: "other", SetBy: auth.SessionAccountDoor}}}
	s := accountStream(t, src, ownClaims("sess-2"), nil)
	s.service.engine = eng
	stream := s.stream.(*captureStream)

	got := askMyAccess(t, s, stream, "ma-1")
	if got.GetSessionAccountId() != "other" || got.GetSessionAccountSetBy() != auth.SessionAccountDoor {
		t.Fatalf("MyAccess named %q set by %q", got.GetSessionAccountId(), got.GetSessionAccountSetBy())
	}
}

// A token with no session id, and every credential that is not a person's own
// session, binds nothing and asks nothing.
func TestATokenWithNoSessionIdBindsNothing(t *testing.T) {
	for name, claims := range map[string]map[string]any{
		"no sid":          ownClaims(""),
		"a badge":         {"sub": accountStreamUser, "role": "writer", "sid": "sess-3", "class": "badge", "role_ceiling": "reader"},
		"a PAT":           {"sub": accountStreamUser, "role": "writer", "sid": "sess-3", "pat_id": "pat-1"},
		"a machine class": {"sub": accountStreamUser, "role": "writer", "sid": "sess-3", "class": "app_session"},
	} {
		t.Run(name, func(t *testing.T) {
			src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{"sess-3": {Account: "client", SetBy: auth.SessionAccountChosen}}}
			s := accountStream(t, src, claims, nil)
			ctx, actor := s.callerContext()
			if actor == nil {
				t.Fatal("no actor")
			}
			if got, ok := boundAccount(t, ctx); ok {
				t.Fatalf("bound %+v", got)
			}
			if len(src.calls()) != 0 {
				t.Fatalf("asked the engine: %+v", src.calls())
			}
		})
	}
}

func doorMetadata(host, account string) metadata.MD {
	md := metadata.Pairs(strings.ToLower(frontdoor.RequestHostHeader), host)
	if account != "" {
		md.Set(strings.ToLower(frontdoor.DoorAccountHeader), account)
	}
	return md
}

// The door the stream arrived through starts the session in that account, but
// only when the host and the edge's stamp resolve to the same account.
func TestADoorHeaderWithALiveDoorStartsTheSessionInThatAccount(t *testing.T) {
	src := &fakeSessionAccounts{
		answers:   map[string]auth.SessionAccount{"sess-4": {Account: "client", SetBy: auth.SessionAccountDoor}},
		doorHosts: map[string]string{"app.memql.client.test": "client", "api.memql.client.test": "client"},
	}
	s := accountStream(t, src, ownClaims("sess-4"), doorMetadata("app.memql.client.test", "client"))
	if ctx, _ := s.callerContext(); true {
		if got, ok := boundAccount(t, ctx); !ok || got.Account != "client" || got.SetBy != auth.SessionAccountDoor {
			t.Fatalf("carried %+v (bound %v)", got, ok)
		}
	}
	if c := src.calls(); len(c) != 1 || c[0].door != "client" {
		t.Fatalf("the engine was asked %+v, want the door named", c)
	}
}

// A native api.<reservedName> request reaches the bff directly: the host alone
// resolves the door, without an edge stamp.
func TestANativeAPIDoorStartsTheSessionInItsAccount(t *testing.T) {
	src := &fakeSessionAccounts{
		answers:   map[string]auth.SessionAccount{"sess-api": {Account: "client", SetBy: auth.SessionAccountDoor}},
		doorHosts: map[string]string{"api.memql.client.test": "client"},
	}
	s := accountStream(t, src, ownClaims("sess-api"), metadata.Pairs(":authority", "api.memql.client.test"))
	if ctx, _ := s.callerContext(); true {
		if got, ok := boundAccount(t, ctx); !ok || got.Account != "client" || got.SetBy != auth.SessionAccountDoor {
			t.Fatalf("carried %+v (bound %v)", got, ok)
		}
	}
	if c := src.calls(); len(c) != 1 || c[0].door != "client" {
		t.Fatalf("the engine was asked %+v, want the API door", c)
	}
}

func TestADoorHeaderNamingNoLiveDoorIsIgnored(t *testing.T) {
	src := &fakeSessionAccounts{
		answers:   map[string]auth.SessionAccount{"sess-5": {Account: "self", SetBy: auth.SessionAccountDefault}},
		doorHosts: map[string]string{"app.memql.client.test": "client", "api.memql.client.test": "client"},
	}
	twoCopies := doorMetadata("app.memql.client.test", "client")
	twoCopies.Append(strings.ToLower(frontdoor.DoorAccountHeader), "client")
	for name, md := range map[string]metadata.MD{
		"another door":        doorMetadata("app.memql.client.test", "third"),
		"ordinary host":       doorMetadata("example.com", "client"),
		"two copies":          twoCopies,
		"blank":               doorMetadata("app.memql.client.test", "  "),
		"wrong metadata name": metadata.Pairs("x-memql-door", "client", strings.ToLower(frontdoor.RequestHostHeader), "example.com"),
	} {
		t.Run(name, func(t *testing.T) {
			fresh := &fakeSessionAccounts{answers: src.answers, doorHosts: src.doorHosts}
			s := accountStream(t, fresh, ownClaims("sess-5"), md)
			ctx, _ := s.callerContext()
			if _, ok := boundAccount(t, ctx); !ok {
				t.Fatal("the session should still be bound by its own rules")
			}
			if c := fresh.calls(); len(c) != 1 || c[0].door != "" {
				t.Fatalf("the engine was asked %+v, want no door", c)
			}
		})
	}
}

// A rotation reads the row again for the credential rotated in, and a rotation
// to a credential with no session clears the binding.
func TestARotationReadsTheSessionsAccountAgain(t *testing.T) {
	_, _, issueSession, v := newRotateAuthFixtureWithSessions(t)
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{
		"sess-a": {Account: "client", SetBy: auth.SessionAccountChosen},
		"sess-b": {Account: "other", SetBy: auth.SessionAccountDefault},
	}}
	s := accountStream(t, src, ownClaims("sess-a"), nil)
	s.service.verifier = v
	s.closeChan = make(chan struct{})

	ctx, _ := s.callerContext()
	if got, _ := boundAccount(t, ctx); got.Account != "client" {
		t.Fatalf("before the rotation: %+v", got)
	}

	rotate := func(token string) {
		t.Helper()
		if err := s.handleRotateAuth(&memqlv1.MemqlClientMessage{MessageId: "rot"}, &memqlv1.RotateAuthMsg{AccessToken: token}); err != nil {
			t.Fatal(err)
		}
		reply := s.stream.(*captureStream).lastSent().GetRotateAuthResult()
		if reply == nil || !reply.GetOk() {
			t.Fatalf("rotation refused: %+v", reply)
		}
	}
	rotate(issueSession(accountStreamUser, "a@example.com", "writer", "sess-b"))
	ctx, _ = s.callerContext()
	if got, ok := boundAccount(t, ctx); !ok || got.Account != "other" {
		t.Fatalf("after the rotation: %+v (bound %v), want the new session's account", got, ok)
	}
	if c := src.calls(); c[len(c)-1].sid != "sess-b" {
		t.Fatalf("the rotation asked %+v", c)
	}

	rotate(issueSession(accountStreamUser, "a@example.com", "writer", ""))
	ctx, _ = s.callerContext()
	if got, ok := boundAccount(t, ctx); ok {
		t.Fatalf("a credential with no session still carried %+v", got)
	}
}

// A read that fails binds nothing for that request, and a later request reads
// again instead of freezing the stream unbound.
func TestAFailedSessionAccountReadIsRetried(t *testing.T) {
	src := &fakeSessionAccounts{
		answers: map[string]auth.SessionAccount{"sess-6": {Account: "client", SetBy: auth.SessionAccountChosen}},
		err:     errors.New("database unreachable"),
	}
	s := accountStream(t, src, ownClaims("sess-6"), nil)
	ctx, _ := s.callerContext()
	if got, ok := boundAccount(t, ctx); ok {
		t.Fatalf("a failed read bound %+v", got)
	}
	src.fail(nil)
	// Inside the retry interval nothing is asked again.
	if ctx, _ = s.callerContext(); len(src.calls()) != 1 {
		t.Fatalf("asked again inside the interval: %+v", src.calls())
	}
	s.accessMu.Lock()
	s.sessionAcct.retryAt = time.Now().Add(-time.Second)
	s.accessMu.Unlock()
	ctx, _ = s.callerContext()
	if got, ok := boundAccount(t, ctx); !ok || got.Account != "client" {
		t.Fatalf("after the retry: %+v (bound %v)", got, ok)
	}
}

// (session_account_stream.go holds two: bindCaller, and ownSessionID, which only
// asks a question of a throwaway context.) A handler that builds a request context from ContextWithAccess alone would
// act in no account, invisibly until Push 4. The stream's contexts all go
// through bindCaller; the one other site is the forwarded branch of
// callerContext, whose actor the mesh verified and whose account travels with
// the forward (Task 3.4), not from this node's stream.
func TestEveryStreamContextBindsTheCallerThroughOneHelper(t *testing.T) {
	allowed := map[string]int{"session_account_stream.go": 2, "ai_handlers.go": 1}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(src), "\n") {
			if t := strings.TrimSpace(line); strings.HasPrefix(t, "//") {
				continue
			}
			n += strings.Count(line, "auth.ContextWithAccess(")
		}
		if n != allowed[f] {
			t.Errorf("%s calls auth.ContextWithAccess %d times, want %d: a request context for a person's stream is built by streamSession.bindCaller so it carries the session's account", f, n, allowed[f])
		}
	}
}
