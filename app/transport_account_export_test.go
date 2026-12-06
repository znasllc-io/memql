//go:build bff

package app

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/integrations/accounts"
)

// fakeExportSource stands in for *accounts.Exports' three download methods.
type fakeExportSource struct {
	rows       map[string]accounts.Export
	resolveErr error
	recordErr  error

	resolves []string
	opened   []accounts.Export
	openArgs [][2]int64
	recorded []accounts.Export
	users    []string
	ranges   []string
	// requests is the request mark (exportRequestMark) each call's context
	// carried, in call order.
	requests []any
}

// exportRequestMark is a value a test's request memo puts on the context, so
// the fake can tell which request each call ran on.
type exportRequestMark struct{}

func (f *fakeExportSource) ResolveExportForDownload(ctx context.Context, id string) (accounts.Export, bool, error) {
	f.requests = append(f.requests, ctx.Value(exportRequestMark{}))
	f.resolves = append(f.resolves, id)
	if f.resolveErr != nil {
		return accounts.Export{}, false, f.resolveErr
	}
	x, ok := f.rows[id]
	return x, ok, nil
}

func (f *fakeExportSource) OpenExport(ctx context.Context, x accounts.Export, offset, length int64) (io.ReadCloser, error) {
	f.requests = append(f.requests, ctx.Value(exportRequestMark{}))
	f.opened = append(f.opened, x)
	f.openArgs = append(f.openArgs, [2]int64{offset, length})
	return io.NopCloser(strings.NewReader("BYTES-OF-" + x.ID)), nil
}

func (f *fakeExportSource) RecordExportDownload(ctx context.Context, x accounts.Export, userID, rangeAsked string) error {
	f.requests = append(f.requests, ctx.Value(exportRequestMark{}))
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recorded = append(f.recorded, x)
	f.users = append(f.users, userID)
	f.ranges = append(f.ranges, rangeAsked)
	return nil
}

// downloadAs is a download request as the bff's HTTP middleware leaves it after
// it verified a person's bearer: the claims and the token info built from them
// (verifier.AttachToContext) and NO AccessContext, which no HTTP middleware
// attaches (component/server's http_access.go says why). These tests once
// stamped one by hand, a context no request carries, so the route could refuse
// every real caller with the suite green; the handler resolves the caller from
// the claims itself (server.AccountExportHandler.ServeHTTP).
func downloadAs(person, role, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	return r.WithContext(verifier.AttachToContext(r.Context(), &verifier.VerifiedClaims{
		UserId: person, Role: role, Source: verifier.SourceJWT,
		ClaimsMap: map[string]any{"sub": person, "role": role},
	}))
}

func sampleExport(id string) accounts.Export {
	return accounts.Export{
		ID: id, AccountID: "acct-1", AccountName: "Primary account", State: "complete",
		ObjectKey: "account-exports/" + id + ".memqlx", FileName: "primary account.memqlx",
		SizeBytes: int64(len("BYTES-OF-" + id)), SHA256: strings.Repeat("ab", 32), Attempt: 1,
	}
}

func TestAccountExportAdapterMapsTheRecord(t *testing.T) {
	x := sampleExport("exp-1")
	adapter := accountExportDownloads{exports: &fakeExportSource{rows: map[string]accounts.Export{"exp-1": x}}}
	f, ok, err := adapter.ResolveForDownload(context.Background(), "exp-1")
	if err != nil || !ok {
		t.Fatalf("resolve = %v %v", ok, err)
	}
	want := server.AccountExportFile{ID: x.ID, AccountID: x.AccountID, FileName: x.FileName,
		ObjectKey: x.ObjectKey, SHA256: x.SHA256, SizeBytes: x.SizeBytes}
	if f != want {
		t.Fatalf("mapped %+v, want %+v", f, want)
	}
}

func TestAccountExportAdapterNotOkIsNotFound(t *testing.T) {
	adapter := accountExportDownloads{exports: &fakeExportSource{rows: map[string]accounts.Export{}}}
	if _, ok, err := adapter.ResolveForDownload(context.Background(), "exp-gone"); ok || err != nil {
		t.Fatalf("an export the plug-in does not resolve answered ok=%v err=%v", ok, err)
	}
	failing := accountExportDownloads{exports: &fakeExportSource{resolveErr: errors.New("db down")}}
	if _, ok, err := failing.ResolveForDownload(context.Background(), "exp-1"); ok || err == nil {
		t.Fatalf("a lookup failure answered ok=%v err=%v, want the error", ok, err)
	}
}

// Called outside the route, with no request memo, Open and RecordDownload act
// on the row the id names, looked up again, and only when it is still the file
// the route announced.
func TestAccountExportAdapterActsOnTheSameRow(t *testing.T) {
	x := sampleExport("exp-1")
	src := &fakeExportSource{rows: map[string]accounts.Export{"exp-1": x}}
	adapter := accountExportDownloads{exports: src}
	f, _, _ := adapter.ResolveForDownload(context.Background(), "exp-1")

	if err := adapter.RecordDownload(context.Background(), f, "v1:identity:user:p1", "bytes=0-3"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(src.recorded, []accounts.Export{x}) || src.users[0] != "v1:identity:user:p1" || src.ranges[0] != "bytes=0-3" {
		t.Fatalf("recorded %+v by %v with %v, want the whole row", src.recorded, src.users, src.ranges)
	}
	rc, err := adapter.Open(context.Background(), f, 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if !reflect.DeepEqual(src.opened, []accounts.Export{x}) || src.openArgs[0] != [2]int64{2, 5} {
		t.Fatalf("opened %+v at %v", src.opened, src.openArgs)
	}

	// Another export's record must never carry this one's bytes, and a file
	// that changed since the headers were decided is not served.
	for name, forged := range map[string]server.AccountExportFile{
		"another object key": {ID: f.ID, AccountID: f.AccountID, FileName: f.FileName, ObjectKey: "account-exports/other.memqlx", SHA256: f.SHA256, SizeBytes: f.SizeBytes},
		"another digest":     {ID: f.ID, AccountID: f.AccountID, FileName: f.FileName, ObjectKey: f.ObjectKey, SHA256: "00", SizeBytes: f.SizeBytes},
		"another size":       {ID: f.ID, AccountID: f.AccountID, FileName: f.FileName, ObjectKey: f.ObjectKey, SHA256: f.SHA256, SizeBytes: f.SizeBytes + 1},
		"another account":    {ID: f.ID, AccountID: "acct-2", FileName: f.FileName, ObjectKey: f.ObjectKey, SHA256: f.SHA256, SizeBytes: f.SizeBytes},
		"an unknown id":      {ID: "exp-gone", ObjectKey: f.ObjectKey, SHA256: f.SHA256, SizeBytes: f.SizeBytes},
	} {
		before := len(src.opened)
		if _, err := adapter.Open(context.Background(), forged, 0, -1); err == nil {
			t.Errorf("%s: opened", name)
		}
		if err := adapter.RecordDownload(context.Background(), forged, "p", ""); err == nil {
			t.Errorf("%s: recorded", name)
		}
		if len(src.opened) != before {
			t.Errorf("%s: the plug-in was asked to open", name)
		}
	}
}

// ONE RESOLUTION PER REQUEST (Task FX1, Task B5's concern 4). The route as
// mounted installs one request memo per request: the engine's (counted here as
// requestMemo's calls), and the export's, so the export is resolved once, and
// the audit record and the bytes act on that resolution, checked against the
// file the route announced. Every call of the request runs on that request's
// context, and a second request resolves afresh.
func TestADownloadResolvesItsExportOncePerRequest(t *testing.T) {
	x := sampleExport("exp-1")
	src := &fakeExportSource{rows: map[string]accounts.Export{"exp-1": x}}
	handler := server.NewAccountExportHandler(server.AccountExportHandlerOptions{
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Downloads: accountExportDownloads{exports: src},
	})
	requests := 0
	route := accountExportRoute(handler, func(ctx context.Context) context.Context {
		requests++
		return context.WithValue(ctx, exportRequestMark{}, requests)
	})
	person := "v1:identity:user:7d1e5b2a-0c3f-4a9e-8b6d-1f2e3a4b5c6d"
	download := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, downloadAs(person, "owner", "/accounts/exports/exp-1/content"))
		return rec
	}

	rec := download()
	if rec.Code != http.StatusOK || rec.Body.String() != "BYTES-OF-exp-1" {
		t.Fatalf("answered %d %q, want 200 and the file: a person the middleware verified, and nothing else on "+
			"the request, must be served", rec.Code, rec.Body.String())
	}
	if len(src.resolves) != 1 {
		t.Fatalf("one download resolved its export %d times, want once", len(src.resolves))
	}
	if !reflect.DeepEqual(src.recorded, []accounts.Export{x}) || !reflect.DeepEqual(src.opened, []accounts.Export{x}) {
		t.Fatalf("recorded %+v and opened %+v, want the resolved export once each", src.recorded, src.opened)
	}
	if !reflect.DeepEqual(src.users, []string{person}) {
		t.Fatalf("the audit event names %v, want the person the token's subject names (%q)", src.users, person)
	}
	if requests != 1 || !reflect.DeepEqual(src.requests, []any{1, 1, 1}) {
		t.Fatalf("%d request memos for one request, and the calls ran on %v, want one memo every call ran on", requests, src.requests)
	}

	rec = download()
	if rec.Code != http.StatusOK || len(src.resolves) != 2 || requests != 2 {
		t.Fatalf("a second request answered %d after %d resolutions and %d memos, want 200, 2 and 2: a memo kept beyond its request",
			rec.Code, len(src.resolves), requests)
	}

	// Inside one request the record and the bytes still answer only for the
	// file the route announced, and an id it did not resolve is looked up.
	adapter := accountExportDownloads{exports: src}
	one := withExportDownloadMemo(context.Background())
	f, ok, err := adapter.ResolveForDownload(one, "exp-1")
	if err != nil || !ok {
		t.Fatalf("resolve = %v %v", ok, err)
	}
	opened, resolved := len(src.opened), len(src.resolves)
	forged := f
	forged.ObjectKey = "account-exports/other.memqlx"
	if _, err := adapter.Open(one, forged, 0, -1); err == nil {
		t.Error("another object key was opened on the request's resolution")
	}
	if err := adapter.RecordDownload(one, forged, "p", ""); err == nil {
		t.Error("another object key was recorded on the request's resolution")
	}
	if _, err := adapter.Open(one, server.AccountExportFile{ID: "exp-gone", ObjectKey: f.ObjectKey, SHA256: f.SHA256, SizeBytes: f.SizeBytes}, 0, -1); err == nil {
		t.Error("an export the request never resolved was opened")
	}
	if len(src.opened) != opened || len(src.resolves) != resolved+1 {
		t.Errorf("opened %d more and resolved %d more, want none opened and only the unknown id looked up",
			len(src.opened)-opened, len(src.resolves)-resolved)
	}
}

// A lookup that failed is not an answer the request keeps: it is asked again.
func TestADownloadsFailedLookupIsNotKept(t *testing.T) {
	src := &fakeExportSource{rows: map[string]accounts.Export{"exp-1": sampleExport("exp-1")}, resolveErr: errors.New("db down")}
	adapter := accountExportDownloads{exports: src}
	one := withExportDownloadMemo(context.Background())
	if _, _, err := adapter.ResolveForDownload(one, "exp-1"); err == nil {
		t.Fatal("a failed lookup answered no error")
	}
	src.resolveErr = nil
	if _, ok, err := adapter.ResolveForDownload(one, "exp-1"); err != nil || !ok {
		t.Fatalf("after the failure the request answered ok=%v err=%v, want the export", ok, err)
	}
	if len(src.resolves) != 2 {
		t.Fatalf("resolved %d times, want the failure and one more", len(src.resolves))
	}
}

// THE BFF INSTALLS THE ENGINE'S REQUEST MEMO on the download route: the route
// runs outside Execute, which is where a request memo is installed otherwise,
// and without one every ask of the caller's places in the request reads them
// again.
func TestTheDownloadRouteCarriesTheEnginesRequestMemo(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "transport_account_export.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "mountAccountExportDownload" {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.SelectorExpr:
				if n.Sel.Name == "OrganizationReadContext" {
					found["memo"] = true
				}
			case *ast.CallExpr:
				if ident, ok := n.Fun.(*ast.Ident); ok && ident.Name == "accountExportRoute" {
					found["route"] = true
				}
			}
			return true
		})
	}
	if !found["memo"] || !found["route"] {
		t.Fatalf("mountAccountExportDownload no longer mounts accountExportRoute with the engine's OrganizationReadContext (found %v)", found)
	}
}

// An audit failure reaches the handler as an error, so no byte is served.
func TestAccountExportAdapterAuditFailureRefusesTheDownload(t *testing.T) {
	src := &fakeExportSource{rows: map[string]accounts.Export{"exp-1": sampleExport("exp-1")}, recordErr: errors.New("audit refused")}
	h := server.NewAccountExportHandler(server.AccountExportHandlerOptions{
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Downloads: accountExportDownloads{exports: src},
	})
	person := "v1:identity:user:7d1e5b2a-0c3f-4a9e-8b6d-1f2e3a4b5c6d"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, downloadAs(person, "owner", "/accounts/exports/exp-1/content"))
	if rec.Code != http.StatusInternalServerError || len(src.opened) != 0 {
		t.Fatalf("answered %d and opened %d objects, want 500 and none", rec.Code, len(src.opened))
	}
}

// With no accounts plug-in the route is still mounted, answers 404, and the
// startup log says why once.
func TestAccountExportMountWithoutThePluginAnswers404(t *testing.T) {
	t.Setenv("MEMQL_SERVER_PUBLIC_PATH", "")
	var logs bytes.Buffer
	a := &App{mux: http.NewServeMux(), Logger: slog.New(slog.NewTextHandler(&logs, nil))}

	a.mountAccountExportDownload()

	if want := []string{"GET /accounts/exports/"}; !reflect.DeepEqual(a.registeredRoutes, want) {
		t.Fatalf("registered = %v, want %v", a.registeredRoutes, want)
	}
	if n := strings.Count(logs.String(), "account export download"); n != 1 {
		t.Fatalf("logged %d lines about the missing plug-in, want 1:\n%s", n, logs.String())
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts/exports/exp-1/content", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("answered %d, want 404", rec.Code)
	}
}

// THE ROUTE IS MOUNTED BY ONE CALL ON ONE NODE: every other test drives the
// mount itself, so a transportBFF that lost the line would serve no download
// with the suite green. It must also run before createHTTPServer seals the
// surface, and no other node's wiring may carry it.
func TestTheBFFMountsTheAccountExportDownload(t *testing.T) {
	source, err := os.ReadFile("transport_bff.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	mount, seal := strings.Index(text, "a.mountAccountExportDownload()"), strings.Index(text, "a.createHTTPServer()")
	if mount < 0 {
		t.Fatal("transportBFF does not mount the account export download")
	}
	if seal < 0 || mount > seal {
		t.Fatal("the mount must run before createHTTPServer seals the surface")
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file == "transport_bff.go" || strings.HasSuffix(file, "_test.go") {
			continue
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), ".mountAccountExportDownload()") {
			t.Errorf("%s mounts the account export download; it belongs on the bff only", file)
		}
	}
}
