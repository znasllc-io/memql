package pipelinerun

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/identity/githubconnect"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/pipelines"
	"github.com/znasllc-io/memql/component/workjournal"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/pipelinesteps"
)

// client_boundary_db_test.go -- the work this package does in a row owner's
// name, under the client boundary (client approval design, step 1; Task B9,
// part B9a: the borrow is ownerContext, store_dsl.go).
//
// THE CAST, built here because this package has none of component/memql's
// fixtures. dev is a user row with the developer role, in no account: primary
// staff. clientOwner is a viewer row, a client's own person, who owns acme, a
// client account made with dbtest.SeedClientAccount. The pipeline, run and
// channel rows that name dev under acme are PLANTED directly, as
// dbtest.SeedClientAccount plants its own: that is the state the task is about,
// a row acme built whose owner is a primary person acme does not count (they
// left it, or nobody placed them), and nothing changes a row's owner, so no
// write of today would put it right.
//
// Every test of a marked path has two halves: the work is done; and the same
// write with the mark removed by hand -- the mutation the store renders, run
// under the plain borrow auth.ContextWithInternalOrigin(auth.ContextWithUserActor(ctx, dev))
// -- is refused, which is what made the mark necessary.
//
// Postgres-gated like its neighbours: MEMQL_REQUIRE_DB=1 turns the skip into a
// failure.

// boundaryCast is one test's people, account and plumbing over the package's
// shared engine (dbEngine).
type boundaryCast struct {
	eng    *memqlengine.MemQLEngine
	marks  *markRecorder
	store  Store
	raw    *sql.DB
	suffix string
	// dev and clientOwner are bare user ids; acme is a bare account id.
	dev, clientOwner, acme string
}

func newBoundaryCast(t *testing.T) *boundaryCast {
	t.Helper()
	eng := dbEngine(t)
	raw := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	t.Cleanup(func() { _ = raw.Close() })
	suffix := strings.ReplaceAll(id.NewShortId(), "-", "")[:12]
	c := &boundaryCast{
		eng: eng, raw: raw, suffix: suffix,
		dev: "b9a-dev-" + suffix, clientOwner: "b9a-client-owner-" + suffix, acme: "b9a-acme-" + suffix,
	}
	c.marks = &markRecorder{MemQLEngine: eng}
	c.store = NewDSLStore(c.marks)
	c.plant(t, "v1:identity:user", c.dev, map[string]any{
		"displayName": "Primary developer", "primaryEmail": c.dev + "@example.test", "role": string(auth.RoleDeveloper), "active": true,
	})
	c.plant(t, "v1:identity:user", c.clientOwner, map[string]any{
		"displayName": "Acme's owner", "primaryEmail": c.clientOwner + "@example.test", "role": "viewer", "active": true,
	})
	dbtest.SeedClientAccount(t, raw, c.acme, "Acme", c.clientOwner, "app:email", "app:pipelines", "app:deployables")
	return c
}

// plant inserts one version of a row directly, the way dbtest.SeedClientAccount
// writes its rows, and removes it when the test ends. No engine rule runs.
func (c *boundaryCast) plant(t *testing.T, concept, bare string, payload map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	full := concept + ":" + bare
	at := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := c.raw.Exec(`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture',$3,'object','{}',$4,'{"kind":"system","name":"test-fixture"}')`,
		full, at, concept, string(body)); err != nil {
		t.Fatalf("plant %s: %v", full, err)
	}
	t.Cleanup(func() {
		_, _ = c.raw.Exec(`DELETE FROM "MemoryNodes" WHERE id=$1 AND concept=$2`, full, concept)
	})
	// A second version of one row must sort after the first.
	time.Sleep(2 * time.Millisecond)
}

// place writes a version of user's membership of account's own group, approved
// by the account's owner at role, or removed when role is "". Directly, as
// dbtest.SeedClientAccount writes its rows: this package has no account access
// management to call, and the rule that decides who is in an account reads
// exactly this row.
func (c *boundaryCast) place(t *testing.T, account, user string, role auth.AccountRole) {
	t.Helper()
	payload := map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + user,
		"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(role), "addedBy": c.clientOwner, "clientApprovedBy": c.clientOwner,
	}
	if role == "" {
		payload["status"], payload["organizationRole"] = "removed", string(auth.AccountDeveloper)
		delete(payload, "clientApprovedBy")
	}
	c.plant(t, "v1:identity:groupMembership", "acct-"+account+"-"+user, payload)
}

// plantPipeline plants a poll pipeline named for this test and the email
// channel it may deliver to, both owned by owner and recorded under account
// ("" records none), and answers them as the store reads them back.
func (c *boundaryCast) plantPipeline(t *testing.T, tag, owner, account string) (Pipeline, Channel) {
	t.Helper()
	pipelineID, channelID := "b9a-p-"+tag+"-"+c.suffix, "b9a-ch-"+tag+"-"+c.suffix
	channelName := "ops-" + tag + "-" + c.suffix
	withAccount := func(payload map[string]any) map[string]any {
		if account != "" {
			payload["accountId"] = "v1:accounts:account:" + account
		}
		return payload
	}
	c.plant(t, "v1:pipelines:channel", channelID, withAccount(map[string]any{
		"ownerUserId": "v1:identity:user:" + owner, "name": channelName, "kind": "email",
		"recipients": []string{"ops@acme.example.test"}, "status": "active",
	}))
	c.plant(t, PipelineConcept, pipelineID, withAccount(map[string]any{
		"ownerUserId": "v1:identity:user:" + owner, "packageId": "v1:platform:package:b9a-pkg-" + tag + "-" + c.suffix,
		"name": "shop", "repository": "acme-" + tag + "-" + c.suffix + "/shop", "defaultBranch": "main",
		"installationId": "51234567", "credentialId": "v1:platform:sourceCredential:b9a-cred-" + c.suffix,
		"delivery": DeliveryPoll, "compute": "cluster", "status": PipelineActive,
		"secretNames": []string{}, "channelIds": []string{channelID},
		"connectedAt": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	}))
	return mustPipeline(t, c.store, pipelineID),
		Channel{ID: channelID, OwnerUserID: "v1:identity:user:" + owner, AccountID: account, Name: channelName, Kind: "email", Status: "active"}
}

// integration is a replica of this package over the cast's store, the
// production gate over its own pool, a journal over the real engine and a
// fake GitHub, at a clock of its own.
func (c *boundaryCast) integration(t *testing.T, node string, gh *fakeGitHub, now func() time.Time) *Integration {
	t.Helper()
	return c.replicaOver(t, c.eng, c.store, node, gh, now)
}

// otherReplica is a second engine over the same database, with a store and a
// recorder of its own: another node, whose result cache and memory hold
// nothing the first one read, so a mark it sets comes from its own read of the
// row.
func (c *boundaryCast) otherReplica(t *testing.T) (*memqlengine.MemQLEngine, *markRecorder) {
	t.Helper()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	eng, err := memqlengine.New(db)
	if err != nil {
		t.Fatal(err)
	}
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	if err := eng.Init(memorynodes.DefaultRegistry()); err != nil {
		t.Fatal(err)
	}
	return eng, &markRecorder{MemQLEngine: eng}
}

func (c *boundaryCast) replicaOver(t *testing.T, eng *memqlengine.MemQLEngine, store Store, node string, gh *fakeGitHub, now func() time.Time) *Integration {
	t.Helper()
	pool := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	t.Cleanup(func() { _ = pool.Close() })
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(Deps{
		Store: store, GitHub: gh, NodeID: node + "-" + c.suffix, Now: now, Logger: quiet,
		OSOrigin: func() string { return "https://os.example.test" },
		Gate: watchedGate(t, func(ctx context.Context, key string, fn func(context.Context) error) error {
			return githubconnect.WithGate(ctx, pool, key, fn)
		}),
		Journal: workjournal.New(workjournal.ExecutorFunc(func(ctx context.Context, q string) (any, error) {
			return eng.Execute(ctx, q)
		}), quiet, node+"-"+c.suffix),
	})
}

// plainBorrow is the borrow with the mark removed by hand: the owner as the
// actor, stamped internal as every write of this package is, and no mark.
func (c *boundaryCast) plainBorrow() context.Context {
	return auth.ContextWithInternalOrigin(auth.ContextWithUserActor(context.Background(), "v1:identity:user:"+c.dev))
}

// plainly runs one construct, rendered as the store renders it, under the
// plain borrow.
func (c *boundaryCast) plainly(t *testing.T, kind, name string, args map[string]any) ([]map[string]any, error) {
	t.Helper()
	q, err := render(kind, name, args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.eng.Execute(c.plainBorrow(), q)
	return rowsOf(res), err
}

// ownSessionOf is user's own signed-in session: sign-in claims on the context
// and the actor auth.IdentityResolver.LoadFromClaims resolves for them, which is
// the one context the client boundary takes for the person's own (Task B1b). A
// bare AccessContext is judged by the stored role instead.
func ownSessionOf(t *testing.T, user string, role auth.Role) context.Context {
	t.Helper()
	claims := map[string]any{"sub": "v1:identity:user:" + memqlengine.BareShortId(user)}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(role)}, nil
	}), nil)
	ac, err := resolver.LoadFromClaims(context.Background(), claims)
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, ac)
}

// markRecorder is the real engine with one fact recorded per statement: the
// account its context was marked as unattended work for, "" for none
// (auth.UnattendedAccountFromContext, which holds only for the person the mark
// was set for).
type markRecorder struct {
	*memqlengine.MemQLEngine
	mu   sync.Mutex
	seen []markedCall
}

type markedCall struct {
	construct, mark string
}

func (m *markRecorder) Execute(ctx context.Context, query string) (*memqlengine.ExecuteResult, error) {
	mark, _ := auth.UnattendedAccountFromContext(ctx)
	m.mu.Lock()
	m.seen = append(m.seen, markedCall{construct: constructOf(query), mark: mark})
	m.mu.Unlock()
	return m.MemQLEngine.Execute(ctx, query)
}

// marksOf is the mark of every call of construct since the recorder was made.
func (m *markRecorder) marksOf(construct string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, c := range m.seen {
		if c.construct == construct {
			out = append(out, c.mark)
		}
	}
	return out
}

// TestAPipelineOpensAndFinishesARunWhenItsOwnerIsNotInTheAccount: rows 1 to 4
// of the brief. A pipeline and a channel under acme name dev, whom acme does
// not count. The opening stores its run under acme naming dev (open.go copies
// both off the pipeline); the claim, the driver's guarded write, a lease
// recovery by another replica, a cancel and the conclusion all land; the poll
// stores its head and the notifier finds its channel. The same writes under the
// plain borrow are refused.
func TestAPipelineOpensAndFinishesARunWhenItsOwnerIsNotInTheAccount(t *testing.T) {
	c := newBoundaryCast(t)
	ctx := context.Background()
	p, ch := c.plantPipeline(t, "open", c.dev, c.acme)
	base := time.Now().UTC().Truncate(time.Second)
	gh := newFakeGitHub(t)
	a := c.integration(t, "b9a-agent-a", gh, func() time.Time { return base })
	// The replica that takes the run over is another engine over the same
	// database: the account it marks with is what it reads, not what the
	// first one holds.
	otherEngine, otherMarks := c.otherReplica(t)
	b := c.replicaOver(t, otherEngine, NewDSLStore(otherMarks), "b9a-agent-b", gh, func() time.Time { return base.Add(10 * time.Minute) })

	// The fixture is the state the task is about: dev, in their own session,
	// reads none of it.
	if mine, err := c.store.PipelineForOwner(ownSessionOf(t, c.dev, auth.RoleDeveloper), p.ID); err != nil || mine != nil {
		t.Fatalf("fixture: dev reads acme's pipeline in their own session: %+v %v", mine, err)
	}

	// THE OPENING (open.go): one commit, one run, under acme, naming dev.
	opened, err := a.open(ctx, a.snapshot(), p, Opening{
		Event: pipelines.EventPullRequest, SHA: shaA, BaseSHA: shaBase, Branch: "cart", PullRequest: 42,
		Title: "Show the cart", Trigger: TriggerPoll,
	})
	if err != nil || !opened.Opened {
		t.Fatalf("the opening: %+v %v", opened, err)
	}
	run := mustRun(t, c.store, opened.Run.ID)
	if run.AccountID != c.acme || !sameID(run.OwnerUserID, c.dev) {
		t.Fatalf("the run is stored under acme naming dev: account %q owner %q", run.AccountID, run.OwnerUserID)
	}

	// THE CLAIM (lease.go) and THE DRIVER'S GUARDED WRITE (driver.go writeRun).
	dr := claimedTestDriver(t, a, run.ID)
	if err := dr.writeRun(ctx, RunPatch{Status: ptr(StatusInProgress), StartedAt: ptr(base)}); err != nil {
		t.Fatalf("the driver's guarded write: %v", err)
	}

	// A LEASE RECOVERY: the first replica stops renewing, and the second takes
	// the run once its lease is stale.
	taken, ok, err := b.claim(ctx, b.snapshot(), run.ID)
	if err != nil || !ok || taken.DriverNodeID != b.snapshot().NodeID {
		t.Fatalf("a lease recovery: %+v %v %v", taken, ok, err)
	}

	// THE CANCEL. cancel.go admits a person through RunForOwner, the run
	// owner's own read, and the owner is dev, who is outside: in their own
	// session they are refused (an owner-keyed act, which stays the owner's).
	// The substrate's entry point, RequestCancel, writes the ask in the run
	// owner's name, and that write is the row's own work.
	if _, err := a.handleCancel(ownSessionOf(t, c.dev, auth.RoleDeveloper), map[string]any{"runId": run.ID}, 0); err == nil ||
		!strings.Contains(err.Error(), "you have no run") {
		t.Fatalf("dev's own cancel of a run of an account they are outside: %v", err)
	}
	if err := a.RequestCancel(ctx, run.ID, "system:b9a-test"); err != nil {
		t.Fatalf("the cancel: %v", err)
	}

	// THE CONCLUSION, through the store as the driver writes it.
	if err := c.store.UpdateRun(ctx, run.OwnerUserID, run.ID, RunPatch{
		Status: ptr(StatusCompleted), Conclusion: ptr(ConclusionCancelled), FinishedAt: ptr(base.Add(11 * time.Minute)),
	}); err != nil {
		t.Fatalf("the conclusion: %v", err)
	}
	done := mustRun(t, c.store, run.ID)
	if done.Status != StatusCompleted || done.Conclusion != ConclusionCancelled || !done.CancelRequested ||
		done.DriverNodeID != b.snapshot().NodeID || done.AccountID != c.acme || !sameID(done.OwnerUserID, c.dev) {
		t.Fatalf("the stored run is completed, still under acme naming dev: %+v", done)
	}

	// THE POLL'S HEADS (poll.go writeHeads, UpdatePipeline).
	heads := map[string]string{headKeyBranch("main"): shaB}
	if written, err := a.writeHeads(ctx, a.snapshot(), p, heads, nil); err != nil || !written {
		t.Fatalf("the poll's heads: written %v, %v", written, err)
	}
	if got := mustPipeline(t, c.store, p.ID); got.Heads[headKeyBranch("main")] != shaB || got.AccountID != c.acme {
		t.Fatalf("the poll stored its head on acme's pipeline: %+v", got)
	}

	// THE NOTIFIER'S CHANNEL READ (notify.go targetOf).
	notifier := &runDriver{i: a, d: a.snapshot(), runID: run.ID, run: done, p: mustPipeline(t, c.store, p.ID), havePipeline: true, log: a.snapshot().Logger}
	target, failure := notifier.targetOf(ctx, pipelines.Step{Key: "notify.ops", Channel: ch.Name})
	if failure != nil || target.channel.ID != ch.ID || len(target.addresses) != 1 {
		t.Fatalf("the notifier finds the channel: %+v %+v", target, failure)
	}

	// Every write above carried acme's mark, and none another's, on either
	// replica.
	for _, construct := range []string{mCreatePipelineRun, mUpdatePipelineRun, mUpdatePipeline, qPipelineChannelForOwnerByName} {
		marks := c.marks.marksOf(construct)
		if len(marks) == 0 {
			t.Errorf("%s was never called", construct)
		}
		for _, mark := range marks {
			if mark != c.acme {
				t.Errorf("%s ran marked for %s, want acme's mark", construct, mark)
			}
		}
	}
	if taken := otherMarks.marksOf(mUpdatePipelineRun); len(taken) != 1 || taken[0] != c.acme {
		t.Errorf("the replica that took the run over wrote its claim marked for %v, want acme's mark once", taken)
	}

	// THE MARK REMOVED BY HAND: the same writes and read under the plain borrow.
	if _, err := c.plainly(t, "mutation", mCreatePipelineRun, map[string]any{
		"runId": "b9a-plain-run-" + c.suffix, "pipelineId": p.ID, "accountId": c.acme, "repository": p.Repository,
		"sha": shaC, "mode": string(pipelines.ModeAffected), "event": string(pipelines.EventPullRequest), "runKey": "b9a-plain-" + c.suffix,
		"attempt": int64(1), "trigger": TriggerPoll, "status": StatusQueued, "queuedAt": formatTime(base),
	}); err == nil {
		t.Error("a run opened under acme under the plain borrow was stored")
	}
	if _, err := c.plainly(t, "mutation", mUpdatePipelineRun, map[string]any{"runId": run.ID, "status": StatusInProgress}); err == nil {
		t.Error("acme's run was changed under the plain borrow")
	}
	if _, err := c.plainly(t, "mutation", mUpdatePipeline, map[string]any{"pipelineId": p.ID, "heads": map[string]string{}}); err == nil {
		t.Error("acme's pipeline was changed under the plain borrow")
	}
	if rows, err := c.plainly(t, "query", qPipelineChannelForOwnerByName, map[string]any{"name": ch.Name}); err != nil || len(rows) != 0 {
		t.Errorf("acme's channel was found under the plain borrow: %v %v", rows, err)
	}
	if got := mustRun(t, c.store, run.ID); got.Status != StatusCompleted {
		t.Errorf("a refused write moved the run: %+v", got)
	}
}

// TestTheFilesOfARunAreRetiredWhenItsOwnerIsNotInTheAccount: row 5. The sweep
// leases a producer, reads its work journal as its owner (dev's own row), then
// the pipeline run, which is acme's and which dev, unmarked, cannot read. The
// engine reads the run's account itself, once per visit, and the pass retires
// the file. With the engine's reader absent the pass answers as it did before.
func TestTheFilesOfARunAreRetiredWhenItsOwnerIsNotInTheAccount(t *testing.T) {
	if _, err := dbtest.EnsureSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := newBoundaryCast(t)
	p, _ := c.plantPipeline(t, "retire", c.dev, c.acme)
	runID, work := "b9a-retire-run-"+c.suffix, "b9a-retire-work-"+c.suffix
	finished := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
	c.plant(t, RunConcept, runID, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.dev, "accountId": "v1:accounts:account:" + c.acme, "pipelineId": "v1:pipelines:pipeline:" + p.ID,
		"repository": p.Repository, "sha": shaA, "mode": string(pipelines.ModeFull), "event": string(pipelines.EventManual),
		"runKey": "b9a-retire-" + c.suffix, "attempt": 1, "trigger": TriggerManual, "status": StatusCompleted,
		"conclusion": ConclusionSuccess, "checkRunState": "", "workRunId": work, "queuedAt": finished.Add(-time.Hour).Format(time.RFC3339),
		"startedAt": finished.Add(-time.Hour).Format(time.RFC3339), "finishedAt": finished.Format(time.RFC3339),
	})
	// The work journal is dev's own row and records no account, as a pipeline's
	// work run opened under no stated account does.
	c.plant(t, "v1:work:run", work, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.dev, "goalId": "", "automationName": "pipeline:shop",
		"templateFingerprint": "work-definition-v2:" + strings.Repeat("a", 64), "mode": "live", "status": "succeeded",
		"triggeredBy": pipelines.WorkTriggerPrefix + "full",
		"input":       map[string]any{"pipelineRunId": runID, "pipelineId": p.ID, "repository": p.Repository, "sha": shaA},
	})
	intent := fmt.Sprintf("%x", sha256.Sum256([]byte("b9a-retire:"+c.suffix)))
	identity, _ := json.Marshal(pipelinesteps.RunFileReceiptScope{OwnerUserID: c.dev, WorkRunID: work, StepKey: "tests.unit", Attempt: 1})
	if _, err := c.raw.Exec(`INSERT INTO pipeline_artifact_uploads(intent_id,owner_user_id,identity,file_id,object_key,size_bytes,generation,state)
VALUES($1,$2,$3::jsonb,$4,$5,11,1,'ready')`, intent, c.dev, string(identity), id.NewShortId(), "retention-test/"+intent); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = c.raw.Exec(`DELETE FROM pipeline_artifact_retention_queue WHERE owner_user_id=$1`, c.dev)
		_, _ = c.raw.Exec(`DELETE FROM pipeline_artifact_uploads WHERE owner_user_id=$1`, c.dev)
	})
	library := &artifactRetentionLibraryFixture{t: t, db: c.raw, owner: c.dev, work: work}
	sweep := func(engine Engine) (map[string]any, error) {
		t.Helper()
		integ := New(Deps{
			Store: c.store, Now: time.Now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			ArtifactRetention: &ArtifactRetentionDependencies{Database: func() *sql.DB { return c.raw }, Engine: engine, Library: library},
		})
		if _, err := c.raw.Exec(`UPDATE pipeline_artifact_retention_queue SET visited_at='-infinity',lease_until='epoch',lease_id='' WHERE owner_user_id=$1`, c.dev); err != nil {
			t.Fatal(err)
		}
		return integ.SweepArtifacts(auth.ContextWithInternalOrigin(context.Background()))
	}

	// With the engine's reader absent the run is read as dev, unmarked, and
	// comes back empty: the pass answers as it did before this task, and
	// retires nothing.
	if _, err := sweep(struct{ Engine }{c.eng}); err == nil || !strings.Contains(err.Error(), "artifact maintenance run differs from its producing work") {
		t.Fatalf("with no reader of the run's account: %v", err)
	}
	if library.effects != 0 {
		t.Fatalf("a pass that could not read its run retired %d files", library.effects)
	}

	reader := &accountReadCounter{MemQLEngine: c.eng}
	out, err := sweep(reader)
	if err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	if library.effects != 1 || out["purged"] != 1 {
		t.Fatalf("the pass retires the file: %+v effects %d", out, library.effects)
	}
	if n := reader.runReads.Load(); n != 1 {
		t.Fatalf("the engine read the run's account %d times for one visit, want 1", n)
	}
}

// TestTheLogsOfARunAreEnrolledWhenItsOwnerIsNotInTheAccount: row 5's other
// pass. The legacy-log enrollment reads the producing journal and its step as
// their owner (dev's own rows), and the pipeline run, which is acme's, marked
// for the account the engine reads off it. With the engine's reader absent the
// run is not readable, and the file is retried later, as before this task.
func TestTheLogsOfARunAreEnrolledWhenItsOwnerIsNotInTheAccount(t *testing.T) {
	if _, err := dbtest.EnsureSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := newBoundaryCast(t)
	p, _ := c.plantPipeline(t, "legacy", c.dev, c.acme)
	runID, work := "b9a-legacy-run-"+c.suffix, "b9a-legacy-work-"+c.suffix
	finished := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
	c.plant(t, RunConcept, runID, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.dev, "accountId": "v1:accounts:account:" + c.acme, "pipelineId": "v1:pipelines:pipeline:" + p.ID,
		"repository": p.Repository, "sha": shaA, "mode": string(pipelines.ModeFull), "event": string(pipelines.EventManual),
		"runKey": "b9a-legacy-" + c.suffix, "attempt": 1, "trigger": TriggerManual, "status": StatusCompleted,
		"conclusion": ConclusionSuccess, "checkRunState": "", "workRunId": work, "queuedAt": finished.Add(-time.Hour).Format(time.RFC3339),
		"startedAt": finished.Add(-time.Hour).Format(time.RFC3339), "finishedAt": finished.Format(time.RFC3339),
	})
	c.plant(t, "v1:work:run", work, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.dev, "goalId": "", "automationName": "pipeline:shop",
		"templateFingerprint": "work-definition-v2:" + strings.Repeat("a", 64), "mode": "live", "status": "succeeded",
		"triggeredBy": pipelines.WorkTriggerPrefix + "full",
		"input":       map[string]any{"pipelineRunId": runID, "pipelineId": p.ID, "repository": p.Repository, "sha": shaA},
	})
	c.plant(t, "v1:work:step", "b9a-legacy-step-"+c.suffix, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.dev, "runId": "v1:work:run:" + work, "key": "tests.unit", "status": "done",
		"stepType": "exec", "kind": "deterministic", "attempt": 1,
	})
	list := legacyEnrollmentDB(t, c.raw)
	file := "b9a-legacy-log-" + c.suffix
	listLegacyLogs(t, list, c.dev, work, file)
	t.Cleanup(func() {
		_, _ = c.raw.Exec(`DELETE FROM pipeline_artifact_retention_queue WHERE owner_user_id=$1`, c.dev)
		_, _ = c.raw.Exec(`DELETE FROM pipeline_artifact_uploads WHERE owner_user_id=$1`, c.dev)
	})
	library := newLegacyEnrollmentLibrary(&artifactRetentionLibraryFixture{t: t, db: c.raw, owner: c.dev, work: work})
	enroll := func(engine Engine) (map[string]any, error) {
		t.Helper()
		integ := New(Deps{
			Store: c.store, Now: time.Now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			ArtifactRetention: &ArtifactRetentionDependencies{Database: func() *sql.DB { return list }, Engine: engine, Library: library},
		})
		return integ.EnrollLegacyLogs(auth.ContextWithInternalOrigin(context.Background()))
	}

	out, err := enroll(struct{ Engine }{c.eng})
	if err != nil || out["retrying"] != 1 || len(library.adopted) != 0 {
		t.Fatalf("with no reader of the run's account the run is not readable and the file waits: %+v %v adopted %v", out, err, library.adopted)
	}
	var reason string
	if err := list.QueryRow(`SELECT reason FROM pipeline_legacy_log_enrollment WHERE file_id=$1`, file).Scan(&reason); err != nil ||
		!strings.Contains(reason, "requires the owner's completed pipeline run") {
		t.Fatalf("the waiting file says why: %q %v", reason, err)
	}

	reader := &accountReadCounter{MemQLEngine: c.eng}
	out, err = enroll(reader)
	if err != nil || out["enrolled"] != 1 || len(library.adopted) != 1 || library.adopted[0] != file {
		t.Fatalf("the pass enrolls the log: %+v %v adopted %v", out, err, library.adopted)
	}
	if n := reader.runReads.Load(); n != 1 {
		t.Fatalf("the engine read the run's account %d times for one page, want 1", n)
	}
}

// accountReadCounter is the real engine, counting the reads of a pipeline
// run's account it makes for the sweep (RecordedAccountOfRow, the engine's own
// read of the row, which runs outside Execute and so outside every hook a
// statement passes through).
type accountReadCounter struct {
	*memqlengine.MemQLEngine
	runReads atomic.Int64
}

func (r *accountReadCounter) RecordedAccountOfRow(ctx context.Context, concept, rowID string) (string, bool, error) {
	if concept == RunConcept {
		r.runReads.Add(1)
	}
	return r.MemQLEngine.RecordedAccountOfRow(ctx, concept, rowID)
}

// TestConnectingAPipelineIsJudgedAsThePersonWhoConnects: row 7, a person's
// wish. A pipeline and a channel a person files in their own name are not
// marked, so somebody outside acme cannot connect one or make one in it. Under
// the primary account they are stored; once acme places dev, under acme.
func TestConnectingAPipelineIsJudgedAsThePersonWhoConnects(t *testing.T) {
	c := newBoundaryCast(t)
	ctx := context.Background()
	pipeline := func(tag, account string) Pipeline {
		return Pipeline{
			ID: "b9a-connect-" + tag + "-" + c.suffix, OwnerUserID: "v1:identity:user:" + c.dev, AccountID: account,
			PackageID: "b9a-connect-pkg-" + tag + "-" + c.suffix, Name: "shop", Repository: "acme-connect-" + tag + "-" + c.suffix + "/shop",
			DefaultBranch: "main", InstallationID: 51234567, CredentialID: "b9a-cred-" + c.suffix, Delivery: DeliveryWebhook,
		}
	}
	channel := func(tag, account string) Channel {
		return Channel{
			ID: "b9a-connect-ch-" + tag + "-" + c.suffix, OwnerUserID: "v1:identity:user:" + c.dev, AccountID: account,
			Name: "ops-" + tag, Kind: "email", Status: "active", Recipients: []string{"ops@example.test"},
		}
	}
	cleanup := func(ids ...string) {
		t.Cleanup(func() {
			for _, id := range ids {
				_, _ = c.raw.Exec(`DELETE FROM "MemoryNodes" WHERE id=$1`, id)
			}
		})
	}
	stored := func(concept, id string) map[string]any {
		t.Helper()
		var payload []byte
		err := c.raw.QueryRow(`SELECT payload FROM "MemoryNodes" WHERE id=$1 ORDER BY "createdAt" DESC LIMIT 1`, concept+":"+id).Scan(&payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]any
		if err := json.Unmarshal(payload, &row); err != nil {
			t.Fatal(err)
		}
		return row
	}

	outside, outsideCh := pipeline("outside", c.acme), channel("outside", c.acme)
	cleanup(PipelineConcept+":"+outside.ID, "v1:pipelines:channel:"+outsideCh.ID)
	if err := c.store.CreatePipeline(ctx, outside); err == nil || !strings.Contains(err.Error(), "organization_forbidden") {
		t.Fatalf("dev connects a pipeline in acme, which has not added them: %v", err)
	}
	if err := c.store.CreateChannel(ctx, outsideCh); err == nil || !strings.Contains(err.Error(), "organization_forbidden") {
		t.Fatalf("dev makes a channel in acme, which has not added them: %v", err)
	}
	if stored(PipelineConcept, outside.ID) != nil || stored("v1:pipelines:channel", outsideCh.ID) != nil {
		t.Fatal("a refused connect stored a row")
	}

	primary, primaryCh := pipeline("primary", "self"), channel("primary", "self")
	cleanup(PipelineConcept+":"+primary.ID, "v1:pipelines:channel:"+primaryCh.ID)
	if err := c.store.CreatePipeline(ctx, primary); err != nil {
		t.Fatalf("dev connects a pipeline under the primary account: %v", err)
	}
	if err := c.store.CreateChannel(ctx, primaryCh); err != nil {
		t.Fatalf("dev makes a channel under the primary account: %v", err)
	}

	c.place(t, c.acme, c.dev, auth.AccountDeveloper)
	placed, placedCh := pipeline("placed", c.acme), channel("placed", c.acme)
	cleanup(PipelineConcept+":"+placed.ID, "v1:pipelines:channel:"+placedCh.ID)
	if err := c.store.CreatePipeline(ctx, placed); err != nil {
		t.Fatalf("dev, placed in acme, connects a pipeline there: %v", err)
	}
	if err := c.store.CreateChannel(ctx, placedCh); err != nil {
		t.Fatalf("dev, placed in acme, makes a channel there: %v", err)
	}
	for _, row := range []map[string]any{stored(PipelineConcept, placed.ID), stored("v1:pipelines:channel", placedCh.ID)} {
		if row == nil || memqlengine.BareShortId(fmt.Sprint(row["accountId"])) != c.acme {
			t.Fatalf("a row dev filed once placed is stored under acme: %v", row)
		}
	}
	for _, construct := range []string{mCreatePipeline, mCreatePipelineChannel} {
		for _, mark := range c.marks.marksOf(construct) {
			if mark != "" {
				t.Errorf("%s, a person's wish, ran marked for %q", construct, mark)
			}
		}
	}
}

// TestARunWithNoAccountIsWrittenAsBefore: a pipeline that records no account
// opens, claims and concludes its run exactly as before this task, and no
// borrow is marked: a blank account marks nothing.
func TestARunWithNoAccountIsWrittenAsBefore(t *testing.T) {
	c := newBoundaryCast(t)
	ctx := context.Background()
	p, _ := c.plantPipeline(t, "none", c.dev, "")
	base := time.Now().UTC().Truncate(time.Second)
	a := c.integration(t, "b9a-agent-none", newFakeGitHub(t), func() time.Time { return base })

	opened, err := a.open(ctx, a.snapshot(), p, Opening{
		Event: pipelines.EventPullRequest, SHA: shaA, BaseSHA: shaBase, Branch: "cart", PullRequest: 7, Title: "No account", Trigger: TriggerPoll,
	})
	if err != nil || !opened.Opened {
		t.Fatalf("the opening: %+v %v", opened, err)
	}
	dr := claimedTestDriver(t, a, opened.Run.ID)
	if err := dr.writeRun(ctx, RunPatch{Status: ptr(StatusInProgress), StartedAt: ptr(base)}); err != nil {
		t.Fatalf("the driver's guarded write: %v", err)
	}
	if err := c.store.UpdateRun(ctx, opened.Run.OwnerUserID, opened.Run.ID, RunPatch{
		Status: ptr(StatusCompleted), Conclusion: ptr(ConclusionSuccess), FinishedAt: ptr(base),
	}); err != nil {
		t.Fatalf("the conclusion: %v", err)
	}
	got := mustRun(t, c.store, opened.Run.ID)
	if got.Status != StatusCompleted || got.AccountID != "" || !sameID(got.OwnerUserID, c.dev) {
		t.Fatalf("the run is written as before, under no account: %+v", got)
	}
	for _, construct := range []string{mCreatePipelineRun, mUpdatePipelineRun} {
		for _, mark := range c.marks.marksOf(construct) {
			if mark != "" {
				t.Errorf("%s of a run with no account ran marked for %q", construct, mark)
			}
		}
	}
	// And the plain borrow writes it too: the boundary leaves a row with no
	// account alone.
	if _, err := c.plainly(t, "mutation", mUpdatePipelineRun, map[string]any{"runId": got.ID, "notes": []Note{{Code: "b9a", Message: "plain"}}}); err != nil {
		t.Fatalf("the plain borrow on a run with no account: %v", err)
	}
}

// TestOnlyItsOwnerSeesAPipelineInTheOwnerKeyedLists states a limit: the
// owner-keyed reads name only the owner's own pipelines, here as on main, so
// acme's own owner does not find a pipeline dev connected in them; the read
// through the account, by id (the one the Pipelines app makes for one
// pipeline), does. Nothing here widens them.
func TestOnlyItsOwnerSeesAPipelineInTheOwnerKeyedLists(t *testing.T) {
	c := newBoundaryCast(t)
	p, _ := c.plantPipeline(t, "lists", c.dev, c.acme)
	clientOwner := ownSessionOf(t, c.clientOwner, auth.Role("viewer"))
	named := func(query string) bool {
		t.Helper()
		res, err := c.eng.Execute(clientOwner, query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		for _, row := range rowsOf(res) {
			if bareID(rowString(row, "id")) == p.ID {
				return true
			}
		}
		return false
	}
	if named("query " + qPipelinesForOwner + "()") {
		t.Error("pipelinesForOwner names a pipeline its reader does not own")
	}
	if named("query pipelineDirectory()") {
		t.Error("pipelineDirectory names a pipeline its reader does not own")
	}
	if !named(fmt.Sprintf("concept==%s && id==%s", langparser.QuoteString(PipelineConcept), langparser.QuoteString(p.ID))) {
		t.Error("acme's owner does not read acme's pipeline through the account")
	}
}

// TestABorrowOfNoOwnerMarksNoAccount: ownerContext borrows the owner and then
// marks, and the mark holds for that person alone. A blank owner leaves the
// context as it was, with no mark set for whichever actor it already carried,
// and a blank account marks nothing. No database.
func TestABorrowOfNoOwnerMarksNoAccount(t *testing.T) {
	caller := auth.ContextWithUserActor(context.Background(), "v1:identity:user:somebody-else")
	same := ownerContext(caller, "  ", "acme")
	if _, marked := auth.UnattendedAccountFromContext(same); marked {
		t.Fatal("a borrow of nobody marked the caller's own actor")
	}
	if ac, _ := auth.AccessFromContext(same); ac == nil || ac.UserId != "v1:identity:user:somebody-else" {
		t.Fatalf("a borrow of nobody changed the actor: %+v", ac)
	}
	if _, marked := auth.UnattendedAccountFromContext(ownerContext(context.Background(), "v1:identity:user:dev", "")); marked {
		t.Fatal("a blank account marked the borrow")
	}
	borrowed := ownerContext(caller, "v1:identity:user:dev", "v1:accounts:account:acme")
	if account, marked := auth.UnattendedAccountFromContext(borrowed); !marked || account != "acme" {
		t.Fatalf("the borrow is marked for the row's account, bare: %q %v", account, marked)
	}
	if ac, _ := auth.AccessFromContext(borrowed); ac == nil || ac.UserId != "v1:identity:user:dev" {
		t.Fatalf("the borrow's actor is the owner: %+v", ac)
	}
	if _, marked := auth.UnattendedAccountFromContext(auth.ContextWithUserActor(borrowed, "v1:identity:user:another")); marked {
		t.Fatal("the mark followed the context to another person")
	}
}

// TestThePipelinesBorrowIsOneFunction: every borrow of a person, every mark,
// and every fence of a run this package makes sits in store_dsl.go, so the
// account a borrow is marked for is decided in one function (ownerContext) and
// a run's write fence always carries its account (runWriteContext). It reads
// the code, not a line filter: a call written across two lines, or after a
// comment on its line, is still a call. No database.
func TestThePipelinesBorrowIsOneFunction(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	inStore := map[string]int{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			at := fset.Position(call.Pos())
			switch {
			case pkg != nil && pkg.Name == "auth" && (sel.Sel.Name == "ContextWithUserActor" || sel.Sel.Name == "ContextWithUnattendedAccount"):
				inStore[sel.Sel.Name]++
				if name != "store_dsl.go" {
					t.Errorf("%s:%d calls auth.%s; a borrow or a mark of this package is ownerContext's (store_dsl.go), which says why each caller passes the account it does",
						name, at.Line, sel.Sel.Name)
				}
			case sel.Sel.Name == "ContextWithRowVersionFence" && namesTheRunConcept(call.Args):
				inStore["fence"]++
				if name != "store_dsl.go" {
					t.Errorf("%s:%d fences a run with ContextWithRowVersionFence; fence with runWriteContext (store_dsl.go), which carries the run's account to UpdateRun's borrow",
						name, at.Line)
				}
			}
			return true
		})
	}
	// The negative control: a scan that saw nothing would pass forever.
	for _, want := range []string{"ContextWithUserActor", "ContextWithUnattendedAccount", "fence"} {
		if inStore[want] == 0 {
			t.Errorf("found no %s at all: the scan sees nothing", want)
		}
	}
}

// namesTheRunConcept reports a fence's concept argument naming a pipeline run:
// the RunConcept constant, or the literal it stands for.
func namesTheRunConcept(args []ast.Expr) bool {
	for _, arg := range args {
		switch v := arg.(type) {
		case *ast.Ident:
			if v.Name == "RunConcept" {
				return true
			}
		case *ast.BasicLit:
			if s, err := strconv.Unquote(v.Value); err == nil && s == RunConcept {
				return true
			}
		}
	}
	return false
}
