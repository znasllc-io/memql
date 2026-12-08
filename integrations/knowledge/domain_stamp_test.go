package knowledge

// domain_stamp_test.go -- the knowledge seeder's freshness stamp.
//
// Both writers of a domain's freshness stamp -- the seeder's last step
// (stampDomainSeeded) and the trainer's refresh bookkeeping
// (resetStaleAfterRefresh) -- composed a mutation that no .memql file
// declared. Nothing failed loudly: the seeder's step runs under `on error
// continue` and the trainer only logged a warning, so lastSeededAt was never
// written and the planner's refresh sweep read every opted-in domain as due.
//
// The same shape as memql#4258 and the library's dsl_calls_test.go: a Go call
// site naming a construct the engine cannot resolve parses fine and fails at
// execute. So this test drives the two REAL call paths against a recording
// engine and runs every statement they emit through a real engine with the
// whole embedded DSL loaded and no database:
//
//	resolves  -- the construct name is declared;
//	declared  -- every argument the call passes is one the construct declares
//	             (an undeclared argument is silently DISCARDED, memql#3626);
//	server    -- the construct is @serverOnly, and the call carries the
//	             internal origin that lets it run.
//
// domain_stamp_db_test.go proves the stamp lands on a stored row.
// dsl_statements_test.go holds every other statement the package composes to
// the same rule, with the recording engine defined here.

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

type recordedStatement struct {
	stmt     string
	internal bool
	fresh    bool // read past this node's result cache (memql.ContextWithFreshRead)
}

// recordingEngine records each statement, whether the context carried
// internal origin and whether it asked for a fresh read. It answers with
// respond's result when respond gives one, else an empty result. Only Execute
// is called on these paths; the embedded nil interface is never reached.
type recordingEngine struct {
	memql.IntegrationEngineAccess
	calls   *[]recordedStatement
	respond func(stmt string) *memql.ExecuteResult
}

func (e recordingEngine) Execute(ctx context.Context, q string) (*memql.ExecuteResult, error) {
	*e.calls = append(*e.calls, recordedStatement{stmt: q, internal: auth.OriginFromContext(ctx).IsInternal(), fresh: memql.FreshReadFromContext(ctx)})
	if e.respond != nil {
		if result := e.respond(q); result != nil {
			return result, nil
		}
	}
	return &memql.ExecuteResult{}, nil
}

// collectDomainStampStatements drives both writers of the freshness stamp
// from an ordinary signed-in caller's context, as the seed and train
// workflows reach them.
func collectDomainStampStatements(t *testing.T) []recordedStatement {
	t.Helper()
	var calls []recordedStatement
	i := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	i.SetEngine(recordingEngine{calls: &calls})
	caller := auth.ContextWithUserActor(context.Background(), "domain-stamp-caller")
	if err := i.stampDomainSeeded(caller, "physics_quantum_mechanics"); err != nil {
		t.Fatalf("stampDomainSeeded: %v", err)
	}
	i.resetStaleAfterRefresh(caller, "physics_quantum_mechanics")
	if len(calls) != 2 {
		t.Fatalf("expected one statement from each writer, got %d: %+v", len(calls), calls)
	}
	return calls
}

func newKnowledgeDSLEngine(t *testing.T) *memql.MemQLEngine {
	t.Helper()
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	eng, err := memql.New(nil)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	if err := eng.Init(memorynodes.DefaultRegistry()); err != nil {
		t.Fatalf("engine init: %v", err)
	}
	return eng
}

func TestDomainStampStatementsResolveAgainstTheShippedDSL(t *testing.T) {
	eng := newKnowledgeDSLEngine(t)
	for _, call := range collectDomainStampStatements(t) {
		if _, err := eng.Parse(call.stmt); err != nil {
			t.Errorf("the engine refused a statement the knowledge integration emits:\n  %s\n  --> %v", call.stmt, err)
			continue
		}
		name := callName(call.stmt)
		fn, err := eng.Functions().Get(name)
		if err != nil || fn == nil {
			t.Errorf("%s: not in the function registry: %v", name, err)
			continue
		}
		if fn.FunctionKind != "mutation" || fn.BoundConcept != "v1:knowledge:knowledgeDomain" {
			t.Errorf("%s: want a mutation bound to v1:knowledge:knowledgeDomain, got kind %q bound to %q", name, fn.FunctionKind, fn.BoundConcept)
		}
		if !fn.ServerOnly {
			t.Errorf("%s must be @serverOnly: the domain is on the public tier, so a client-reachable stamp would let any signed-in caller move its refresh clock", name)
		}
		if !call.internal {
			t.Errorf("%s is @serverOnly, so its caller must stamp internal origin or the write is refused:\n  %s", name, call.stmt)
		}
		declared := map[string]bool{}
		if fn.ArgsSchema != nil {
			for _, f := range fn.ArgsSchema.Fields {
				declared[f.Name] = true
			}
		}
		for _, arg := range topLevelArgNames(call.stmt) {
			if !declared[arg] {
				t.Errorf("%s: the call passes %q, which the construct does not declare; it would be discarded, not refused (memql#3626):\n  %s", name, arg, call.stmt)
			}
		}
	}
}

// callName pulls the construct name off a statement, after its
// `query ` / `mutation ` keyword.
func callName(stmt string) string {
	open := strings.IndexByte(stmt, '(')
	if open <= 0 {
		return ""
	}
	if fields := strings.Fields(stmt[:open]); len(fields) > 0 {
		return fields[len(fields)-1]
	}
	return ""
}

var namedArgRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*:`)

// topLevelArgNames returns the argument names a named-argument statement
// passes. String contents are blanked first so a value holding a colon is not
// read as a name; these statements carry no nested objects.
func topLevelArgNames(stmt string) []string {
	open := strings.IndexByte(stmt, '(')
	if open < 0 {
		return nil
	}
	var b strings.Builder
	inString, escaped := false, false
	for _, r := range stmt[open+1:] {
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case r == '\\':
				escaped = true
			case r == '"':
				inString = false
			}
			b.WriteRune(' ')
		case r == '"':
			inString = true
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	var names []string
	for _, m := range namedArgRe.FindAllStringSubmatch(b.String(), -1) {
		names = append(names, m[1])
	}
	return names
}
