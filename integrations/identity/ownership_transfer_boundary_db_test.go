package identity

// ownership_transfer_boundary_db_test.go -- a leaver's rows handed to an heir,
// against a real engine over the test database (client approval design, step
// 1, Task B8; ownership_transfer.go, "WHAT A TRANSFER LEAVES WHERE IT WAS").
//
// THE CAST, every id the test's own:
//   - owner: a cluster owner in no client account;
//   - owner2: a cluster owner who owns the client account acme, where a test
//     says so (otherwise acme's owner is acmeOwner, a client's own person);
//   - heir: an active person the rows are handed to;
//   - leaver: a person who has left (inactive), who owns the rows.
//
// The rows are inserted directly, so no engine rule runs: with account
// recording off, as in every test, a write through the engine would drop the
// accountId the fixture names. The transfer itself runs through the real
// engine: the boundary's question, the write and its restore of an
// organization row's owner are the engine's own.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	componentAuth "github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

const (
	noteConcept   = "v1:notes:note"
	folderConcept = "v1:library:folder"
	siteConcept   = "v1:platform:site"
	auditConcept  = "v1:identity:auditEvent"
)

var transferBoot struct {
	once sync.Once
	eng  *memql.MemQLEngine
	db   *bun.DB
	err  error
}

// transferEngine boots one engine over the test database for the package, the
// way integrations/accounts' moveEngine does.
func transferEngine(t *testing.T) (*memql.MemQLEngine, *bun.DB) {
	t.Helper()
	reachable, err := dbtest.EnsureSchema(context.Background())
	require.NoError(t, err)
	if !reachable {
		dbtest.Unreachable(t, "ownership transfer", dbtest.DSN(), sql.ErrConnDone)
	}
	b := &transferBoot
	b.once.Do(func() {
		b.db = bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
		if _, b.err = memql.LoadUnifiedConcepts(nil); b.err != nil {
			return
		}
		if b.eng, b.err = memql.New(b.db); b.err != nil {
			return
		}
		b.eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
		b.err = b.eng.Init(memorynodes.DefaultRegistry())
	})
	require.NoError(t, b.err)
	return b.eng, b.db
}

type transferCast struct {
	eng                                    *memql.MemQLEngine
	db                                     *bun.DB
	s                                      string
	owner, owner2, heir, leaver, acmeOwner string
	acme                                   string
}

func newTransferCast(t *testing.T) transferCast {
	t.Helper()
	eng, db := transferEngine(t)
	s := strings.ToLower(fmt.Sprintf("%x", time.Now().UnixNano()))
	c := transferCast{eng: eng, db: db, s: s,
		owner: "b8owner-" + s, owner2: "b8ownertwo-" + s, heir: "b8heir-" + s, leaver: "b8leaver-" + s,
		acmeOwner: "b8acmeowner-" + s, acme: "b8acme-" + s}
	c.person(t, c.owner, "owner", true)
	c.person(t, c.owner2, "owner", true)
	c.person(t, c.heir, "writer", true)
	c.person(t, c.leaver, "writer", false)
	c.person(t, c.acmeOwner, "viewer", true)
	// The transfer's audit entries name the heir, who is this test's own.
	t.Cleanup(func() {
		_, _ = db.DB.ExecContext(context.Background(),
			`DELETE FROM "MemoryNodes" WHERE concept = $1 AND payload->>'targetId' = $2`, auditConcept, c.heir)
	})
	return c
}

// person writes a user row directly and removes it when the test ends.
func (c transferCast) person(t *testing.T, id, role string, active bool) {
	t.Helper()
	c.row(t, "v1:identity:user", id, map[string]any{
		"displayName": id, "primaryEmail": id + "@example.test", "role": role, "active": active,
	})
}

// row writes one version of a row straight into the table, so no engine rule
// runs, and removes every version of it when the test ends: the transfer
// appends versions of its own. It answers the row's id.
func (c transferCast) row(t *testing.T, concept, bare string, payload map[string]any) string {
	t.Helper()
	id := concept + ":" + bare
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	_, err = c.db.DB.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload) VALUES ($1, $2, 'b8-test', $3, 'object', '{}', $4)`,
		id, time.Now().UTC().Truncate(time.Microsecond), concept, string(encoded))
	require.NoError(t, err)
	c.eng.InvalidateCacheForConcept(concept)
	t.Cleanup(func() {
		_, _ = c.db.DB.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = $1`, id)
		c.eng.InvalidateCacheForConcept(concept)
	})
	return id
}

// primaryAccount makes sure the primary account's row exists, as it does on
// every installation: the engine refuses a write to an organization's row
// recorded under an account it cannot find, "self" included. Written directly,
// only when the database holds none, and removed when the test ends if this
// test wrote it, so a database another suite seeded is left as it was.
func (c transferCast) primaryAccount(t *testing.T) {
	t.Helper()
	count, err := c.db.NewSelect().Model((*memorynodes.MemoryNode)(nil)).
		Where("concept = ?", "v1:accounts:account").
		Where("id IN (?)", bun.In([]string{"self", "v1:accounts:account:self"})).
		Count(context.Background())
	require.NoError(t, err)
	if count == 0 {
		c.row(t, "v1:accounts:account", "self", map[string]any{"name": "Primary", "status": "active", "domainStatus": "unverified"})
	}
}

// The leaver's rows, each recorded under the account named.
func (c transferCast) note(t *testing.T, name, account string) string {
	return c.row(t, noteConcept, name+"-"+c.s, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "body": "a note of " + name, "accountId": account,
	})
}

func (c transferCast) folder(t *testing.T, name, account string) string {
	return c.row(t, folderConcept, name+"-"+c.s, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "name": name, "accountId": account,
	})
}

func (c transferCast) site(t *testing.T, name, account string) string {
	if account == "self" {
		c.primaryAccount(t)
	}
	bare := name + "-" + c.s
	return c.row(t, siteConcept, bare, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "title": name, "hostname": bare + ".example.test",
		"status": "live", "kind": "spa", "bundleRef": "blob://sites/" + bare + "/v1/", "accountId": account,
	})
}

// storedOwner is the bare owner the newest version of a row names.
func (c transferCast) storedOwner(t *testing.T, id string) string {
	t.Helper()
	var node memorynodes.MemoryNode
	require.NoError(t, c.db.NewSelect().Model(&node).Where("id = ?", id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(context.Background()))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(node.Payload, &payload))
	return bareTail(fmt.Sprint(payload["ownerUserId"]))
}

// auditEntries are the transfer's audit events naming this test's heir.
func (c transferCast) auditEntries(t *testing.T) []map[string]any {
	t.Helper()
	var nodes []memorynodes.MemoryNode
	require.NoError(t, c.db.NewSelect().Model(&nodes).
		Where("concept = ?", auditConcept).
		Where("payload->>'targetId' = ?", c.heir).
		Where("payload->>'action' = ?", "row_ownership_transferred").
		Scan(context.Background()))
	out := make([]map[string]any, 0, len(nodes))
	for _, node := range nodes {
		var payload map[string]any
		require.NoError(t, json.Unmarshal(node.Payload, &payload))
		out = append(out, payload)
	}
	return out
}

// A person's context as a stream gives it: the access envelope with their role,
// and the token the mutations take their actor from. The engine judges them by
// the role their user row stores, as it judges every context that is not
// their own signed-in session.
func personCall(id string, role componentAuth.Role) context.Context {
	ctx := componentAuth.ContextWithClaims(context.Background(), map[string]any{"sub": id, "role": string(role)})
	ctx = componentAuth.ContextWithToken(ctx, &componentAuth.TokenInfo{Subject: id})
	return componentAuth.ContextWithAccess(ctx, &componentAuth.AccessContext{UserId: id, Role: role, PrimaryEmail: id + "@example.test"})
}

// operatorCredentialCall is the operator credential's stream, built as its
// interceptor builds it (component/grpc operator_stream_interceptor.go).
func operatorCredentialCall() context.Context {
	claims := map[string]any{
		"sub": componentAuth.OperatorSubject, "role": string(componentAuth.RoleOwner), "roles": []string{"owner"},
		componentAuth.OperatorClaimKey: map[string]any{"source": "operator_key"},
	}
	ctx := componentAuth.ContextWithClaims(context.Background(), claims)
	ctx = componentAuth.ContextWithToken(ctx, componentAuth.BuildTokenInfo(claims))
	return componentAuth.ContextWithAccess(ctx, componentAuth.FallbackFromClaims(claims))
}

// transferRow is one row of the answer as the wire carries it.
type transferRow struct {
	Concept string `json:"concept"`
	RowId   string `json:"rowId"`
	Reason  string `json:"reason,omitempty"`
}

type transferAnswer struct {
	Moved   int           `json:"moved"`
	Rows    []transferRow `json:"rows"`
	Skipped []transferRow `json:"skipped"`
}

// transfer runs the capability's handler over engine, as the caller given,
// handing every row of the leaver to the heir.
func (c transferCast) transfer(t *testing.T, engine memql.IntegrationEngineAccess, caller context.Context) (transferAnswer, error) {
	t.Helper()
	i := NewIdentityIntegrationWithEngine(engine, func() *bun.DB { return c.db }, nil)
	nodes, err := i.handleTransferRowOwnership(caller, map[string]any{"fromUserId": c.leaver, "toUserId": c.heir}, 0)
	if err != nil {
		return transferAnswer{}, err
	}
	require.Len(t, nodes, 1)
	var answer transferAnswer
	require.NoError(t, json.Unmarshal(nodes[0].Payload, &answer))
	return answer, nil
}

func moved(concept, id string) transferRow { return transferRow{Concept: concept, RowId: id} }
func left(concept, id, reason string) transferRow {
	return transferRow{Concept: concept, RowId: id, Reason: reason}
}

// A CLUSTER OWNER OUTSIDE A CLIENT ACCOUNT HANDS OVER WHAT THEY MAY AND SAYS
// WHAT THEY LEFT. Before Task B8 the transfer stopped at the first of acme's
// rows, refused by the client boundary (Task B3), with the rows before it
// moved and no audit entry. The note in acme is the leaver's own row, not the
// caller's, so the boundary refuses it too.
func TestATransferMovesWhatItMayAndListsWhatItSkipped(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
	selfNote, selfFolder := c.note(t, "self-note", "self"), c.folder(t, "self-folder", "self")
	acmeSite, acmeNote := c.site(t, "acme-site", c.acme), c.note(t, "acme-note", c.acme)

	answer, err := c.transfer(t, c.eng, personCall(c.owner, componentAuth.RoleOwner))
	require.NoError(t, err, "the transfer stopped at a row the boundary refuses")

	require.Equal(t, c.heir, c.storedOwner(t, selfNote))
	require.Equal(t, c.heir, c.storedOwner(t, selfFolder))
	require.Equal(t, c.leaver, c.storedOwner(t, acmeSite), "a row the boundary refuses was written")
	require.Equal(t, c.leaver, c.storedOwner(t, acmeNote), "a row the boundary refuses was written")

	require.Equal(t, 2, answer.Moved)
	require.ElementsMatch(t, []transferRow{moved(folderConcept, selfFolder), moved(noteConcept, selfNote)}, answer.Rows)
	require.ElementsMatch(t, []transferRow{
		left(noteConcept, acmeNote, "client_account"), left(siteConcept, acmeSite, "client_account"),
	}, answer.Skipped)
}

// THE AUDIT ENTRY SAYS WHAT WAS LEFT AND WHY, once for the whole transfer, and
// its outcome stays success: what could be moved was.
func TestTheAuditEntrySaysWhatWasLeftAndWhy(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
	c.note(t, "self-note", "self")
	c.folder(t, "self-folder", "self")
	acmeSite, acmeNote := c.site(t, "acme-site", c.acme), c.note(t, "acme-note", c.acme)

	_, err := c.transfer(t, c.eng, personCall(c.owner, componentAuth.RoleOwner))
	require.NoError(t, err)

	entries := c.auditEntries(t)
	require.Len(t, entries, 1, "one audit entry for the whole transfer")
	require.Equal(t, "success", entries[0]["outcome"])
	detail, _ := entries[0]["detail"].(map[string]any)
	require.NotNil(t, detail, "the audit entry carries no detail")
	require.EqualValues(t, 2, detail["rowCount"])
	require.EqualValues(t, 2, detail["skippedCount"])
	require.EqualValues(t, 0, detail["keptCount"])
	require.Equal(t, "recorded under a client account the person who ran the transfer is not in, or is only a Viewer of", detail["skippedReason"])
	encoded, err := json.Marshal(detail["skipped"])
	require.NoError(t, err)
	var skipped []transferRow
	require.NoError(t, json.Unmarshal(encoded, &skipped))
	require.ElementsMatch(t, []transferRow{
		left(noteConcept, acmeNote, "client_account"), left(siteConcept, acmeSite, "client_account"),
	}, skipped, "the audit entry's list is not the answer's")
}

// A VIEWER OF THE ACCOUNT LEAVES ITS ROWS TOO. A cluster owner the account
// admitted as a Viewer reads its rows and changes none of them, so the
// boundary refuses the write for that reason (ErrClientAccountViewer) rather
// than for not being in the account, and the transfer goes past it the same
// way. The audit sentence covers both.
func TestAViewerOfTheAccountLeavesItsRowsToo(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
	// A place in acme's own group at Viewer, approved by its owner, as the
	// account access management writes one (placeStaff in component/memql).
	c.row(t, "v1:identity:groupMembership", "acct-"+c.acme+"-"+c.owner, map[string]any{
		"ownerUserId": "", "accountId": "v1:accounts:account:" + c.acme, "groupId": "v1:identity:group:acct-" + c.acme,
		"userId": "v1:identity:user:" + c.owner, "status": "active", "origin": "added", "organizationRole": "viewer",
		"addedBy": c.acmeOwner, "clientApprovedBy": c.acmeOwner,
	})
	selfNote, acmeNote := c.note(t, "self-note", "self"), c.note(t, "acme-note", c.acme)

	ctx := personCall(c.owner, componentAuth.RoleOwner)
	require.ErrorIs(t, c.eng.ClientBoundaryWriteRefusal(ctx, noteConcept, acmeNote, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "body": "a note of acme-note", "accountId": c.acme,
	}), memql.ErrClientAccountViewer, "the premise: the account admitted the caller as a Viewer")

	answer, err := c.transfer(t, c.eng, ctx)
	require.NoError(t, err)
	require.Equal(t, c.heir, c.storedOwner(t, selfNote))
	require.Equal(t, c.leaver, c.storedOwner(t, acmeNote), "a Viewer changed a row of the account")
	require.ElementsMatch(t, []transferRow{moved(noteConcept, selfNote)}, answer.Rows)
	require.ElementsMatch(t, []transferRow{left(noteConcept, acmeNote, "client_account")}, answer.Skipped)

	entries := c.auditEntries(t)
	require.Len(t, entries, 1)
	detail, _ := entries[0]["detail"].(map[string]any)
	require.NotNil(t, detail)
	require.Contains(t, detail["skippedReason"], "Viewer", "the audit sentence says the caller is not in an account that admitted them")
}

// AN OWNER IN THE ACCOUNT MOVES ITS ROWS TOO: the boundary refuses them
// nothing there. The site still names the leaver, because the engine keeps the
// owner of an organization's row (the next test).
func TestAnOwnerInTheAccountMovesItsRowsToo(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.owner2)
	selfNote, selfFolder := c.note(t, "self-note", "self"), c.folder(t, "self-folder", "self")
	acmeSite, acmeNote := c.site(t, "acme-site", c.acme), c.note(t, "acme-note", c.acme)

	answer, err := c.transfer(t, c.eng, personCall(c.owner2, componentAuth.RoleOwner))
	require.NoError(t, err)

	for _, row := range answer.Skipped {
		require.NotEqual(t, "client_account", row.Reason, "%s %s was left for the boundary, in an account its caller owns", row.Concept, row.RowId)
	}
	require.Equal(t, c.heir, c.storedOwner(t, acmeNote))
	require.Equal(t, c.heir, c.storedOwner(t, selfNote))
	require.Equal(t, c.heir, c.storedOwner(t, selfFolder))
	require.Equal(t, c.leaver, c.storedOwner(t, acmeSite))
	require.ElementsMatch(t, []transferRow{
		moved(folderConcept, selfFolder), moved(noteConcept, acmeNote), moved(noteConcept, selfNote),
	}, answer.Rows)
	require.Equal(t, 3, answer.Moved)
	require.ElementsMatch(t, []transferRow{left(siteConcept, acmeSite, "owner_kept")}, answer.Skipped)
}

// A ROW THE ENGINE KEPT IS REPORTED AS NOT MOVED. The engine puts the stored
// owner back on every write to an organization's row that records an account,
// and a row under "self" records one too. Before Task B8 the transfer counted
// both sites as moved, and its audit entry listed them. A row is counted by
// what the store holds after the write, never by what was attempted.
func TestARowTheEngineKeptIsReportedAsNotMoved(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.owner2)
	selfNote, selfFolder := c.note(t, "self-note", "self"), c.folder(t, "self-folder", "self")
	acmeSite, acmeNote := c.site(t, "acme-site", c.acme), c.note(t, "acme-note", c.acme)
	selfSite := c.site(t, "self-site", "self")

	answer, err := c.transfer(t, c.eng, personCall(c.owner2, componentAuth.RoleOwner))
	require.NoError(t, err)

	require.Equal(t, c.leaver, c.storedOwner(t, acmeSite), "the premise: the engine keeps an organization row's owner")
	require.Equal(t, c.leaver, c.storedOwner(t, selfSite), "the premise: the engine keeps an organization row's owner")
	require.Equal(t, 3, answer.Moved, "a row the engine kept was counted as moved")
	require.ElementsMatch(t, []transferRow{
		moved(folderConcept, selfFolder), moved(noteConcept, acmeNote), moved(noteConcept, selfNote),
	}, answer.Rows, "a row the engine kept was listed as moved")
	require.ElementsMatch(t, []transferRow{
		left(siteConcept, acmeSite, "owner_kept"), left(siteConcept, selfSite, "owner_kept"),
	}, answer.Skipped)

	entries := c.auditEntries(t)
	require.Len(t, entries, 1)
	detail, _ := entries[0]["detail"].(map[string]any)
	require.NotNil(t, detail)
	require.EqualValues(t, 3, detail["rowCount"])
	require.EqualValues(t, 2, detail["skippedCount"])
	require.EqualValues(t, 2, detail["keptCount"])
	require.NotContains(t, fmt.Sprint(detail["rows"]), acmeSite, "the audit entry lists a kept row as moved")
	require.NotContains(t, fmt.Sprint(detail["rows"]), selfSite, "the audit entry lists a kept row as moved")
}

// BOTH REASONS IN ONE TRANSFER: the audit entry's sentence names each.
func TestTheAuditEntryNamesBothReasonsWhenBothHappened(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.owner2)
	globex := "b8globex-" + c.s
	dbtest.SeedClientAccount(t, c.db.DB, globex, "Globex "+c.s, c.acmeOwner)
	acmeSite := c.site(t, "acme-site", c.acme)
	globexNote := c.note(t, "globex-note", globex)

	answer, err := c.transfer(t, c.eng, personCall(c.owner2, componentAuth.RoleOwner))
	require.NoError(t, err)
	require.ElementsMatch(t, []transferRow{
		left(siteConcept, acmeSite, "owner_kept"), left(noteConcept, globexNote, "client_account"),
	}, answer.Skipped)

	entries := c.auditEntries(t)
	require.Len(t, entries, 1)
	detail, _ := entries[0]["detail"].(map[string]any)
	require.NotNil(t, detail)
	require.EqualValues(t, 0, detail["rowCount"])
	require.EqualValues(t, 2, detail["skippedCount"])
	require.EqualValues(t, 1, detail["keptCount"])
	reason, _ := detail["skippedReason"].(string)
	require.Contains(t, reason, "recorded under a client account the person who ran the transfer is not in")
	require.Contains(t, reason, "the engine does to every organization's row recorded under an account")
}

// A ROW AN AUTOMATION KEPT IS REPORTED AS NOT MOVED TOO, although it records no
// account. The engine's restore of an organization row's owner is one rule
// that keeps an owner; a before-write automation runs on every row, ahead of
// that restore (component/memql before_write.go), and may keep or change one
// too. The transfer counts what the store holds, so it reads back every row it
// writes, not only the ones that record an account.
func TestARowAnAutomationKeptIsReportedAsNotMoved(t *testing.T) {
	c := newTransferCast(t)
	untied := c.row(t, noteConcept, "untied-note-"+c.s, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "body": "a note with no account",
	})
	selfNote := c.note(t, "self-note", "self")
	c.eng.SetBeforeWriteHookSource("b8-transfer-test", map[string][]memql.BeforeWriteHook{noteConcept: {{
		Name: "b8KeepsTheUntiedNotesOwner", On: "update",
		Apply: func(ctx context.Context, payload map[string]any) error {
			if memql.BeforeWriteRowID(ctx) == untied {
				payload["ownerUserId"] = "v1:identity:user:" + c.leaver
			}
			return nil
		},
	}}})
	t.Cleanup(func() { c.eng.SetBeforeWriteHookSource("b8-transfer-test", nil) })

	answer, err := c.transfer(t, c.eng, personCall(c.owner, componentAuth.RoleOwner))
	require.NoError(t, err)
	require.Equal(t, c.leaver, c.storedOwner(t, untied), "the premise: the automation kept the owner")
	require.Equal(t, c.heir, c.storedOwner(t, selfNote))
	require.ElementsMatch(t, []transferRow{moved(noteConcept, selfNote)}, answer.Rows, "a row the automation kept was counted as moved")
	require.ElementsMatch(t, []transferRow{left(noteConcept, untied, "owner_kept")}, answer.Skipped)
}

// unplacedRuleEngine is the real engine with the rule for rows with no account
// in force for one row, leftover, as it is once the assignment job has judged a
// row that records no account (component/memql unplaced_rows_write.go). Asked
// about leftover, the rule's question answers memql.ErrUnplacedRowRefused, and
// a write onto it is refused with that error, as the engine refuses it to an
// owner-role person who is not the primary owner. Every other row, and the
// boundary's question, are the engine's own.
//
// THE RULE IS STOOD IN FOR, not put in force. It is in force on a node once
// that node's copy of the job's progress says so, and only the node's runner
// refreshes that copy, from a table every package's tests share in the
// database lane: planting progress there would put the rule in force for
// another package's engine, mid-run. component/memql's
// TestUnplacedRowWriteRefusalIsWhatTheWriteReturns runs the real rule on a
// schema of its own and holds the question to the write's own answer.
type unplacedRuleEngine struct {
	memql.IntegrationEngineAccess
	real     *memql.MemQLEngine
	leftover string
	asked    []string
}

func (u *unplacedRuleEngine) ClientBoundaryWriteRefusal(ctx context.Context, concept, id string, stored map[string]any) error {
	return u.real.ClientBoundaryWriteRefusal(ctx, concept, id, stored)
}

func (u *unplacedRuleEngine) UnplacedRowWriteRefusal(_ context.Context, _, id string) error {
	u.asked = append(u.asked, id)
	if id == u.leftover {
		return memql.ErrUnplacedRowRefused
	}
	return nil
}

func (u *unplacedRuleEngine) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	if strings.HasPrefix(query, "insert(") && strings.Contains(query, u.leftover) {
		return nil, fmt.Errorf("engine: %w", memql.ErrUnplacedRowRefused)
	}
	return u.IntegrationEngineAccess.Execute(ctx, query)
}

// A ROW WITH NO ACCOUNT THE RULE REFUSES THE CALLER IS LEFT AND LISTED, with a
// reason of its own (Task D3's concern 3). Run by an owner-role person who is
// not the primary owner, a transfer meets the rule for rows with no account at
// every leftover of the leaver's, and it stopped at the first one: the rows
// before it moved and no audit entry was written. A row with no account the
// rule does not refuse moves as before.
func TestALeftoverTheRuleRefusesIsLeftAndListed(t *testing.T) {
	c := newTransferCast(t)
	selfNote := c.note(t, "self-note", "self")
	leftover := c.row(t, folderConcept, "leftover-"+c.s, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "name": "a folder no account holds",
	})
	untied := c.row(t, noteConcept, "untied-note-"+c.s, map[string]any{
		"ownerUserId": "v1:identity:user:" + c.leaver, "body": "a note no account holds, written since the job looked",
	})
	engine := &unplacedRuleEngine{IntegrationEngineAccess: c.eng, real: c.eng, leftover: leftover}

	answer, err := c.transfer(t, engine, personCall(c.owner, componentAuth.RoleOwner))
	require.NoError(t, err, "the transfer stopped at a row with no account the rule refuses its caller")
	require.Contains(t, engine.asked, leftover, "the transfer never asked the rule about the leftover")

	require.Equal(t, c.leaver, c.storedOwner(t, leftover), "a row the rule refuses was written")
	require.Equal(t, c.heir, c.storedOwner(t, selfNote))
	require.Equal(t, c.heir, c.storedOwner(t, untied))
	require.ElementsMatch(t, []transferRow{moved(noteConcept, selfNote), moved(noteConcept, untied)}, answer.Rows)
	require.ElementsMatch(t, []transferRow{left(folderConcept, leftover, "unplaced_row")}, answer.Skipped)

	entries := c.auditEntries(t)
	require.Len(t, entries, 1)
	require.Equal(t, "success", entries[0]["outcome"])
	detail, _ := entries[0]["detail"].(map[string]any)
	require.NotNil(t, detail)
	require.EqualValues(t, 2, detail["rowCount"])
	require.EqualValues(t, 1, detail["skippedCount"])
	require.EqualValues(t, 1, detail["unplacedCount"])
	require.EqualValues(t, 0, detail["keptCount"])
	require.Equal(t, "recorded under no account yet, so until it is placed in one only its owner and the primary owner may change it, "+
		"and the person who ran the transfer is neither", detail["skippedReason"])
}

// failingEngine is the real engine, but each statement starting with prefix
// fails with failWith instead of running. It answers the boundary's question
// as the engine does.
type failingEngine struct {
	memql.IntegrationEngineAccess
	real     *memql.MemQLEngine
	prefix   string
	failWith error
}

func (f *failingEngine) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	if strings.HasPrefix(query, f.prefix) {
		return nil, f.failWith
	}
	return f.IntegrationEngineAccess.Execute(ctx, query)
}

func (f *failingEngine) ClientBoundaryWriteRefusal(ctx context.Context, concept, id string, stored map[string]any) error {
	return f.real.ClientBoundaryWriteRefusal(ctx, concept, id, stored)
}

// A FAILURE THAT IS NOT THE BOUNDARY'S STILL FAILS THE CALL, as it did before:
// only the boundary's answer, asked before the write, leaves a row behind. A
// write that fails after the question was answered is never taken for its
// refusal, even when it fails with the boundary's own error.
func TestAFailureThatIsNotTheBoundaryStillFails(t *testing.T) {
	for name, failure := range map[string]error{
		"another error":                        errors.New("the row store is not answering"),
		"the boundary's error, from the write": fmt.Errorf("guard: %w", memql.ErrOrganizationRowForbidden),
	} {
		t.Run(name, func(t *testing.T) {
			c := newTransferCast(t)
			dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
			selfFolder := c.folder(t, "self-folder", "self")
			c.note(t, "acme-note", c.acme)

			engine := &failingEngine{IntegrationEngineAccess: c.eng, real: c.eng, prefix: "insert(", failWith: failure}
			_, err := c.transfer(t, engine, personCall(c.owner, componentAuth.RoleOwner))
			require.ErrorIs(t, err, failure, "a failed write did not fail the call")
			require.Equal(t, c.leaver, c.storedOwner(t, selfFolder))
			require.Empty(t, c.auditEntries(t), "a failed transfer wrote an audit entry, as it did not before")
		})
	}
}

// THE SENTENCE OF A TRANSFER WHOSE AUDIT ENTRY COULD NOT BE WRITTEN names what
// moved and what was left: the transfer stood, and that sentence is the only
// record of it.
func TestAFailedAuditEntrysSentenceNamesBothCounts(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
	c.note(t, "self-note", "self")
	c.folder(t, "self-folder", "self")
	c.note(t, "acme-note", c.acme)

	engine := &failingEngine{IntegrationEngineAccess: c.eng, real: c.eng, prefix: "mutation createAuditEvent(", failWith: errors.New("the audit log is not answering")}
	_, err := c.transfer(t, engine, personCall(c.owner, componentAuth.RoleOwner))
	require.ErrorContains(t, err, "moved 2 row(s)")
	require.ErrorContains(t, err, "left 1 row(s) where they were")
}

// engineWithoutTheBoundary is the real engine reached through the integration
// surface alone, so it cannot be asked the boundary's question.
type engineWithoutTheBoundary struct{ memql.IntegrationEngineAccess }

// AN ENGINE THAT CANNOT BE ASKED IS ASKED NOTHING, and the transfer skips
// nothing: it writes every row, and the write the boundary refuses fails the
// call where it stands, as it did before Task B8.
func TestAnEngineThatCannotBeAskedSkipsNothing(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
	acmeNote := c.note(t, "acme-note", c.acme)

	_, err := c.transfer(t, engineWithoutTheBoundary{c.eng}, personCall(c.owner, componentAuth.RoleOwner))
	require.ErrorIs(t, err, memql.ErrOrganizationRowForbidden, "the transfer skipped a row nobody refused before the write")
	require.ErrorContains(t, err, acmeNote)
	require.Equal(t, c.leaver, c.storedOwner(t, acmeNote))
}

// THE OPERATOR CREDENTIAL IS NOT JUDGED, so it skips nothing: the rows a
// cluster owner outside acme left are the rows it moves.
func TestTheOperatorCredentialSkipsNothing(t *testing.T) {
	c := newTransferCast(t)
	dbtest.SeedClientAccount(t, c.db.DB, c.acme, "Acme "+c.s, c.acmeOwner)
	c.note(t, "self-note", "self")
	acmeNote, acmeFolder := c.note(t, "acme-note", c.acme), c.folder(t, "acme-folder", c.acme)

	first, err := c.transfer(t, c.eng, personCall(c.owner, componentAuth.RoleOwner))
	require.NoError(t, err)
	require.ElementsMatch(t, []transferRow{
		left(folderConcept, acmeFolder, "client_account"), left(noteConcept, acmeNote, "client_account"),
	}, first.Skipped, "the premise: a cluster owner outside acme leaves its rows")

	second, err := c.transfer(t, c.eng, operatorCredentialCall())
	require.NoError(t, err)
	require.Empty(t, second.Skipped, "the operator credential was refused by the boundary")
	require.ElementsMatch(t, []transferRow{moved(folderConcept, acmeFolder), moved(noteConcept, acmeNote)}, second.Rows)
	require.Equal(t, c.heir, c.storedOwner(t, acmeNote))
	require.Equal(t, c.heir, c.storedOwner(t, acmeFolder))
}
