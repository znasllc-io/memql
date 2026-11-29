package automations

import (
	"testing"

	memoryNodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// threeScheduled is three automations in one file that read a query and
// write nothing, so the loop check finds no cycle among them.
const threeScheduled = `@trigger(schedule="0 */10 * * * *")
automation routeOne {
  status := logic requestRouteStatus(submitterRole: "one")
}

@trigger(schedule="0 */20 * * * *")
automation routeTwo {
  status := logic requestRouteStatus(submitterRole: "two")
}

@trigger(schedule="0 */30 * * * *")
automation routeThree {
  status := logic requestRouteStatus(submitterRole: "three")
}
`

// A load pass builds the function source once and hands it to every
// automation it compiles and to its loop check. Building one walks every
// function the engine has (newFunctionSource), so building it per automation
// made a pass cost automations times functions: about a second of each
// package analysis on a laptop (2026-11-29), and the same at each node start.
func TestALoadPassBuildsTheFunctionSourceOnce(t *testing.T) {
	t.Setenv(memql.AllowSkipsEnvVar, "")
	builds := 0
	original := buildFunctionSource
	buildFunctionSource = func(fns *memql.FunctionRegistry, concepts memoryNodes.Registry) FunctionSource {
		builds++
		return original(fns, concepts)
	}
	t.Cleanup(func() { buildFunctionSource = original })

	l := NewLoader(LoaderOptions{Functions: forgeFunctions(t)})
	loaded, err := l.LoadFromTree(loopTree(threeScheduled))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 3 {
		t.Fatalf("loaded %d automations, want 3", len(loaded))
	}
	if builds != 1 {
		t.Fatalf("the pass built the function source %d times for %d automations and its loop check, want once", builds, len(loaded))
	}

	// A second pass builds its own: a pass never reads a source an earlier
	// pass built from registries that may have changed since.
	builds = 0
	if _, err := l.LoadFromTree(loopTree(threeScheduled)); err != nil {
		t.Fatalf("second load: %v", err)
	}
	if builds != 1 {
		t.Fatalf("the second pass built the function source %d times, want once", builds)
	}
}
