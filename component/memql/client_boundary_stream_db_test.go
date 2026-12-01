package memql

// OPEN STREAMS (client approval step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md). A stream lives
// for minutes or hours, and the memo it answers its live events from would
// keep what the client boundary read about its person for that long. So:
//
//   - a stream the boundary may judge (boundaryMayJudge) answers each event
//     from a child memo at most two seconds old (recentAccountScopeMemo): a
//     place given or taken on any replica reaches its open streams within
//     seconds, and a read that failed is the answer for one window only;
//   - a stream a person's own sign-in opened is their own session at fan-out
//     (auth.CarryOwnSession), so their events are judged by the role their
//     sign-in resolved, as their requests are, with no stored-role read;
//   - a stream the boundary never judges keeps its one memo for the stream's
//     life and reads nothing more than before;
//   - the account directory is never kept for a stream's life
//     (accountScopeMemo.directoryHolder).
//
// The tests that cross replicas seed and change rows through engine A and read
// through engine B, two engines over one Postgres sharing no memory.

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/common"
)

// streamReplicas is two engines over one isolated schema, with the hierarchy
// fixture written through the first.
func streamReplicas(t *testing.T) (a, b *MemQLEngine) {
	t.Helper()
	a, b, _, _, _ = livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	return a, b
}

// ownStream is a stream a person's own sign-in opened, as component/grpc
// builds it for the fan-out (streamSession.rankScopeContext): the stream's
// context over base carries the person's own session (auth.CarryOwnSession),
// and the actor is the one their sign-in resolved (ownSessionContext). role
// is what their sign-in read off their user row.
func ownStream(t *testing.T, e *MemQLEngine, base context.Context, user string, role auth.Role) (context.Context, *auth.AccessContext) {
	t.Helper()
	own := ownSessionContext(t, context.Background(), user, role)
	ac, _ := auth.AccessFromContext(own)
	require.True(t, auth.RoleIsOwnSession(own), "precondition: the sign-in is the person's own session")
	return e.SubscriptionRankContext(auth.CarryOwnSession(base, own)), ac
}

// streamMemo is the memo a stream's context carries for its life.
func streamMemo(t *testing.T, stream context.Context) *accountScopeMemo {
	t.Helper()
	memo, _ := stream.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	require.NotNil(t, memo, "the stream carries no account memo")
	return memo
}

// streamChild is the stream memo's current child, or nil when it made none.
func streamChild(t *testing.T, stream context.Context) (*accountScopeMemo, time.Time) {
	t.Helper()
	memo := streamMemo(t, stream)
	memo.recentMu.Lock()
	defer memo.recentMu.Unlock()
	return memo.recent, memo.recentAt
}

// streamRow is an event's payload as the fan-out hands it to the gate.
func streamRow(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	return raw
}

// storedRow is a row's payload as stored.
func storedRow(t *testing.T, e *MemQLEngine, concept, id string) []byte {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s was not stored", concept, id)
	return row.Payload
}

// admitsWithin calls admit every 100ms until it answers want, for at most five
// seconds.
func admitsWithin(t *testing.T, want SubscriptionAdmission, what string, admit func() SubscriptionAdmission) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if admit() == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still not %s after five seconds", what, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// staysFor calls admit every 100ms for d and requires want every time.
func staysFor(t *testing.T, d time.Duration, want SubscriptionAdmission, what string, admit func() SubscriptionAdmission) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		require.Equal(t, want, admit(), "%s", what)
	}
}

// streamStatements records every statement made on a context that carries it.
// Armed with failNext, it fails the next statement that names that concept, as
// a database that blinked once would: BeforeQuery hands the driver a context
// that is already cancelled.
type streamStatements struct {
	mu       sync.Mutex
	stmts    []string
	failNext string
	failed   int
}

type streamStatementsKey struct{}

func (l *streamStatements) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if ctx.Value(streamStatementsKey{}) != l {
		return ctx
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failNext != "" && strings.Contains(event.Query, "'"+l.failNext+"'") {
		l.failNext = ""
		l.failed++
		failing, cancel := context.WithCancel(ctx)
		cancel()
		return failing
	}
	return ctx
}

func (l *streamStatements) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if ctx.Value(streamStatementsKey{}) != l {
		return
	}
	l.mu.Lock()
	l.stmts = append(l.stmts, event.Query)
	l.mu.Unlock()
}

// on is base carrying the log.
func (l *streamStatements) on(base context.Context) context.Context {
	return context.WithValue(base, streamStatementsKey{}, l)
}

func (l *streamStatements) arm(concept string) {
	l.mu.Lock()
	l.failNext, l.failed = concept, 0
	l.mu.Unlock()
}

func (l *streamStatements) failures() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failed
}

func (l *streamStatements) reset() {
	l.mu.Lock()
	l.stmts = nil
	l.mu.Unlock()
}

func (l *streamStatements) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.stmts...)
}

// naming is how many recorded statements name concept.
func (l *streamStatements) naming(concept string) int {
	n := 0
	for _, s := range l.all() {
		if strings.Contains(s, "'"+concept+"'") {
			n++
		}
	}
	return n
}

// storedRoleRead matches the boundary's read of one person's stored role
// (storedUserRole): the user row by id in three spellings, the id as given,
// bare and canonical. The other by-id reads of a user row (authorityRow, which
// clientAccountRoles makes to see where the person is placed) name two.
var storedRoleRead = regexp.MustCompile(`concept = 'v1:identity:user'\) AND \(id IN \('[^']*', '[^']*', '[^']*'\)\)`)

func (l *streamStatements) storedRoleReads() int {
	n := 0
	for _, s := range l.all() {
		if storedRoleRead.MatchString(s) {
			n++
		}
	}
	return n
}

// userRowReadsById is every read of a user row by its id, the stored-role read
// and the read of where a person is placed alike.
func (l *streamStatements) userRowReadsById() int {
	n := 0
	for _, s := range l.all() {
		if strings.Contains(s, "concept = 'v1:identity:user') AND (id IN (") {
			n++
		}
	}
	return n
}

// The client's folder, written by its own member, that the tests below watch
// arrive or not.
func clientFolder(t *testing.T) []byte {
	return streamRow(t, map[string]any{"ownerUserId": userRef("member"), "accountId": "client", "name": "Plans"})
}

// clientSharedFile is a file of the client's member shared with the client
// account by the Library index row's list (account="accountIds"): a row the
// account's people receive through the tier's account arm, so a primary person
// receives it while the account has them and not after. A member's private
// folder is no longer that row for the cluster owner: inside a client account
// the tier's cluster-owner arm does not apply to him
// (client_boundary_cluster_owner.go).
func clientSharedFile(t *testing.T) []byte {
	return streamRow(t, map[string]any{"ownerUserId": userRef("member"), "accountIds": []string{"client"}, "title": "Plans", "lens": "record", "kind": "note", "source": "upload"})
}

// Review Focus 5 of the plan. A primary person's stream on replica B delivers a
// client's rows while the client has them, and stops within seconds of the
// client's owner removing them on replica A, with no reconnect: the next window
// re-reads where they are placed. The site is an organization boundary kind,
// whose memo is renewed for every event, so it stops at the very next event.
// Both shapes of a stream are watched: the one a person's own sign-in opens,
// and one whose actor the stream cannot show to be their own session.
func TestAStreamStopsDeliveringAClientsRowsWhenThePersonIsRemovedOnAnotherReplica(t *testing.T) {
	a, b := streamReplicas(t)
	seedSiteFor(t, a, "site-client", "client-owner", "client")
	site := storedRow(t, a, conceptPlatformSite, "site-client")
	shared := clientSharedFile(t)

	own, ownActor := ownStream(t, b, context.Background(), "primary-owner", auth.RoleOwner)
	bare, bareActor := b.SubscriptionRankContext(context.Background()), &auth.AccessContext{UserId: "primary-owner", Role: auth.RoleOwner}
	streams := map[string]func(concept, id string, payload []byte) SubscriptionAdmission{
		"own": func(c, id string, p []byte) SubscriptionAdmission {
			return AdmitSubscriptionRow(own, ownActor, c, id, p)
		},
		"bare": func(c, id string, p []byte) SubscriptionAdmission {
			return AdmitSubscriptionRow(bare, bareActor, c, id, p)
		},
	}
	for name, admit := range streams {
		require.Equal(t, SubscriptionAdmit, admit(conceptLibraryArtifact, "a-client", shared), "precondition (%s): primary-owner, a Developer of client, receives the file shared with it", name)
		require.Equal(t, SubscriptionAdmit, admit(conceptPlatformSite, "site-client", site), "precondition (%s): and its site", name)
	}

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)

	for name, admit := range streams {
		require.Equal(t, SubscriptionDeny, admit(conceptPlatformSite, "site-client", site), "(%s) the site is decided per event, so the next one is refused", name)
	}
	for name, admit := range streams {
		admit := admit
		admitsWithin(t, SubscriptionDeny, name+": the client's shared file after the removal on the other replica", func() SubscriptionAdmission {
			return admit(conceptLibraryArtifact, "a-client", shared)
		})
	}
	// And it stays refused, across the next window too.
	for name, admit := range streams {
		admit := admit
		staysFor(t, subscriptionBoundaryMaxAge+500*time.Millisecond, SubscriptionDeny, name+": the shared file came back", func() SubscriptionAdmission {
			return admit(conceptLibraryArtifact, "a-client", shared)
		})
	}
}

// The other direction: a primary developer in no client account receives none
// of a client's pipeline runs, and receives them within seconds of the
// client's owner placing them on the other replica. A run under the primary
// account arrives throughout.
func TestAStreamStartsDeliveringThemWhenThePersonIsAdded(t *testing.T) {
	a, b := streamReplicas(t)
	seedPrincipal(t, a, "dev", auth.RoleDeveloper)
	clientRun := streamRow(t, map[string]any{"ownerUserId": userRef("client-owner"), "accountId": "client", "sha": "c0ffee", "status": "completed"})
	selfRun := streamRow(t, map[string]any{"ownerUserId": userRef("primary-owner"), "accountId": "self", "sha": "c0ffee", "status": "completed"})
	stream, access := ownStream(t, b, context.Background(), "dev", auth.RoleDeveloper)
	admit := func(id string, payload []byte) SubscriptionAdmission {
		return AdmitSubscriptionRow(stream, access, "v1:pipelines:run", id, payload)
	}

	require.Equal(t, SubscriptionDeny, admit("run-client", clientRun), "dev is in no client account")
	require.Equal(t, SubscriptionAdmit, admit("run-self", selfRun), "precondition: the developer floor admits a run of the primary account")

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)

	admitsWithin(t, SubscriptionAdmit, "the client's run after dev was placed on the other replica", func() SubscriptionAdmission {
		return admit("run-client", clientRun)
	})
	require.Equal(t, SubscriptionAdmit, admit("run-self", selfRun))
}

// One window, one read of where the person is placed, however many events
// arrive in it; and the next window reads it again. Not once per event (the
// held branch's design, rejected for what it costs on some 150 kinds) and not
// once per stream (a removal would never arrive).
func TestAStreamReadsMembershipAtMostOncePerWindow(t *testing.T) {
	_, b := streamReplicas(t)
	log := &streamStatements{}
	b.database().AddQueryHook(log)
	stream, access := ownStream(t, b, log.on(context.Background()), "primary-owner", auth.RoleOwner)
	shared := clientSharedFile(t)

	start := time.Now()
	for i := 0; i < 200; i++ {
		require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, conceptLibraryArtifact, "a-client", shared))
	}
	if time.Since(start) >= subscriptionBoundaryMaxAge {
		t.Fatalf("the 200 events took %s, more than one window, so the count below would not measure one", time.Since(start))
	}
	require.Equal(t, 1, log.naming(conceptIdentityGroupMembership), "200 events in one window read the person's memberships once")

	_, at := streamChild(t, stream)
	time.Sleep(time.Until(at.Add(subscriptionBoundaryMaxAge + 100*time.Millisecond)))
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, conceptLibraryArtifact, "a-client", shared))
	require.Equal(t, 2, log.naming(conceptIdentityGroupMembership), "the first event of the next window reads them again")
}

// A client's own member is never judged, so their stream is what it was: one
// memo for the stream's life, no child, and on these events no read at all.
// The count is main's: 200 of these events read nothing at 8816f9dcb, the
// commit before this work.
func TestAStreamOfSomebodyTheBoundaryNeverJudgesIsNotTouched(t *testing.T) {
	_, b := streamReplicas(t)
	log := &streamStatements{}
	b.database().AddQueryHook(log)
	stream, access := ownStream(t, b, log.on(context.Background()), "member", clientOwnerRole)
	require.False(t, boundaryMayJudge(access), "precondition: a client member's own stream is one the boundary never judges")
	folder := clientFolder(t)

	for i := 0; i < 200; i++ {
		require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, "v1:library:folder", "f-client", folder))
	}
	child, _ := streamChild(t, stream)
	require.Nil(t, child, "a stream the boundary never judges made a child memo")
	require.Zero(t, log.naming(conceptIdentityGroupMembership), "membership statements, as on main")
	require.Empty(t, log.all(), "a client member's own folder costs no statement, as on main")
}

// A row that records no account is untouched by the boundary: it keeps
// arriving on every stream, judged or not, in every window.
func TestRowsWithNoAccountKeepArrivingOnAStream(t *testing.T) {
	a, b := streamReplicas(t)
	seedPrincipal(t, a, "dev", auth.RoleDeveloper)
	untied := streamRow(t, map[string]any{"ownerUserId": userRef("dev"), "name": "Notes"})
	devOwn, devActor := ownStream(t, b, context.Background(), "dev", auth.RoleDeveloper)
	ownerOwn, ownerActor := ownStream(t, b, context.Background(), "primary-owner", auth.RoleOwner)
	streams := map[string]func() SubscriptionAdmission{
		"dev, the folder's owner": func() SubscriptionAdmission {
			return AdmitSubscriptionRow(devOwn, devActor, "v1:library:folder", "f-untied", untied)
		},
		"primary-owner, the cluster owner": func() SubscriptionAdmission {
			return AdmitSubscriptionRow(ownerOwn, ownerActor, "v1:library:folder", "f-untied", untied)
		},
		"dev on a stream that is not their session": func() SubscriptionAdmission {
			return AdmitSubscriptionRow(b.SubscriptionRankContext(context.Background()), &auth.AccessContext{UserId: "dev", Role: auth.RoleDeveloper}, "v1:library:folder", "f-untied", untied)
		},
	}
	for name, admit := range streams {
		require.Equal(t, SubscriptionAdmit, admit(), "%s", name)
	}
	for name, admit := range streams {
		staysFor(t, subscriptionBoundaryMaxAge+300*time.Millisecond, SubscriptionAdmit, name+": a row with no account stopped arriving", admit)
	}
}

// A stream opened by a person's own sign-in is their own session at fan-out:
// the judged test answers from the role the sign-in resolved and reads no
// stored role. What the event still reads is where they are placed
// (clientAccountRoles), which reads their user row once by id. The same actor
// on a stream that does not carry their session reads their stored role as
// well, and a client member's own stream reads no user row at all.
func TestAPersonsOwnStreamReadsNoStoredRole(t *testing.T) {
	_, b := streamReplicas(t)
	log := &streamStatements{}
	b.database().AddQueryHook(log)
	folder := clientFolder(t)
	shared := clientSharedFile(t)

	own, actor := ownStream(t, b, log.on(context.Background()), "primary-owner", auth.RoleOwner)
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(own, actor, conceptLibraryArtifact, "a-client", shared))
	child, _ := streamChild(t, own)
	require.NotNil(t, child, "a judged stream answers from its child memo")
	require.False(t, storedRoleAsked(context.WithValue(context.Background(), accountScopeMemoKey{}, child), "primary-owner"), "a person's own stream asked for their stored role")
	require.Zero(t, log.storedRoleReads(), "a person's own stream read their stored role")
	require.Equal(t, 1, log.naming(conceptIdentityUser), "the one user-row read is where the person is placed")

	log.reset()
	notTheirs := b.SubscriptionRankContext(log.on(context.Background()))
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(notTheirs, actor, conceptLibraryArtifact, "a-client", shared))
	require.Equal(t, 1, log.storedRoleReads(), "control: the same actor on a stream that does not carry their session reads the stored role")

	log.reset()
	member, memberActor := ownStream(t, b, log.on(context.Background()), "member", clientOwnerRole)
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(member, memberActor, "v1:library:folder", "f-client", folder))
	require.Zero(t, log.naming(conceptIdentityUser), "a client member's own stream read a user row")
}

// A person demoted while their stream stays open still holds the operator's
// role their sign-in resolved, and every gate on that stream reads it. The
// boundary judges them by it, as it judges their own session's requests: they
// are held to where their rows place them (here nowhere but the primary
// account), and no stored role is read to decide it. RotateAuth and the end
// of the stream are what bound that role, as they bound everything else the
// stream resolved.
func TestADemotedPersonsStreamIsJudgedByTheRoleItsSignInResolved(t *testing.T) {
	a, b := streamReplicas(t)
	seedPrincipal(t, a, "demoted", auth.Role("viewer"))
	stream, access := ownStream(t, b, context.Background(), "demoted", auth.RoleDeveloper)
	clientRun := streamRow(t, map[string]any{"ownerUserId": userRef("client-owner"), "accountId": "client", "sha": "c0ffee", "status": "completed"})
	selfRun := streamRow(t, map[string]any{"ownerUserId": userRef("primary-owner"), "accountId": "self", "sha": "c0ffee", "status": "completed"})

	require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(stream, access, "v1:pipelines:run", "run-client", clientRun),
		"a run of a client account the person is not in: judged, because their stream's role is a developer's")
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, "v1:pipelines:run", "run-self", selfRun),
		"a run of the primary account, admitted at the developer floor by the same role")
	child, _ := streamChild(t, stream)
	require.NotNil(t, child)
	require.False(t, storedRoleAsked(context.WithValue(context.Background(), accountScopeMemoKey{}, child), "demoted"),
		"the stream read the stored role to decide what its own sign-in already said")
}

// Review item I3 of Task B2. A read of who a judged stream's person is fails
// once: the events of that window are refused (nobody knows that they are
// primary staff, so they are given nothing), and the first event after the
// window reads again and is admitted. Before this task the failure was the
// stream's answer until it reconnected.
func TestAFailedRoleReadOnAJudgedStreamLastsOneWindow(t *testing.T) {
	_, b := streamReplicas(t)
	log := &streamStatements{}
	b.database().AddQueryHook(log)
	shared := clientSharedFile(t)
	selfFolder := streamRow(t, map[string]any{"ownerUserId": userRef("member"), "accountId": "self", "name": "Primary"})

	for _, tc := range []struct {
		name   string
		stream func() (context.Context, *auth.AccessContext)
		// self: whether the primary account's folder still arrives in the
		// failed window. A failed stored-role read leaves nobody known, so not
		// even that; a failed read of where an own session is placed leaves
		// the primary account, which the sign-in vouches for.
		self SubscriptionAdmission
	}{
		{"a stream that is not their session, whose stored-role read fails", func() (context.Context, *auth.AccessContext) {
			return b.SubscriptionRankContext(log.on(context.Background())), &auth.AccessContext{UserId: "primary-owner", Role: auth.RoleOwner}
		}, SubscriptionDeny},
		{"their own stream, whose read of where they are placed fails", func() (context.Context, *auth.AccessContext) {
			return ownStream(t, b, log.on(context.Background()), "primary-owner", auth.RoleOwner)
		}, SubscriptionAdmit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, access := tc.stream()
			log.arm(conceptIdentityUser)
			require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(stream, access, conceptLibraryArtifact, "a-client", shared), "the event whose read failed")
			require.Equal(t, 1, log.failures(), "precondition: exactly one user-row read failed")
			child, at := streamChild(t, stream)
			require.NotNil(t, child)
			for i := 0; i < 5; i++ {
				if time.Since(at) >= subscriptionBoundaryMaxAge {
					t.Fatal("the window ended before the events meant to fall in it were admitted")
				}
				require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(stream, access, conceptLibraryArtifact, "a-client", shared), "an event in the failed window")
				require.Equal(t, tc.self, AdmitSubscriptionRow(stream, access, "v1:library:folder", "f-self", selfFolder), "the primary account's folder in the failed window")
			}
			time.Sleep(time.Until(at.Add(subscriptionBoundaryMaxAge + 100*time.Millisecond)))
			require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, conceptLibraryArtifact, "a-client", shared), "the first event after the window")
			require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, "v1:library:folder", "f-self", selfFolder))
		})
	}
}

// The same failure on a client member's stream changes nothing: their stream
// reads no user row, so there is no read to fail, and a teammate's file
// shared with their account keeps arriving. Before this task the stream read
// the member's stored role, and one failure dropped every such row until the
// stream reconnected. It holds for a stream that carries their session and
// for one that does not (a personal access token's: the actor their sign-in
// resolved, on a call that is not their session), because the member holds
// the non-operator role their own sign-in resolved (boundaryMayJudge).
func TestAFailedRoleReadNeverReachesAClientMembersStream(t *testing.T) {
	_, b := streamReplicas(t)
	log := &streamStatements{}
	b.database().AddQueryHook(log)
	shared := streamRow(t, map[string]any{"ownerUserId": userRef("developer-a"), "accountIds": []string{"client"}, "title": "Brief", "lens": "record", "kind": "note", "source": "upload"})

	for name, open := range map[string]func() (context.Context, *auth.AccessContext){
		"their own stream": func() (context.Context, *auth.AccessContext) {
			return ownStream(t, b, log.on(context.Background()), "member", clientOwnerRole)
		},
		"a stream that does not carry their session": func() (context.Context, *auth.AccessContext) {
			signIn, _ := auth.AccessFromContext(ownSessionContext(t, context.Background(), "member", clientOwnerRole))
			return b.SubscriptionRankContext(log.on(context.Background())), signIn
		},
	} {
		t.Run(name, func(t *testing.T) {
			stream, access := open()
			log.arm(conceptIdentityUser)
			for i := 0; i < 3; i++ {
				require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, "v1:library:folder", "f-client", clientFolder(t)), "the member's own folder")
				require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(stream, access, "v1:library:artifact", "a-shared", shared), "a teammate's file shared with the member's account")
			}
			require.Zero(t, log.failures(), "a client member's stream read a user row")
			child, _ := streamChild(t, stream)
			require.Nil(t, child)
		})
	}
}

// A judged stream answers EVERY kind but the organization boundary kinds from
// the timed child, not only the boundary kinds. A kind outside the boundary
// that declares an account grant (here a fixture: the owned tier with
// account="accountId" and no @belongsTo, as a bundle may declare one) resolves
// the same account scope, and with it the judged answer and the allowed set;
// left on the stream memo, a removal would never reach it.
func TestAKindOutsideTheBoundaryWithAnAccountGrantIsReadAgainToo(t *testing.T) {
	const fixture = "v1:streamfixture:accountgrant"
	a, b := streamReplicas(t)
	// Registered after the engines booted, which validate every registered
	// concept; the row gate reads the registry at each admission.
	before := memorynodes.All()
	memorynodes.MergeAll(map[string]*memorynodes.Concept{
		fixture: {Name: fixture, NodeType: memorynodes.NodeTypeObject, RowAuthz: &langparser.RowAuthzDecl{Tier: langparser.RowAuthzOwned, Owner: "ownerUserId", Account: "accountId"}},
	})
	t.Cleanup(func() { memorynodes.ReplaceAll(before) })
	require.False(t, accountContentConcept(fixture), "precondition: the fixture is outside the boundary")
	require.False(t, HasOrganizationBoundary(fixture))

	stream, access := ownStream(t, b, context.Background(), "primary-owner", auth.RoleOwner)
	row := streamRow(t, map[string]any{"ownerUserId": userRef("client-owner"), "accountId": "client"})
	admit := func() SubscriptionAdmission { return AdmitSubscriptionRow(stream, access, fixture, "x-client", row) }
	require.Equal(t, SubscriptionAdmit, admit(), "precondition: the account grant admits a judged Developer of client")

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	admitsWithin(t, SubscriptionDeny, "the account grant after the removal on the other replica", admit)
}

// The shared account directory (accountAccessFor's reads: every user, group,
// membership, invitation and grant) is never kept for a stream's life (B1
// review, finding (a)). Asked through a stream's context, it is read again at
// most a window after a membership changed on the other replica, whether the
// boundary judges the stream or not, and the stream's own memo never holds it.
func TestAStreamsAccountDirectoryIsReadAgainWithinTheWindow(t *testing.T) {
	a, b := streamReplicas(t)
	member, memberActor := ownStream(t, b, context.Background(), "member", clientOwnerRole)
	owner, ownerActor := ownStream(t, b, context.Background(), "primary-owner", auth.RoleOwner)
	streams := map[string]context.Context{
		"a client member's stream": auth.ContextWithAccess(member, memberActor),
		"a judged person's stream": auth.ContextWithAccess(owner, ownerActor),
	}
	role := func(ctx context.Context) auth.AccountRole {
		t.Helper()
		state, err := b.accountAccessFor(ctx, "client")
		require.NoError(t, err)
		return state.role("developer-a")
	}
	for name, ctx := range streams {
		require.Equal(t, auth.AccountViewer, role(ctx), "precondition (%s): developer-a is a Viewer of client", name)
	}

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"developer-a"}, "role": "developer"})
	require.NoError(t, err)

	for name, ctx := range streams {
		ctx := ctx
		deadline := time.Now().Add(5 * time.Second)
		for role(ctx) != auth.AccountDeveloper {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the directory still answered the role from before the change after five seconds", name)
			}
			time.Sleep(100 * time.Millisecond)
		}
		_, held := streamMemo(t, ctx).access.Load(accountDirectoryKey{})
		require.False(t, held, "%s: the stream's own memo holds the directory", name)
	}
}

// What a site event costs a subscriber (Task B6, addendum item 3). A site is
// an organization boundary kind, so its memo is renewed for every event and
// every subscriber pays its reads on every site event. Measured on the cast
// of this file at 8816f9dcb (main before this work) and here: a client member
// pays main's eight statements, the boundary adding none of them; a judged
// person pays main's count plus the reads of where they are placed, and never
// a stored-role read on their own stream.
func TestASiteEventAddsNoStoredRoleReadForAnySubscriber(t *testing.T) {
	a, b := streamReplicas(t)
	seedPrincipal(t, a, "dev", auth.RoleDeveloper)
	seedSiteFor(t, a, "site-client", "client-owner", "client")
	site := storedRow(t, a, conceptPlatformSite, "site-client")
	log := &streamStatements{}
	b.database().AddQueryHook(log)

	for _, who := range []struct {
		user  string
		role  auth.Role
		admit SubscriptionAdmission
	}{
		// A Viewer of client whose app list the account never set.
		{"member", clientOwnerRole, SubscriptionDeny},
		// In no client account.
		{"dev", auth.RoleDeveloper, SubscriptionDeny},
		// A Developer of client.
		{"primary-owner", auth.RoleOwner, SubscriptionAdmit},
	} {
		stream, access := ownStream(t, b, log.on(context.Background()), who.user, who.role)
		for i := 0; i < 3; i++ {
			log.reset()
			require.Equal(t, who.admit, AdmitSubscriptionRow(stream, access, conceptPlatformSite, "site-client", site), "%s", who.user)
			require.Zero(t, log.storedRoleReads(), "%s: a site event on their own stream read their stored role", who.user)
			t.Logf("site event %d for %s: %d statements", i+1, who.user, len(log.all()))
		}
		if !boundaryMayJudge(access) {
			require.Zero(t, log.userRowReadsById(), "%s: the boundary read a user row for a subscriber it never judges", who.user)
		}
	}
}

// boundaryMayJudge answers from the access context alone. False is a promise:
// humanContentOperator then answers false with no read, in every context the
// actor is carried in, so a stream that keeps its memo for its life holds no
// answer the boundary read. True only means the full test must be asked.
func TestBoundaryMayJudgeIsTheJudgedTestWithNoRead(t *testing.T) {
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })

	signedIn := func(role auth.Role, extra map[string]any) *auth.AccessContext {
		claims := map[string]any{"sub": conceptIdentityUser + ":u"}
		for k, v := range extra {
			claims[k] = v
		}
		ac, err := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
			return map[string]any{"role": string(role)}, nil
		}), nil).LoadFromClaims(context.Background(), claims)
		require.NoError(t, err)
		return ac
	}
	own := func(role auth.Role) *auth.AccessContext { return signedIn(role, nil) }
	changed := *own(auth.Role("viewer"))
	changed.Role = auth.RoleWriter
	fallback := auth.FallbackFromClaims(map[string]any{"sub": conceptIdentityUser + ":u", "role": "viewer"})

	for _, tc := range []struct {
		name string
		ac   *auth.AccessContext
		may  bool
	}{
		{"an operator's sign-in", own(auth.RoleDeveloper), true},
		{"an owner's sign-in", own(auth.RoleOwner), true},
		{"a client member's sign-in", own(auth.Role("viewer")), false},
		{"a primary member's sign-in", own(auth.Role("user")), false},
		{"a role scoped to one client", own(auth.Role("client-lead-350")), false},
		{"a personal access token of a client member", signedIn(auth.Role("viewer"), map[string]any{"pat_id": "v1:identity:identity:pat"}), false},
		{"a badge", signedIn(auth.Role("viewer"), map[string]any{"class": auth.ForwardedClassBadge, "role_ceiling": "viewer"}), true},
		{"a role test", signedIn(auth.Role("viewer"), map[string]any{"class": auth.RoleTestClass, "role_test_session": "s"}), true},
		{"a copy of a sign-in's actor whose role was changed", &changed, true},
		{"an actor built from a token's claims", fallback, true},
		{"a literal the server built", &auth.AccessContext{UserId: "u", Role: auth.RoleWriter}, true},
		{"a literal holding no role", &auth.AccessContext{UserId: "u"}, true},
		{"borrowed authority", &auth.AccessContext{UserId: "u", Role: auth.RoleWriter, Unranked: true, RoleStandIn: true}, true},
		{"the operator credential", &auth.AccessContext{UserId: auth.OperatorSubject, Role: auth.RoleOwner}, false},
		{"a server actor holding the owner role", &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner}, false},
		{"the local development shim", &auth.AccessContext{UserId: auth.LocalDevSubject, Role: auth.RoleOwner}, false},
		{"the cluster acting", &auth.AccessContext{UserId: "x", Role: auth.RoleOwner, Synthetic: true, Unranked: true}, false},
		{"nobody signed in", auth.AnonymousActor(), false},
		{"a connector", auth.ConnectorActor("shopify"), false},
		{"no actor", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.may, boundaryMayJudge(tc.ac))
			if tc.may || tc.ac == nil {
				return
			}
			// Asked where the person's session is not carried (inside a run on
			// a request memo whose engine has no database), the judged test is
			// still false, and nothing asked for the stored role.
			ctx := common.ContextWithRun(auth.ContextWithAccess(boundaryTestRequest(nil), tc.ac), common.RunContext{RunId: "v1:work:run:r"})
			require.False(t, contentEngine(ctx).humanContentOperator(ctx))
			require.False(t, storedRoleAsked(ctx, tc.ac.UserId), "the judged test read a stored role it promised not to need")
		})
	}
}

// recentAccountScopeMemo hands every event of one window the same child,
// replaces it once it is older than the window, and never makes a child the
// next caller would mistake for a stream's own memo.
func TestTheStreamMemosChildLastsOneWindow(t *testing.T) {
	e := &MemQLEngine{}
	stream := &accountScopeMemo{engine: e, stream: true}
	now := time.Now()

	first := recentAccountScopeMemo(stream, now)
	require.NotNil(t, first)
	require.NotSame(t, stream, first, "the child is a memo of its own")
	require.Same(t, e, first.engine, "the child answers through the stream's engine")
	require.False(t, first.stream, "the child holds what it reads itself, the directory included")
	require.Same(t, first, recentAccountScopeMemo(stream, now.Add(subscriptionBoundaryMaxAge/2)), "within the window")
	require.Same(t, first, recentAccountScopeMemo(stream, now.Add(subscriptionBoundaryMaxAge)), "at exactly the window it is still at most that old")
	second := recentAccountScopeMemo(stream, now.Add(subscriptionBoundaryMaxAge+time.Millisecond))
	require.NotSame(t, first, second, "older than the window, the child is replaced")
	require.Same(t, second, recentAccountScopeMemo(stream, now.Add(subscriptionBoundaryMaxAge+time.Millisecond)))
	require.NotSame(t, second, recentAccountScopeMemo(stream, now), "a time before the child's is no age the child can vouch for")
	require.Nil(t, recentAccountScopeMemo(nil, now))

	// Concurrent askers of one window share one child.
	fresh := &accountScopeMemo{engine: e, stream: true}
	var wg sync.WaitGroup
	children := make([]*accountScopeMemo, 16)
	for i := range children {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			children[i] = recentAccountScopeMemo(fresh, now)
		}(i)
	}
	wg.Wait()
	for _, child := range children {
		require.Same(t, children[0], child)
	}
}
