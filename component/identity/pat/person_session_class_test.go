package pat

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
)

// person_session_class_test.go -- the JWT path of VerifyToken answers only for
// a person's own session.
//
// Claims has no class field. A token of any other class that came through
// verifyJWT was therefore indistinguishable, to every caller, from the
// person's own session: an app session's subject is its person, a badge
// grant's is the operator who tapped, and Claims would carry that id with
// Source "jwt" and nothing to say what kind of credential it was.
//
// No production caller reaches this path today (both hand it only mql_pat_
// tokens). The refusal is what keeps the first one that does from inheriting
// the confusion.

func TestVerifyTokenAnswersOnlyForAPersonsOwnSessionJWT(t *testing.T) {
	km, err := identity.NewKeyManagerFromSeed(base64.StdEncoding.EncodeToString([]byte("pat-person-session-class-seed!!!")))
	if err != nil {
		t.Fatalf("key manager: %v", err)
	}
	iss, err := identity.NewJWTIssuer(km, identity.Config{BaseURL: "https://identity.test", JWTAudience: "memql-test"})
	if err != nil {
		t.Fatalf("issuer: %v", err)
	}
	v := &Verifier{Issuer: iss}
	ctx := context.Background()
	now := time.Now().UTC()
	const person = "v1:identity:user:pat-class"

	own, _, err := iss.IssueAccessToken(identity.IssueInput{UserId: person, SessionId: "sess-pat-1", Role: "owner"}, now)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	claims, err := v.VerifyToken(ctx, own)
	if err != nil || claims == nil || claims.UserId != person || claims.Source != SourceJWT {
		t.Fatalf("the person's own session must verify: claims %+v, err %v", claims, err)
	}

	must := func(token string, _ time.Time, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return token
	}
	for _, tc := range []struct{ name, token string }{
		{"an app_session token", must(iss.IssueAppSessionAccessToken(identity.ServiceAccountIssueInput{Subject: person, Label: "app-session:run-1"}, now))},
		{"a badge token", must(iss.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{UserId: person, RoleCeiling: "owner", BadgeIdentityId: "v1:identity:identity:bdg-class"}, now))},
		{"a service_account token", must(iss.IssueServiceAccountAccessToken(identity.ServiceAccountIssueInput{Subject: "system:deploy-gate", Label: "deploy-gate"}, now))},
		{"a node token", must(iss.IssueNodeAccessToken(identity.NodeIssueInput{IdentityId: "v1:identity:identity:node-token-1", NodeId: "bff-1", NodeType: "bff"}, now))},
		{"a token of a class nobody defined", must(iss.IssueAccessToken(identity.IssueInput{UserId: person, SessionId: "sess-pat-1", Role: "owner", Class: "a-class-nobody-defined"}, now))},
	} {
		claims, err := v.VerifyToken(ctx, tc.token)
		if err == nil || claims != nil {
			who := "nobody"
			if claims != nil {
				who = claims.UserId
			}
			t.Errorf("%s: answered %+v (err %v); Claims cannot say what class it was, so the caller would take it for %s's own session",
				tc.name, claims, err, who)
		}
	}
}
