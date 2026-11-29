package dbtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun/driver/pgdriver"
)

// SeedClientAccount installs a client account that already has its owner, for
// tests of other features whose subject must be IN a client account: the
// account row, its own group `acct-<id>` and the owner's active membership of
// that group. It leaves the primary account and every user row alone, so
// independent test clients can coexist in a shared disposable database; a
// test that needs the owner to be an active person seeds that row itself.
//
// The rows are inserted directly, in one transaction, and removed when the
// test ends. No engine or store rule runs, which is the point: a suite outside
// component/memql has no account access management to call, and the rules that
// decide who is in an account read exactly these three rows.
//
// The account row carries only fields the concept declares. A field it does
// not declare would make the row unwritable on its next engine update (the
// read-merge validates the merged payload), so a fixture that added one would
// break every test that edits the account afterwards.
//
// Pass the fixture's database; nil selects this package's test DSN.
func SeedClientAccount(t testing.TB, db *sql.DB, accountID, name, ownerID string, apps ...string) {
	t.Helper()
	if db == nil {
		db = sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(DSN())))
		t.Cleanup(func() { _ = db.Close() })
	}
	const account = "v1:accounts:account"
	const group = "v1:identity:group"
	const user = "v1:identity:user"
	const membership = "v1:identity:groupMembership"
	accountID = strings.TrimPrefix(accountID, account+":")
	ownerID = strings.TrimPrefix(ownerID, user+":")
	if accountID == "" || accountID == "self" || ownerID == "" || strings.Contains(accountID+ownerID, ":") {
		t.Fatalf("invalid test client or owner identifier")
	}
	if apps == nil {
		apps = []string{}
	}
	fullAccount, fullOwner, groupID := account+":"+accountID, user+":"+ownerID, "acct-"+accountID
	rows := []struct {
		id, concept string
		payload     map[string]any
	}{
		{fullAccount, account, map[string]any{"name": name, "ownerUserId": fullOwner, "status": "active", "domainStatus": "unverified", "allowedApps": apps}},
		{group + ":" + groupID, group, map[string]any{"name": name, "ownerUserId": "", "kind": "account", "accountId": fullAccount, "status": "active"}},
		{membership + ":" + groupID + "-" + ownerID, membership, map[string]any{"ownerUserId": "", "accountId": fullAccount, "groupId": group + ":" + groupID, "userId": fullOwner, "status": "active", "origin": "added"}},
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	at := time.Now().UTC().Truncate(time.Microsecond)
	for _, row := range rows {
		payload, err := json.Marshal(row.payload)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture',$3,'object','{}',$4,'{"kind":"system","name":"test-fixture"}')`, row.id, at, row.concept, string(payload))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, row := range rows {
			if _, err := db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id=$1 AND concept=$2 AND "createdAt"=$3`, row.id, row.concept, at); err != nil {
				t.Error(err)
			}
		}
	})
}
