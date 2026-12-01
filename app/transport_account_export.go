//go:build bff

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/integrations/accounts"
)

// mountAccountExportDownload wires GET /accounts/exports/{id}/content (account
// export design, section G; owner-approved HTTP exception 2026-11-12) onto the
// bff's mux. Bff-only, like the Library's byte routes: it is a signed-in
// person's download, and the front door routes /accounts/exports/ to bff-http.
//
// GET only. The handler refuses every other method itself (HEAD included,
// which ServeMux would otherwise admit under a GET pattern).
//
// THE PLUG-IN MAY BE ABSENT. The route still mounts, so a front-door rule never
// falls through to the h2c catch-all, and with a nil Downloads the handler
// answers 404 to everything. One line at startup says why, because "every
// export is not found" with nothing in the logs is the silent shape this tree
// keeps closing.
func (a *App) mountAccountExportDownload() {
	var downloads server.AccountExportDownloads
	if a.engine != nil {
		if provider, _ := a.engine.IntegrationByName(accounts.IntegrationName).(*accounts.Provider); provider != nil && provider.Exports != nil {
			downloads = accountExportDownloads{exports: provider.Exports}
		}
	}
	if downloads == nil {
		a.Logger.Warn("account export download not wired: the accounts plug-in did not materialize on this bff node, so GET /accounts/exports/{id}/content answers 404",
			"component", "accounts")
	}
	handler := server.NewAccountExportHandler(server.AccountExportHandlerOptions{
		Logger:    a.Logger,
		Downloads: downloads,
		// A nil engine must not become a typed-nil interface.
		SessionAccounts: sessionAccountsFor(a.engine),
	})
	// The engine's request memo, which Execute would install for a call over
	// the stream (accountExportRoute says why the route installs it).
	var requestMemo func(context.Context) context.Context
	if a.engine != nil {
		engine := a.engine
		requestMemo = func(ctx context.Context) context.Context {
			ctx, _ = engine.OrganizationReadContext(ctx)
			return ctx
		}
	}
	route := accountExportRoute(handler, requestMemo)
	for _, path := range server.AccountExportPaths() {
		a.handleRoute("GET "+path, route)
	}
}

// accountExportRoute is the download handler with ONE RESOLUTION PER REQUEST
// (Task FX1, Task B5's concern 4). The route runs outside Execute, where a
// request's memo is otherwise installed, so before this every ask a request
// made read again: the export was looked up three times (the handler's
// resolution, then the record's and the open's) and the caller's places in its
// account four times (each lookup's visibility check, then OpenExport's own),
// a few statements each. Each request now gets two memos before the handler
// runs, and nothing else changes about it:
//
//   - requestMemo, the engine's request memo (OrganizationReadContext: a fresh
//     account scope memo and grant memo on the request's own actor, and a
//     holder of failed reads nothing here consults, so every reader answers as
//     it did), so the caller's places are read once per request, whichever
//     check asks;
//   - the export's own memo (withExportDownloadMemo), so the record and the
//     open act on the export the request resolved rather than look it up again
//     (accountExportDownloads.resolve).
//
// Both are made per request and live in its context, never in the handler or
// the adapter, which every request shares: one request's answers cannot reach
// another's. requestMemo may be nil (no engine on this node), and the export
// memo is installed regardless.
func accountExportRoute(handler http.Handler, requestMemo func(context.Context) context.Context) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if requestMemo != nil {
			ctx = requestMemo(ctx)
		}
		handler.ServeHTTP(w, r.WithContext(withExportDownloadMemo(ctx)))
	})
}

// exportDownloadMemoKey carries one download request's resolutions.
type exportDownloadMemoKey struct{}

// exportDownloadMemo is what one download request resolved, by export id. The
// route asks about one export; the map keeps an id the request did not resolve
// (a file that names another) from reading as resolved.
type exportDownloadMemo struct {
	mu       sync.Mutex
	resolved map[string]exportResolution
}

type exportResolution struct {
	export accounts.Export
	ok     bool
}

// withExportDownloadMemo installs a request's export memo on ctx.
func withExportDownloadMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, exportDownloadMemoKey{}, &exportDownloadMemo{resolved: map[string]exportResolution{}})
}

// accountExportSource is the part of *accounts.Exports the route uses, named so
// the adapter can be tested against a fake.
type accountExportSource interface {
	ResolveExportForDownload(ctx context.Context, exportID string) (accounts.Export, bool, error)
	OpenExport(ctx context.Context, x accounts.Export, offset, length int64) (io.ReadCloser, error)
	RecordExportDownload(ctx context.Context, x accounts.Export, userID, rangeAsked string) error
}

// accountExportDownloads implements server.AccountExportDownloads over the
// accounts plug-in.
//
// OPEN AND RECORDDOWNLOAD ACT ON THE EXPORT THE REQUEST RESOLVED. The handler
// passes back only an AccountExportFile, and the adapter is shared by every
// request, so a record kept on the adapter would be a cache keyed by something:
// a stale or crossed entry would hand one export's bytes out under another's
// audit event. The resolution is kept in the request's own memo instead
// (accountExportRoute), by export id, so it is of that request and of that id
// alone, and the record and the bytes are of the row the request resolved.
// Every check stays, in its order: the resolution asks whether the export is
// complete and of an account the caller may handle in bulk, the record and the
// open require the file the handler announced to be the resolved one (same id,
// account, object key, size and digest), and OpenExport asks for the account
// again itself, answered from the engine's request memo. Both refusals are
// errors, which the handler answers with 500 before any byte.
//
// What the second and third lookups also caught, a file removed between the
// handler's resolution and the open, is now caught by the store: a removal
// deletes the object before it marks the record, so the open finds no object
// and the handler answers 500 before any byte, as a removal after the open's
// own lookup always did. A caller outside the route, with no request memo,
// looks the row up again on every call, as before.
type accountExportDownloads struct {
	exports accountExportSource
}

func (d accountExportDownloads) ResolveForDownload(ctx context.Context, exportID string) (server.AccountExportFile, bool, error) {
	x, ok, err := d.resolve(ctx, exportID)
	if err != nil || !ok {
		return server.AccountExportFile{}, false, err
	}
	return accountExportFile(x), true, nil
}

// resolve is ResolveExportForDownload asked at most once per export per
// request: from the request's memo when the route installed one, else asked
// on every call. A lookup that failed is not kept, so it is asked again: an
// error is no answer about the export.
func (d accountExportDownloads) resolve(ctx context.Context, exportID string) (accounts.Export, bool, error) {
	memo, _ := ctx.Value(exportDownloadMemoKey{}).(*exportDownloadMemo)
	if memo == nil {
		return d.exports.ResolveExportForDownload(ctx, exportID)
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if held, seen := memo.resolved[exportID]; seen {
		return held.export, held.ok, nil
	}
	x, ok, err := d.exports.ResolveExportForDownload(ctx, exportID)
	if err != nil {
		return accounts.Export{}, false, err
	}
	memo.resolved[exportID] = exportResolution{export: x, ok: ok}
	return x, ok, nil
}

func (d accountExportDownloads) Open(ctx context.Context, f server.AccountExportFile, offset, length int64) (io.ReadCloser, error) {
	x, err := d.sameRow(ctx, f)
	if err != nil {
		return nil, err
	}
	return d.exports.OpenExport(ctx, x, offset, length)
}

func (d accountExportDownloads) RecordDownload(ctx context.Context, f server.AccountExportFile, userID, rangeAsked string) error {
	x, err := d.sameRow(ctx, f)
	if err != nil {
		return err
	}
	return d.exports.RecordExportDownload(ctx, x, userID, rangeAsked)
}

// sameRow is the export f names as the request resolved it (resolve), required
// to be the file f describes.
func (d accountExportDownloads) sameRow(ctx context.Context, f server.AccountExportFile) (accounts.Export, error) {
	x, ok, err := d.resolve(ctx, f.ID)
	if err != nil {
		return accounts.Export{}, err
	}
	if !ok {
		return accounts.Export{}, fmt.Errorf("account export %s is no longer available for download", f.ID)
	}
	if accountExportFile(x) != f {
		return accounts.Export{}, fmt.Errorf("account export %s changed while it was being downloaded", f.ID)
	}
	return x, nil
}

func accountExportFile(x accounts.Export) server.AccountExportFile {
	return server.AccountExportFile{
		ID: x.ID, AccountID: x.AccountID, FileName: x.FileName,
		ObjectKey: x.ObjectKey, SHA256: x.SHA256, SizeBytes: x.SizeBytes,
	}
}
