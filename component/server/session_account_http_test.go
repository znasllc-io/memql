package server

// The session's account on the bff's HTTP routes that act for a person
// (account switching, Task 1.5; session_account_http.go).

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/frontdoor"
)

// recordingArtifactStore is a LibraryStore that remembers the context of the
// first read the route made, which is the one a real store runs its engine
// calls under.
type recordingArtifactStore struct {
	LibraryStore
	mu   sync.Mutex
	seen context.Context
}

func (s *recordingArtifactStore) Artifact(ctx context.Context, _ string) (*LibraryArtifactRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = ctx
	}
	return nil, nil
}

type fakeHTTPSessionAccounts struct {
	mu        sync.Mutex
	asked     [][3]string
	answer    auth.SessionAccount
	err       error
	doorHosts map[string]string
}

func (f *fakeHTTPSessionAccounts) BoundSessionAccount(_ context.Context, sid, user, door string) (auth.SessionAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, [3]string{sid, user, door})
	return f.answer, f.err
}

func (f *fakeHTTPSessionAccounts) DoorAccountForHost(_ context.Context, host string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.doorHosts[host]
}

func driveArtifactRead(t *testing.T, src HTTPSessionAccounts, claims map[string]any, header http.Header) context.Context {
	t.Helper()
	return driveArtifactReadHost(t, src, claims, header, "example.com")
}

func driveArtifactReadHost(t *testing.T, src HTTPSessionAccounts, claims map[string]any, header http.Header, host string) context.Context {
	t.Helper()
	store := &recordingArtifactStore{LibraryStore: newFakeLibraryStore()}
	h := NewArtifactHandler(ArtifactHandlerOptions{Store: store, SessionAccounts: src})
	req := httptest.NewRequest(http.MethodGet, "/artifacts/artifact-1/content", nil)
	req.Host = host
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req = req.WithContext(auth.ContextWithClaims(req.Context(), claims))
	h.ServeHTTP(httptest.NewRecorder(), req)
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.seen == nil {
		t.Fatal("the route never reached its store")
	}
	return store.seen
}

const httpAccountUser = "v1:identity:user:http-account"

func TestAPersonsHttpRouteCarriesTheSessionsAccount(t *testing.T) {
	src := &fakeHTTPSessionAccounts{
		answer: auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen},
		doorHosts: map[string]string{
			"app.memql.client.test": "client",
			"api.memql.client.test": "client",
		},
	}
	claims := map[string]any{"sub": httpAccountUser, "role": "writer", "sid": "v1:identity:authSession:sess-h"}
	ctx := driveArtifactReadHost(t, src, claims, http.Header{frontdoor.DoorAccountHeader: {"client"}}, "app.memql.client.test")
	got, ok := auth.SessionAccountFromContext(ctx)
	if !ok || got.Account != "client" || got.SetBy != auth.SessionAccountChosen {
		t.Fatalf("the route's store ran under %+v (bound %v)", got, ok)
	}
	if len(src.asked) != 1 || src.asked[0] != [3]string{"v1:identity:authSession:sess-h", httpAccountUser, "client"} {
		t.Fatalf("asked %+v", src.asked)
	}

	for _, test := range []struct {
		name, host, stamped, wantDoor string
	}{
		{"another door", "app.memql.client.test", "third", ""},
		{"ordinary host", "example.com", "client", ""},
		{"direct API door", "api.memql.client.test", "", "client"},
		{"contradictory stamp", "api.memql.client.test", "third", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			src.asked = nil
			header := http.Header{}
			if test.stamped != "" {
				header.Set(frontdoor.DoorAccountHeader, test.stamped)
			}
			driveArtifactReadHost(t, src, claims, header, test.host)
			if len(src.asked) != 1 || src.asked[0][2] != test.wantDoor {
				t.Fatalf("engine asked %+v, want door %q", src.asked, test.wantDoor)
			}
		})
	}
}

// Only a person's own signed-in request binds; a failed read binds nothing.
func TestAnHttpRouteBindsNothingForWhatIsNotAPersonsSession(t *testing.T) {
	for name, claims := range map[string]map[string]any{
		"no sid":      {"sub": httpAccountUser, "role": "writer"},
		"an app":      {"sub": httpAccountUser, "role": "writer", "sid": "sess-h", "class": "app_session"},
		"a PAT":       {"sub": httpAccountUser, "role": "writer", "sid": "sess-h", "pat_id": "p"},
		"a badge":     {"sub": httpAccountUser, "role": "writer", "sid": "sess-h", "class": "badge"},
		"a role test": {"sub": httpAccountUser, "role": "writer", "sid": "sess-h", "class": auth.RoleTestClass},
	} {
		t.Run(name, func(t *testing.T) {
			src := &fakeHTTPSessionAccounts{answer: auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen}}
			ctx := driveArtifactRead(t, src, claims, nil)
			if got, ok := auth.SessionAccountFromContext(ctx); ok {
				t.Fatalf("bound %+v", got)
			}
			if len(src.asked) != 0 {
				t.Fatalf("asked the engine: %+v", src.asked)
			}
		})
	}
	t.Run("a failed read", func(t *testing.T) {
		src := &fakeHTTPSessionAccounts{err: errors.New("database unreachable")}
		ctx := driveArtifactRead(t, src, map[string]any{"sub": httpAccountUser, "role": "writer", "sid": "sess-h"}, nil)
		if got, ok := auth.SessionAccountFromContext(ctx); ok {
			t.Fatalf("a failed read bound %+v", got)
		}
	})
}

func TestADeployableSessionCarriesItsAccountOnHTTP(t *testing.T) {
	src := &fakeHTTPSessionAccounts{answer: auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen}}
	claims := map[string]any{"sub": httpAccountUser, "role": "writer", "sid": "sess-deployable", "work_scope": "site:canvas:production"}
	ctx := driveArtifactRead(t, src, claims, nil)
	got, ok := auth.SessionAccountFromContext(ctx)
	if !ok || got.Account != "client" {
		t.Fatalf("the deployable session carried %+v (bound %v), want client", got, ok)
	}
	if len(src.asked) != 1 || src.asked[0] != [3]string{"sess-deployable", httpAccountUser, ""} {
		t.Fatalf("asked %+v", src.asked)
	}
}
