package recoverybundle

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
)

func TestBlobNameSortsByTime(t *testing.T) {
	// The design record's example spelling.
	if got := BlobName(time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC), "20261126T030006", 1); got != "2026-11-26T031640Z--20261126T030006.mrb" {
		t.Fatalf("BlobName = %q", got)
	}
	times := []time.Time{
		time.Date(2026, 1, 2, 23, 59, 59, 0, time.UTC),
		time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC),
		time.Date(2026, 11, 26, 3, 16, 41, 0, time.UTC),
		time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 9, 5, 7, 0, time.UTC),
		time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	// Backup ids that sort against the times, and the unpaired night.
	ids := []string{"zzzz", "", "20261201T030007", "0", "20261126T030006", "a"}
	var names []string
	for i, at := range times {
		names = append(names, BlobName(at, ids[i], 1))
	}
	if !slices.IsSorted(names) {
		t.Errorf("names do not sort by time: %v", names)
	}
	// The name is the UTC time whatever zone the time arrives in.
	east := time.FixedZone("UTC+5", 5*60*60)
	if a, b := BlobName(times[1].In(east), "x", 1), BlobName(times[1], "x", 1); a != b {
		t.Errorf("BlobName in another zone = %q, want %q", a, b)
	}
}

func TestBlobNameAttemptSuffix(t *testing.T) {
	at := time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC)
	for _, tc := range []struct {
		backupID string
		attempt  int
		want     string
	}{
		{"20261126T030006", 1, "2026-11-26T031640Z--20261126T030006.mrb"},
		{"20261126T030006", 0, "2026-11-26T031640Z--20261126T030006.mrb"},
		{"20261126T030006", 2, "2026-11-26T031640Z--20261126T030006-2.mrb"},
		{"20261126T030006", 5, "2026-11-26T031640Z--20261126T030006-5.mrb"},
		{"", 1, "2026-11-26T031640Z--none.mrb"},
		{"", 3, "2026-11-26T031640Z--none-3.mrb"},
	} {
		if got := BlobName(at, tc.backupID, tc.attempt); got != tc.want {
			t.Errorf("BlobName(%q, %d) = %q, want %q", tc.backupID, tc.attempt, got, tc.want)
		}
	}
	seen := map[string]bool{}
	for attempt := 1; attempt <= 5; attempt++ {
		seen[BlobName(at, "20261126T030006", attempt)] = true
	}
	if len(seen) != 5 {
		t.Errorf("five attempts gave %d names", len(seen))
	}
}

// A backup id is the Backup object's status, which whoever can write Backups
// sets; the name it lands in stays one blob in the container's top level.
func TestBlobNameKeepsABackupIDToOneSegment(t *testing.T) {
	got := BlobName(time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC), "../a/b c?d", 1)
	if strings.ContainsAny(got, "/ ?") || !strings.HasSuffix(got, ".mrb") {
		t.Errorf("BlobName = %q", got)
	}
}

// ---------------------------------------------------------------------------
// The store against a scripted blob service. Azurite (store_azurite_test.go)
// proves the real semantics; these prove what the store does with answers a
// healthy emulator never gives: refusals, conflicts, and text that must not
// travel.
// ---------------------------------------------------------------------------

const (
	fxStorageAccount = "fxaccount"
	fxContainer      = "memql-recovery-bundles"
)

// Synthetic credentials, named after nothing real. The account key must be
// valid base64, which the SDK decodes before signing.
var (
	fxAccountKey   = base64.StdEncoding.EncodeToString([]byte("fx-storage-account-key-not-real-7f31"))
	fxSASSignature = "fx-sas-signature-5d2a%2Bnot%2Freal%3D"
)

var emulatorDest = Destination{Account: "devstoreaccount1", ServiceURL: "http://azurite:10000/devstoreaccount1/", Emulator: true}

var connectionStringRef = SecretKeyRef{Namespace: "memql", Secret: "memql-secrets", Key: "AZURE_BLOB_CONNECTION_STRING"}

// noRetries keeps a refused request from being retried for seconds.
var noRetries = &azblob.ClientOptions{ClientOptions: policy.ClientOptions{Retry: policy.RetryOptions{MaxRetries: -1}}}

type fakeBlobRequest struct {
	method, path, query string
	header              http.Header
	body                []byte
}

// fakeBlobService answers every request with what reply says, and keeps each
// request, headers and body included.
type fakeBlobService struct {
	srv   *httptest.Server
	mu    sync.Mutex
	reqs  []fakeBlobRequest
	reply func(w http.ResponseWriter, r *http.Request)
}

func newFakeBlobService(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) *fakeBlobService {
	t.Helper()
	b := &fakeBlobService{reply: reply}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.reqs = append(b.reqs, fakeBlobRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), body: body})
		b.mu.Unlock()
		b.reply(w, r)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *fakeBlobService) requests() []fakeBlobRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.reqs)
}

func (b *fakeBlobService) accountKeyConnectionString() string {
	return "DefaultEndpointsProtocol=http;AccountName=" + fxStorageAccount + ";AccountKey=" + fxAccountKey +
		";BlobEndpoint=" + b.srv.URL + "/" + fxStorageAccount + ";"
}

func (b *fakeBlobService) sasConnectionString() string {
	return "BlobEndpoint=" + b.srv.URL + "/" + fxStorageAccount +
		";SharedAccessSignature=sv=2023-01-03&ss=b&srt=co&sp=rwdlac&se=2099-01-01T00%3A00%3A00Z&sig=" + fxSASSignature
}

// blobError writes a storage service refusal the way Azure does: the code
// in x-ms-error-code and, but for HEAD, an XML body.
func blobErrorReply(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if code != "" {
		w.Header().Set("x-ms-error-code", code)
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><Error><Code>`+code+`</Code><Message>`+message+`</Message></Error>`)
}

func created(w http.ResponseWriter, status int) {
	w.Header().Set("ETag", `"0x8DCFAKE"`)
	w.Header().Set("Last-Modified", time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC).Format(http.TimeFormat))
	w.WriteHeader(status)
}

// newConnectionStringStore is the store an emulator-backed ObjectStore gives:
// cs sits in memql-secrets with a trailing newline (how a value pasted into a
// Secret often arrives), read through the fake API.
func newConnectionStringStore(t *testing.T, cs string) (*azureStore, *fakeAPI) {
	t.Helper()
	f := newFakeAPI(t)
	f.serveKind("", "secrets", true)
	f.put("", "secrets", fxSecret("memql", "memql-secrets", "Opaque", map[string][]byte{
		"AZURE_BLOB_CONNECTION_STRING": []byte(cs + "\n"),
	}, nil))
	s, err := newAzureStore(context.Background(), f.api(), "memql", emulatorDest,
		CredentialMode{ConnectionString: &connectionStringRef}, fxContainer, noRetries)
	if err != nil {
		t.Fatalf("newAzureStore: %v", withoutCredentials(err))
	}
	return s, f
}

// withoutCredentials is err's text with the synthetic credentials taken out, so a
// failure message never prints them either.
func withoutCredentials(err error) string {
	if err == nil {
		return "<nil>"
	}
	text := err.Error()
	for _, s := range []string{fxAccountKey, fxSASSignature, "fx-sas-signature-5d2a"} {
		text = strings.ReplaceAll(text, s, "<credential>")
	}
	return text
}

func requireNoCredential(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s succeeded, want a failure", what)
	}
	text := err.Error()
	for _, s := range []string{fxAccountKey, "fx-sas-signature-5d2a", "SharedKey"} {
		if strings.Contains(text, s) {
			t.Errorf("%s: the error carries a credential: %s", what, withoutCredentials(err))
		}
	}
}

func TestConnectionStringIsReadThroughTheAPI(t *testing.T) {
	b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { created(w, http.StatusOK) })
	s, f := newConnectionStringStore(t, b.accountKeyConnectionString())
	if n := f.requestsFor("/api/v1/namespaces/memql/secrets/memql-secrets"); n != 1 {
		t.Errorf("the connection string Secret was read %d times, want 1", n)
	}
	// The connection string decides where the store writes, as it decides
	// where barman does; the destination's URL is not used.
	if got, want := s.client.URL(), b.srv.URL+"/"+fxStorageAccount+"/"; got != want {
		t.Errorf("the store writes to %s, want the connection string's endpoint %s", got, want)
	}
	if len(b.requests()) != 0 {
		t.Errorf("building the store called the blob service")
	}

	// A reference with no namespace is the given namespace's Secret.
	ref := connectionStringRef
	ref.Namespace = ""
	if _, err := newAzureStore(context.Background(), f.api(), "memql", emulatorDest, CredentialMode{ConnectionString: &ref}, fxContainer, noRetries); err != nil {
		t.Errorf("a reference with no namespace: %s", withoutCredentials(err))
	}
}

func TestConnectionStringProblemsArePrerequisites(t *testing.T) {
	const secretPath = "/api/v1/namespaces/memql/secrets/memql-secrets"
	const notAConnectionString = "fx-not-a-connection-string-1b9a"
	for _, tc := range []struct {
		name     string
		setup    func(f *fakeAPI)
		mentions []string
	}{
		{name: "no Secret", setup: func(f *fakeAPI) {}, mentions: []string{"memql/memql-secrets", "does not exist"}},
		{
			name:     "the Secret forbidden",
			setup:    func(f *fakeAPI) { f.answer(secretPath, http.StatusForbidden, `{"kind":"Status","code":403}`) },
			mentions: []string{"memql/memql-secrets", "403"},
		},
		{
			name: "no such key",
			setup: func(f *fakeAPI) {
				f.put("", "secrets", fxSecret("memql", "memql-secrets", "Opaque", map[string][]byte{"OTHER": []byte("x")}, nil))
			},
			mentions: []string{"AZURE_BLOB_CONNECTION_STRING"},
		},
		{
			name: "not a connection string",
			setup: func(f *fakeAPI) {
				f.put("", "secrets", fxSecret("memql", "memql-secrets", "Opaque", map[string][]byte{
					"AZURE_BLOB_CONNECTION_STRING": []byte(notAConnectionString),
				}, nil))
			},
			mentions: []string{"memql/memql-secrets/AZURE_BLOB_CONNECTION_STRING", "connection string"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.serveKind("", "secrets", true)
			tc.setup(f)
			_, err := NewAzureStore(context.Background(), f.api(), "memql", emulatorDest, CredentialMode{ConnectionString: &connectionStringRef}, fxContainer)
			var pe *PrerequisiteError
			if !errors.As(err, &pe) {
				t.Fatalf("NewAzureStore = %v, want a *PrerequisiteError", withoutCredentials(err))
			}
			for _, m := range tc.mentions {
				if !strings.Contains(pe.What, m) {
					t.Errorf("the prerequisite %q does not say %q", pe.What, m)
				}
			}
			if strings.Contains(err.Error(), notAConnectionString) {
				t.Errorf("the error quotes the Secret's value")
			}
		})
	}
}

func TestNewAzureStoreRefusesAContainerAzureWouldRefuse(t *testing.T) {
	f := newFakeAPI(t)
	for _, c := range []string{"", "ab", "Memql-Bundles", "memql_bundles", "memql--bundles", "-memql", "memql-", "a/b", strings.Repeat("a", 64)} {
		_, err := NewAzureStore(context.Background(), f.api(), "memql", emulatorDest, CredentialMode{ConnectionString: &connectionStringRef}, c)
		var re *RefusedError
		if !errors.As(err, &re) {
			t.Errorf("container %q: NewAzureStore = %v, want a *RefusedError", c, withoutCredentials(err))
		}
	}
	if n := len(f.requested()); n != 0 {
		t.Errorf("a refused container still read the connection string (%d requests)", n)
	}
	if _, err := NewAzureStore(context.Background(), f.api(), "memql", emulatorDest, CredentialMode{}, fxContainer); err == nil {
		t.Errorf("a store with no credential was built")
	}
}

func TestEnsureContainer(t *testing.T) {
	type reply struct {
		status int
		code   string
	}
	for _, tc := range []struct {
		name          string
		probe, create reply
		wantCreate    bool
		// prerequisite says the outcome is a *PrerequisiteError naming these;
		// failure, a plain error naming these; neither, success.
		prerequisite, failure []string
	}{
		{name: "there already", probe: reply{http.StatusOK, ""}},
		{name: "created", probe: reply{http.StatusNotFound, "ContainerNotFound"}, create: reply{http.StatusCreated, ""}, wantCreate: true},
		{
			name: "created by another run meanwhile", probe: reply{http.StatusNotFound, "ContainerNotFound"},
			create: reply{http.StatusConflict, "ContainerAlreadyExists"}, wantCreate: true,
		},
		{
			name: "absent, and this credential may not create it", probe: reply{http.StatusNotFound, "ContainerNotFound"},
			create: reply{http.StatusForbidden, "AuthorizationPermissionMismatch"}, wantCreate: true,
			prerequisite: []string{fxContainer, fxStorageAccount, "does not exist", "scripts/deploy/recovery-bundle-azure.sh", "has not been run"},
		},
		{
			// A role scoped to a container that does not exist cannot exist,
			// so production's missing container answers 403, not 404.
			name: "out of this credential's reach", probe: reply{http.StatusForbidden, "AuthorizationPermissionMismatch"},
			create: reply{http.StatusForbidden, "AuthorizationPermissionMismatch"}, wantCreate: true,
			prerequisite: []string{fxContainer, fxStorageAccount, "scripts/deploy/recovery-bundle-azure.sh", "has not been run"},
		},
		{
			name: "the credential itself refused", probe: reply{http.StatusForbidden, "AuthenticationFailed"},
			prerequisite: []string{fxStorageAccount, "AuthenticationFailed"},
		},
		{
			name: "being deleted", probe: reply{http.StatusNotFound, "ContainerNotFound"},
			create: reply{http.StatusConflict, "ContainerBeingDeleted"}, wantCreate: true,
			failure: []string{fxContainer, "409", "ContainerBeingDeleted"},
		},
		{name: "the service failing", probe: reply{http.StatusInternalServerError, "InternalError"}, failure: []string{fxContainer, "500"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) {
				var rp reply
				switch {
				case r.URL.Query().Get("restype") != "container":
					rp = reply{http.StatusBadRequest, "UnexpectedRequest"}
				case r.Method == http.MethodHead || r.Method == http.MethodGet:
					rp = tc.probe
				case r.Method == http.MethodPut:
					rp = tc.create
				}
				if rp.status < 300 {
					created(w, rp.status)
					return
				}
				blobErrorReply(w, r, rp.status, rp.code, "fake refusal")
			})
			// The messages name the account the connection string reaches,
			// fxaccount, not the destination's.
			s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
			err := s.EnsureContainer(context.Background())

			var creates int
			for _, r := range b.requests() {
				if r.method == http.MethodPut {
					creates++
					if r.path != "/"+fxStorageAccount+"/"+fxContainer {
						t.Errorf("created %s, want the container %s", r.path, fxContainer)
					}
				}
			}
			if (creates > 0) != tc.wantCreate {
				t.Errorf("create requests = %d, want any: %v", creates, tc.wantCreate)
			}
			var pe *PrerequisiteError
			switch {
			case tc.prerequisite != nil:
				if !errors.As(err, &pe) {
					t.Fatalf("EnsureContainer = %v, want a *PrerequisiteError", withoutCredentials(err))
				}
				for _, m := range tc.prerequisite {
					if !strings.Contains(pe.What, m) {
						t.Errorf("the prerequisite %q does not say %q", pe.What, m)
					}
				}
			case tc.failure != nil:
				if err == nil || errors.As(err, &pe) {
					t.Fatalf("EnsureContainer = %v, want a failure that is not a prerequisite", withoutCredentials(err))
				}
				for _, m := range tc.failure {
					if !strings.Contains(err.Error(), m) {
						t.Errorf("the failure %q does not say %q", withoutCredentials(err), m)
					}
				}
			case err != nil:
				t.Fatalf("EnsureContainer: %v", withoutCredentials(err))
			}
		})
	}
}

func TestPutWritesOnlyANewBlobWithTheMetadataAsGiven(t *testing.T) {
	b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { created(w, http.StatusCreated) })
	s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
	data := []byte("MEMQL-RECOVERY-BUNDLE 1\n{}\n\x00\x9f\xff ciphertext")
	meta := map[string]string{MetadataKeyFingerprint: fpExpected, MetadataBackupID: "20261126T030006", MetadataCreatedAt: "2026-11-26T03:16:40Z"}
	name := BlobName(time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC), "20261126T030006", 1)
	if err := s.Put(context.Background(), name, data, meta); err != nil {
		t.Fatalf("Put: %v", withoutCredentials(err))
	}
	reqs := b.requests()
	if len(reqs) != 1 {
		t.Fatalf("Put made %d requests, want one Put Blob", len(reqs))
	}
	r := reqs[0]
	if r.method != http.MethodPut || r.path != "/"+fxStorageAccount+"/"+fxContainer+"/"+name {
		t.Errorf("Put sent %s %s", r.method, r.path)
	}
	if got := r.header.Get("If-None-Match"); got != "*" {
		t.Errorf("If-None-Match = %q, want *: a run must never overwrite a bundle", got)
	}
	if got := r.header.Get("x-ms-blob-type"); got != "BlockBlob" {
		t.Errorf("x-ms-blob-type = %q", got)
	}
	for k, v := range meta {
		if got := r.header.Get("x-ms-meta-" + k); got != v {
			t.Errorf("metadata %s = %q, want %q", k, got, v)
		}
	}
	if !bytes.Equal(r.body, data) {
		t.Errorf("the service received %d bytes, not the %d given", len(r.body), len(data))
	}
}

func TestPutOnATakenNameIsErrExists(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusConflict, "BlobAlreadyExists"},
		{http.StatusPreconditionFailed, "ConditionNotMet"},
		{http.StatusPreconditionFailed, "LeaseIdMissing"}, // a leased blob: the name is taken
		{http.StatusConflict, ""},
		{http.StatusPreconditionFailed, ""},
	} {
		b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { blobErrorReply(w, r, tc.status, tc.code, "taken") })
		s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
		err := s.Put(context.Background(), "2026-11-26T031640Z--none.mrb", []byte("x"), nil)
		if !errors.Is(err, ErrExists) {
			t.Errorf("%d %s: Put = %v, want ErrExists", tc.status, tc.code, withoutCredentials(err))
		}
		if err != nil && !strings.Contains(err.Error(), "2026-11-26T031640Z--none.mrb") {
			t.Errorf("%d %s: the error %q does not name the blob", tc.status, tc.code, withoutCredentials(err))
		}
	}
}

func TestStoreErrorsCarryNoCredential(t *testing.T) {
	// A service that echoes what it was sent, the account key and the
	// request's Authorization header included, in its refusal.
	echo := func(w http.ResponseWriter, r *http.Request) {
		blobErrorReply(w, r, http.StatusForbidden, "AuthorizationFailure",
			"refused "+fxAccountKey+" "+r.Header.Get("Authorization")+" "+r.URL.String())
	}
	ctx := context.Background()
	name := "2026-11-26T031640Z--none.mrb"

	t.Run("account key", func(t *testing.T) {
		s, _ := newConnectionStringStore(t, newFakeBlobService(t, echo).accountKeyConnectionString())
		err := s.Put(ctx, name, []byte("x"), nil)
		requireNoCredential(t, "Put", err)
		if err != nil && (!strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), name)) {
			t.Errorf("the Put error %q does not keep the operation and the status", withoutCredentials(err))
		}
		_, err = s.Get(ctx, name)
		requireNoCredential(t, "Get", err)
		requireNoCredential(t, "Delete", s.Delete(ctx, name))
		_, err = s.List(ctx)
		requireNoCredential(t, "List", err)
	})

	t.Run("an error code that is not a code", func(t *testing.T) {
		b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) {
			blobErrorReply(w, r, http.StatusForbidden, fxAccountKey, "refused")
		})
		s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
		requireNoCredential(t, "Put", s.Put(ctx, name, []byte("x"), nil))
	})

	t.Run("a SAS, refused", func(t *testing.T) {
		s, _ := newConnectionStringStore(t, newFakeBlobService(t, echo).sasConnectionString())
		requireNoCredential(t, "Put", s.Put(ctx, name, []byte("x"), nil))
		requireNoCredential(t, "EnsureContainer", s.EnsureContainer(ctx))
	})

	t.Run("a SAS, no answer", func(t *testing.T) {
		// The client's own error for a request that got no answer quotes the
		// request's URL, SAS query and all.
		b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { hangUp(w) })
		s, _ := newConnectionStringStore(t, b.sasConnectionString())
		err := s.Put(ctx, name, []byte("x"), nil)
		requireNoCredential(t, "Put", err)
		if err != nil && !strings.Contains(err.Error(), name) {
			t.Errorf("the Put error %q does not name the operation", withoutCredentials(err))
		}
		_, err = s.Get(ctx, name)
		requireNoCredential(t, "Get", err)
	})
}

func TestGetRefusesWhatIsLargerThanABundle(t *testing.T) {
	b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(MaxFileBytes+1))
		w.Header().Set("ETag", `"0x8DCFAKE"`)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "MEMQL-RECOVERY-BUNDLE 1\n")
	})
	s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
	if data, err := s.Get(context.Background(), "2026-11-26T031640Z--none.mrb"); err == nil {
		t.Fatalf("Get read %d bytes of a blob over the bundle limit", len(data))
	}
}

func TestPutRefusesMoreThanABundle(t *testing.T) {
	b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { created(w, http.StatusCreated) })
	s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
	if err := s.Put(context.Background(), "2026-11-26T031640Z--none.mrb", make([]byte, MaxFileBytes+1), nil); err == nil {
		t.Fatalf("Put wrote more than a bundle can be")
	}
	if n := len(b.requests()); n != 0 {
		t.Errorf("an oversized Put reached the service (%d requests)", n)
	}
}

func TestDeleteOfABlobAlreadyGoneIsDone(t *testing.T) {
	status := http.StatusNotFound
	b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) {
		blobErrorReply(w, r, status, map[int]string{http.StatusNotFound: "BlobNotFound", http.StatusForbidden: "AuthorizationPermissionMismatch"}[status], "x")
	})
	s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
	if err := s.Delete(context.Background(), "2026-10-01T031640Z--none.mrb"); err != nil {
		t.Errorf("deleting a blob already gone: %v", withoutCredentials(err))
	}
	status = http.StatusForbidden
	if err := s.Delete(context.Background(), "2026-10-01T031640Z--none.mrb"); err == nil {
		t.Errorf("a refused delete succeeded")
	}
	if r := b.requests(); len(r) != 2 || r[0].method != http.MethodDelete {
		t.Errorf("requests = %+v, want two deletes", r)
	}
}

func TestStoreRefusesAnEmptyName(t *testing.T) {
	b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { created(w, http.StatusCreated) })
	s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
	ctx := context.Background()
	if err := s.Put(ctx, "", []byte("x"), nil); err == nil {
		t.Errorf("Put of an empty name succeeded")
	}
	if _, err := s.Get(ctx, ""); err == nil {
		t.Errorf("Get of an empty name succeeded")
	}
	if err := s.Delete(ctx, ""); err == nil {
		t.Errorf("Delete of an empty name succeeded")
	}
	if n := len(b.requests()); n != 0 {
		t.Errorf("an empty name reached the service (%d requests)", n)
	}
}

// ---------------------------------------------------------------------------
// Workload identity
// ---------------------------------------------------------------------------

var workloadIdentityEnv = []string{"AZURE_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_FEDERATED_TOKEN_FILE"}

var realDest = Destination{Account: "stexample", ServiceURL: "https://stexample.blob.core.windows.net/"}

// setWorkloadIdentityEnv sets what the Azure webhook injects, to synthetic
// values; the credential reads its token file only when asked for a token.
func setWorkloadIdentityEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AZURE_CLIENT_ID", "00000000-0000-0000-0000-00000000c11d")
	t.Setenv("AZURE_TENANT_ID", "00000000-0000-0000-0000-0000000000aa")
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", t.TempDir()+"/azure-identity-token")
}

func TestWorkloadIdentityWithoutEnvIsPrerequisiteError(t *testing.T) {
	cases := map[string][]string{"all three": workloadIdentityEnv}
	for _, v := range workloadIdentityEnv {
		cases[v] = []string{v}
	}
	for name, missing := range cases {
		for _, how := range []string{"unset", "empty"} {
			t.Run(name+" "+how, func(t *testing.T) {
				setWorkloadIdentityEnv(t)
				for _, v := range missing {
					t.Setenv(v, "")
					if how == "unset" {
						if err := os.Unsetenv(v); err != nil {
							t.Fatal(err)
						}
					}
				}
				f := newFakeAPI(t)
				_, err := NewAzureStore(context.Background(), f.api(), "memql", realDest, CredentialMode{WorkloadIdentity: true}, fxContainer)
				var pe *PrerequisiteError
				if !errors.As(err, &pe) || pe.What != "workload identity is not set up for this ServiceAccount" {
					t.Fatalf("NewAzureStore = %v, want the workload identity prerequisite", err)
				}
				if n := len(f.requested()); n != 0 {
					t.Errorf("workload identity read the API (%d requests)", n)
				}
			})
		}
	}
}

func TestWorkloadIdentityStoreWritesToTheDestination(t *testing.T) {
	setWorkloadIdentityEnv(t)
	f := newFakeAPI(t)
	st, err := NewAzureStore(context.Background(), f.api(), "memql", realDest, CredentialMode{WorkloadIdentity: true}, fxContainer)
	if err != nil {
		t.Fatalf("NewAzureStore: %v", err)
	}
	s, ok := st.(*azureStore)
	if !ok {
		t.Fatalf("NewAzureStore gave a %T", st)
	}
	if got := s.client.URL(); got != realDest.ServiceURL {
		t.Errorf("the store writes to %s, want %s", got, realDest.ServiceURL)
	}
	if n := len(f.requested()); n != 0 {
		t.Errorf("workload identity read the API (%d requests)", n)
	}
}

// barman's emulator path takes only a connection string, and a token is
// never offered to a host that is not Azure's.
func TestWorkloadIdentityRefusesTheEmulator(t *testing.T) {
	setWorkloadIdentityEnv(t)
	_, err := NewAzureStore(context.Background(), newFakeAPI(t).api(), "memql", emulatorDest, CredentialMode{WorkloadIdentity: true}, fxContainer)
	var re *RefusedError
	if !errors.As(err, &re) {
		t.Fatalf("NewAzureStore = %v, want a *RefusedError", err)
	}
}

func entraRefusal(status int, body string) error {
	u, _ := url.Parse("https://login.microsoftonline.com/00000000-0000-0000-0000-0000000000aa/oauth2/v2.0/token")
	return &azidentity.AuthenticationFailedError{RawResponse: &http.Response{
		StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status),
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)),
		Request: &http.Request{Method: http.MethodPost, URL: u},
	}}
}

// A token request Entra ID refuses is a setup problem (exit 4) with the
// codes that name it; an outage there is a failure (exit 5).
func TestRefusedTokenRequestIsAPrerequisite(t *testing.T) {
	err := storeFailure("reading container "+fxContainer, entraRefusal(http.StatusBadRequest,
		`{"error":"invalid_client","error_description":"AADSTS700213: No matching federated identity record found for presented assertion subject.","error_codes":[700213]}`), nil)
	var pe *PrerequisiteError
	if !errors.As(err, &pe) {
		t.Fatalf("storeFailure = %v, want a *PrerequisiteError", err)
	}
	for _, m := range []string{fxContainer, "400", "AADSTS700213", "scripts/deploy/recovery-bundle-azure.sh"} {
		if !strings.Contains(pe.What, m) {
			t.Errorf("the prerequisite %q does not say %q", pe.What, m)
		}
	}
	if strings.Contains(pe.What, "\n") {
		t.Errorf("the prerequisite spans lines: %q", pe.What)
	}

	err = storeFailure("reading container "+fxContainer, entraRefusal(http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`), nil)
	if err == nil || errors.As(err, &pe) || !strings.Contains(err.Error(), "503") {
		t.Errorf("an Entra outage = %v, want a failure naming 503 that is not a prerequisite", err)
	}
}

func TestStoreFailureKeepsContextErrors(t *testing.T) {
	err := storeFailure("listing "+fxContainer, &url.Error{Op: "Get", URL: "http://127.0.0.1/x?sig=" + fxSASSignature, Err: context.DeadlineExceeded}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("storeFailure = %v, want it to answer errors.Is(context.DeadlineExceeded)", withoutCredentials(err))
	}
	requireNoCredential(t, "a timed-out request", err)
}

// Text is scrubbed before it is cut to one line: a credential straddling the
// 512-byte cut would otherwise leave its prefix, which no longer matches the
// whole credential and so is not taken out.
func TestStoreFailureScrubsBeforeItCuts(t *testing.T) {
	secret := "fx-straddling-credential-0123456789abcdef"
	for _, at := range []int{490, 500, 505, 511} {
		err := storeFailure("writing c/n", errors.New(strings.Repeat("x", at)+secret+" and more"), []string{secret})
		if text := err.Error(); strings.Contains(text, secret[:6]) {
			t.Errorf("a credential at byte %d leaves %q in the error", at, text[max(0, len(text)-40):])
		}
	}
}

// Only a 409 or a 412 means the name is taken: a refusal, a missing container
// or a failing service is reported as itself, and the night does not move to
// the next name for it.
func TestPutFailuresOtherThanATakenNameAreNotErrExists(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusForbidden, "AuthorizationPermissionMismatch"},
		{http.StatusNotFound, "ContainerNotFound"},
		{http.StatusInternalServerError, "InternalError"},
		{http.StatusServiceUnavailable, "ServerBusy"},
	} {
		b := newFakeBlobService(t, func(w http.ResponseWriter, r *http.Request) { blobErrorReply(w, r, tc.status, tc.code, "no") })
		s, _ := newConnectionStringStore(t, b.accountKeyConnectionString())
		err := s.Put(context.Background(), "2026-11-26T031640Z--none.mrb", []byte("x"), nil)
		if err == nil || errors.Is(err, ErrExists) {
			t.Errorf("%d %s: Put = %v, want a failure that is not ErrExists", tc.status, tc.code, withoutCredentials(err))
		}
	}
}
