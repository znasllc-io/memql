// component/edge/door_account_header_test.go -- the edge names a front door's
// account on what it proxies to the bff (account switching, Task 1.5b).
package edge

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/znasllc-io/memql/component/frontdoor"
)

// proxiedDoorHeader sends one /_memql/ws request through a handler serving
// `site` and returns the door header the upstream received (and whether it
// arrived at all), with the client's own value sent when `client` is non-empty.
func proxiedDoorHeader(t *testing.T, site *Site, client string) (string, bool) {
	t.Helper()
	var got string
	var present bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values(frontdoor.DoorAccountHeader)
		present = len(vals) > 0
		if present {
			got = vals[0]
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	h := NewHandler(Options{
		Resolver:  staticResolver{site: site},
		Opener:    mapOpener(map[string]string{"index.html": "ROOT"}),
		APITarget: upstream.URL,
	})
	req := httptest.NewRequest(http.MethodGet, "/_memql/ws", nil)
	req.Host = site.Hostname
	if client != "" {
		req.Header.Set(frontdoor.DoorAccountHeader, client)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy returned %d", rec.Code)
	}
	return got, present
}

func doorSite() *Site {
	s := osSiteThroughDoor()
	s.Hostname = testAppHost
	return s
}

func clusterOsSite() *Site {
	return &Site{ID: "v1:platform:site:os", Hostname: "os.memql.localhost", Kind: "spa",
		Status: "live", APIProxy: true, SystemOwned: true}
}

func TestTheEdgeNamesTheDoorsAccountOnWhatItProxies(t *testing.T) {
	got, present := proxiedDoorHeader(t, doorSite(), "")
	if !present || got != "acct-1" {
		t.Fatalf("upstream saw %q (present=%v), want the door account's bare id acct-1", got, present)
	}
}

func TestTheEdgeNamesNoAccountOffADoor(t *testing.T) {
	if got, present := proxiedDoorHeader(t, clusterOsSite(), ""); present {
		t.Fatalf("the cluster's own OS site sent %q, want no door header", got)
	}
}

func TestAClientsDoorAccountHeaderNeverSurvivesTheHop(t *testing.T) {
	t.Run("a door replaces it with the real account", func(t *testing.T) {
		got, present := proxiedDoorHeader(t, doorSite(), "acct-evil")
		if !present || got != "acct-1" {
			t.Fatalf("upstream saw %q (present=%v), want acct-1", got, present)
		}
	})
	t.Run("a non-door site loses it", func(t *testing.T) {
		if got, present := proxiedDoorHeader(t, clusterOsSite(), "acct-evil"); present {
			t.Fatalf("a client's header survived the hop as %q", got)
		}
	})
}
