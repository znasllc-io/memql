package worktrace

// Who may read a run's trace, against a real database (client approval
// design, step 1, Task B2). The trace reads a run's history ungated, so the
// run's own newest row decides whether the caller may read it at all
// (reader.go, runVisible): the run's composite owner tier and the client
// boundary, through PluginContext.AdmitSourceRow, as every engine read of the
// run is decided.
//
// The cast, all under one run's prefix:
//
//	member    viewer, owns the run, recorded under client account C
//	cowner    owner (a cluster owner), placed in C as a Viewer by an approved membership
//	own2      owner, in no client account
//	stranger  viewer, in another client account, D
//	c-owner   viewer, the owner of C and of D

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

type traceFixture struct {
	t      *testing.T
	db     *bun.DB
	e      *memql.MemQLEngine
	prefix string
}

// newTraceFixture is one engine over the test database with the workTrace
// integration registered as the plug-in factory builds it, and nothing seeded.
func newTraceFixture(t *testing.T) *traceFixture {
	t.Helper()
	available, err := dbtest.EnsureSchema(context.Background())
	require.NoError(t, err)
	if !available {
		dbtest.Unreachable(t, "work trace", dbtest.DSN(), nil)
		return nil
	}
	_, err = memql.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	e, err := memql.New(db)
	require.NoError(t, err)
	e.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, e.Init(memorynodes.DefaultRegistry()))
	integ := New(e.Logger)
	integ.SetDBGetter(func() *bun.DB { return db })
	integ.SetRowAdmission(memql.AdmitSourceRow)
	require.NoError(t, e.RegisterIntegration(integ))
	return &traceFixture{t: t, db: db, e: e, prefix: fmt.Sprintf("trace%d", time.Now().UnixNano())}
}

func (x *traceFixture) id(name string) string { return x.prefix + "-" + name }

// insert writes one row version directly, at an explicit time, and removes
// every version at the id when the test ends.
func (x *traceFixture) insert(concept, id string, at time.Time, payload map[string]any) {
	x.t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(x.t, err)
	row := memorynodes.MemoryNode{ID: id, Concept: concept, Type: memorynodes.NodeTypeObject, CreatedAt: at.UTC().Truncate(time.Microsecond),
		CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`), Payload: raw, Metadata: json.RawMessage(`{}`), Provenance: json.RawMessage(`{}`)}
	_, err = x.db.NewInsert().Model(&row).Exec(context.Background())
	require.NoError(x.t, err)
	x.e.InvalidateCacheForConcept(concept)
	x.t.Cleanup(func() {
		_, _ = x.db.NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where("concept = ?", concept).Where("id = ?", id).Exec(context.Background())
		x.e.InvalidateCacheForConcept(concept)
	})
}

func (x *traceFixture) person(name string, role auth.Role) {
	x.insert("v1:identity:user", "v1:identity:user:"+x.id(name), time.Now(), map[string]any{
		"displayName": name, "primaryEmail": x.id(name) + "@example.test", "role": string(role), "active": true,
	})
}

// clientAccount writes an active client account owned by owner and its own
// group, acct-<account>, whose approved memberships are what place a person.
func (x *traceFixture) clientAccount(name, owner string) string {
	account := x.id(name)
	x.insert("v1:accounts:account", "v1:accounts:account:"+account, time.Now(), map[string]any{
		"ownerUserId": x.id(owner), "name": name, "status": "active", "domainStatus": "unverified", "allowedApps": []string{"app:users"},
	})
	x.insert("v1:identity:group", "v1:identity:group:acct-"+account, time.Now(), map[string]any{
		"ownerUserId": "", "name": name, "kind": "account", "status": "active", "accountId": "v1:accounts:account:" + account,
	})
	return account
}

// place gives person a place in account, approved by the account's owner.
func (x *traceFixture) place(account, person, owner string) {
	x.insert("v1:identity:groupMembership", "v1:identity:groupMembership:acct-"+account+"-"+x.id(person), time.Now(), map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + x.id(person), "accountId": "v1:accounts:account:" + account,
		"ownerUserId": "", "origin": "added", "status": "active", "organizationRole": "viewer",
		"addedBy": x.id(owner), "clientApprovedBy": x.id(owner),
	})
}

// ownSession is a person's own signed-in session the way the stream builds
// one: the actor auth.IdentityResolver resolves from their sign-in, here from
// a stub row holding role.
func (x *traceFixture) ownSession(name string, role auth.Role) context.Context {
	x.t.Helper()
	claims := map[string]any{"sub": "v1:identity:user:" + x.id(name)}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": string(role)}, nil
	}), nil)
	ac, err := resolver.LoadFromClaims(context.Background(), claims)
	require.NoError(x.t, err)
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, ac)
}

// trace is the one row workTrace answers ctx's caller for runID, as decoded
// from the reply.
func (x *traceFixture) trace(ctx context.Context, runID string) tracePayload {
	x.t.Helper()
	res, err := x.e.Execute(ctx, "builtin workTrace(runId: "+langparser.QuoteString(runID)+")")
	require.NoError(x.t, err)
	rows := memql.MaterializeRows(res)
	require.Len(x.t, rows, 1, "workTrace answers one row whatever it found")
	raw, err := json.Marshal(rows[0])
	require.NoError(x.t, err)
	var out tracePayload
	require.NoError(x.t, json.Unmarshal(raw, &out))
	return out
}

// unknownAnswer is what workTrace answers for runID when no run is found.
func unknownAnswer(t *testing.T, runID string) tracePayload {
	t.Helper()
	node, err := buildTraceNode(runID, AssembleTrace(runID, nil))
	require.NoError(t, err)
	var out tracePayload
	require.NoError(t, json.Unmarshal(node.Payload, &out))
	return out
}

func TestATraceIsReadOnlyByWhoeverMayReadTheRun(t *testing.T) {
	x := newTraceFixture(t)
	if x == nil {
		return
	}
	x.person("member", auth.RoleReader)
	x.person("cowner", auth.RoleOwner)
	x.person("own2", auth.RoleOwner)
	x.person("stranger", auth.RoleReader)
	x.person("c-owner", auth.RoleReader)
	c := x.clientAccount("c", "c-owner")
	d := x.clientAccount("d", "c-owner")
	x.place(c, "cowner", "c-owner")
	x.place(d, "stranger", "c-owner")

	// The run, done by member in C: two versions, one step, one observation.
	runID := "v1:work:run:" + x.id("run")
	owner := "v1:identity:user:" + x.id("member")
	base := time.Now().Add(-time.Minute)
	x.insert(memorynodes.ConceptWorkRun, runID, base, map[string]any{
		"ownerUserId": owner, "accountId": c, "status": "running", "automationName": "Research the market",
	})
	x.insert(memorynodes.ConceptWorkRun, runID, base.Add(3*time.Second), map[string]any{
		"ownerUserId": owner, "accountId": c, "status": RunStatusSucceeded, "automationName": "Research the market",
	})
	stepID := "v1:work:step:" + x.id("step")
	x.insert(memorynodes.ConceptWorkStep, stepID, base.Add(time.Second), map[string]any{
		"ownerUserId": owner, "accountId": c, "runId": runID, "status": "succeeded", "key": "research",
	})
	x.insert(memorynodes.ConceptWorkObservation, "v1:work:observation:"+x.id("obs"), base.Add(2*time.Second), map[string]any{
		"ownerUserId": owner, "accountId": c, "runId": runID, "stepId": stepID, "kind": "note", "content": "found three sources",
	})

	whole := func(who string, got tracePayload) {
		t.Helper()
		require.Equal(t, runID, got.RunID, who)
		require.True(t, got.Complete, "%s reads the run to its end", who)
		require.Equal(t, 1, got.StepCount, "%s reads its step", who)
		require.Contains(t, got.Timeline, "found three sources", "%s reads its observation", who)
	}
	whole("the run's owner", x.trace(x.ownSession("member", auth.RoleReader), runID))
	whole("the cluster acting for itself", x.trace(auth.ContextWithSystemActor(context.Background(), "work-trace-test"), runID))

	// Refused, and answered exactly as an id that names no run is.
	notFound := unknownAnswer(t, runID)
	require.Equal(t, notFound, x.trace(x.ownSession("cowner", auth.RoleOwner), runID),
		"a cluster owner the run's client account placed reads no trace of a member's run either: inside the account the "+
			"cluster-owner arm does not apply to him, and a run is its owner's to a client's own Viewer (client approval, final fix wave)")
	require.Equal(t, notFound, x.trace(x.ownSession("own2", auth.RoleOwner), runID),
		"a cluster owner outside the run's client account reads no trace of it, and is told nothing the unknown id is not")
	require.Equal(t, notFound, x.trace(x.ownSession("stranger", auth.RoleReader), runID),
		"a member of another client account reads no trace of it")
	unknown := "v1:work:run:" + x.id("nothing")
	require.Equal(t, unknownAnswer(t, unknown), x.trace(x.ownSession("cowner", auth.RoleOwner), unknown),
		"the unknown id's own answer, which the refusals above match")

	// A run recorded under the primary account is a cluster owner's to read, as
	// before: the cluster-owner arm still applies there.
	selfRun := "v1:work:run:" + x.id("self-run")
	x.insert(memorynodes.ConceptWorkRun, selfRun, base, map[string]any{
		"ownerUserId": owner, "accountId": "self", "status": RunStatusSucceeded, "automationName": "Primary work",
	})
	got := x.trace(x.ownSession("own2", auth.RoleOwner), selfRun)
	require.Equal(t, selfRun, got.RunID, "a cluster owner reads the trace of a run of the primary account")
	require.True(t, got.Complete, "to its end")
}
