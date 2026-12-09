package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/core/common"
)

// The speech worker credential (capacity Task E10): worker_credential.go, the engine's pin
// (component/memql calls_worker_pin.go) and processingOperator's worker half.

var workerTokenShape = regexp.MustCompile(`^mql_cwk_[A-Za-z0-9_-]{43}$`)

// sessionOf is a person's OWN signed-in session: claims naming them, an access context of the
// role the sign-in claims. The stored role is whatever the world wrote for the person.
func personSession(id string, role auth.Role) context.Context {
	ctx := auth.ContextWithClaims(context.Background(), map[string]any{"sub": id, "role": string(role)})
	return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: id, Role: role, PrimaryEmail: id + "@example.test"})
}

// workerContext is what the worker stream hands a handler for a credential that stood at open.
func workerContext(credentialID string) context.Context {
	claims := map[string]any{"sub": "worker:" + credentialID, "role": "system", "class": "calls_worker"}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithCallsWorker(ctx, auth.CallsWorker{CredentialID: credentialID, OwnerUserID: "minter"})
}

// mintWorker mints a credential as the world's stored owner and answers its id and token. It
// removes the row and its audit events when the test ends.
func mintWorker(t *testing.T, cw *callWorld, in *Integration, label string, days int) (credentialID, token string) {
	t.Helper()
	args := map[string]any{"label": label}
	if days > 0 {
		args["expiresInDays"] = days
	}
	nodes, err := in.handleWorkerCredentialCreate(personSession(cw.operator, auth.RoleOwner), args, 0)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(nodes[0].Payload, &out))
	credentialID, token = out["credentialId"].(string), out["token"].(string)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("id = ?", workerCredentialConcept+":"+credentialID).Exec(ctx)
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = 'v1:identity:auditEvent'").Where("payload->>'targetId' = ?", credentialID).Exec(ctx)
	})
	return credentialID, token
}

// workerReplicaIntegration is a second node's integration: its own store, gate pool and
// service, none of the first one's state.
func workerReplicaIntegration(t *testing.T, cw *callWorld) *Integration {
	t.Helper()
	pool, err := database.NewGatePool(sharedBoot.dsn, database.DefaultGatePoolSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	in := New(Deps{Engine: liveEngine{cw.eng}, GateDB: func() *sql.DB { return pool }, BunDB: func() *bun.DB { return cw.db }, TranscriptionTalkers: cw.svc.talkLoad,
		ResolveSystemSecret: cw.eng.ResolveSystemSecret, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: cw.clock.Now, NewMediaBackend: cw.media.backend})
	in.service.commerce = cw.svc.commerce
	in.service.media = cw.svc.media
	return in
}

func auditActions(t *testing.T, cw *callWorld, credentialID string) []string {
	t.Helper()
	var actions []string
	require.NoError(t, cw.db.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr(`payload->>'action'`).
		Where("concept = 'v1:identity:auditEvent'").Where("payload->>'targetId' = ?", credentialID).OrderExpr(`"createdAt"`).Scan(context.Background(), &actions))
	return actions
}

// TestWorkerCredentialIsShownOnce: the token is in the mint's reply and nowhere else: not in a
// row, a list, an audit event or a log line; its digest is stored; the list never carries it.
func TestWorkerCredentialIsShownOnce(t *testing.T) {
	cw := newCallWorld(t, "worker-once", 30)
	if cw == nil {
		return
	}
	credentialID, token := mintWorker(t, cw, cw.calls, "bridge-1", 0)
	require.Regexp(t, workerTokenShape, token)
	require.Zero(t, cw.rowsContaining(token), "the token is stored somewhere")
	row := cw.row(workerCredentialConcept, credentialID)
	require.NotNil(t, row)
	pepper := cw.pepper()
	require.Equal(t, callrules.Digest(pepper, []byte(token)), row["digest"], "the stored digest is not the token's")
	require.WithinDuration(t, cw.clock.Now().Add(90*24*time.Hour), rowTime(row, "expiresAt"), time.Minute, "the default expiry is not 90 days")

	list, err := cw.calls.handleWorkerCredentials(personSession(cw.operator, auth.RoleOwner), nil, 0)
	require.NoError(t, err)
	require.NotContains(t, string(list[0].Payload), token)
	require.NotContains(t, string(list[0].Payload), row["digest"].(string))
	require.Contains(t, string(list[0].Payload), credentialID)

	_, err = cw.calls.handleWorkerCredentialCreate(personSession(cw.operator, auth.RoleOwner), map[string]any{"label": "x", "expiresInDays": 91}, 0)
	require.Error(t, err, "a credential outlives 90 days")
	_, err = cw.calls.handleWorkerCredentialCreate(personSession(cw.operator, auth.RoleOwner), map[string]any{"label": ""}, 0)
	require.Error(t, err)
}

// TestWorkerCredentialNeedsTheOwnerRoleInAPersonsSession: a developer, a demoted owner whose
// session still claims owner, the operator credential, a connector, a run and a worker are refused;
// the stored owner's own session is admitted. Through the engine, the capability gate is the first wall.
func TestWorkerCredentialNeedsTheOwnerRoleInAPersonsSession(t *testing.T) {
	cw := newCallWorld(t, "worker-gate", 30)
	if cw == nil {
		return
	}
	args := map[string]any{"label": "w"}
	refused := map[string]context.Context{
		"developer":           personSession(cw.developer, auth.RoleDeveloper),
		"demoted owner":       personSession(cw.developer, auth.RoleOwner), // stored developer, session claims owner
		"writer":              personSession(cw.owner, auth.RoleWriter),
		"connector":           auth.ContextWithConnectorActor(context.Background(), "shopify"),
		"operator credential": auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), map[string]any{"sub": auth.OperatorSubject, "role": "owner", auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}), &auth.AccessContext{UserId: auth.OperatorSubject, Role: auth.RoleOwner}),
		"a run":               common.ContextWithRun(personSession(cw.operator, auth.RoleOwner), common.RunContext{RunId: "never-journal"}),
		"a worker":            workerContext("some-credential"),
		"the cluster acting":  seedContext(),
	}
	for name, ctx := range refused {
		_, err := cw.calls.handleWorkerCredentialCreate(ctx, args, 0)
		require.Error(t, err, name)
		_, err = cw.calls.handleWorkerCredentials(ctx, nil, 0)
		require.Error(t, err, name+" lists")
		_, err = cw.calls.handleWorkerCredentialRevoke(ctx, map[string]any{"credentialId": "x"}, 0)
		require.Error(t, err, name+" revokes")
	}
	n, err := cw.db.NewSelect().TableExpr(`"MemoryNodes"`).Where("concept = ?", workerCredentialConcept).Where("payload->>'label' = 'w'").Count(context.Background())
	require.NoError(t, err)
	require.Zero(t, n, "a refused mint left a row")

	// Through the engine: the stored owner is admitted, and the developer is refused by the stored-role check.
	rows, err := cw.builtin(personSession(cw.operator, auth.RoleOwner), "callsWorkerCredentialCreate", map[string]any{"label": "through-engine"})
	require.NoError(t, err)
	require.Regexp(t, workerTokenShape, rows[0]["token"])
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("id = ?", workerCredentialConcept+":"+rows[0]["credentialId"].(string)).Exec(context.Background())
	})
	_, err = cw.builtin(personSession(cw.developer, auth.RoleDeveloper), "callsWorkerCredentialCreate", map[string]any{"label": "no"})
	require.Error(t, err)
}

// TestWorkerStreamRefusesEveryOtherConstruct: through the real engine, a worker context runs
// exactly the three processing builtins; a builtin, a query and a mutation outside them are
// refused whatever they declare, and a credential that does not stand is refused on its own surface.
func TestWorkerStreamRefusesEveryOtherConstruct(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	credentialID, _ := mintWorker(t, cw, cw.calls, "pin", 0)
	ctx := workerContext(credentialID)
	for name, args := range map[string]map[string]any{
		"callsPolicySet":         {"siteId": cw.site, "processingEnabled": 1},
		"callsMediaServers":      {},
		"callsWorkerCredentials": {},
		"callsTestKeyCreate":     {"siteId": cw.site, "label": "x"},
		"callsReportList":        {"siteId": cw.site},
		"callsCapacityAudit":     {},
		"siteAccessCodesForSite": {"siteId": cw.site},
	} {
		_, err := cw.builtin(ctx, name, args)
		require.ErrorContains(t, err, "capability_not_held", name)
	}
	for _, q := range []string{`query siteById(siteId: "` + cw.site + `")`} {
		_, err := cw.eng.Execute(ctx, q)
		require.ErrorContains(t, err, "capability_not_held", q)
	}
	_, err := cw.eng.Execute(ctx, `mutation updateSiteCalls(siteId: "`+cw.site+`", calls: true)`)
	require.ErrorContains(t, err, "capability_not_held")

	// The three are on its surface, through the real engine. Rooms SUCCEEDS. The engine's own
	// calls integration has the real media backend, which this world cannot reach, so a lease
	// through it ends at the media call as processing_unavailable, and a publish on a lease that was
	// never granted is refused by its handler: both are the handlers' own refusals, reached only
	// past the pin; their success is TestWorkerPublishesUnderItsManagersLease, on the world's fake.
	rooms, err := cw.builtin(ctx, "callsProcessingRooms", map[string]any{"siteId": cw.site})
	require.NoError(t, err, "callsProcessingRooms is not on the worker's surface")
	require.NotEmpty(t, rooms)
	_, err = cw.builtin(ctx, "callsProcessingLease", map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100})
	require.Equal(t, "processing_unavailable", callrules.ReasonOf(err), "callsProcessingLease did not reach its handler")
	_, err = cw.builtin(ctx, "callsProcessingPublish", map[string]any{"siteId": cw.site, "roomId": room, "leaseId": "never-granted", "revision": 1, "event": map[string]any{"kind": "transcript"}})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "capability_not_held", "callsProcessingPublish is not on the worker's surface")
}

// TestWorkerCredentialReachesOnlyDeployablesWithProcessingOn: with the deployable's switch on
// the worker leases and publishes; with it off the next lease and publish answer
// processing_not_available, and so do a deployable that does not exist and a system one.
func TestWorkerCredentialReachesOnlyDeployablesWithProcessingOn(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	credentialID, _ := mintWorker(t, cw, cw.calls, "scope", 0)
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	ctx := workerContext(credentialID)
	lease := func(leaseID string) (map[string]any, error) {
		args := map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100}
		if leaseID != "" {
			args["leaseId"] = leaseID
		}
		nodes, err := cw.calls.handleProcessingLease(ctx, args, 0)
		if err != nil {
			return nil, err
		}
		var out map[string]any
		require.NoError(t, json.Unmarshal(nodes[0].Payload, &out))
		return out, nil
	}
	got, err := lease("")
	require.NoError(t, err, "a worker is refused a deployable with processing on")
	leaseID := got["lease_id"].(string)
	j, err := cw.svc.store.processing(context.Background(), cw.owner, "", room)
	require.NoError(t, err)
	require.Equal(t, "worker:"+credentialID+":", j.Lease.Owner, "a lease without a manager is owned by the credential alone")

	_, err = cw.calls.handleProcessingLease(ctx, map[string]any{"siteId": "cl-no-such-site", "roomId": room, "maxTracks": 1}, 0)
	require.Equal(t, "processing_not_available", callrules.ReasonOf(err))

	_, err = cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "processingEnabled": 0})
	require.NoError(t, err)
	_, err = lease(leaseID)
	require.Equal(t, "processing_not_available", callrules.ReasonOf(err), "turning processing off did not stop the next lease")
	_, err = cw.calls.handleProcessingPublish(ctx, map[string]any{"siteId": cw.site, "roomId": room, "leaseId": leaseID, "revision": 1, "event": map[string]any{"kind": "transcript"}}, 0)
	require.Equal(t, "processing_not_available", callrules.ReasonOf(err), "turning processing off did not stop the next publish")
	_, err = cw.calls.handleProcessingRooms(ctx, map[string]any{"siteId": cw.site}, 0)
	require.Equal(t, "processing_not_available", callrules.ReasonOf(err))
}

// TestWorkerProcessesAClientAccountDeployableWithoutAdmittingTheOperator is the client approval
// known limit, now passing: the site is in a client account that never admitted the cluster
// owner, whose own sign-in is still refused there; the worker is no person, so the boundary does not judge it.
func TestWorkerProcessesAClientAccountDeployableWithoutAdmittingTheOperator(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	recordAccounts(t, cw.eng)
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	args := map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100}
	_, err := cw.calls.handleProcessingLease(personSession(cw.operator, auth.RoleOwner), args, 0)
	require.Equal(t, "processing_not_available", callrules.ReasonOf(err), "the cluster owner's own sign-in is admitted to a client account it is not in")
	credentialID, _ := mintWorker(t, cw, cw.calls, "client", 0)
	nodes, err := cw.calls.handleProcessingLease(workerContext(credentialID), args, 0)
	require.NoError(t, err, "the worker is refused a client account's deployable")
	require.Contains(t, string(nodes[0].Payload), "lease_id")
	rooms, err := cw.calls.handleProcessingRooms(workerContext(credentialID), map[string]any{"siteId": cw.site}, 0)
	require.NoError(t, err)
	require.Contains(t, string(rooms[0].Payload), room)
}

// TestRevokedCredentialStopsAtTheNextCall: Review Focus 4. A revoked worker on an open stream is
// refused at its next call, on another replica too, and a new stream cannot be opened with it.
func TestRevokedCredentialStopsAtTheNextCall(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	credentialID, token := mintWorker(t, cw, cw.calls, "revoke", 0)
	replica := workerReplicaIntegration(t, cw)
	ctx := workerContext(credentialID)
	args := map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100}
	nodes, err := replica.handleProcessingLease(ctx, args, 0)
	require.NoError(t, err)
	var bundle map[string]any
	require.NoError(t, json.Unmarshal(nodes[0].Payload, &bundle))
	_, err = replica.ResolveWorkerCredential(context.Background(), token)
	require.NoError(t, err)

	_, err = cw.calls.handleWorkerCredentialRevoke(personSession(cw.operator, auth.RoleOwner), map[string]any{"credentialId": credentialID}, 0)
	require.NoError(t, err)
	_, err = cw.calls.handleWorkerCredentialRevoke(personSession(cw.operator, auth.RoleOwner), map[string]any{"credentialId": credentialID}, 0)
	require.NoError(t, err, "revoking twice is not an error")

	for name, in := range map[string]*Integration{"the revoking replica": cw.calls, "another replica": replica} {
		args["leaseId"] = bundle["lease_id"]
		_, err = in.handleProcessingLease(ctx, args, 0)
		require.Equal(t, "processing_worker_credential_revoked", callrules.ReasonOf(err), name+": lease")
		_, err = in.handleProcessingPublish(ctx, map[string]any{"siteId": cw.site, "roomId": room, "leaseId": bundle["lease_id"], "revision": 1, "event": map[string]any{}}, 0)
		require.Equal(t, "processing_worker_credential_revoked", callrules.ReasonOf(err), name+": publish")
		_, err = in.handleProcessingRooms(ctx, map[string]any{"siteId": cw.site}, 0)
		require.Equal(t, "processing_worker_credential_revoked", callrules.ReasonOf(err), name+": rooms")
		_, err = in.ResolveWorkerCredential(context.Background(), token)
		require.ErrorIs(t, err, ErrWorkerCredentialInvalid, name+": a new stream")
	}
}

// TestExpiredCredentialStops: past its expiry a credential opens no stream and serves no call.
func TestExpiredCredentialStops(t *testing.T) {
	cw := newCallWorld(t, "worker-expiry", 30)
	if cw == nil {
		return
	}
	credentialID, token := mintWorker(t, cw, cw.calls, "expiry", 1)
	_, err := cw.calls.ResolveWorkerCredential(context.Background(), token)
	require.NoError(t, err)
	cw.clock.Advance(24*time.Hour + time.Second)
	_, err = cw.calls.ResolveWorkerCredential(context.Background(), token)
	require.ErrorIs(t, err, ErrWorkerCredentialInvalid)
	_, err = cw.calls.handleProcessingRooms(workerContext(credentialID), map[string]any{"siteId": cw.site}, 0)
	require.Equal(t, "processing_worker_credential_revoked", callrules.ReasonOf(err))
	_, err = cw.calls.ResolveWorkerCredential(context.Background(), "mql_cwk_"+"x"+token[len("mql_cwk_")+1:])
	require.ErrorIs(t, err, ErrWorkerCredentialInvalid, "a wrong token resolved")
	_, err = cw.calls.ResolveWorkerCredential(context.Background(), "mql_cwk_short")
	require.ErrorIs(t, err, ErrWorkerCredentialInvalid)
}

// TestMintRevokeAndFirstUseAreAudited: the three events, none carrying a token or digest, and
// two replicas that see the first stream at once write exactly one first-use event.
func TestMintRevokeAndFirstUseAreAudited(t *testing.T) {
	cw := newCallWorld(t, "worker-audit", 30)
	if cw == nil {
		return
	}
	credentialID, token := mintWorker(t, cw, cw.calls, "audit", 0)
	replica := workerReplicaIntegration(t, cw)
	var wg sync.WaitGroup
	for _, in := range []*Integration{cw.calls, replica, cw.calls, replica} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := in.ResolveWorkerCredential(context.Background(), token)
			require.NoError(t, err)
		}()
	}
	wg.Wait()
	_, err := cw.calls.handleWorkerCredentialRevoke(personSession(cw.operator, auth.RoleOwner), map[string]any{"credentialId": credentialID}, 0)
	require.NoError(t, err)
	require.Equal(t, []string{auditWorkerCredentialCreated, auditWorkerCredentialFirstUsed, auditWorkerCredentialRevoked}, auditActions(t, cw, credentialID))
	require.Zero(t, cw.rowsContaining(token))
	row := cw.row(workerCredentialConcept, credentialID)
	require.False(t, rowTime(row, "firstUsedAt").IsZero())
	require.False(t, rowTime(row, "revokedAt").IsZero())
	require.Equal(t, cw.operator, bare(row["mintedBy"]))
}

// TestWorkerLeaseOwnerCarriesTheCredentialAndManager: engine Ruling 5 carried from E9. A worker's
// lease is owned by worker:<credential>:<manager>; its report names the credential; another
// credential running the same manager id, or the same credential with another manager id, is
// refused the room; and a lease call with no manager id no longer renews a lease another
// manager holds, on the cluster owner's path too.
func TestWorkerLeaseOwnerCarriesTheCredentialAndManager(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	ctx := context.Background()
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(ctx, room) })
	first, _ := mintWorker(t, cw, cw.calls, "first", 0)
	second, _ := mintWorker(t, cw, cw.calls, "second", 0)
	report := func(manager string) map[string]any {
		return map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100, "managerId": manager, "capacityTalkers": 8, "backlogSeconds": 0, "oldestLagMs": 0}
	}
	lease := func(credential string, args map[string]any) (map[string]any, error) {
		nodes, err := cw.calls.handleProcessingLease(workerContext(credential), args, 0)
		if err != nil {
			return nil, err
		}
		var out map[string]any
		require.NoError(t, json.Unmarshal(nodes[0].Payload, &out))
		return out, nil
	}
	b, err := lease(first, report("m1"))
	require.NoError(t, err)
	j, err := cw.svc.store.processing(ctx, cw.owner, "", room)
	require.NoError(t, err)
	require.Equal(t, "worker:"+first+":m1", j.Lease.Owner)
	reports, err := cw.svc.store.workerReports(ctx, cw.clock.Now().Add(-time.Hour))
	require.NoError(t, err)
	var credentials []string
	for _, r := range reports {
		if r.ManagerID == "m1" {
			credentials = append(credentials, r.CredentialID)
		}
	}
	require.Equal(t, []string{first}, credentials, "the manager's report does not name the credential")

	renew := report("m1")
	renew["leaseId"] = b["lease_id"]
	_, err = lease(first, renew)
	require.NoError(t, err, "the holder is refused its own renewal")
	_, err = lease(second, renew)
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err), "another credential with the same manager id renewed the lease")
	other := report("m2")
	other["leaseId"] = b["lease_id"]
	_, err = lease(first, other)
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err), "another manager of the same credential renewed the lease")
	bare := map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100, "leaseId": b["lease_id"]}
	_, err = lease(first, bare)
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err), "a call with no manager id renewed a manager's lease")

	// The cluster owner's path: a call with no report may not renew a lease a manager holds.
	_, err = cw.svc.processingLeaseFor(ctx, cw.ref, room, "operator", fmtString(b["lease_id"]), false, 100, nil)
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err))
}

func fmtString(v any) string { s, _ := v.(string); return s }

// TestWorkerPublishesUnderItsManagersLease: the production path (task review I2). A worker's
// lease is granted under a manager id, so its owner is worker:<credentialId>:<managerId>; the same
// credential then publishes on it with the owner string leaseOwnedBy builds from the credential
// alone, and a transcript is accepted. Another credential, running the same manager id, is
// refused on that lease.
func TestWorkerPublishesUnderItsManagersLease(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	ctx := context.Background()
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(ctx, room) })
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	first, _ := mintWorker(t, cw, cw.calls, "publisher", 0)
	second, _ := mintWorker(t, cw, cw.calls, "intruder", 0)

	nodes, err := cw.calls.handleProcessingLease(workerContext(first), map[string]any{"siteId": cw.site, "roomId": room, "maxTracks": 100,
		"managerId": "m1", "capacityTalkers": 8, "backlogSeconds": 0, "oldestLagMs": 0}, 0)
	require.NoError(t, err)
	var bundle processingBundle
	require.NoError(t, json.Unmarshal(nodes[0].Payload, &bundle))
	j, err := cw.svc.store.processing(ctx, cw.owner, "", room)
	require.NoError(t, err)
	require.Equal(t, "worker:"+first+":m1", j.Lease.Owner)

	mic := leasedTrack(t, bundle, "TR_host_mic")
	publish := func(credential string) (map[string]any, error) {
		raw, err := json.Marshal(spoken(bundle, mic, 0, 16000))
		require.NoError(t, err)
		var event map[string]any
		require.NoError(t, json.Unmarshal(raw, &event))
		out, err := cw.calls.handleProcessingPublish(workerContext(credential), map[string]any{"siteId": cw.site, "roomId": room, "leaseId": bundle.LeaseID, "revision": bundle.Revision, "event": event}, 0)
		if err != nil {
			return nil, err
		}
		var receipt map[string]any
		require.NoError(t, json.Unmarshal(out[0].Payload, &receipt))
		return receipt, nil
	}
	_, err = publish(second)
	require.Error(t, err, "another credential published on a lease it does not hold")
	require.Equal(t, "processing_lease_expired", callrules.ReasonOf(err), "a lease another credential holds is, for this one, no lease")
	receipt, err := publish(first)
	require.NoError(t, err, "the lease's own credential could not publish under its manager's lease")
	require.Equal(t, "published", receipt["status"])
}

// TestRevocationRacingTheFirstOpenIsNotAdmitted forces the interleaving the security review (M3)
// named: the resolver has read a never-used credential as standing, and a revocation lands
// before its first-use stamp. The stamp loses the row-version fence, the resolver decides again
// from a fresh read, and the stream is refused. The same window with no revocation (only a
// competing first-use stamp) admits it.
func TestRevocationRacingTheFirstOpenIsNotAdmitted(t *testing.T) {
	cw := newCallWorld(t, "worker-race", 30)
	if cw == nil {
		return
	}
	credentialID, token := mintWorker(t, cw, cw.calls, "raced", 0)
	replica := workerReplicaIntegration(t, cw)
	revoked := false
	replica.afterWorkerRead = func() {
		if revoked {
			return
		}
		revoked = true
		_, err := cw.calls.handleWorkerCredentialRevoke(personSession(cw.operator, auth.RoleOwner), map[string]any{"credentialId": credentialID}, 0)
		require.NoError(t, err)
	}
	_, err := replica.ResolveWorkerCredential(context.Background(), token)
	require.ErrorIs(t, err, ErrWorkerCredentialInvalid, "a credential revoked between the read and the stamp was admitted")
	require.True(t, revoked)

	// Another replica's first-use stamp in the window (no revocation) still admits the stream.
	_, token2 := mintWorker(t, cw, cw.calls, "raced-first-use", 0)
	other := workerReplicaIntegration(t, cw)
	stamped := false
	other.afterWorkerRead = func() {
		if stamped {
			return
		}
		stamped = true
		_, err := cw.calls.ResolveWorkerCredential(context.Background(), token2)
		require.NoError(t, err)
	}
	w, err := other.ResolveWorkerCredential(context.Background(), token2)
	require.NoError(t, err)
	require.NotEmpty(t, w.CredentialID)
}
