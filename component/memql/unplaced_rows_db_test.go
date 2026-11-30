package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// The rule for rows with no account (unplaced_rows.go) against a real
// database: the state it decides on, read from the assignment job's own
// progress, on one replica and then on another; one state for a whole
// request; and the two ways of naming the primary owner. unplaced_rows_test.go
// holds what needs no rows.
//
// The helpers below are the ones the read and write tests of the rule use.

// seedRowAt writes one row of concept whose only version was written at `at`.
// It is seedRowIn with the time given, by seedAuthorityFixture's direct
// insert: a hypertable's time column is not to be updated in place, so a row of
// a chosen age is inserted at that age. No engine rule runs, so the account is
// stored as given (the engine drops it on an engine-managed kind while account
// recording is off). ownerField names owner, accountId names account ("" writes
// no key), and extra is merged last. An owner field the engine stores
// canonical (an outgoing @relationship) has to be given canonical for an
// owner-scoped read to find the row. The row is removed when the test ends.
func seedRowAt(t *testing.T, e *MemQLEngine, concept, id, ownerField, owner, account string, at time.Time, extra map[string]any) {
	t.Helper()
	payload := map[string]any{}
	if ownerField != "" {
		payload[ownerField] = owner
	}
	if account != "" {
		payload[accountField] = account
	}
	for key, value := range extra {
		payload[key] = value
	}
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	at = at.UTC().Truncate(time.Microsecond)
	row := memorynodes.MemoryNode{ID: concept + ":" + BareShortId(id), Concept: concept, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`), Payload: encoded}
	_, err = e.database().NewInsert().Model(&row).Exec(context.Background())
	require.NoError(t, err)
	e.InvalidateCacheForConcept(concept)
	t.Cleanup(func() {
		_, err := e.database().NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where(`id = ? AND concept = ? AND "createdAt" = ?`, row.ID, concept, at).Exec(context.Background())
		if err != nil {
			t.Error(err)
		}
		e.InvalidateCacheForConcept(concept)
	})
}

// seedVerifiedThrough writes the assignment job's progress row for one kind as
// a finished pass leaves it: verified_through at `at`, or NULL for a zero `at`
// (a kind whose first pass has not finished). The job's tables are created in
// the engine's schema first when it has none (ensureAccountAssignmentTables).
//
// It does not refresh the engine's state: a test says when each engine reads
// (refreshUnplacedRowState), which is what a test of two replicas needs. When
// the test ends the row is put back as it stood and the engine reads the state
// again, so an engine shared between tests is not left holding a time only
// this test wrote. A table the test dropped meanwhile has nothing to put back.
func seedVerifiedThrough(t *testing.T, e *MemQLEngine, concept string, at time.Time) {
	t.Helper()
	db := e.database()
	ensureAccountAssignmentTables(t, db)
	ctx := context.Background()
	var prior sql.NullTime
	existed := true
	if err := db.QueryRowContext(ctx, `SELECT verified_through FROM account_assignment_progress WHERE concept = ?`, concept).Scan(&prior); errors.Is(err, sql.ErrNoRows) {
		existed = false
	} else {
		require.NoError(t, err)
	}
	var value any
	if !at.IsZero() {
		value = at.UTC()
	}
	_, err := db.ExecContext(ctx, `INSERT INTO account_assignment_progress (concept, verified_through) VALUES (?, ?)
		ON CONFLICT (concept) DO UPDATE SET verified_through = EXCLUDED.verified_through`, concept, value)
	require.NoError(t, err)
	t.Cleanup(func() {
		var err error
		if existed {
			var restore any
			if prior.Valid {
				restore = prior.Time
			}
			_, err = db.ExecContext(ctx, `UPDATE account_assignment_progress SET verified_through = ? WHERE concept = ?`, restore, concept)
		} else {
			_, err = db.ExecContext(ctx, `DELETE FROM account_assignment_progress WHERE concept = ?`, concept)
		}
		if err != nil && sqlState(err) != "42P01" {
			t.Error(err)
		}
		if err := e.refreshUnplacedRowState(ctx, db); err != nil {
			t.Error(err)
		}
	})
}

// ensureAccountAssignmentTables creates the assignment job's tables in db's
// schema when it has none. The isolated schemas of livenessEngines, and so of
// hierarchyFixture, carry only the tables their own tests read, and the rule
// for rows with no account reads the job's progress. The two migrations that
// make the tables are applied as they stand, so the columns are the job's own;
// a schema that has them (the shared one) is left alone.
func ensureAccountAssignmentTables(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := context.Background()
	for _, step := range []struct{ table, migration string }{
		{"account_assignment_progress", "20261112100000_account_ownership.up.sql"},
		{"account_follow_tasks", "20261112130000_account_export.up.sql"},
	} {
		var present bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, step.table).Scan(&present))
		if !present {
			applyLivenessMigration(t, ctx, db, step.migration)
		}
	}
}

// unplacedReplicas is two engines over one isolated schema (livenessEngines),
// each recording accounts, with the assignment job's tables in place and no
// progress row yet. Neither has read the rule's state.
func unplacedReplicas(t *testing.T) (*MemQLEngine, *MemQLEngine) {
	t.Helper()
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	a.SetAccountStampingEnabled(true)
	b.SetAccountStampingEnabled(true)
	t.Cleanup(func() {
		a.SetAccountStampingEnabled(false)
		b.SetAccountStampingEnabled(false)
	})
	ensureAccountAssignmentTables(t, a.database())
	return a, b
}

// unplacedReader is a request of a bare actor on engine e, with the request
// memo the engine would install.
func unplacedReader(e *MemQLEngine, user string, role auth.Role) context.Context {
	return contextWithAccountScopeMemo(bareActorCtx(&auth.AccessContext{UserId: user, Role: role}), e)
}

func TestTheStateFollowsTheJobsProgress(t *testing.T) {
	e, _ := unplacedReplicas(t)
	ctx := context.Background()
	db := e.database()
	const note, folder = "v1:notes:note", "v1:library:folder"

	require.NoError(t, e.refreshUnplacedRowState(ctx, db))
	_, inForce := e.unplacedRuleApplies(ctx, note)
	require.False(t, inForce, "a kind with no progress row is not in force")

	vt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	seedVerifiedThrough(t, e, note, vt)
	seedVerifiedThrough(t, e, folder, time.Time{})
	_, inForce = e.unplacedRuleApplies(ctx, note)
	require.False(t, inForce, "the engine decides on its own copy, and it has not read the progress again")

	require.NoError(t, e.refreshUnplacedRowState(ctx, db))
	at, inForce := e.unplacedRuleApplies(ctx, note)
	require.True(t, inForce, "the job finished a pass of the kind")
	require.True(t, at.Equal(vt), "the rule is in force from the time the pass verified, %s, not %s", vt, at)
	_, inForce = e.unplacedRuleApplies(ctx, folder)
	require.False(t, inForce, "a kind whose first pass has not finished (verified_through NULL) is not in force")
	require.NotContains(t, e.unplacedRows.Load().verifiedThrough, folder, "the snapshot holds finished kinds only")

	// The primary owner is read with the progress.
	seedPrincipal(t, e, "po", auth.RoleOwner)
	seedAccountOwnedBy(t, e, "po", auth.RoleOwner, "self", "Primary")
	require.NoError(t, e.refreshUnplacedRowState(ctx, db))
	require.Equal(t, "po", e.unplacedRows.Load().primaryOwner)

	// Any failure but a missing table keeps the snapshot and is answered.
	before := e.unplacedRows.Load()
	_, err := db.ExecContext(ctx, `ALTER TABLE account_assignment_progress RENAME COLUMN verified_through TO verified_through_moved`)
	require.NoError(t, err)
	require.Error(t, e.refreshUnplacedRowState(ctx, db), "a read that failed was answered as if it had worked")
	require.Same(t, before, e.unplacedRows.Load(), "a read that failed replaced the snapshot")
	_, err = db.ExecContext(ctx, `ALTER TABLE account_assignment_progress RENAME COLUMN verified_through_moved TO verified_through`)
	require.NoError(t, err)

	// No database to ask, as on a node that is still connecting: the copy stands.
	require.NoError(t, e.refreshUnplacedRowState(ctx, nil))
	require.NoError(t, e.refreshUnplacedRowState(ctx, (*bun.DB)(nil)))
	require.Same(t, before, e.unplacedRows.Load())

	// A missing table is a node of this release serving before the migration
	// that creates it: nothing has been judged, so nothing is in force.
	_, err = db.ExecContext(ctx, `DROP TABLE account_assignment_progress`)
	require.NoError(t, err)
	require.NoError(t, e.refreshUnplacedRowState(ctx, db))
	_, inForce = e.unplacedRuleApplies(ctx, note)
	require.False(t, inForce)
	require.Empty(t, e.unplacedRows.Load().verifiedThrough)
}

func TestTheStateIsReadOnAnotherReplicaAtItsNextRefresh(t *testing.T) {
	a, b := unplacedReplicas(t)
	ctx := context.Background()
	const note = "v1:notes:note"
	vt := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)

	// Written through A: the primary owner, and the job's progress.
	seedPrincipal(t, a, "po", auth.RoleOwner)
	seedAccountOwnedBy(t, a, "po", auth.RoleOwner, "self", "Primary")
	seedVerifiedThrough(t, a, note, vt)
	require.NoError(t, a.refreshUnplacedRowState(ctx, a.database()))
	_, inForce := a.unplacedRuleApplies(ctx, note)
	require.True(t, inForce)

	_, inForce = b.unplacedRuleApplies(ctx, note)
	require.False(t, inForce, "B decides on its own copy, and has not read what A's side wrote")
	require.True(t, b.unplacedRows.Load() == nil, "B has read nothing yet")
	require.NoError(t, b.refreshUnplacedRowState(ctx, b.database()))
	at, inForce := b.unplacedRuleApplies(ctx, note)
	require.True(t, inForce, "B reads the progress at its next refresh")
	require.True(t, at.Equal(vt))
	require.Equal(t, "po", b.unplacedRows.Load().primaryOwner, "B reads the primary owner at its next refresh")

	// The job moves on, seen through A. Until B reads again its copy is older,
	// and an older copy cuts fewer rows, never more: B answers as the cluster
	// did before the pass.
	seedVerifiedThrough(t, a, note, vt.Add(time.Hour))
	require.NoError(t, a.refreshUnplacedRowState(ctx, a.database()))
	between := memorynodes.MemoryNode{ID: note + ":between", Concept: note, CreatedAt: vt.Add(30 * time.Minute), Payload: json.RawMessage(`{"ownerUserId":"member"}`)}
	require.False(t, unplacedRowAllowed(unplacedReader(a, "own2", auth.RoleOwner), between), "A judges the row by the pass that covers it")
	require.True(t, unplacedRowAllowed(unplacedReader(b, "own2", auth.RoleOwner), between), "B's older copy cut a row the cluster did not cut before the pass")
	require.NoError(t, b.refreshUnplacedRowState(ctx, b.database()))
	require.False(t, unplacedRowAllowed(unplacedReader(b, "own2", auth.RoleOwner), between), "B cuts the row once it has read the pass")
}

func TestARequestDecidesOnOneState(t *testing.T) {
	e, _ := unplacedReplicas(t)
	ctx := context.Background()
	db := e.database()
	const note = "v1:notes:note"
	first := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	always := &constantBoolExpression{value: true}

	// Two owner-role people and a primary account that names nobody: nobody
	// is the primary owner yet.
	seedPrincipal(t, e, "po", auth.RoleOwner)
	seedPrincipal(t, e, "po2", auth.RoleOwner)
	seedVerifiedThrough(t, e, note, first)
	require.NoError(t, e.refreshUnplacedRowState(ctx, db))

	request := unplacedReader(e, "u", auth.Role("viewer"))
	ownersRequest := unplacedReader(e, "po", auth.RoleOwner)
	row := memorynodes.MemoryNode{ID: note + ":n", Concept: note, CreatedAt: first.Add(30 * time.Minute), Payload: json.RawMessage(`{"ownerUserId":"other"}`)}
	predicate := e.unplacedPredicate(request, note)
	require.NotEqual(t, always, predicate, "the rule is in force for the kind")
	require.True(t, unplacedRowAllowed(request, row), "the row was written after the job's last look")
	require.False(t, e.unplacedReaderExempt(ownersRequest), "nobody is the primary owner yet")

	// In the middle of both requests the job finishes another pass, the
	// primary account comes to name po, and the node reads both.
	seedVerifiedThrough(t, e, note, first.Add(time.Hour))
	seedAccountOwnedBy(t, e, "po", auth.RoleOwner, "self", "Primary")
	require.NoError(t, e.refreshUnplacedRowState(ctx, db))

	require.Equal(t, predicate, e.unplacedPredicate(request, note), "the predicate of one request moved with a refresh in its middle")
	require.True(t, unplacedRowAllowed(request, row), "the row half of one request moved with a refresh in its middle")
	require.False(t, e.unplacedReaderExempt(ownersRequest), "who the primary owner is moved in the middle of a request")

	next := unplacedReader(e, "u", auth.Role("viewer"))
	require.NotEqual(t, predicate, e.unplacedPredicate(next, note), "the next request takes the state as it is now")
	require.False(t, unplacedRowAllowed(next, row), "the next request judges the row by the later pass")
	require.True(t, e.unplacedReaderExempt(unplacedReader(e, "po", auth.RoleOwner)), "the next request knows po as the primary owner")

	// The node's own switch is read once per request as well. It only ever
	// turns on, so the case that matters is a request that began without it.
	e.SetAccountStampingEnabled(false)
	before := unplacedReader(e, "u", auth.Role("viewer"))
	require.Equal(t, always, e.unplacedPredicate(before, note))
	e.SetAccountStampingEnabled(true)
	require.Equal(t, always, e.unplacedPredicate(before, note), "the switch turned on in the middle of a request that began without it")
	require.True(t, unplacedRowAllowed(before, memorynodes.MemoryNode{ID: row.ID, Concept: note, CreatedAt: first.Add(-time.Hour), Payload: row.Payload}),
		"the row half of a request that began without the switch")
}

// primaryOwnerDB is a schema of its own holding only "MemoryNodes", with the
// given rows. A schema per case is what lets a case state the whole set of
// owner-role people, which the second way of naming the primary owner counts.
func primaryOwnerDB(t *testing.T, rows ...memorynodes.MemoryNode) *bun.DB {
	t.Helper()
	ctx := context.Background()
	dsn := dbtest.DSN()
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.PingContext(ctx); err != nil {
		dbtest.Unreachable(t, "the primary owner", dsn, err)
		return nil
	}
	schema := fmt.Sprintf("primary_owner_%d", time.Now().UnixNano())
	_, err := admin.ExecContext(ctx, `CREATE SCHEMA ?`, bun.Ident(schema))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), `DROP SCHEMA ? CASCADE`, bun.Ident(schema)) })
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn), pgdriver.WithConnParams(map[string]any{"search_path": schema}))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TABLE "MemoryNodes" (LIKE public."MemoryNodes" INCLUDING ALL)`)
	require.NoError(t, err)
	for i := range rows {
		_, err := db.NewInsert().Model(&rows[i]).Exec(ctx)
		require.NoError(t, err)
	}
	return db
}

func TestBothWaysOfNamingThePrimaryOwnerAgree(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Microsecond)
	row := func(concept, id string, payload map[string]any) memorynodes.MemoryNode {
		encoded, err := json.Marshal(payload)
		require.NoError(t, err)
		return memorynodes.MemoryNode{ID: concept + ":" + id, Concept: concept, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`), Payload: encoded}
	}
	person := func(id string, role auth.Role, active bool) memorynodes.MemoryNode {
		return row(conceptIdentityUser, id, map[string]any{"displayName": id, "role": string(role), "active": active})
	}
	self := func(owner, status string) memorynodes.MemoryNode {
		payload := map[string]any{"name": "Primary", "status": status}
		if owner != "" {
			payload["ownerUserId"] = owner
		}
		return row(conceptAccount, "self", payload)
	}
	deleted := person("po", auth.RoleOwner, true)
	deleted.Payload = json.RawMessage(`{"displayName":"po","role":"owner","active":true,"deleted":true}`)

	for _, tc := range []struct {
		name string
		rows []memorynodes.MemoryNode
		want string
	}{
		{"the primary account names an active owner", []memorynodes.MemoryNode{self("po", "active"), person("po", auth.RoleOwner, true), person("dev", auth.RoleDeveloper, true)}, "po"},
		{"it names him by his canonical id", []memorynodes.MemoryNode{self(conceptIdentityUser+":po", "active"), person("po", auth.RoleOwner, true)}, "po"},
		{"it names nobody and one active person holds the owner role", []memorynodes.MemoryNode{self("", "active"), person("po", auth.RoleOwner, true), person("dev", auth.RoleDeveloper, true), person("gone", auth.RoleOwner, false)}, "po"},
		{"it names nobody and two people hold the owner role", []memorynodes.MemoryNode{self("", "active"), person("po", auth.RoleOwner, true), person("po2", auth.RoleOwner, true)}, ""},
		{"it names nobody and nobody active holds the owner role", []memorynodes.MemoryNode{self("", "active"), person("gone", auth.RoleOwner, false)}, ""},
		{"it names an inactive person, beside one active owner", []memorynodes.MemoryNode{self("gone", "active"), person("gone", auth.RoleOwner, false), person("po2", auth.RoleOwner, true)}, ""},
		{"it names a deleted person, beside one active owner", []memorynodes.MemoryNode{self("po", "active"), deleted, person("po2", auth.RoleOwner, true)}, ""},
		{"it names a developer, beside one active owner", []memorynodes.MemoryNode{self("dev", "active"), person("dev", auth.RoleDeveloper, true), person("po", auth.RoleOwner, true)}, ""},
		{"it names somebody with no user row", []memorynodes.MemoryNode{self("ghost", "active"), person("po", auth.RoleOwner, true)}, ""},
		{"there is no primary account row", []memorynodes.MemoryNode{person("po", auth.RoleOwner, true)}, ""},
		{"the primary account row is not active", []memorynodes.MemoryNode{self("po", "archived"), person("po", auth.RoleOwner, true)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := primaryOwnerDB(t, tc.rows...)
			ctx := context.Background()

			byReads, err := primaryOwnerOf(ctx, db)
			require.NoError(t, err)

			selfRow, _, err := authorityRow(ctx, db, conceptAccount, "self")
			require.NoError(t, err)
			userRows, err := authorityRows(ctx, db, conceptIdentityUser)
			require.NoError(t, err)
			users := map[string]memorynodes.MemoryNode{}
			for _, user := range userRows {
				users[BareShortId(user.ID)] = user
			}
			byRows := primaryOwnerFrom(selfRow, users)

			// The client boundary pass's own rule, as it reads it: the primary
			// account's state, its owner held to the owner role.
			byThePass := ""
			if state, err := loadAccountAccess(ctx, db, "self"); err == nil {
				if owner := state.owner(); owner != "" && state.clusterOwner(owner) {
					byThePass = owner
				}
			} else {
				require.ErrorIs(t, err, errAccountUnavailable)
			}

			require.Equal(t, tc.want, byReads, "primaryOwnerOf")
			require.Equal(t, tc.want, byRows, "primaryOwnerFrom")
			require.Equal(t, tc.want, byThePass, "the client boundary pass's rule")
		})
	}
}
