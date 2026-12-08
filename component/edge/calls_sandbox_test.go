package edge

import (
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

type callsSandboxOpener struct {
	opened string
}

func (o *callsSandboxOpener) Open(ref string) (fs.FS, error) {
	o.opened = ref
	return mapOpener{"index.html": "ROOT"}.Open(ref)
}

func callsSandboxSiteForTest() *Site {
	return callsSite(func(s *Site) {
		s.StorefrontTesting = true
		s.Hostname = "test--demo.example.com"
		s.BundleRef = "blob://production/"
		s.CandidateRef = "blob://candidate/"
	})
}

func callsSandboxMappingForTest(t *testing.T, site *Site) {
	t.Helper()
	t.Setenv("MEMQL_CALLS_DESTINATIONS", fmt.Sprintf(`{"websiteSiteId":%q,"sandboxSiteId":"sandbox-site","productionSiteId":"production-site","sandboxHost":%q,"productionHost":"demo.example.com"}`, site.ID, site.Hostname))
}

func TestMappedCallsSandboxServesPublicCandidateWithSandboxAuthority(t *testing.T) {
	site := callsSandboxSiteForTest()
	callsSandboxMappingForTest(t, site)
	up := newAccessUpstream(t)
	opener := &callsSandboxOpener{}
	h := NewHandler(Options{
		Resolver:       staticResolver{site: site},
		Opener:         opener,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		APITarget:      up.server.URL,
		IdentityTarget: up.server.URL,
	})

	root := serveAccess(h, accessRequest(http.MethodGet, "/", ""))
	if root.Code != http.StatusOK || root.Body.String() != "ROOT" {
		t.Fatalf("sandbox root = %d %q", root.Code, root.Body.String())
	}
	if opener.opened != site.CandidateRef {
		t.Fatalf("opened bundle = %q, want candidate %q", opener.opened, site.CandidateRef)
	}
	if site.BundleRef != "blob://production/" {
		t.Fatalf("public sandbox mutated the cached site: %q", site.BundleRef)
	}
	if got := root.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Fatalf("X-Robots-Tag = %q", got)
	}
	if strings.Contains(root.Body.String(), sandboxScriptPath) {
		t.Fatal("public Calls page contains member-only sandbox controls")
	}

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/_memql/calls/join"},
		{http.MethodPost, "/_memql/calls/agent"},
		{http.MethodGet, "/_memql/calls/utcp.json"},
	}
	for i, route := range routes {
		rec := serveAccess(h, callsFrom(route.method, route.path, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %q", route.path, rec.Code, rec.Body.String())
		}
		hits := up.all()
		if len(hits) != i+1 {
			t.Fatalf("%s produced %d bff hits, want %d", route.path, len(hits), i+1)
		}
		if got := hits[i].header.Get(CallsStampSiteHeader); got != "sandbox-site" {
			t.Fatalf("%s Calls runtime stamp = %q, want sandbox-site", route.path, got)
		}
		if got := hits[i].header.Get(CallsStampOwnerHeader); got != site.OwnerUserID {
			t.Fatalf("%s Calls owner stamp = %q, want %q", route.path, got, site.OwnerUserID)
		}
	}
}

func TestMappedCallsSandboxKeepsMemberOnlyRoutesClosed(t *testing.T) {
	for _, path := range []string{
		"/memql/ws",
		runtimeConfigPath,
		sandboxScriptPath,
		"/_memql/sandbox/notes",
		"/_memql/calls/not-a-route",
	} {
		t.Run(path, func(t *testing.T) {
			site := callsSandboxSiteForTest()
			callsSandboxMappingForTest(t, site)
			up := newAccessUpstream(t)
			h := callsHandler(t, site, up.server.URL)
			rec := serveAccess(h, accessRequest(http.MethodGet, path, ""))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s = %d, want 401", path, rec.Code)
			}
			if got := up.count(); got != 0 {
				t.Fatalf("%s reached the bff %d times", path, got)
			}
		})
	}
}

func TestCallsSandboxPublicSurfaceRequiresItsExactValidMapping(t *testing.T) {
	for _, mapping := range []string{
		"",
		"{",
		`{"websiteSiteId":"another-site","sandboxSiteId":"sandbox-site","productionSiteId":"production-site","sandboxHost":"test--demo.example.com","productionHost":"demo.example.com"}`,
	} {
		t.Run(mapping, func(t *testing.T) {
			t.Setenv("MEMQL_CALLS_DESTINATIONS", mapping)
			site := callsSandboxSiteForTest()
			up := newAccessUpstream(t)
			h := callsHandler(t, site, up.server.URL)
			for _, request := range []*http.Request{
				accessRequest(http.MethodGet, "/", ""),
				callsFrom(http.MethodPost, "/_memql/calls/join", ""),
			} {
				rec := serveAccess(h, request)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s %s = %d, want 401", request.Method, request.URL.Path, rec.Code)
				}
			}
			if got := up.count(); got != 0 {
				t.Fatalf("unmapped sandbox reached the bff %d times", got)
			}
		})
	}
}
