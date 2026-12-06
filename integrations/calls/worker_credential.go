package calls

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// worker_credential.go -- the speech worker's own credential (calls capacity Task E10; design
// record docs/superpowers/specs/2026-11-30-calls-capacity-design.md, owner decision 12 and its
// 2026-12-06 amendment; docs/public/operate/auth/calls-worker-credential.md).
//
//	integration.calls.workerCredentialCreate  mint one      (dsl builtin callsWorkerCredentialCreate)
//	integration.calls.workerCredentials       list them     (dsl builtin callsWorkerCredentials)
//	integration.calls.workerCredentialRevoke  end one       (dsl builtin callsWorkerCredentialRevoke)
//	(*Integration).ResolveWorkerCredential    the stream interceptor's resolver
//
// # What the credential is
//
// `mql_cwk_` plus 43 URL-safe characters (32 random bytes, unpadded base64url). It names NO
// site: the worker reaches every deployable, in any account, whose calls policy has
// processingEnabled on, through the three processing builtins and nothing else (the engine's
// pin, component/memql calls_worker_pin.go). The deployable's own switch scopes it, read
// fresh on every call (processingOperator), which is why there is no per-site list to keep in
// step. Only calls.Digest(pepper, token) is stored (the shared lookup table's key 34 finds the
// row), the token is shown once in the mint's reply and is never logged, never in a URL and
// never in an audit event.
//
// # Who may mint, list and revoke (controller Ruling 35, judged as main stands)
//
// Three checks, in this order, all required: a PERSON'S OWN SESSION (auth.RequirePersonSession,
// which refuses the operator credential, a connector, a run's restored work, a PAT, a badge and
// any machine credential); the person's STORED role, read fresh, is owner (the session's own
// claim of its role counts for nothing, so a demoted owner whose token still says owner is
// refused: memql.MemQLEngine.StoredRoleIsOwner, the model account_placement.go and
// client_boundary_pass.go use); and `execute app:deployables/calls`, which the engine judges
// through auth.CapableFor before the handler runs (@requiresCapability on the builtins).
// WHEN ACCOUNT SWITCHING LANDS this does not change: a person acting inside another account
// is still judged by their STORED role, never the role the switched account would grant them,
// because this credential is the cluster's and not any account's.
//
// # The three places a credential is judged
//
//  1. Stream open (ResolveWorkerCredential): digest -> row, then not revoked, not expired.
//  2. An OPEN stream, on a timer (every few seconds, idle or not), asks CheckWorkerStanding
//     (the row by id, fresh) and is ended once the record says revoked or expired, or after a
//     bounded run of failed reads (component/grpc calls_worker_stream_interceptor.go,
//     runWatched). The first version re-resolved the token under the worker marker, which the
//     engine's pin refused, and so never ended a stream (security review I1);
//     TestOpenWorkerStreamEndsAfterRevocationAndExpiry drives it through the real resolver.
//  3. EVERY processing call (processingOperator) re-reads the row by id, fresh: this is the
//     exact check, so a revoked worker is refused at its very next call, on any replica.
//
// All state is the stored row, so there is nothing per-replica to carry
// (TestRevokedCredentialStopsOnAnotherReplica).
//
// # Audit
//
// calls_worker_credential_created and _revoked name the person; _first_used names the
// credential. First use is stamped under the row's version fence, so two replicas seeing the
// first stream at once write exactly one stamp and one event (the loser's write is a lost
// fence and is dropped).
//
// Tests: worker_credential_db_test.go.

// The audit vocabulary; targetType callsWorkerCredential is on auditEvent's enum.
const (
	auditWorkerCredentialCreated   = "calls_worker_credential_created"
	auditWorkerCredentialRevoked   = "calls_worker_credential_revoked"
	auditWorkerCredentialFirstUsed = "calls_worker_credential_first_used"
)

const (
	workerCredentialConcept = "v1:calls:workerCredential"
	// maxWorkerCredentialDays is the longest a credential lives. A worker's operator mints a
	// new one before it ends; a leaked token is bounded by it even if nobody notices.
	maxWorkerCredentialDays = 90
	maxWorkerLabelLength    = 64
	// workerTokenBytes of randomness encode to exactly 43 base64url characters.
	workerTokenBytes = 32
)

// ErrWorkerCredentialInvalid is every way a presented credential does not stand: unknown,
// revoked, expired. One error on purpose: the worker is told nothing about which.
var ErrWorkerCredentialInvalid = errors.New("calls worker credential does not stand")

const (
	workerNotAPerson = "A speech worker credential is minted, listed and revoked only by a person in their own signed-in session. Sign in as yourself and try again."
	workerOwnerOnly  = "Only an owner can manage speech worker credentials, judged on the role stored for you rather than the one this session claims."
	workerInARun     = "A speech worker credential is minted only by a person in Deployables, because a run's journal would keep the token. Mint it there."
)

// storedOwnerReader is the one thing the integration asks of its engine beyond Execute:
// whether a person's STORED role is owner (memql.MemQLEngine.StoredRoleIsOwner).
type storedOwnerReader interface {
	StoredRoleIsOwner(ctx context.Context, userID string) (bool, error)
}

// workerCredentialRow is one stored credential, ids bare.
type workerCredentialRow struct {
	ID, Label, MintedBy, Digest       string
	ExpiresAt, RevokedAt, FirstUsedAt time.Time
	Version                           time.Time
}

func workerCredentialFromRow(r map[string]any) workerCredentialRow {
	return workerCredentialRow{
		ID: memql.BareShortId(rowString(r, "id")), Label: rowString(r, "label"), MintedBy: memql.BareShortId(rowString(r, "mintedBy")),
		Digest: rowString(r, "digest"), ExpiresAt: rowTime(r, "expiresAt"), RevokedAt: rowTime(r, "revokedAt"),
		FirstUsedAt: rowTime(r, "firstUsedAt"), Version: rowTime(r, "createdAt"),
	}
}

// standing reports whether the credential may be used at now.
func (c workerCredentialRow) standing(now time.Time) bool {
	return c.RevokedAt.IsZero() && !c.ExpiresAt.IsZero() && now.Before(c.ExpiresAt)
}

// ---------------------------------------------------------------------------
// the store
// ---------------------------------------------------------------------------

// workerCredentialByDigest finds the row a presented token's digest names. Fresh, as the
// cluster acting: a revocation written on another replica is read here at once.
func (s *Store) workerCredentialByDigest(ctx context.Context, digest string) (*workerCredentialRow, error) {
	call, err := langparser.RenderCall("callsWorkerCredentialByDigest", map[string]any{"digest": digest})
	rows, err := s.readAsCluster(ctx, "the worker credential", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := workerCredentialFromRow(rows[0])
	return &row, nil
}

// workerCredentialByID is what every processing call re-reads.
func (s *Store) workerCredentialByID(ctx context.Context, credentialID string) (*workerCredentialRow, error) {
	call, err := langparser.RenderCall("callsWorkerCredentialById", map[string]any{"id": memql.BareShortId(credentialID)})
	rows, err := s.readAsCluster(ctx, "the worker credential", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := workerCredentialFromRow(rows[0])
	return &row, nil
}

func (s *Store) workerCredentials(ctx context.Context) ([]workerCredentialRow, error) {
	call, err := langparser.RenderCall("callsWorkerCredentialsAll", nil)
	rows, err := s.readAsCluster(ctx, "the worker credentials", call, err)
	if err != nil {
		return nil, err
	}
	out := make([]workerCredentialRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, workerCredentialFromRow(r))
	}
	return out, nil
}

func (s *Store) createWorkerCredential(ctx context.Context, c workerCredentialRow, versionTime time.Time) error {
	cluster, err := asCluster(ctx)
	if err != nil {
		return err
	}
	call, err := langparser.RenderCall("createCallsWorkerCredential", map[string]any{
		"credentialId": c.ID, "versionTime": versionStamp(versionTime), "label": c.Label,
		"mintedBy": c.MintedBy, "digest": c.Digest, "expiresAt": versionStamp(c.ExpiresAt),
	})
	return s.write(witnessedAbsent(cluster, workerCredentialConcept, c.ID), "the worker credential", call, err)
}

// updateWorkerCredential writes a revocation or a first-use stamp against the version it
// was decided from, so a concurrent writer on another replica loses the fence.
func (s *Store) updateWorkerCredential(ctx context.Context, c workerCredentialRow, revokedAt, firstUsedAt, versionTime time.Time) error {
	cluster, err := asCluster(ctx)
	if err != nil {
		return err
	}
	fenced, err := witnessed(cluster, workerCredentialConcept, c.ID, c.Version)
	if err != nil {
		return err
	}
	args := map[string]any{"credentialId": c.ID, "versionTime": versionStamp(versionTime)}
	if !revokedAt.IsZero() {
		args["revokedAt"] = versionStamp(revokedAt)
	}
	if !firstUsedAt.IsZero() {
		args["firstUsedAt"] = versionStamp(firstUsedAt)
	}
	call, err := langparser.RenderCall("updateCallsWorkerCredential", args)
	return s.write(fenced, "the worker credential", call, err)
}

// writeWorkerAudit writes one v1:identity:auditEvent. The token and its digest are in none
// of it; detail carries the label and the minter only.
func (s *Store) writeWorkerAudit(ctx context.Context, action, credentialID, actorID, actorEmail, actorRole string, detail map[string]any, at time.Time) error {
	call, err := langparser.RenderCall("createAuditEvent", map[string]any{
		"eventId": "calls-worker-" + id.NewShortId(), "occurredAt": at.UTC().Format(time.RFC3339Nano),
		"category": "authorization", "action": action, "actorUserId": actorID, "actorEmail": actorEmail, "actorRole": actorRole,
		"targetType": "callsWorkerCredential", "targetId": credentialID, "outcome": "success", "detail": detail,
	})
	return s.write(auth.ContextWithInternalOrigin(ctx), "the audit event", call, err)
}

// ---------------------------------------------------------------------------
// the mint gate
// ---------------------------------------------------------------------------

// workerManager is the gate of mint, list and revoke: refuses a run, then a call that is not
// a person's own session, then a stored role that is not owner. The capability part is the
// engine's, declared on the builtins. It answers the person.
func (i *Integration) workerManager(ctx context.Context) (string, error) {
	if err := refuseInARun(ctx, workerInARun); err != nil {
		return "", err
	}
	userID, err := auth.RequirePersonSession(ctx)
	if err != nil {
		return "", refuse("%s", workerNotAPerson)
	}
	reader, ok := i.store.engine.(storedOwnerReader)
	if !ok {
		// Fail closed: an engine that cannot read the stored role cannot vouch for anyone.
		return "", refuse("%s", workerOwnerOnly)
	}
	owner, err := reader.StoredRoleIsOwner(memql.ContextWithFreshRead(ctx), userID)
	if err != nil {
		return "", i.failed("workerCredential", "", err)
	}
	if !owner {
		return "", refuse("%s", workerOwnerOnly)
	}
	return memql.BareShortId(userID), nil
}

// ---------------------------------------------------------------------------
// mint, list, revoke
// ---------------------------------------------------------------------------

func (i *Integration) handleWorkerCredentialCreate(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	person, err := i.workerManager(ctx)
	if err != nil {
		return nil, err
	}
	for k := range args {
		if k != "label" && k != "expiresInDays" {
			return nil, refuse("A worker credential takes a label and, optionally, a number of days.")
		}
	}
	label := strings.TrimSpace(asString(args["label"]))
	if label == "" || utf8.RuneCountInString(label) > maxWorkerLabelLength {
		return nil, refuse("Name the worker in %d characters or fewer.", maxWorkerLabelLength)
	}
	days := int64(maxWorkerCredentialDays)
	if v, present := args["expiresInDays"]; present && v != nil {
		n, ok := processingInteger(v)
		if !ok || n < 1 || n > maxWorkerCredentialDays {
			return nil, refuse("Choose between 1 and %d days before the credential expires.", maxWorkerCredentialDays)
		}
		days = n
	}
	pepper, err := i.service.pepperOr(ctx, callrules.ErrNotFound)
	if err != nil {
		return nil, i.failed("workerCredentialCreate", "", err)
	}
	raw := make([]byte, workerTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, i.failed("workerCredentialCreate", "", err)
	}
	token := auth.CallsWorkerTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	now := i.now()
	row := workerCredentialRow{
		ID: id.NewShortId(), Label: label, MintedBy: person, Digest: callrules.Digest(pepper, []byte(token)),
		ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour).Truncate(time.Microsecond),
	}
	// The row is written before the token leaves this function: a failed write returns no token.
	if err := i.store.createWorkerCredential(ctx, row, now); err != nil {
		return nil, i.failed("workerCredentialCreate", "", err)
	}
	i.workerAudit(ctx, auditWorkerCredentialCreated, row.ID, true, map[string]any{"label": label, "expiresAt": row.ExpiresAt.Format(time.RFC3339), "mintedBy": person})
	return i.node("workerCredentialCreate", map[string]any{
		"credentialId": row.ID, "token": token, "label": label, "expiresAt": row.ExpiresAt.Format(time.RFC3339Nano),
	})
}

func (i *Integration) handleWorkerCredentials(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if _, err := i.workerManager(ctx); err != nil {
		return nil, err
	}
	rows, err := i.store.workerCredentials(ctx)
	if err != nil {
		return nil, i.failed("workerCredentials", "", err)
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].Version.After(rows[b].Version) })
	now := i.now()
	list := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		item := map[string]any{
			"credentialId": r.ID, "label": r.Label, "mintedBy": r.MintedBy, "expiresAt": r.ExpiresAt.Format(time.RFC3339Nano),
			"standing": r.standing(now),
		}
		if !r.RevokedAt.IsZero() {
			item["revokedAt"] = r.RevokedAt.Format(time.RFC3339Nano)
		}
		if !r.FirstUsedAt.IsZero() {
			item["firstUsedAt"] = r.FirstUsedAt.Format(time.RFC3339Nano)
		}
		list = append(list, item)
	}
	return i.node("workerCredentials", map[string]any{"credentials": list})
}

func (i *Integration) handleWorkerCredentialRevoke(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if _, err := i.workerManager(ctx); err != nil {
		return nil, err
	}
	credentialID := memql.BareShortId(strings.TrimSpace(asString(args["credentialId"])))
	if credentialID == "" || len(credentialID) > 128 {
		return nil, refuse("Choose the credential to revoke.")
	}
	// A few attempts, not a recursion: another writer (a first-use stamp, another revoke) may move
	// the row between the read and the fenced write, and each attempt decides again from a fresh read.
	for attempt := 0; attempt < revokeAttempts; attempt++ {
		row, err := i.store.workerCredentialByID(memql.ContextWithFreshRead(ctx), credentialID)
		if err != nil {
			return nil, i.failed("workerCredentialRevoke", credentialID, err)
		}
		if row == nil {
			return nil, refuse("No speech worker credential has that id. Reload the list and choose one of them.")
		}
		if !row.RevokedAt.IsZero() {
			return i.node("workerCredentialRevoke", map[string]any{"credentialId": row.ID, "revokedAt": row.RevokedAt.Format(time.RFC3339Nano)})
		}
		now := i.now()
		err = i.store.updateWorkerCredential(ctx, *row, now, time.Time{}, now)
		if errors.Is(err, memql.ErrRowVersionChanged) {
			continue
		}
		if err != nil {
			return nil, i.failed("workerCredentialRevoke", credentialID, err)
		}
		i.workerAudit(ctx, auditWorkerCredentialRevoked, row.ID, true, map[string]any{"label": row.Label})
		return i.node("workerCredentialRevoke", map[string]any{"credentialId": row.ID, "revokedAt": now.Format(time.RFC3339Nano)})
	}
	return nil, refuse("The credential changed while it was being revoked. Try again.")
}

// revokeAttempts bounds the revoke's read-decide-write retries against concurrent writers.
const revokeAttempts = 4

// workerAudit records the act. A failed write is logged and never fails the act: the credential
// row is the authority, the event its record. person says whether the caller is a person (mint,
// revoke) or the credential itself (first use).
func (i *Integration) workerAudit(ctx context.Context, action, credentialID string, person bool, detail map[string]any) {
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var actorID, actorEmail, actorRole string
	if person {
		if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
			actorID, actorEmail, actorRole = ac.UserId, ac.PrimaryEmail, string(ac.Role)
		}
	} else {
		// First use has no person: the event is the cluster's own record of the credential.
		actorID = "worker:" + credentialID
		cluster, err := asCluster(detached)
		if err != nil {
			i.logger.Warn("calls: the audit event for a worker credential did not land", "action", action, "credentialId", credentialID, "reason", failureReason(err))
			return
		}
		detached = cluster
	}
	if err := i.store.writeWorkerAudit(detached, action, credentialID, actorID, actorEmail, actorRole, detail, i.now()); err != nil {
		i.logger.Warn("calls: the audit event for a worker credential did not land", "action", action, "credentialId", credentialID, "reason", failureReason(err))
	}
}

// ---------------------------------------------------------------------------
// resolving a presented credential
// ---------------------------------------------------------------------------

// ResolveWorkerCredential is the stream interceptor's resolver: the stored record decides, fresh,
// on any replica. A credential that does not stand answers ErrWorkerCredentialInvalid; a lookup
// that failed wraps auth.ErrCallsWorkerUnavailable so the stream answers a retryable status.
// The token is never in an error or a log line. The first stream a credential opens stamps
// firstUsedAt and writes the audit event, under the row's version fence (see the file note).
func (i *Integration) ResolveWorkerCredential(ctx context.Context, token string) (auth.CallsWorker, error) {
	if !auth.CallsWorkerTokenWellFormed(token) {
		return auth.CallsWorker{}, ErrWorkerCredentialInvalid
	}
	// The reads below run as the deployment, whatever marker the caller's context carries: the
	// engine's pin refuses every read for a worker context, which once made this resolver report
	// "unavailable" for a revoked credential too (security review I1). Stripping it HERE means no
	// caller can bring that back.
	ctx = auth.WithoutCallsWorker(ctx)
	unavailable := func(err error) error { return fmt.Errorf("%w: %v", auth.ErrCallsWorkerUnavailable, scrubbed(err)) }
	pepper, err := i.workerPepper(ctx)
	if err != nil {
		if errors.Is(err, ErrWorkerCredentialInvalid) {
			return auth.CallsWorker{}, err
		}
		return auth.CallsWorker{}, unavailable(err)
	}
	row, err := i.store.workerCredentialByDigest(memql.ContextWithFreshRead(ctx), callrules.Digest(pepper, []byte(token)))
	if err != nil {
		return auth.CallsWorker{}, unavailable(err)
	}
	now := i.now()
	if row == nil || !row.standing(now) {
		return auth.CallsWorker{}, ErrWorkerCredentialInvalid
	}
	if i.afterWorkerRead != nil {
		i.afterWorkerRead()
	}
	if row.FirstUsedAt.IsZero() {
		err := i.store.updateWorkerCredential(ctx, *row, time.Time{}, now, now)
		switch {
		case err == nil:
			i.workerAudit(ctx, auditWorkerCredentialFirstUsed, row.ID, false, map[string]any{"label": row.Label})
		case errors.Is(err, memql.ErrRowVersionChanged):
			// Another writer moved the row first: another replica's first-use stamp, which is the
			// whole point of the fence, or a REVOCATION. The decision above was made on the row as
			// read, so decide again from a fresh read by id before admitting the stream
			// (security review M3).
			fresh, rerr := i.store.workerCredentialByID(memql.ContextWithFreshRead(ctx), row.ID)
			if rerr != nil {
				return auth.CallsWorker{}, unavailable(rerr)
			}
			if fresh == nil || !fresh.standing(i.now()) {
				return auth.CallsWorker{}, ErrWorkerCredentialInvalid
			}
		default:
			i.logger.Warn("calls: a worker credential's first use was not stamped", "credentialId", row.ID, "reason", failureReason(err))
		}
	}
	return auth.CallsWorker{CredentialID: row.ID, OwnerUserID: row.MintedBy}, nil
}

// workerPepper is the key pepper, kept in the process once read: it is written once and never
// generated again (config.go ensurePepper), so a cached copy cannot go stale, and an unauthenticated
// dial presenting a well-formed unknown token then costs one digest lookup, not a secret read and
// a decryption as well (security review M4, first half; a per-peer limit is deferred).
func (i *Integration) workerPepper(ctx context.Context) ([]byte, error) {
	i.workerPepperMu.Lock()
	defer i.workerPepperMu.Unlock()
	if i.workerPepperCache != nil {
		return i.workerPepperCache, nil
	}
	pepper, err := i.service.pepperOr(ctx, ErrWorkerCredentialInvalid)
	if err != nil {
		return nil, err
	}
	i.workerPepperCache = pepper
	return pepper, nil
}

// CheckWorkerStanding is the open stream's re-check (component/grpc CallsWorkerStanding): the
// stored row by id, fresh, on any replica. (true, nil) the credential stands, (false, nil) it is
// revoked, expired or gone, an error the row could not be read. No pepper, no digest.
func (i *Integration) CheckWorkerStanding(ctx context.Context, w auth.CallsWorker) (bool, error) {
	ctx = auth.WithoutCallsWorker(ctx)
	row, err := i.store.workerCredentialByID(memql.ContextWithFreshRead(ctx), w.CredentialID)
	if err != nil {
		return false, scrubbed(err)
	}
	return row != nil && row.standing(i.now()), nil
}

// workerStands is the per-call check of the processing builtins: the stored row by id, fresh,
// live and unexpired. A lookup that fails is a refusal, never an admission.
func (i *Integration) workerStands(ctx context.Context, w auth.CallsWorker) error {
	// The read runs as the deployment: the worker marker would have the engine's pin refuse it.
	ctx = auth.WithoutCallsWorker(ctx)
	row, err := i.store.workerCredentialByID(memql.ContextWithFreshRead(ctx), w.CredentialID)
	if err != nil {
		i.logger.Warn("calls: a worker credential could not be read", "credentialId", w.CredentialID, "reason", failureReason(err), "err", err.Error())
		return accountRefusal("processing_unavailable")
	}
	if row == nil || !row.standing(i.now()) {
		return accountRefusal("processing_worker_credential_revoked")
	}
	return nil
}
