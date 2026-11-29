package memql

import (
	"reflect"
	"testing"
	"testing/fstest"

	memqldsl "github.com/znasllc-io/memql/dsl"
)

// takesEngineQueryName is a package query with the bare name of the engine's
// templateById (dsl/campaigns/queries.memql).
const takesEngineQueryName = `use campaigns.concepts.{ template }

/// One template by id.
query template templateById {
  args {
    templateId  string!
  }
  filter  row => row.id == args.templateId
}
`

// The engine's files and the compiled packs' are the same bytes on every
// call, so the ownership scan reads each of them once per process, and a
// candidate's files on every call. Reading the engine's whole tree again was
// about a second of every package analysis on a laptop (2026-11-29).
func TestOwnershipReadsTheEnginesFilesOnce(t *testing.T) {
	tree, _, _, err := memqldsl.CandidateTree(withLanguageLines(fstest.MapFS{
		"zzown/queries.memql": {Data: []byte(takesEngineQueryName)},
	}))
	if err != nil {
		t.Fatalf("candidate tree: %v", err)
	}
	read := map[string]int{}
	original := extractOwnedDeclarations
	extractOwnedDeclarations = func(base ownedDeclaration, content, pin string) []ownedDeclaration {
		read[base.file]++
		return original(base, content, pin)
	}
	t.Cleanup(func() { extractOwnedDeclarations = original })

	first := ConstructOwnershipConflicts(tree)
	if len(first) == 0 {
		t.Fatalf("the package's templateById was not reported for taking the engine's name")
	}
	clear(read)
	second := ConstructOwnershipConflicts(tree)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("the second call answered differently:\nfirst  %+v\nsecond %+v", first, second)
	}
	for file, n := range read {
		if file != "zzown/queries.memql" {
			t.Errorf("the second call read %s again (%d times); the engine's files are read once", file, n)
		}
	}
	if read["zzown/queries.memql"] != 1 {
		t.Errorf("the second call read the package's own file %d times, want once", read["zzown/queries.memql"])
	}
}
