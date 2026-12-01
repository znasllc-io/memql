package accounts

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/memql"
)

// A CONFLICT ROW NAMES TO A PRIMARY PERSON ONLY THE ACCOUNTS THEY ARE IN (final
// fix wave FW-B item 3; review R2 minor 6).
//
// A conflict of the assignment carries candidates (account ids) and a detail
// the job words from them ("bound by sites of accounts X, Y"). Any holder of the
// move or inventory part read both in accountUnplaced, the status and the
// answer to leaving a conflict out, so a primary developer outside a client
// account learned its id and that its sites bind a store, though
// AccountBulkAccess refuses them every bulk read of it. Now a person the client
// boundary judges is told only the accounts in their allowed set, and a detail
// that could name another is left empty (the screen then words the conflict
// from its code). Everybody the boundary does not judge reads as before.
//
// The cast is the move tests' (newMvFixture): the mover is a primary developer
// who owns the client accounts a and b. Here c is a client account the mover is
// not in.

const fenceDetail = "the Library retirement fence refused the update: the file's bytes were permanently retired"

// conflictRowsFor is the conflict rows accountUnplaced and the status answer
// the caller, by row id, for the rows named.
func conflictRowsFor(t *testing.T, ctx context.Context, builtin string, rows ...string) map[string]map[string]any {
	t.Helper()
	eng, _ := moveEngine(t)
	want := map[string]bool{}
	for _, id := range rows {
		want[id] = true
	}
	out := map[string]map[string]any{}
	for _, c := range mvOfKind(mvMust(t, ctx, eng, builtin, nil), "conflict") {
		if id, _ := c["rowId"].(string); want[id] {
			out[id] = c
		}
	}
	require.Len(t, out, len(rows), "%s did not list every conflict of the fixture: %v", builtin, out)
	return out
}

func insertConflict(t *testing.T, db *bun.DB, row, kind, detail string, candidates string) {
	t.Helper()
	_, err := db.DB.ExecContext(context.Background(), `INSERT INTO account_assignment_conflict (concept, row_id, kind, detail, candidates)
		VALUES ('v1:work:goal', $1, $2, $3, $4::text[])`, row, kind, detail, candidates)
	require.NoError(t, err)
}

func TestAConflictNamesToAPrimaryPersonOnlyTheAccountsTheyAreIn(t *testing.T) {
	eng, db := moveEngine(t)
	f := newMvFixture(t, db)
	c := "mvc-" + f.s
	cOwner := "mvt" + f.s + "-cowner"
	f.raw(t, db, "v1:identity:user", "v1:identity:user:"+cOwner, 0, map[string]any{"primaryEmail": cOwner + "@example.test", "role": "viewer", "active": true})
	dbtest.SeedClientAccount(t, db.DB, c, c, cOwner)
	t.Cleanup(func() {
		_, _ = db.DB.ExecContext(context.Background(), `DELETE FROM account_assignment_conflict WHERE $1 = ANY(candidates)`, c)
	})

	twice := f.goal(t, db, "twice", "", "bound by a store of a and c")
	fenced := f.goal(t, db, "fenced", "", "a Library row the fence refused, chosen for c")
	before := f.goal(t, db, "before", "", "recorded before candidates were")
	ours := f.goal(t, db, "ours", "", "bound by a store of a and b")
	insertConflict(t, db, twice, "store_bound_twice", "bound by sites of accounts "+f.a+", "+c, "{"+f.a+","+c+"}")
	insertConflict(t, db, fenced, "library_fence_refused", fenceDetail, "{"+c+"}")
	insertConflict(t, db, before, "store_bound_twice", "bound by sites of accounts "+f.a+", "+c, "{}")
	insertConflict(t, db, ours, "store_bound_twice", "bound by sites of accounts "+f.a+", "+f.b, "{"+f.a+","+f.b+"}")

	mover := mvPerson(f.owner)
	unplaced := conflictRowsFor(t, mover, "accountUnplaced", twice, fenced, before, ours)
	require.Equal(t, []any{f.a}, unplaced[twice]["candidates"], "an account the mover is not in was offered as a candidate")
	require.Equal(t, "", unplaced[twice]["detail"], "the detail named an account the mover is not in")
	require.Equal(t, []any{}, unplaced[fenced]["candidates"])
	require.Equal(t, "", unplaced[fenced]["detail"])
	require.Equal(t, []any{}, unplaced[before]["candidates"])
	require.Equal(t, "", unplaced[before]["detail"], "a detail with no candidate to check it by was shown")
	require.Equal(t, []any{f.a, f.b}, unplaced[ours]["candidates"], "accounts the mover is in")
	require.Equal(t, "bound by sites of accounts "+f.a+", "+f.b, unplaced[ours]["detail"])

	status := conflictRowsFor(t, mover, "accountAssignmentStatus", twice, fenced, before, ours)
	require.Equal(t, "", status[twice]["detail"], "the status named an account the mover is not in")
	require.Equal(t, "", status[fenced]["detail"])
	require.Equal(t, "", status[before]["detail"])
	require.Equal(t, "bound by sites of accounts "+f.a+", "+f.b, status[ours]["detail"])

	// The operator credential, which the boundary does not judge, reads every
	// conflict as it is stored.
	operator := operatorCredential()
	all := conflictRowsFor(t, operator, "accountUnplaced", twice, fenced, before)
	require.Equal(t, []any{f.a, c}, all[twice]["candidates"])
	require.Equal(t, "bound by sites of accounts "+f.a+", "+c, all[twice]["detail"])
	require.Equal(t, []any{c}, all[fenced]["candidates"])
	require.Equal(t, fenceDetail, all[fenced]["detail"])
	require.Equal(t, "bound by sites of accounts "+f.a+", "+c, all[before]["detail"])
	allStatus := conflictRowsFor(t, operator, "accountAssignmentStatus", twice)
	require.Equal(t, "bound by sites of accounts "+f.a+", "+c, allStatus[twice]["detail"])

	// The answer to leaving a conflict out is held to the same rule.
	answer := mvOfKind(mvMust(t, mover, eng, "accountConflictLeaveOut", map[string]any{"concept": "v1:work:goal", "rowId": twice, "conflict": "store_bound_twice"}), "conflict")
	require.Len(t, answer, 1)
	require.Equal(t, []any{f.a}, answer[0]["candidates"])
	require.Equal(t, "", answer[0]["detail"])
}

// The registered plug-in asks the engine which accounts a conflict may name,
// and a plug-in with no engine to ask names none: it must not answer as if it
// had been told every account was the caller's to hear about.
func TestThePlugInNamesAConflictsAccountsByTheEnginesRule(t *testing.T) {
	var factory memql.PluginFactory
	for _, p := range memql.RegisteredPlugins() {
		if p.Name == IntegrationName {
			factory = p.Factory
		}
	}
	require.NotNil(t, factory, "the accounts plug-in is not registered")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	stored := []string{"mva", "mvb"}
	const detail = "bound by sites of accounts mva, mvb"

	built, err := factory(memql.PluginContext{Logger: quiet})
	require.NoError(t, err)
	alone := built.(*Provider).Integration
	shownDetail, shownCandidates := alone.conflictViewFor(operatorCredential()).show(detail, stored)
	require.Equal(t, "", shownDetail, "a plug-in with no engine named the accounts of a conflict")
	require.Empty(t, shownCandidates)

	eng, db := moveEngine(t)
	f := newMvFixture(t, db)
	built, err = factory(memql.PluginContext{Logger: quiet, Engine: eng, BunDB: func() *bun.DB { return db }})
	require.NoError(t, err)
	inv := built.(*Provider).Integration
	operator := inv.conflictViewFor(operatorCredential())
	require.False(t, operator.narrowed, "the operator credential, which the boundary does not judge, is told every account")
	shownDetail, shownCandidates = operator.show(detail, stored)
	require.Equal(t, detail, shownDetail)
	require.Equal(t, stored, shownCandidates)

	mover := inv.conflictViewFor(mvPerson(f.owner))
	require.True(t, mover.narrowed, "a primary developer is judged")
	require.True(t, mover.shown[f.a] && mover.shown[f.b] && mover.shown[primaryAccount], "the mover's allowed set: %v", mover.shown)
	require.False(t, mover.shown["mvc-"+f.s], "an account the mover is not in")
}
