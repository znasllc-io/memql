package knowledge

// dsl_statements_test.go -- every statement the knowledge package composes
// resolves against the shipped DSL.
//
// domain_stamp_test.go holds the freshness stamp to this; this file holds the
// rest of the package to it. Four construct names used to be composed here and
// declared in no .memql file: the bridge's existence read and completion stamp
// (queryKnowledgeBridgeById, mutationCreateKnowledgeBridge), the catalog read
// for a domain outside the shipped catalog (knowledgeDomainById, which the
// agent replier's citations also send) and the uploaded-document rollup
// (mutationUpdateDocumentEmbeddingStatus). Each parsed and then failed at
// execute, under `on error continue` or a logged warning, so nothing said so.
//
// Three checks make an undeclared name fail the build:
//
//	driven  -- each composer that runs without a database is driven against
//	           a recording engine, and the statement it sends, as sent, must
//	           parse, name a declared construct of the same kind, pass only
//	           arguments the construct declares (an undeclared one is
//	           discarded, not refused: memql#3626) and carry internal origin
//	           when the construct is @serverOnly.
//	scanned -- every statement literal in this package's Go source names a
//	           declared construct of its kind and only arguments it declares.
//	           That reaches the composers a database read stands in front of.
//	covered -- every construct the scan finds is driven, or is listed with the
//	           read that keeps it from being driven, so a new composer cannot
//	           rest on the scan alone without someone deciding that.
//
// One composed name is declared outside the engine on purpose:
// createKnowledgeDomain (seed.go). The knowledgeDomain concept header
// (dsl/knowledge/concepts.memql) records the decision; the scan asserts the
// engine still does not declare it, so the exception cannot outlive it.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
)

// productDeclaredCatalogCreate is the one construct this package composes that
// the engine deliberately does not declare: a product that ships knowledge
// domains declares it in its own bundle (see the knowledgeDomain header).
const productDeclaredCatalogCreate = "createKnowledgeDomain"

// composedOnlyAfterADatabaseRead names the constructs the scan finds that no
// driver below reaches, each with the read that stands in front of it. A
// construct is listed here only when its composer cannot run without a
// database; everything else is driven.
var composedOnlyAfterADatabaseRead = map[string]string{
	"setChunkValidationStatus": "canonical_seed.go publishes a shipped seed chunk only after reading its stored row from MemoryNodes",
}

// composedCallRe finds the construct call a statement makes: `query X(` or
// `mutation X(`, alone or inside `paginate(`.
var composedCallRe = regexp.MustCompile(`^\s*(?:paginate\(\s*)?(query|mutation)\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)

type composedCall struct {
	kind, name string
	args       []string
}

func parseComposedCall(stmt string) (composedCall, bool) {
	m := composedCallRe.FindStringSubmatchIndex(stmt)
	if m == nil {
		return composedCall{}, false
	}
	// m[1]-1 is the call's own parenthesis, past any `paginate(`.
	return composedCall{kind: stmt[m[2]:m[3]], name: stmt[m[4]:m[5]], args: topLevelArgNames(stmt[m[1]-1:])}, true
}

// checkComposedCall holds one composed call to the construct it names and
// returns that construct, or nil when the name resolves to nothing.
func checkComposedCall(t *testing.T, eng *memql.MemQLEngine, where string, call composedCall) *memql.Function {
	t.Helper()
	fn, err := eng.Functions().Get(call.name)
	if err != nil || fn == nil {
		t.Errorf("%s: %s %s is declared in no .memql file the engine loads, so the call parses and fails at execute: %v", where, call.kind, call.name, err)
		return nil
	}
	if fn.FunctionKind != call.kind {
		t.Errorf("%s: called as a %s, declared as a %s: %s", where, call.kind, fn.FunctionKind, call.name)
	}
	declared := map[string]bool{}
	if fn.ArgsSchema != nil {
		for _, f := range fn.ArgsSchema.Fields {
			declared[f.Name] = true
		}
	}
	for _, arg := range call.args {
		if !declared[arg] {
			t.Errorf("%s: %s passes %q, which it does not declare; it would be discarded, not refused (memql#3626)", where, call.name, arg)
		}
	}
	return fn
}

type composedStatement struct {
	site string
	recordedStatement
}

// fixedEmbedder answers every Embed with one small vector.
type fixedEmbedder struct{}

func (fixedEmbedder) Embed(context.Context, string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3}, nil
}

var errNoDatabase = errors.New("this test has no database")

// noDatabase is a *sql.DB that is never dialled. releaseWorkScope refuses to
// run without a database handle and then reads only through the engine.
type noDatabase struct{}

func (noDatabase) Open(string) (driver.Conn, error)             { return nil, errNoDatabase }
func (noDatabase) Connect(context.Context) (driver.Conn, error) { return nil, errNoDatabase }
func (d noDatabase) Driver() driver.Driver                      { return d }

// rowsFor answers a statement naming one of the constructs in rows with that
// construct's rows, and anything else with nothing.
func rowsFor(rows map[string][]any) func(string) *memql.ExecuteResult {
	return func(stmt string) *memql.ExecuteResult {
		if call, ok := parseComposedCall(stmt); ok && rows[call.name] != nil {
			return memql.NewResultWithOutput(rows[call.name])
		}
		return nil
	}
}

// collectComposedKnowledgeStatements drives every composer in this package
// that runs without a database and returns each statement it sent.
func collectComposedKnowledgeStatements(t *testing.T) []composedStatement {
	t.Helper()
	var out []composedStatement
	drive := func(site string, respond func(string) *memql.ExecuteResult, withDB bool, run func(*Integration)) {
		var calls []recordedStatement
		i := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
		i.SetEngine(recordingEngine{calls: &calls, respond: respond})
		if withDB {
			db := sql.OpenDB(noDatabase{})
			defer db.Close()
			i.SetDBGetter(func() *sql.DB { return db })
		}
		run(i)
		if len(calls) == 0 {
			t.Errorf("%s sent no statement: the driver no longer reaches its composer", site)
		}
		for _, call := range calls {
			out = append(out, composedStatement{site: site, recordedStatement: call})
		}
	}

	person := auth.ContextWithUserActor(context.Background(), "statement-person")
	writer := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "statement-writer", Role: auth.RoleWriter})
	const domain = "physics_quantum_mechanics"

	drive("stampDomainSeeded", nil, false, func(i *Integration) { _ = i.stampDomainSeeded(person, domain) })
	drive("resetStaleAfterRefresh", nil, false, func(i *Integration) { i.resetStaleAfterRefresh(person, domain) })
	drive("storeSeedChunk", nil, false, func(i *Integration) {
		// Fails after the chunk write, at the vector store, which needs a database.
		_ = i.storeSeedChunk(person, StandardDomain{ID: domain, Tier: "A"}, defaultRecipeVersion, 0,
			seedChunk{Kind: "principle", Title: "Superposition", Body: "A state is a sum of states.", KeyTerms: []string{"superposition"}},
			"llm-generated", "llmSeeded", "statement-embedder", fixedEmbedder{})
	})
	drive("loadSpecialist", nil, false, func(i *Integration) { i.loadSpecialist(person, "statement-specialist") })
	drive("loadExistingCorpus", nil, false, func(i *Integration) { i.loadExistingCorpus(person, domain) })
	drive("resolveBridgeInputs", nil, false, func(i *Integration) {
		// Two ids outside the shipped catalog, so each takes the catalog read.
		i.resolveBridgeInputs(person, "operator", []string{"a-domain-a-person-made", "another-domain-a-person-made"})
	})
	drive("bridgeExists", nil, false, func(i *Integration) {
		_, _ = i.bridgeExists(person, BridgeId("operator", []string{"a-domain-a-person-made", domain}))
	})
	drive("trainingDomainRollups", nil, false, func(i *Integration) { _, _ = i.trainingDomainRollups(writer, nil, 0) })
	drive("trainingChunksBrowse", rowsFor(map[string][]any{
		"allDocumentChunkDomains": {map[string]any{"id": "statement-chunk", "domainId": domain}},
	}), false, func(i *Integration) {
		// The metadata page names one chunk, so the full-text read follows.
		_, _ = i.trainingChunksBrowse(writer, map[string]any{}, 0)
	})
	drive("mayTrain", nil, false, func(i *Integration) {
		// A writer holds no training seed part, so inside a run the gate reads
		// the run's stored row to tell whether the engine opened it.
		run := common.RunContext{RunId: "statement-run", GoalId: "statement-goal", OwnerUserId: "statement-writer", StepKey: "train", Mode: common.RunModeLive}
		_ = i.mayTrain(common.ContextWithRun(writer, run), domain, "", "", "initial")
	})
	drive("releaseWorkScope", rowsFor(map[string][]any{
		"workRunForOwner":  {map[string]any{"ownerUserId": "statement-owner", "goalId": "statement-goal", "status": "running"}},
		"workGoalForOwner": {map[string]any{"ownerUserId": "statement-owner", "status": "open"}},
	}), true, func(i *Integration) {
		run := common.RunContext{RunId: "statement-run", GoalId: "statement-goal", OwnerUserId: "statement-owner", StepKey: "section", Mode: common.RunModeLive}
		owner := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "statement-owner", Role: auth.RoleWriter})
		if err := i.releaseWorkScope(auth.ContextWithInternalOrigin(common.ContextWithRun(owner, run))); err != nil {
			t.Errorf("releaseWorkScope: %v -- the driver no longer reaches both of its reads", err)
		}
	})
	return out
}

func TestEveryComposedKnowledgeStatementResolves(t *testing.T) {
	eng := newKnowledgeDSLEngine(t)
	for _, call := range collectComposedKnowledgeStatements(t) {
		where := call.site + ": " + call.stmt
		if _, err := eng.Parse(call.stmt); err != nil {
			t.Errorf("%s\n  the engine refused the statement: %v", where, err)
			continue
		}
		parsed, ok := parseComposedCall(call.stmt)
		if !ok {
			t.Errorf("%s\n  names no query or mutation", where)
			continue
		}
		fn := checkComposedCall(t, eng, where, parsed)
		if fn != nil && fn.ServerOnly && !call.internal {
			t.Errorf("%s\n  %s is @serverOnly, so its caller must stamp internal origin or the call is refused", where, parsed.name)
		}
	}
}

// sourceStatement is one statement literal in this package's Go source.
type sourceStatement struct {
	where string // file:line
	call  composedCall
}

// scanSourceStatements reads every string literal in this package's non-test
// Go files that opens with a construct call.
func scanSourceStatements(t *testing.T) []sourceStatement {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []sourceStatement
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if call, ok := parseComposedCall(text); ok {
				out = append(out, sourceStatement{where: fset.Position(lit.Pos()).String(), call: call})
			}
			return true
		})
	}
	return out
}

func TestEveryConstructNamedInKnowledgeSourceIsDeclared(t *testing.T) {
	eng := newKnowledgeDSLEngine(t)
	statements := scanSourceStatements(t)
	// Measured when this was written: 14 literals. A scan that stopped
	// matching would report a clean package while reading nothing.
	if len(statements) < 10 {
		t.Fatalf("the scan found %d statement literals; it has stopped reading this package's source", len(statements))
	}
	driven := map[string]bool{}
	for _, call := range collectComposedKnowledgeStatements(t) {
		if parsed, ok := parseComposedCall(call.stmt); ok {
			driven[parsed.name] = true
		}
	}
	scanned := map[string]bool{}
	for _, s := range statements {
		scanned[s.call.name] = true
		if s.call.name == productDeclaredCatalogCreate {
			if fn, err := eng.Functions().Get(s.call.name); err == nil && fn != nil {
				t.Errorf("%s: the engine now declares %s. Hold it to the checks like every other call: remove productDeclaredCatalogCreate and the knowledgeDomain header's note", s.where, s.call.name)
			}
			continue
		}
		checkComposedCall(t, eng, s.where, s.call)
		if !driven[s.call.name] && composedOnlyAfterADatabaseRead[s.call.name] == "" {
			t.Errorf("%s: %s is composed here and no driver in collectComposedKnowledgeStatements reaches it. Drive it, or list it in composedOnlyAfterADatabaseRead with the read that stands in front of it", s.where, s.call.name)
		}
	}
	for name, reason := range composedOnlyAfterADatabaseRead {
		switch {
		case strings.TrimSpace(reason) == "":
			t.Errorf("composedOnlyAfterADatabaseRead[%s] gives no reason", name)
		case !scanned[name]:
			t.Errorf("composedOnlyAfterADatabaseRead[%s]: nothing in this package composes it any more; remove the entry", name)
		case driven[name]:
			t.Errorf("composedOnlyAfterADatabaseRead[%s]: a driver reaches it now; remove the entry", name)
		}
	}
}
