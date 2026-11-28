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

// SeedClientAccount installs an already appointed client owner for tests of
// other features. It leaves the primary account and identity roles alone, so
// independent test clients can coexist in a shared disposable database.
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
		{fullAccount, account, map[string]any{"name": name, "ownerUserId": fullOwner, "initialOwnerUserId": fullOwner, "status": "active", "domainStatus": "unverified", "allowedApps": apps}},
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
