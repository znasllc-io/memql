---
title: MemQL auth threat model
audience: internal
status: historical
area: design
sinceVersion: 0.9.0
owner: znas
---

# MemQL auth threat model

> Historical: shipped in 0.9.0; kept for rationale.

**Status:** v1, written 2026-05-20 as part of the Wave 3 security audit (see #86). Companion to [access-model.md](../../public/operate/auth/access-model.md), [actor-envelope.md](../../public/operate/auth/actor-envelope.md), [identity-service.md](../../public/operate/auth/identity-service.md), and [per-row-authz-audit.md](../../public/operate/auth/per-row-authz-audit.md).

This document inventories the auth surfaces, the threats considered, the defenses in place, the trust assumptions, and the known limitations. It is intended to be the single place a reviewer can read to understand what MemQL's auth model *is* — both its enforcement and its boundaries.

---

## 1. Inventory of auth surfaces

### 1.1 gRPC — `MemqlService.Stream`

Primary client surface. Multiplexed bidirectional stream carrying every product-facing message type (chat, speech, transcription, suggest, polyphon, voice-agent, concepts, guest invitations).

**Interceptor stack** (`app/transport.go`, applied innermost→outermost):

1. `verifier.StreamInterceptor()` — JWT signature validation via the per-node JWKS verifier.
2. `NewSessionRevocationStreamInterceptor()` — rejects tokens whose hash matches a revoked `v1:identity:authSession` row.
3. `NewGuestAwareStreamInterceptor()` — admits `Authorization: Guest <token>` against the invitation registry.
4. `NewOperatorAwareStreamInterceptor()` — admits `Authorization: Operator <MEMQL_OPERATOR_KEY>` for bootstrap (its own secret since memql#3519; it read `MEMQL_MASTER_KEY` before).
5. `NewVoiceAgentStreamInterceptor()` — surface-pinned shared-secret auth (`mql_va_<secret>`) for the voice-agent process.
6. `NewWorkerAwareStreamInterceptor()` — surface-pinned worker-token auth for `WorkerService.Stream`.

Authorization inside handlers is per-row, enforced by the DSL query/mutation layer.

### 1.2 gRPC — `NodeService.Stream`

Inter-node mesh. Same interceptor stack as `MemqlService.Stream`. Used for `NodeHello`, `NodeHeartbeat`, `PeerIntroduction`, `EventForward`, `AiForwardRequest`, `WorkbenchForwardRequest`.

**Trust assumption:** any binary that holds a valid identity-issued JWT is treated as a peer. See §5.1.

### 1.3 gRPC — `WorkerService.Stream`

Computer-use surface. Surface-pinned to worker tokens (`mql_wkr_*`). A worker token presented on any non-`WorkerService` path returns `PermissionDenied`; a Bearer JWT on `WorkerService` returns `Unauthenticated`.

Worker tokens are revoked by flipping `active=false` on the identity row; expiry is enforced at admit time as of #97.

### 1.4 HTTP

| Path | Method | Auth | Notes |
|---|---|---|---|
| `/healthz` | GET | none | intentional public |
| `/.well-known/jwks.json` | GET | none | intentional public; key distribution |
| `/login` | GET, POST | none (entry point) | magic-link request |
| `/auth/magic-link` | POST | none (entry point) | magic-link mint |
| `/auth/complete` | GET | none (link inspect) | magic-link landing page. **Renders only; writes nothing** (memql#4302) |
| `/auth/landing` | POST | the emailed token in the body | approve (no cookie) or finish (cookie matches `bindingHash`) |
| `/auth/magic-link/status` | GET | `memql_ml` binding cookie | the requesting tab's poll; `404` for anyone without the cookie |
| `/auth/magic-link/finish` | POST | `memql_ml` cookie + `approvedAt` | consumes exactly once and mints |
| `/oauth/token` | POST | code | OAuth-style code exchange |
| `/auth/refresh` | POST | Bearer | refresh-token rotation |
| `/auth/logout` | POST | Bearer | session revocation |
| `/pair/codes` | POST | Bearer | worker-pair mint; **HTTPS-required** (F5) |
| `/pair/redeem` | POST | Pair code | worker-pair redeem; **HTTPS-required** (F5) |
| `/me/*` | GET | Bearer | user-self web UI |
| `/setup` | GET, POST | bootstrap gate | one-time owner-creation flow |
| `/spaces/{id}/attachments` | POST | Bearer + explicit space-owner check (F10) | file upload; ownership re-enforced by DSL mutation |
| `/api/concepts` | GET | Bearer | concept schema feed (intentionally readable to any authenticated caller) |
| `/automations/{name}/trigger` | POST | Bearer + **owner/admin** (memql#2937) | runs an automation's action chain server-side; returns `executionId` |
| `/automations/resume` | POST | Bearer + **owner/admin** (memql#2908) | re-executes a run's remaining steps, read back from its work journal (`v1:work:run` + `v1:work:step`), under the automation's system actor |

Both automation routes were **absent from this inventory** until memql#2908/#2937,
and were unauthorized in code the whole time. The omission is plausibly why: a
surface nobody has enumerated is a surface nobody gates. Note also that the
authorization is enforced **in the handler**, not by middleware -- the identity
binary mounts these routes against a real scheduler while installing no
verifier middleware (see #2939), so a middleware-level reading of this table
overstates the protection on that node.

### 1.5 WebSocket

| Path | Auth | Notes |
|---|---|---|
| `/memql/ws` | Bearer JWT (header or `?token`); `Guest` (header or `?guest_token`); `Worker`; `Operator` | proxies to `MemqlService.Stream` |
| `/memql/audio` | Bearer JWT or Guest token | Polyphon audio |

**Origin policy (F3):** the WebSocket bridge consumes `MEMQL_WS_ORIGIN_PATTERNS` (comma-separated glob list) and passes it to `nhooyr.io/websocket`'s `AcceptOptions.OriginPatterns`. When unset, the handler falls back to the legacy wildcard and emits a WARN log once per process, at the first upgrade after boot (it was every upgrade until 2026-11-29; a restart says it again). Production deployments must populate this; dev environments can leave it for the wildcard fallback.

### 1.6 Identity primitives

- **JWT** — EdDSA pinned at both sign (`jwt.SigningMethodEdDSA`) and verify (`jwt.WithValidMethods(["EdDSA"])`). `alg: none` impossible. Keys generated at bootstrap, stored encrypted on `v1:identity:key` rows; public JWKS published at `/.well-known/jwks.json`. Per-node verifiers refresh JWKS on a 5-min background loop + on-demand for unknown `kid`.
- **PAT (`mql_pat_*`)** — SHA-256 hash persisted, plaintext shown once at mint. Revocable via `revoked_at`. Same claims shape as JWT.
- **Worker tokens (`mql_wkr_*`)** — SHA-256 hash persisted, surface-pinned, scoped to a single user, `Active=false` for revocation, `ExpiresAt` enforced at admit (#97).
- **Guest invitations** — token plaintext used to construct the `/join/<token>` URL emailed to the invitee. Server-side, the invitation row stores both the hash (used for fast lookup) and the plain token (used to reconstruct the URL on resend; see §5.4).
- **Cookies (`memql_auth`)** — `HttpOnly`, `Secure` (when `X-Forwarded-Proto: https`), `SameSite=Lax`.
- **Session revocation** — token-hash lookup on `v1:identity:authSession`. Stream-open check only; **fails open** on engine unavailability with a WARN log. See §5.3.

---

## 2. Threats considered

For each surface above, the audit walks this checklist. Findings tracked on #86.

| Threat | Defense |
|---|---|
| Unauthenticated request reaches an authenticated endpoint | Interceptor stack applied uniformly; per-row authz inside handlers |
| JWT downgrade (`alg: none`) | Explicit `WithValidMethods(["EdDSA"])` at both sign and verify |
| JWT forgery | Asymmetric EdDSA; private key never leaves the identity binary |
| Token replay after logout | Session revocation interceptor (see §5.3 for limits) |
| Cross-tenant read (IDOR) | Per-row authz classification, validator hard-fails on new unclassified |
| Cross-tenant write | Same per-row authz, enforced on `mutationX` |
| Worker-token escape to non-worker RPC | Surface pinning at the worker interceptor (rejected with `PermissionDenied`); #97 added regression tests |
| Voice-agent token used on non-voice RPC | Surface-pinned `VoiceAgent*` payload-type gating; `subtle.ConstantTimeCompare` on the secret (F4) |
| Magic-link replay | Single-use, hash-stored on `v1:identity:magicLinkRequest`, expiry enforced. Consume is a compare-and-swap under a Postgres advisory lock (memql#4301), so N concurrent finishers produce exactly one success -- load-bearing now that a request has two legitimate finishers (the poller and a same-device click) |
| **Group-alias race** -- somebody else on a shared mailbox clicks your link first | **Before:** they got the session. On the `/authorize` path both parties were locked out; on the identity path the clicker got a first-party `memql_admin` cookie with no PKCE and no device check, from which they could enrol their own passkey and hold permanent, mailbox-independent access -- invisible to you, and unrevocable. **After (memql#4302):** their click only *approves*; the browser holding the `memql_ml` binding cookie finishes, so the session lands on the device that asked. The row records the approving IP and the trail carries `magic_link_approved` |
| **Mail-scanner prefetch** -- SafeLinks/Gmail proxy/security appliance fetches the URL | **Before:** the GET consumed the link, so the scanner burned it before a human saw it (and on the identity path was handed a session cookie it discarded). **After (memql#4302):** a GET renders a page and writes nothing; the state change is a POST from a page a human is looking at |
| **Challenge-less authorization code** | **Before:** `/oauth/token` verified PKCE only when the code carried a challenge, so a code minted without one (the `/login`-without-`/authorize` path) redeemed for whoever presented it -- and `plain` was accepted, which puts the verifier in the challenge. **After (memql#4303):** a code with no challenge is refused (`auth_code_redemption_blocked{no_pkce}`), `plain` is refused (`{plain_not_allowed}`), and `POST /login` refuses a matched client that sent none |
| **Unbound browser session** | **Before:** `startBrowserSession` minted a cookie and wrote no row, so the session was unlistable, unrevocable and unnotifiable. **After (memql#4303):** every session gets a `v1:identity:authSession` row (`source=oidc_cookie`), which is what makes `/me/devices`, revoke-all and the new-sign-in email work at all |
| **Shared mailbox as a shared account** | NOT closed by the race fix, and not claimed to be: whoever can read the mailbox can request their OWN link. Mitigated by policy (`signInPolicy=passkey_only` -- no link is ever sent) and by visibility (`sharedMailbox` copy, plus the new-sign-in email landing in the same mailbox). See [access-model.md](../../public/operate/auth/access-model.md) |
| **Stolen `memql_ml` binding cookie** | Worth one completion of one request inside its TTL, and only together with the emailed token or an approval. Host-only, `HttpOnly`, `Path=/auth` |
| **Forged approval POST** | Requires the token from the email. The path is CSRF-exempt because that token IS the proof of possession; a forged cross-site POST without it approves nothing |
| Refresh-token reuse | **DETECTED since memql#4329, not merely refused.** Refresh tokens are one-time-use and rotate on every `/auth/refresh`; each rotation records the SHA-256 of the token it RETIRED on a `v1:identity:authActivity` row. A presented token matching neither the current hash nor an in-grace previous one is looked up against those retired hashes: a hit is a replay, and the whole session is revoked (`revokedReason=reuse_detected`), a `refresh_token_reuse_detected` signal lands on `v1:identity:auditEvent` with the presenting IP and User-Agent, the user is notified, and the caller gets 401 with `ErrTokenMismatch`. A miss is the ordinary stale cookie and is left alone -- revoking on an ambiguous signal would be a self-inflicted denial of service. Before this, a replay resolved to no session and became `session_refresh_blocked{session_not_found}`, indistinguishable from an expired cookie; `ErrTokenMismatch` was declared and never returned |
| Refresh-token reuse OLDER than the activity window | **NOT DETECTED, by construction.** Detection reaches back exactly as far as `MEMQL_IDENTITY_AUTH_ACTIVITY_RETENTION_DAYS` (default 30, memql#4330): past it the row recording the retired hash has been hard-deleted and the replay degrades to `session_not_found`. Accepted rather than closed, because the window is chosen to exceed both the 14-day idle timeout (`MEMQL_IDENTITY_SESSION_IDLE_DAYS`) and the 30-day refresh-token TTL (`MEMQL_IDENTITY_REFRESH_TOKEN_TTL_SECONDS`) -- a token older than the window is already dead on its own account, so there is nothing left for detection to add. **Lowering the retention below either of those TTLs opens a real gap**, and nothing warns about it; the bound in `component/identity/config.go` is [1, 365] and does not know the other two values |
| The activity log grows without bound | Daily Go-side hard delete on the identity node (`component/identity/authactivity`), counted by `memql_auth_activity_pruned_total`. Distinct from `v1:identity:auditEvent`, whose daily sweep only COUNTS -- MemQL has no `delete()` mutation, and an append-only audit log cannot be soft-deleted without changing what it means. A flat zero on that counter for more than a day, on a cluster that authenticates anyone, means the sweep is not running -- and the first thing to break is reuse detection above, silently |
| Cross-origin WebSocket smuggling | Origin allow-list (F3, configurable via `MEMQL_WS_ORIGIN_PATTERNS`) |
| Plaintext credential on the wire (pair codes) | `requireSecureRequest` on `/pair/codes` and `/pair/redeem` (F5) |
| Credential leak via claims-map logging | Guest interceptor stores `tokenHash`, not plain token (F9 in #98); worker identity claim mirrors the hash-only pattern |
| Privilege escalation through delegation | Delegation resolver is interface-only today; see §5.6 |
| **Subscribe to a concept's change feed and receive other users' rows** | **BEFORE (until memql#4309): delivered.** A signed-in stream could `Subscribe` to any concept and receive every user's rows -- `handleBusEvent` matched the topic and sent the whole flattened payload, `handleSubscribe` applied no gate, and the event bus carries no AccessContext at all. Subscriptions were the ONE egress of rows that never called `rowAuthzAdmits`, and they were absent from the row-authz audit's egress list, so the gap was unrecorded rather than accepted. **AFTER: every `graph.node.*` event is admitted by the same function that gates a read.** Denied rows are dropped without telling the stream they existed; a `granted` row arrives id-only (`payload_omitted`) for the client to re-read through the authorized path; undeclared concepts are delivered to everyone exactly as their reads already return to everyone. Non-graph kinds (`TELEMETRY` / `MESSAGE` / `AI_STREAM` / `ALL`) are owner/admin-only at subscribe time (memql#4311) -- they carry node-level events with no row owner to decide by. See [per-row-authz-audit.md](../../public/operate/auth/per-row-authz-audit.md#subscriptions-are-an-egress-memql4309) |

---

## 3. Authorization model

MemQL's authorization model is **per-row, classified, and tested at load time.** Every query/mutation in the DSL falls into one of four buckets:

| Bucket | Filter shape | Example |
|---|---|---|
| **Owned** | `ownerUserId == actor.userId` | the bundle's owned-space reads (F10) |
| **Granted** | relationship predicate gates on `actor.userId` | `spaceParticipants` |
| **Admin** | `actor.isClusterOwner == true`, or `requiresAdmin` / `requiresOwner` / `requiresOwnerOrAdmin` as a top-level conjunct | admin-only mutations |
| **Public** | `@public` annotation | `/.well-known/jwks.json`, `/api/concepts` schemas |

A fifth DECLARATION form composes two of these: `@rowAuthz(owner="<field>", clusterOwner)` -- the owner, or a cluster owner (memql#4312). It is the owned bucket with the admin gate ORed in, for the case an operator console has to read across users; a plain `owner=` tier has no cluster-owner bypass, so it hides every other user's rows from the operator too. The write guard ignores the second argument.

**The buckets gate SUBSCRIPTIONS as well as reads** (memql#4309). A concept's declared tier decides what its live feed delivers, by the same function and with the same answer; a concept that declares nothing admits everyone on both paths, which is the standing long tail rather than a subscription defect.

The conformance test `dsl.TestPerRowAuthzClassification` hard-fails on any new unclassified construct, so the classification doesn't drift.

---

## 4. Defenses landed by Wave 3

| # | Surface | Defense |
|---|---|---|
| **F8** | `WorkerService.Stream` | Reject tokens whose `ExpiresAt` is set and elapsed. Tests in `worker_stream_interceptor_test.go`. (#97) |
| **F9** | Guest interceptor | Stow `tokenHash` (sha-256 hex) on claims instead of the plain token; handler re-reads hash, not plain. (#98) |
| **F10** | `/spaces/{id}/attachments` | Explicit caller-owns-space check via `queryOwnedSpaceById` before any blob upload. DSL mutation re-enforces; this is defense in depth. (Wave 3 closeout) |
| **F3** | `/memql/ws` WebSocket bridge | Configurable origin allow-list via `MEMQL_WS_ORIGIN_PATTERNS`; legacy `*` fallback emits a WARN log once per process so misconfigurations surface. (Wave 3 closeout) |
| **F5** | `/pair/codes`, `/pair/redeem` | `requireSecureRequest`: reject HTTP-only requests; dev escape hatch via `MEMQL_IDENTITY_ALLOW_INSECURE_PAIR=1` (logs WARN every use). (Wave 3 closeout) |

---

## 5. Trust assumptions and known limitations

Each of the items below is a place where the audit explicitly *chose* a tradeoff. They are surfaced here so future contributors understand the model rather than discovering it accidentally.

### 5.1 Inter-node mesh trust (F1)

`NodeService.Stream` is pinned to `class="node"` identity-issued JWTs (#105). The verifier on every cluster node rejects every other class -- user JWTs, PATs, and worker tokens are all unable to drive the mesh. Provisioning + rotation: see [`docs/public/operate/auth/node-jwt.md`](../../public/operate/auth/node-jwt.md).

Single-node dev (the default BFF-only run) doesn't open inter-node streams; the interceptor is a no-op pass-through when the per-node verifier isn't configured.



`NodeService.Stream` validates the inbound JWT but does **not** require a per-node service-account credential. Any binary that holds a valid identity-issued JWT is treated as a peer and may call `NodeHello`, `PeerIntroduction`, `EventForward`, `AiForwardRequest`, or `WorkbenchForwardRequest`.

**Trust assumption:** the cluster runs inside a trusted network boundary (private VPC, Kubernetes namespace, mTLS-terminated load balancer). An attacker who can reach `NodeService.Stream` from outside the boundary AND who holds a valid JWT is by design out of model — the JWT alone shouldn't be enough to reach this surface.

**Upgrade path:** introduce a per-node service-account claim (`identity.node`) issued at provisioning time and required by the `NodeService.Stream` interceptor; existing user JWTs would be rejected at this surface. Pending; tracked separately.

### 5.2 Voice-agent service-account (F4)

The Go voice-agent (`integrations/voice/agent/`) authenticates via an identity-issued `class="voice_agent"` JWT (#109). The interceptor on `MemqlService.Stream` admits the class and pins the call to `VoiceAgent*` payload types -- a leaked credential can't drive other RPCs.

**Trust assumption:** voice-agent is a single-tenant, single-instance, internal service. Multi-tenant voice-agent deployments would need a tenant-scoped claim (out of scope for #109).

### 5.3 Session revocation on long-lived streams (F7)

> Superseded 2026-12-01. The interceptor this section describes
> (`StreamInterceptorWithEpoch`) was never installed on a node, so no stream
> compared the counter, and the session lookup by token hash matched a
> session's first token only. Both were replaced by one check installed on the
> verifier itself (`component/identity/verifier/standing.go`), which refuses
> when the rows cannot be read instead of failing open. The current account is
> [access-model.md, Session revocation](../../public/operate/auth/access-model.md#session-revocation).

Session revocation is now checked at stream-open time AND on a periodic in-stream re-check via the `revocation_epoch` claim (#106). A bulk-revoke bump propagates to active streams within `EpochCheck.Interval` (default 5 min).

**How it works:**

- `v1:identity:user.revocationEpoch` is a monotonic counter on every user row (default 0).
- The JWT issuer stamps the user's current epoch into every fresh access token as the `revocation_epoch` claim.
- The per-node verifier resolves the user's current epoch on stream-open via an `EpochResolver` and rejects when `token.epoch < current`. Same check runs on a per-stream ticker (`StreamInterceptorWithEpoch` + `runEpochRecheck`); when the bump happens mid-stream, the derived context cancels and downstream handlers see `ctx.Err() == context.Canceled`.
- Bulk-revoke = call `Store.BumpUserRevocationEpoch(userId)`, which reads + increments + writes via `bumpUserRevocationEpoch`. Every pre-bump token is now stale at the verifier; every post-bump token mints with the new epoch.

**Trust assumption:** JWT short-expiry remains the primary defense against compromised credentials; the epoch closes the gap between "operator hits the bulk-revoke button" and "token reaches its natural expiry."

**Trade-off:** per-message revocation would require a DB round-trip per RPC. The epoch approach is one DB read per stream-open plus one per re-check interval -- cheap even on the streaming-transcription path.

**Fail-open scope.** The OPEN-TIME epoch lookup currently rejects on resolver error (`return status.Error(codes.Unauthenticated, "revocation check failed")` in `StreamInterceptorWithEpoch`); the PER-STREAM re-check cancels the stream on resolver error too. That's a deliberate fail-closed choice on the epoch path -- the assumption is that the resolver is the local engine, which is up if anything else on the node is working. The legacy session revocation lookup (`v1:identity:authSession` hash check) on the OTHER path still **fails open** with a WARN. JWT expiry remains the underlying guarantee on both.

**Out of scope:** per-credential revocation of PATs (PATs have their own row-state on `v1:identity:identity`) and worker tokens (similar). The epoch lives on the user row and only applies to JWTs (`Source == SourceJWT`).

Shipped via #106 (PR #148).

### 5.4 Plain guest token at rest (F11)

`v1:identity:invitation.token` persists the plain guest-invite token on the invitation row. The concept schema's own description notes the choice:

> Plain guest-invite token (guest kind only). Persisted so `resend email` sends the same `/join/<token>` URL without minting a new invitation. Acceptable because invites are short-lived and scope-limited.

**Trust assumption:** invitations are short-lived (TTL default 7 days, capped per `invitationTTLDays` config), scope-limited (read-only access to one space), and rotated when accepted. A DB read leak recovers an unaccepted invitation only.

**Upgrade path:** mint a fresh token + hash on each `ResendGuestInviteEmail`; the old `/join/<token>` URL becomes invalid. Has a UX cost (a recipient who clicks an older link after a resend gets a 404). Product decision before behaviour change.

### 5.5 Operator credential (F6 — operator path, not CSRF)

`MEMQL_OPERATOR_KEY` admits `Authorization: Operator <key>` for bootstrap before any users exist. The key is read from env per request, so it lands in `/proc/self/environ` and any `env`-dumping diagnostic.

**This was `MEMQL_MASTER_KEY` until memql#3519.** Sharing one value meant the secret-decryption key was also a cluster-owner bearer token over the network — while the envelope's sealing CLI wrote it into `~/.bashrc` **by default** at the file's existing (typically world-readable) mode, and ESO delivered it to staging/production pods. The old justification ("anyone who can read `/var/lib/memql` secrets from the host can produce it") reasoned about host filesystem access and did not transfer to either of those locations. The two are now separate secrets: the master key decrypts, the operator key authenticates.

**Residual exposure, unchanged by the split:** the operator key is still a long-lived bearer token in pod env with no expiry, no per-actor attribution beyond the synthetic `cluster:operator` subject, and no revocation short of rotation. The split narrows the blast radius (compromise no longer implies envelope decryption, and vice versa); it does not make this a good credential. A short-lived, attributable machine identity — the `class="service_account"` JWT (#691) — is the better long-term answer for the two first-party consumers, gated on widening that surface's pin to cover their writes.

**Trust assumption:** the operator path is used only during initial cluster bootstrap and for break-glass admin tasks. Rotate the key after the first admin user is created; keep it injected via the secrets manager, never via plain env. Rotation sequencing: [operator-credential.md](../../public/operate/auth/operator-credential.md).

### 5.6 Delegation model (F2)

`component/auth/delegation_resolver.go` is interface-only today. `DelegationContext` (the resolved payload) is defined in the identity package; the resolver is invoked by the auth middleware after JWT validation. No tests exercise the delegation flow.

**Status:** the surface exists for an "agent acts on a user's behalf" pattern but no in-tree implementation populates a delegation. Until a concrete delegator ships, the surface is a no-op.

**When implementations land:** every delegation must carry a bounded role, scope, and lifetime. The resolver MUST reject delegations whose role exceeds the delegating user's role; the scope MUST narrow the delegating user's scope; the lifetime MUST be shorter than the delegating user's session.

### 5.7 CSRF on web form POSTs

`/login` (POST), `/setup`, and `/auth/complete` are unauthenticated entry points (no Bearer required) and do not carry CSRF tokens. SameSite=Lax on `memql_auth` partially mitigates by blocking the cookie from cross-site POSTs, but the underlying forms accept any well-formed POST.

**Threat:** the impact of CSRF on these forms is limited because the side-effects are:
- `/login` POST → mint a magic link → send to the *form-supplied* email address. The attacker who triggers this has no way to read the resulting email; the magic-link goes to a real user's mailbox.
- `/setup` POST → bootstrap-only; runs at most once.

**Trust assumption:** the unauthenticated entry-point surface does not warrant a full CSRF framework today. If authenticated form POSTs are added (admin console etc.), introduce a `gorilla/csrf`-style middleware first.

### 5.8 gRPC transport posture

The gRPC server defaults to **insecure transport** when no TLS env vars are set. This is the legacy posture suitable for deployments behind a TLS-terminating proxy (an ingress controller, Cloudflare, an mTLS load balancer); the proxy presents the cert to the world and forwards plaintext gRPC inside the trust boundary.

**Trust assumption (default):** the cluster runs behind a TLS-terminating proxy and the gRPC port is not exposed to untrusted networks.

**Opt-in TLS:** issue #126 (closed) wired a configurable TLS toggle. When the operator sets `MEMQL_GRPC_TLS_CERT_FILE` + `MEMQL_GRPC_TLS_KEY_FILE` (with `MEMQL_GRPC_TLS_CLIENT_CA_FILE` optional for mTLS), the gRPC server presents a cert directly, the inter-node dialer (`component/node/connection.go`) enables TLS to match, and `MEMQL_GRPC_REQUIRE_CLIENT_CERT=1` upgrades client-cert verification to required-and-verified.

| Knob | Effect |
|---|---|
| `MEMQL_GRPC_TLS_CERT_FILE` + `MEMQL_GRPC_TLS_KEY_FILE` unset | Insecure transport (default) |
| Cert + key set, no CA | TLS server-auth; inter-node dial enables TLS |
| Cert + key + `MEMQL_GRPC_TLS_CLIENT_CA_FILE` | Optional mTLS (`VerifyClientCertIfGiven`) |
| Cert + key + CA + `MEMQL_GRPC_REQUIRE_CLIENT_CERT=1` | Required mTLS (`RequireAndVerifyClientCert`) |

**Discipline:** the key file is rejected at load time if its mode permits group/other access (`verifyPrivateKeyFileMode`, `0o077` mask). Same 0600 floor the `sdk/go/worker` TLS path enforces. The TLS-config builders live in `core/grpctls/` and are unit-tested under `core/grpctls/tls_test.go` (12 cases covering happy path, half-config rejection, key-mode rejection, optional vs required mTLS, ServerName pinning).

---

## 6. Test coverage

Each defense in §4 lands with negative tests:

- **F8** — `component/grpc/worker_stream_interceptor_test.go` (8 cases: active+unexpired admitted, revoked rejected, expired rejected, non-expiring admitted, surface pinning both ways, fallthrough, unknown-token).
- **F10** — Wave 3 closeout PR adds an integration-style test asserting cross-tenant attachment upload is rejected with 404 before any blob write.
- **F3** — env loading test asserts CSV parsing; handler test asserts disallowed origins return 403 from `websocket.Accept`.
- **F5** — `pair_https_test.go` asserts plaintext requests are rejected with `errorCode: insecure_transport` and that `MEMQL_IDENTITY_ALLOW_INSECURE_PAIR=1` admits with a WARN.

**Not yet tested (gaps tracked for follow-up):**
- Guest interceptor negative pack — requires refactoring `lookupInvitationByTokenHash` to be stubbable.
- WebSocket lifetime / JWT-expiry-mid-session.
- Cross-node forged-peer scenarios (see §5.1).

---

## 7. Injection surfaces (Wave 4, #87)

The injection-surface audit (Wave 4, issue #87) walked the standard injection vectors against MemQL. Most are **closed** by existing design; two are deferred as architectural follow-ups.

### 7.1 SQL injection — closed

Every runtime query goes through Bun ORM with parameterized binds. The DSL → SQL filter compiler (`component/memql/executor_filter.go`) compiles `payload.field == args.x` filter clauses to `?`-placeholder SQL with bound args. The audit found one `fmt.Sprintf` site, in `component/database/timescaledb.go:182-183`, but it interpolates the table name (a static, hardcoded constant — `memoryNodesTableName`) through `quoteIdentifier()` and never touches user input.

### 7.2 DSL execution sandboxing — strong

The MemQL parser (`component/language/parser/parser.go`) is strict: unknown receivers and unknown step types are rejected at parse time. The DSL has no `eval()` / reflection escape hatch — every external call goes through a registered integration, and integrations are Go code under operator control, not declared in `.memql` files.

`MEMQL_DSL_PATH` overrides let an operator load DSL from disk; the loader (`component/memql/dslfs/dslfs.go`) doesn't validate beyond what the parser does. **Trust assumption:** `MEMQL_DSL_PATH` is operator-controlled (env var injected at startup); the cluster owner can already replace any DSL on disk, so the override doesn't widen the trust boundary.

### 7.3 Prompt templates — low risk

`component/memql/ai_prompts.go` uses Go's `text/template` with an empty `FuncMap` — no custom functions, no dangerous primitives like `call`/`env`. Templates themselves are operator-controlled (in `dsl/**/prompts/`); user data is passed as values, not template syntax. A malicious `.tmpl` loaded via `MEMQL_DSL_PATH` could exfiltrate fields from the data object, but `MEMQL_DSL_PATH` is operator-controlled (see §7.2).

The **BFF-side** prompt templates have their own injection surface (LLM data flowing into user-facing prompts); that's handled in the product carrier repo (its #15) and the `[[BEGIN UNTRUSTED * ]]` framing.

### 7.4 Path traversal — closed

`integrations/workbench/workspace.go:197-203` (`safeJoin`) does the canonical clean-and-prefix-check pattern. `safePlanId` whitelists allowed chars in the plan-id component. Every fs operation in the workbench goes through `safeJoin`. The DSL loader operates on operator-controlled directory trees only.

### 7.5 Web injection — closed

Templ auto-escapes `{ field }` interpolations. `templ.Raw(...)` is only used for markdown-rendered HTML where content was sanitized upstream. OAuth `redirect_uri` is whitelisted via `Cfg.AllowsRedirectURI` (`component/identity/web/handlers.go:711-712`); arbitrary destinations are rejected.

### 7.6 Tool-call argument validation — deferred (architectural)

`component/memql/ai_tool_loop.go:149-158` looks up the tool by name and rejects unknown names, but **does not validate args against the tool's declared schema** before invoking the handler. Each tool handler is expected to validate its own args.

This is by design — every tool defines its own contract — but it leaves a class of bug where a handler that forgets to check a sensitive arg (e.g. `forUserId` or `actor.userId`) can be exploited via LLM-supplied values.

**Trust assumption today:** every tool handler validates its own args. The audit didn't find a concrete violation, but the surface is unprotected at the central dispatch point.

**Upgrade path:** generate a centralised arg-validator from the DSL tool schema (`tools.memql`) and intercept in `si_tool_loop` before dispatch. Rejects unknown arg names, wrong types, out-of-enum values, and (most importantly) auto-injected fields (like `ownerUserId`, `agentId`) that the LLM should never supply. Pending; tracked on #87.

### 7.7 Shell exec — intentional, mitigated, allowlist deferred

`integrations/workbench/dispatch.go:96` invokes `/bin/sh -c <cmd>` where `cmd` is supplied by the calling agent. This is the **workbench tool's reason for existing**: a sandboxed per-Plan workspace that an agent can drive via shell. Mitigations in place:

- Plan-scoped workspace root + `safeJoin` blocks fs escape.
- 60-second default execution timeout, 1 MiB output cap.
- Workspace runs as the host process user (no privilege escalation).

**Trust assumption:** the agent is the trust boundary. An agent compromised via prompt injection (see #15) or jailbroken via base-model manipulation can run arbitrary shell commands within the workspace. The kill-switch + plan-level token budgets bound the blast radius.

**Upgrade path:** per-command allowlist (`find`, `grep`, `cat`, `python`, `node`, etc.) or seccomp/AppArmor profile around the exec. Pending; tracked on #87.

---

## 8. Future hardening (ordered)

1. ~~**Per-node service-account JWT for `NodeService.Stream`** — closes §5.1.~~ Shipped via #105.
2. ~~**Revocation epoch claim** — closes §5.3.~~ Shipped via #106 / PR #148.
3. **Centralised tool-call arg validator** — closes §7.6.
4. **Rotate-on-resend for guest invitations** — closes §5.4.
5. ~~**Voice-agent service-account path** — closes §5.2.~~ Shipped via #109.
6. **Workbench exec allowlist or seccomp profile** — closes §7.7.
7. **CSRF framework if any authenticated form POSTs ship** — closes §5.7.

Each is tracked as a follow-up beyond Wave 3 / Wave 4 closeout.
