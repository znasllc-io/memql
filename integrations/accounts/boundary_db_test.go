package accounts

// boundary_db_test.go -- whose account a bulk tool may open (client approval,
// Task B5; boundary.go). Every handler handed an account asks the engine's
// rule (memql.MemQLEngine.AccountBulkAccess) before it reads anything, every
// handler handed an export resolves it through visibleExport, the totals leave
// out what the caller cannot open, and the move judges each row's own account.
// component/memql/account_move_boundary_db_test.go holds the rule itself and
// the move's second ask under the authority lock.
//
// THE CAST, on the package's real tables, every row the test's own:
//   - owner: an owner-role person in no account;
//   - dev: a developer the account placed as its Developer;
//   - viewerStaff: an owner-role person the account placed as a Viewer;
//   - clientAdmin: the client's own person at Admin;
//   - acmeOwner: the client's own person who owns the account.
//
// The account is made with dbtest.SeedClientAccount. Every person has an active
// user row, because who is in an account is read from rows and a person with
// no row is in nothing. The client's own people hold no part of the Accounts
// app by their cluster role, so the engine would refuse them before a handler
// ran; the handlers are called directly here, which is what a grant of the
// part would let them reach.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

type bulkCast struct {
	s, acme                                         string
	owner, dev, viewerStaff, clientAdmin, acmeOwner string
}

func bareUser(id string) string { return strings.TrimPrefix(id, userPrefix) }

func newBulkCast(t *testing.T, db *bun.DB) bulkCast {
	t.Helper()
	s := strings.ToLower(fmt.Sprintf("%x", time.Now().UnixNano()))
	user := func(name string) string { return userPrefix + "b5" + name + "-" + s }
	c := bulkCast{s: s, acme: "b5acme-" + s,
		owner: user("owner"), dev: user("dev"), viewerStaff: user("vstaff"), clientAdmin: user("cadmin"), acmeOwner: user("cowner")}
	for id, role := range map[string]string{c.owner: "owner", c.dev: "developer", c.viewerStaff: "owner", c.clientAdmin: "viewer", c.acmeOwner: "viewer"} {
		seedPerson(t, db, id, role)
	}
	dbtest.SeedClientAccount(t, db.DB, c.acme, "Acme "+s, bareUser(c.acmeOwner))
	approver := bareUser(c.acmeOwner)
	seedPlace(t, db, c.acme, c.dev, "developer", approver)
	seedPlace(t, db, c.acme, c.viewerStaff, "viewer", approver)
	seedPlace(t, db, c.acme, c.clientAdmin, "admin", approver)
	return c
}

// seedPerson writes an active user row and removes it when the test ends.
func seedPerson(t *testing.T, db *bun.DB, id, role string) {
	t.Helper()
	seedFixtureRow(t, db, userConcept, id, map[string]any{
		"displayName": bareUser(id), "primaryEmail": bareUser(id) + "@example.test", "role": role, "active": true,
	})
}

// seedPlace writes user's active membership of account's own group at role,
// approved by approvedBy, the way placeStaff does in component/memql.
func seedPlace(t *testing.T, db *bun.DB, account, user, role, approvedBy string) {
	t.Helper()
	seedFixtureRow(t, db, "v1:identity:groupMembership", "v1:identity:groupMembership:acct-"+account+"-"+bareUser(user), map[string]any{
		"ownerUserId": "", "accountId": canonicalPrefix + account, "groupId": "v1:identity:group:acct-" + account,
		"userId": userPrefix + bareUser(user), "status": "active", "origin": "added", "organizationRole": role,
		"addedBy": approvedBy, "clientApprovedBy": approvedBy,
	})
}

// ownSessionOf is a person's own signed-in session: the actor
// IdentityResolver.LoadFromClaims resolves at role, the one whose role the
// boundary takes as the person's own (auth.RoleIsOwnSession) and judges by.
func ownSessionOf(t *testing.T, user, role string) context.Context {
	t.Helper()
	claims := map[string]any{"sub": user}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": role}, nil
	}), nil)
	ac, err := resolver.LoadFromClaims(context.Background(), claims)
	require.NoError(t, err)
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, ac)
}

// operatorCredential is a stream the operator credential's interceptor
// admitted: the boundary does not judge it, and the design keeps it outside.
func operatorCredential() context.Context {
	claims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	return auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims))
}

// seedFixtureRow inserts one version directly, so no engine rule runs, and
// removes it when the test ends.
func seedFixtureRow(t *testing.T, db *bun.DB, concept, id string, payload map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Microsecond)
	_, err = db.DB.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload) VALUES ($1, $2, 'b5-test', $3, 'object', '{}', $4)`,
		id, at, concept, string(encoded))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.DB.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = $1 AND "createdAt" = $2`, id, at)
	})
}

// bulkTools is the export fixture, whose hook is the engine's rule as the
// plug-in wires it (newExportFixture), the move half over the same integration,
// and a count of every time a handler took the integration's database.
type bulkTools struct {
	f     *exportFixture
	eng   *memql.MemQLEngine
	m     *Moves
	reads *atomic.Int64
}

func newBulkTools(t *testing.T) bulkTools {
	t.Helper()
	eng, _ := moveEngine(t)
	f := newExportFixture(t)
	reads := &atomic.Int64{}
	base := f.x.inv.db
	f.x.inv.db = func() *bun.DB { reads.Add(1); return base() }
	return bulkTools{f: f, eng: eng, m: NewMoves(f.x.inv, f.exec, eng, f.x.logger), reads: reads}
}

// tools are the six bulk tools a caller names an account to, each as its
// handler, by builtin name.
func (h bulkTools) tools(account string) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"accountInventory": func(ctx context.Context) error {
			_, err := h.f.x.inv.handleInventory(ctx, map[string]any{"accountId": account}, 0)
			return err
		},
		"accountExportReadiness": func(ctx context.Context) error {
			_, err := h.f.x.handleReadiness(ctx, map[string]any{"accountId": account}, 0)
			return err
		},
		"accountExportPrepare": func(ctx context.Context) error {
			nodes, err := h.f.x.handlePrepare(ctx, map[string]any{"accountId": account}, 0)
			if err != nil {
				return err
			}
			// A prepared draft holds the account's one active place; it is
			// cancelled so the next caller can prepare.
			var p map[string]any
			if err := json.Unmarshal(nodes[0].Payload, &p); err != nil {
				return err
			}
			_, err = h.f.x.handleCancel(ctx, map[string]any{"exportId": p["id"]}, 0)
			return err
		},
		"accountExports": func(ctx context.Context) error {
			_, err := h.f.x.handleList(ctx, map[string]any{"accountId": account}, 0)
			return err
		},
		"accountRows": func(ctx context.Context) error {
			_, err := h.m.handleRows(ctx, map[string]any{"accountId": account, "concept": "v1:testa:note"}, 0)
			return err
		},
		"accountMoves": func(ctx context.Context) error {
			_, err := h.m.handleMoves(ctx, map[string]any{"accountId": account}, 0)
			return err
		},
	}
}

func TestABulkToolRefusesAClientAccountTheCallerIsNotIn(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	owner := mvRole(c.owner, "owner")
	// A primary developer in their own session holds an operator's role, and
	// the boundary judges them: the operator credential's opening is not theirs.
	outsideDev := userPrefix + "b5devout-" + c.s
	seedPerson(t, h.f.db, outsideDev, "developer")
	for who, ctx := range map[string]context.Context{
		"an owner-role person the account never admitted":         owner,
		"a primary developer, in their own session, not admitted": ownSessionOf(t, outsideDev, "developer"),
	} {
		for name, call := range h.tools(c.acme) {
			before := h.reads.Load()
			require.EqualError(t, call(ctx), errAccountAccess.Error(), "%s for %s", name, who)
			require.Equal(t, before, h.reads.Load(), "%s read the database before it refused %s", name, who)
		}
	}
	// Canonical spelling, and an account that does not exist, read the same.
	for _, account := range []string{canonicalPrefix + c.acme, "b5nobody-" + c.s} {
		for name, call := range h.tools(account) {
			require.EqualError(t, call(owner), errAccountAccess.Error(), "%s on %s", name, account)
		}
	}
	// A move into the account, a preview included, is refused the same, before
	// the handler takes the database or asks the engine to move anything.
	for _, preview := range []bool{true, false} {
		before := h.reads.Load()
		_, err := h.m.handleRowsMove(owner, map[string]any{
			"rows": []any{map[string]any{"concept": "v1:work:goal", "id": "v1:work:goal:b5x-" + c.s}}, "toAccountId": c.acme, "preview": preview,
		}, 0)
		require.EqualError(t, err, errAccountAccess.Error(), "accountRowsMove, preview=%v", preview)
		require.Equal(t, before, h.reads.Load(), "accountRowsMove read the database before it refused, preview=%v", preview)
	}
	require.Empty(t, h.f.exec.audits(auditExportPrepared), "a refused prepare wrote its audit event")
	require.Empty(t, h.f.exec.audits(auditExportCancelled))
	require.Empty(t, h.f.exec.audits(auditRowsMoved))
}

// refusingMover stands in for the engine's act when it refuses the whole move
// under the authority lock: the caller was removed from the destination after
// the handler asked (component/memql, TestAMoveSeesARemovalMadeWhileItWaited).
type refusingMover struct{}

func (refusingMover) MoveAccountRows(context.Context, *bun.DB, memql.MoveRequest) (memql.MoveResult, error) {
	return memql.MoveResult{}, memql.ErrOrganizationRowForbidden
}

// The handler answers the engine's refusal as it answers anybody outside the
// account, and records nothing.
func TestAMoveRefusedUnderTheLockReadsAsAnyRefusal(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	m := NewMoves(h.f.x.inv, h.f.exec, refusingMover{}, h.f.x.logger)
	for _, preview := range []bool{true, false} {
		_, err := m.handleRowsMove(mvRole(c.dev, "developer"), map[string]any{
			"rows": []any{map[string]any{"concept": "v1:work:goal", "id": "v1:work:goal:b5x-" + c.s}}, "toAccountId": c.acme, "preview": preview,
		}, 0)
		require.EqualError(t, err, errAccountAccess.Error(), "preview=%v", preview)
	}
	require.Empty(t, h.f.exec.audits(auditRowsMoved))
}

func TestAnOwnerOrDeveloperOfTheAccountUsesThem(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	for who, ctx := range map[string]context.Context{
		"the account's Developer, a primary developer": mvRole(c.dev, "developer"),
		"the account's own owner":                      mvRole(c.acmeOwner, "viewer"),
	} {
		for name, call := range h.tools(c.acme) {
			require.NoError(t, call(ctx), "%s: %s", who, name)
		}
	}
	require.Len(t, h.f.exec.audits(auditExportPrepared), 2, "each prepared one export")
}

func TestAViewerOrAdminOfTheAccountDoesNot(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	for who, ctx := range map[string]context.Context{
		"an owner-role person the account placed as a Viewer": mvRole(c.viewerStaff, "owner"),
		"the client's own Admin":                              mvRole(c.clientAdmin, "viewer"),
	} {
		for name, call := range h.tools(c.acme) {
			before := h.reads.Load()
			require.EqualError(t, call(ctx), errAccountAccess.Error(), "%s: %s", who, name)
			require.Equal(t, before, h.reads.Load(), "%s: %s read the database before it refused", who, name)
		}
	}
	require.Empty(t, h.f.exec.audits(auditExportPrepared))
}

// The primary account is the part's question, as it was: each read answers
// exactly what it answered with no account rule at all, and a prepare
// prepares. The one change on its lines is a move that crossed into a client
// account the caller is not in: the ledger lists a move only when both of its
// accounts are ones the caller may open.
func TestThePrimaryAccountKeepsTodaysRule(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	owner := mvRole(c.owner, "owner")
	for _, line := range []struct{ row, from, to string }{
		{"v1:testa:note:b5placed-" + c.s, "", primaryAccount},
		{"v1:testa:note:b5crossed-" + c.s, primaryAccount, c.acme},
	} {
		_, err := h.f.db.DB.ExecContext(context.Background(), `INSERT INTO account_row_moves (concept, row_id, from_account, to_account, moved_by) VALUES ('v1:testa:note', $1, $2, $3, $4)`,
			line.row, line.from, line.to, c.dev)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = h.f.db.DB.ExecContext(context.Background(), `DELETE FROM account_row_moves WHERE row_id = $1`, line.row)
		})
	}

	type read func(context.Context) ([]memorynodes.MemoryNode, error)
	reads := map[string]read{
		"accountInventory": func(ctx context.Context) ([]memorynodes.MemoryNode, error) {
			return h.f.x.inv.handleInventory(ctx, map[string]any{"accountId": primaryAccount}, 0)
		},
		"accountExportReadiness": func(ctx context.Context) ([]memorynodes.MemoryNode, error) {
			return h.f.x.handleReadiness(ctx, map[string]any{"accountId": primaryAccount}, 0)
		},
		"accountExports": func(ctx context.Context) ([]memorynodes.MemoryNode, error) {
			return h.f.x.handleList(ctx, map[string]any{"accountId": primaryAccount}, 0)
		},
		"accountRows": func(ctx context.Context) ([]memorynodes.MemoryNode, error) {
			return h.m.handleRows(ctx, map[string]any{"accountId": primaryAccount, "concept": "v1:testa:note"}, 0)
		},
	}
	answers := func() map[string][]map[string]any {
		out := map[string][]map[string]any{}
		for name, r := range reads {
			nodes, err := r(owner)
			require.NoError(t, err, name)
			out[name] = exportPayloads(t, nodes)
		}
		return out
	}
	ourLines := func() []string {
		nodes, err := h.m.handleMoves(owner, map[string]any{"accountId": primaryAccount, "limit": 200}, 0)
		require.NoError(t, err)
		var rows []string
		for _, p := range exportPayloads(t, nodes) {
			if row, _ := p["rowId"].(string); strings.Contains(row, c.s) {
				rows = append(rows, row)
			}
		}
		return rows
	}

	hook := h.f.x.inv.accountAccess
	h.f.x.inv.accountAccess = func(context.Context, string) bool { return true } // what the tools answered before the rule
	before, linesBefore := answers(), ourLines()
	h.f.x.inv.accountAccess = hook
	require.Equal(t, before, answers())
	require.ElementsMatch(t, []string{"v1:testa:note:b5placed-" + c.s, "v1:testa:note:b5crossed-" + c.s}, linesBefore, "fixture: both lines are the primary account's to an unruled reader")
	require.Equal(t, []string{"v1:testa:note:b5placed-" + c.s}, ourLines(), "a move into a client account the caller is not in is not listed")

	prepared := answer(t)(h.f.x.handlePrepare(owner, map[string]any{"accountId": primaryAccount}, 0))
	require.Equal(t, "draft", prepared["state"])
	require.Equal(t, primaryAccount, prepared["accountId"])
}

// An export of a client account the caller may not open is, to them, an id
// that names no export: every call by id answers exactly what an unknown id
// answers, and changes nothing.
func TestAnExportOfAnotherAccountReadsAsMissing(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	dev, owner := mvRole(c.dev, "developer"), mvRole(c.owner, "owner")
	id := answer(t)(h.f.x.handlePrepare(dev, map[string]any{"accountId": c.acme}, 0))["id"].(string)
	unknown := "aex-b5unknown-" + c.s
	sameAsUnknown := func(what string, call func(id string) error) {
		t.Helper()
		got, base := call(id), call(unknown)
		require.Error(t, base, "%s: fixture: an unknown id is refused", what)
		require.Error(t, got, "%s answered an owner-role person outside the account", what)
		require.Equal(t, strings.ReplaceAll(base.Error(), unknown, id), got.Error(), "%s told an export of another account apart from an unknown id", what)
	}
	status := func(id string) error {
		_, err := h.f.x.handleStatus(owner, map[string]any{"exportId": id}, 0)
		return err
	}
	start := func(id string) error {
		_, err := h.f.x.handleStart(owner, map[string]any{"exportId": id}, 0)
		return err
	}
	cancel := func(id string) error {
		_, err := h.f.x.handleCancel(owner, map[string]any{"exportId": id}, 0)
		return err
	}
	remove := func(id string) error {
		_, err := h.f.x.handleRemove(owner, map[string]any{"exportId": id}, 0)
		return err
	}
	sameAsUnknown("accountExportStatus", status)
	sameAsUnknown("accountExportStart", start)
	sameAsUnknown("accountExportCancel", cancel)
	x, _ := h.f.row(t, id)
	require.Equal(t, "draft", x.State, "an owner-role person outside the account started or cancelled its export")

	// A complete file.
	key := "exports/accounts/" + id + "/1/file"
	h.f.blobs.content[key] = []byte("0123456789")
	_, err := h.f.db.ExecContext(context.Background(), `UPDATE account_exports SET state = 'complete', object_key = ?, size_bytes = 10, sha256 = 's', file_name = 'acme.tar', finished_at = clock_timestamp(), sealed_passphrase = NULL WHERE id = ?`, key, id)
	require.NoError(t, err)
	// Its owner is told it is already complete; anybody else, what an unknown
	// id is told.
	sameAsUnknown("accountExportStart of a complete export", start)
	sameAsUnknown("accountExportCancel of a complete export", cancel)
	sameAsUnknown("accountExportRemove", remove)
	for _, who := range []context.Context{owner, mvRole(c.viewerStaff, "owner"), mvRole(c.clientAdmin, "viewer")} {
		_, served, err := h.f.x.ResolveExportForDownload(who, id)
		require.NoError(t, err)
		require.False(t, served, "the download resolved an export of an account the caller may not open")
	}
	file, _ := h.f.row(t, id)
	_, err = h.f.x.OpenExport(owner, file, 0, -1)
	require.ErrorIs(t, err, errAccountAccess)
	require.True(t, h.f.holds(key), "the file of an export the caller may not open was removed")

	// The account's own Developer still has all of it.
	served, ok, err := h.f.x.ResolveExportForDownload(dev, id)
	require.NoError(t, err)
	require.True(t, ok)
	body, err := h.f.x.OpenExport(dev, served, 0, -1)
	require.NoError(t, err)
	got, _ := io.ReadAll(body)
	require.Equal(t, "0123456789", string(got))
	removed := answer(t)(h.f.x.handleRemove(dev, map[string]any{"exportId": id}, 0))
	require.NotEmpty(t, removed["removedAt"])
}

// A start that cannot queue the export (it is past its draft) says what the
// export is only to a caller who may still see it: a person who lost the
// account between the start's resolve and its refusal is told what an unknown
// id is told.
func TestAStartRefusedAfterTheCallerLostTheAccountSaysNothingOfTheExport(t *testing.T) {
	h := newBulkTools(t)
	c := newBulkCast(t, h.f.db)
	dev := mvRole(c.dev, "developer")
	id := answer(t)(h.f.x.handlePrepare(dev, map[string]any{"accountId": c.acme}, 0))["id"].(string)
	_, err := h.f.db.ExecContext(context.Background(), `UPDATE account_exports SET state = 'complete', finished_at = clock_timestamp(), sealed_passphrase = NULL WHERE id = ?`, id)
	require.NoError(t, err)
	_, err = h.f.x.handleStart(dev, map[string]any{"exportId": id}, 0)
	require.ErrorContains(t, err, "is already complete", "fixture: a person in the account is told")

	rule := h.f.x.inv.accountAccess
	asks := 0
	h.f.x.inv.accountAccess = func(ctx context.Context, account string) bool {
		asks++
		return asks == 1 && rule(ctx, account)
	}
	_, err = h.f.x.handleStart(dev, map[string]any{"exportId": id}, 0)
	require.EqualError(t, err, draftExpired().Error())
	require.Equal(t, 2, asks, "the start asked other than once to resolve and once to refuse")
}

// The status's per-account totals list the accounts the caller may open.
func TestTheAccountListLeavesOutWhatTheCallerCannotOpen(t *testing.T) {
	h := newBulkTools(t)
	h.f.x.inv.totalsDeadline = time.Minute // the cluster counts every account of the shared table
	c := newBulkCast(t, h.f.db)
	seedFixtureRow(t, h.f.db, "v1:testa:note", "v1:testa:note:b5self-"+c.s, map[string]any{"accountId": primaryAccount})
	seedFixtureRow(t, h.f.db, "v1:testa:note", "v1:testa:note:b5acme-"+c.s, map[string]any{"accountId": c.acme})
	totals := func(ctx context.Context) map[string]bool {
		nodes, err := h.f.x.inv.handleAssignmentStatus(ctx, nil, 0)
		require.NoError(t, err)
		out := map[string]bool{}
		for _, p := range exportPayloads(t, nodes) {
			if p["kind"] == "account" {
				out[p["accountId"].(string)] = true
			}
		}
		return out
	}
	require.Equal(t, map[string]bool{primaryAccount: true}, totals(mvRole(c.owner, "owner")), "an owner-role person in no account")
	require.Equal(t, map[string]bool{primaryAccount: true}, totals(mvRole(c.viewerStaff, "owner")), "a Viewer of the account")
	require.Equal(t, map[string]bool{primaryAccount: true, c.acme: true}, totals(mvRole(c.dev, "developer")), "the account's Developer")
	cluster := totals(auth.ContextWithSystemActor(context.Background(), "accounts"))
	require.True(t, cluster[primaryAccount] && cluster[c.acme], "the cluster acting for itself counts every account: %v", cluster)
	operator := totals(operatorCredential())
	require.True(t, operator[primaryAccount] && operator[c.acme], "the operator credential, outside the boundary, counts every account: %v", operator)
}

// goalIn writes one v1:work:goal of the cast's developer recording account
// ("" records none), and removes it and what a move recorded of it when the
// test ends.
func (c bulkCast) goalIn(t *testing.T, db *bun.DB, name, account string) string {
	t.Helper()
	id := "v1:work:goal:b5" + name + "-" + c.s
	p := map[string]any{"ownerUserId": c.dev, "statement": name, "status": "open"}
	if account != "" {
		p["accountId"] = account
	}
	encoded, err := json.Marshal(p)
	require.NoError(t, err)
	_, err = db.DB.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", schema, payload, concept) VALUES ($1, $2, 'b5-test', '{}', $3, 'v1:work:goal')`,
		id, time.Now().Add(-time.Hour), string(encoded))
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = db.DB.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = $1`, id)
		_, _ = db.DB.ExecContext(ctx, `DELETE FROM account_row_moves WHERE row_id = $1`, id)
		_, _ = db.DB.ExecContext(ctx, `DELETE FROM account_follow_tasks WHERE parent_id = $1`, id)
	})
	return id
}

func TestRowsMoveOnlyBetweenAccountsTheCallerIsIn(t *testing.T) {
	eng, db := moveEngine(t)
	c := newBulkCast(t, db)
	dev, owner := mvRole(c.dev, "developer"), mvRole(c.owner, "owner")
	rows := func(id string) []any { return []any{map[string]any{"concept": "v1:work:goal", "id": id}} }

	crossing := c.goalIn(t, db, "crossing", primaryAccount)
	answer := mvMust(t, dev, eng, "accountRowsMove", map[string]any{"rows": rows(crossing), "toAccountId": c.acme})
	require.Equal(t, []map[string]any{{"kind": "moved", "concept": "v1:work:goal", "rows": float64(1)}}, mvOfKind(answer, "moved"))
	require.Equal(t, c.acme, mvNewestAccount(t, db, crossing))

	// Out of the account: the row reads as one that does not exist.
	for _, preview := range []bool{true, false} {
		answer = mvMust(t, owner, eng, "accountRowsMove", map[string]any{"rows": rows(crossing), "toAccountId": primaryAccount, "preview": preview})
		require.Empty(t, mvOfKind(answer, "moved"), "preview=%v", preview)
		require.Empty(t, mvOfKind(answer, "wouldMove"), "preview=%v", preview)
		refused := mvOfKind(answer, "refused")
		require.Len(t, refused, 1, "preview=%v", preview)
		require.Equal(t, "not_found", refused[0]["reason"], "preview=%v", preview)
	}
	require.Equal(t, c.acme, mvNewestAccount(t, db, crossing))

	// Into the account: refused before anything is read.
	staying := c.goalIn(t, db, "staying", primaryAccount)
	for _, preview := range []bool{true, false} {
		_, err := mvCall(owner, eng, "accountRowsMove", map[string]any{"rows": rows(staying), "toAccountId": c.acme, "preview": preview})
		require.ErrorContains(t, err, errAccountAccess.Error(), "preview=%v", preview)
	}
	require.Equal(t, primaryAccount, mvNewestAccount(t, db, staying))
	require.Empty(t, mvLedger(t, db, staying))

	// The ledger lists the developer's move to the developer, not to a person
	// outside the account, and refuses that person the account's own list.
	listed := func(ctx context.Context, account string) bool {
		for _, m := range mvOfKind(mvMust(t, ctx, eng, "accountMoves", map[string]any{"accountId": account, "limit": 200}), "move") {
			if m["rowId"] == crossing {
				return true
			}
		}
		return false
	}
	require.True(t, listed(dev, ""))
	require.True(t, listed(dev, c.acme))
	require.True(t, listed(dev, primaryAccount))
	require.False(t, listed(owner, ""))
	require.False(t, listed(owner, primaryAccount))
	_, err := mvCall(owner, eng, "accountMoves", map[string]any{"accountId": c.acme})
	require.ErrorContains(t, err, errAccountAccess.Error())
}

func TestRowsInNoAccountAreListedAndPlacedAsBefore(t *testing.T) {
	eng, db := moveEngine(t)
	c := newBulkCast(t, db)
	owner := mvRole(c.owner, "owner")
	loose := c.goalIn(t, db, "loose", "")
	page := mvMust(t, owner, eng, "accountRows", map[string]any{"accountId": "", "concept": "v1:work:goal", "search": loose})
	require.Equal(t, []string{loose}, mvIDs(page))
	mvMust(t, owner, eng, "accountUnplaced", nil)

	answer := mvMust(t, owner, eng, "accountRowsMove", map[string]any{"rows": []any{map[string]any{"concept": "v1:work:goal", "id": loose}}, "toAccountId": primaryAccount})
	require.Equal(t, []map[string]any{{"kind": "moved", "concept": "v1:work:goal", "rows": float64(1)}}, mvOfKind(answer, "moved"))
	require.Equal(t, primaryAccount, mvNewestAccount(t, db, loose))
	require.Len(t, mvLedger(t, db, loose), 1)
}

// The plug-in hands its halves the engine's rule where the engine is the
// concrete one, and a plug-in built without it refuses every account.
func TestThePlugInAsksTheEngineForTheAccount(t *testing.T) {
	var factory memql.PluginFactory
	for _, p := range memql.RegisteredPlugins() {
		if p.Name == IntegrationName {
			factory = p.Factory
		}
	}
	require.NotNil(t, factory, "the accounts plug-in is not registered")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	cluster := auth.ContextWithSystemActor(context.Background(), "accounts")

	built, err := factory(memql.PluginContext{Logger: quiet})
	require.NoError(t, err)
	alone := built.(*Provider)
	require.False(t, alone.Integration.allowed(cluster, primaryAccount), "a plug-in with no engine answered as if it had asked one")
	require.False(t, alone.Integration.allowed(cluster, "acme"))

	eng, db := moveEngine(t)
	c := newBulkCast(t, db)
	built, err = factory(memql.PluginContext{Logger: quiet, Engine: eng, BunDB: func() *bun.DB { return db }})
	require.NoError(t, err)
	p := built.(*Provider)
	require.Same(t, p.Integration, p.Exports.inv, "the export half asks another integration")
	require.Same(t, p.Integration, p.Moves.rowsInv, "the move half asks another integration")
	require.True(t, p.Integration.allowed(cluster, c.acme))
	require.True(t, p.Integration.allowed(operatorCredential(), c.acme))
	require.True(t, p.Integration.allowed(mvRole(c.dev, "developer"), c.acme))
	require.False(t, p.Integration.allowed(mvRole(c.owner, "owner"), c.acme))
	require.True(t, p.Integration.allowed(mvRole(c.owner, "owner"), primaryAccount))
}
