package packages

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/memql"
	"google.golang.org/protobuf/types/known/structpb"
)

// recordingEngine captures every statement and answers reads from a canned
// table. It parses nothing, which is exactly why render_parse_test.go exists.
type recordingEngine struct {
	mu      sync.Mutex
	queries []string
	// rows answers a read whose statement CONTAINS the key. Keyed on a
	// substring rather than parsed, because this fake is deliberately not a
	// second implementation of the front end.
	rows map[string][]map[string]any
	// fail, when set, makes any statement containing the key return an error.
	fail map[string]error
	// Denied by default; lifecycle ordering tests opt in explicitly.
	allowOrganizationActions bool
	// ran is who each statement ran as, in step with queries: the actor's
	// user id ("" for none) and whether it carried internal origin.
	ran []ranAs
	// ledger, when set, answers `query packageDeployments(` with the runs the
	// statements so far opened, reported, advanced and closed, as the database
	// would hand them back, plus ledgerSeed, runs from before the test. Opt-in:
	// most tests answer that read from rows, and the source's deployed version
	// is decided from what a run's own writes left (deployed_version.go), which
	// only the ledger can stand in for offline.
	ledger     bool
	ledgerSeed []map[string]any
}

type ranAs struct {
	userId   string
	internal bool
	// fresh is whether the read asked the database rather than a cache
	// (memql.ContextWithFreshRead).
	fresh bool
}

func (e *recordingEngine) OrganizationCapable(context.Context, string, string, string) bool {
	return e.allowOrganizationActions
}

func (e *recordingEngine) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	e.mu.Lock()
	e.queries = append(e.queries, query)
	who := ranAs{internal: auth.OriginFromContext(ctx).IsInternal(), fresh: memql.FreshReadFromContext(ctx)}
	if ac, ok := auth.AccessFromContext(ctx); ok {
		who.userId = ac.UserId
	}
	e.ran = append(e.ran, who)
	e.mu.Unlock()

	for key, err := range e.fail {
		if err != nil && contains(query, key) {
			return nil, err
		}
	}
	for key, rows := range e.rows {
		if contains(query, key) {
			if strings.HasPrefix(query, "builtin ") {
				return memql.NewResultWithOutput(asBuiltinNodeSet(rows)), nil
			}
			return &memql.ExecuteResult{Bundle: asBundle(rows)}, nil
		}
	}
	if e.ledger && strings.HasPrefix(query, "query packageDeployments(") {
		return &memql.ExecuteResult{Bundle: asBundle(e.ledgerRuns())}, nil
	}
	if strings.HasPrefix(query, "query packageDeploymentById(") {
		for _, row := range e.rows["query packageDeploymentsInFlight"] {
			if strings.Contains(query, fmt.Sprintf("%q", rowString(row, "id"))) {
				return &memql.ExecuteResult{Bundle: asBundle([]map[string]any{row})}, nil
			}
		}
	}
	return &memql.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}, nil
}

// ledgerRuns is every run the recorded statements describe, the seed first and
// then each run in the order it was opened. It reads back only the arguments the
// pipeline renders itself, as JSON values (langparser.QuoteString and jsonLiteral
// both write JSON), and no more of the front end than that.
func (e *recordingEngine) ledgerRuns() []map[string]any {
	runs := map[string]map[string]any{}
	var order []string
	run := func(id string) map[string]any {
		if r := runs[id]; r != nil {
			return r
		}
		r := map[string]any{"id": id}
		runs[id] = r
		order = append(order, id)
		return r
	}
	for _, q := range e.statements() {
		id, _ := statementArg(q, "deploymentId").(string)
		if id == "" {
			continue
		}
		switch {
		case strings.HasPrefix(q, "mutation openPackageDeployment("):
			r := run(id)
			r["status"] = StatusAnalyzing
			for _, k := range []string{"packageId", "sourceVersion", "startedAt", "automatic"} {
				if v := statementArg(q, k); v != nil {
					r[k] = v
				}
			}
		case strings.HasPrefix(q, "mutation recordPackageDeploymentReport("):
			r := run(id)
			r["report"] = statementArg(q, "report")
			r["sourceVersion"] = statementArg(q, "sourceVersion")
		case strings.HasPrefix(q, "mutation advancePackageDeployment("):
			run(id)["status"] = statementArg(q, "status")
		case strings.HasPrefix(q, "mutation closePackageDeployment("):
			r := run(id)
			r["status"] = statementArg(q, "status")
			r["deployables"] = statementArg(q, "deployables")
		}
	}
	out := append([]map[string]any(nil), e.ledgerSeed...)
	for _, id := range order {
		out = append(out, runs[id])
	}
	return out
}

// statementArg decodes the JSON value a rendered statement passes as name, or
// nil. It matches `(name: ` and `, name: ` so a key inside a JSON value, which is
// quoted and has no space before its value, is never mistaken for one.
func statementArg(stmt, name string) any {
	for _, lead := range []string{"(" + name + ": ", ", " + name + ": "} {
		i := strings.Index(stmt, lead)
		if i < 0 {
			continue
		}
		var v any
		if err := json.NewDecoder(strings.NewReader(stmt[i+len(lead):])).Decode(&v); err != nil {
			return nil
		}
		return v
	}
	return nil
}

// asBundle builds the wire shape the engine hands back for a bundle-backed
// read. The SHAPED-query branch (rows under `output`) is covered directly in
// rows_test.go rather than through this fake.
func asBundle(rows []map[string]any) *memqlv1.GraphBundle {
	bundle := &memqlv1.GraphBundle{}
	for _, r := range rows {
		payload := map[string]any{}
		id, concept := "", ""
		for k, v := range r {
			switch k {
			case "id":
				id, _ = v.(string)
			case "concept":
				concept, _ = v.(string)
			default:
				payload[k] = v
			}
		}
		st, err := structpb.NewStruct(payload)
		if err != nil {
			st = nil
		}
		bundle.Nodes = append(bundle.Nodes, &memqlv1.MemoryNode{Id: id, Concept: concept, Payload: st})
	}
	return bundle
}

// asBuiltinNodeSet builds what a TOP-LEVEL BUILTIN really hands back: no
// bundle, and an output that is the builtin branch's node set, a
// map[string]MemoryNode keyed by id (engine.go, nodesToMap). Answering a
// builtin with a bundle, as this fake used to, is what hid a reader that
// could not read the real thing: releaseDomainsForSite reported 0 released
// whatever the builtin said.
func asBuiltinNodeSet(rows []map[string]any) map[string]memorynodes.MemoryNode {
	out := make(map[string]memorynodes.MemoryNode, len(rows))
	for n, r := range rows {
		id, _ := r["id"].(string)
		if id == "" {
			id = fmt.Sprintf("builtin:result:%d", n)
		}
		concept, _ := r["concept"].(string)
		raw, err := json.Marshal(r)
		if err != nil {
			panic(fmt.Sprintf("recordingEngine: builtin row not representable: %v (%v)", err, r))
		}
		out[id] = memorynodes.MemoryNode{ID: id, Concept: concept, Payload: raw}
	}
	return out
}

// ranAsFor is who the first statement containing sub ran as, and whether one did.
func (e *recordingEngine) ranAsFor(sub string) (ranAs, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, q := range e.queries {
		if strings.Contains(q, sub) {
			return e.ran[i], true
		}
	}
	return ranAs{}, false
}

func (e *recordingEngine) statements() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.queries))
	copy(out, e.queries)
	return out
}

// sawStatement reports whether any captured statement contains sub.
func (e *recordingEngine) sawStatement(sub string) bool {
	for _, q := range e.statements() {
		if contains(q, sub) {
			return true
		}
	}
	return false
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// Offline fixtures record statements without persisting them. The real DB
// gate and concurrent ownership are tested by deployment_opening_db_test.go.
func offlineDeploymentGate(ctx context.Context, _ string, fn func(context.Context) error) error {
	return fn(ctx)
}
