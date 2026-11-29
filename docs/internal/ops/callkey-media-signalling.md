---
title: Callkey media signalling admission
audience: ops
status: draft
area: ops
sinceVersion: unreleased
owner: znas
---

# Callkey media signalling admission

The fixed signalling relay admits `/rtc`, `/rtc/validate`, `/rtc/v1` and
`/rtc/v1/validate` through native Callkey authority. It is not a general HTTP
proxy. Its upstream comes from the room's registered media server. Media packets
still travel directly between the participant and LiveKit.

Validation uses `CheckMediaSignal`, which never registers or replaces a signalling
intent. Success says native authority is current, not that the provider is ready.
Validating an already-connected pass cannot evict its socket.

The native pass contains a second, pepper-HMAC-signed admission attribute. This
binds the room, identity, seat generation, native session, credential, and exact
delegated approval. A processing pass instead binds the exact consented native
worker lease. LiveKit token refresh may extend its own JWT but cannot alter the
native proof. Old passes without this binding must obtain a fresh native pass.

`integrations/calls/media_signal_auth.go` checks current native state on every
connection and every upstream write. Room, account and delegation gates serialize
bounded writes with the same gates used by revocation. No gate spans a socket's
lifetime. Callbacks are in-process capabilities, not public authorization RPCs.
An upstream write has a five-second bound; the transport must honour its context.

Each gated attempt reads room seats and agent admissions concurrently, at most two
named queries at a time, on ordinary request connections. Both reads finish before
the gate can be released, including on cancellation or panic. The sorted gate set
is still read before and after acquisition; a membership change retries under the
new set. Only the full post-acquisition seat rows enter the callback. Forward and
reconciliation can use those rows for departure and exact-seat predicates while
the same room/member gates stay held: neither callback writes seats. They must not
reuse them after a seat mutation or in another callback/frame. Session, credential,
family, delegation and time predicates remain fresh, including after provider I/O;
no allowed verdict is cached. This removes duplicate serialized reads without
extending the frame deadline or weakening revocation ordering.

`media_signal_authority_db_test.go` exercises real named DB reads with injected
latency, same-room Forward contention and reconciliation contention. It also
checks a departure committed while Forward waits for its gate, later-frame leave
denial, and session expiry during provider inventory. These controlled regressions
do not establish production transport capacity; served initial/rejoin and actual
production media acceptance remain separate qualification steps.
`media_signal_gate_transport_db_test.go` adds two Forward streams with concurrent
Skills snapshots and provider audits under delayed gate transport and named reads,
while preserving the five-second Forward limit. That session-snapshot shape is the
one every push runs. `MEMQL_TEST_MEDIA_SIGNAL_POLLING_LOCAL=1` also runs the full
client shape, which adds each session's Questions and presentation polls: the load
of a client before memql-callkey 2d59ea9, and the 0.32.4 production disconnect. It
passes on a workstation. On the bounded pipeline runner a frame can still exceed
the five-second limit behind those polls (the push run for 72cf349ad delivered 13
of 24 frames), because every poll and every frame takes the same room gates. That
is a known limit of the gate design, recorded here rather than hidden by a longer
limit; the full shape is a qualification run, not a gate.

The native write gate sends its ordered key set in one PostgreSQL statement.
Materialized dependencies force each lock to finish before the next key's
remaining timeout is calculated. All keys share the acquisition budget; an
exhausted budget acquires no later key, and a response after the original client
deadline cannot return a usable hold. This removes per-key network round trips,
not authority reads or lock contention. The existing transaction still owns all
locks, including borrowed nested gates. `write_gate_roundtrip_db_test.go` covers
real wire latency at several key counts, remaining-budget exhaustion, key data,
and borrowed transaction lifetime. Active Skills and Questions traffic and
production media still require their own qualification.

Before forwarding, Begin persists a pending intent in `mediaSignalState`. A
definitive upstream success must be confirmed before its initial response is
released to the client. The pending handshake has 20 seconds from intent creation,
after admission reads and gate waits. Its creation and expiry share one timestamp,
so slow admission cannot persist an already-invalid journal entry. Confirmed sockets
have a 30-second lease. An idle authority check is scheduled eight seconds after
the last successful guarded client frame or idle check. A successful client frame
already performs the same fresh authority and lease checks, so it postpones a
redundant heartbeat; a refused, cancelled or timed-out frame never does. This
changes scheduling only: the five-second frame bound, lease timestamps and native
renewal threshold remain unchanged.
Current native authority remains required independently of either lease.

SDK reconnect can overlap its old socket. Begin atomically replaces only a
confirmed intent for the identical native binding. The old writer is fenced by
its missing intent ID, and its eventual Close cannot drain the new connection.
An unconfirmed or uncertain handshake cannot be replaced this way.

After a failed connection has been drained, its old provider participant no
longer exists. LiveKit 1.13.7 answers an attempted resume with a definitive
`STATE_MISMATCH` Leave requesting a full reconnect. Returning HTTP 404 instead
turns that instruction into a transport error: the pinned client SDK keeps
resuming the old SID rather than making a fresh join. The relay recognizes only
that reason with `RECONNECT` (or its legacy `can_reconnect` spelling), only when
the accepted join request carries reconnect plus a bounded participant SID. It
repeats current native Forward authority and sends one newly constructed Leave
frame, with both upgrade and write bounded by the current five-second deadline.
Provider regions, URLs and unknown fields are never forwarded. It does not
Confirm, release a Join/Reconnect response, or start a relay; definitive cleanup
still runs and any full join requires independent native admission. Other first
frames, revoked authority and cancellation retain the existing refusal.
`component/server/media_signal_recovery_test.go` covers both routes and encodings,
legacy spelling, fresh join, sanitization and negative authority/frame cases.
This repairs recovery after a lost connection; it does not remove the original
source of a frame deadline or qualify production load by itself.

The pinned SDK's resume inventory can describe six existing SCTP channels: the
reliable, lossy and data-track channel on each of its two peer connections. For
inventories larger than the existing two-channel allowance, the boundary accepts
only those labels, exact publisher/subscriber targets, bounded stream IDs and
unique target/label and target/ID pairs. These descriptors do not authorize data
track publication or reset the provider-confirmed publication budget.

Native revocation commits denial first. Existing mutation success responses mean
the authority change committed; they do not claim a media cutoff at that instant.
Closing a WebSocket does not prove that established SRTP stopped. Native media
reconciliation removes revoked/expired participants and reads provider inventory
back. `SeatCall.media_cleanup` remains pending when a handshake is unresolved,
provider cleanup fails, or provider readback is unavailable. Its read-only
projection requires a recent successful provider audit and current authority.

An EOF or timeout after sending an upstream request is ambiguous. Its intent
survives replica changes and process restart as uncertain. Expiry never silently
turns uncertainty into cleanup success. The bounded journal holds at most 128
intents per room; saturation refuses admission. A definitive late response can
settle the intent but cannot restore an expired or revoked connection. While an
intent is uncertain, reconciliation can remove an observed participant, but does
not mistake one empty readback for proof that the original handshake cannot land
later. A provider-generation reset recovery operation is not implemented; do not
delete these records or describe an unobserved restart as confirmed cleanup.
Superseded journal row versions expire after one hour with `keepLatest=true`;
the latest unresolved barrier remains durable, rather than accumulating an
unbounded history of heartbeat versions.

During rollout, currently authorized legacy participants with no journal may
remain until reconnect. Their status is `legacy_media_unverified`, never clear.
An identity with no current native admission is removed even when no intent
record names it. Managed ingress is exempt only through its exact active native
resource lease, owning credential and delegated resource authority; there is no
identity-prefix exemption. Its private ingress network and revocable stream key
remain separate from browser signalling. A resource's device credentials never
enter this relay.

The public listener must reject other LiveKit routes, including direct WHIP and
administrative services. The formerly raw HTTP listener must expose only fixed
control operations and separately authenticated internal signalling. The internal
guard is SHA-256 of `memql-media-signal-v1:` followed by the media API secret.
It is service-to-service authorization, not a browser credential. Neither a
valid LiveKit user JWT nor the guard alone is a public native admission.

`MediaPermissionBackend.UpdatePermissions` supplies explicit publication
permissions and provider readback. It refuses unrestricted empty source lists
and treats mismatched readback as pending enforcement. Permission updates never
automatically activate a device.

## Presentation ownership and audience permissions

`presentation_set`, `presentation_clear` and `presentation_status` use the shared
human/agent Workflow boundary. A mutation requires the current host, exact
run/visit/revision/control epoch and an idempotency key. Delegated mutation also
requires both `skills_control` and `control`, the approved skill version and room,
and no human control hold. Set requires an active presentation step and Insights;
clear can restore this workflow's restrictions after the run or entitlement ends.
Family/children's Skills remain explicitly unavailable.

An idle Skills snapshot checks fresh durable workflow state before attempting
presentation reconciliation's room/member gates. Only an absent presentation can
skip that reconciliation pass; an unavailable or malformed read still refuses.
Existing policies, including inactive policies awaiting restoration, retain the
complete gate set and a second fresh state read under it. The absence result is
not cached, grants no media authority, and cannot overwrite a policy created on
another replica. Normal snapshot caller checks and every signalling authority
check remain required. `presentation_idle_db_test.go` covers no-op gate avoidance,
concurrent policy creation/change and credential revocation, and read failures.
These controlled tests do not identify the holder of a production gate wait or
establish production media acceptance.

The policy binds its presenter and optional temporary speaker to the exact native
seat identity and joined-at generation. The audience has independent microphone,
camera and screen-share permissions; screen-share audio follows screen-share.
A temporary speaker receives only the microphone permission already supported by
its native kind, for at most 300 seconds. Presenter assignment never broadens an
avatar to screen publishing. Public status names presenter/speaker ownership;
only a host with current control authority receives eligible choices.

Each signalling intent pins its native grant digest. A pending handshake for an
older policy cannot be forwarded after narrowing. An already-sent handshake must
be fenced, removed and confirmed absent before it can be settled; its first
response is not released. Established connections with narrowing permissions are
also fenced and disconnected. This deliberate interruption avoids relying on
LiveKit's permission-update ordering for a previously acknowledged, delayed track.
The client can obtain a fresh native pass and reconnect with devices off.
Widening may use permission update/readback on the existing connection, without
starting devices. Old/refreshed JWT claims never override the current desired
grant; reconnect receives a newly minted restricted provider JWT.

A newly restricted participant can become visible before guarded confirmation.
It may wait for that confirmation only when native admission proved its identity
absent before issuing the token, the provider returns that exact signed join
fingerprint and permissions, and there is one unexpired, currently authorized
pending intent. Missing or ambiguous evidence, forbidden tracks or a stricter
current policy still take the normal drain path. This exception never confirms a
connection or starts a device; confirmation retains its fresh authority checks.
`presentation_pending_db_test.go` covers the provider-visible confirmation gap
and stale or mismatched evidence.

Presentation changes retain pending enforcement until narrowed participants are
confirmed absent, other current permissions are read back, and no unresolved
handshake can land with older permissions. Every
provider confirmation is bound to participant SID and grant digest. Failures stay
pending, including restoration after cancellation, completion, a new visit,
Insights/authority loss or presenter departure. Restoration recomputes current
native grants; it never replays a stale broad permission snapshot, unmutes a track
or starts a device. A temporary-speaker expiry is checked by every guarded media
operation and by the durable thirty-second workflow lifecycle pass, independently
of any open UI. Native expiry and queued enforcement are distinct from provider
readback and a confirmed media cutoff; the expiry timestamp is not an SRTP cutoff
guarantee.

Managed ingress retains its own owner credential and native lease. Assignment may
select its existing native seat but cannot start a device or transfer ownership.
Before a presentation is set, every active ingress lease in the room must be that
exact selected lease; otherwise `presentation_stop_other_resources` asks for an
explicit stop first. Preparing and revoking leases count until DeleteIngress is
confirmed, including leases whose seats already departed. A live policy refuses
new competing resource starts/switches. Existing selected-lease retries remain
idempotent. This release does not provide an atomic combined stop-and-handoff.

Resource stop commits `revoking` under the account/key/room/server gates, then
releases them before the existing ten-second ingress deletion and participant
removal protocol. Unknown outcomes retain the active lease and paid seat. A
fresh gated finalizer checks the exact owner, site, key, room, source revision,
lease, seat, identity and ingress before changing only that lease in the latest
registry. A late provider reply cannot overwrite a newer source or replacement
lease. A switch must reacquire current caller, policy and capacity authority;
an intervening registry change refuses its replacement continuation.

Host End records a bounded exact-room closing intent, including when no ingress
exists yet. It refuses first starts and replacements while provider deletion is
pending. The registry retains at most `MaxResourceLeases` such intents, counts
them in its active recovery projection, and removes each only after the exact
native room end and resource finalization. The lease and intent state must agree;
malformed or foreign tuples refuse recovery. Internal reconciliation may finish
this already-authorized end after the initiating credential expires or a native
write fails partway through `endRows`. It cannot reopen the room or use provider
absence alone to release a commitment. No ingress operation is needed for an
end with no resource lease. Other room-ending paths commit native end before
their resource cleanup; family room closure retains its existing protocol.

`resource_revocation_db_test.go` covers blocked deletion alongside both human
Forward streams, retained commitments, late replies, fresh switch authority,
concurrent End/first-start and End/switch, and replica recovery after caller
revocation or a partial native end. These native tests do not establish WHIP
transport, decoded tracks or browser media acceptance.

An active Skill can have two authenticated viewers polling the session, private
Questions and presentation permissions while their signaling connections continue
to send frames. The workflow handlers use the freshly checked session and seat
from the same room-gated authorization decision. They check the actor again
after provider observation and before disclosing private Questions.
`TestMediaSignalDatabaseGateTransportWithBackgroundPolling` exercises both
signaling streams against PostgreSQL alongside all six reads and reconciliation.

Regression evidence is in `media_signal_test.go`, `media_signal_db_test.go` and
`media_signal_epoch_db_test.go`: delayed admission preserves a readable pending
journal and the exact 20-second forwarding bound; signed binding tampering, stale
session/credential/grant and consented worker authority, managed resource leases,
overlapping resume, in-flight revocation,
late handshakes, replica recovery, journal bounds, provider failures and native
permission readback. Transport bypass closure and actual LiveKit/browser
acceptance are separate checks; native tests alone do not establish those facts.

Processing admission binds the exact current consented worker lease. The existing
sampler provider grant permits room subscription; the trusted processing worker
selects the lease's approved tracks. This signalling boundary does not provide
cryptographic isolation of individual subscription targets for a custom sampler
client holding that provider JWT.
