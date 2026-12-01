package app

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/memql"
)

// The download route's engine adapter is the production path for opening a
// shared Library file (client approval Task B10): EngineLibraryStore.SharedFile
// asks it the client boundary's two questions (server.LibraryShareBoundary).
// The library package's tests open shared files through a store of their own,
// so this is the one test that the adapter asks the engine and does not answer
// for itself. An adapter that answered for itself would serve a client's file
// to anybody a share names, whatever the boundary says.
//
// No database is needed to tell: an adapter over no engine must refuse both
// questions about a row of a client account, which is the engine's own answer
// with nothing to read from, and must answer a row of no account as the engine
// does, reading nothing.
func TestTheDownloadRoutesEngineAdapterAsksTheEnginesClientBoundary(t *testing.T) {
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatal(err)
	}
	adapter := &AttachmentEngineAdapter{}
	ctx := context.Background()

	if _, _, err := adapter.RecordedAccountOfRow(ctx, "v1:library:file", "brief"); err == nil {
		t.Fatal("the adapter answered the account a file records without an engine to read it")
	}
	if ok, err := adapter.PersonMayReadRow(ctx, "dev", "v1:library:file", "brief", map[string]any{"accountId": "acme"}); ok || err == nil {
		t.Fatalf("the adapter answered for a client's file without an engine to ask: %v %v", ok, err)
	}
	if ok, err := adapter.PersonMayReadRow(ctx, "dev", "v1:library:file", "brief", map[string]any{"ownerUserId": "m1"}); !ok || err != nil {
		t.Fatalf("a file of no account is anybody's to open, as the engine answers it: %v %v", ok, err)
	}
}
