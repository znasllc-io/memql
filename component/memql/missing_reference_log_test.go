package memql

import (
	"log/slog"
	"testing"
)

// A traversal that meets an id no row answers names each kind of reference
// once and is quiet after (missing_reference_log.go).
func TestAMissingReferenceIsNamedOncePerKind(t *testing.T) {
	kind := missingReferenceKind("v1:work:goal:fac102e375f9bde70f789f5442fef1c6",
		map[string]struct{}{"v1:work:goal:test-once": {}})
	if got := missingReferenceLevel(kind); got != slog.LevelInfo {
		t.Fatalf("first missing reference of a kind logged at %v, want INFO", got)
	}
	for i := 0; i < 3; i++ {
		if got := missingReferenceLevel(kind); got != slog.LevelDebug {
			t.Fatalf("repeat %d logged at %v, want DEBUG", i+1, got)
		}
	}
	other := missingReferenceKind("v1:identity:account:98dfbca4d72a77a4", map[string]struct{}{"v1:identity:account:test-once": {}})
	if got := missingReferenceLevel(other); got != slog.LevelInfo {
		t.Fatalf("a different kind logged at %v, want INFO", got)
	}
}

func TestMissingReferenceKind(t *testing.T) {
	for _, tc := range []struct {
		id      string
		allowed map[string]struct{}
		want    string
	}{
		{"v1:work:goal:abc", map[string]struct{}{"v1:work:goal": {}}, "v1:work:goal"},
		{"x", map[string]struct{}{"b": {}, "a": {}}, "a,b"},
		{"v1:work:goal:abc", nil, "v1:work:goal"},
		{"blob://packages/snapshots/p/v.tar.gz", nil, "blob://"},
		{"bare", nil, ""},
	} {
		if got := missingReferenceKind(tc.id, tc.allowed); got != tc.want {
			t.Errorf("missingReferenceKind(%q, %v) = %q, want %q", tc.id, tc.allowed, got, tc.want)
		}
	}
}
