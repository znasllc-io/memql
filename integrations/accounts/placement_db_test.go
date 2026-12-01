package accounts

// placement_db_test.go -- the two placement builtins (placement.go) through a
// real engine over the embedded tree and a real Postgres, called as the panel
// calls them, `builtin <name>(...)` through MemQLEngine.Execute, so the
// capability, the builtins' declared arguments, the handlers' session check and
// the engine's placement are all on the path. One test needs no database: the
// order of the handlers' own check, against an engine that records what it was
// asked.
//
// A SCHEMA OF ITS OWN PER TEST, for approval_db_test.go's reason: the people in
// no account are read across the whole installation.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

// placementEngine is one engine over a schema of its own, with the tables a
// placement and the list read and write: the two row tables, the shared row
// schemas and liveness, the notice outbox and the day-one list.
func placementEngine(t *testing.T) (*memql.MemQLEngine, *bun.DB) {
	t.Helper()
	ctx := context.Background()
	reachable, err := dbtest.EnsureSchema(ctx)
	require.NoError(t, err)
	if !reachable {
		dbtest.Unreachable(t, "placement", dbtest.DSN(), sql.ErrConnDone)
	}
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("placement_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(ctx, `CREATE SCHEMA ?`, bun.Ident(schema))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), `DROP SCHEMA ? CASCADE`, bun.Ident(schema)) })
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()), pgdriver.WithConnParams(map[string]any{"search_path": schema}))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	for _, table := range []string{"MemoryNodes", "SecretMemoryNodes"} {
		_, err = db.ExecContext(ctx, `CREATE TABLE ? (LIKE public.? INCLUDING ALL)`, bun.Ident(table), bun.Ident(table))
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `SELECT public.create_hypertable(?::regclass, 'createdAt', chunk_time_interval=>interval '1 day')`, `"`+table+`"`)
		require.NoError(t, err)
	}
	for _, name := range []string{"20261013020000_shared_row_schemas.up.sql", "20261013050000_liveness.up.sql", "20261129050000_client_boundary.up.sql",
		"20261129060000_account_notice.up.sql", "20261129070000_account_required.up.sql"} {
		raw, err := os.ReadFile("../../component/database/memory-nodes/migrations/" + name)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, string(raw))
		require.NoError(t, err, name)
	}
	_, err = db.ExecContext(ctx, `UPDATE memory_schema_storage SET references_enabled=true`)
	require.NoError(t, err)

	_, err = memql.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	eng, err := memql.New(db)
	require.NoError(t, err)
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	require.NoError(t, eng.Init(memorynodes.DefaultRegistry()))
	inv := New(func() *bun.DB { return db }, memorynodes.List, false, nil)
	require.NoError(t, eng.RegisterIntegration(&Provider{Integration: inv, Exports: NewExports(inv, eng, nil), Moves: NewMoves(inv, eng, eng, nil),
		Approval: NewApproval(eng), Placement: NewPlacement(eng)}))
	return eng, db
}

// placementCatalog is the seeded ladder, in which the owner role alone holds
// the placement part. The list asks for an installed catalog
// (AccountlessPeople), so the compiled mirror, which answers when none is
// installed, does not do here.
type placementCatalog struct{}

func (placementCatalog) Rank(slug string) (int, bool) {
	rank, ok := map[string]int{"owner": 400, "developer": 300, "admin": 200, "user": 100, "writer": 100, "viewer": 50, "reader": 50}[slug]
	return rank, ok
}
func (placementCatalog) Name(slug string) string { return slug }
func (placementCatalog) Holds(slug, verb, resource string) bool {
	return verb == auth.VerbExecute && resource == "app:accounts/placement" && slug == "owner"
}
func (placementCatalog) Grants(string) []auth.VerbResource { return nil }
func (placementCatalog) Scope(string) string               { return "" }
func (c placementCatalog) Active(slug string) bool         { _, ok := c.Rank(slug); return ok }

// placementCall runs one builtin as the panel does and answers its rows in the
// order the handler gave them (PreserveOrder stamps them newest first).
func placementCall(ctx context.Context, eng *memql.MemQLEngine, name string, args map[string]any) ([]map[string]any, error) {
	call, err := parser.RenderCall(name, args)
	if err != nil {
		return nil, err
	}
	res, err := eng.Execute(ctx, "builtin "+call)
	if err != nil {
		return nil, err
	}
	byID, ok := res.OutputPayload().(map[string]memorynodes.MemoryNode)
	if !ok {
		if res.Bundle == nil || len(res.Bundle.GetNodes()) == 0 {
			return []map[string]any{}, nil
		}
		return nil, fmt.Errorf("%s answered %T, not rows", name, res.OutputPayload())
	}
	nodes := make([]memorynodes.MemoryNode, 0, len(byID))
	for _, n := range byID {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].CreatedAt.After(nodes[j].CreatedAt) })
	out := make([]map[string]any, 0, len(nodes))
	for _, n := range nodes {
		var p map[string]any
		if err := json.Unmarshal(n.Payload, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// placementFixtureRows is the cast both database tests share: the cluster's
// owner boss, whom the primary account names; dana, a client's person owning
// acme; dev and adm, primary staff; own2, a second person holding the owner
// role, whom the primary account does not name; and w, a writer in no account.
func placementFixtureRows(t *testing.T, db *bun.DB) *approvalRows {
	t.Helper()
	f := newApprovalRows(db)
	f.person(t, "boss", "Boss", "owner")
	f.account(t, primaryAccount, "Primary", "boss")
	f.person(t, "dana", "Dana", "viewer")
	f.account(t, "acme", "Acme", "dana")
	f.row(t, "v1:identity:groupMembership", "acct-acme-dana", map[string]any{
		"groupId": "v1:identity:group:acct-acme", "userId": "v1:identity:user:dana", "accountId": canonicalPrefix + "acme",
		"ownerUserId": "", "origin": "added", "status": "active", "addedBy": "boss",
	})
	f.person(t, "dev", "Dev", "developer")
	f.person(t, "adm", "Adm", "admin")
	f.person(t, "own2", "Own Two", "owner")
	f.person(t, "w", "Wren", "writer")
	return f
}

var placementBuiltins = map[string]map[string]any{
	"accountlessPeople": nil,
	"accountlessPlace":  {"userId": "w", "accountId": "acme", "role": "member"},
}

// Who may: the primary owner, in his own session. The part is seeded on the
// owner role alone, so a developer and an admin are refused by the engine
// before a handler runs; the handlers refuse every context that is not a
// person's own session; and the engine refuses an owner-role person the primary
// account does not name. Every refusal writes nothing.
func TestThePlacementBuiltinsNeedTheOwnersOwnSession(t *testing.T) {
	eng, db := placementEngine(t)
	placementFixtureRows(t, db)
	withCatalog(t, placementCatalog{})
	untouched := approvalWrites(t, db)

	for _, who := range []struct {
		id   string
		role auth.Role
	}{{"dev", auth.RoleDeveloper}, {"adm", auth.RoleAdmin}} {
		for name, args := range placementBuiltins {
			_, err := placementCall(approvalSession(who.id, who.role, nil), eng, name, args)
			require.Error(t, err, "%s answered a %s", name, who.role)
			require.Contains(t, err.Error(), memql.CodeCapabilityNotHeld, "%s refused a %s for another reason", name, who.role)
			require.Contains(t, err.Error(), "app:accounts/placement")
		}
	}

	operator := auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), map[string]any{"sub": auth.OperatorSubject, "role": "owner"}),
		&auth.AccessContext{UserId: auth.OperatorSubject, Role: auth.RoleOwner})
	for what, ctx := range map[string]context.Context{
		"a badge":                 approvalSession("boss", auth.RoleOwner, map[string]any{"class": auth.ForwardedClassBadge}),
		"an app":                  approvalSession("boss", auth.RoleOwner, map[string]any{"class": auth.ForwardedClassAppSession}),
		"inside a run":            common.ContextWithRun(approvalSession("boss", auth.RoleOwner, nil), common.RunContext{RunId: "v1:work:run:placement"}),
		"the operator credential": operator,
	} {
		for name, args := range placementBuiltins {
			_, err := placementCall(ctx, eng, name, args)
			require.Error(t, err, "%s answered the owner in %s", name, what)
			require.Contains(t, err.Error(), auth.PersonSessionRequired, "%s refused the owner in %s for another reason", name, what)
		}
	}

	for name, args := range placementBuiltins {
		_, err := placementCall(approvalSession("own2", auth.RoleOwner, nil), eng, name, args)
		require.Error(t, err, "%s answered an owner-role person the primary account does not name", name)
		require.Contains(t, err.Error(), "account_placement_refused: only the cluster's owner places people who are in no account")
	}
	require.Equal(t, untouched, approvalWrites(t, db), "a refused call wrote something")

	owner := approvalSession("boss", auth.RoleOwner, nil)
	people, err := placementCall(owner, eng, "accountlessPeople", nil)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"id": "w", "name": "Wren", "email": "w@example.test", "role": "writer", "listed": false}}, people)
	placed, err := placementCall(owner, eng, "accountlessPlace", map[string]any{"userId": "w", "accountId": "acme", "role": "member"})
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"placed": true}}, placed)
	require.NotEqual(t, untouched, approvalWrites(t, db), "the placement wrote nothing")
	people, err = placementCall(owner, eng, "accountlessPeople", nil)
	require.NoError(t, err)
	require.Empty(t, people, "the placed person is still listed")
}

// The list is one row per person, {id, name, email, role, listed}, in the order
// the owner reads them (by name, then by id), with listed true for whoever the
// day-one list recorded; a refusal of a placement reaches the caller in the
// engine's words.
func TestTheListBuiltinAnswersAsThePanelReadsIt(t *testing.T) {
	eng, db := placementEngine(t)
	f := placementFixtureRows(t, db)
	f.person(t, "zed", "Aaron", "viewer")
	f.person(t, "b-same", "Same", "writer")
	f.person(t, "a-same", "Same", "writer")
	_, err := db.ExecContext(context.Background(), `INSERT INTO account_required_list (user_id) VALUES ('w'), ('b-same')`)
	require.NoError(t, err)
	withCatalog(t, placementCatalog{})
	owner := approvalSession("boss", auth.RoleOwner, nil)

	people, err := placementCall(owner, eng, "accountlessPeople", nil)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"id": "zed", "name": "Aaron", "email": "zed@example.test", "role": "viewer", "listed": false},
		{"id": "a-same", "name": "Same", "email": "a-same@example.test", "role": "writer", "listed": false},
		{"id": "b-same", "name": "Same", "email": "b-same@example.test", "role": "writer", "listed": true},
		{"id": "w", "name": "Wren", "email": "w@example.test", "role": "writer", "listed": true},
	}, people)

	_, err = placementCall(owner, eng, "accountlessPlace", map[string]any{"userId": "zed", "accountId": "acme", "role": "owner"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "account_role_invalid: choose Developer, Admin, Member or Viewer")
	_, err = placementCall(owner, eng, "accountlessPlace", map[string]any{"userId": "dana", "accountId": "acme", "role": "viewer"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "account_placement_refused: this person is no longer waiting for an account")
}

// placementStub is an engine that records what it was asked.
type placementStub struct {
	listed int
	placed []string
}

func (s *placementStub) AccountlessPeopleToPlace(context.Context) ([]memql.AccountlessPerson, error) {
	s.listed++
	return []memql.AccountlessPerson{{ID: "w", Name: "Wren", Email: "w@example.test", Role: "writer", Listed: true}}, nil
}

func (s *placementStub) PlaceAccountlessPerson(_ context.Context, userID, accountID string, role auth.AccountRole) error {
	s.placed = append(s.placed, userID+" "+accountID+" "+string(role))
	return nil
}

// The handlers ask for a person's own session before anything is read, so a
// call that is not one never reaches the engine; one that is reaches it with
// the arguments as given. A node with no engine answers in words.
func TestThePlacementHandlersAskForAPersonsOwnSessionFirst(t *testing.T) {
	stub := &placementStub{}
	p := NewPlacement(stub)
	args := map[string]any{"userId": "w", "accountId": "acme", "role": "admin"}
	for what, ctx := range map[string]context.Context{
		"no actor":  context.Background(),
		"a badge":   approvalSession("boss", auth.RoleOwner, map[string]any{"class": auth.ForwardedClassBadge}),
		"a borrow":  auth.ContextWithUserActor(context.Background(), "boss"),
		"an app":    approvalSession("boss", auth.RoleOwner, map[string]any{"class": auth.ForwardedClassAppSession}),
		"a run":     common.ContextWithRun(approvalSession("boss", auth.RoleOwner, nil), common.RunContext{RunId: "v1:work:run:stub"}),
		"no claims": auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "v1:identity:user:boss", Role: auth.RoleOwner}),
	} {
		_, err := p.handleAccountlessPeople(ctx, nil, 0)
		require.Error(t, err, what)
		require.Contains(t, err.Error(), auth.PersonSessionRequired, what)
		_, err = p.handleAccountlessPlace(ctx, args, 0)
		require.Error(t, err, what)
		require.Contains(t, err.Error(), auth.PersonSessionRequired, what)
	}
	require.Zero(t, stub.listed, "the list was read for a call that is not a person's own session")
	require.Empty(t, stub.placed, "a placement was asked for a call that is not a person's own session")

	owner := approvalSession("boss", auth.RoleOwner, nil)
	rows, err := p.handleAccountlessPeople(owner, nil, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	var person map[string]any
	require.NoError(t, json.Unmarshal(rows[0].Payload, &person))
	require.Equal(t, map[string]any{"id": "w", "name": "Wren", "email": "w@example.test", "role": "writer", "listed": true}, person)
	rows, err = p.handleAccountlessPlace(owner, args, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.JSONEq(t, `{"placed": true}`, string(rows[0].Payload))
	require.Equal(t, []string{"w acme admin"}, stub.placed)

	for _, missing := range []*Placement{nil, NewPlacement(nil)} {
		_, err := missing.handleAccountlessPeople(owner, nil, 0)
		require.ErrorContains(t, err, "account_placement_unavailable")
		_, err = missing.handleAccountlessPlace(owner, args, 0)
		require.ErrorContains(t, err, "account_placement_unavailable")
	}
}

// The registered accounts plug-in builds the placement half over the engine it
// was handed and offers both calls with a handler. Without the half wired the
// names still register (placementCapabilities is nil-safe), so every call
// would answer that the node has no engine, and only this test would notice.
func TestThePlugInOffersThePlacementCalls(t *testing.T) {
	eng, err := memql.New(nil, (&component.Component{}).WithLoggerWriter(io.Discard))
	require.NoError(t, err)
	var factory memql.PluginFactory
	for _, registration := range memql.RegisteredPlugins() {
		if registration.Name == IntegrationName {
			factory = registration.Factory
		}
	}
	require.NotNil(t, factory, "the accounts plug-in is not registered")
	built, err := factory(memql.PluginContext{Engine: eng, BunDB: func() *bun.DB { return nil }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	provider, ok := built.(*Provider)
	require.True(t, ok)
	require.NotNil(t, provider.Placement)
	require.Same(t, eng, provider.Placement.placementEngine, "the calls place through the engine the plug-in was handed")

	offered := map[string]bool{}
	for _, capability := range provider.Capabilities() {
		if capability.Name == "accountlessPeople" || capability.Name == "accountlessPlace" {
			offered[capability.Name] = capability.Handler != nil
		}
	}
	require.Equal(t, map[string]bool{"accountlessPeople": true, "accountlessPlace": true}, offered)
}
