package http

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/work"
)

// A signed assertion crosses two identity replicas. The authority is read from
// the native plan store and redeemed inside the work decision's transaction.
func TestGoalPlanApprovalRequiresCurrentReviewedArtifactAndUserVerification(t *testing.T) {
	db := passkeyReplicaDB(t)
	ctx := context.Background()
	run := "goal-proof-test-" + rand.Text()
	approval := "approval-" + run
	owner := "person-" + run
	userID := "v1:identity:user:" + owner

	a := newHTTPSoftwareAuthenticator(t)
	a.origin = "https://os.test"
	a.signCount = 1
	first, e := newPasskeyLoginServer(t, loginPasskeyRow(a, userID, 0, true))
	second, f := newPasskeyLoginServer(t, loginPasskeyRow(a, userID, 0, true))
	// The two parents are a product's own page and its sandbox, as a product
	// that fronts its deployable registers them: one client that declares
	// the deployable, a callback on each page, and the catalog knowing the
	// deployable itself. Each page is signed in to its own Work destination,
	// and a plan is approved on the session of the page that asks.
	const canonical, sandbox = "https://canvas.test", "https://test--canvas-app.test"
	sessions := map[string]string{canonical: "site:installed-canvas:production", sandbox: "site:installed-canvas:sandbox"}
	servers := map[*Server]*httptest.Server{}
	for _, pair := range []struct {
		s *Server
		e *passkeyLoginEngine
	}{{first, e}, {second, f}} {
		pair.s.Cfg.PlanFrameOrigin = canonical
		pair.s.Cfg.PlanFrameOrigins = []string{sandbox}
		pair.s.Cfg.RegisteredClients = append(pair.s.Cfg.RegisteredClients, identity.RegisteredClient{
			ClientId: "canvas", Site: "canvas-app", RedirectURIs: []string{canonical + "/auth/callback", sandbox + "/auth/callback"},
		})
		pair.s.WorkSites = planFrameSites{}
		pair.e.user["id"] = userID
		pair.e.user["active"] = true
		pair.s.Store.Engine = callkeyBrowserEngine{pair.e}
		pair.s.ChallengeBackend = nil
		pair.s.Store.DirectDB = func() *sql.DB { return db }
		mux := http.NewServeMux()
		pair.s.Mount(mux)
		server := httptest.NewTLSServer(mux)
		servers[pair.s] = server
		t.Cleanup(server.Close)
	}
	subject := map[string]any{"firstUseAcknowledgementRequired": true, "firstUseDisclosure": work.GoalFirstUseDisclosure, "reviewType": work.GoalExecutionReview, "ownerUserId": owner, "steps": []any{map[string]any{"title": "Review contacts"}}}
	digest := work.ArtifactHash(subject)
	subjectJSON, err := json.Marshal(subject)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO memql_goal_plan_reviews (run_id,owner_user_id,goal_id,approval_id,revision,artifact_hash,subject) VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb)`, run, owner, "goal-"+run, approval, "rev", digest, string(subjectJSON))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM memql_goal_plan_reviews WHERE run_id=$1", run)
		_, _ = db.ExecContext(ctx, "DELETE FROM memql_goal_passkey_proofs WHERE approval_id=$1", approval)
	})
	postAs := func(s *Server, endpoint string, body any, origin, cookie, destination string) *httptest.ResponseRecorder {
		t.Helper()
		token, _, err := s.Issuer.IssueAccessToken(identity.IssueInput{UserId: userID, SessionId: "fixture-session", WorkScope: destination}, time.Now().UTC())
		require.NoError(t, err)
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		server := servers[s]
		req, err := http.NewRequest(http.MethodPost, server.URL+"/auth/webauthn/goal-plan/"+endpoint, bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", origin)
		req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: cookie})
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		rec := httptest.NewRecorder()
		for k, values := range resp.Header {
			for _, value := range values {
				rec.Header().Add(k, value)
			}
		}
		rec.WriteHeader(resp.StatusCode)
		_, err = io.Copy(rec.Body, resp.Body)
		require.NoError(t, err)
		return rec
	}
	// post asks as the page at `origin` does: on the session for that page's
	// own destination, which for MemQL OS and for an origin nobody registered
	// is a MemQL OS session.
	post := func(s *Server, endpoint string, body any, origin, cookie string) *httptest.ResponseRecorder {
		t.Helper()
		return postAs(s, endpoint, body, origin, cookie, sessions[origin])
	}
	const origin, cookie = "https://os.test", "local-fixture-cookie"
	beginBody := map[string]any{"approvalId": approval, "artifactHash": digest, "acknowledged": false}
	review := post(first, "review", beginBody, origin, cookie)
	require.Equal(t, http.StatusOK, review.Code, review.Body.String())
	require.Contains(t, review.Body.String(), "Review contacts")
	require.Contains(t, review.Body.String(), `"needsAcknowledgement":true`)
	require.NotContains(t, review.Body.String(), "challengeId")
	require.NotContains(t, review.Body.String(), `"proof":`)
	require.Equal(t, http.StatusForbidden, post(first, "begin", beginBody, "https://other.test", cookie).Code)
	require.Equal(t, http.StatusForbidden, post(first, "begin", beginBody, origin, "").Code)
	require.Equal(t, http.StatusConflict, post(first, "begin", beginBody, origin, cookie).Code)
	beginBody["acknowledged"] = true
	begin := post(first, "begin", beginBody, origin, cookie)
	require.Equal(t, http.StatusOK, begin.Code, begin.Body.String())
	require.Contains(t, begin.Body.String(), "Review contacts")
	ch := decodeLoginBegin(t, begin)
	response := WebAuthnLoginFinishRequest{ChallengeId: ch.ChallengeId, Credential: a.assert(ch.RequestOptions.Response.Challenge.String(), userID)}
	_, err = db.ExecContext(ctx, "UPDATE memql_goal_plan_reviews SET artifact_hash=$1 WHERE run_id=$2", strings.Repeat("b", 64), run)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, post(second, "finish", response, origin, cookie).Code)
	_, err = db.ExecContext(ctx, "UPDATE memql_goal_plan_reviews SET artifact_hash=$1 WHERE run_id=$2", digest, run)
	require.NoError(t, err)
	begin = post(first, "begin", beginBody, origin, cookie)
	require.Equal(t, http.StatusOK, begin.Code, begin.Body.String())
	ch = decodeLoginBegin(t, begin)
	response = WebAuthnLoginFinishRequest{ChallengeId: ch.ChallengeId, Credential: a.assert(ch.RequestOptions.Response.Challenge.String(), userID)}
	// Both replicas receive the exact same valid assertion at once.
	var results [2]*httptest.ResponseRecorder
	var group sync.WaitGroup
	for n, replica := range []*Server{first, second} {
		group.Add(1)
		go func() { defer group.Done(); results[n] = post(replica, "finish", response, origin, cookie) }()
	}
	group.Wait()
	require.NotNil(t, results[0])
	require.NotNil(t, results[1])
	require.NotEqual(t, results[0].Code == http.StatusOK, results[1].Code == http.StatusOK)
	finish := results[0]
	if finish.Code != http.StatusOK {
		finish = results[1]
	}
	require.Equal(t, "no-store", finish.Header().Get("Cache-Control"))
	var result struct{ Proof string }
	require.NoError(t, json.Unmarshal(finish.Body.Bytes(), &result))
	require.NotEmpty(t, result.Proof)
	require.NotEqual(t, http.StatusOK, post(second, "finish", response, origin, cookie).Code)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	bindings := []struct {
		owner, approval, digest string
		acknowledged            bool
	}{
		{"other", approval, digest, true},
		{owner, "other", digest, true},
		{owner, approval, strings.Repeat("b", 64), true},
		{owner, approval, digest, false},
	}
	for _, different := range bindings {
		err := goalproof.Consume(ctx, tx, result.Proof, different.owner, different.approval, different.digest, different.acknowledged)
		require.ErrorIs(t, err, goalproof.ErrInvalid)
	}
	require.NoError(t, goalproof.Consume(ctx, tx, result.Proof, owner, approval, digest, true))
	require.NoError(t, tx.Rollback())
	// The rollback above restored the receipt. Two competing approvals can
	// claim it only once, including when both are eligible.
	var claims [2]error
	for n := range claims {
		group.Add(1)
		go func() {
			defer group.Done()
			claim, e := db.BeginTx(ctx, nil)
			if e != nil {
				claims[n] = e
				return
			}
			defer claim.Rollback()
			e = goalproof.Consume(ctx, claim, result.Proof, owner, approval, digest, true)
			if e == nil {
				e = claim.Commit()
			}
			claims[n] = e
		}()
	}
	group.Wait()
	require.NotEqual(t, claims[0] == nil, claims[1] == nil)
	require.True(t, errors.Is(claims[0], goalproof.ErrInvalid) || errors.Is(claims[1], goalproof.ErrInvalid))
	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.ErrorIs(t, goalproof.Consume(ctx, tx, result.Proof, owner, approval, digest, true), goalproof.ErrInvalid)
	require.NoError(t, tx.Rollback())
	// The review stays in the named parent while its signed press runs on
	// identity. Both replicas must agree on the parent selected at begin,
	// including when the other origin is a registered client as well.
	a.origin = passkeyTestOrigin
	for _, tc := range []struct {
		beginOrigin, finishOrigin, top string
		valid                          bool
	}{
		{sandbox, sandbox, canonical, false},
		{sandbox, canonical, sandbox, false},
		{canonical, origin, canonical, false},
		{origin, canonical, canonical, false},
		{canonical, canonical, canonical, true},
		{sandbox, sandbox, sandbox, true},
	} {
		begin := post(first, "begin", beginBody, tc.beginOrigin, cookie)
		require.Equal(t, http.StatusOK, begin.Code, begin.Body.String())
		ch := decodeLoginBegin(t, begin)
		a.signCount++
		response := WebAuthnLoginFinishRequest{ChallengeId: ch.ChallengeId, Credential: a.assertFromFrame(ch.RequestOptions.Response.Challenge.String(), userID, tc.top)}
		finished := post(second, "finish", response, tc.finishOrigin, cookie)
		if tc.valid {
			require.Equal(t, http.StatusOK, finished.Code, finished.Body.String())
			require.Contains(t, finished.Body.String(), `"proof"`)
		} else {
			require.NotEqual(t, http.StatusOK, finished.Code)
		}
	}
	// The session is the page's own, on both replicas and at every step. A
	// MemQL OS session presented by the product's page is refused, and so is
	// the product's session presented by MemQL OS or by its own sandbox.
	for _, wrong := range []struct{ page, session string }{
		{canonical, ""},
		{sandbox, ""},
		{origin, sessions[canonical]},
		{sandbox, sessions[canonical]},
		{canonical, sessions[sandbox]},
	} {
		for _, endpoint := range []string{"review", "begin", "finish"} {
			for _, replica := range []*Server{first, second} {
				refused := postAs(replica, endpoint, beginBody, wrong.page, cookie, wrong.session)
				require.Equal(t, http.StatusUnauthorized, refused.Code, "%s from %s on a session for %q: %s", endpoint, wrong.page, wrong.session, refused.Body.String())
			}
		}
	}
	a.origin = origin
	// Another open first-use plan was approved while this one waited.
	_, err = db.ExecContext(ctx, "INSERT INTO memql_goal_plan_acks(owner_user_id) VALUES($1)", owner)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), "DELETE FROM memql_goal_plan_acks WHERE owner_user_id=$1", owner)
	})
	beginBody["acknowledged"] = false
	review = post(first, "review", beginBody, origin, cookie)
	require.Equal(t, http.StatusOK, review.Code)
	require.Contains(t, review.Body.String(), `"firstUseAcknowledgementRequired":true`, review.Body.String())
	require.Contains(t, review.Body.String(), `"needsAcknowledgement":false`)
	require.Equal(t, http.StatusOK, post(first, "begin", beginBody, origin, cookie).Code)
}

// planFrameSites is a site catalog that knows one deployable, the one the
// product in this file fronts.
type planFrameSites struct{}

func (planFrameSites) SiteByHostname(_ context.Context, hostname string) (*identity.WorkSite, error) {
	if hostname == "canvas-app.test" {
		return &identity.WorkSite{ID: "installed-canvas", Hostname: hostname, Kind: "spa", Status: "live"}, nil
	}
	return nil, nil
}

func (planFrameSites) SiteForCustomDomain(context.Context, string) (*identity.WorkSite, error) {
	return nil, nil
}
