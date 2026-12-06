package refresh

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"google.golang.org/protobuf/types/known/structpb"
)

// rotate_test.go covers what the rotator WRITES, which until memql#4328 was
// covered only indirectly through the HTTP handler and not at all for the
// grace-window path.
//
// Three things are under test and they are easy to conflate:
//   - which LOG a row lands on (audit vs activity),
//   - whether the row names its actor (memql#4327 -- the Trail's actor column
//     was blank for every rotation),
//   - and reuse detection (memql#4329), which is a lookup on the retired hash
//     that the activity row is what records.

const (
	testSessionId = "v1:identity:authSession:sess-1"
	testUserId    = "v1:identity:user:owner-1"
	testUserEmail = "owner@example.com"
	testUserRole  = "owner"
)

// rotateFakeEngine answers the reads and writes the rotation path drives.
// Query strings are matched by construct name; nothing here parses MemQL, so
// the parse-level coverage lives in component/identity/activity_sink_test.go
// and component/grpc/render_query_args_parse_test.go instead.
type rotateFakeEngine struct {
	mu sync.Mutex

	curHash  string
	prevHash string
	prevAt   time.Time
	revoked  bool

	// retiredHashes maps a retired refresh-token hash to the session it
	// belonged to -- what an authActivity row records, seen from the lookup's
	// side.
	retiredHashes map[string]string

	rotations      int
	revokeCalls    []string // revokedReason per call
	activityLookup []string // hashes looked up

	// personInactive makes the person lookup return nobody, which is what
	// userByIdSystem returns for a person who was suspended or removed: the
	// query selects active people only.
	personInactive bool
	// personLookupErr makes the person lookup fail outright.
	personLookupErr error
}

func (f *rotateFakeEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	empty := &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}

	switch {
	case strings.Contains(q, "authSessionByRefreshTokenHash("):
		if extractArg(q, "refreshTokenHash") != f.curHash || f.curHash == "" {
			return empty, nil
		}
		return f.sessionBundle(), nil

	case strings.Contains(q, "authSessionByPreviousRefreshTokenHash("):
		if extractArg(q, "previousRefreshTokenHash") != f.prevHash || f.prevHash == "" {
			return empty, nil
		}
		return f.sessionBundle(), nil

	case strings.Contains(q, "authActivityByRetiredHash("):
		hash := extractArg(q, "retiredTokenHash")
		f.activityLookup = append(f.activityLookup, hash)
		sess, ok := f.retiredHashes[hash]
		if !ok {
			return empty, nil
		}
		node := &memqlv1.MemoryNode{
			Id: "v1:identity:authActivity:act-1",
			Payload: &structpb.Struct{Fields: map[string]*structpb.Value{
				"id":               structpb.NewStringValue("v1:identity:authActivity:act-1"),
				"sessionId":        structpb.NewStringValue(sess),
				"actorUserId":      structpb.NewStringValue(testUserId),
				"retiredTokenHash": structpb.NewStringValue(hash),
				"occurredAt":       structpb.NewStringValue("2026-08-23T09:00:00Z"),
			}},
		}
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: []*memqlv1.MemoryNode{node}}}, nil

	case strings.Contains(q, "rotateAuthSession("):
		f.rotations++
		if f.retiredHashes == nil {
			f.retiredHashes = map[string]string{}
		}
		if prev := extractArg(q, "previousRefreshTokenHash"); prev != "" {
			f.retiredHashes[prev] = testSessionId
		}
		f.prevHash = extractArg(q, "previousRefreshTokenHash")
		f.prevAt = time.Now().UTC()
		f.curHash = extractArg(q, "newRefreshTokenHash")
		return empty, nil

	case strings.Contains(q, "revokeAuthSession("):
		f.revoked = true
		f.revokeCalls = append(f.revokeCalls, extractArg(q, "revokedReason"))
		return empty, nil

	case strings.Contains(q, "userByIdSystem(") || strings.Contains(q, "userById("):
		if f.personLookupErr != nil {
			return nil, f.personLookupErr
		}
		if f.personInactive {
			return empty, nil
		}
		node := &memqlv1.MemoryNode{
			Id: testUserId,
			Payload: &structpb.Struct{Fields: map[string]*structpb.Value{
				"id":           structpb.NewStringValue(testUserId),
				"primaryEmail": structpb.NewStringValue(testUserEmail),
				"role":         structpb.NewStringValue(testUserRole),
				"active":       structpb.NewBoolValue(true),
			}},
		}
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: []*memqlv1.MemoryNode{node}}}, nil
	}
	return empty, nil
}

func (f *rotateFakeEngine) sessionBundle() *memqlengine.ExecuteResult {
	fields := map[string]*structpb.Value{
		"id":                       structpb.NewStringValue(testSessionId),
		"userId":                   structpb.NewStringValue(testUserId),
		"refreshTokenHash":         structpb.NewStringValue(f.curHash),
		"previousRefreshTokenHash": structpb.NewStringValue(f.prevHash),
		"clientLabel":              structpb.NewStringValue("Firefox on Linux"),
	}
	if !f.prevAt.IsZero() {
		fields["previousRotatedAt"] = structpb.NewStringValue(f.prevAt.Format(time.RFC3339Nano))
	}
	if f.revoked {
		fields["revokedAt"] = structpb.NewStringValue(time.Now().UTC().Format(time.RFC3339Nano))
	}
	node := &memqlv1.MemoryNode{Id: testSessionId, Payload: &structpb.Struct{Fields: fields}}
	return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: []*memqlv1.MemoryNode{node}}}
}

// extractArg reads `name: "value"` out of a rendered call.
func extractArg(q, name string) string {
	i := strings.Index(q, name+`: "`)
	if i < 0 {
		return ""
	}
	rest := q[i+len(name)+3:]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

type recordingAudit struct {
	mu     sync.Mutex
	events []identity.AuditEvent
}

func (r *recordingAudit) Log(_ context.Context, ev identity.AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recordingAudit) onStream(s identity.AuditStream) []identity.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []identity.AuditEvent
	for _, ev := range r.events {
		if ev.Stream == s {
			out = append(out, ev)
		}
	}
	return out
}

func newRotator(t *testing.T, eng *rotateFakeEngine) (*Rotator, *recordingAudit) {
	t.Helper()
	dir := t.TempDir()
	km, err := identity.NewKeyManager(dir, "")
	if err != nil {
		t.Fatalf("key manager: %v", err)
	}
	if err := km.Load(); err != nil {
		t.Fatalf("load keys: %v", err)
	}
	cfg := identity.Config{Enabled: true, BaseURL: "https://identity.test", JWTAudience: "memql", KeyDir: dir}
	iss, err := identity.NewJWTIssuer(km, cfg)
	if err != nil {
		t.Fatalf("issuer: %v", err)
	}
	audit := &recordingAudit{}
	return &Rotator{
		Cfg:    cfg,
		Store:  &identity.Store{Engine: eng},
		Issuer: iss,
		Audit:  audit,
	}, audit
}

func seedSession(t *testing.T) (*rotateFakeEngine, string) {
	t.Helper()
	plain, hash, err := NewRefreshToken()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return &rotateFakeEngine{curHash: hash, retiredHashes: map[string]string{}}, plain
}

// A rotation is a MECHANIC: one activity row, no audit row. That split is the
// whole point of memql#4328 -- the operator's Audit Trail is a generic concept
// walk over auditEvent with no filter of any kind, so a mechanic on that log is
// a mechanic in the operator's face.
func TestRotationWritesActivityNotAudit(t *testing.T) {
	eng, plain := seedSession(t)
	r, audit := newRotator(t, eng)

	if _, err := r.Rotate(context.Background(), RotateInput{
		PresentedRefreshToken: plain,
		SourceIP:              "203.0.113.7",
		UserAgent:             "Mozilla/5.0",
	}); err != nil {
		t.Fatalf("Rotate: %v", err)
	}

	if got := audit.onStream(identity.StreamAudit); len(got) != 0 {
		t.Errorf("a rotation wrote %d audit row(s): %+v", len(got), got)
	}
	activity := audit.onStream(identity.StreamActivity)
	if len(activity) != 1 {
		t.Fatalf("a rotation wrote %d activity row(s), want 1", len(activity))
	}
	ev := activity[0]
	if ev.Action != "session_refreshed" {
		t.Errorf("action = %q, want session_refreshed", ev.Action)
	}
	if ev.Outcome != identity.AuditOutcomeSuccess {
		t.Errorf("outcome = %q, want success", ev.Outcome)
	}
	// memql#4327: the Trail's actor column was blank on every rotation.
	if ev.ActorEmail != testUserEmail || ev.ActorRole != testUserRole {
		t.Errorf("actor = (%q, %q), want (%q, %q) -- the row must name who refreshed",
			ev.ActorEmail, ev.ActorRole, testUserEmail, testUserRole)
	}
	if ev.ActorUserId != testUserId {
		t.Errorf("actorUserId = %q, want %q", ev.ActorUserId, testUserId)
	}
	if ev.ClientLabel != "Firefox on Linux" {
		t.Errorf("clientLabel = %q, want the session's label", ev.ClientLabel)
	}
	// memql#4328/#4329: the retired hash is what reuse detection keys on. A
	// rotation that does not record it makes the detection blind.
	if ev.RetiredHash == "" {
		t.Error("the rotation recorded no retiredTokenHash, so a replay of the token it just " +
			"retired would be indistinguishable from a stale cookie")
	}
	if ev.SourceIP != "203.0.113.7" || ev.UserAgent != "Mozilla/5.0" {
		t.Errorf("source = (%q, %q), want the presenting IP and UA", ev.SourceIP, ev.UserAgent)
	}
}

// A refusal is a mechanic too.
func TestBlockedRotationWritesActivity(t *testing.T) {
	eng := &rotateFakeEngine{curHash: "not-the-presented-hash", retiredHashes: map[string]string{}}
	r, audit := newRotator(t, eng)

	plain, _, err := NewRefreshToken()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Rotate = %v, want ErrSessionNotFound", err)
	}
	if got := audit.onStream(identity.StreamAudit); len(got) != 0 {
		t.Errorf("a blocked rotation wrote %d audit row(s)", len(got))
	}
	activity := audit.onStream(identity.StreamActivity)
	if len(activity) != 1 || activity[0].Action != "session_refresh_blocked" {
		t.Fatalf("activity = %+v, want one session_refresh_blocked", activity)
	}
	if activity[0].FailureReason != "session_not_found" {
		t.Errorf("failureReason = %q, want session_not_found", activity[0].FailureReason)
	}
	// It must NOT be a reuse: nothing ever retired this hash.
	if eng.revoked {
		t.Error("a token that was never issued revoked a session -- reuse detection must only " +
			"fire on a hash some rotation actually retired")
	}
}

// The grace window is the SPA-hard-refresh race, and it was slog-only. It is a
// legitimate mid-rotation retry and must never read as reuse.
func TestGraceWindowAcceptWritesItsOwnActivityRow(t *testing.T) {
	eng, plain := seedSession(t)
	r, audit := newRotator(t, eng)

	// First rotation moves the hash forward; `plain` is now the PREVIOUS one.
	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain}); err != nil {
		t.Fatalf("first Rotate: %v", err)
	}
	// The client aborted before receiving the new cookie and retries with the
	// old token, inside the 30s window.
	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain}); err != nil {
		t.Fatalf("grace-window Rotate: %v", err)
	}

	var grace int
	for _, ev := range audit.onStream(identity.StreamActivity) {
		if ev.Action == "grace_window_accept" {
			grace++
			if ev.Outcome != identity.AuditOutcomeSuccess {
				t.Errorf("grace_window_accept outcome = %q, want success", ev.Outcome)
			}
		}
	}
	if grace != 1 {
		t.Fatalf("wrote %d grace_window_accept row(s), want 1", grace)
	}
	if eng.revoked {
		t.Fatal("a grace-window retry revoked the session -- it is a legitimate retry, never reuse")
	}
}

// THE EVENT THAT WAS MISSING (memql#4329). A replay of a token some rotation
// retired is not a stale cookie: it means the token reached someone else.
func TestReplayOfARetiredTokenRevokesTheSession(t *testing.T) {
	eng, plain := seedSession(t)
	r, audit := newRotator(t, eng)

	var notices []SecurityNoticeInput
	r.SecurityNotice = func(_ context.Context, in SecurityNoticeInput) {
		notices = append(notices, in)
	}

	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain}); err != nil {
		t.Fatalf("first Rotate: %v", err)
	}
	// Age the grace window out, so the retry path is closed and the replay is
	// judged on the retired-hash lookup alone.
	eng.mu.Lock()
	eng.prevAt = time.Now().Add(-time.Hour)
	eng.mu.Unlock()

	_, err := r.Rotate(context.Background(), RotateInput{
		PresentedRefreshToken: plain,
		SourceIP:              "198.51.100.9",
		UserAgent:             "curl/8.0",
	})
	if !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("replay returned %v, want ErrTokenMismatch", err)
	}
	if !eng.revoked {
		t.Fatal("the session was not revoked on a detected replay")
	}
	if len(eng.revokeCalls) != 1 || eng.revokeCalls[0] != "reuse_detected" {
		t.Errorf("revokedReason = %v, want [reuse_detected]", eng.revokeCalls)
	}

	// The SIGNAL goes to the audit log, not the activity log: it is a security
	// decision, and it is exactly the kind of row the Trail exists for.
	signals := audit.onStream(identity.StreamAudit)
	var found *identity.AuditEvent
	for i := range signals {
		if signals[i].Action == "refresh_token_reuse_detected" {
			found = &signals[i]
		}
	}
	if found == nil {
		t.Fatalf("no refresh_token_reuse_detected on the audit stream; got %+v", signals)
	}
	if found.Outcome != identity.AuditOutcomeBlocked {
		t.Errorf("outcome = %q, want blocked", found.Outcome)
	}
	if found.SourceIP != "198.51.100.9" || found.UserAgent != "curl/8.0" {
		t.Errorf("the signal must carry the PRESENTING IP and UA, got (%q, %q)",
			found.SourceIP, found.UserAgent)
	}
	if found.TargetId != testSessionId {
		t.Errorf("targetId = %q, want the revoked session", found.TargetId)
	}
	if _, ok := found.Detail["retiredAt"]; !ok {
		t.Errorf("the signal carries no retiredAt; detail = %v", found.Detail)
	}

	if len(notices) != 1 {
		t.Fatalf("sent %d security notice(s), want 1", len(notices))
	}
	if notices[0].UserId != testUserId || notices[0].SessionId != testSessionId {
		t.Errorf("notice = %+v, want it to name the affected user and session", notices[0])
	}
}

// A token nothing ever issued stays what it was: a stale cookie. Reuse
// detection must not manufacture a security signal out of one.
func TestReplayOfANeverIssuedTokenIsNotReuse(t *testing.T) {
	eng, _ := seedSession(t)
	r, audit := newRotator(t, eng)

	stranger, _, err := NewRefreshToken()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: stranger}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Rotate = %v, want ErrSessionNotFound", err)
	}
	if eng.revoked {
		t.Fatal("an unknown token revoked a session")
	}
	for _, ev := range audit.onStream(identity.StreamAudit) {
		if ev.Action == "refresh_token_reuse_detected" {
			t.Fatal("an unknown token produced a reuse signal")
		}
	}
	// The lookup DID run -- otherwise this test proves nothing about the
	// detection path, only that an unrelated code path stayed quiet.
	if len(eng.activityLookup) == 0 {
		t.Fatal("the retired-hash lookup never ran, so this test could not have detected a reuse")
	}
}

// Detection reaches back exactly as far as the activity retention window. Past
// it the row is gone and the replay is indistinguishable from a stale cookie --
// a documented limit, asserted so it stays a known one.
func TestReplayOlderThanTheActivityWindowFallsBackToSessionNotFound(t *testing.T) {
	eng, plain := seedSession(t)
	r, audit := newRotator(t, eng)

	// TWO rotations, which is what "old" actually looks like: the session row
	// keeps exactly ONE previous hash, so after the second rotation the
	// original token matches neither the current nor the previous hash. A
	// token old enough to have aged out of a 30-day activity window is many
	// more rotations behind than that.
	res, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain})
	if err != nil {
		t.Fatalf("first Rotate: %v", err)
	}
	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: res.RefreshToken}); err != nil {
		t.Fatalf("second Rotate: %v", err)
	}
	eng.mu.Lock()
	// The retention job has pruned the activity rows that recorded the hashes.
	eng.retiredHashes = map[string]string{}
	eng.mu.Unlock()

	if _, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Rotate = %v, want ErrSessionNotFound once the activity row has aged out", err)
	}
	if eng.revoked {
		t.Fatal("the session was revoked with no evidence the hash was ever retired")
	}
	var blocked int
	for _, ev := range audit.onStream(identity.StreamActivity) {
		if ev.Action == "session_refresh_blocked" && ev.FailureReason == "session_not_found" {
			blocked++
		}
	}
	if blocked == 0 {
		t.Error("no session_not_found activity row for the aged-out replay")
	}
}

// A REFRESH DOES NOT MINT FOR A PERSON WHO IS NO LONGER ACTIVE.
//
// It used to. The lookup that supplies the token's role and name returns
// active people only; when it returned nobody the rotator minted anyway, with
// just the two ids. So a suspended person refreshed for as long as the
// session's own limits allowed, and every node admitted those tokens on the
// claims fallback, as the person's own id. This is the test that fails on
// that code: Rotate returned a token and a nil error.
func TestRotationRefusesAPersonWhoIsNoLongerActive(t *testing.T) {
	eng, plain := seedSession(t)
	eng.personInactive = true
	r, audit := newRotator(t, eng)

	res, err := r.Rotate(context.Background(), RotateInput{
		PresentedRefreshToken: plain, SourceIP: "203.0.113.7", UserAgent: "Mozilla/5.0",
	})
	if !errors.Is(err, ErrPersonInactive) {
		t.Fatalf("Rotate = (%v, %v), want ErrPersonInactive and no token", res, err)
	}
	if res != nil {
		t.Fatalf("a refused refresh returned a token: %+v", res)
	}

	// Nothing was rotated: the refresh token is as it was. If the suspension
	// is lifted, a client still holding it can use it.
	if eng.rotations != 0 {
		t.Errorf("the refresh token was rotated %d time(s) on a refused refresh", eng.rotations)
	}
	// And the session was not revoked: suspension is reversible, and whether
	// it ends sessions is the operator's decision, not this path's.
	if eng.revoked || len(eng.revokeCalls) != 0 {
		t.Errorf("the session was revoked (%v); a refusal must leave the row alone", eng.revokeCalls)
	}

	// Recorded on the person's sign-in activity, the way every other refusal
	// here is: a blocked rotation, naming its session, its person and why.
	if got := audit.onStream(identity.StreamAudit); len(got) != 0 {
		t.Errorf("a blocked rotation wrote %d audit row(s); it is a mechanic", len(got))
	}
	activity := audit.onStream(identity.StreamActivity)
	if len(activity) != 1 {
		t.Fatalf("wrote %d activity row(s), want 1: %+v", len(activity), activity)
	}
	ev := activity[0]
	if ev.Action != "session_refresh_blocked" || ev.Outcome != identity.AuditOutcomeBlocked {
		t.Errorf("recorded (%q, %q), want (session_refresh_blocked, blocked)", ev.Action, ev.Outcome)
	}
	if ev.FailureReason != "person_inactive" {
		t.Errorf("failureReason = %q, want person_inactive", ev.FailureReason)
	}
	if ev.ActorUserId != testUserId {
		t.Errorf("actorUserId = %q, want %q: the row is the person's own, so it must name them", ev.ActorUserId, testUserId)
	}
	if ev.TargetId != testSessionId {
		t.Errorf("session = %q, want %q", ev.TargetId, testSessionId)
	}
	if ev.SourceIP != "203.0.113.7" || ev.UserAgent != "Mozilla/5.0" {
		t.Errorf("source = (%q, %q), want the presenting IP and UA", ev.SourceIP, ev.UserAgent)
	}

	t.Run("lifting the suspension lets the same refresh token work", func(t *testing.T) {
		eng.personInactive = false
		res, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain})
		if err != nil || res == nil || res.AccessToken == "" {
			t.Fatalf("Rotate after the suspension was lifted = (%v, %v)", res, err)
		}
	})
}

// A PERSON WHOSE ROW COULD NOT BE READ IS NOT A DEACTIVATED PERSON.
//
// Nothing is known, so nothing is decided: no token, no rotation, no refusal
// on their activity, and an error the caller retries. Treating it as inactive
// would sign somebody out because the database was slow; minting anyway is
// what the fault above was.
func TestRotationDoesNotDecideWhenThePersonCannotBeRead(t *testing.T) {
	eng, plain := seedSession(t)
	eng.personLookupErr = errors.New("statement timeout")
	r, audit := newRotator(t, eng)

	res, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain})
	if err == nil || res != nil {
		t.Fatalf("Rotate = (%v, %v), want an error and no token", res, err)
	}
	for _, sentinel := range []error{ErrPersonInactive, ErrSessionNotFound, ErrSessionRevoked, ErrSessionExpired, ErrTokenMismatch} {
		if errors.Is(err, sentinel) {
			t.Fatalf("an unreadable row was reported as a refusal (%v): the handler would answer 401 and clear the cookie", sentinel)
		}
	}
	if eng.rotations != 0 {
		t.Errorf("the refresh token was rotated on a refresh that minted nothing")
	}
	for _, ev := range audit.onStream(identity.StreamActivity) {
		if ev.Action == "session_refresh_blocked" {
			t.Errorf("a refusal was recorded for a refresh nobody refused: %+v", ev)
		}
	}

	// The row comes back; the same token refreshes.
	eng.personLookupErr = nil
	if res, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain}); err != nil || res == nil {
		t.Fatalf("Rotate once the row can be read = (%v, %v)", res, err)
	}
}

// The token a refresh mints carries what the person's row says NOW: the role
// after a change, and the counter that change raised. That is what makes a
// refresh the cure for a token refused as older than a role change.
func TestRotationStampsThePersonsCurrentRoleAndCounter(t *testing.T) {
	eng, plain := seedSession(t)
	r, _ := newRotator(t, eng)
	res, err := r.Rotate(context.Background(), RotateInput{PresentedRefreshToken: plain})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := r.Issuer.VerifyAccessToken(res.AccessToken, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if claims.Role != testUserRole || claims.Email != testUserEmail {
		t.Errorf("claims carry (%q, %q), want the row's (%q, %q)", claims.Role, claims.Email, testUserRole, testUserEmail)
	}
	if claims.SessionId != testSessionId || claims.Subject != testUserId {
		t.Errorf("claims name (%q, %q), want the session and its person", claims.SessionId, claims.Subject)
	}
}

func TestScopedRefreshPreservesAuthenticatedDestination(t *testing.T) {
	const scope = "site:canvas-id:sandbox"
	plain, hash, err := NewScopedRefreshToken(scope)
	if err != nil {
		t.Fatal(err)
	}
	eng := &rotateFakeEngine{curHash: hash}
	r, _ := newRotator(t, eng)
	ctx := context.Background()
	if _, err := r.Rotate(ctx, RotateInput{PresentedRefreshToken: plain}); !errors.Is(err, identity.ErrDeployableWorkDisabled) || eng.rotations != 0 {
		t.Fatalf("disabled gated rotation %v", err)
	}
	r.Cfg.DeployableWorkEnabled = true
	for _, forged := range []string{strings.Split(plain, ".")[0], strings.ReplaceAll(plain, "sandbox", "production")} {
		if _, err := r.Rotate(ctx, RotateInput{PresentedRefreshToken: forged}); !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("altered refresh accepted: %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		result, err := r.Rotate(ctx, RotateInput{PresentedRefreshToken: plain})
		if err != nil {
			t.Fatal(err)
		}
		if minted := tokenDestination(t, r.Issuer, result.AccessToken); minted != scope {
			t.Fatalf("signed scope after rotate %d: %q, want %q", i, minted, scope)
		}
		if i != 0 {
			plain = result.RefreshToken
		} // repeat the original once inside grace
	}
}

// A refresh credential is rotated only at the destination it was minted for.
//
// The credential carries its destination (the suffix its hash covers), and the
// caller says where the request came from: ExpectedWorkScope is the
// destination of the page's origin, RequireHostedWork says the client that
// asked signs in to deployables only. Neither can GIVE a destination; they can
// only refuse one. Without the check a MemQL OS credential presented by a
// page on a deployable's origin mints an OS access token for that page, and a
// deployable's credential presented on the OS origin mints that deployable's
// token for a page of MemQL OS.
func TestARefreshCredentialRotatesOnlyAtTheDestinationItWasMintedFor(t *testing.T) {
	const studio, studioSandbox, office = "site:installed-studio:production", "site:installed-studio:sandbox", "site:installed-office:production"
	at := func(scope string) *string { return &scope }

	for _, test := range []struct {
		name     string
		minted   string
		expected *string
		hosted   bool
		rotates  bool
	}{
		{"a deployable's credential at its own destination", studio, at(studio), false, true},
		{"a deployable's credential at MemQL OS", studio, at(""), false, false},
		{"a deployable's credential at its sandbox", studio, at(studioSandbox), false, false},
		{"a deployable's credential at another deployable", studio, at(office), false, false},
		{"a deployable's credential with no origin", studio, nil, false, true},
		{"a deployable's credential for a client of deployables", studio, nil, true, true},
		{"an OS credential at MemQL OS", "", at(""), false, true},
		{"an OS credential at a deployable", "", at(studio), false, false},
		{"an OS credential with no origin", "", nil, false, true},
		{"an OS credential for a client of deployables", "", nil, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			plain, hash, err := NewScopedRefreshToken(test.minted)
			if err != nil {
				t.Fatal(err)
			}
			eng := &rotateFakeEngine{curHash: hash, retiredHashes: map[string]string{}}
			r, audit := newRotator(t, eng)
			r.Cfg.DeployableWorkEnabled = true

			result, err := r.Rotate(context.Background(), RotateInput{
				PresentedRefreshToken: plain, ExpectedWorkScope: test.expected, RequireHostedWork: test.hosted,
			})

			if test.rotates {
				if err != nil {
					t.Fatalf("Rotate = %v, want a rotation", err)
				}
				// The destination is the credential's, whatever was expected.
				if minted := tokenDestination(t, r.Issuer, result.AccessToken); minted != test.minted {
					t.Fatalf("the new token is for %q, want %q", minted, test.minted)
				}
				if _, minted, _ := strings.Cut(result.RefreshToken, "."); minted != test.minted {
					t.Fatalf("the new credential is for %q, want %q", minted, test.minted)
				}
				return
			}

			if !errors.Is(err, ErrWrongWorkDestination) || result != nil {
				t.Fatalf("Rotate = %v, %v, want ErrWrongWorkDestination and nothing minted", result, err)
			}
			if eng.rotations != 0 {
				t.Fatal("a refused refresh rotated the credential")
			}
			// Being presented at the wrong place is not evidence of theft: the
			// session stays, and its own destination can still refresh it.
			if eng.revoked {
				t.Fatal("a refresh from the wrong destination revoked the session")
			}
			// The reason is on the person's sign-in activity, as every other
			// blocked refresh is. The answer on the wire names no reason an
			// operator could act on.
			activity := audit.onStream(identity.StreamActivity)
			if len(activity) != 1 || activity[0].Action != "session_refresh_blocked" ||
				activity[0].FailureReason != "wrong_work_destination" ||
				activity[0].ActorUserId != testUserId || activity[0].TargetId != testSessionId {
				t.Fatalf("activity = %+v, want one session_refresh_blocked for wrong_work_destination naming the person and the session", activity)
			}
			if got := audit.onStream(identity.StreamAudit); len(got) != 0 {
				t.Fatalf("a refused refresh wrote %d audit row(s); it is a mechanic", len(got))
			}
		})
	}
}

// tokenDestination verifies a minted access token and says which destination
// it is for: "" for MemQL OS. A token is one kind or the other, so exactly one
// of the issuer's two verifications must take it; a token both take, or
// neither, fails the test here.
func tokenDestination(t *testing.T, issuer *identity.JWTIssuer, token string) string {
	t.Helper()
	now := time.Now().UTC()
	os, osErr := issuer.VerifyAccessToken(token, now)
	work, workErr := issuer.VerifyWorkAccessToken(token, now)
	switch {
	case osErr == nil && workErr != nil:
		return os.WorkScope
	case workErr == nil && osErr != nil:
		return work.WorkScope
	}
	t.Fatalf("the minted token is not exactly one kind of session: as MemQL OS %v, as a deployable %v", osErr, workErr)
	return ""
}
