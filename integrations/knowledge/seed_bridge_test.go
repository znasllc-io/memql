package knowledge

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// A bridge's only record is its corpus: chunks whose domainId is the bridge
// id. The existence read used to ask for a bridge ROW through a query no .memql
// file declares, so it failed on every call and every agent training run
// generated the bridge again: one model call, and new versions written over
// the same chunk ids.
func TestABridgeExistsOnceItsCorpusDoes(t *testing.T) {
	bridge := BridgeId("operator", []string{"customer-relations", "physics_quantum_mechanics"})
	for _, tc := range []struct {
		name string
		rows []any
		want bool
	}{
		{"no chunk yet", nil, false},
		{"one chunk written", []any{map[string]any{"id": "bridge-chunk", "domainId": bridge}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []recordedStatement
			i := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
			i.SetEngine(recordingEngine{calls: &calls, respond: rowsFor(map[string][]any{"documentChunksForDomain": tc.rows})})
			got, err := i.bridgeExists(context.Background(), bridge)
			if err != nil {
				t.Fatalf("bridgeExists: %v", err)
			}
			if got != tc.want {
				t.Fatalf("bridgeExists = %v, want %v", got, tc.want)
			}
			if len(calls) != 1 {
				t.Fatalf("want one read, got %d: %+v", len(calls), calls)
			}
			call, _ := parseComposedCall(calls[0].stmt)
			if call.name != "documentChunksForDomain" || !strings.Contains(calls[0].stmt, quoteString(bridge)) {
				t.Fatalf("the read must ask for the bridge's own chunks, got %s", calls[0].stmt)
			}
			if !calls[0].fresh {
				t.Fatal("the read must skip this node's result cache: a bridge another replica wrote a moment ago reads as missing from a cached empty answer, and is generated again")
			}
		})
	}
}
