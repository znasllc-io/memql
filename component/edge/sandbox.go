package edge

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

const sandboxScriptPath = "/_memql/sandbox.js"

//go:embed sandbox.js
var sandboxScript []byte

func serveSandboxScript(w http.ResponseWriter, r *http.Request, site *Site) string {
	if !site.StorefrontTesting {
		http.NotFound(w, r)
		return pathClassUnserved
	}
	if r.Method != http.MethodHead && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return pathClassUnserved
	}
	previewHeaders(w)
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "sandbox.js", time.Time{}, bytes.NewReader(sandboxScript))
	return pathClassConfig
}

type reviewNote struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Path    string `json:"path"`
	Element string `json:"element"`
	Body    string `json:"body"`
}
type reviewNotes interface {
	SaveReviewNote(context.Context, *Site, *PreviewGrant, reviewNote) error
}

func (h *Handler) serveReviewNote(w http.ResponseWriter, r *http.Request, site *Site, grant *PreviewGrant) string {
	if grant == nil || !site.StorefrontTesting {
		http.NotFound(w, r)
		return pathClassUnserved
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", 405)
		return pathClassUnserved
	}
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if typ != "application/json" || !accessSameOrigin(r) {
		http.Error(w, "invalid origin or content type", 403)
		return pathClassUnserved
	}
	var n reviewNote
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&n); err != nil || decoder.Decode(new(any)) != io.EOF || !noteUUID.MatchString(n.ID) || !strings.HasPrefix(n.Path, "/") || strings.ContainsAny(n.Path, "?#\r\n") || len(n.Path) > 2048 || len(n.Element) > 1024 || len([]rune(n.Body)) > 2000 || strings.TrimSpace(n.Body) == "" {
		http.Error(w, "invalid review note", 400)
		return pathClassUnserved
	}
	if n.Version != deploymentVersion(site) {
		http.Error(w, "the reviewed version changed", http.StatusConflict)
		return pathClassUnserved
	}
	if !h.shopperRate.allow("review-note|"+site.ID+"|"+grant.ID, time.Now()) {
		http.Error(w, "try again later", 429)
		return pathClassUnserved
	}
	notes, ok := h.previewExec.(reviewNotes)
	if !ok || site.OwnerUserID == "" {
		http.Error(w, "review notes unavailable", 503)
		return pathClassUnserved
	}
	if err := notes.SaveReviewNote(r.Context(), site, grant, n); err != nil {
		http.Error(w, "could not save review note", 503)
		return pathClassUnserved
	}
	w.WriteHeader(http.StatusNoContent)
	return pathClassConfig
}

var noteUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// One fixed note mutation under the site owner's account. The key includes the
// review grant to make delivery retryable without letting a reviewer name an
// existing note. A note never contains page content, form values or query strings.
func (e *engineExecutor) SaveReviewNote(ctx context.Context, s *Site, g *PreviewGrant, n reviewNote) error {
	// A reviewer is a visitor. Scope the fixed write to the resolved site
	// and apply the site owner's ordinary client-account access checks.
	actor := auth.ContextWithCallAccount(auth.ContextWithVisitorBorrow(auth.ContextWithUserActor(ctx, s.OwnerUserID)), s.AccountID)
	key := sha256.Sum256([]byte(s.ID + "\x00" + g.ID + "\x00" + n.ID))
	body := fmt.Sprintf("%s\n\nPage: %s\nVersion: %s", n.Body, n.Path, s.BundleRef)
	if n.Element != "" {
		body += "\nElement: " + n.Element
	}
	call, err := langparser.RenderCall("createNote", map[string]any{"noteId": fmt.Sprintf("review-%x", key[:16]), "title": "Website review · " + s.Hostname, "body": body, "tags": []string{"website-review", s.ID}})
	if err != nil {
		return err
	}
	_, err = e.engine.Execute(actor, "mutation "+call)
	return err
}
