package server

import (
	"context"
	"errors"
	"testing"
)

// The client boundary's seam for a shared Library file (SharedFileRows,
// client approval Task B10), against a fake boundary: what each row is asked
// with, and what an engine that cannot be asked, or a read that failed,
// answers. What the boundary itself decides is tested against a real engine
// in component/memql (TestWouldTheBoundaryLetThisPersonReadThisRow) and the
// share and the open in integrations/library (share_boundary_db_test.go).

// fakeShareBoundary records the boundary's accounts by concept and answers
// each person from a list, or with an error.
type fakeShareBoundary struct {
	accounts map[string]string // concept -> the account the engine reads
	readErr  error
	allowed  map[string]bool // person -> may read
	askErr   error
	asked    []map[string]any
}

func (f *fakeShareBoundary) RecordedAccountOfRow(_ context.Context, concept, _ string) (string, bool, error) {
	if f.readErr != nil {
		return "", false, f.readErr
	}
	account, found := f.accounts[concept]
	return account, found, nil
}

func (f *fakeShareBoundary) PersonMayReadRow(_ context.Context, person, _, _ string, payload map[string]any) (bool, error) {
	f.asked = append(f.asked, payload)
	if f.askErr != nil {
		return false, f.askErr
	}
	return f.allowed[person], nil
}

func TestSharedFileRowsAskTheBoundaryAboutTheRowsAsTheEngineRecordsThem(t *testing.T) {
	ctx := context.Background()
	f := &fakeShareBoundary{
		accounts: map[string]string{libraryArtifactConcept: "acme", libraryFileConcept: ""},
		allowed:  map[string]bool{"m2": true},
	}
	// The held rows' own accountId is not believed: the engine's read is the
	// row's account, and none means none.
	artifact := map[string]any{"ownerUserId": "m1", "accountIds": []string{"beta"}, "accountId": "forged"}
	file := map[string]any{"ownerUserId": "m1", "accountId": "forged"}
	rows, err := ReadSharedFileRows(ctx, f, "v1:library:artifact:brief", artifact, "brief-file", file)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Account() != "acme" {
		t.Fatalf("the share files its notices under %q, want the index row's account acme", rows.Account())
	}
	if ok, err := rows.Reach(ctx, "m2"); !ok || err != nil {
		t.Fatalf("m2, whom the boundary admits: %v %v", ok, err)
	}
	if len(f.asked) != 2 || f.asked[0]["accountId"] != "acme" || f.asked[0]["ownerUserId"] != "m1" {
		t.Fatalf("the index row was asked about as %v", f.asked)
	}
	if _, has := f.asked[1]["accountId"]; has {
		t.Fatalf("the file row records no account but was asked about as %v", f.asked[1])
	}
	if artifact["accountId"] != "forged" {
		t.Fatal("asking changed the caller's row")
	}
	// One row refused is the whole file refused.
	if ok, err := rows.Reach(ctx, "dev"); ok || err != nil {
		t.Fatalf("dev, whom the boundary refuses: %v %v", ok, err)
	}

	// A read that failed is an error, never a yes.
	failed := errors.New("the read failed")
	if ok, err := (&SharedFileRows{boundary: &fakeShareBoundary{askErr: failed}, rows: rows.rows}).Reach(ctx, "m2"); ok || !errors.Is(err, failed) {
		t.Fatalf("a failed ask answered %v %v", ok, err)
	}
	if _, err := ReadSharedFileRows(ctx, &fakeShareBoundary{readErr: failed}, "brief", artifact, "brief-file", file); !errors.Is(err, failed) {
		t.Fatalf("a failed read of the account answered %v", err)
	}
	// A row the engine cannot find is no answer about its account, never a
	// row that records none.
	lost := &fakeShareBoundary{accounts: map[string]string{libraryArtifactConcept: ""}, allowed: map[string]bool{"dev": true}}
	if _, err := ReadSharedFileRows(ctx, lost, "brief", artifact, "brief-file", file); err == nil {
		t.Fatal("a file row the engine could not find was taken to record no account")
	}
	// An engine that cannot be asked shares nothing.
	if _, err := ReadSharedFileRows(ctx, struct{}{}, "brief", artifact, "brief-file", file); !errors.Is(err, ErrNoShareBoundary) {
		t.Fatalf("an engine with no client boundary answered %v", err)
	}
}
