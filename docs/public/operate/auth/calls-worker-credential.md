---
title: Calls speech worker credential
audience: public
status: stable
area: operate
sinceVersion: 0.34.0
owner: znas
---

# The calls speech worker credential (`mql_cwk_`)

A speech worker (the media worker that transcribes a call's microphones) used to dial the
bff with the operator credential, which is a synthetic cluster owner: far broader than the
worker needs, and refused a client account's deployable by the client boundary. The worker
credential is a narrow replacement: it can run **three constructs and nothing else**, on
**deployables that turned processing on**, in any account, and it names no person.

Calls behaviour:
[calls.md](../calls.md).

## What it is

- A token `mql_cwk_` plus exactly 43 URL-safe characters (32 random bytes). It is shown
  **once**, in the reply of the mint, and never stored, logged, put in a URL or returned by a
  list. The row `v1:calls:workerCredential` keeps only a peppered digest, a label, who minted
  it, an expiry (90 days at most, 90 by default), and when it was revoked or first used.
- The row is server-written and unreadable by any client. The digest is found through a
  lookup-table key (`calls.workerCredential.digest`), not a new index on `"MemoryNodes"`.

## Who may mint, list and revoke

`callsWorkerCredentialCreate(label, expiresInDays)`, `callsWorkerCredentials()` and
`callsWorkerCredentialRevoke(credentialId)` are a person's act, judged in one place
(`integrations/calls/worker_credential.go`, `workerManager`):

1. not inside a run;
2. `auth.RequirePersonSession`: the operator credential, a connector, a badge, a borrowed
   authority and a service account are refused;
3. the person's **stored** role is `owner`, read fresh from the user row, and the call fails
   closed when it cannot be read;
4. `execute app:deployables/calls` through `auth.CapableFor`.

The stored role, not the session's, is what counts, as for the other cluster-wide acts
(`accountlessPlace`, `clientApprovalRun`). **When account switching lands, a person acting in
another account is still judged by their stored role**: switching changes which account their
work is for, never whether they are the owner, and it must not become a way to mint a
credential that reaches every account.

## How it is presented

On the existing stream, `MemqlService.Stream`, as the metadata header
`Authorization: CallsWorker <token>`. No HTTP route exists for it. The scheme is separate
from `Bearer` on purpose: a `Bearer` header carrying a `mql_cwk_` value is **refused**, by the
stream layer and by the verifier, so a worker token can never be read as a person's.

Admitted on `MemqlService.Stream` only: on any other method of the same server
(`WorkerService` among them) the scheme is refused `Unauthenticated`, and the HTTP query gateway,
which forwards the raw `Authorization` header, refuses it with a 401, so it cannot reach the stream
through a public path prefix either. The WebSocket bridge (`/memql/ws`) forwards the raw header
to the stream too, so it refuses the scheme (and a `Bearer` carrying `mql_cwk_`) with a 401 before
anything else, even beside a person's cookie, subprotocol or query token. The stream, the gateway
and the bridge judge a header on one parse (`auth.SplitAuthorization`: exactly two fields, any
whitespace between them), so a tab-separated value is judged the same everywhere. A stream
interceptor built with no standing check refuses every worker stream rather than run without
the open-stream re-check.

A credential is judged in three places, each reading the row fresh:

1. **Stream open** (`ResolveWorkerCredential`): the digest finds the row; it must not be
   revoked or expired. First use is stamped under a row-version fence (two replicas opening
   at once write one `first_used` audit event); a stamp that loses the fence is decided again
   from a fresh read by id, so a revocation that raced the open is not admitted
   (`TestRevocationRacingTheFirstOpenIsNotAdmitted` forces the window with a test seam between
   the read and the stamp, for a revocation and for a competing first-use stamp). The key pepper
   is kept in the process once read (it is written once and never generated again), so a dial
   with an unknown token costs one digest lookup. There is no per-peer limit on failed opens yet.
2. **On a timer while the stream is open**, every five seconds, whether or not any message
   arrives: the row is read by credential id (`CheckWorkerStanding`), and the stream is ended
   `Unauthenticated` once the record says revoked or expired. A read that fails is retried, and
   after three failures in a row the stream is ended `Unavailable`, so an unreadable record fails
   closed within a bound. (An earlier build re-resolved the token under the worker's own marker,
   which the engine's pin refused; it never ended a stream. `TestOpenWorkerStreamEndsAfterRevocationAndExpiry`
   drives the real resolver, engine and chain.)
3. **Every call** to one of the three constructs (`workerStands`): a revoked or expired
   credential answers `processing_worker_credential_revoked` at its very next request, on any
   replica.

## What it may run

Only `callsProcessingRooms`, `callsProcessingLease` and `callsProcessingPublish`, and on the
stream only the hello, ack, cancel and query-execution frames
(`component/grpc/calls_worker_stream_interceptor.go`). The engine pins the allowlist before any
capability gate (`component/memql/calls_worker_pin.go`), because the capability gate judges a
person's role and a worker has none. Any other construct, including a query that would expand
into one, answers `capability_not_held`.

Reach is the deployable's own consent: each of the three reads the site named by `siteId`
**as the deployment**, fresh, and requires `processingEnabled`. A client account's deployable
is therefore reachable (the worker is no person, so the client boundary does not apply), and
nothing else of that account is. A deployable with processing off answers
`processing_not_available`, and turning it off stops the worker at its next call. A cluster
owner's own sign-in keeps today's path, boundary included.

A lease taken with this credential is owned by `worker:<credentialId>:<managerId>`; the
worker report carries the credential id. A call with no manager id no longer renews a lease
another manager holds.

## Audit

`calls_worker_credential_created`, `calls_worker_credential_revoked` and
`calls_worker_credential_first_used` are written to `auditEvent` (target type
`callsWorkerCredential`); none carries the token or its digest. Audit is fail-open: a failed
audit write leaves the mint, the revocation or the first use standing, because the credential
row is the authority and the audit line is its record (as for an API key).

## The bridge

`cmd/memql-call-worker-bridge` takes the credential in `MEMQL_WORKER_CALLS_CREDENTIAL` and
sends the `CallsWorker` scheme. Exactly one of it and `MEMQL_WORKER_OPERATOR_TOKEN` must be set;
both, neither, or a value that is not `mql_cwk_`-shaped refuses to start. The stream redials
with backoff (ten attempts) when it drops. When that budget is spent, as it is for a revoked
credential, the connection is finished and the bridge exits non-zero at once, even while its input is idle, so its supervisor
restarts it instead of it answering `request_failed` for ever; nothing in flight is replayed.

## Rotation

Mint a new credential, install it on the worker server, revoke the old one. Expiry notices are
the capacity notices' (calls capacity design).

## Tests and limits

Tests: `integrations/calls/worker_credential_db_test.go` (shown once, mint gate, the pin
through the engine, reach, client account, revocation and expiry on a second replica, audit,
lease owner), `component/grpc/calls_worker_stream_interceptor_test.go`,
`component/memql/calls_worker_pin_test.go` (the pin compares the full registry key, `calls.callsProcessingRooms` and the other two, not the name's tail), `app/calls_worker_chain_db_test.go` (the real chain the app installs), `cmd/memql-call-worker-bridge/credential_test.go`.

Not verified: a live worker against a production cluster, and the interceptor under the
real front door (it is tested in process).
