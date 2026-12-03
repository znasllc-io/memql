package edge

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFormerCanvasBookmarkOpensStandaloneMeli(t *testing.T) {
	t.Setenv("MEMQL_DOMAIN", "cluster.test")
	os := &Site{SystemOwned: true, Hostname: "os.cluster.test", Status: "live", Kind: "spa"}
	h := NewHandler(Options{Resolver: staticResolver{site: os}, Opener: mapOpener{"index.html": "OS"}})
	for _, tc := range []struct {
		method, address string
		redirect        bool
	}{
		{http.MethodGet, "https://os.cluster.test/canvas?view=session", true},
		{http.MethodHead, "https://os.cluster.test/canvas/", true},
		{http.MethodGet, "https://acme.cluster.test/canvas/", false},
		{http.MethodGet, "https://os.cluster.test/canvas/assets/old.js", false},
		{http.MethodPost, "https://os.cluster.test/canvas/", false},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.address, nil))
		if tc.redirect {
			if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != "https://meli.cluster.test/" {
				t.Fatalf("%s %s: %d %q", tc.method, tc.address, w.Code, w.Header().Get("Location"))
			}
		} else if w.Header().Get("Location") != "" {
			t.Fatalf("%s %s redirected to %q", tc.method, tc.address, w.Header().Get("Location"))
		}
	}
}
