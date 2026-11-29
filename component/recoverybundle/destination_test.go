package recoverybundle

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestParseDestination(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		want       Destination
		// mentions are what a refusal must say; empty means the path parses.
		mentions []string
	}{
		{
			name: "real Azure, the account in the host",
			path: "https://stexample.blob.core.windows.net/memql-db-backups/",
			want: Destination{Account: "stexample", ServiceURL: "https://stexample.blob.core.windows.net/"},
		},
		{
			// Azure names accounts in lower case and DNS reads a host in any
			// case, so capitals in the account name the same account.
			name: "real Azure, the account typed with capitals",
			path: "https://StExample.blob.core.windows.net/memql-db-backups/",
			want: Destination{Account: "stexample", ServiceURL: "https://stexample.blob.core.windows.net/"},
		},
		{
			name: "the storage emulator, the account in the first path segment",
			path: "http://azurite:10000/devstoreaccount1/memql-db-backups",
			want: Destination{Account: "devstoreaccount1", ServiceURL: "http://azurite:10000/devstoreaccount1/", Emulator: true},
		},
		{
			// barman reads only the host of a real account, whatever the
			// scheme, and the cnpg-db component's own gate recommends this
			// spelling in its failure message.
			name: "real Azure under barman's azure scheme",
			path: "azure://stexample.blob.core.windows.net/memql-db-backups/",
			want: Destination{Account: "stexample", ServiceURL: "https://stexample.blob.core.windows.net/"},
		},
		{
			name: "a path prefix after the container",
			path: "https://stexample.blob.core.windows.net/memql-db-backups/memql-db",
			want: Destination{Account: "stexample", ServiceURL: "https://stexample.blob.core.windows.net/"},
		},
		{
			// memql#4460: the container where the account belongs.
			name:     "a container in the host",
			path:     "azure://memql-db-backups/",
			mentions: []string{"host", ".blob.core.windows.net", "https://<account>.blob.core.windows.net/<container>/"},
		},
		{
			name:     "real Azure with no container",
			path:     "https://x.blob.core.windows.net",
			mentions: []string{"container"},
		},
		{
			name:     "real Azure with an empty container",
			path:     "https://stexample.blob.core.windows.net/",
			mentions: []string{"container"},
		},
		{
			name:     "the emulator with no container",
			path:     "http://azurite:10000/devstoreaccount1",
			mentions: []string{"container"},
		},
		{
			name:     "an account name Azure does not allow",
			path:     "https://Not_An_Account.blob.core.windows.net/memql-db-backups/",
			mentions: []string{"account"},
		},
		{name: "S3", path: "s3://b/", mentions: []string{"S3"}},
		{name: "Google Cloud Storage", path: "gs://b/", mentions: []string{"Google Cloud Storage"}},
		{name: "another scheme on a real host", path: "ftp://stexample.blob.core.windows.net/c/", mentions: []string{"ftp"}},
		{name: "not a URL", path: "PATCH-ME-IN-THE-OVERLAY", mentions: []string{"URL"}},
		{name: "empty", path: "", mentions: []string{"URL"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseDestination(tc.path)
			if len(tc.mentions) == 0 {
				if err != nil {
					t.Fatalf("ParseDestination(%q): %v", tc.path, err)
				}
				if got != tc.want {
					t.Fatalf("ParseDestination(%q) = %+v, want %+v", tc.path, got, tc.want)
				}
				return
			}
			var re *RefusedError
			if !errors.As(err, &re) {
				t.Fatalf("ParseDestination(%q) = %+v, %v; want a *RefusedError", tc.path, got, err)
			}
			if got != (Destination{}) {
				t.Errorf("a refused destination came back with %+v", got)
			}
			for _, m := range tc.mentions {
				if !strings.Contains(re.Why, m) {
					t.Errorf("the refusal %q does not say %q", re.Why, m)
				}
			}
		})
	}
}

// TestParseDestinationNeverQuotesAQuery: a destinationPath carries no
// credential in barman's grammar, but one pasted with a SAS query would
// otherwise reach stderr and the status record through the refusal.
func TestParseDestinationNeverQuotesAQuery(t *testing.T) {
	const sig = "fx-sas-signature-0c4e"
	for _, path := range []string{
		"https://stexample.blob.core.windows.net/?sig=" + sig,
		"azure://memql-db-backups/?sig=" + sig,
		"s3://b/?sig=" + sig,
		"https://user:" + sig + "@stexample.blob.core.windows.net/",
	} {
		_, err := ParseDestination(path)
		if err == nil {
			t.Fatalf("a destination with no container parsed")
		}
		if strings.Contains(err.Error(), sig) {
			t.Errorf("the refusal of a destination quotes its query or user info")
		}
	}
}

func objectStoreWith(conf map[string]any, retention string) map[string]any {
	spec := map[string]any{"configuration": conf}
	if retention != "" {
		spec["retentionPolicy"] = retention
	}
	return map[string]any{
		"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore",
		"metadata": map[string]any{"name": "db-backups", "namespace": "memql"},
		"spec":     spec,
	}
}

func newObjectStoreFixture(t *testing.T, store map[string]any) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.serveGroup(groupBarman, "v1")
	f.serveKind(groupBarman, "objectstores", true)
	f.serveKind("", "secrets", true)
	if store != nil {
		f.put(groupBarman, "objectstores", store)
	}
	return f
}

func requireNoSecretRequest(t *testing.T, f *fakeAPI) {
	t.Helper()
	for _, r := range f.requested() {
		if strings.Contains(r, "/secrets") {
			t.Errorf("reading the ObjectStore read a Secret: %s", r)
		}
	}
}

func TestReadObjectStore(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conf      map[string]any
		retention string
		want      CredentialMode
	}{
		{
			name: "a connection string, as the local overlay has it",
			conf: map[string]any{
				"destinationPath": "http://azurite:10000/devstoreaccount1/memql-db-backups",
				"azureCredentials": map[string]any{"connectionString": map[string]any{
					"name": "memql-secrets", "key": "AZURE_BLOB_CONNECTION_STRING",
				}},
			},
			retention: "7d",
			want:      CredentialMode{ConnectionString: &SecretKeyRef{Namespace: "memql", Secret: "memql-secrets", Key: "AZURE_BLOB_CONNECTION_STRING"}},
		},
		{
			name: "workload identity, as the cloud overlay has it",
			conf: map[string]any{
				"destinationPath":  "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{"inheritFromAzureAD": true},
			},
			retention: "30d",
			want:      CredentialMode{WorkloadIdentity: true},
		},
		{
			// barman takes the account from the host and never reads
			// storageAccount, so beside inheritFromAzureAD it changes nothing.
			name: "workload identity beside a storageAccount barman ignores",
			conf: map[string]any{
				"destinationPath": "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{
					"inheritFromAzureAD": true,
					"storageAccount":     map[string]any{"name": "memql-secrets", "key": "AZURE_STORAGE_ACCOUNT"},
				},
			},
			retention: "30d",
			want:      CredentialMode{WorkloadIdentity: true},
		},
		{
			name: "no retention policy comes back empty, for the caller to report",
			conf: map[string]any{
				"destinationPath":  "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{"inheritFromAzureAD": true},
			},
			want: CredentialMode{WorkloadIdentity: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newObjectStoreFixture(t, objectStoreWith(tc.conf, tc.retention))
			dest, mode, retention, err := ReadObjectStore(context.Background(), f.api(), "memql", "db-backups")
			if err != nil {
				t.Fatalf("ReadObjectStore: %v", err)
			}
			if dest != tc.conf["destinationPath"] {
				t.Errorf("destinationPath = %q, want %q", dest, tc.conf["destinationPath"])
			}
			if retention != tc.retention {
				t.Errorf("retention = %q, want %q", retention, tc.retention)
			}
			if mode.WorkloadIdentity != tc.want.WorkloadIdentity {
				t.Errorf("WorkloadIdentity = %v, want %v", mode.WorkloadIdentity, tc.want.WorkloadIdentity)
			}
			switch {
			case (mode.ConnectionString == nil) != (tc.want.ConnectionString == nil):
				t.Errorf("ConnectionString = %v, want %v", mode.ConnectionString, tc.want.ConnectionString)
			case mode.ConnectionString != nil && *mode.ConnectionString != *tc.want.ConnectionString:
				t.Errorf("ConnectionString = %v, want %v", *mode.ConnectionString, *tc.want.ConnectionString)
			}
			requireNoSecretRequest(t, f)
		})
	}
}

func TestReadObjectStoreRefusesOtherBackends(t *testing.T) {
	secretRef := func(key string) map[string]any { return map[string]any{"name": "memql-secrets", "key": key} }
	for _, tc := range []struct {
		name     string
		conf     map[string]any
		mentions []string
	}{
		{
			name: "Amazon S3",
			conf: map[string]any{
				"destinationPath": "s3://memql-db-backups/",
				"s3Credentials":   map[string]any{"accessKeyId": secretRef("ACCESS_KEY_ID"), "secretAccessKey": secretRef("ACCESS_SECRET_KEY")},
			},
			mentions: []string{"S3", "s3Credentials"},
		},
		{
			name: "Google Cloud Storage",
			conf: map[string]any{
				"destinationPath":   "gs://memql-db-backups/",
				"googleCredentials": map[string]any{"gkeEnvironment": true},
			},
			mentions: []string{"Google Cloud Storage", "googleCredentials"},
		},
		{
			name: "S3 credentials beside Azure ones",
			conf: map[string]any{
				"destinationPath":  "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{"inheritFromAzureAD": true},
				"s3Credentials":    map[string]any{"inheritFromIAMRole": true},
			},
			mentions: []string{"s3Credentials"},
		},
		{
			name: "a storage account key",
			conf: map[string]any{
				"destinationPath": "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{
					"storageAccount": secretRef("AZURE_STORAGE_ACCOUNT"), "storageKey": secretRef("AZURE_STORAGE_KEY"),
				},
			},
			mentions: []string{"storageKey", "connectionString", "inheritFromAzureAD"},
		},
		{
			name: "a SAS token",
			conf: map[string]any{
				"destinationPath": "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{
					"storageAccount": secretRef("AZURE_STORAGE_ACCOUNT"), "storageSasToken": secretRef("AZURE_STORAGE_SAS_TOKEN"),
				},
			},
			mentions: []string{"storageSasToken"},
		},
		{
			name: "the default Azure credential chain",
			conf: map[string]any{
				"destinationPath":  "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{"useDefaultAzureCredentials": true},
			},
			mentions: []string{"useDefaultAzureCredentials"},
		},
		{
			name: "two credentials at once",
			conf: map[string]any{
				"destinationPath": "https://stexample.blob.core.windows.net/memql-db-backups/",
				"azureCredentials": map[string]any{
					"connectionString": secretRef("AZURE_BLOB_CONNECTION_STRING"), "inheritFromAzureAD": true,
				},
			},
			mentions: []string{"connectionString", "inheritFromAzureAD"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newObjectStoreFixture(t, objectStoreWith(tc.conf, "30d"))
			_, _, _, err := ReadObjectStore(context.Background(), f.api(), "memql", "db-backups")
			var re *RefusedError
			if !errors.As(err, &re) {
				t.Fatalf("ReadObjectStore = %v, want a *RefusedError", err)
			}
			for _, m := range append(tc.mentions, "memql/db-backups") {
				if !strings.Contains(re.Why, m) {
					t.Errorf("the refusal %q does not say %q", re.Why, m)
				}
			}
			requireNoSecretRequest(t, f)
		})
	}
}

func TestReadObjectStoreMissingPiecesArePrerequisites(t *testing.T) {
	const path = "/apis/barmancloud.cnpg.io/v1/namespaces/memql/objectstores/db-backups"
	azure := map[string]any{"inheritFromAzureAD": true}
	for _, tc := range []struct {
		name     string
		store    map[string]any
		setup    func(f *fakeAPI)
		mentions []string
	}{
		{name: "no ObjectStore", mentions: []string{"memql/db-backups", "does not exist"}},
		{
			name:     "the ObjectStore forbidden",
			store:    objectStoreWith(map[string]any{"destinationPath": "https://stexample.blob.core.windows.net/c/", "azureCredentials": azure}, "30d"),
			setup:    func(f *fakeAPI) { f.answer(path, http.StatusForbidden, `{"kind":"Status","code":403}`) },
			mentions: []string{"memql/db-backups", "403"},
		},
		{
			name:     "the Barman Cloud plugin not installed",
			setup:    func(f *fakeAPI) { f.dropGroup(groupBarman) },
			mentions: []string{groupBarman, "not installed"},
		},
		{
			name:     "no destinationPath",
			store:    objectStoreWith(map[string]any{"azureCredentials": azure}, "30d"),
			mentions: []string{"destinationPath"},
		},
		{
			name:     "no credential",
			store:    objectStoreWith(map[string]any{"destinationPath": "https://stexample.blob.core.windows.net/c/"}, "30d"),
			mentions: []string{"azureCredentials"},
		},
		{
			name: "a credential block naming nothing this job can use",
			store: objectStoreWith(map[string]any{
				"destinationPath":  "https://stexample.blob.core.windows.net/c/",
				"azureCredentials": map[string]any{"inheritFromAzureAD": false},
			}, "30d"),
			mentions: []string{"connectionString", "inheritFromAzureAD"},
		},
		{
			name: "a connection string naming no key",
			store: objectStoreWith(map[string]any{
				"destinationPath":  "http://azurite:10000/devstoreaccount1/c",
				"azureCredentials": map[string]any{"connectionString": map[string]any{"name": "memql-secrets"}},
			}, "7d"),
			mentions: []string{"connectionString", "key"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newObjectStoreFixture(t, tc.store)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, _, _, err := ReadObjectStore(context.Background(), f.api(), "memql", "db-backups")
			var pe *PrerequisiteError
			if !errors.As(err, &pe) {
				t.Fatalf("ReadObjectStore = %v, want a *PrerequisiteError", err)
			}
			for _, m := range tc.mentions {
				if !strings.Contains(pe.What, m) {
					t.Errorf("the prerequisite %q does not say %q", pe.What, m)
				}
			}
			requireNoSecretRequest(t, f)
		})
	}
}

func TestReadObjectStoreRefusesNamesThatAreNotNames(t *testing.T) {
	f := newObjectStoreFixture(t, nil)
	for _, tc := range []struct{ ns, name string }{{"memql/../kube-system", "db-backups"}, {"memql", "db-backups?watch=1"}, {"", "db-backups"}} {
		if _, _, _, err := ReadObjectStore(context.Background(), f.api(), tc.ns, tc.name); err == nil {
			t.Errorf("ReadObjectStore(%q, %q) read something", tc.ns, tc.name)
		}
	}
	if n := len(f.requested()); n != 0 {
		t.Errorf("an invalid name reached the API server (%d requests)", n)
	}
}
