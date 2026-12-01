package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/refresh"
)

// refresh_deactivated_db_test.go -- a refresh does not mint for a person who
// has been deactivated, over the real rotator, the real engine and a real
// database.
//
// POSTGRES-GATED BECAUSE THE FAULT LIVED BETWEEN TWO FILES. The rotator
// treated the person's row as optional ("a lookup hiccup must not turn a
// valid refresh into a 401"); the query behind it returns active people
// only. Neither was wrong alone. Together, deactivating somebody changed what
// their next token carried and not whether they got one: a suspended person
// refreshed for as long as the session's own limits allowed, up to 90 days,
// and every node admitted those tokens as the person's own id.
//
// A fake engine answers whatever the test tells it to. What is proved here is
// what the real one answers after a real deactivation, on a different replica
// from the one that made it.

// aRefreshDoesNotMintForADeactivatedPerson runs on the two replicas of
// TestAChangeMadeThroughOneReplicaHoldsOnAnother: a is where the operator
// suspends, b is where the refresh arrives.
func aRefreshDoesNotMintForADeactivatedPerson(t *testing.T, cluster *standingCluster, a, b *standingNode) {
	user := a.person(t, "admin")

	// A session with a refresh token, as a sign-in leaves it.
	system := identity.ContextWithSystemActor(context.Background())
	sid, _ := identity.NewRandomId("")
	refreshPlain, refreshHash, err := refresh.NewRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	t.Cleanup(func() {
		_, _ = a.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:authSession' AND id IN (?, ?)`,
			sid, "v1:identity:authSession:"+sid)
		_, _ = a.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:authActivity' AND payload->>'sessionId' IN (?, ?)`,
			sid, "v1:identity:authSession:"+sid)
	})
	if err := a.store.CreateAuthSession(system, sid, user, identity.HashSessionToken("first-"+sid), "bff_exchange", user, "", "Firefox on Linux", expires); err != nil {
		t.Fatal(err)
	}
	if err := a.store.RotateAuthSession(system, sid, refreshHash, "", expires); err != nil {
		t.Fatal(err)
	}

	// The rotator as the identity node builds it, on replica B: the real
	// store, and the real activity sink behind the audit logger.
	rotator := &refresh.Rotator{
		Cfg:    identity.Config{Enabled: true, BaseURL: cluster.feedURL, JWTAudience: "memql"},
		Store:  b.store,
		Issuer: cluster.issuer,
		Logger: b.app.Logger,
		Audit: &identity.SlogAuditLogger{
			Logger:   b.app.Logger,
			DB:       &identity.EngineAuditSink{Engine: b.app.engine, Logger: b.app.Logger},
			Activity: &identity.ActivitySink{Engine: b.app.engine, Logger: b.app.Logger},
		},
	}
	present := refresh.RotateInput{PresentedRefreshToken: refreshPlain, SourceIP: "203.0.113.7", UserAgent: "Mozilla/5.0"}

	// Deactivated through replica A, the way suspension writes it.
	a.deactivate(t, user)

	res, err := rotator.Rotate(system, present)
	if !errors.Is(err, refresh.ErrPersonInactive) || res != nil {
		if res != nil {
			claims, _ := cluster.issuer.VerifyAccessToken(res.AccessToken, time.Now().UTC())
			t.Fatalf("a refresh minted for a deactivated person: sub=%q sid=%q role=%q", claims.Subject, claims.SessionId, claims.Role)
		}
		t.Fatalf("Rotate = %v, want ErrPersonInactive", err)
	}

	// The session row is left as it was: not rotated, not revoked.
	row, err := b.store.LookupAuthSessionByRefreshTokenHash(system, refreshHash)
	if err != nil || row == nil {
		t.Fatalf("the refresh token no longer resolves to the session (%v %v): a refused refresh rotated it", row, err)
	}
	if !row.RevokedAt.IsZero() {
		t.Error("the session was revoked; suspension is reversible and this path must leave the row alone")
	}

	// The refusal is on the person's own sign-in activity, with its reason.
	// Read as a cluster owner would, since the person can no longer sign in
	// to read their own.
	blocked := refusalsRecorded(t, b, sid)
	if len(blocked) != 1 {
		t.Fatalf("recorded %d refusal(s) for the session on the sign-in activity, want 1: %+v", len(blocked), blocked)
	}
	if got := blocked[0]["failureReason"]; got != "person_inactive" {
		t.Errorf("failureReason = %v, want person_inactive", got)
	}
	if got, _ := blocked[0]["actorUserId"].(string); got == "" || !sameTail(got, user) {
		t.Errorf("actorUserId = %q, want the person (%q): the row is theirs", got, user)
	}
	if blocked[0]["outcome"] != "blocked" || blocked[0]["sourceIP"] != "203.0.113.7" {
		t.Errorf("recorded outcome=%v sourceIP=%v", blocked[0]["outcome"], blocked[0]["sourceIP"])
	}

	// Lifted through A: the same refresh token works on B, and the token it
	// mints carries the person's row as it is now.
	a.change(t, user, map[string]any{"active": true, "suspendedAt": "", "suspendedReason": ""})
	res, err = rotator.Rotate(system, present)
	if err != nil || res == nil {
		t.Fatalf("after the suspension was lifted, Rotate = (%v, %v)", res, err)
	}
	claims, err := cluster.issuer.VerifyAccessToken(res.AccessToken, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if claims.Role != "admin" || claims.Email == "" || !sameTail(claims.Subject, user) {
		t.Errorf("the new token carries role=%q email=%q sub=%q, want the person's row", claims.Role, claims.Email, claims.Subject)
	}
	// And that token stands on a node, which a token with no role and no
	// counter would not once the counter has ever moved.
	if got, reached := b.get("/memql/query", res.AccessToken, nil); got.Code != 200 || !reached {
		t.Errorf("the refreshed token was refused by the node: status %d %s", got.Code, got.Body)
	}
}

// refusalsRecorded reads the blocked refreshes recorded for a session.
func refusalsRecorded(t *testing.T, n *standingNode, sid string) []map[string]any {
	t.Helper()
	var rows []struct {
		Payload map[string]any `bun:"payload,type:jsonb"`
	}
	err := n.db.NewSelect().Table("MemoryNodes").Column("payload").
		Where("concept = 'v1:identity:authActivity'").
		Where("payload->>'action' = 'session_refresh_blocked'").
		Where("payload->>'sessionId' IN (?, ?)", sid, "v1:identity:authSession:"+sid).
		Scan(context.Background(), &rows)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Payload)
	}
	return out
}

// sameTail compares two spellings of one id by their short id.
func sameTail(a, b string) bool {
	tail := func(s string) string {
		for i := len(s) - 1; i >= 0; i-- {
			if s[i] == ':' {
				return s[i+1:]
			}
		}
		return s
	}
	return tail(a) != "" && tail(a) == tail(b)
}
