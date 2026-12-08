package memoryNodes

// lookup_table.go -- the lookup table: one shared table that finds rows by a
// payload field, in place of a partial index per feature on "MemoryNodes".
// Design record: docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md.
// Operator page: docs/public/operate/database-platform.md, "MemoryNodes lookups".
//
// # Why a table and not an index
//
// Every chunk of the hypertable carries a copy of every index, and PostgreSQL
// plans every read of it against every index of every chunk it could touch.
// On production (2026-11-29) that was 14 chunks times 45 indexes for a read
// that touches none of them, and 29 of the 45 existed so that one feature
// could find rows by one payload field. Measured locally on a copy shaped like
// production, planning a read by id took 2.28 ms with the 45 indexes and
// 0.75 ms with the 13 this work leaves. A lookup through this table is one
// descent of one ordinary index, however many chunks there are.
//
// # What an entry is
//
// One row per stored version per key whose field that version carries:
// (key, value, id, created_at). It holds what the partial index held, so the
// engine's read keeps its contract (latestLookupKeys): the table proposes
// candidate ids, and every id is read again at its latest version, where the
// whole filter, row authorization included, decides. An entry is a fact about
// one version only, which is why two writers of one row never wait for each
// other: they write two versions and two entries.
//
// # Who writes it
//
// The database, through row triggers on "MemoryNodes" (migration
// 20261129040000_memory_lookup_table), in the same transaction as the version.
// About forty places change rows without going through the engine's write path
// (erasure jobs, the account assignment rewrite, retention, purges, restores),
// and an older engine still running in a rollout writes rows too: only the
// database sees all of them.
//
// # What runs at install, by itself (LookupTableJob)
//
//  1. The migration creates the tables, the triggers and the keys, and reads no
//     row, so it cannot outlive the engine's start-up deadline.
//  2. One node at a time (a lease row) drops the five indexes nothing needs,
//     then fills the table concept by concept, checks each concept once, and
//     marks its keys ready.
//  3. Every node advertises that it can read the table; once every key is
//     ready and every running node has advertised, the switch turns on, one
//     way (EnableLookupTableReadsWhenReady, the reader handshake liveness and
//     account stamping use), and every node reads the 27 lookups from the table
//     within seconds.
//  4. A minute after the job first sees the switch on, it drops the 27 lookup
//     indexes.
//
// Nothing here deletes or rewrites a row of "MemoryNodes". Every index it drops
// can be rebuilt from the rows by the migration that built it, and a key's
// entries can be rewritten from the rows at any time by marking it filling
// (the operator page has the statement). A refill never empties the table
// first: a node reads a key as ready until its next reading of the switch, and
// the fill adds and removes entries per stored version, so it never takes away
// an entry a version calls for. If a step fails nothing is dropped: keys that
// are not ready keep the switch off and reads on the indexes.
//
// Tests: lookup_table_test.go (the lists), component/database
// lookup_table_job_db_test.go (the job against a scratch database), and
// component/memql lookup_table_db_test.go (triggers, reads, the index gate).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// LookupEquality is one payload field equal to one string: a condition a
// version must meet to carry an entry for a key, as a partial index's WHERE
// clause did.
type LookupEquality struct {
	Field, Value string
}

// LookupKey is one lookup: one top-level payload field of one concept,
// optionally only on the versions that meet every equality of Partial.
type LookupKey struct {
	Key     int16
	Name    string
	Concept string
	Field   string
	Partial []LookupEquality
}

func (k LookupKey) partialJSON() string {
	m := make(map[string]string, len(k.Partial))
	for _, e := range k.Partial {
		m[e.Field] = e.Value
	}
	b, _ := json.Marshal(m) // map keys marshal sorted, so equal conditions render equal
	return string(b)
}

// LookupKeys is every key the lookup table holds. Keys 1-32 come from
// 20261129040000_memory_lookup_table, key 33 from the private-room migration,
// and keys 34-39 from the calls phone migration; TestLookupKeysAreTheMigratedKeys
// holds the migrated rows equal to this list. Each of the original keys replaces
// one concept's half of a lookup index of component/memql's payloadLookups; later
// keys use the same table without adding an index. Numbers are stable and never reused.
//
// A NEW LOOKUP IS A NEW KEY, NEVER A NEW INDEX ON "MemoryNodes"
// (TestMemoryNodesCarriesOnlyTheReviewedIndexes fails the build on one). Add it
// here with the next number, and insert its row in a new migration that holds
// SHARE ROW EXCLUSIVE on "MemoryNodes" while it does (LOCK TABLE, under a
// lock_timeout): that lock waits for every write in flight, as creating the
// triggers did, so no write can commit afterwards without the key in its
// trigger's view. The job fills and checks a new key by itself.
var LookupKeys = []LookupKey{
	{Key: 1, Name: "library.artifact.folderId", Concept: "v1:library:artifact", Field: "folderId"},
	{Key: 2, Name: "library.artifact.producedByRunId", Concept: "v1:library:artifact", Field: "producedByRunId"},
	{Key: 3, Name: "email.sendOperation.providerMessageId", Concept: "v1:email:sendOperation", Field: "providerMessageId"},
	{Key: 4, Name: "work.run.ownerUserId", Concept: "v1:work:run", Field: "ownerUserId"},
	{Key: 5, Name: "work.run.goalId", Concept: "v1:work:run", Field: "goalId"},
	{Key: 6, Name: "work.run.goalSignature.succeeded", Concept: "v1:work:run", Field: "goalSignature", Partial: []LookupEquality{{"status", "succeeded"}}},
	{Key: 7, Name: "work.run.automationName.reviseLibraryDocument", Concept: "v1:work:run", Field: "automationName", Partial: []LookupEquality{{"automationName", "reviseLibraryDocument"}}},
	{Key: 8, Name: "campaigns.recipient.emailDigest", Concept: "v1:campaigns:recipient", Field: "emailDigest"},
	{Key: 9, Name: "campaigns.consentEvent.emailDigest", Concept: "v1:campaigns:consentEvent", Field: "emailDigest"},
	{Key: 10, Name: "platform.siteAccessSession.tokenHash", Concept: "v1:platform:siteAccessSession", Field: "tokenHash"},
	{Key: 11, Name: "platform.siteAccessSession.codeId", Concept: "v1:platform:siteAccessSession", Field: "codeId"},
	{Key: 12, Name: "platform.siteAccessCode.codeHash", Concept: "v1:platform:siteAccessCode", Field: "codeHash"},
	{Key: 13, Name: "calls.history.keyId", Concept: "v1:calls:history", Field: "keyId"},
	{Key: 14, Name: "calls.seat.keyId", Concept: "v1:calls:seat", Field: "keyId"},
	{Key: 15, Name: "calls.seat.credentialId", Concept: "v1:calls:seat", Field: "credentialId"},
	{Key: 16, Name: "calls.credential.credentialDigest", Concept: "v1:calls:credential", Field: "credentialDigest"},
	{Key: 17, Name: "calls.simulatedWalletEntry.keyId", Concept: "v1:calls:simulatedWalletEntry", Field: "keyId"},
	{Key: 18, Name: "calls.room.fundingPassId", Concept: "v1:calls:room", Field: "fundingPassId"},
	{Key: 19, Name: "calls.credential.keyId", Concept: "v1:calls:credential", Field: "keyId"},
	{Key: 20, Name: "calls.key.digest", Concept: "v1:calls:key", Field: "digest"},
	{Key: 21, Name: "calls.session.tokenDigest", Concept: "v1:calls:session", Field: "tokenDigest"},
	{Key: 22, Name: "calls.room.guestDigest", Concept: "v1:calls:room", Field: "guestDigest"},
	{Key: 23, Name: "calls.scheduledCall.guestDigest", Concept: "v1:calls:scheduledCall", Field: "guestDigest"},
	{Key: 24, Name: "calls.room.hostDigest", Concept: "v1:calls:room", Field: "hostDigest"},
	{Key: 25, Name: "calls.scheduledCall.hostDigest", Concept: "v1:calls:scheduledCall", Field: "hostDigest"},
	{Key: 26, Name: "calls.seat.roomId", Concept: "v1:calls:seat", Field: "roomId"},
	{Key: 27, Name: "calls.queueEntry.roomId", Concept: "v1:calls:queueEntry", Field: "roomId"},
	{Key: 28, Name: "calls.room.keyId", Concept: "v1:calls:room", Field: "keyId"},
	{Key: 29, Name: "calls.scheduledCall.keyId", Concept: "v1:calls:scheduledCall", Field: "keyId"},
	{Key: 30, Name: "calls.room.mediaServerId.open", Concept: "v1:calls:room", Field: "mediaServerId", Partial: []LookupEquality{{"status", "open"}}},
	{Key: 31, Name: "calls.room.mediaServerId", Concept: "v1:calls:room", Field: "mediaServerId"},
	{Key: 32, Name: "platform.inboundRequest.status.failed", Concept: "v1:platform:inboundRequest", Field: "status", Partial: []LookupEquality{{"status", "failed"}}},
	{Key: 33, Name: "calls.privateRoom.codeDigest", Concept: "v1:calls:privateRoom", Field: "codeDigest"},
	{Key: 34, Name: "calls.phoneRecord.keyId", Concept: "v1:calls:phoneRecord", Field: "keyId"},
	{Key: 35, Name: "calls.phoneRecord.externalId", Concept: "v1:calls:phoneRecord", Field: "externalId"},
	{Key: 36, Name: "calls.phoneRecord.address", Concept: "v1:calls:phoneRecord", Field: "address"},
	{Key: 37, Name: "calls.phoneRecord.roomId", Concept: "v1:calls:phoneRecord", Field: "roomId"},
	{Key: 38, Name: "calls.phoneRecord.operationId", Concept: "v1:calls:phoneRecord", Field: "operationId"},
	{Key: 39, Name: "calls.phoneRecord.workPending", Concept: "v1:calls:phoneRecord", Field: "workPending"},
}

// LookupKeyFor returns the key that holds field of concept under exactly the
// conditions partial, if one does. The order of partial does not matter.
func LookupKeyFor(concept, field string, partial []LookupEquality) (int16, bool) {
	want := LookupKey{Partial: partial}.partialJSON()
	for _, k := range LookupKeys {
		if k.Concept == concept && k.Field == field && k.partialJSON() == want {
			return k.Key, true
		}
	}
	return 0, false
}

// The three lists below divide the indexes "MemoryNodes" carried on production
// on 2026-11-29 (45; a fresh install has 44, without TimescaleDB's default
// time index).

// LookupTableRetiredIndexes are the 27 lookup indexes the table replaces. The
// job drops them a minute after the switch is on.
var LookupTableRetiredIndexes = []string{
	"memory_nodes_library_folder_lookup_idx",
	"memory_nodes_library_run_lookup_idx",
	"memory_nodes_email_provider_lookup_idx",
	"memory_nodes_work_run_owner_lookup_idx",
	"memory_nodes_work_run_goal_lookup_idx",
	"memory_nodes_work_run_signature_lookup_idx",
	"memory_nodes_work_run_revision_lookup_idx",
	"memory_nodes_recipient_digest_lookup_idx",
	"memory_nodes_consent_digest_lookup_idx",
	"memory_nodes_access_tokenhash_lookup_idx",
	"memory_nodes_access_codeid_lookup_idx",
	"memory_nodes_access_codehash_lookup_idx",
	"memory_nodes_calls_history_key_lookup_idx",
	"memory_nodes_calls_seat_credential_lookup_idx",
	"memory_nodes_calls_credential_digest_lookup_idx",
	"memory_nodes_calls_simulation_key_lookup_idx",
	"memory_nodes_calls_funding_pass_lookup_idx",
	"memory_nodes_calls_credential_key_lookup_idx",
	"memory_nodes_calls_key_digest_lookup_idx",
	"memory_nodes_calls_session_digest_lookup_idx",
	"memory_nodes_calls_guest_digest_lookup_idx",
	"memory_nodes_calls_host_digest_lookup_idx",
	"memory_nodes_calls_room_lookup_idx",
	"memory_nodes_calls_key_lookup_idx",
	"memory_nodes_calls_open_room_lookup_idx",
	"memory_nodes_calls_media_server_lookup_idx",
	"memory_nodes_inbound_failed_lookup_idx",
}

// UnneededMemoryNodesIndexes are five indexes no read needs (evidence in the
// design record, measured on production on 2026-11-29). The job drops them
// before it fills the table.
//
//   - the two JSON-search (GIN) indexes: no code filters on metadata, and the
//     engine's one provenance comparison (provenance->>'kind' = ...) is a form
//     a GIN index cannot answer;
//   - work recovery: its reader moved to work_run_heads, and the work
//     retention's parent check plans just as well on the latest-row index;
//   - sign-in activity by time: (concept, "createdAt", id) answers the prune;
//   - TimescaleDB's default ("createdAt" DESC) index, which only installations
//     converted before any one-column createdAt index existed carry: the one
//     read that chose it (one version by id and time) is served by
//     (id, "createdAt" DESC) in the same time.
var UnneededMemoryNodesIndexes = []string{
	"memory_nodes_metadata_gin_idx",
	"idx_memorynodes_provenance",
	"memory_nodes_work_recovery_idx",
	"memory_nodes_auth_activity_created_at_idx",
	"MemoryNodes_createdAt_idx",
}

// ReviewedMemoryNodesIndexes are the 13 indexes "MemoryNodes" keeps. A
// migration that adds any other fails TestMemoryNodesCarriesOnlyTheReviewedIndexes:
// every index is copied to every chunk and planned by every read of the table.
// Two of them are lookups that stay indexes, because their readers need an
// exact answer rather than candidates: the work journal (seven hand-written
// statements read versions through it, retention's delete guards among them)
// and the sign-in session by token hash (kept when it was the revocation
// check, which let a request through on a miss; since 2026-12-01 that check
// reads the session by id, and what still reads through this index is logout,
// where a miss leaves a session unrevoked).
var ReviewedMemoryNodesIndexes = []string{
	"MemoryNodes_pkey",
	"memory_nodes_id_created_at_desc_idx",
	"memory_nodes_concept_id_created_at_desc_idx",
	"memory_nodes_retention_time_idx",
	"memory_nodes_concept_idx",
	"memory_nodes_work_journal_lookup_idx",
	"memory_nodes_auth_session_hash_lookup_idx",
	"memory_nodes_work_run_owner_walk_idx",
	"memory_nodes_library_owner_page_idx",
	"memory_nodes_retention_goal_idx",
	"idx_memorynodes_account",
	"memory_nodes_document_version_history_idx",
	"memory_nodes_auth_activity_retired_hash_idx",
}

// The lookup table's own relations, named in one place.
const (
	lookupTable        = "memory_lookup"
	lookupKeysTable    = "memory_lookup_keys"
	lookupStorageTable = "memory_lookup_storage"
	lookupReadersTable = "memory_lookup_readers"
)

// lookupTriggers are the row triggers every relation of "MemoryNodes" (the
// hypertable and each chunk) must carry for the table to stay right.
var lookupTriggers = []string{"memory_lookup_insert", "memory_lookup_update", "memory_lookup_delete"}

// LookupTableState is what a node reads to decide how to look rows up.
type LookupTableState struct {
	// Reads is the cluster's one-way switch: lookups served by the table read
	// the table. Before it is on they read their indexes.
	Reads bool
	// Ready holds the keys whose entries are complete. With Reads on, a lookup
	// whose key is not ready reads the whole concept instead (its index may be
	// gone): slow, never wrong.
	Ready map[int16]bool
	// AllReady says every key in memory_lookup_keys is ready: the condition
	// under which this node may turn the switch on.
	AllReady bool
}

// ReadLookupTableState reads the switch and the key states in one statement.
func ReadLookupTableState(ctx context.Context, db bun.IDB) (LookupTableState, error) {
	state := LookupTableState{Ready: map[int16]bool{}}
	var ready []int64
	var keys int
	err := db.QueryRowContext(ctx, `SELECT s.enabled,
	       count(k.key),
	       COALESCE(array_agg(k.key::bigint) FILTER (WHERE k.state = 'ready'), '{}')
	  FROM memory_lookup_storage s LEFT JOIN memory_lookup_keys k ON true
	 WHERE s.singleton GROUP BY s.enabled`).Scan(&state.Reads, &keys, pgdialect.Array(&ready))
	if err != nil {
		return state, err
	}
	for _, k := range ready {
		state.Ready[int16(k)] = true
	}
	state.AllReady = keys > 0 && len(ready) == keys
	return state, nil
}

// EnableLookupTableReadsWhenReady is the lookup table's reader handshake: a node
// advertises that it reads lookups from the table once the switch is on, and the
// switch turns on, one way, once every non-stopped node has said so within 30
// seconds (enableObservationsWhenReady). allowActivation is the caller's word
// that every key is ready: a node passes false while any is still filling, and
// still advertises. An older engine, which reads only the indexes, never
// advertises, so the switch waits for the last one to stop. That is what lets
// the job drop the indexes a minute later without an old pod still reading
// through them.
func EnableLookupTableReadsWhenReady(ctx context.Context, db *bun.DB, nodeID string, allowActivation bool) (bool, error) {
	return enableObservationsWhenReady(ctx, db, nodeID, lookupStorageTable, lookupReadersTable, allowActivation)
}

// lookupLease is how long a node keeps the job after its last step. A node that
// stops lets another take over within this time; that node starts the
// unfinished concept over, which writes nothing twice (entries are keyed by
// their content).
const lookupLease = 2 * time.Minute

// ClaimLookupTableJob takes or renews the job's lease for nodeID and reports
// whether this node holds it. Holding it is about load, not correctness: two
// nodes reconciling the same versions write the same entries.
func ClaimLookupTableJob(ctx context.Context, db bun.IDB, nodeID string) (bool, error) {
	if strings.TrimSpace(nodeID) == "" {
		return false, nil
	}
	var held bool
	err := db.QueryRowContext(ctx, `UPDATE memory_lookup_storage
	   SET lease_node = ?, lease_until = clock_timestamp() + make_interval(secs => ?)
	 WHERE singleton AND (lease_until IS NULL OR lease_until < clock_timestamp() OR lease_node = ?)
	RETURNING true`, nodeID, lookupLease.Seconds(), nodeID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return held, err
}

// LookupTableStep says what one step of the job did.
type LookupTableStep struct {
	// Did is what the step was: "" when there was nothing to do, "drop-unneeded",
	// "fill", "check", "ready", "drop-retired", "window" (the daily check),
	// "drop-blocked" (a drop that could not have its lock; every drop waits) or
	// "drop-failed" (a drop that failed otherwise; that index is set aside).
	Did     string
	Concept string
	Index   string
	// Detail says why a drop was blocked or failed.
	Detail string
	// Missing and Extra count, in a check or the daily check, the entries the
	// versions called for that the table lacked (written now) and the entries
	// no version stands behind (removed now). Usually either is a write the
	// triggers did not see. A version deleted or rewritten in place while the
	// check read it can also leave one: the check's statement reads the
	// versions in one snapshot and writes after a newer commit, so it can put
	// back an entry that commit removed. Such an entry is a candidate the read
	// finds no matching latest row for, so it changes no answer.
	Missing, Extra int64
	// Problem is set when the job cannot go on: the triggers are missing or
	// disabled on some relation of "MemoryNodes". Every key is back to filling
	// and nothing is filled, marked or dropped while it is.
	Problem string
}

// The job's timing. Variables, not constants, only so a test can run the whole
// sequence in seconds; nothing outside a test sets them.
var (
	// lookupBatch is how many versions one fill or check statement reads.
	lookupBatch = 500
	// lookupDropDelay is how long after the job first sees the switch on it
	// drops the 27 lookup indexes: every node re-reads the switch every five
	// seconds, so by then none sends a lookup through an index.
	lookupDropDelay = time.Minute
	// lookupDropBackoff is how long every drop waits after one could not get
	// its lock, or while another session builds an index on the table.
	lookupDropBackoff = 30 * time.Second
	// lookupDropFailedBackoff is how long an index whose drop failed otherwise
	// is set aside, so one index never stalls the fill or the daily check.
	lookupDropFailedBackoff = 10 * time.Minute
	// lookupCheckEvery and lookupCheckWindow: once a day the job checks the
	// versions written in the last two days. A hole can open only through a
	// write the triggers did not see, and those are recent; a full check is a
	// refill (the operator page).
	lookupCheckEvery  = 24 * time.Hour
	lookupCheckWindow = 48 * time.Hour
	// lookupDropLockTimeout bounds how long a DROP INDEX waits for each lock
	// it needs (ACCESS EXCLUSIVE on the table and each chunk). While it waits,
	// every later read and write of the table queues behind it, so the wait is
	// short, and after one that ran out every drop waits lookupDropBackoff: a
	// transaction that holds the table for minutes (an export's snapshot, a
	// slow read) costs one half-second stall per backoff, not one per step.
	lookupDropLockTimeout = "500ms"
)

// SetLookupTableTimingForTest shortens the job's waits and batches, and returns
// a function that restores them. For tests only.
func SetLookupTableTimingForTest(batch int, dropDelay, dropBackoff time.Duration) func() {
	b, d, o := lookupBatch, lookupDropDelay, lookupDropBackoff
	lookupBatch, lookupDropDelay, lookupDropBackoff = batch, dropDelay, dropBackoff
	return func() { lookupBatch, lookupDropDelay, lookupDropBackoff = b, d, o }
}

// LookupTableJob is the job's in-memory progress on the node holding the lease.
// Nothing of it is saved: a node that takes the job over starts the concept it
// finds unfinished over, so a restart costs a repeated read, never a hole.
type LookupTableJob struct {
	pass   *lookupPass
	window []string // concepts the daily check has still to read
	// dropsHeldUntil holds every drop after one could not get its lock;
	// dropRetryAt sets aside one index whose drop failed otherwise.
	dropsHeldUntil time.Time
	dropRetryAt    map[string]time.Time
}

// lookupPass is one walk of one concept's versions.
type lookupPass struct {
	concept    string
	mode       string // "fill", "check" or "window"
	generation int    // the highest key generation of the concept when the fill began
	cursorID   string
	cursorAt   time.Time
	since      time.Time // window only
	missing    int64
	extra      int64
}

// Step does one unit of the job: one drop, one batch of a fill or a check,
// marking a concept ready, or one batch of the daily check. It holds no lock
// a writer waits for except a DROP INDEX's, which is bounded.
func (j *LookupTableJob) Step(ctx context.Context, db *bun.DB) (LookupTableStep, error) {
	if j.dropRetryAt == nil {
		j.dropRetryAt = map[string]time.Time{}
	}
	missing, err := missingLookupTriggers(ctx, db)
	if err != nil {
		return LookupTableStep{}, err
	}
	if len(missing) > 0 {
		// Writes are getting no entries, so no key is complete any more. Every
		// key goes back to filling: every node reads those lookups from the whole
		// concept (slow, never wrong) instead of from a table that misses every
		// row written since, and the job fills and checks them again by itself
		// once the triggers are back. Only ready keys are touched, so a long
		// outage does not bump a generation every step; the pass in memory is
		// dropped, so none that began before can mark a key.
		j.pass, j.window = nil, nil
		if _, err := db.ExecContext(ctx, `UPDATE memory_lookup_keys SET state = 'filling', generation = generation + 1 WHERE state = 'ready'`); err != nil {
			return LookupTableStep{}, err
		}
		return LookupTableStep{Problem: "the lookup triggers are missing or disabled on " + strings.Join(missing, ", ") +
			"; every key is back to filling, so lookups read whole concepts, and nothing is filled, marked ready or dropped until the triggers are back"}, nil
	}
	if j.pass != nil {
		return j.continuePass(ctx, db)
	}
	if step, did, err := j.dropNext(ctx, db, UnneededMemoryNodesIndexes, "drop-unneeded"); did || err != nil {
		return step, err
	}
	concept, generation, err := nextFillingConcept(ctx, db)
	if err != nil {
		return LookupTableStep{}, err
	}
	if concept != "" {
		j.pass = &lookupPass{concept: concept, mode: "fill", generation: generation}
		return j.continuePass(ctx, db)
	}
	// Every key is ready. The times are the database's, so a node whose clock
	// runs behind cannot shorten the wait before the drops.
	var enabled, dropsDue, checkDue bool
	if err := db.QueryRowContext(ctx, `UPDATE memory_lookup_storage
	   SET reads_since = CASE WHEN enabled THEN COALESCE(reads_since, clock_timestamp()) END
	 WHERE singleton
	RETURNING enabled,
	          enabled AND clock_timestamp() - reads_since >= make_interval(secs => ?),
	          checked_at IS NULL OR clock_timestamp() - checked_at >= make_interval(secs => ?)`,
		lookupDropDelay.Seconds(), lookupCheckEvery.Seconds()).Scan(&enabled, &dropsDue, &checkDue); err != nil {
		return LookupTableStep{}, err
	}
	if !enabled {
		return LookupTableStep{}, nil
	}
	if dropsDue {
		if step, did, err := j.dropNext(ctx, db, LookupTableRetiredIndexes, "drop-retired"); did || err != nil {
			return step, err
		}
	}
	if j.window == nil && checkDue {
		j.window = lookupConcepts()
	}
	if len(j.window) > 0 {
		concept := j.window[0]
		j.window = j.window[1:]
		j.pass = &lookupPass{concept: concept, mode: "window", since: time.Now().Add(-lookupCheckWindow)}
		return j.continuePass(ctx, db)
	}
	if j.window != nil {
		j.window = nil
		_, err := db.ExecContext(ctx, `UPDATE memory_lookup_storage SET checked_at = clock_timestamp() WHERE singleton`)
		return LookupTableStep{}, err
	}
	return LookupTableStep{}, nil
}

// continuePass reads the next batch of the pass in progress and, at its end,
// moves the pass on: a fill to its check, a clean check to marking the
// concept's keys ready, a check that found a hole to another check.
func (j *LookupTableJob) continuePass(ctx context.Context, db *bun.DB) (LookupTableStep, error) {
	p := j.pass
	read, missing, extra, lastID, lastAt, err := reconcileLookupBatch(ctx, db, p)
	if err != nil {
		return LookupTableStep{}, err
	}
	step := LookupTableStep{Did: p.mode, Concept: p.concept}
	if p.mode != "fill" {
		p.missing += missing
		p.extra += extra
	}
	if read == lookupBatch {
		p.cursorID, p.cursorAt = lastID, lastAt
		return step, nil
	}
	// The walk of this concept is over.
	j.pass = nil
	switch p.mode {
	case "fill":
		j.pass = &lookupPass{concept: p.concept, mode: "check", generation: p.generation}
		return step, nil
	case "check":
		step.Missing, step.Extra = p.missing, p.extra
		if p.missing+p.extra > 0 {
			// Something wrote versions the triggers did not see while the
			// concept was being filled. Every hole found is repaired; the
			// concept is checked again before it can be marked ready.
			j.pass = &lookupPass{concept: p.concept, mode: "check", generation: p.generation}
			return step, nil
		}
		res, err := db.ExecContext(ctx, `UPDATE memory_lookup_keys SET state = 'ready'
		 WHERE concept = ? AND state = 'filling' AND generation <= ?`, p.concept, p.generation)
		if err != nil {
			return step, err
		}
		if marked, err := res.RowsAffected(); err != nil || marked == 0 {
			// A refill, or the triggers going missing, bumped a key's generation
			// after this pass began: the pass proves nothing about it, and the
			// next step starts the concept over.
			return step, err
		}
		step.Did = "ready"
		return step, nil
	default: // window
		step.Missing, step.Extra = p.missing, p.extra
		return step, nil
	}
}

// reconcileLookupBatch reads the next batch of the pass's versions and makes
// the table hold exactly the entries those versions call for: it writes the
// missing ones and removes the ones no version of the batch stands behind. It
// returns how many versions it read, what it wrote and removed, and the last
// version, the cursor of the next batch.
//
// THE WALK. A fill or check walks the concept's versions in the latest-row
// index's order (concept, id, "createdAt" DESC), from the cursor: the
// `id >= cursor` term is the index condition, so a batch starts where the last
// one ended instead of at the concept's first version. The daily check walks
// the versions since its window in (concept, "createdAt", id) order through the
// retention index.
//
// ONE STATEMENT, ONE SNAPSHOT. Both sides of the comparison are read in the
// same snapshot, and a trigger writes an entry in its version's own
// transaction, so a write committing meanwhile can make neither side wrong. The
// payload is read once per version (`#> '{}'` detoasts it) however many keys
// the concept has.
//
// What it cannot see: an entry whose version no longer exists, written by a
// delete the trigger did not see. Such an entry is a candidate whose latest
// row the read finds missing, so it changes no answer. The one snapshot has a
// cost too: a version deleted or rewritten in place by a commit that lands
// while the statement runs had its entries removed by its trigger, and the
// statement, which read the version before that commit, writes them back
// (LookupTableStep's Missing and Extra say what that does to a check).
//
// staged-data: MUST-NOT-GATE -- the entries must cover every stored version,
// as the triggers write them: gated, a staged concept's versions would have no
// entries, its lookups would miss them once it publishes, and every check
// would count them missing. The engine's read of each candidate applies the
// staged-data gate, as it does to every row.
func reconcileLookupBatch(ctx context.Context, db bun.IDB, p *lookupPass) (read int, missing, extra int64, lastID string, lastAt time.Time, err error) {
	var versions, order string
	args := []any{p.concept}
	if p.mode == "window" {
		versions = `n.concept = ? AND n."createdAt" >= ?`
		args = append(args, p.since)
		if p.cursorID != "" {
			versions += ` AND n."createdAt" >= ? AND (n."createdAt" > ? OR n.id > ?)`
			args = append(args, p.cursorAt, p.cursorAt, p.cursorID)
		}
		order = `n."createdAt", n.id`
	} else {
		versions = `n.concept = ?`
		if p.cursorID != "" {
			versions += ` AND n.id >= ? AND (n.id > ? OR n."createdAt" < ?)`
			args = append(args, p.cursorID, p.cursorID, p.cursorAt)
		}
		order = `n.id, n."createdAt" DESC`
	}
	args = append(args, lookupBatch)
	last := `ORDER BY id DESC, "createdAt" ASC`
	if p.mode == "window" {
		last = `ORDER BY "createdAt" DESC, id DESC`
	}
	query := `WITH v AS MATERIALIZED (
	  SELECT n.id, n."createdAt", n.concept, n.payload #> '{}' AS p
	    FROM "MemoryNodes" n
	   WHERE ` + versions + `
	   ORDER BY ` + order + `
	   LIMIT ?
	), want AS MATERIALIZED (
	  SELECT k.key, memory_lookup_value(k.field, k.partial, v.p) AS value, v.id, v."createdAt" AS created_at
	    FROM v JOIN memory_lookup_keys k ON k.concept = v.concept
	   WHERE memory_lookup_value(k.field, k.partial, v.p) IS NOT NULL
	), added AS (
	  INSERT INTO memory_lookup (key, value, id, created_at)
	  SELECT key, value, id, created_at FROM want
	  ON CONFLICT DO NOTHING
	  RETURNING 1
	), removed AS (
	  DELETE FROM memory_lookup l USING v
	   WHERE l.id = v.id AND l.created_at = v."createdAt"
	     AND NOT EXISTS (SELECT 1 FROM want w WHERE w.key = l.key AND w.value = l.value AND w.id = l.id AND w.created_at = l.created_at)
	  RETURNING 1
	), last AS (
	  SELECT id, "createdAt" FROM v ` + last + ` LIMIT 1
	)
	SELECT (SELECT count(*) FROM v), (SELECT count(*) FROM added), (SELECT count(*) FROM removed),
	       COALESCE((SELECT id FROM last), ''), COALESCE((SELECT "createdAt" FROM last), 'epoch'::timestamptz)`
	err = db.QueryRowContext(ctx, query, args...).Scan(&read, &missing, &extra, &lastID, &lastAt)
	return read, missing, extra, lastID, lastAt, err
}

// nextFillingConcept is the first concept, by name, with a key still filling,
// and the highest key generation of that concept. A refill bumps a key's
// generation, so a pass that began before the refill cannot mark it ready.
func nextFillingConcept(ctx context.Context, db bun.IDB) (string, int, error) {
	var concept string
	var generation int
	err := db.QueryRowContext(ctx, `SELECT concept, (SELECT max(generation) FROM memory_lookup_keys g WHERE g.concept = k.concept)
	  FROM memory_lookup_keys k WHERE state = 'filling' ORDER BY concept LIMIT 1`).Scan(&concept, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return concept, generation, err
}

// lookupConcepts is every concept a key serves, by name.
func lookupConcepts() []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range LookupKeys {
		if !seen[k.Concept] {
			seen[k.Concept] = true
			out = append(out, k.Concept)
		}
	}
	sort.Strings(out)
	return out
}

// missingLookupTriggers names every relation of "MemoryNodes" -- the hypertable
// and each chunk, where TimescaleDB copies a row trigger -- lacking an enabled
// lookup trigger, and the hypertable when its truncate trigger is missing.
// Enabled means it fires for an ordinary session: 'O' (the default) or 'A'
// (always). 'D' is disabled, and 'R' fires only in a replica session, which
// for ordinary writes is the same. A trigger switched off for one session
// (session_replication_role) leaves no trace here; the daily check is what
// finds what such a session wrote.
//
// staged-data: INDIFFERENT -- it reads the catalog (pg_inherits, pg_trigger)
// for "MemoryNodes" and its chunks, never a row.
func missingLookupTriggers(ctx context.Context, db bun.IDB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `WITH rels AS (
	  SELECT to_regclass('"MemoryNodes"') AS oid
	  UNION ALL
	  SELECT inhrelid FROM pg_inherits WHERE inhparent = to_regclass('"MemoryNodes"')
	)
	SELECT r.oid::regclass::text || ' ' || t.name
	  FROM rels r CROSS JOIN unnest(?::text[]) AS t(name)
	 WHERE NOT EXISTS (SELECT 1 FROM pg_trigger g WHERE g.tgrelid = r.oid AND g.tgname = t.name AND g.tgenabled IN ('O', 'A'))
	UNION ALL
	SELECT '"MemoryNodes" memory_lookup_truncate'
	 WHERE NOT EXISTS (SELECT 1 FROM pg_trigger g WHERE g.tgrelid = to_regclass('"MemoryNodes"') AND g.tgname = 'memory_lookup_truncate' AND g.tgenabled IN ('O', 'A'))
	ORDER BY 1`, pgdialect.Array(lookupTriggers))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// dropNext drops the first index of names that still exists, and reports
// whether the step did anything with one.
//
//   - A drop that cannot get a lock within lookupDropLockTimeout means some
//     transaction holds the table, and while a drop waits every later read
//     and write of the table waits behind it. So EVERY drop waits
//     lookupDropBackoff after one ran out, and the step says so
//     ("drop-blocked"); trying the next index at once would stall the table
//     again at every step for as long as that transaction lasts.
//   - Nothing is dropped while another session builds an index on the table,
//     which a drop would break: every drop waits the same way.
//   - A drop that fails otherwise (a constraint that needs the index, an index
//     the engine's role does not own) will not succeed by waiting a few
//     seconds. That index is set aside for lookupDropFailedBackoff and the step
//     says so ("drop-failed"), so the job goes on with the fill and the daily
//     check instead of retrying the one index first forever.
//
// staged-data: INDIFFERENT -- it reads the catalog (to_regclass,
// pg_stat_progress_create_index) for "MemoryNodes", never a row.
func (j *LookupTableJob) dropNext(ctx context.Context, db *bun.DB, names []string, did string) (LookupTableStep, bool, error) {
	now := time.Now()
	if now.Before(j.dropsHeldUntil) {
		return LookupTableStep{}, false, nil
	}
	for _, name := range names {
		if now.Before(j.dropRetryAt[name]) {
			continue
		}
		var exists, building bool
		if err := db.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(?)) IS NOT NULL,
		       EXISTS (SELECT 1 FROM pg_stat_progress_create_index p
		                WHERE p.pid <> pg_backend_pid()
		                  AND p.relid IN (SELECT to_regclass('"MemoryNodes"') UNION ALL
		                                  SELECT inhrelid FROM pg_inherits WHERE inhparent = to_regclass('"MemoryNodes"')))`,
			name).Scan(&exists, &building); err != nil {
			return LookupTableStep{}, false, err
		}
		if !exists {
			continue
		}
		if building {
			j.dropsHeldUntil = now.Add(lookupDropBackoff)
			return LookupTableStep{Did: "drop-blocked", Index: name,
				Detail: `another session is building an index on "MemoryNodes"`}, true, nil
		}
		err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+lookupDropLockTimeout+`'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS ?`, bun.Ident(name))
			return err
		})
		switch {
		case err == nil:
			return LookupTableStep{Did: did, Index: name}, true, nil
		case ctx.Err() != nil:
			return LookupTableStep{}, false, err
		case isLockNotAvailable(err):
			j.dropsHeldUntil = now.Add(lookupDropBackoff)
			return LookupTableStep{Did: "drop-blocked", Index: name,
				Detail: `another transaction holds "MemoryNodes"; every drop waits ` + lookupDropBackoff.String()}, true, nil
		default:
			j.dropRetryAt[name] = now.Add(lookupDropFailedBackoff)
			return LookupTableStep{Did: "drop-failed", Index: name,
				Detail: fmt.Sprintf("%v; this index is set aside for %s", err, lookupDropFailedBackoff)}, true, nil
		}
	}
	return LookupTableStep{}, false, nil
}

// isLockNotAvailable reports SQLSTATE 55P03, a lock_timeout running out.
func isLockNotAvailable(err error) bool {
	var pgErr pgdriver.Error
	if errors.As(err, &pgErr) {
		return pgErr.Field('C') == "55P03"
	}
	return err != nil && strings.Contains(err.Error(), "55P03")
}
