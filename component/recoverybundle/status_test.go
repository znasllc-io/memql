package recoverybundle

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

const (
	statusCollection = "/api/v1/namespaces/memql/configmaps"
	statusObject     = statusCollection + "/" + StatusConfigMap
)

// statusKeys are the design record's section 9 names, exactly.
var statusKeys = []string{
	"expectedKeyFingerprint", "issues", "keyFingerprint", "lastAttemptAt", "lastBundle", "lastBundleBytes",
	"lastBundleSha256", "lastSuccessAt", "offsiteLastCopiedAt", "offsiteLastError", "offsiteLastObject",
	"pairedBackup", "secretsIncluded", "secretsLeftOut",
}

func newStatusFixture(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.serveKind("", "configmaps", true)
	return f
}

func utcAt(year int, month time.Month, day, hour, minute, second int) *time.Time {
	t := time.Date(year, month, day, hour, minute, second, 0, time.UTC)
	return &t
}

// fullStatus sets every field, each to a value no other field holds.
func fullStatus() Status {
	return Status{
		LastAttemptAt:          utcAt(2026, 11, 26, 3, 10, 0),
		LastSuccessAt:          utcAt(2026, 11, 26, 3, 17, 2),
		LastBundle:             "2026-11-26T031640Z--20261126T030006.mrb",
		LastBundleSha256:       strings.Repeat("ab", 32),
		LastBundleBytes:        48213,
		KeyFingerprint:         "0123456789abcdef",
		ExpectedKeyFingerprint: "fedcba9876543210",
		PairedBackup:           "memql-db-nightly-20261126030000",
		SecretsIncluded:        41,
		SecretsLeftOut:         7,
		Issues:                 []string{FlagBackupStillRunning, IssueExpectedKeyUnset},
		OffsiteLastCopiedAt:    utcAt(2026, 11, 22, 3, 18, 0),
		OffsiteLastObject:      "nightly/2026-11-22T031640Z--20261122T030006.mrb",
		OffsiteLastError:       "recovery bundle: off-site PUT bundles/x.mrb: 503 Service Unavailable",
	}
}

func dataOf(t *testing.T, obj map[string]any) map[string]string {
	t.Helper()
	if obj == nil {
		t.Fatal("the status ConfigMap is not stored")
	}
	raw, ok := obj["data"].(map[string]any)
	if !ok {
		t.Fatal("the status ConfigMap has no data")
	}
	out := map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("data key %s is not a string", k)
		}
		out[k] = s
	}
	return out
}

func labelsOf(obj map[string]any) map[string]any {
	meta, _ := obj["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	return labels
}

func requireSameTime(t *testing.T, field string, got, want *time.Time) {
	t.Helper()
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil || !got.Equal(*want):
		t.Errorf("%s = %v, want %v", field, got, want)
	}
}

// requireSameStatus compares every field, times by instant.
func requireSameStatus(t *testing.T, got, want Status) {
	t.Helper()
	requireSameTime(t, "LastAttemptAt", got.LastAttemptAt, want.LastAttemptAt)
	requireSameTime(t, "LastSuccessAt", got.LastSuccessAt, want.LastSuccessAt)
	requireSameTime(t, "OffsiteLastCopiedAt", got.OffsiteLastCopiedAt, want.OffsiteLastCopiedAt)
	got.LastAttemptAt, got.LastSuccessAt, got.OffsiteLastCopiedAt = nil, nil, nil
	want.LastAttemptAt, want.LastSuccessAt, want.OffsiteLastCopiedAt = nil, nil, nil
	if !slices.Equal(got.Issues, want.Issues) {
		t.Errorf("Issues = %q, want %q", got.Issues, want.Issues)
	}
	got.Issues, want.Issues = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("status =\n%+v\nwant\n%+v", got, want)
	}
}

func TestWriteStatusCreatesThenUpdates(t *testing.T) {
	f := newStatusFixture(t)
	ctx := context.Background()

	first := fullStatus()
	if err := WriteStatus(ctx, f.api(), "memql", first); err != nil {
		t.Fatalf("first WriteStatus: %v", err)
	}
	if got, want := f.requested(), []string{"GET " + statusObject, "POST " + statusCollection}; !slices.Equal(got, want) {
		t.Fatalf("requests = %q, want a GET that finds nothing, then a create: %q", got, want)
	}
	stored := f.stored("", "configmaps", "memql", StatusConfigMap)
	if got, want := labelsOf(stored), map[string]any{
		"app.kubernetes.io/name": "memql-recovery-bundle", "app.kubernetes.io/part-of": "memql",
	}; !maps.Equal(got, want) {
		t.Fatalf("labels = %v, want exactly %v (no GitOps tracking label)", got, want)
	}
	data := dataOf(t, stored)
	if keys := slices.Sorted(maps.Keys(data)); !slices.Equal(keys, statusKeys) {
		t.Fatalf("data keys = %q, want exactly the design record's %q", keys, statusKeys)
	}
	for k, want := range map[string]string{
		"lastAttemptAt":       "2026-11-26T03:10:00Z",
		"lastSuccessAt":       "2026-11-26T03:17:02Z",
		"lastBundleBytes":     "48213",
		"secretsIncluded":     "41",
		"secretsLeftOut":      "7",
		"issues":              "backup-still-running,expected-key-fingerprint-unset",
		"offsiteLastCopiedAt": "2026-11-22T03:18:00Z",
	} {
		if data[k] != want {
			t.Errorf("data[%s] = %q, want %q", k, data[k], want)
		}
	}
	rv, _ := stored["metadata"].(map[string]any)["resourceVersion"].(string)
	if rv == "" {
		t.Fatal("the fake stamped no resourceVersion on the create")
	}

	second := fullStatus()
	second.Issues = nil
	second.SecretsIncluded = 42
	second.LastSuccessAt = nil
	if err := WriteStatus(ctx, f.api(), "memql", second); err != nil {
		t.Fatalf("second WriteStatus: %v", err)
	}
	writes := f.written()
	if len(writes) != 2 || writes[0].method != http.MethodPost || writes[1].method != http.MethodPut || writes[1].path != statusObject {
		t.Fatalf("writes = %d, want a POST to the collection and then a PUT to the object", len(writes))
	}
	if sent, _ := writes[1].object["metadata"].(map[string]any)["resourceVersion"].(string); sent != rv {
		t.Fatalf("the update carried resourceVersion %q, want the one read, %q", sent, rv)
	}
	data = dataOf(t, f.stored("", "configmaps", "memql", StatusConfigMap))
	if data["secretsIncluded"] != "42" || data["issues"] != "" || data["lastSuccessAt"] != "" {
		t.Fatalf("after the update: secretsIncluded %q, issues %q, lastSuccessAt %q", data["secretsIncluded"], data["issues"], data["lastSuccessAt"])
	}
	if keys := slices.Sorted(maps.Keys(data)); !slices.Equal(keys, statusKeys) {
		t.Fatalf("after the update, data keys = %q", keys)
	}
}

// A record somebody labelled for GitOps tracking loses that label, so no sync
// adopts or prunes it; a label of its own it keeps.
func TestWriteStatusDropsAGitOpsTrackingLabel(t *testing.T) {
	f := newStatusFixture(t)
	f.put("", "configmaps", map[string]any{
		"metadata": map[string]any{"name": StatusConfigMap, "namespace": "memql", "resourceVersion": "7",
			"labels": map[string]any{"app.kubernetes.io/instance": "memql", "team.example.test/owner": "ops"}},
		"data": map[string]any{"lastBundle": "x.mrb", "somebodysKey": "kept?"},
	})
	if err := WriteStatus(context.Background(), f.api(), "memql", fullStatus()); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	stored := f.stored("", "configmaps", "memql", StatusConfigMap)
	if got, want := labelsOf(stored), map[string]any{
		"app.kubernetes.io/name": "memql-recovery-bundle", "app.kubernetes.io/part-of": "memql", "team.example.test/owner": "ops",
	}; !maps.Equal(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
	if keys := slices.Sorted(maps.Keys(dataOf(t, stored))); !slices.Equal(keys, statusKeys) {
		t.Fatalf("data keys = %q, want exactly the design record's", keys)
	}
}

func TestStatusRoundTrip(t *testing.T) {
	f := newStatusFixture(t)
	ctx := context.Background()
	if _, found, err := ReadStatus(ctx, f.api(), "memql"); err != nil || found {
		t.Fatalf("ReadStatus before any write: found %v, err %v; want not found and no error", found, err)
	}
	want := fullStatus()
	if err := WriteStatus(ctx, f.api(), "memql", want); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	got, found, err := ReadStatus(ctx, f.api(), "memql")
	if err != nil || !found {
		t.Fatalf("ReadStatus: found %v, err %v", found, err)
	}
	requireSameStatus(t, got, want)

	// The empty record: no times, no bundle, no issues.
	if err := WriteStatus(ctx, f.api(), "memql", Status{}); err != nil {
		t.Fatalf("WriteStatus of an empty record: %v", err)
	}
	got, _, err = ReadStatus(ctx, f.api(), "memql")
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	requireSameStatus(t, got, Status{})
}

// issues is a comma-separated list on one line, so an issue's own commas and
// line breaks are written as something else rather than splitting it.
func TestStatusIssuesStayOneIssueEach(t *testing.T) {
	f := newStatusFixture(t)
	ctx := context.Background()
	s := Status{Issues: []string{"first, with a comma", "second\nacross\r\nlines", "  ", "third"}}
	if err := WriteStatus(ctx, f.api(), "memql", s); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	got, _, err := ReadStatus(ctx, f.api(), "memql")
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	if want := []string{"first; with a comma", "second across lines", "third"}; !slices.Equal(got.Issues, want) {
		t.Fatalf("issues = %q, want %q", got.Issues, want)
	}
}

// A long text is cut at the bound on a rune boundary, and only there: a byte
// that is not UTF-8 earlier in it does not shorten it further.
func TestStatusTextIsOneLineAndBounded(t *testing.T) {
	long := "\xff" + strings.Repeat("é", maxStatusText) // é is two bytes
	got := oneLine(long)
	if len(got) > maxStatusText || len(got) < maxStatusText-1 {
		t.Fatalf("cut to %d bytes, want %d or one less", len(got), maxStatusText)
	}
	if !strings.HasSuffix(got, "é") {
		t.Fatal("the cut split a rune")
	}
	if got := oneLine("a\tb\r\n  c"); got != "a b c" {
		t.Fatalf("oneLine = %q, want %q", got, "a b c")
	}
}

// A record a person edited by hand reads as far as it parses: a field that
// does not is absent, never a reason to refuse the night its write.
func TestReadStatusToleratesAHandEditedRecord(t *testing.T) {
	f := newStatusFixture(t)
	f.put("", "configmaps", map[string]any{
		"metadata": map[string]any{"name": StatusConfigMap, "namespace": "memql", "resourceVersion": "3"},
		"data": map[string]any{
			"lastSuccessAt": "yesterday", "offsiteLastCopiedAt": "2026-11-20T03:00:00Z",
			"lastBundleBytes": "many", "secretsIncluded": "12", "issues": ",,a,,",
		},
	})
	got, found, err := ReadStatus(context.Background(), f.api(), "memql")
	if err != nil || !found {
		t.Fatalf("ReadStatus: found %v, err %v", found, err)
	}
	requireSameStatus(t, got, Status{OffsiteLastCopiedAt: utcAt(2026, 11, 20, 3, 0, 0), SecretsIncluded: 12, Issues: []string{"a"}})
}

func TestWriteStatusConflictIsAConflict(t *testing.T) {
	f := newStatusFixture(t)
	f.put("", "configmaps", map[string]any{
		"metadata": map[string]any{"name": StatusConfigMap, "namespace": "memql", "resourceVersion": "7"},
		"data":     map[string]any{},
	})
	// Another writer lands between this write's read and its update.
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == statusObject {
			writeJSON(w, http.StatusOK, map[string]any{
				"metadata": map[string]any{"name": StatusConfigMap, "namespace": "memql", "resourceVersion": "6"},
				"data":     map[string]any{},
			})
			return true
		}
		return false
	}
	err := WriteStatus(context.Background(), f.api(), "memql", fullStatus())
	if !deploycontrol.IsConflict(err) {
		t.Fatalf("WriteStatus over a stale read = %v, want a conflict deploycontrol.IsConflict recognises", err)
	}
	if strings.Contains(err.Error(), "fake API server") {
		t.Fatal("the conflict's error carries the API server's answer body")
	}
}

func TestStatusErrorsCarryNoAnswerBody(t *testing.T) {
	f := newStatusFixture(t)
	f.answer(statusObject, http.StatusInternalServerError, `{"kind":"Status","message":"fx-status-body-4e1a"}`)
	if _, _, err := ReadStatus(context.Background(), f.api(), "memql"); err == nil || strings.Contains(err.Error(), "fx-status-body") {
		t.Fatalf("ReadStatus over a 500 = %v, want an error without the answer's body", err)
	}
	if err := WriteStatus(context.Background(), f.api(), "memql", fullStatus()); err == nil || strings.Contains(err.Error(), "fx-status-body") {
		t.Fatalf("WriteStatus over a 500 = %v, want an error without the answer's body", err)
	}
	f.unanswer(statusObject)
	f.answer(statusCollection, http.StatusForbidden, `{"kind":"Status","message":"fx-status-body-4e1a"}`)
	if err := WriteStatus(context.Background(), f.api(), "memql", fullStatus()); err == nil || strings.Contains(err.Error(), "fx-status-body") {
		t.Fatalf("WriteStatus over a refused create = %v, want an error without the answer's body", err)
	}
}

func TestStatusRefusesANamespaceThatIsNotOne(t *testing.T) {
	f := newStatusFixture(t)
	if _, _, err := ReadStatus(context.Background(), f.api(), "memql/../kube-system"); err == nil {
		t.Fatal("ReadStatus took a namespace that is not a namespace name")
	}
	if err := WriteStatus(context.Background(), f.api(), "Memql", Status{}); err == nil {
		t.Fatal("WriteStatus took a namespace that is not a namespace name")
	}
	if n := len(f.requested()); n != 0 {
		t.Fatalf("%d requests reached the API server", n)
	}
}
