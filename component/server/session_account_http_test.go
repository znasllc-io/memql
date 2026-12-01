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
	mu     sync.Mutex
	asked  [][3]string
	answer auth.SessionAccount
	err    error
	doors  map[string]bool
}

func (f *fakeHTTPSessionAccounts) BoundSessionAccount(_ context.Context, sid, user, door string) (auth.SessionAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, [3]string{sid, user, door})
	return f.answer, f.err
}

func (f *fakeHTTPSessionAccounts) LiveDoorAccount(_ context.Context, account string) bool {
	return f.doors[account]
}

func driveArtifactRead(t *testing.T, src HTTPSessionAccounts, claims map[string]any, header http.Header) context.Context {
	t.Helper()
	store := &recordingArtifactStore{LibraryStore: newFakeLibraryStore()}
	h := NewArtifactHandler(ArtifactHandlerOptions{Store: store, SessionAccounts: src})
	req := httptest.NewRequest(http.MethodGet, "/artifacts/artifact-1/content", nil)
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
		doors:  map[string]bool{"client": true},
	}
	claims := map[string]any{"sub": httpAccountUser, "role": "writer", "sid": "v1:identity:authSession:sess-h"}
	ctx := driveArtifactRead(t, src, claims, http.Header{frontdoor.DoorAccountHeader: {"client"}})
	got, ok := auth.SessionAccountFromContext(ctx)
	if !ok || got.Account != "client" || got.SetBy != auth.SessionAccountChosen {
		t.Fatalf("the route's store ran under %+v (bound %v)", got, ok)
	}
	if len(src.asked) != 1 || src.asked[0] != [3]string{"v1:identity:authSession:sess-h", httpAccountUser, "client"} {
		t.Fatalf("asked %+v", src.asked)
	}

	// A door header naming no live door is ignored, never believed.
	src.asked = nil
	driveArtifactRead(t, src, claims, http.Header{frontdoor.DoorAccountHeader: {"third"}})
	if len(src.asked) != 1 || src.asked[0][2] != "" {
		t.Fatalf("an unconfirmed door reached the engine: %+v", src.asked)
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
