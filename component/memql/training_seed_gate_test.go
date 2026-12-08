package memql

import (
	"context"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// training_seed_gate_test.go -- the training seed part on the two knowledge
// seeders (owner decision 2026-12-08). seedDomainContent and
// seedAllDomainContent spend model calls and the cluster's embeddings, and
// write into a domain's corpus, so a person calls them only holding `execute
// app:training/seed`, which the seeds give the owner role alone. This file
// holds the wall in front of their handlers, which is the engine's, and reads
// the annotation from the embedded tree rather than from the test. The shape
// follows export_capability_gate_test.go.
//
// trainSpecialist is the third construct the part governs, and it is judged in
// its handler rather than here: the engine's own training runs -- the refresh
// cadence and an approved training request -- act under their owner's
// stand-in role, which no annotation could admit without admitting every
// writer. integrations/knowledge/train_specialist_gate_test.go holds that half.

func TestSeedingAKnowledgeDomainRequiresTheTrainingSeedPart(t *testing.T) {
	installSeededCatalog(t)
	e := treeBuiltinEngine(t)
	if err := e.initBuiltinExecutorHandlers(); err != nil {
		t.Fatalf("initBuiltinExecutorHandlers: %v", err)
	}
	reached := map[string]int{}
	builtins := map[string]string{
		"seedDomainContent":    "integration.knowledge.seedDomainContent",
		"seedAllDomainContent": "integration.knowledge.seedAllDomainContent",
	}
	for _, executor := range builtins {
		executor := executor
		e.builtinExecutorHandlers[executor] = func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
			reached[executor]++
			return []memorynodes.MemoryNode{{ID: "knowledge:seeded", Concept: "v1:knowledge:result"}}, nil
		}
	}

	for name, executor := range builtins {
		fn, err := e.functions.Get(name)
		if err != nil || fn == nil {
			t.Fatalf("%s is not in the loaded tree: %v", name, err)
		}
		if fn.Executor != executor {
			t.Fatalf("%s runs %q, want %q", name, fn.Executor, executor)
		}
		if fn.RequiresCapability != (CapabilityRequirement{Verb: auth.VerbExecute, Resource: "app:training/seed"}) {
			t.Fatalf("%s declares %+v, want execute on app:training/seed: without it any signed-in person seeds any domain", name, fn.RequiresCapability)
		}
		call := &BuiltinFunctionExpression{Name: name, Executor: executor, Args: map[string]any{"domainId": "physics_quantum_mechanics"}}

		// The developer role is refused too: the part is the owner's, and the
		// owner gives it to a person or a group in Users > Access.
		for _, role := range []string{"developer", "admin", "user", "viewer"} {
			nodes, err := e.evaluateBuiltinFunctionExpression(asCaller(role), call, 0)
			if err == nil {
				t.Fatalf("%s answered a %s with %d rows", name, role, len(nodes))
			}
			if !strings.HasPrefix(err.Error(), CodeCapabilityNotHeld+": ") || !strings.Contains(err.Error(), "app:training/seed") {
				t.Fatalf("%s refused a %s with %q, want the capability refusal naming app:training/seed", name, role, err)
			}
		}
		if reached[executor] != 0 {
			t.Fatalf("%s reached its handler %d times for refused callers", name, reached[executor])
		}
		if _, err := e.evaluateBuiltinFunctionExpression(asCaller("owner"), call, 0); err != nil {
			t.Fatalf("%s refused the owner, whom the seeds grant it: %v", name, err)
		}
		if reached[executor] != 1 {
			t.Fatalf("%s reached its handler %d times, want once for the admitted owner", name, reached[executor])
		}
	}

	train, err := e.functions.Get("trainSpecialist")
	if err != nil || train == nil {
		t.Fatalf("trainSpecialist is not in the loaded tree: %v", err)
	}
	if train.RequiresCapability != (CapabilityRequirement{}) {
		t.Fatalf("trainSpecialist declares %+v. Its handler judges the part, because the engine's own training runs act "+
			"under a stand-in role an annotation would refuse: the refresh cadence and every approved training request would stop", train.RequiresCapability)
	}
}
