package edge

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/znasllc-io/memql/component/identity/abuse"
	identityweb "github.com/znasllc-io/memql/component/identity/web"
)

// IDENTITY KEYS AN OS SIGN-IN ON ITS VISITOR (2026-12-06).
//
// MemQL OS posts its sign-in form to its own origin and this edge relays it to
// identity (serveIdentityXHR). Identity's per-IP sign-in budget keys on the
// first X-Forwarded-For entry. The relay sent its own peer there, the ingress
// controller pod, so every OS sign-in drew on the budget of one of a few pods,
// which anybody could spend. Measured with only this test applied to
// e71e9cfff: two visitors at different addresses shared one budget and the
// second was refused, behind either kind of ingress.
//
// The hop is the point: identity's stack is the real one, behind the real
// relay, fed requests the way the ingress delivers them, from the ingress
// pod's address with the X-Forwarded-For the ingress wrote.
func TestIdentityKeysAnOSSignInOnItsVisitor(t *testing.T) {
	const (
		ingressPod     = "10.244.3.17:51234"
		ingressPodAddr = "10.244.3.17"
		visitorA       = "203.0.113.7"
		visitorB       = "198.51.100.9"
	)

	// relay is the edge in front of identity's anti-abuse stack, which allows
	// one sign-in per address, recording the X-Forwarded-For identity receives.
	type relay struct {
		edge     http.Handler
		mu       sync.Mutex
		received []string
	}
	newRelay := func(t *testing.T) *relay {
		t.Helper()
		rl := &relay{}
		stack := &abuse.Middleware{
			Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			IPLimiter: abuse.NewIPRateLimiter(1, nil),
		}
		gated := stack.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		identity := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rl.mu.Lock()
			rl.received = append(rl.received, r.Header.Get("X-Forwarded-For"))
			rl.mu.Unlock()
			gated.ServeHTTP(w, r)
		}))
		t.Cleanup(identity.Close)
		rl.edge = NewHandler(Options{
			Resolver:       staticResolver{site: spaSite()},
			Opener:         mapOpener(map[string]string{"index.html": "SPA"}),
			IdentityTarget: identity.URL,
		})
		return rl
	}
	// signIn posts the OS's sign-in form as the ingress delivers it: from the
	// ingress pod, with forwarded as the X-Forwarded-For (none when empty).
	signIn := func(t *testing.T, rl *relay, email, forwarded string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "https://os.example.com/login",
			strings.NewReader("email="+url.QueryEscape(email)))
		req.RemoteAddr = ingressPod
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", identityweb.NativeMediaType)
		req.Header.Set("Origin", "https://os.example.com")
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		rec := httptest.NewRecorder()
		rl.edge.ServeHTTP(rec, req)
		return rec.Code
	}
	expect := func(t *testing.T, step string, got, want int) {
		t.Helper()
		if got != want {
			t.Errorf("%s: status %d, want %d", step, got, want)
		}
	}
	// identitySaw checks that identity was handed the visitor alone: as the
	// first entry, which identity's budget reads, and as the last, which a
	// right-most rule would read, so either rule finds the visitor.
	identitySaw := func(t *testing.T, rl *relay, want ...string) {
		t.Helper()
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if len(rl.received) != len(want) {
			t.Fatalf("identity received %d requests (%q), want %d", len(rl.received), rl.received, len(want))
		}
		for i, header := range rl.received {
			entries := strings.Split(header, ",")
			first := strings.TrimSpace(entries[0])
			last := strings.TrimSpace(entries[len(entries)-1])
			if first != want[i] || last != want[i] {
				t.Errorf("request %d: identity received X-Forwarded-For %q, want %s alone", i+1, header, want[i])
			}
		}
	}

	// Production's ingress-nginx, with an empty ConfigMap, replaces whatever the
	// caller sent with the address that connected.
	t.Run("behind an ingress that replaces the header", func(t *testing.T) {
		rl := newRelay(t)
		expect(t, "visitor A", signIn(t, rl, "a@example.com", visitorA), http.StatusOK)
		expect(t, "visitor B, at another address", signIn(t, rl, "b@example.com", visitorB), http.StatusOK)
		expect(t, "visitor A again, over its budget", signIn(t, rl, "a@example.com", visitorA), http.StatusTooManyRequests)
		identitySaw(t, rl, visitorA, visitorB, visitorA)
	})

	// An ingress told to trust forwarded headers appends the address that
	// connected to what the caller sent, so every entry left of the last is the
	// caller's to write. A caller who changes it gets no new budget.
	t.Run("behind an ingress that appends to what the caller sent", func(t *testing.T) {
		rl := newRelay(t)
		expect(t, "visitor A", signIn(t, rl, "a@example.com", "192.0.2.1, "+visitorA), http.StatusOK)
		expect(t, "visitor A naming another address of its choosing",
			signIn(t, rl, "a@example.com", "192.0.2.2, "+visitorA), http.StatusTooManyRequests)
		expect(t, "visitor B", signIn(t, rl, "b@example.com", "192.0.2.3, "+visitorB), http.StatusOK)
		identitySaw(t, rl, visitorA, visitorA, visitorB)
	})

	// With no X-Forwarded-For, the request reached the edge without an
	// ingress, and identity hears the peer, as before.
	t.Run("a request that reached the edge without an ingress", func(t *testing.T) {
		rl := newRelay(t)
		expect(t, "the peer", signIn(t, rl, "a@example.com", ""), http.StatusOK)
		identitySaw(t, rl, ingressPodAddr)
	})
}
