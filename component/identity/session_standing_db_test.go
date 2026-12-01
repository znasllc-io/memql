package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// session_standing_db_test.go -- the two reads behind "does this credential
// still stand", over a real engine and a real database.
//
// POSTGRES-GATED BECAUSE THE THING UNDER TEST IS WHAT THE ROWS SAY. A fake
// engine would answer whatever the test told it to; the facts worth pinning
// are the ones only the real one knows: that a session is found by the id a
// token carries in either spelling, that the store raises the counter on a
// role change, and that the lookup the mint paths use returns nobody for a
// person who was deactivated.

// standingReplica is one node's view: its own pool and its own engine, with
// its own caches. Two of them over one database are two replicas.
func standingReplica(t *testing.T) (*Store, *memqlengine.MemQLEngine, *bun.DB) {
	t.Helper()
	dsn := dbtest.DSN()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	ping, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ping); err != nil {
		_ = db.Close()
		dbtest.Unreachable(t, "session standing reads", dsn, err)
		return nil, nil, nil
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := memqlengine.LoadUnifiedConcepts(nil); err != nil {
		t.Fatal(err)
	}
	engine, err := memqlengine.New(db)
	if err != nil {
		t.Fatal(err)
	}
	engine.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	if err := engine.Init(concept.DefaultRegistry()); err != nil {
		t.Fatal(err)
	}
	return &Store{Engine: engine, Logger: engine.Logger}, engine, db
}

// standingPerson creates an active person and removes every version of the
// row afterwards, so no later test in the lane counts them.
func standingPerson(t *testing.T, store *Store, db *bun.DB, role string) string {
	t.Helper()
	user := "v1:identity:user:" + id.NewShortId()
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:user' AND id=?`, user)
	})
	write := auth.ContextWithInternalOrigin(ContextWithSystemCredentialActor(context.Background()))
	if err := store.CreateUserOnFirstLogin(write, user, "Standing", "standing-"+id.NewShortId()+"@example.test", role, false, UserProfileSeed{}); err != nil {
		t.Fatal(err)
	}
	return user
}

// standingSessionRow mints a session row the way a sign-in does: a bare id,
// the first token's hash, then the refresh hash.
func standingSessionRow(t *testing.T, store *Store, db *bun.DB, user string) string {
	t.Helper()
	sid, _ := NewRandomId("")
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:authSession' AND id IN (?, ?)`,
			sid, "v1:identity:authSession:"+sid)
	})
	system := ContextWithSystemActor(context.Background())
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if err := store.CreateAuthSession(system, sid, user, HashSessionToken("first-token-"+sid), "bff_exchange", user, "", "test", expires); err != nil {
		t.Fatal(err)
	}
	if err := store.RotateAuthSession(system, sid, HashSessionToken("refresh-"+sid), "", expires); err != nil {
		t.Fatal(err)
	}
	return sid
}

func updateStandingPerson(t *testing.T, engine *memqlengine.MemQLEngine, user string, payload map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	write := auth.ContextWithInternalOrigin(ContextWithSystemCredentialActor(context.Background()))
	userJSON, _ := json.Marshal(user)
	if _, err := engine.Execute(write, "mutation identity.updateUser(userId:"+string(userJSON)+",payload:"+string(encoded)+")"); err != nil {
		t.Fatalf("identity.updateUser: %v", err)
	}
}

// A SESSION IS FOUND BY THE ID ITS TOKENS CARRY, IN EITHER SPELLING.
//
// A session's first token carries the bare id identity minted. Every token
// after a refresh carries the id as the row reads back, which is canonical.
// The check has to find the same row for both, or it would work for a
// session's first fifteen minutes and for nothing after -- the mirror image
// of the fault it replaces.
func TestASessionIsFoundByItsIdInEitherSpelling(t *testing.T) {
	store, _, db := standingReplica(t)
	if store == nil {
		return
	}
	ctx := context.Background()
	user := standingPerson(t, store, db, "writer")
	sid := standingSessionRow(t, store, db, user)

	byBare, err := store.LookupAuthSessionById(ctx, sid)
	if err != nil || byBare == nil {
		t.Fatalf("the bare id a first token carries found no row: %v %v", byBare, err)
	}
	// What a refresh stamps into the next token is the id as read back.
	if byBare.ID == sid {
		t.Logf("the row reads back bare here; the canonical lookup below is then the same lookup")
	}
	byReadBack, err := store.LookupAuthSessionById(ctx, byBare.ID)
	if err != nil || byReadBack == nil {
		t.Fatalf("the id a refreshed token carries (%q) found no row: %v %v", byBare.ID, byReadBack, err)
	}
	canonical := "v1:identity:authSession:" + sid
	byCanonical, err := store.LookupAuthSessionById(ctx, canonical)
	if err != nil || byCanonical == nil {
		t.Fatalf("the canonical id found no row: %v %v", byCanonical, err)
	}
	for name, row := range map[string]*AuthSessionRow{"bare": byBare, "read back": byReadBack, "canonical": byCanonical} {
		if row.UserId == "" || !strings.HasSuffix(row.UserId, strings.TrimPrefix(user, "v1:identity:user:")) {
			t.Errorf("%s: row names person %q, want %q", name, row.UserId, user)
		}
		if !row.RevokedAt.IsZero() {
			t.Errorf("%s: a fresh session reads as revoked", name)
		}
	}

	for name, missing := range map[string]string{"an id no row has": id.NewShortId(), "an empty id": "  "} {
		found, revoked, _, err := store.SessionRevocation(ctx, missing)
		if err != nil || found || revoked {
			t.Errorf("%s: found=%v revoked=%v err=%v, want not found", name, found, revoked, err)
		}
	}
}

// A REVOCATION MADE THROUGH ONE REPLICA IS READ BY ANOTHER, AT ONCE.
//
// Two engines over one database, each with its own pool and its own result
// cache. Replica A revokes; replica B, which read the session a moment ago and
// so has every reason to have cached it, is asked again. Nothing travels
// between the two but the row.
func TestARevocationOnOneReplicaIsReadOnAnother(t *testing.T) {
	a, _, db := standingReplica(t)
	if a == nil {
		return
	}
	b, _, _ := standingReplica(t)
	ctx := context.Background()
	user := standingPerson(t, a, db, "writer")
	sid := standingSessionRow(t, a, db, user)

	// B reads first, twice: if anything on B caches this, it is warm now.
	for i := 0; i < 2; i++ {
		found, revoked, _, err := b.SessionRevocation(ctx, sid)
		if err != nil || !found || revoked {
			t.Fatalf("replica B before the revocation: found=%v revoked=%v err=%v", found, revoked, err)
		}
	}
	if err := a.RevokeAuthSession(ContextWithSystemActor(ctx), sid, "user_action"); err != nil {
		t.Fatal(err)
	}
	for name, spelled := range map[string]string{"bare": sid, "canonical": "v1:identity:authSession:" + sid} {
		found, revoked, reason, err := b.SessionRevocation(ctx, spelled)
		if err != nil || !found || !revoked {
			t.Fatalf("replica B after replica A revoked (%s id): found=%v revoked=%v err=%v -- the revocation did not cross", name, found, revoked, err)
		}
		if reason != "user_action" {
			t.Errorf("reason = %q, want user_action", reason)
		}
	}
}

// THE COUNTER MOVES ON A ROLE CHANGE, AND A DEACTIVATED PERSON IS NOBODY.
//
// Both are read by a different replica from the one that wrote them. The
// second half is the fact two fixes rest on: the lookup every mint path uses
// (userByIdSystem) returns active people only, so "found nobody" is what a
// suspension looks like from the outside.
func TestAPersonsStandingFollowsTheirRowAcrossReplicas(t *testing.T) {
	a, engineA, db := standingReplica(t)
	if a == nil {
		return
	}
	b, _, _ := standingReplica(t)
	ctx := context.Background()
	user := standingPerson(t, a, db, "admin")

	active, epoch, err := b.PersonStanding(ctx, user)
	if err != nil || !active || epoch != 0 {
		t.Fatalf("a new person: active=%v epoch=%d err=%v, want active at 0", active, epoch, err)
	}

	// A role change through replica A. Nothing here names the counter: the
	// store raises it (component/memql/account_authority_store.go).
	updateStandingPerson(t, engineA, user, map[string]any{"role": "writer"})
	active, epoch, err = b.PersonStanding(ctx, user)
	if err != nil || !active || epoch != 1 {
		t.Fatalf("after a role change on replica A, replica B reads active=%v epoch=%d err=%v, want active at 1", active, epoch, err)
	}
	// A write that does not change the role leaves it alone.
	updateStandingPerson(t, engineA, user, map[string]any{"displayName": "Renamed"})
	if _, epoch, _ = b.PersonStanding(ctx, user); epoch != 1 {
		t.Fatalf("a profile edit moved the counter to %d", epoch)
	}

	// Deactivated, the way suspension does it.
	updateStandingPerson(t, engineA, user, map[string]any{"active": false, "suspendedAt": time.Now().UTC().Format(time.RFC3339Nano), "suspendedReason": "left"})
	active, _, err = b.PersonStanding(ctx, user)
	if err != nil || active {
		t.Fatalf("a deactivated person reads active=%v err=%v on replica B", active, err)
	}
	if row, err := b.LookupUserById(ctx, user); err != nil || row != nil {
		t.Fatalf("the lookup the mint paths use found a deactivated person: %v %v", row, err)
	}

	// Lifted: they stand again, at the counter they left with.
	updateStandingPerson(t, engineA, user, map[string]any{"active": true, "suspendedAt": "", "suspendedReason": ""})
	active, epoch, err = b.PersonStanding(ctx, user)
	if err != nil || !active || epoch != 1 {
		t.Fatalf("after the suspension is lifted: active=%v epoch=%d err=%v", active, epoch, err)
	}

	if active, _, err := b.PersonStanding(ctx, "v1:identity:user:"+id.NewShortId()); err != nil || active {
		t.Errorf("an id nobody has reads active=%v err=%v", active, err)
	}
}

// THE BY-ID READ IS NOT ON THE WIRE. It answers about anybody's session, so a
// caller that did not come from server-side Go is refused by name.
func TestTheSessionByIdReadIsRefusedFromTheWire(t *testing.T) {
	store, engine, db := standingReplica(t)
	if store == nil {
		return
	}
	user := standingPerson(t, store, db, "writer")
	sid := standingSessionRow(t, store, db, user)
	sidJSON, _ := json.Marshal(sid)

	asCaller := auth.ContextWithClientOrigin(auth.ContextWithUserActor(context.Background(), user))
	result, err := engine.Execute(asCaller, "query authSessionByIdSystem(sessionId: "+string(sidJSON)+")")
	if err == nil {
		t.Fatalf("a client-origin call read a session by id: %+v", result)
	}
	if !strings.Contains(err.Error(), "authSessionByIdSystem") {
		t.Errorf("the refusal does not name the construct: %v", err)
	}
}
