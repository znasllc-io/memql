package memql

import (
	"io"
	"io/fs"
	"log/slog"
	"strings"

	memoryNodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/component"
)

// TreeValidation is what one Init-grade validation of a whole tree found:
// the checks a node's start runs over its DSL before it serves, run over a
// view that nothing publishes.
type TreeValidation struct {
	// Refusals are the problems a strict start refuses: concept skips, the
	// load report's skips and duplicates.
	Refusals []LintDiagnostic
	// Fatal are the problems that stop a node even under the
	// MEMQL_DSL_ALLOW_SKIPS break-glass: a concept build or an Init that
	// fails outright.
	Fatal []LintDiagnostic
	// Concepts and Functions are what the validation built, for checks that
	// run outside this package over the same view (the automation loader's).
	// Nil when the concept build failed.
	Concepts  memoryNodes.Registry
	Functions *FunctionRegistry
}

// StopsNode reports whether a node starting on the tree would refuse to start,
// as it would decide: every refusal counts, unless the operator's break-glass
// is set, under which only a fatal problem does.
func (v TreeValidation) StopsNode() bool {
	if len(v.Fatal) > 0 {
		return true
	}
	return len(v.Refusals) > 0 && !DSLAllowSkips()
}

// ValidateTree validates tree the way a node's start does -- concepts built
// into a registry of their own, a throwaway engine's Init over that registry
// and the tree -- and publishes nothing: the process's concept registry is
// never read or written, exactly as AnalyzePackageDSL does it.
func ValidateTree(logger *slog.Logger, tree fs.FS) TreeValidation {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	}
	var out TreeValidation
	concepts, _, skips, err := buildUnifiedConceptsWithOrigins(logger, tree)
	for _, cs := range skips {
		out.Refusals = append(out.Refusals, LintDiagnostic{File: cs.File, Message: cs.String(), Severity: LintSeverityError})
	}
	if err != nil {
		out.Fatal = append(out.Fatal, LintDiagnostic{Message: err.Error(), Severity: LintSeverityError})
		return out
	}
	eng, engErr := newEngine(nil, false, (&component.Component{}).WithLoggerWriter(io.Discard))
	if engErr != nil {
		out.Fatal = append(out.Fatal, LintDiagnostic{Message: engErr.Error(), Severity: LintSeverityError})
		return out
	}
	eng.Logger = logger
	registry := memoryNodes.NewRegistry(concepts)
	initErr := eng.initFromTree(registry, tree, false)
	out.Concepts, out.Functions = registry, eng.functions
	if eng.loadReport != nil {
		for _, s := range eng.loadReport.Skipped {
			out.Refusals = append(out.Refusals, LintDiagnostic{File: s.File, Message: skipDiagnostic(s), Severity: LintSeverityError})
		}
		for _, d := range eng.loadReport.Duplicates {
			out.Refusals = append(out.Refusals, LintDiagnostic{Message: "duplicate construct: " + d.String(), Severity: LintSeverityError})
		}
	}
	if initErr != nil && !strings.Contains(initErr.Error(), "strict DSL boot refused") {
		out.Fatal = append(out.Fatal, LintDiagnostic{Message: initErr.Error(), Severity: LintSeverityError})
	}
	sortDiagnostics(out.Refusals)
	out.Refusals = dedupeDiagnostics(out.Refusals)
	return out
}
