package procedure

import (
	"encoding/json"
	"strings"
	"testing"
)

// learn_destination_test.go -- a procedure is learned from MemQL OS work only.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// A learned procedure is not Work. It is a construct in the person's catalog,
// it carries no destination, and compile serves it to a goal with the same
// signature wherever that goal is. Its constants are read off the recordings
// it was lifted from, so a procedure lifted from a deployable's recordings
// would carry what they repeat into MemQL OS and into every other deployable.
//
// So the corpus is MemQL OS's, for every caller. The pipeline answers a caller
// acting in a deployable that nothing is learned there, and it answers before
// it reads a recording. It is an answer and not a refusal, like every other
// reason this pipeline learns nothing.
//
// The completion triggers do not get this far for a deployable's run: their
// filters drop it (component/automations,
// TestProceduresAreLearnedFromMemQLOSRunsOnly).

const learnDestination = "site:canvas:production"

// corpusReads are the reads that load a recording.
var corpusReads = []string{"workRunsForOwnerGoalSignature", "workStepsForOwnerRun", "workObservationsForOwnerRun"}

func requireNothingLearned(t *testing.T, eng *fakeEngine, accepted any, reason string) {
	t.Helper()
	if accepted != false {
		t.Fatalf("accepted = %v; nothing is learned from a deployable's work", accepted)
	}
	if !strings.Contains(reason, "MemQL OS") {
		t.Fatalf("reason = %q; it must say that a procedure is learned from MemQL OS work only", reason)
	}
	for _, name := range corpusReads {
		if n := len(eng.callsTo(name)); n != 0 {
			t.Fatalf("%s was read %d time(s); the answer comes before any recording is read", name, n)
		}
	}
	for _, c := range eng.recorded() {
		if c.IsWrite() {
			t.Fatalf("%s was written; nothing is learned from a deployable's work", c.Name())
		}
	}
}

func TestNothingIsLearnedFromOneOfADeployablesRuns(t *testing.T) {
	eng := newFakeEngine()
	recs := twoRecordings()
	seedCorpus(t, eng, recs...)
	eng.reply("workRunForOwner", recs[1].runRow())
	i := newTestIntegration(eng)
	i.SetCompiler(&passingGate{})

	res, err := i.learnFromRun(inDestination("alice", learnDestination), recs[1].runId, LevelAction)
	if err != nil {
		t.Fatalf("learning in a deployable is answered, not refused: %v", err)
	}
	requireNothingLearned(t, eng, res.Accepted, res.Reason)
	if res.ConstructId != "" || res.Lift != "" {
		t.Fatalf("a procedure was lifted from a deployable's run: %+v", res)
	}
}

func TestNothingIsMinedFromADeployablesCorpus(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"one goal's corpus", map[string]any{"ownerUserId": testOwner, "goalSignature": testSignature}},
		{"every goal's corpus", map[string]any{"ownerUserId": testOwner}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			recs := twoRecordings()
			seedCorpus(t, eng, recs...)
			// The owner's runs, which the pass that names no goal reads its
			// goals from.
			eng.replyWhen("workRunsForOwner", "", recs[0].runRow(), recs[1].runRow())
			i := newTestIntegration(eng)
			i.SetCompiler(&passingGate{})

			nodes, err := i.handleMineCorpus(inDestination(testOwner, learnDestination), tc.args, 0)
			if err != nil {
				t.Fatalf("mining in a deployable is answered, not refused: %v", err)
			}
			var reply map[string]any
			if err := json.Unmarshal(nodes[0].Payload, &reply); err != nil {
				t.Fatal(err)
			}
			reason, _ := reply["reason"].(string)
			requireNothingLearned(t, eng, reply["accepted"], reason)
		})
	}
}

// The same calls in MemQL OS learn, so the tests above fail for the
// destination and for nothing else in their setup.
func TestAProcedureIsLearnedFromMemQLOSWork(t *testing.T) {
	eng := newFakeEngine()
	recs := twoRecordings()
	seedCorpus(t, eng, recs...)
	eng.reply("workRunForOwner", recs[1].runRow())
	i := newTestIntegration(eng)
	i.SetCompiler(&passingGate{})

	res, err := i.learnFromRun(inDestination("alice", ""), recs[1].runId, LevelAction)
	if err != nil || !res.Accepted || res.ConstructId == "" {
		t.Fatalf("the owner's MemQL OS corpus taught nothing: %+v, %v", res, err)
	}

	eng = newFakeEngine()
	seedCorpus(t, eng, twoRecordings()...)
	i = newTestIntegration(eng)
	i.SetCompiler(&passingGate{})
	nodes, err := i.handleMineCorpus(inDestination(testOwner, ""), map[string]any{"ownerUserId": testOwner, "goalSignature": testSignature}, 0)
	if err != nil {
		t.Fatalf("mining the owner's MemQL OS corpus: %v", err)
	}
	var reply map[string]any
	if err := json.Unmarshal(nodes[0].Payload, &reply); err != nil {
		t.Fatal(err)
	}
	if reply["accepted"] != true {
		t.Fatalf("mining the owner's MemQL OS corpus lifted nothing: %v", reply)
	}
}
