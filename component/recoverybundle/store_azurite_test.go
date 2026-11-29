package recoverybundle

// store_azurite_test.go -- the Azure store against a REAL blob implementation.
//
// Gated on MEMQL_AZURITE_TEST_CONNECTION_STRING, as
// integrations/azureblob/blocks_azurite_test.go is: store_test.go proves what
// the store does with each answer over a scripted service, and this file
// proves the answers themselves (If-None-Match on an existing blob, an
// existing container, listed metadata and creation times) are the ones Azure
// Blob's API gives. Azurite implements that API.
//
// Run locally with a throwaway emulator:
//
//	docker run -d --name azurite -p 127.0.0.1:10010:10000 \
//	  mcr.microsoft.com/azure-storage/azurite azurite-blob --blobHost 0.0.0.0 --skipApiVersionCheck
//	MEMQL_AZURITE_TEST_CONNECTION_STRING='DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=<the Azurite well-known dev key, from the Azurite README>;BlobEndpoint=http://127.0.0.1:10010/devstoreaccount1;' \
//	  go test ./component/recoverybundle/ -run TestAzureStore -v
//
// --skipApiVersionCheck is the local overlay's own setting
// (deploy/k8s/overlays/local/azurite.yaml): azblob v1.8.2 sends x-ms-version
// 2026-12-06, which an Azurite built before it refuses as InvalidHeaderValue
// on the first request. Real Azure accepts the version; the operations,
// signatures, ETags and conditions are still the emulator's own.
//
// The account key is Azurite's PUBLISHED dev credential, the same for every
// install; it is named rather than pasted because a scanner judges a test file
// exactly as it judges production.
//
// Skips, naming the variable, when the emulator is not there.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
)

const azuriteConnectionStringEnv = "MEMQL_AZURITE_TEST_CONNECTION_STRING"

func TestAzureStoreRoundTrip(t *testing.T) {
	cs := os.Getenv(azuriteConnectionStringEnv)
	if cs == "" {
		t.Skipf("%s is not set; the Azure store is proven against a scripted blob service only in this run", azuriteConnectionStringEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// A container of its own, so EnsureContainer has one to create, and
	// removed afterwards with a client of the test's own.
	container := fmt.Sprintf("recovery-bundle-test-%d", time.Now().UnixNano())
	raw, err := azblob.NewClientFromConnectionString(cs, nil)
	if err != nil {
		t.Fatalf("an Azurite client from %s: the connection string does not parse", azuriteConnectionStringEnv)
	}
	t.Cleanup(func() {
		if _, err := raw.DeleteContainer(context.Background(), container, nil); err != nil {
			t.Logf("removing the test container failed; it is left in the emulator")
		}
	})

	// The connection string reaches the store the way production's does:
	// as a Secret key read through the API.
	f := newFakeAPI(t)
	f.serveKind("", "secrets", true)
	f.put("", "secrets", fxSecret("memql", "memql-secrets", "Opaque", map[string][]byte{"AZURE_BLOB_CONNECTION_STRING": []byte(cs)}, nil))
	dest, err := ParseDestination("http://azurite:10000/devstoreaccount1/memql-db-backups")
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewAzureStore(ctx, f.api(), "memql", dest, CredentialMode{ConnectionString: &connectionStringRef}, container)
	if err != nil {
		t.Fatalf("NewAzureStore failed (the error is not printed: it is built from the emulator's credential)")
	}
	accountKey := connectionStringField(cs, "AccountKey")
	safe := func(err error) string {
		if err == nil {
			return "<nil>"
		}
		if accountKey == "" {
			return err.Error()
		}
		return strings.ReplaceAll(err.Error(), accountKey, "<account key>")
	}

	for i := range 2 {
		if err := store.EnsureContainer(ctx); err != nil {
			t.Fatalf("EnsureContainer, call %d: %s", i+1, safe(err))
		}
	}

	at := time.Now().UTC().Truncate(time.Second)
	name := BlobName(at, "20261126T030006", 1)
	data := append([]byte("MEMQL-RECOVERY-BUNDLE 1\n{}\n"), 0x00, 0x9f, 0xff, 0x80)
	data = append(data, bytes.Repeat([]byte{0x5a, 0xa5}, 64<<10)...)
	meta := map[string]string{
		MetadataKeyFingerprint: fpExpected,
		MetadataBackupID:       "20261126T030006",
		MetadataCreatedAt:      at.Format(time.RFC3339),
	}
	if err := store.Put(ctx, name, data, meta); err != nil {
		t.Fatalf("Put: %s", safe(err))
	}
	if err := store.Put(ctx, name, []byte("a second run's bundle"), meta); !errors.Is(err, ErrExists) {
		t.Fatalf("a second Put of the same name = %s, want ErrExists", safe(err))
	}
	got, err := store.Get(ctx, name)
	if err != nil {
		t.Fatalf("Get: %s", safe(err))
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Get returned %d bytes that are not the %d written: the second Put overwrote, or the read is wrong", len(got), len(data))
	}

	second := BlobName(at, "20261126T030006", 2)
	if err := store.Put(ctx, second, []byte("attempt two"), map[string]string{MetadataKeyFingerprint: fpOther}); err != nil {
		t.Fatalf("Put of the second attempt: %s", safe(err))
	}
	blobs, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List: %s", safe(err))
	}
	if len(blobs) != 2 {
		t.Fatalf("List = %d blobs, want 2: %+v", len(blobs), blobs)
	}
	byName := map[string]BlobInfo{}
	for _, b := range blobs {
		byName[b.Name] = b
	}
	first, ok := byName[name]
	if !ok {
		t.Fatalf("List does not hold %s: %+v", name, blobs)
	}
	if first.Size != int64(len(data)) {
		t.Errorf("listed size = %d, want %d", first.Size, len(data))
	}
	if first.Created.IsZero() || first.Created.Before(at.Add(-time.Minute)) || first.Created.After(time.Now().Add(time.Minute)) {
		t.Errorf("listed creation time %v is not the time of the Put", first.Created)
	}
	for k, v := range meta {
		if first.Metadata[k] != v {
			t.Errorf("listed metadata %s = %q, want %q", k, first.Metadata[k], v)
		}
	}
	if len(first.Metadata) != len(meta) {
		t.Errorf("listed metadata = %v, want exactly %v", first.Metadata, meta)
	}
	if byName[second].Metadata[MetadataKeyFingerprint] != fpOther {
		t.Errorf("the second attempt's metadata = %v", byName[second].Metadata)
	}

	for _, n := range []string{name, second} {
		if err := store.Delete(ctx, n); err != nil {
			t.Fatalf("Delete %s: %s", n, safe(err))
		}
	}
	if err := store.Delete(ctx, name); err != nil {
		t.Errorf("deleting a blob already gone: %s", safe(err))
	}
	if blobs, err := store.List(ctx); err != nil || len(blobs) != 0 {
		t.Errorf("List after Delete = %+v, %s; want none", blobs, safe(err))
	}
	_, err = store.Get(ctx, name)
	if err == nil {
		t.Fatalf("Get of a deleted blob succeeded")
	}
	if accountKey != "" && strings.Contains(err.Error(), accountKey) {
		t.Errorf("a failed Get carries the account key")
	}
}
