package node

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/events"
)

func thinnedRow(concept, id string) events.Event {
	return events.Event{Topic: "graph.node.updated." + concept, Payload: map[string]any{"concept": concept, "id": id}}
}

// Thinning an oversized row is designed behaviour and is counted on
// memql_mesh_events_total{outcome="thinned"}. The line's job is to NAME the
// kind of row that is too heavy, which it does the first time this node meets
// it: a pipeline run's policySnapshot thins on every write of every run (68
// WARNs in the 2026-11-29 rollout window), and the thousandth line said what
// the first had.
func TestEventBridge_ThinningNamesEachKindOfRowOnce(t *testing.T) {
	logger, lines := newRecordingLogger()
	eb := &EventBridge{logger: logger}

	eb.noteThinned(thinnedRow("v1:pipelines:run", "v1:pipelines:run:a"), 168980, []string{"policySnapshot"})
	eb.noteThinned(thinnedRow("v1:pipelines:run", "v1:pipelines:run:b"), 170112, []string{"policySnapshot"})
	eb.noteThinned(thinnedRow("v1:pipelines:run", "v1:pipelines:run:c"), 169001, []string{"policySnapshot"})
	// A different kind of oversized row is news again.
	eb.noteThinned(thinnedRow("v1:work:step", "v1:work:step:x"), 300000, []string{"journal"})
	// So is the same concept losing a different field.
	eb.noteThinned(thinnedRow("v1:pipelines:run", "v1:pipelines:run:d"), 400000, []string{"policySnapshot", "report"})

	var levels []slog.Level
	for _, l := range lines() {
		if strings.HasPrefix(l.msg, "mesh: a row too large to broadcast") {
			levels = append(levels, l.level)
		}
	}
	want := []slog.Level{slog.LevelInfo, slog.LevelDebug, slog.LevelDebug, slog.LevelInfo, slog.LevelInfo}
	if len(levels) != len(want) {
		t.Fatalf("logged %d thinning lines, want %d: %v", len(levels), len(want), levels)
	}
	for i := range want {
		if levels[i] != want[i] {
			t.Errorf("line %d at %v, want %v (all: %v)", i, levels[i], want[i], levels)
		}
	}
}
