package edge

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// THE BFF HEARS THE VISITOR, NOT THE INGRESS (2026-12-06).
//
// MemQL OS opens its stream through this edge: it dials /_memql/ws on its own
// origin, and serveAPI relays it to the bff. The bff's WebSocket bridge vouches
// for the address that request came from to the stream it opens, and an admin
// action taken on that stream names the address on its audit record. The relay
// sent the bff its own peer, the ingress controller pod, as X-Forwarded-For
// (SetXForwarded), so every admin action taken in MemQL OS would have named a
// pod. The identity relay had the same shape until 928e723af
// (TestIdentityKeysAnOSSignInOnItsVisitor).
//
// Requests arrive the way the ingress delivers them: from the ingress pod's
// address, with the X-Forwarded-For the ingress wrote.
func TestTheBFFHearsTheVisitor(t *testing.T) {
	const (
		ingressPod     = "10.244.3.17:51234"
		ingressPodAddr = "10.244.3.17"
		visitor        = "203.0.113.7"
	)

	var (
		mu       sync.Mutex
		received [][]string
	)
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.Header.Values("X-Forwarded-For"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(bff.Close)
	relay := NewHandler(Options{
		Resolver: staticResolver{site: &Site{
			ID: "os", Hostname: "os.example.com", Status: "live", Kind: "spa", APIProxy: true,
		}},
		Opener:    mapOpener(map[string]string{"index.html": "OS"}),
		APITarget: bff.URL,
	})
	// bffHeard relays one stream request and returns the X-Forwarded-For lines
	// the bff received.
	bffHeard := func(t *testing.T, forwarded string) []string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "https://os.example.com/_memql/ws", nil)
		req.Host = "os.example.com"
		req.RemoteAddr = ingressPod
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		rec := httptest.NewRecorder()
		relay.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("relay answered %d; the stand-in bff answers 200", rec.Code)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(received) == 0 {
			t.Fatal("the request never reached the bff")
		}
		return received[len(received)-1]
	}

	t.Run("behind an ingress that replaces the header", func(t *testing.T) {
		if got := bffHeard(t, visitor); !slices.Equal(got, []string{visitor}) {
			t.Fatalf("the bff heard %q; want the visitor %s alone", got, visitor)
		}
	})
	t.Run("behind an ingress that appends to it", func(t *testing.T) {
		// The left entry is the caller's own claim. The bff must not be handed
		// it, or a caller would choose the address its audit records name.
		if got := bffHeard(t, "192.0.2.1, "+visitor); !slices.Equal(got, []string{visitor}) {
			t.Fatalf("the bff heard %q; want the visitor %s alone", got, visitor)
		}
	})
	t.Run("with no header, the bff hears the peer", func(t *testing.T) {
		if got := bffHeard(t, ""); !slices.Equal(got, []string{ingressPodAddr}) {
			t.Fatalf("the bff heard %q; want the peer %s", got, ingressPodAddr)
		}
	})
}
