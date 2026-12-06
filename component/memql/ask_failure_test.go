package memql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAskFailureSharesPublicReferenceAcrossStreamSnapshotAndSavedActivity(t *testing.T) {
	const runID = "v1:work:run:e2a267e4-20b4-4949-b75c-cf281cef8033"
	const diagnostic = "private.provider.internal: insufficient_memory on machine ABC"
	const wantRef = "ERR-ef8033"
	source := map[string]any{"id": "model-attempt", "kind": "model", "phase": "failed", "error": diagnostic,
		"text": diagnostic, "arguments": map[string]any{"detail": diagnostic},
		"call": map[string]any{"error": diagnostic, "provider": diagnostic}}
	read := func(_ context.Context, name, _ string) ([]map[string]any, error) {
		if name == "workRunForOwner" {
			return []map[string]any{{"status": "failed", "errorMessage": diagnostic}}, nil
		}
		return []map[string]any{{"id": "observation", "data": map[string]any{"execution": source}}}, nil
	}
	for _, mode := range []string{followBackground, followSnapshot} {
		var events []WorkEvent
		_, err := followWorkRun(context.WithValue(context.Background(), workFollowModeKey{}, mode), runID, read, nil, func(event WorkEvent) error {
			events = append(events, event)
			return nil
		}, time.Millisecond)
		var public *AskFailure
		require.ErrorAs(t, err, &public)
		require.Equal(t, wantRef, public.ErrorID)
		require.NotContains(t, err.Error(), diagnostic)
		require.EqualError(t, errors.Unwrap(public), diagnostic)
		require.Len(t, events, 2)
		for _, ev := range events {
			require.Equal(t, wantRef, ev.ErrorID)
			raw, err := json.Marshal(ev)
			require.NoError(t, err)
			require.NotContains(t, string(raw), diagnostic)
		}
	}
	require.Contains(t, fmt.Sprint(source), diagnostic)
	require.Equal(t, wantRef, askFailureReference(strings.TrimPrefix(runID, "v1:work:run:")))
}

func TestOldAskFailureAndTurnBeforeIntakeProjectSafeReferences(t *testing.T) {
	f := newRouteFixture(t)
	_, runID := f.goal("failed", "Summarize this release", "Release summary", "running")
	const raw = "private machine: original driver diagnostic"
	f.write("updateWorkRun", map[string]any{"runId": runID, "status": "failed", "errorMessage": raw})
	f.record(AskTurn{ID: "before-intake", State: "error", Error: raw, Activity: []WorkEvent{
		{ID: "bad-call", Kind: "action", Phase: "failed", Error: raw, Text: raw, Name: raw, Arguments: map[string]any{"raw": raw}},
	}})
	for _, id := range []string{"failed", "before-intake"} {
		turn := f.snapshot()[id]
		require.Equal(t, "error", turn.State)
		require.Equal(t, askFailureMessage, turn.Error)
		require.Regexp(t, "^ERR-[0-9a-f]{6}$", turn.ErrorID)
		require.Equal(t, turn.ErrorID, f.snapshot()[id].ErrorID)
		serialized, err := json.Marshal(turn)
		require.NoError(t, err)
		require.NotContains(t, string(serialized), raw)
	}
	require.Equal(t, raw, f.turn("before-intake").Error, "the original legacy evidence survives a projection")
}
