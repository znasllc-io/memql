package utcp

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
)

// work_destination_test.go -- a session for a deployable acts in that
// deployable's Work over this endpoint, and nowhere else.
//
// This endpoint builds its actor from the token's subject and role. It was
// never taught the destination, so a deployable's session read and wrote the
// person's MemQL OS Work here: the calendar tools listed OS events and created
// OS ones, on the path a product's own gateway sends its page down.
//
// Driven through the real handler and a real verifier, because the stub the
// other tests use hands over claims no token produced.

func (f *utcpStandingFixture) tokenFor(t *testing.T, workScope string) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: utcpStandingUser, SessionId: utcpStandingSession, Role: "owner", WorkScope: workScope,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (f *utcpStandingFixture) callTool(token, name string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, UTCPPath+"/tools/"+name, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func TestADeployableSessionActsInItsOwnDestinationOverUTCP(t *testing.T) {
	for _, tc := range []struct{ name, scope string }{
		{"a MemQL OS session", ""},
		{"a deployable's session", "site:studio:production"},
		{"a deployable's sandbox session", "site:studio:sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newFakeEngine()
			f := newUTCPVerifiedFixture(t, engine)
			rec := f.callTool(f.tokenFor(t, tc.scope), "openTool")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body)
			}
			if engine.actorUserSeen != utcpStandingUser {
				t.Fatalf("the tool ran as %q, want the person behind the token", engine.actorUserSeen)
			}
			if engine.actorWorkScopeSeen != tc.scope {
				t.Fatalf("the tool ran in destination %q, want %q: the engine selects and stamps Work rows by it, so this is which Work the call read and wrote",
					engine.actorWorkScopeSeen, tc.scope)
			}
		})
	}
}

// The endpoint says where its session acts in its own configuration, and the
// actor it builds carries that.
//
// Held apart from the request test above on purpose. component/auth also keeps
// the destination of an actor rebuilt for the signed-in person
// (ContextWithAccess), so with both in place the request test passes on either
// one alone. Each half is held here where the other cannot answer for it: the
// configuration is read with no actor built, and the actor is built on a
// context that carries no sign-in.
func TestTheEndpointCarriesTheSessionsDestinationItself(t *testing.T) {
	signedIn := func(class, scope string) *http.Request {
		claims := map[string]any{"sub": utcpStandingUser, "role": "owner", "class": class}
		if scope != "" {
			claims["work_scope"] = scope
		}
		ctx := auth.ContextWithToken(auth.ContextWithClaims(context.Background(), claims), auth.BuildTokenInfo(claims))
		return httptest.NewRequest(http.MethodGet, UTCPPath, nil).WithContext(ctx)
	}
	head := &httpHead{base: Config{Tier: TierInline, ActingWorkScope: "site:left-over:production"}}

	t.Run("the configuration is read from the sign-in", func(t *testing.T) {
		for _, scope := range []string{"", "site:studio:production", "site:studio:sandbox"} {
			cfg := head.configForRequest(signedIn("user", scope))
			if cfg.ActingUser != utcpStandingUser {
				t.Fatalf("scope %q: acting user = %q", scope, cfg.ActingUser)
			}
			if cfg.ActingWorkScope != scope {
				t.Fatalf("the session signed in to %q is configured to act in %q", scope, cfg.ActingWorkScope)
			}
		}
	})

	t.Run("a credential this endpoint does not serve acts nowhere", func(t *testing.T) {
		cfg := head.configForRequest(signedIn("service_account", "site:studio:production"))
		if cfg.ActingUser != "" || cfg.ActingWorkScope != "" {
			t.Fatalf("a refused credential left user=%q destination=%q in the configuration", cfg.ActingUser, cfg.ActingWorkScope)
		}
		if cfg := head.configForRequest(httptest.NewRequest(http.MethodGet, UTCPPath, nil)); cfg.ActingWorkScope != "" {
			t.Fatalf("a request with no sign-in is configured to act in %q: the base configuration leaked into it", cfg.ActingWorkScope)
		}
	})

	t.Run("the actor is built in the configured destination", func(t *testing.T) {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		for _, scope := range []string{"", "site:studio:production"} {
			srv := NewServer(logger, "utcp", "test", nil, Config{ActingUser: utcpStandingUser, ActingRole: "owner", ActingWorkScope: scope})
			ac, ok := auth.AccessFromContext(srv.withActorEnvelope(context.Background()))
			if !ok || ac.UserId != utcpStandingUser {
				t.Fatalf("scope %q: actor = %+v", scope, ac)
			}
			if ac.WorkScope != scope {
				t.Fatalf("the endpoint configured for %q built an actor in %q", scope, ac.WorkScope)
			}
		}
	})
}
