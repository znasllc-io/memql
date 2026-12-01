package accounts

// approval_db_test.go -- the two client approval builtins through a real engine
// over the embedded tree and a real Postgres (approval.go). Each call is made as
// the panel makes it, `builtin <name>(...)` through MemQLEngine.Execute, so the
// capability, the builtin's declared arguments, the handler's own two checks
// and the engine's pass are all on the path.
//
// A SCHEMA OF ITS OWN PER TEST, unlike the package's other database tests. The
// pass reads every account, person and membership of the installation and
// records the installation as done, so over the rows this package's other
// tests share it would place people in their fixtures and leave the shared
// database marked done for every later test.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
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
)

// approvalEngine is one engine over a schema of its own, with the tables the
// pass and the writes it makes need: the two row tables, the shared row
// schemas and liveness the engine's appends consult, and the pass's own state
// and notice tables.
func approvalEngine(t *testing.T) (*memql.MemQLEngine, *bun.DB) {
	t.Helper()
	ctx := context.Background()
	reachable, err := dbtest.EnsureSchema(ctx)
	require.NoError(t, err)
	if !reachable {
		dbtest.Unreachable(t, "client approval", dbtest.DSN(), sql.ErrConnDone)
	}
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("client_approval_%d", time.Now().UnixNano())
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
	for _, name := range []string{"20261013020000_shared_row_schemas.up.sql", "20261013050000_liveness.up.sql", "20261129050000_client_boundary.up.sql"} {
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
	require.NoError(t, eng.RegisterIntegration(&Provider{Integration: inv, Exports: NewExports(inv, eng, nil), Moves: NewMoves(inv, eng, eng, nil), Approval: NewApproval(eng)}))
	return eng, db
}

// approvalRows writes rows directly, as each test states them: no engine or
// store rule runs, so a fixture can hold what only an older engine could have
// written (a membership nobody in the account approved).
type approvalRows struct {
	db    *bun.DB
	clock time.Time
}

func newApprovalRows(db *bun.DB) *approvalRows {
	return &approvalRows{db: db, clock: time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)}
}

func (f *approvalRows) row(t *testing.T, concept, id string, payload map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	f.clock = f.clock.Add(time.Millisecond)
	_, err = f.db.DB.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload) VALUES ($1, $2, 'approval-test', $3, 'object', '{}', $4)`,
		concept+":"+id, f.clock, concept, string(encoded))
	require.NoError(t, err)
}

// person is a user row: name as the display name, <id>@example.test the email.
func (f *approvalRows) person(t *testing.T, id, name, role string) {
	t.Helper()
	f.row(t, "v1:identity:user", id, map[string]any{"displayName": name, "primaryEmail": id + "@example.test", "role": role, "active": true})
}

// account is an account row naming owner ("" names nobody) and, for a client
// account, the account's own group.
func (f *approvalRows) account(t *testing.T, id, name, owner string) {
	t.Helper()
	p := map[string]any{"name": name, "status": "active", "domainStatus": "unverified"}
	if owner != "" {
		p["ownerUserId"] = "v1:identity:user:" + owner
	}
	f.row(t, accountConcept, id, p)
	if id != primaryAccount {
		f.row(t, "v1:identity:group", "acct-"+id, map[string]any{"name": name, "ownerUserId": "", "kind": "account", "accountId": canonicalPrefix + id, "status": "active"})
	}
}

// unapprovedPlace is an active membership of the account's own group that
// somebody outside the account wrote: it does not count until the pass runs.
func (f *approvalRows) unapprovedPlace(t *testing.T, account, user, role string) {
	t.Helper()
	f.row(t, "v1:identity:groupMembership", "acct-"+account+"-"+user, map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + user, "accountId": canonicalPrefix + account,
		"ownerUserId": "", "origin": "added", "status": "active", "addedBy": "boss", "organizationRole": role,
	})
}

// site is a site built by owner and recorded under account.
func (f *approvalRows) site(t *testing.T, id, owner, account string) {
	t.Helper()
	f.row(t, "v1:platform:site", id, map[string]any{
		"ownerUserId": owner, "accountId": account, "title": id, "hostname": id + ".example.test",
		"status": "live", "kind": "spa", "bundleRef": "blob://sites/" + id + "/v1/",
	})
}

// approvalSession is a person's own signed-in session as the stream resolves
// it, the verified claims and the access context naming the same person; claims
// adds to the claims (a credential class).
func approvalSession(id string, role auth.Role, claims map[string]any) context.Context {
	all := map[string]any{"sub": "v1:identity:user:" + id, "role": string(role)}
	for k, v := range claims {
		all[k] = v
	}
	ctx := auth.ContextWithClaims(context.Background(), all)
	return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: "v1:identity:user:" + id, Role: role})
}

// approvalCall runs one builtin as the panel does and answers its one row.
func approvalCall(ctx context.Context, eng *memql.MemQLEngine, name string, args map[string]any) (map[string]any, error) {
	call, err := parser.RenderCall(name, args)
	if err != nil {
		return nil, err
	}
	res, err := eng.Execute(ctx, "builtin "+call)
	if err != nil {
		return nil, err
	}
	byID, ok := res.OutputPayload().(map[string]memorynodes.MemoryNode)
	if !ok || len(byID) != 1 {
		return nil, fmt.Errorf("%s answered %T with %d rows, not one row", name, res.OutputPayload(), len(byID))
	}
	for _, n := range byID {
		var p map[string]any
		if err := json.Unmarshal(n.Payload, &p); err != nil {
			return nil, err
		}
		return p, nil
	}
	return nil, nil
}

func approvalMust(t *testing.T, ctx context.Context, eng *memql.MemQLEngine, name string, args map[string]any) map[string]any {
	t.Helper()
	answer, err := approvalCall(ctx, eng, name, args)
	require.NoError(t, err, name)
	return answer
}

// approvalWrites is evidence that nothing was written: every row version and
// the completion record.
func approvalWrites(t *testing.T, db *bun.DB) string {
	t.Helper()
	var versions int
	var completed sql.NullTime
	require.NoError(t, db.DB.QueryRowContext(context.Background(), `SELECT count(*) FROM "MemoryNodes"`).Scan(&versions))
	require.NoError(t, db.DB.QueryRowContext(context.Background(), `SELECT pass_completed_at FROM client_boundary_state`).Scan(&completed))
	return fmt.Sprintf("%d versions, completed %v", versions, completed.Valid)
}

// approvalCatalog is the seeded ladder plus "approver", a role somebody authored
// and gave the approval part. Only owner and approver hold the part here, which
// is all a call of the two builtins asks the catalog.
type approvalCatalog struct{}

func (approvalCatalog) Rank(slug string) (int, bool) {
	rank, ok := map[string]int{"owner": 400, "developer": 300, "approver": 250, "admin": 200, "user": 100, "writer": 100, "viewer": 50, "reader": 50}[slug]
	return rank, ok
}
func (approvalCatalog) Name(slug string) string { return slug }
func (approvalCatalog) Holds(slug, verb, resource string) bool {
	return verb == auth.VerbExecute && resource == approvalPart && (slug == "owner" || slug == "approver")
}
func (approvalCatalog) Grants(string) []auth.VerbResource { return nil }
func (approvalCatalog) Scope(string) string               { return "" }
func (c approvalCatalog) Active(slug string) bool         { _, ok := c.Rank(slug); return ok }

// withCatalog installs cat as the process's role catalog for the rest of the
// test (nil: the compiled mirror of the seeds answers) and puts back whatever
// was installed before.
func withCatalog(t *testing.T, cat auth.CapabilityCatalog) {
	t.Helper()
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(cat)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })
}

var approvalBuiltins = map[string]map[string]any{
	"clientApprovalPreview": nil,
	"clientApprovalRun":     {"confirm": "run"},
}

// Who may: the owner, in their own session, and nobody else. The part is
// seeded on the owner role alone, so a developer and an admin are refused by
// the engine before a handler runs; the handlers refuse every context that is
// not a person's own session, and a stored role that is not owner, whatever
// the context's role says. A run with any confirm but the word run does
// nothing. Every refusal writes nothing.
func TestOnlyTheClusterOwnerPreviewsAndRunsClientApproval(t *testing.T) {
	eng, db := approvalEngine(t)
	f := newApprovalRows(db)
	f.person(t, "boss", "Boss", "owner")
	f.account(t, primaryAccount, "Primary", "boss")
	f.person(t, "dana", "Dana", "viewer")
	f.account(t, "acme", "Acme", "dana")
	f.person(t, "dev", "Dev", "developer")
	f.person(t, "adm", "Adm", "admin")
	f.person(t, "approver", "Approver", "approver")
	f.person(t, "demoted", "Demoted", "developer")
	f.site(t, "approval-site", "dev", "acme")
	withCatalog(t, nil)
	untouched := approvalWrites(t, db)

	// Below the part: refused by the engine, naming it.
	for _, who := range []struct {
		id   string
		role auth.Role
	}{{"dev", auth.RoleDeveloper}, {"adm", auth.RoleAdmin}} {
		for name, args := range approvalBuiltins {
			_, err := approvalCall(approvalSession(who.id, who.role, nil), eng, name, args)
			require.Error(t, err, "%s answered a %s", name, who.role)
			require.Contains(t, err.Error(), memql.CodeCapabilityNotHeld, "%s refused a %s for another reason", name, who.role)
			require.Contains(t, err.Error(), approvalPart)
		}
	}

	// The owner, but not in their own session: under a badge, in an app
	// session and inside a run.
	for what, ctx := range map[string]context.Context{
		"a badge":      approvalSession("boss", auth.RoleOwner, map[string]any{"class": auth.ForwardedClassBadge}),
		"an app":       approvalSession("boss", auth.RoleOwner, map[string]any{"class": auth.ForwardedClassAppSession}),
		"inside a run": common.ContextWithRun(approvalSession("boss", auth.RoleOwner, nil), common.RunContext{RunId: "v1:work:run:approval"}),
	} {
		for name, args := range approvalBuiltins {
			_, err := approvalCall(ctx, eng, name, args)
			require.Error(t, err, "%s answered the owner in %s", name, what)
			require.Contains(t, err.Error(), auth.PersonSessionRequired, "%s refused the owner in %s for another reason", name, what)
		}
	}

	// A role somebody authored and gave the part passes the engine's wall and
	// is refused by the handler, which reads the stored role.
	withCatalog(t, approvalCatalog{})
	for name, args := range approvalBuiltins {
		_, err := approvalCall(approvalSession("approver", "approver", nil), eng, name, args)
		require.Error(t, err, "%s answered a custom role given the part", name)
		require.Contains(t, err.Error(), codeClientApprovalOwnerOnly)
	}
	withCatalog(t, nil)
	// So is a session whose role still says owner for a person since demoted.
	for name, args := range approvalBuiltins {
		_, err := approvalCall(approvalSession("demoted", auth.RoleOwner, nil), eng, name, args)
		require.Error(t, err, "%s answered a demoted owner's stale session", name)
		require.Contains(t, err.Error(), codeClientApprovalOwnerOnly)
	}
	require.Equal(t, untouched, approvalWrites(t, db), "a refused call wrote something")

	// The owner's own session. A run must be confirmed with the word run.
	owner := approvalSession("boss", auth.RoleOwner, nil)
	preview := approvalMust(t, owner, eng, "clientApprovalPreview", nil)
	require.Equal(t, false, preview["done"])
	require.Len(t, preview["accounts"], 1, "the preview places dev in acme: %v", preview)
	for _, confirm := range []string{"yes", "RUN", " run", "run run"} {
		_, err := approvalCall(owner, eng, "clientApprovalRun", map[string]any{"confirm": confirm})
		require.Error(t, err, "confirm %q ran client approval", confirm)
		require.Contains(t, err.Error(), codeClientApprovalUnconfirmed)
	}
	_, err := approvalCall(owner, eng, "clientApprovalRun", nil)
	require.Error(t, err, "a run with no confirm ran client approval")
	require.Equal(t, untouched, approvalWrites(t, db), "an unconfirmed run wrote something")

	run := approvalMust(t, owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Equal(t, preview, run, "the run answers what the preview showed")
	require.NotEqual(t, untouched, approvalWrites(t, db), "the run wrote nothing")
}

// The answer is the engine's plan in the panel's words: every key present
// whatever the plan holds, a person as {id, name, email}, a place with its role,
// an owner change as two people or two nulls, and the time once done.
func TestTheBuiltinsAnswerThePlanAsThePanelReadsIt(t *testing.T) {
	eng, db := approvalEngine(t)
	f := newApprovalRows(db)
	f.person(t, "boss", "Boss", "owner")
	f.account(t, primaryAccount, "Primary", "boss")
	f.person(t, "dana", "Dana", "viewer")
	f.account(t, "acme", "Acme", "dana")
	f.person(t, "dev", "Dev", "developer")
	f.person(t, "dev2", "Dev Two", "developer")
	f.person(t, "dev3", "Dev Three", "developer")
	f.person(t, "adm", "Adm", "admin")
	f.site(t, "panel-site", "dev", "acme")
	f.unapprovedPlace(t, "acme", "dev2", "viewer")
	f.account(t, "built", "Built", "dev3")
	withCatalog(t, nil)
	owner := approvalSession("boss", auth.RoleOwner, nil)
	person := func(id, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "email": id + "@example.test"}
	}

	preview := approvalMust(t, owner, eng, "clientApprovalPreview", nil)
	require.Equal(t, map[string]any{
		"kind": "clientApproval", "done": false, "completedAt": "", "blocked": "",
		"accounts": []any{
			map[string]any{
				"accountId": "acme", "name": "Acme", "ownerFrom": nil, "ownerTo": nil,
				"counted": []any{map[string]any{"id": "dev2", "name": "Dev Two", "email": "dev2@example.test", "role": "viewer"}},
				"placed":  []any{person("dev", "Dev")},
				"told":    person("dana", "Dana"),
			},
			map[string]any{
				"accountId": "built", "name": "Built", "ownerFrom": person("dev3", "Dev Three"), "ownerTo": person("boss", "Boss"),
				"counted": []any{}, "placed": []any{}, "told": nil,
			},
		},
		"inNoAccount": []any{person("adm", "Adm")},
	}, preview)

	run := approvalMust(t, owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Equal(t, preview, run)

	done := approvalMust(t, owner, eng, "clientApprovalPreview", nil)
	require.Equal(t, true, done["done"])
	completedAt, err := time.Parse(time.RFC3339Nano, fmt.Sprint(done["completedAt"]))
	require.NoError(t, err, "completedAt is the time the run was made")
	require.WithinDuration(t, time.Now(), completedAt, time.Minute)
	require.Equal(t, "", done["blocked"])
	require.Equal(t, []any{}, done["accounts"])
	require.Equal(t, []any{person("adm", "Adm")}, done["inNoAccount"], "as it stands after the run")

	again := approvalMust(t, owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Equal(t, true, again["done"])
	require.Equal(t, done["completedAt"], again["completedAt"])
	require.Equal(t, []any{}, again["accounts"])
}

// A run while another node holds the pass's lock did nothing, and says so in
// words: answered as a plan, its empty plan would read as "nothing needed to
// change". The lock is held here from a second connection, as a replica that
// is running the pass holds it.
func TestARunWhileAnotherNodeRunsItIsRefusedInWords(t *testing.T) {
	eng, db := approvalEngine(t)
	f := newApprovalRows(db)
	f.person(t, "boss", "Boss", "owner")
	f.account(t, primaryAccount, "Primary", "boss")
	f.person(t, "dana", "Dana", "viewer")
	f.account(t, "acme", "Acme", "dana")
	f.person(t, "dev", "Dev", "developer")
	f.site(t, "busy-site", "dev", "acme")
	withCatalog(t, nil)
	owner := approvalSession("boss", auth.RoleOwner, nil)
	untouched := approvalWrites(t, db)

	held, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	released := false
	t.Cleanup(func() {
		if !released {
			_ = held.Rollback()
		}
	})
	_, err = held.ExecContext(context.Background(), `SELECT pg_advisory_xact_lock(1297173610, 1)`)
	require.NoError(t, err)

	_, err = approvalCall(owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Error(t, err, "a run answered while another node held the pass")
	require.Contains(t, err.Error(), codeClientApprovalBusy)
	require.Equal(t, untouched, approvalWrites(t, db), "a busy run wrote something")

	require.NoError(t, held.Rollback())
	released = true
	run := approvalMust(t, owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Len(t, run["accounts"], 1, "once the other node is done, the run is made: %v", run)
}

// approvalAudits is the payloads of the audit events client approval wrote,
// oldest first.
func approvalAudits(t *testing.T, db *bun.DB) []map[string]any {
	t.Helper()
	rows, err := db.DB.QueryContext(context.Background(),
		`SELECT payload FROM "MemoryNodes" WHERE concept = 'v1:identity:auditEvent' AND payload->>'action' = 'client_approval_run' ORDER BY "createdAt"`)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var p map[string]any
		require.NoError(t, json.Unmarshal(raw, &p))
		out = append(out, p)
	}
	require.NoError(t, rows.Err())
	return out
}

// WHO RAN IT (Task FX1, Task B11's concern 7). A run made from Accounts is
// recorded once in the security log, naming the cluster owner who made it and
// what it changed in counts. A call refused for who made it, an unconfirmed
// run, a run another node was making, the preview and a run after the run
// record nothing.
func TestARunOfClientApprovalIsAuditedOnce(t *testing.T) {
	eng, db := approvalEngine(t)
	f := newApprovalRows(db)
	f.person(t, "boss", "Boss", "owner")
	f.account(t, primaryAccount, "Primary", "boss")
	f.person(t, "dana", "Dana", "viewer")
	f.account(t, "acme", "Acme", "dana")
	f.person(t, "dev", "Dev", "developer")
	f.site(t, "audit-site", "dev", "acme")
	withCatalog(t, nil)
	owner := approvalSession("boss", auth.RoleOwner, nil)

	_, err := approvalCall(approvalSession("dev", auth.RoleDeveloper, nil), eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Error(t, err, "a developer ran client approval")
	_, err = approvalCall(owner, eng, "clientApprovalRun", map[string]any{"confirm": "yes"})
	require.ErrorContains(t, err, codeClientApprovalUnconfirmed)
	approvalMust(t, owner, eng, "clientApprovalPreview", nil)
	held, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	_, err = held.ExecContext(context.Background(), `SELECT pg_advisory_xact_lock(1297173610, 1)`)
	require.NoError(t, err)
	_, err = approvalCall(owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.ErrorContains(t, err, codeClientApprovalBusy)
	require.NoError(t, held.Rollback())
	require.Empty(t, approvalAudits(t, db), "a call that ran nothing was recorded as a run")

	approvalMust(t, owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	audits := approvalAudits(t, db)
	require.Len(t, audits, 1)
	audit := audits[0]
	require.Equal(t, "admin", audit["category"])
	require.Equal(t, "v1:identity:user:boss", audit["actorUserId"])
	require.Equal(t, "boss@example.test", audit["actorEmail"])
	require.Equal(t, "owner", audit["actorRole"])
	require.Equal(t, "account", audit["targetType"])
	require.Equal(t, primaryAccount, audit["targetId"])
	require.Equal(t, "success", audit["outcome"])
	require.Equal(t, map[string]any{
		"primaryOwnerNamed": false, "accountsMovedToThePrimaryOwner": float64(0),
		"membershipsMadeToCount": float64(0), "peoplePlaced": float64(1), "noticesWritten": float64(1),
	}, audit["detail"])

	again := approvalMust(t, owner, eng, "clientApprovalRun", map[string]any{"confirm": "run"})
	require.Equal(t, true, again["done"])
	require.Len(t, approvalAudits(t, db), 1, "a run after the run was recorded")
}
