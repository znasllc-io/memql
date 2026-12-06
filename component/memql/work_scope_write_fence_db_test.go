package memql

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/provenance"
	"github.com/znasllc-io/memql/core/id"
)

// WHAT A WORK ROW'S WRITE COSTS, AND WHO IT CAN FAIL.
//
// Work is kept apart by destination, and a stored row's destination never
// changes: stampWorkScope refuses a write from anywhere else before anything is
// written. So nothing about destinations needs a row's writers to wait for each
// other. These tests hold the write of a Work row to what it was before
// destinations existed:
//
//   - a write to a stored run, step, approval, model call, observation,
//     conversation or calendar event is one INSERT, with no lock and no second
//     read of the row's version (a goal keeps the fence it had);
//   - a writer of a run does not fail because another writer of the same run
//     committed first. The journal's heartbeat rewrites the run every 15 to 20
//     seconds beside a person's cancel or retitle, the sweep, the validator and
//     the summary fold, and none of those writers handles a lost race;
//   - two identical inserts with no id are absorbed, as before.
//
// The decision, its measured cost and what is knowingly not fenced (two
// destinations creating one caller-chosen id in the same instant) are in
// docs/internal/ops/harness-decisions.md, "Work history across installed
// deployables".

type workWriteTraceKey struct{}

// workWriteTrace records what one write sends to the database. With hold set
// it also stops that write at the point where it has read the stored row and
// has written nothing: before its transaction opens, or before its insert when
// it opens none. Bound to a context, so it never stops another test's work.
type workWriteTrace struct {
	mu          sync.Mutex
	statements  []string
	hold        bool
	once        sync.Once
	releaseOnce sync.Once
	held        chan struct{}
	resume      chan struct{}
}

func newWorkWriteTrace(hold bool) *workWriteTrace {
	return &workWriteTrace{hold: hold, held: make(chan struct{}), resume: make(chan struct{})}
}

func (w *workWriteTrace) release() { w.releaseOnce.Do(func() { close(w.resume) }) }

func (w *workWriteTrace) sent() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.statements...)
}

// rowVersionLock is the statement checkRowVersionFences opens with.
const rowVersionLock = "pg_advisory_xact_lock(1296387415"

func (w *workWriteTrace) locks() int {
	n := 0
	for _, statement := range w.sent() {
		if strings.Contains(statement, rowVersionLock) {
			n++
		}
	}
	return n
}

func (w *workWriteTrace) inserts() int {
	n := 0
	for _, statement := range w.sent() {
		if strings.HasPrefix(statement, `INSERT INTO "MemoryNodes"`) {
			n++
		}
	}
	return n
}

type workWriteTraceHook struct{}

func (workWriteTraceHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	trace, _ := ctx.Value(workWriteTraceKey{}).(*workWriteTrace)
	if trace == nil {
		return ctx
	}
	trace.mu.Lock()
	trace.statements = append(trace.statements, event.Query)
	trace.mu.Unlock()
	if trace.hold && (event.Query == "BEGIN" || strings.HasPrefix(event.Query, `INSERT INTO "MemoryNodes"`)) {
		trace.once.Do(func() {
			close(trace.held)
			select {
			case <-trace.resume:
			case <-ctx.Done():
			}
		})
	}
	return ctx
}
func (workWriteTraceHook) AfterQuery(context.Context, *bun.QueryEvent) {}

// workWriteWorld is one person's goal and run in MemQL OS, on a private engine
// whose pool carries the trace hook.
type workWriteWorld struct {
	t     *testing.T
	e     *MemQLEngine
	db    *bun.DB
	owner context.Context
	user  string
	goal  string
	run   string
}

func newWorkWriteWorld(t *testing.T) *workWriteWorld {
	t.Helper()
	e, db, _ := readMergeTestEngine(t)
	db.AddQueryHook(workWriteTraceHook{})
	person := askTestActor()
	access, _ := auth.AccessFromContext(person)
	w := &workWriteWorld{t: t, e: e, db: db, owner: auth.ContextWithInternalOrigin(person), user: access.UserId}
	fresh := id.NewShortId()
	w.goal, w.run = "fence-goal-"+fresh, "fence-run-"+fresh
	w.mutate(w.owner, "createWorkGoal", map[string]any{"goalId": w.goal, "statement": "Write the quarterly note", "origin": "user"})
	w.mutate(w.owner, "createWorkRun", map[string]any{
		"runId": w.run, "goalId": w.goal, "automationName": "fence", "templateFingerprint": "test",
		"triggeredBy": "manual", "status": "running", "startedAt": time.Now().UTC().Format(time.RFC3339Nano),
	})
	return w
}

func (w *workWriteWorld) call(ctx context.Context, name string, args map[string]any) error {
	w.t.Helper()
	query, err := parser.RenderCall(name, args)
	require.NoError(w.t, err)
	_, err = w.e.Execute(ctx, "mutation "+query)
	return err
}

func (w *workWriteWorld) mutate(ctx context.Context, name string, args map[string]any) {
	w.t.Helper()
	require.NoError(w.t, w.call(ctx, name, args), name)
}

// traced runs one write and returns what it sent.
func (w *workWriteWorld) traced(write func(context.Context) error) *workWriteTrace {
	w.t.Helper()
	trace := newWorkWriteTrace(false)
	require.NoError(w.t, write(context.WithValue(w.owner, workWriteTraceKey{}, trace)))
	return trace
}

// heldWrite starts one write and returns once it has read the stored row and
// is about to write.
func (w *workWriteWorld) heldWrite(write func(context.Context) error) (*workWriteTrace, <-chan error) {
	w.t.Helper()
	trace := newWorkWriteTrace(true)
	ctx, cancel := context.WithTimeout(context.WithValue(w.owner, workWriteTraceKey{}, trace), 30*time.Second)
	w.t.Cleanup(cancel)
	w.t.Cleanup(trace.release)
	done := make(chan error, 1)
	go func() { done <- write(ctx) }()
	select {
	case <-trace.held:
	case err := <-done:
		w.t.Fatalf("the write finished before it reached its insert: %v", err)
	case <-ctx.Done():
		w.t.Fatal("the write never reached its insert")
	}
	return trace, done
}

func (w *workWriteWorld) runRow() map[string]any {
	w.t.Helper()
	meta, err := w.e.concepts.Get("v1:work:run")
	require.NoError(w.t, err)
	row, exists, err := w.e.loadPriorPayload(w.owner, meta, "v1:work:run:"+w.run)
	require.NoError(w.t, err)
	require.True(w.t, exists)
	return row
}

// runVersions is how many versions of the run are stored.
func (w *workWriteWorld) runVersions() int {
	w.t.Helper()
	n, err := w.db.NewSelect().TableExpr(`"MemoryNodes"`).Where("concept = ?", "v1:work:run").Where("id = ?", "v1:work:run:"+w.run).Count(context.Background())
	require.NoError(w.t, err)
	return int(n)
}

func rawWorkWrite(ctx context.Context, concept string) context.Context {
	return provenance.ContextWithProvenance(ctx, provenance.Direct("rawUpdate:"+concept))
}

func TestAWriteToAStoredWorkRowIsOneInsert(t *testing.T) {
	w := newWorkWriteWorld(t)
	observation := "fence-observation-" + id.NewShortId()
	w.mutate(w.owner, "createWorkObservation", map[string]any{"observationId": observation, "runId": w.run, "kind": "note", "content": "Read the ledger"})
	conversation := askTestConversation(t, w.e, w.owner)

	for _, tc := range []struct {
		name  string
		write func(context.Context) error
	}{
		{"a run's heartbeat", func(ctx context.Context) error {
			return w.call(ctx, "updateWorkRun", map[string]any{"runId": w.run, "heartbeatAt": time.Now().UTC().Format(time.RFC3339Nano)})
		}},
		{"an observation written again", func(ctx context.Context) error {
			return w.call(ctx, "createWorkObservation", map[string]any{"observationId": observation, "runId": w.run, "kind": "note", "content": "Read the ledger twice"})
		}},
		{"a conversation's title", func(ctx context.Context) error {
			_, _, err := w.e.executeWrite(rawWorkWrite(ctx, "v1:os:askConversation"), MutationNode{Concept: "v1:os:askConversation", ID: conversation, PayloadRaw: `{"title":"Quarterly note"}`}, true)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := w.traced(tc.write)
			require.Equal(t, 1, trace.inserts(), "the write must store one version: %v", trace.sent())
			require.Zero(t, trace.locks(), "a stored Work row's destination cannot change, so its write waits for nobody: %v", trace.sent())
			require.NotContains(t, trace.sent(), "BEGIN", "the write is one statement, not a transaction")
		})
	}

	// A goal kept the fence it had before destinations: two replicas claiming or
	// closing one goal must not undo each other.
	t.Run("a goal is still fenced", func(t *testing.T) {
		trace := w.traced(func(ctx context.Context) error {
			return w.call(ctx, "updateWorkGoal", map[string]any{"goalId": w.goal, "status": "active"})
		})
		require.Equal(t, 1, trace.locks(), "%v", trace.sent())
	})
}

func TestAWriterOfARunDoesNotFailBecauseAnotherWriterCommittedFirst(t *testing.T) {
	w := newWorkWriteWorld(t)
	before := w.runVersions()

	// The heartbeat has read the run and is about to write it.
	heartbeat, landed := w.heldWrite(func(ctx context.Context) error {
		return w.call(ctx, "updateWorkRun", map[string]any{"runId": w.run, "heartbeatAt": time.Now().UTC().Format(time.RFC3339Nano)})
	})
	// A person cancels in that moment, and their write commits.
	w.mutate(w.owner, "updateWorkRun", map[string]any{"runId": w.run, "cancelRequested": true, "cancelledBy": w.user})

	heartbeat.release()
	require.NoError(t, <-landed, "a heartbeat must not fail because the run changed under it: nothing that writes a run handles a lost race")
	require.Equal(t, before+2, w.runVersions(), "both writes are stored, each its own version")
	// Which of two unfenced writers the newest version is, is decided by when
	// each was prepared, as it was before destinations. Here the cancel was
	// prepared last, so it stands.
	require.Equal(t, true, w.runRow()["cancelRequested"], "the cancel, prepared after the heartbeat, is the run's newest version")
}

func TestTwoIdenticalWorkInsertsWithNoIdAreAbsorbed(t *testing.T) {
	w := newWorkWriteWorld(t)
	payload := fmt.Sprintf(`{"runId":%q,"ownerUserId":%q,"kind":"note","content":"Read the ledger %s"}`, w.run, w.user, id.NewShortId())
	insert := func(ctx context.Context) (string, error) {
		result, _, err := w.e.executeWrite(rawWorkWrite(ctx, "v1:work:observation"), MutationNode{Concept: "v1:work:observation", PayloadRaw: payload}, false)
		if err != nil {
			return "", err
		}
		return fmt.Sprint(MaterializeRows(result)[0]["id"]), nil
	}

	var first string
	held, landed := w.heldWrite(func(ctx context.Context) error {
		got, err := insert(ctx)
		first = got
		return err
	})
	second, err := insert(w.owner)
	require.NoError(t, err)

	held.release()
	require.NoError(t, <-landed, "the same insert made twice at once must be absorbed, not refused")
	require.Equal(t, second, first, "an insert with no id is addressed by its content")
	require.Zero(t, held.locks(), "an insert with no id takes no lock: its id is a hash of its content, destination included: %v", held.sent())
}

// deployable is a session of the same person for an installed deployable, and
// a run of theirs there.
func (w *workWriteWorld) deployable(scope string) (context.Context, string) {
	w.t.Helper()
	access, _ := auth.AccessFromContext(w.owner)
	session := *access
	session.WorkScope = scope
	there := auth.ContextWithAccessAsGiven(w.owner, &session)
	goal, run := "fence-goal-"+id.NewShortId(), "fence-run-"+id.NewShortId()
	w.mutate(there, "createWorkGoal", map[string]any{"goalId": goal, "statement": "Lay out the poster", "origin": "user"})
	w.mutate(there, "createWorkRun", map[string]any{
		"runId": run, "goalId": goal, "automationName": "fence", "templateFingerprint": "test",
		"triggeredBy": "manual", "status": "running", "startedAt": time.Now().UTC().Format(time.RFC3339Nano),
	})
	return there, run
}

// What makes a fence unnecessary for an insert with no id: its id is a hash of
// its content, and the destination is part of that content. So the same insert
// made in two destinations is two rows, and a row a deployable inserts is never
// the row MemQL OS derives for the same content.
func TestAnInsertWithNoIdIsAddressedByItsDestinationToo(t *testing.T) {
	w := newWorkWriteWorld(t)
	const scope = "site:canvas:production"
	there, run := w.deployable(scope)
	meta, err := w.e.concepts.Get("v1:work:observation")
	require.NoError(t, err)

	note := "One note " + id.NewShortId()
	insert := func(ctx context.Context, run string) (string, map[string]any) {
		payload := fmt.Sprintf(`{"runId":%q,"ownerUserId":%q,"kind":"note","content":%q}`, run, w.user, note)
		result, _, err := w.e.executeWrite(rawWorkWrite(ctx, "v1:work:observation"), MutationNode{Concept: "v1:work:observation", PayloadRaw: payload}, false)
		require.NoError(t, err)
		stored := fmt.Sprint(MaterializeRows(result)[0]["id"])
		row, exists, err := w.e.loadPriorPayload(ctx, meta, stored)
		require.NoError(t, err)
		require.True(t, exists)
		return stored, row
	}

	theirs, row := insert(there, run)
	require.Equal(t, scope, row["workScope"], "the row is stamped before its id is derived")
	again, _ := insert(there, run)
	require.Equal(t, theirs, again, "the same insert in the same destination is the same row")

	// The id is the hash of the stored content, stamp included: the same
	// content with no stamp, which is what MemQL OS would write, is another id.
	content := map[string]any{"runId": row["runId"], "ownerUserId": row["ownerUserId"], "kind": "note", "content": note}
	stamped := map[string]any{"runId": row["runId"], "ownerUserId": row["ownerUserId"], "kind": "note", "content": note, "workScope": scope}
	require.Contains(t, theirs, meta.DeriveContentId(stamped), "a deployable's automatic id is derived from its content and its destination")
	require.NotEqual(t, meta.DeriveContentId(content), meta.DeriveContentId(stamped))
}

// An id is one destination's from its first version: a create aimed at an id
// that another destination holds is refused like an update, in both
// directions, before anything is written.
func TestACreateAimedAtAnotherDestinationsRowIsRefused(t *testing.T) {
	w := newWorkWriteWorld(t)
	there, run := w.deployable("site:canvas:production")
	ours, theirs := "fence-note-"+id.NewShortId(), "fence-note-"+id.NewShortId()
	w.mutate(w.owner, "createWorkObservation", map[string]any{"observationId": ours, "runId": w.run, "kind": "note", "content": "Read the ledger"})
	w.mutate(there, "createWorkObservation", map[string]any{"observationId": theirs, "runId": run, "kind": "note", "content": "Chose the typeface"})

	for _, tc := range []struct {
		name   string
		ctx    context.Context
		id     string
		parent string
	}{
		{"a deployable's session creating over a MemQL OS row", there, ours, run},
		{"MemQL OS creating over a deployable's row", w.owner, theirs, w.run},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := w.db.NewSelect().TableExpr(`"MemoryNodes"`).Where("id = ?", "v1:work:observation:"+tc.id).Count(context.Background())
			require.NoError(t, err)
			err = w.call(tc.ctx, "createWorkObservation", map[string]any{"observationId": tc.id, "runId": tc.parent, "kind": "note", "content": "Overwritten"})
			require.ErrorContains(t, err, errWorkScope.Error())
			after, err := w.db.NewSelect().TableExpr(`"MemoryNodes"`).Where("id = ?", "v1:work:observation:"+tc.id).Count(context.Background())
			require.NoError(t, err)
			require.Equal(t, before, after, "a refused create stores nothing")
		})
	}
}
