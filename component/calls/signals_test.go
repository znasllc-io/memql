package calls

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// A skill names the signals its call offers from one closed vocabulary. The three
// states are three different answers: no list is the raised hand alone, an empty
// list is nothing at all, and a list is exactly itself.
func TestWorkflowSignalsDefaultToTheHandAndAnEmptyListOffersNothing(t *testing.T) {
	d := metadataDefinition()
	require.Empty(t, ValidateWorkflow(d))
	require.Equal(t, []string{"hand"}, WorkflowSignals(d))

	d.Signals = []string{}
	require.Empty(t, ValidateWorkflow(d))
	require.Empty(t, WorkflowSignals(d))
	require.NotNil(t, WorkflowSignals(d))

	d.Signals = []string{"yes", "no", "hand"}
	require.Empty(t, ValidateWorkflow(d))
	require.Equal(t, []string{"yes", "no", "hand"}, WorkflowSignals(d), "the skill's own order is kept")
	offered := WorkflowSignals(d)
	offered[0] = "changed"
	require.Equal(t, "yes", d.Signals[0], "the answer is a copy")

	d.Signals = append([]string{}, WorkflowSignalIDs...)
	require.Empty(t, ValidateWorkflow(d), "a skill may offer the whole vocabulary")
}

func TestWorkflowSignalsRefuseUnknownAndRepeatedNames(t *testing.T) {
	for name, signals := range map[string][]string{
		"unknown":       {"hand", "applause"},
		"repeated":      {"yes", "yes"},
		"empty name":    {""},
		"wrong case":    {"Hand"},
		"padded":        {" hand"},
		"over the list": append(append([]string{}, WorkflowSignalIDs...), "hand"),
	} {
		d := metadataDefinition()
		d.Signals = signals
		issues := ValidateWorkflow(d)
		require.NotEmpty(t, issues, name)
		for _, issue := range issues {
			require.Equal(t, "invalid_signal", issue.Code, name)
		}
	}
}

// The difference between no list and an empty one has to survive every trip a
// definition makes as JSON: into a stored library, into a pinned run, to a client
// and back. An earlier version, which says nothing, must keep saying nothing.
func TestWorkflowSignalsKeepAbsentAndEmptyApartThroughJSON(t *testing.T) {
	trip := func(d WorkflowDefinition) (string, WorkflowDefinition) {
		raw, err := json.Marshal(d)
		require.NoError(t, err)
		var back WorkflowDefinition
		require.NoError(t, json.Unmarshal(raw, &back))
		again, err := json.Marshal(back)
		require.NoError(t, err)
		require.JSONEq(t, string(raw), string(again))
		return string(raw), back
	}
	d := metadataDefinition()
	raw, back := trip(d)
	require.NotContains(t, raw, `"signals"`)
	require.Nil(t, back.Signals)
	require.Equal(t, []string{"hand"}, WorkflowSignals(back))

	d.Signals = []string{}
	raw, back = trip(d)
	require.Contains(t, raw, `"signals":[]`)
	require.NotNil(t, back.Signals)
	require.Empty(t, WorkflowSignals(back))

	d.Signals = []string{"away"}
	raw, back = trip(d)
	require.Contains(t, raw, `"signals":["away"]`)
	require.Equal(t, []string{"away"}, WorkflowSignals(back))
}

func TestHeldSignalsAreTheVocabularyWithoutTheHand(t *testing.T) {
	require.True(t, ValidWorkflowSignal("hand"))
	require.False(t, ValidHeldSignal("hand"), "the hand keeps its own message kind")
	held := 0
	for _, id := range WorkflowSignalIDs {
		require.True(t, ValidWorkflowSignal(id))
		if ValidHeldSignal(id) {
			held++
		}
	}
	require.Equal(t, len(WorkflowSignalIDs)-1, held)
	require.False(t, ValidWorkflowSignal(""))
	require.False(t, ValidHeldSignal("applause"))
}

func TestApplicationMessageValidationOfSignalsAndClear(t *testing.T) {
	up, down := true, false
	yes, hand, unknown := "yes", "hand", "applause"
	target, forged := "seat-2", "forged/name"
	base := MessageRequest{RoomID: "room_1", Identity: "seat-1", Sequence: 1}
	with := func(change func(*MessageRequest)) MessageRequest {
		q := base
		change(&q)
		return q
	}
	for name, q := range map[string]MessageRequest{
		"raise a signal":            with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal = "signal", &up, &yes }),
		"lower whichever is held":   with(func(q *MessageRequest) { q.Kind, q.Raised = "signal", &down }),
		"lower one person's hand":   with(func(q *MessageRequest) { q.Kind, q.Signals, q.Target = "clear", []string{"hand"}, &target }),
		"clear everybody's answers": with(func(q *MessageRequest) { q.Kind, q.Signals = "clear", []string{"yes", "no"} }),
	} {
		require.True(t, ValidMessage(q), name)
	}
	text := "hello"
	for name, q := range map[string]MessageRequest{
		"raise with no signal":         with(func(q *MessageRequest) { q.Kind, q.Raised = "signal", &up }),
		"raise the hand as a signal":   with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal = "signal", &up, &hand }),
		"raise an unknown signal":      with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal = "signal", &up, &unknown }),
		"lower a named signal":         with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal = "signal", &down, &yes }),
		"signal with no state":         with(func(q *MessageRequest) { q.Kind, q.Signal = "signal", &yes }),
		"signal with a target":         with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal, q.Target = "signal", &up, &yes, &target }),
		"signal with text":             with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal, q.Text = "signal", &up, &yes, &text }),
		"clear nothing":                with(func(q *MessageRequest) { q.Kind = "clear" }),
		"clear an empty list":          with(func(q *MessageRequest) { q.Kind, q.Signals = "clear", []string{} }),
		"clear an unknown signal":      with(func(q *MessageRequest) { q.Kind, q.Signals = "clear", []string{"applause"} }),
		"clear a signal twice":         with(func(q *MessageRequest) { q.Kind, q.Signals = "clear", []string{"yes", "yes"} }),
		"clear for a forged identity":  with(func(q *MessageRequest) { q.Kind, q.Signals, q.Target = "clear", []string{"hand"}, &forged }),
		"clear with a raised state":    with(func(q *MessageRequest) { q.Kind, q.Signals, q.Raised = "clear", []string{"hand"}, &down }),
		"hand carrying a signal":       with(func(q *MessageRequest) { q.Kind, q.Raised, q.Signal = "hand", &up, &yes }),
		"hand carrying a target":       with(func(q *MessageRequest) { q.Kind, q.Raised, q.Target = "hand", &up, &target }),
		"chat carrying a signals list": with(func(q *MessageRequest) { q.Kind, q.Text, q.Signals = "chat", &text, []string{"hand"} }),
	} {
		require.False(t, ValidMessage(q), name)
	}
}

// An agent learns the vocabulary from the manual, never from this file: the
// skill field and both message forms name the same closed set.
func TestUTCPManualNamesTheSignalVocabulary(t *testing.T) {
	raw, err := json.Marshal(UTCPManual("https://example.invalid/_memql/calls/agent"))
	require.NoError(t, err)
	manual := string(raw)
	list, err := json.Marshal(WorkflowSignalIDs)
	require.NoError(t, err)
	require.Contains(t, manual, `"enum":`+string(list), "the skill field and clear name every signal")
	held := []string{}
	for _, id := range WorkflowSignalIDs {
		if ValidHeldSignal(id) {
			held = append(held, id)
		}
	}
	list, err = json.Marshal(held)
	require.NoError(t, err)
	require.Contains(t, manual, `"enum":`+string(list), "a raised signal is any but the hand")
	require.Contains(t, manual, "message_clear_not_allowed")
}
