package edge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

type noteSink struct {
	*stubPreviewExec
	saved   []reviewNote
	version string
}

func (s *noteSink) SaveReviewNote(_ context.Context, site *Site, _ *PreviewGrant, note reviewNote) error {
	s.saved = append(s.saved, note)
	s.version = site.BundleRef
	return nil
}

func TestSandboxReviewNotesUseTheVersionOnScreen(t *testing.T) {
	owner := previewSiteRow("live")
	owner.OwnerUserID = "author"
	sandbox := sandboxRow(owner)
	sink := &noteSink{stubPreviewExec: newStubPreviewExec()}
	h := previewHandler(owner, sink)
	token := sink.issue(t, PreviewGrant{SiteID: owner.ID, ID: "grant"})
	version := deploymentVersion(previewSite(sandbox, &PreviewGrant{}))
	body := `{"id":"27a2c6bb-92a4-4406-a128-cc704d077b88","path":"/pricing","element":"main > button","body":"Review the label","version":"` + version + `"}`
	for _, test := range []struct {
		name, host, origin, cookie, payload string
		code                                int
	}{
		{"authorized", sandbox.Hostname, sandbox.Hostname, token, body, 204},
		{"previous version", sandbox.Hostname, sandbox.Hostname, token, strings.Replace(body, version, "previous", 1), 409},
		{"cross origin", sandbox.Hostname, "elsewhere.example", token, body, 403},
		{"expired access", sandbox.Hostname, sandbox.Hostname, "", body, 401},
		{"production", owner.Hostname, owner.Hostname, token, body, 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/_memql/sandbox/notes", strings.NewReader(test.payload))
			req.Host = test.host
			req.Header.Set("Origin", "https://"+test.origin)
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: memql.PreviewCookieName, Value: test.cookie})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != test.code {
				t.Errorf("got %d, want %d", rec.Code, test.code)
			}
		})
	}
	if len(sink.saved) != 1 || sink.version != candidateRef {
		t.Fatalf("saved %d notes at %q", len(sink.saved), sink.version)
	}
}

func TestSandboxShopperFormsRequireAnIndependentStoreSelection(t *testing.T) {
	site := previewSiteRow(siteStatusLiveValue)
	site.ShopperForms = true
	site.PreviewStore = nil
	if previewSite(site, &PreviewGrant{}).ShopperForms || !site.ShopperForms {
		t.Fatal("unbound sandbox may submit production shopper forms")
	}
	site.PreviewStore = site.Store
	if !previewSite(site, &PreviewGrant{}).ShopperForms {
		t.Fatal("explicitly selected store should accept sandbox forms")
	}
}

func TestReviewerNoteHonorsTheOwnersClientBoundary(t *testing.T) {
	engine := &fakeEngine{}
	exec := &engineExecutor{engine: engine}
	site := &Site{ID: "website", OwnerUserID: "owner", AccountID: "client"}
	if err := exec.SaveReviewNote(context.Background(), site, &PreviewGrant{ID: "grant"}, reviewNote{ID: "note", Body: "Review this"}); err != nil {
		t.Fatal(err)
	}
	if _, marked := auth.UnattendedAccountFromContext(engine.gotCtx); marked || !auth.BorrowedForVisitor(engine.gotCtx) {
		t.Fatal("a reviewer's submission must use the visitor authority and the owner's ordinary account boundary")
	}
	if account, ok := auth.CallAccountFromContext(engine.gotCtx); !ok || account != "client" {
		t.Fatalf("note account %q, present %v", account, ok)
	}
}
