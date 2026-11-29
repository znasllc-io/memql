package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/database/selfcheck"
)

// Only identity runs the database self-check (database_selfcheck.go). A second
// node type would double the readings and sessions, and one that does not
// migrate would take its "start" reading before identity had built the new
// release's schema.
func TestOnlyTheIdentityNodeRunsTheDatabaseSelfCheck(t *testing.T) {
	files, err := filepath.Glob("build_*.go")
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	builds := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		builds++
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "databaseSelfCheck" {
					runs = append(runs, file)
				}
			}
			return true
		})
	}
	if builds < 5 {
		t.Fatalf("found only %d build_*.go files; this test would prove nothing", builds)
	}
	sort.Strings(runs)
	if len(runs) != 1 || runs[0] != "build_identity.go" {
		t.Fatalf("node types that run the database self-check: %v, want exactly [build_identity.go]", runs)
	}
}

// A reading reaches /metrics with every value, its line and warning, and each
// failed measurement under a label-safe name.
func TestASelfCheckReadingIsExportedWhole(t *testing.T) {
	r := selfcheck.Reading{
		Reason:    selfcheck.ReasonStart,
		CheckedAt: time.Date(2026, 11, 29, 5, 10, 0, 0, time.UTC),
		Values: []selfcheck.Value{
			{Check: selfcheck.CheckIndexesPerChunk, Value: 45, Threshold: 32, Warning: true},
		},
		Unused:     []string{"memory_nodes_metadata_gin_idx"},
		Statements: selfcheck.Statements{State: selfcheck.StatementsNotLoaded},
		Problems:   []string{"new connections: deadline exceeded", "index usage: boom"},
	}
	out := selfCheckExport(r)
	if out.Reason != selfcheck.ReasonStart || !out.CheckedAt.Equal(r.CheckedAt) || out.Version == "" {
		t.Fatalf("reading stamp lost: %+v", out)
	}
	if len(out.Values) != 1 || out.Values[0].Check != selfcheck.CheckIndexesPerChunk || !out.Values[0].Warning || out.Values[0].Threshold != 32 {
		t.Fatalf("values not exported whole: %+v", out.Values)
	}
	if strings.Join(out.NotMeasured, ",") != "new_connections,index_usage" {
		t.Fatalf("not measured = %v", out.NotMeasured)
	}
	if out.Statements != selfcheck.StatementsNotLoaded || len(out.Unused) != 1 {
		t.Fatalf("statements or unused lost: %+v", out)
	}
}
