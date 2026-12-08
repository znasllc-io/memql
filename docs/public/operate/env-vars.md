---
title: Environment Variables -- MemQL
audience: public
status: stable
area: operate
sinceVersion: 0.9.0
owner: znas
---

# Environment Variables -- MemQL

**Audience:** engineers running MemQL locally or operating it in lab/prod.
**Companion doc:** the product frontend repo's env-vars doc covers the frontend side.

---

## The registry (source of truth)

`scripts/secrets/manifest.yaml` is the authoritative registry of **every**
environment variable MemQL reads (Epic 7 / memql#2104). One file drives three
consumers so they can never drift: the seal floor, the cockpit Configuration
screen, and boot-time fail-fast validation. Each entry carries `component`,
`scope` (`node` / `global` / `partition`), `kind`, `required` (node types that
need it at boot, `"all"` = every node), `default`, and `description`. The small
non-`optional` set at the top of each section is the **seal floor** — the
strict superset a developer `.env` must cover to seal; the full universe is
registered `optional: true` so cataloguing every var never breaks local
sealing.

A var read in code but absent from the registry — or a registry entry that
appears nowhere in the repo — fails CI via `make env-registry-check`
(`go run ./cmd/envscan -check`). "Nowhere in the repo" means outside the
registry itself: the check excludes **both** copies of the manifest (the
authored one and the embedded `component/envregistry/manifest.yaml` snapshot),
because an entry's own row is not a reference to it. Missing the second copy is
what left the reverse direction unsatisfiable until memql#2971 — with both in
the scan every name appeared at least twice, so the staleness threshold could
never select. A name also has to appear as a **whole word**: 87 entries are
legacy aliases that are substrings of their `MEMQL_`-prefixed replacement, and a
substring match kept each one looking referenced by the very name that replaced
it. After editing the registry, regenerate the embedded snapshot with
`make env-registry-sync`.

Two limits worth knowing before you trust a green result:

- **The scan reads `.go`, `.memql`, `.yaml`, `.yml` and `.env*` only.** A var
  referenced solely from a `.md`, a `.sh`, the `Makefile`, a `Dockerfile`, or
  TypeScript counts as **stale** and will red CI. Register it somewhere the scan
  reads, or drop it. (No entry is in that position today.)
- **It excludes a fixed list of registry copies**, not "any file that looks like
  the registry". A third copy of the manifest added anywhere would give every
  entry a self-reference again and silence the reverse direction, exactly as the
  embedded snapshot did. The check hard-fails if a listed copy goes missing, but
  it cannot see an unlisted one — so if you add a copy, add it to
  `registryFiles` in `cmd/envscan/scan/scan.go`.

## TL;DR

MemQL splits configuration into two tiers:

1. **Bootstrap values** -- a small set of OS environment variables the
   process must see *before* it can read anything else. Things like
   "where is Postgres", "what node am I", "what's the master encryption
   key". They arrive by ONE path (epic memql#3958): as KEYS on the
   `memql-secrets` Secret every node `envFrom`s. Locally `make up`
   (`scripts/k3d/seed-secrets.sh`) writes them; in the cloud External
   Secrets reconciles them from Key Vault. There is no encrypted-at-rest
   path for these -- they live in plain env inside the pod.

   > There used to be a second path: a genesis **envelope**, sealed under
   > `MEMQL_GENESIS_B64`, that each pod decrypted in-process at boot,
   > applying ~150 vars set-if-absent. It is gone, along with its sealing
   > CLI and its `.znas` format. If a runbook tells you to seal one, it is
   > describing a mechanism that no longer exists.
2. **Concept storage** -- everything else. API keys, OAuth client
   secrets, model defaults, feature flags, mail-sender addresses, and
   any tunable a tenant might want to override. These live in four
   MemQL concepts and are seeded with `go run ./scripts/secrets seed`
   rather than from env files.

The bootstrap envelope is intentionally tiny so that rotating an API
key, changing a default model, or adding a new tenant's BYOK
credential never requires a redeploy -- only a re-seed, or a direct
write of the `v1:platform:globalVariable` row.

> **There is no `secrets-*` / `variable-*` family of make targets, and
> there never has been.** This document described one for its whole life
> -- init, seed, list, export, one-off set -- and every citation of it sent
> an operator to a command that does not exist (memql#4405). The tool
> underneath is real and takes exactly two subcommands, `seed` and
> `health`; the sections below describe those. A new bad citation now fails
> the build (`TestMakeTargetCitationsNameRealTargets`).

---

## Naming convention

Every env var name should answer "what subsystem owns this?" at a
glance. The standard shape is:

```
<COMPONENT>_<VENDOR_OR_DETAIL>_<FIELD>
```

Where `COMPONENT` is the subsystem that consumes the value:

| Prefix          | Subsystem                                                                                  | Example                                                                          |
|-----------------|--------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------|
| `MEMQL_`        | MemQL itself: master key, node identity, transport, engine tuning.                         | `MEMQL_MASTER_KEY`, `MEMQL_NODE_TYPE`, `MEMQL_GRPC_ADDRESS`, `MEMQL_DEFAULT_*`.   |
| `MEMORY_NODES_` | Database tier (the row store).                                                             | `MEMQL_DATABASE_DSN`.                                                     |
| `MEMQL_AI_`     | AI providers (LLM / STT). Vendor goes after the prefix.                                    | `MEMQL_AI_OPENAI_IDENTITY_PROVIDER_ID`, `MEMQL_AI_ANTHROPIC_SERVICE_ACCOUNT_ID`. |
| `EMAIL_`        | Email integration (Microsoft Graph or SMTP sender).                                        | `MEMQL_EMAIL_AZURE_TENANT_ID`, `MEMQL_EMAIL_SENDER`, `MEMQL_EMAIL_FROM_NAME`.                      |
| `IDENTITY_`     | In-house identity service (auth subsystem) -- both the service itself and the per-node verifier.   | `MEMQL_IDENTITY_BASE_URL`, `MEMQL_IDENTITY_VERIFIER_BASE_URL`, `MEMQL_IDENTITY_KEY_ENCRYPTION_KEY`.|
| `MEMQL_SERVER_` | HTTP transport (listen address, timeouts, public path, CORS).                              | `MEMQL_SERVER_ADDRESS`, `MEMQL_SERVER_PUBLIC_PATH`.                                          |
| `MEMQL_SERVICE_`| Service-level metadata (logging, name).                                                    | `MEMQL_SERVICE_NAME`, `MEMQL_SERVICE_CAPABILITIES_LOGGING_LOG_LEVEL`.                        |

Frontend (`VITE_*` prefix is added by Vite to mark "safe to ship to
the browser"):

| Prefix              | Subsystem                                                                  | Example                                                                  |
|---------------------|----------------------------------------------------------------------------|--------------------------------------------------------------------------|
| `VITE_MEMQL_`       | Backend connection URLs (MemQL is the backend product name).               | `VITE_MEMQL_WS_URL`, `VITE_MEMQL_API_URL`.                               |
| `VITE_IDENTITY_`    | Identity-service metadata visible to the browser.                          | `VITE_IDENTITY_BASE_URL`.                                                |
| `VITE_OPENAI_`      | Direct browser-to-OpenAI calls (STT model names).                          | `VITE_OPENAI_STT_MODEL`.                                                 |
| `VITE_BYPASS_AUTH`  | Dev-only auth bypass.                                                      | -                                                                        |
| `VITE_ENABLE_ADMIN` | Admin panel feature flag.                                                  | -                                                                        |

### Anti-patterns to avoid

- **Vendor-only names without a component prefix.** `AZURE_TENANT_ID`
  is opaque -- Azure could mean storage, identity, OpenAI-on-Azure,
  or anything else. Always pair the vendor with the subsystem
  (`MEMQL_EMAIL_AZURE_TENANT_ID`).
- **Two prefixes for the same thing.** We had `MAIL_*` and
  `AZURE_*` for the same (email) integration; merging onto `EMAIL_*`
  with the vendor as the second segment removes that ambiguity.
- **The `MEMQL_` prefix where it's redundant.** Inside the MemQL
  repo, every var is "MemQL's" -- prefixing every one of them with
  `MEMQL_` is noise. Reserve `MEMQL_` for things that are about
  MemQL itself (master key, node identity, engine tuning), not for
  things MemQL happens to call.

### Migration window

When a name changes (like `AZURE_*` -> `EMAIL_AZURE_*` in 2026-04),
the consumer accepts both forms during a transition window so
existing installs don't break. The pattern is:

1. Update the manifest + .env.local + docs to the new name.
2. Add a fallback in the consumer (Go integration / DSL provider)
   that tries the legacy name if the new one is empty.
3. Remove the legacy fallback in a follow-up commit once everyone
   has re-seeded.

Search for `Legacy*EnvKeys` / "legacy fallback" in the Go code to
find the active migration shims.

### Future renames (deferred)

These would tighten the naming scheme but the change radius is too
wide to justify in the same commit as the doc:

- `MEMQL_SI_*_API_KEY` -> `SI_*_API_KEY`. The `MEMQL_` prefix is
  redundant inside the MemQL repo and the dev manifest already
  seeds the bare form. Touches 6 provider `.memql` files plus the Go
  STT bootstrap; coordinate with manifest + user-yaml renames.
  
- `VITE_BYPASS_AUTH` -> `VITE_AUTH_BYPASS`,
  `VITE_ENABLE_ADMIN` -> `VITE_FEATURES_ADMIN_ENABLED` for stricter
  prefix consistency on the frontend.

If you're touching these areas anyway, fold the rename in. Don't
do them as drive-by churn.

---

## The four concepts

| Concept                  | Scope     | Encrypted | Purpose                                                                                                |
|--------------------------|-----------|-----------|--------------------------------------------------------------------------------------------------------|
| `v1:platform:globalSecret`     | global    | yes       | Instance-wide secrets (OpenAI API key, identity signing-key encryption secret, Azure Graph client secret, etc.) |
| `v1:platform:globalVariable`   | global    | no        | Instance-wide plaintext config (default chat provider, default language, identity base URL, etc.)              |
| `v1:platform:partitionSecret`        | partition | yes       | Per-tenant secrets. Falls back to `v1:platform:globalSecret` if no row exists for the active partition.      |
| `v1:platform:partitionVariable`      | partition | no        | Per-tenant plaintext config. Falls back to `v1:platform:globalVariable` if no row exists.                    |

Source file: `dsl/platform/concepts.memql` (declares all four --
`globalSecret`, `globalVariable`, `partitionSecret`,
`partitionVariable`).

The `_system` partition is reserved for global concepts -- platform
secrets and variables live there regardless of which partition the
caller is in.

### Who reads and writes a secret row

The two secret concepts declare the cluster-owner row tier
(`@rowAuthz(clusterOwner)`). A row -- its name, ciphertext and fingerprint --
is read and written by a cluster owner. The operator credential admits a
stream as one, so `scripts/secrets` seeds through the same rule.

- **A value is read through the resolvers, never off the row.** Code that
  needs a secret calls `ResolveSecret` / `ResolveSystemSecret`, or `secret()`
  / `systemSecret()` in a body. The lookup runs as the deployment whatever
  context it was handed, so a send, an inbound webhook and a storefront
  request resolve the same secret regardless of who triggered them.
- **A write is judged where every write lands.** `setGlobalSecret`,
  `setPartitionSecret` and the raw `insert(...)` literal are held to the same
  tier, on a fresh id and over a stored row.
- **A surface that lets someone else save a credential does it server-side.**
  The Integrations section admits a developer: `integrationConfigure`
  authorizes the caller, seals the value on the node and writes the row with
  internal origin. A client calling `setGlobalSecret` itself is refused unless
  it is a cluster owner's.

[The row-authorization reference](auth/per-row-authz-audit.md#the-two-secret-concepts)
has the rule and the tests that hold it.

### Who reads and writes a variable row

A variable row is plaintext configuration, and it is read by everyone signed
in: MemQL OS draws settings from these rows, and DSL logic reads its windows
and graces through `globalVariable(name: ...)`. The two variable concepts
declare no row tier for that reason.

Writing one is narrower, because the resolver reads a row by name ahead of the
environment, so a row decides what a name means on every node:

- **A cluster owner writes a row directly.** `setGlobalVariable`,
  `setPartitionVariable` and the raw `insert(...)` literal are admitted for a
  cluster owner. The operator credential admits a stream as one, so
  `scripts/secrets` seeds through the same rule, and an automation of the
  loaded DSL tree writes as the deployment.
- **Everyone else saves through the surface that owns the value.** A settings
  save authorizes its caller, derives the row's name and id itself, and writes
  with internal origin: `integrationConfigure` for the email settings and
  `providerFederationSet` for a vendor's federation ids (owner or developer),
  and `pipelinesAISettingsSave` / `pipelinesSecuritySettingsSave` for the
  Pipelines switches (the `settings` part of the Pipelines app).
- **A client calling `setGlobalVariable` itself is refused** unless it is a
  cluster owner's, on a fresh id and over a stored row.

[The row-authorization reference](auth/per-row-authz-audit.md#the-two-variable-concepts)
has the rule and the tests that hold it.

### Encryption

Secrets are sealed with **NaCl secretbox** (XSalsa20-Poly1305) under
`MEMQL_MASTER_KEY` (32-byte hex). The cleartext is never stored; only
`base64(nonce || ciphertext)` plus a 4-character fingerprint for UI
display. See `component/secret/encryption.go`.

### Resolution chain (provider auth)

When a `.memql` provider file references a placeholder like
`env("MEMQL_AI_OPENAI_IDENTITY_PROVIDER_ID")`, the resolver in
`component/memql/ai_providers.go` (`resolveAuthPlaceholders`) walks:

1. `v1:platform:globalSecret`     -- `systemSecretResolver`
2. `v1:platform:globalVariable`   -- `systemVariableResolver`
3. OS env                   -- bootstrap-window fallback. See the note
                               on bootstrap order below.

#### Prefix elision

Provider `.memql` files reference `MEMQL_AI_<VENDOR>_...` while a name may have
been seeded in the shorter form without the `AI_` segment. To bridge that gap
without renaming either side, every layer of the chain tries **both** names in
priority order:

```
authConceptLookupNames("MEMQL_AI_OPENAI_PROJECT_ID")
  -> ["MEMQL_AI_OPENAI_PROJECT_ID", "MEMQL_OPENAI_PROJECT_ID"]
```

So a provider asking for the long form will pick up a value seeded under the
short one automatically. The same elision applies to the OS env fallback.

Only the `AI_` segment is dropped -- `MEMQL_` is part of the registered name.
The deprecated `MEMQL_SI_` prefix elides the same way and additionally keeps its
historical bare form as a last candidate, so a product DSL bundle still
declaring the old prefix does not regress.

**This section described the behaviour before the code had it** (memql#4338).
The elision was written against `MEMQL_SI_`, which no provider in the tree uses
-- so it fired for none of them, and a key seeded under the documented
seal-floor name was simply not found. `TestSealFloorSecretResolvesForAnMemqlAIPlaceholder`
(`component/memql/ai_provider_auth_lookup_test.go`) is what now pins the
mapping this block claims.

#### Why OS env stays around

Providers are loaded eagerly during engine initialization. On a
fresh `make down && make up`, the database starts empty, so when
providers first try to resolve their auth keys the concept storage
has no rows yet. The OS env fallback (populated from the k8s Secret
seeded by `make up` in dev, or from the deploy manifest in prod)
keeps providers alive through that bootstrap window until the concept
seed completes.

Future work to retire the OS env fallback cleanly: either lazy
per-request provider auth resolution, or a post-seed engine reload
hook so providers retry concept storage once seeding finishes.

#### Failure mode

A miss at every layer produces:

```
auth "projectId" references MEMQL_AI_OPENAI_PROJECT_ID but no value is in
concept storage or OS env. Tried name(s) MEMQL_AI_OPENAI_PROJECT_ID,
MEMQL_OPENAI_PROJECT_ID under v1:platform:globalSecret, v1:platform:globalVariable,
and the process env. Seed ANY of those names: put it in the node's environment
(locally `make secrets`; in a cluster, whichever secret store the deployment
reads), or store a v1:platform:globalSecret row under it. The last name listed
is the short form the manifest and docs/public/operate/env-vars.md use
```

#### The one exception: a vendor's federation set is optional at every layer

Two sets of placeholders resolve to ABSENT instead of failing when no layer
holds them (`optionalAuthEnvNames`, memql#4334, widened for both vendors in
epic memql#5088):

```
MEMQL_AI_ANTHROPIC_FEDERATION_RULE_ID       MEMQL_AI_OPENAI_IDENTITY_PROVIDER_ID
MEMQL_AI_ANTHROPIC_ORGANIZATION_ID          MEMQL_AI_OPENAI_SERVICE_ACCOUNT_ID
MEMQL_AI_ANTHROPIC_SERVICE_ACCOUNT_ID       MEMQL_AI_OPENAI_IDENTITY_TOKEN_FILE
MEMQL_AI_ANTHROPIC_WORKSPACE_ID
MEMQL_AI_ANTHROPIC_IDENTITY_TOKEN_FILE
```

They are the two vendors' credentials, and this is the one case where an
absence is a legitimate configuration rather than a mistake. **Every local
cluster has all of them unset**, because k3d's OIDC issuer is private and
neither vendor can federate with it; a cloud cluster may reasonably federate
one vendor and not the other. Left non-optional, either state would take that
vendor's providers out of the registry with a WARNING rather than an error --
which, locally, is a log line nobody reads.

So the absence is not decided here. `anthropicCredential`
(`component/memql/ai_anthropic_federation.go`) and `openaiCredential`
(`component/memql/ai_openai_federation.go`) are the two places that know which
combination is meaningful, and they decide the same way:

| What is set | Result |
|---|---|
| the vendor's whole federation set | federate |
| none of it | that vendor's providers register as UNAVAILABLE, which is not an error |
| some of it | **refuse to boot**, naming the missing names |

**There is no API-key row in either table.** Manually entered vendor API keys
are gone from the product -- no env name, no seeded secret, no field in MemQL
OS -- so "none of it" cannot mean "fall back to a key" and a half-configured
federation has nothing to fall back to. That is the point of the refusal:
falling back would work in every test and stop working an hour after a cutover,
on whichever node nobody was watching.

Optionality is an ALLOW-LIST of exactly these names, not a new default; every
other placeholder still fails its provider with the message above.
`MEMQL_AI_ANTHROPIC_WORKSPACE_ID` is optional even when federating -- Anthropic
needs it only when the rule spans more than one workspace.

Runbooks: [auth/anthropic-federation.md](auth/anthropic-federation.md) ·
[auth/openai-federation.md](auth/openai-federation.md).

For partition-scoped resolvers (DSL `resolveSecret(...)` /
`resolveVariable(...)`) the chain is:

1. `v1:platform:partitionSecret`        -- partition row
2. `v1:platform:globalSecret`     -- global row
3. (no env fallback for this path)

---

## The minimal install envelope

**Installing, starting, repairing, upgrading and uninstalling a MemQL cluster
require no AI provider credential, and make no call to any AI vendor.**

That is the guarantee, stated plainly because it used to be false in one
place: the install wizard listed an AI provider and a key file among its
required fields, and the install graph ran an authenticated models-list probe
against the vendor before it would touch the machine. Neither was ever an
engine requirement -- a provider whose key does not resolve registers as
*unavailable* and is skipped at selection, and nothing refuses boot over it.
Epic memql#4440 removed the requirement; this section is the contract it left
behind.

### What the guarantee covers

| Verb | Vendor calls with nothing configured | With a key supplied at install |
|---|---|---|
| install | none | ONE authenticated `GET /v1/models`, which spends no tokens |
| start | none | none |
| repair | none | the same one probe, only if a key is recorded or supplied |
| upgrade | none | none |
| uninstall | none | none |

Supplying a key at install still works and behaves exactly as before: it is
verified before anything on the machine changes, then seeded. Supplying
nothing skips the `providerKey` step -- reported as `skipped` with the reason
"no key supplied -- configure AI providers in MemQL OS" -- and seeds
nothing.

### What is actually required

**Read it from the registry, not from here.** The authoritative set is the
`required:` axis in
[`scripts/secrets/manifest.yaml`](../../../scripts/secrets/manifest.yaml),
consumed at boot by
[`component/envregistry/bootvalidate.go`](../../../component/envregistry/bootvalidate.go)
keyed on `MEMQL_NODE_TYPE`. To ask it directly:

```bash
go run ./cmd/envscan -check          # every read, against the registry
```

As a shape rather than a list to keep in step: **every node type needs the row
store and the address it serves on**, and `identity` adds its own public
origin (which becomes the JWT issuer, and nothing can derive it). Nothing else
in the registry is required by any node type, and **no AI variable is required
by any of them**.

`MEMQL_MASTER_KEY` is not on the `required:` axis and is still effectively
needed by every real deployment: it decrypts sealed values at rest, so a node
that never reads an encrypted secret can boot without it and no realistic one
does. It is separate from `MEMQL_OPERATOR_KEY`, which authenticates
(memql#3519) -- see
[operator-credential.md](auth/operator-credential.md).

Everything AI-related is **console-configured**: the models this cluster can
call, and how it authenticates to them, live at **Settings -> AI providers**.
Workload identity federation is the ONLY path for both vendors and needs no key
at rest at all -- [anthropic-federation.md](auth/anthropic-federation.md) and
[openai-federation.md](auth/openai-federation.md). There is no key field,
because there is no key.

### How this stays true

Four gates, because a guarantee in prose is a guarantee until the first
plausible local reason to break it:

- `TestNoAIVariableIsRequiredByAnyNodeType` (`component/envregistry`) sweeps
  every `MEMQL_AI_*` / Anthropic / OpenAI entry against every node type.
- `TestNoAIVariableIsInTheSealFloor` keeps them out of the *other*
  requiredness axis. This is the one the audit found broken: the two
  instance-wide vendor API keys carried no `optional: true` while every sibling
  did, so a developer could not seal a `.env` without a vendor key -- the same
  requirement, in the one place nobody looked. Those two entries are gone
  entirely now (epic memql#5088); the gate stays, because the federation names
  that replaced them are on the same axis.
- `TestMinimalEnvelopeIsWhatTheDocSays` pins the per-node-type set, so a node
  type gaining a required variable fails a test and has to be justified rather
  than discovered by an operator.
- The **native installer smoke runs keyless by default**
  (`scripts/install/ci/no-cluster.sh`). The isolated full lifecycle fixtures
  run weekly and on demand. A future step that quietly demands a provider
  key breaks qualification rather than an operator.

The two requiredness axes are easy to conflate and the manifest's own comment
spells them out: `required:` drives BOOT VALIDATION (which node types refuse
to start), `optional:` drives the SEAL FLOOR (what a developer's `.env` must
cover). An AI variable must be outside both.

---

## Bootstrap envelope (set in env, not in concepts)

These are read at process startup. Putting any of them in a concept
would be circular -- the process can't reach the concept without
them.

### Required to start

| Variable                             | Purpose                                                                                                     | Read by                                |
|--------------------------------------|-------------------------------------------------------------------------------------------------------------|----------------------------------------|
| `MEMQL_DATABASE_DSN`          | Postgres+TimescaleDB connection string. No default; the process exits if missing.                           | `component/database/database.go`       |
| `MEMQL_MASTER_KEY`                   | 32-byte hex key for NaCl secretbox. Required as soon as any encrypted secret is read; a binary that never decrypts (rare) can boot without it but every realistic deployment needs it. | `component/secret/encryption.go`       |

### Required when the matching feature is enabled

| Variable                       | Required when                            | Notes                                                                                                                                              |
|--------------------------------|------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_IDENTITY_BASE_URL`            | identity binary, when `MEMQL_IDENTITY_ENABLED=true` | Public origin (e.g. `https://auth.example.com`). Used as JWT `iss` and in outbound email links.                                                       |
| `MEMQL_IDENTITY_SIGNING_KEY_B64`     | identity binary running **>=2 replicas** | Shared base64-std 32-byte Ed25519 seed (#550) -- every replica derives the SAME key + JWKS. **REQUIRED for any multi-replica deployment**; without it each pod mints its own key, JWKS diverges, and ~50% of token verifications fail with `unknown kid` (the 2026-06-16 staging outage, #1515). `Config.Validate()` fail-fast refuses to boot without it unless the issuer is a LOOPBACK host (`localhost` / `127.0.0.1` / `::1` / `0.0.0.0` / `*.localhost` -- one process, no possible second replica) or `MEMQL_IDENTITY_ALLOW_EPHEMERAL_KEY=true`. A `*.local.<domain>` issuer is NOT exempt: it is a local cluster's front door, and exempting it is memql#3400. Generate: `make identity-signing-key`. Delivered as a **key on the `memql-secrets` Secret** and by no other route (memql#3960) -- the cloud declares it in Key Vault through `deploy/external-secrets/externalsecret-memql.yaml`, and `make secrets` generates and preserves it locally. It could previously also ride inside the genesis envelope (sealed and decrypted in-process at boot), and that arm was in fact the only *declared* cloud path, so the redundancy read the opposite way round from how it actually stood. |
| `MEMQL_IDENTITY_KEY_ENCRYPTION_KEY`  | identity binary in non-localhost prod (file-key mode) | Master secret (>=16 bytes) wrapping the on-disk Ed25519 signing keypair. Only the file-key (no-seed) path. Sourced from `v1:platform:globalSecret` of the same name in production.        |
| `MEMQL_IDENTITY_VERIFIER_BASE_URL`   | non-identity binaries, prod auth          | URL the per-node verifier fetches JWKS from. Empty -> dev no-auth identity (`local-dev@memql.local`).                                                  |
| `MEMQL_WORKER_PEERS`           | cluster mode, first boot of any dialing node | Comma-separated `type=host:port` seed list (e.g. `agent=agent:50055,planner=planner:50056,workbench=workbench:50057`). Dialable types: `agent`, `identity`, `planner`, `workbench`; anything else is ignored with a boot-time WARN naming the entry (memql#3450). DB-based discovery via `v1:cluster:node` takes over once peers register. Without it the BFF can't find workers on first boot. |
| `MEMQL_PARENT_ADDRESS`         | cluster mode, every non-BFF node         | `bff:50058` -- so the worker's outbound stream reaches BFF for event forwarding.                                                                   |
| `MEMQL_CALLS_MEDIA_PROVIDER`, `_API_URL`, `_PUBLIC_URL`, `_SEATS`, `_API_KEY`, `_API_SECRET`, `_WEBHOOK_KEY`, `_WEBHOOK_SECRET` | the bff, when the installation has a calls media server; ALL EIGHT OR NONE | The media server (LiveKit) every call is placed on ([Calls](calls.md#environment)). With none set the bff records no media server: on a cluster that never had one a join answers `no_media_server`, and a server recorded before stays recorded and is still placed on ([Removing a server](calls.md#removing-a-server)); a partial set refuses the bff's boot, naming what is missing. `_PROVIDER` is `docker-local` or `hetzner`, recorded on the media server and never branched on; `_API_URL` is the control API (http, https, ws or wss); `_PUBLIC_URL` is where browsers connect (wss or https); `_SEATS` a positive whole number. `_API_KEY` and `_API_SECRET` sign rooms and passes, `_WEBHOOK_KEY` and `_WEBHOOK_SECRET` the server's webhooks, each secret 32 characters or more; use a webhook key other than the API key, since LiveKit holds one secret per key (`memql-media configure` refuses the same key twice; the bff does not check). Delivered as the `memql-calls-media` Secret, which the bff reads optionally (`deploy/k8s/components/calls-media`); `make secrets` seeds it locally, and a cloud installation creates it beside its other Secrets. At boot the bff seals the two pairs into the `calls.media.bootstrap` and `calls.media.webhook` global secrets ([below](#default-global-secrets-manifest)). |
| `MEMQL_CALLS_PHONE_PROVIDER`, `_TELNYX_API_KEY`, `_TELNYX_BASE_URL`, `_TELNYX_CONNECTION_ID`, `_TELNYX_MESSAGING_PROFILE_ID`, `_MEDIA_SERVER_ID`, `_SIP_OUTBOUND_ADDRESS`, `_SIP_OUTBOUND_USERNAME`, `_SIP_OUTBOUND_PASSWORD`, `_SIP_INBOUND_ALLOWED_ADDRESSES`, `_SIP_INBOUND_USERNAME`, `_SIP_INBOUND_PASSWORD` | Callkey Phone, only when explicitly selected | Unset provider disables Phone. `fake` is the explicit deterministic simulation. `telnyx` requires its API key, verified voice connection, messaging profile, outbound SIP host and the complete ordinary calls media configuration. The inbound source-address list or paired inbound credentials restrict SIP entry; outbound credentials must also be paired. The media-server ID defaults to the bootstrap server. Phone does not replace the eight ordinary media settings above. Provider callbacks additionally need the allowlisted `telnyx` inbound source, its public Ed25519 key and its signature/timestamp headers. Preview prices, call/message limits, sealed porting details and the unqualified live-account gate are in [Calls](calls.md#callkey-phone-preview). |
| `MEMQL_GITHUB_APP_ID`, `_SLUG`, `_CLIENT_ID`, `_CLIENT_SECRET`, `_PRIVATE_KEY_B64`, `_WEBHOOK_SECRET` | GitHub Connect, ALL SIX OR NONE | The GitHub App a person connects once so they pick a repository from a list instead of pasting a token (memql#4912). A PARTIAL set refuses boot on the identity node naming both halves -- which you have and which you lack -- the [Anthropic federation](auth/anthropic-federation.md) precedent, because a Connect button that fails per person is worse than no button. None of six is not an error: a cluster owner can register the app from the product instead, which stores these same six names as rows -- three `v1:platform:globalVariable`, three sealed `v1:platform:globalSecret` -- and until somebody does, the surfaces say the cluster is not linked to GitHub and offer the token path. The environment outranks those rows WHOLE: set any one of the six here and the stored rows are not read, not even to fill a gap. The callback URL to register is derived from `MEMQL_IDENTITY_BASE_URL` and never typed into a manifest. `_WEBHOOK_SECRET` is ALSO the value `MEMQL_INBOUND_SOURCE_GITHUB_SECRET` takes -- the app signs with it and the inbound receiver verifies with it. Runbook: [github-connect.md](github-connect.md). |

### Optional with sensible defaults

#### Node identity

| Variable                       | Default                  | Purpose                                                                                                                |
|--------------------------------|--------------------------|------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_NODE_TYPE`              | `bff`                    | Node role. Compiled build tag (`-tags agent` etc.) takes precedence; this env var only matters for untagged binaries.  |
| `MEMQL_NODE_ID`                | auto-generated UUID      | Stable identifier for this instance.                                                                                   |
| `MEMQL_NODE_ADDRESS`           | empty                    | Address peers dial back. Required in cluster mode.                                                                     |
| `MEMQL_NODE_SERVICE_ADDRESS`   | `:50052`                 | NodeService gRPC listen address.                                                                                       |
| `MEMQL_NODE_FLAVOR`            | empty                    | Optional sub-type metadata; reserved for future use.                                                                   |
| `MEMQL_NODE_LABELS`            | empty                    | Comma-separated `k=v` metadata (e.g. `region=us-west,tier=prod`).                                                      |
| `MEMQL_NODE_RECONCILE_INTERVAL_SECONDS` | `3`            | Active topology reconciliation loop interval (#1874). How often the leader replica reaps superseded-deployment orphans + mesh-absent nodes from `v1:cluster:node`. Integer seconds; non-positive/invalid -> default. |
| `MEMQL_NODE_RECONCILE_GRACE_SECONDS`    | `20`           | Grace window before a node continuously ABSENT from the live mesh is retired (#1874). Rides over transient gossip-propagation gaps; tighter than `MEMQL_NODE_STALE_PRUNE_MINUTES` (the 30-min lazy backstop). Integer seconds; non-positive/invalid -> default. |
| `MEMQL_NODE_STOPPED_RETENTION_HOURS`    | `168` (7 days) | How long a `v1:cluster:node` row is kept after the node is recorded stopped. Past it the reconciler's leader deletes the node outright, its last version and its current observation, so the registry holds the running pods and a week of stopped ones instead of every pod that ever ran, and the topology reads every node makes (`staleClusterNodes`) stop paying for the rest. A node waits until its readiness rows and its superseded versions are gone, so neither is stranded. No engine path reads a stopped row; the week is for people: Cluster > Mesh's count of unlisted nodes, Fleet > Workbenches > Replicas, and the `nodesForDeployment` / `nodesNotInDeployment` reads, none of which show a pod stopped longer ago. Read by the bff at startup. Whole hours; non-positive/invalid -> default with a warning; above 876000 (100 years) -> clamped. No off value: a large figure keeps stopped nodes longer. Counted on `memql_cluster_nodes_purged_total`. |

#### Transport

| Variable                  | Default       | Purpose                                                                            |
|---------------------------|---------------|------------------------------------------------------------------------------------|
| `MEMQL_GRPC_ADDRESS`      | `:50051`      | MemqlService gRPC listen address.                                                  |
| `MEMQL_SERVER_ADDRESS`    | `:8085`       | HTTP listen address. The SAME default on every node type -- this row used to claim per-binary defaults of bff `0.0.0.0:8088`, cognition `8086`, planner `8087`, agent `8089`, and no binary has ever listened on any of them (memql#3892). In Kubernetes the `containerPort` and Service must move with it. Legacy name `SERVER_ADDRESS` still accepted. |
| `MEMQL_SERVER_PUBLIC_PATH` | `/`           | Base path prefix for HTTP handlers. Legacy name `SERVER_PUBLIC_PATH` still accepted (memql#3831). |
| `MEMQL_SERVER_ALLOWED_ORIGINS` | `*`      | CORS allowed origins for the generic HTTP middleware (comma- or space-separated). `*` is served WITHOUT credentials. Identity has its own list -- see `MEMQL_IDENTITY_CORS_ALLOWED_ORIGINS`. Legacy name `SERVER_ALLOWED_ORIGINS` still accepted. |
| `MEMQL_SERVER_READ_TIMEOUT_MS` | `15000`  | `http.Server` ReadTimeout. Legacy name `SERVER_READ_TIMEOUT_MS` still accepted. |
| `MEMQL_SERVER_READ_HEADER_TIMEOUT_MS` | `5000` | `http.Server` ReadHeaderTimeout -- the Slowloris bound. Legacy name `SERVER_READ_HEADER_TIMEOUT_MS` still accepted. |
| `MEMQL_SERVER_WRITE_TIMEOUT_MS` | `15000` | `http.Server` WriteTimeout. Legacy name `SERVER_WRITE_TIMEOUT_MS` still accepted. |
| `MEMQL_SERVER_IDLE_TIMEOUT_MS` | `60000`  | `http.Server` IdleTimeout. Legacy name `SERVER_IDLE_TIMEOUT_MS` still accepted. |
| `MEMQL_SERVER_SHUTDOWN_TIMEOUT_MS` | `5000` | Graceful-shutdown budget for the HTTP server, spent after the drain delay and the in-flight wait. Legacy name `SERVER_SHUTDOWN_TIMEOUT_MS` still accepted. |

#### Logging

| Variable                                         | Default | Purpose                                                                              |
|--------------------------------------------------|---------|--------------------------------------------------------------------------------------|
| `MEMQL_SERVICE_NAME`                             | `MemQL` | Logged on every record; useful for routing. Every deployed node sets the same value -- the "per-node `MemQL-bff`" this row used to claim is not what the manifests do (memql#3892). Legacy name `SERVICE_NAME` still accepted. |
| `MEMQL_SERVICE_CAPABILITIES_LOGGING_LOG_LEVEL`   | `info`  | Service-level log level (`debug`, `info`, `warn`, `error`). Legacy name `SERVICE_CAPABILITIES_LOGGING_LOG_LEVEL` still accepted. |
| `MEMORY_ENGINE_CAPABILITIES_LOGGING_LOG_LEVEL`   | `info`  | MemQL engine log level. Independent of the service logger.                           |

#### Database tuning

All optional. Defaults baked into `component/database/database.go`:

| Variable                                              | Default     |
|-------------------------------------------------------|-------------|
| `MEMORY_NODES_DATABASE_MIGRATE_ON_START`              | `true`      |
| `MEMORY_NODES_DATABASE_MAX_CONN_RETRIES`              | `3`         |
| `MEMORY_NODES_DATABASE_MAX_CONN_RETRIES_INTERVAL_MS`  | `1000`      |
| `MEMORY_NODES_DATABASE_TICKER_INTERVAL_MS`            | `30000`     |
| `MEMORY_NODES_DATABASE_MIGRATION_TIMEOUT_MS`          | `30000`     |
| `MEMORY_NODES_DATABASE_MAX_OPEN_CONNS`                | `10`        |
| `MEMORY_NODES_DATABASE_MAX_IDLE_CONNS`                | `1`         |
| `MEMORY_NODES_DATABASE_CONN_MAX_LIFETIME_MS`          | `3600000`   |
| `MEMORY_NODES_DATABASE_CONN_MAX_IDLE_TIME_MS`         | `120000`    |

Two settings belong to the nightly closed-chunk compaction, which gives back
the space retention deletes leave inside closed `MemoryNodes` chunks
([Closed-chunk compaction](database-platform.md#closed-chunk-compaction)):

| Variable | Default | Effect |
|---|---|---|
| `MEMQL_CHUNK_COMPACTION_ENABLED` | `true` | `false` stops chunk rewrites: every pass answers `disabled` before it opens a session. A value that is not a boolean stops them too. Dry runs still measure and report. A running rewrite is stopped by cancelling its backend, not by this. |
| `MEMQL_CHUNK_COMPACTION_VOLUME_BYTES` | unset | The data volume's size in bytes, used only when no `database-health` report observed within 15 minutes exists. Unset, such an installation never rewrites a chunk (`room_unknown`). Set it to the declared size (`33Gi` is `35433480192`); a larger value can fill the disk. |

`MEMQL_DATABASE_SCHEMA_REFERENCES_ACTIVATE` defaults to `false` and is read
at startup. It permits the **first activation** of shared row-schema references;
it does not select a reader format. Every upgraded replica advertises reader
support while this setting is false. A true replica can activate the shared
format only when every registered node that has not stopped recently advertised
support. An invalid or empty boolean refuses startup.

Keep this setting false on **every replica** during the reader upgrade and its
rollback observation window. A topology row marked stopped is not proof that
the old process has closed its existing streams. Verify all old serving
processes have exited, check the upgraded service and a full-schema backup, and
choose a reference-capable rollback image before a separate activation rollout.
Setting true on even one replica permits cluster-wide activation. Change the
desired startup configuration through the installation's GitOps overlay and
roll the affected pods; changing a ConfigMap alone does not update process
environment.

After `memory_schema_storage.references_enabled` becomes true, false does not
reverse existing references, stop normalization of new writes, or suspend
remaining conversion. Readers always support both inline and referenced
schemas. An image-only rollback must use a reference-capable engine; returning
to an older engine requires a tested full-schema restore and its recovery
window. The down migration refuses that downgrade. Before activation, schemas
remain inline, but other release changes still need their own rollback checks.

A migration runs only after acquiring the shared migration lock: a session
advisory lock, held by the one database session the attempt runs every
statement on. A competing replica defers and retries later, and its warning
names the holder's backend, application and statement. The attempt's session
is never replaced, so the backend holding the lock is the backend that ran the
attempt's work, and the lock lasts exactly as long as that work:

- The attempt ends normally: it releases the lock and closes its session.
- The process ends while its session is idle, whatever ends it (a crash, an
  out-of-memory kill, the engine's own startup deadline, a pod roll): the server
  sees the connection close and the lock goes with it. A node lost without
  closing its connections leaves an idle session that `idle_session_timeout`
  ends within five minutes.
- A statement is cut off while it still runs, by the attempt's deadline, a lost
  connection or the process ending: the backend carries on with it and keeps
  the lock until it ends, so nothing overlaps it. The next attempt on the same
  node waits for it; another replica is refused until it ends, then migrates.
  Nobody has to release anything.

While the lock is held, a row with a **negative** id in `bun_migration_locks`
keeps out engines that lock by row (0.31.40 and earlier), which only know that
table. The row outlives its session like any row, and the next attempt to take
the lock clears it by itself. Do not delete a negative-id row by hand: while
any session holds the lock, it is what keeps an older engine from migrating
beside it.

Two interruptions end an attempt early as progress. An attempt that ends
between migrations records what finished and has not started what follows. An
index build that outlives its attempt keeps running server-side, holding the
lock, and the next attempt judges the index from the catalog once it ends. Both
end with `deferred to the next migration attempt`. The migrations after them
wait their turn, so a rollout carrying large index builds advances one index at
a time, over as many attempts as each build takes.

**A stalled holder stops everything behind it while the cluster keeps
serving.** No later migration or post-migration hook runs, every pod stays
Ready, and the only other symptom is reads timing out on indexes that were never
built. A holder that has stood stalled in the way for longer than any attempt
(twice the migration timeout, at least five minutes) is logged at ERROR naming
it and the next migration waiting, and
`memql_database_migration_lock_held_seconds` reads how long the node has seen
it. A holder running a statement never counts: it releases the lock when the
statement ends. Neither the log nor the gauge releases anything.

- **A session that is connected but running no statement** belongs to a process
  that stopped migrating and kept its session. Restarting that pod ends the
  session and the lock with it; `pg_terminate_backend(<pid>)`, with the pid the
  log names, does the same.
- **A row with a positive id** in `bun_migration_locks` was written by an engine
  that locks by row, during a rollout or after a rollback to one, and nothing
  can tell from the row whether its holder has stopped. To recover it, first
  suspend migration attempts on every writer. Inspect `pg_stat_activity` using
  the identity node's `application_name`; wait for or cancel the abandoned
  migration and verify that it has stopped. Only then remove that row from
  `bun_migration_locks` by its id and resume attempts. Check the failed
  migration's transaction and idempotency before retrying. Never clear a live
  migration's lock or mark a migration applied without completing its work.

**Startup does not wait on a second attempt.** A node runs its first attempt
while it starts, before the engine's 30-second wait for the database begins.
When that attempt reached the database, the node becomes ready without running
another, and the next monitor tick (`MEMORY_NODES_DATABASE_TICKER_INTERVAL_MS`)
resumes deferred work while the engine starts. Only a node whose first attempt
never reached the database, because it started before Postgres did, migrates
again before it becomes ready.

A migration with more work than one attempt holds splits it into bounded
statements instead. The `v1:platform:moduleReadiness` history collapse
(`20260921000000`) deletes in committed batches and ends an attempt with
nothing of its own left running: before the attempt's deadline, or when the
attempt is cancelled, after which it releases the lock. A step whose connection
was cut ends the attempt at once, and that step's backend keeps the lock until
its transaction ends, committed or rolled back whole. A node resumes it on its
next monitor tick, and `memql migrate` starts the next attempt itself, up to 20
of them, so the migrate Job's retries are not spent on progress. On an upgrade
carrying a large readiness history, expect a few attempts to end with
`deferred to the next migration attempt`: that error is progress, not a
failure, and needs no recovery. An attempt needs at least 3 s left for the
collapse to start a step; the 30 s default leaves it most of every attempt.
Until the walk finishes, its position is the one row of the
`module_readiness_collapse_progress` table, which is dropped when it does.

#### Connection pooling: hybrid endpoint split (`DIRECT_DSN`)

Tiger Cloud PgBouncer transaction-mode pooling decouples client
connections from server backends, so a deploy surge no longer maps 1:1
to Postgres slots (epic memql#1925). Transaction-mode poolers recycle a
server backend *between statements*, which would drop a held
**session-scoped** resource -- session advisory locks (the cron
leader, the reconciler, planner admission) and the
migrator's lock. MemQL therefore runs a **hybrid endpoint split**:

| Variable                              | Default        | Purpose                                                                                                                                                                                                 |
|---------------------------------------|----------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_DATABASE_DSN`           | required       | Main pool. Point this at the **transaction pooler** in pooled environments -- it carries all bulk queries + mutations (the surge-killing multiplier).                                                   |
| `MEMORY_NODES_DATABASE_DIRECT_DSN`    | unset          | Optional second, **non-pooled** endpoint. Session-stateful work (advisory locks, leader election, migrations) resolves its handle via `DirectBunDB()` so it bypasses the pooler. Small fixed pool (max 4 open / 1 idle). |

When `DIRECT_DSN` is **unset**, `DirectBunDB()` falls back to the main
pool, so behaviour is identical to a single-pool deployment -- local /
dev without a pooler is unaffected (env-agnostic). `MAX_OPEN_CONNS` /
`MAX_IDLE_CONNS` govern only the main pool; the direct pool is bounded
to a small fixed size by design.

#### Auth (Identity service + per-node verifier)

For the identity binary (`-tags identity`):

| Variable                                  | Default                  | Purpose                                                                                                              |
|-------------------------------------------|--------------------------|----------------------------------------------------------------------------------------------------------------------|
| `MEMQL_IDENTITY_ENABLED`                        | `false`                  | On the **identity binary**: serve-auth toggle (default off; must be `true` for identity to serve). On **every other node** it is the master auth-enforcement toggle instead -- see the next table. |
| `MEMQL_IDENTITY_BASE_URL`                       | none                     | Public origin (used as JWT `iss` and in email links).                                                                |
| `MEMQL_IDENTITY_JWT_AUDIENCE`                   | `memql`                  | Value placed in the JWT `aud` claim.                                                                                 |
| `MEMQL_IDENTITY_ALLOW_EPHEMERAL_KEY`            | `false`                  | Opt into per-pod ephemeral file keys (no `MEMQL_IDENTITY_SIGNING_KEY_B64`). GENUINELY single-process deployments only -- with >=2 replicas it allows JWKS divergence, and nothing in the process can detect the replica count. The fail-fast guard (#1515, narrowed in memql#3400) requires this to boot any deployment whose issuer is not a loopback host and which has no shared seed. |
| `MEMQL_IDENTITY_KEY_DIR`                        | `var/identity/keys`      | On-disk Ed25519 keypair directory (file-key mode).                                                                   |
| `MEMQL_IDENTITY_KEY_ENCRYPTION_KEY`             | none (required in prod)  | Master secret (>=16 bytes) wrapping the private key (file-key mode).                                                 |
| `MEMQL_IDENTITY_REGISTRATION_MODE`              | `invite_only`                   | `open` / `domain_restricted` / `invite_only` / `waitlist`.                                                           |
| `MEMQL_IDENTITY_AUTH_ACTIVITY_RETENTION_DAYS`   | `30`                     | Days of `v1:identity:authActivity` history kept before a daily job on the identity node **hard-deletes** the rest (memql#4330). Clamped to `[1, 365]`; an out-of-range value is silently clamped rather than refusing boot. Unlike the longer audit archive policy, this auth-activity policy deletes directly -- `authActivity` is one row per refresh-token rotation and one per PAT-authenticated request, so it is two orders of magnitude larger than the audit log and its value decays in weeks. **Refresh-token reuse detection looks back exactly this far** (memql#4329): a replayed token is recognised by matching a retired-token hash one of these rows recorded, and once the row is pruned the replay is indistinguishable from a stale cookie. The default is chosen to exceed both `MEMQL_IDENTITY_SESSION_IDLE_DAYS` (14) and the 30-day refresh-token TTL, so a token older than the window is already dead on its own account -- **lowering it below either of those opens a real detection gap, and nothing warns about it.** Watch `memql_auth_activity_pruned_total`: a flat zero over more than a day on a cluster that authenticates anyone means the sweep is not running. |
| `MEMQL_DISCOVERY_GRPC_ENDPOINT`                 | the identity host + a scheme-appropriate port | The dial address published as `grpcEndpoint` in `GET /.well-known/memql-config.json`. **A bare `host[:port]`, never a URL** -- a scheme is read for its port and then dropped, and a value that cannot be read as a host falls back to the default. Set it to the FRONT DOOR (`api.<domain>:443`), the only host whose ingress carries gRPC to the bff; the default derives the identity host, which serves HTTP only. Declared in `deploy/k8s/base/identity.yaml` and patched per overlay, so a stale value in an operator's local environment cannot reach the wire (memql#3399). |
| `MEMQL_DISCOVERY_CLIENT_ID`                     | the first registered client | The OAuth `client_id` published as `clientId` in the same document.                                              |
| `MEMQL_DISCOVERY_CLUSTER_NAME`                  | the identity host        | The human-readable default name published as `clusterName` in the same document.                                     |

For every other binary (bff/agent/planner/workbench/utcp) --
every node type except identity itself (the JWKS authority, which does not
verify against itself) and edge (not an auth boundary; it serves public
bytes to anonymous site visitors):

| Variable                                       | Default | Purpose                                                                                                                              |
|------------------------------------------------|---------|--------------------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_IDENTITY_ENABLED`                            | `true`  | **Master auth toggle.** `true`/unset -> authentication is ENFORCED (the verifier below is required). Set explicitly `false`/`0`/`no`/`off` to DISABLE auth for troubleshooting: the node skips the verifier and admits every stream as a synthetic local-dev cluster owner (`local-dev@memql.local`), emitting a loud boot-time SECURITY warning and pinning the `memql_auth_enabled` gauge to 0. Present in every installation; **never set false in a cloud cluster.** |
| `MEMQL_IDENTITY_VERIFIER_BASE_URL`                   | empty   | Public origin of the identity service. Required when auth is enabled (the default). Blanking it FATALS a verifier-consuming node -- to run without auth use `MEMQL_IDENTITY_ENABLED=false`, not an empty URL. |
| `MEMQL_IDENTITY_VERIFIER_AUDIENCE`                   | `memql` | Value compared against the JWT `aud` claim.                                                                                          |
| `MEMQL_IDENTITY_VERIFIER_EXPECTED_ISSUER`            | `BASE`  | Override for JWT `iss`. Defaults to `MEMQL_IDENTITY_VERIFIER_BASE_URL`.                                                                    |
| `MEMQL_IDENTITY_VERIFIER_JWKS_REFRESH_SECONDS`       | `300`   | Background JWKS refresh cadence.                                                                                                     |
| `MEMQL_IDENTITY_VERIFIER_JWKS_FETCH_TIMEOUT_SECONDS` | `10`    | Per-fetch HTTP timeout.                                                                                                              |
| `MEMQL_IDENTITY_VERIFIER_JWKS_URL`                   | derived | Override the JWKS URL when internal-mesh routing differs from the public origin.                                                     |

See [docs/public/operate/auth/identity-service.md](auth/identity-service.md) for
the full operator narrative (anti-abuse knobs, key rotation, email
delivery).

#### Feature toggles & engine tuning

| Variable                                        | Default | Purpose                                                                                  |
|-------------------------------------------------|---------|------------------------------------------------------------------------------------------|
| `MEMQL_DEMO_MODE`                               | `false` | Affects webhook step behavior; used by demo deployments.                                 |
| `MEMQL_MEMORY_ENGINE_MAX_RESULTS`               | `500`   | Per-query row cap.                                                                       |
| `MEMQL_MEMORY_ENGINE_MAX_WINDOW`                | `5000`  | Query optimizer lookahead window.                                                        |
| `MEMQL_MEMORY_ENGINE_CACHE_MAX_ITEMS`           | `1024`  | Concept-schema cache size.                                                               |
| `MEMQL_CACHE_MAX_TTL`                           | `0`     | CEILING in seconds on any resolved query result-cache TTL. `0` = **no clamp**, which is the default -- it does NOT disable caching and does NOT mean entries never expire (a hint-free pure read still caches for 60s). |
| `MEMQL_TOOL_LOOP_MAX_ITERATIONS`                | `120`   | Max AI tool-calling iterations per turn. Shared by the engine-level tool loop and the agent-node streaming loop. |
| `MEMQL_DSL_PATH`                                | unset   | Optional on-disk root for the .memql tree. When set and `<root>/<typeName>` exists, that DSL type reads from disk instead of the embedded copy. Per-type partial overrides supported. |
| `MEMQL_MESH_OUTBOX_RETENTION`                  | `24h`   | Max-age watermark (Go duration string) for the mesh delivery substrate's `mesh_outbox` rows and stale `mesh_cursor` rows; an hourly per-node sweep deletes rows older than this. `0` or negative disables the sweep; an unparsable value falls back to the default. `mesh_key_seq` is never swept (seq-restart hazard). |
| `MEMQL_ACCOUNT_STAMPING_ACTIVATE`               | `true`  | The operator's hold on account stamping: the engine recording, in `accountId`, the account each row belongs to, and assigning the rows written before. Stamping turns on by itself, once for the cluster, when every node that has not stopped runs an engine that advertises it, and nothing turns it off again. `false` holds it on that node: the node still advertises itself, so releasing the hold takes effect at its next check, but it never turns the switch on, and it neither stamps nor assigns even after another replica has. Set `false` on **every** replica to keep the way back to the previous release open: one replica without it turns the switch on, and a row it stamps cannot be updated by an engine older than the release that added the field. A held node also applies none of the rule for rows with no account (client approval, step 3; `component/memql/unplaced_rows.go`, `unplaced_rows_write.go`): it reads and changes a row the assignment job has judged and left with no account as the previous release did, where a replica that is not held lets only its owner, the primary owner and the cluster read or change such a row, so a hold on some replicas and not others answers that row two ways until it is released. Read at startup, so a change reaches a node when its pods roll. A value that is not a boolean refuses startup. |

#### Hosted deployables: runtime settings and the request log

Registered `component: platform` and `component: edge`; all four optional
with working defaults, so a cluster that sets none of them still serves every
site, still carries runtime settings and still records requests and website
statistics. Full context: [Runtime settings](deployables.md#runtime-settings)
and [Statistics and health](deployables.md#statistics-and-health).

| Variable                                | Default | Purpose                                                                                  |
|-----------------------------------------|---------|------------------------------------------------------------------------------------------|
| `MEMQL_SITE_SETTINGS_MAX_KEYS`          | `64`    | How many runtime settings one deployable may carry. The cap is on the ROW because the edge serves the settings object on every page load and the document grows with it. Unparseable or non-positive falls back to the default rather than to zero -- a zero cap refuses every write and says nothing about the typo that caused it. |
| `MEMQL_SITE_SETTINGS_MAX_VALUE_LENGTH`  | `2048`  | The longest a single setting's value may be, in characters. Same fallback rule.           |
| `MEMQL_EDGE_REQUEST_LOG_ENABLED`        | `true`  | Whether this edge replica records one row per served request -- the source of a deployable's request counts and, through the five-minute rollup, of its website statistics. `false` switches it off HERE: every figure then misses what this replica served, and a period nothing recorded reads as unmeasured rather than as zero. System-owned sites are never recorded whatever this says. |
| `MEMQL_EDGE_REQUEST_LOG_RETENTION_DAYS` | `30`    | How long the request log and its per-minute and per-hour request counts are kept, applied to their TimescaleDB retention policies by each edge replica when its log starts. Clamped to 1..365. The statistics rollup reads it too, on whichever node holds the cron lead: set the same value on every node; see [Statistics and health](deployables.md#statistics-and-health). The statistics tables keep their own retention: hourly rows 30 days, daily rows and top lists 400 days, an open day's rollup state until the day is final. |

#### Calls: the edge's media host

Registered `component: edge`. The eight `MEMQL_CALLS_MEDIA_*` values the bff reads are
[above](#required-when-the-matching-feature-is-enabled); runbook: [Calls](calls.md#environment).

| Variable                          | Default                                   | Purpose |
|-----------------------------------|-------------------------------------------|---------|
| `MEMQL_CALLS_MEDIA_HOST_SUFFIX`   | `media.$(MEMQL_DOMAIN)` in every overlay   | The DNS name every calls media server's host is at or under (`media.example.com` for `m1.media.example.com`). The edge admits it and every host under it to `connect-src`, over wss and https on any port, on a deployable whose calls switch is on, so its page can reach the media servers. A host name of two or more labels, with no scheme, port, path or wildcard. Unset, or not a host name, the policy names no media server: the calls routes still answer, the browser refuses to connect to the call, and the edge warns once at boot. Override it only when the media servers live under another name. |

#### Streaming transcription (only if the STT path is used)

| Variable                       | Default          | Purpose                                                                          |
|--------------------------------|------------------|----------------------------------------------------------------------------------|
| `MEMQL_STT_PROVIDER`           | `router`         | Unset (`router`), transcription goes through the router: a machine's audio model first, then a vendor the [account rule](api-keys.md#who-the-clusters-account-pays-for) lets pay for the caller. `openai-realtime` / `openai-whisper` send everybody's transcription straight to OpenAI on the cluster's own account, outside that rule. |
| `MEMQL_STT_LANGUAGE`           | `en`             | Hard-pinned transcription language for the streaming hold-to-talk path (`AiTranscribeStreamStart`). Drives the OpenAI Realtime session config (`en`). Overrides any client-supplied `language_hint` -- pinning English is what stops the wrong/mixed-language + short-word-hallucination failure mode. |
| `MEMQL_STT_MIN_CONFIDENCE`     | `0.6`            | Floor a streaming FINAL transcript's confidence must clear to be emitted. OpenAI Realtime finals carry `1.0` and always pass, relying on server-VAD + the empty/denylist filters. Also gates a no-speech denylist of well-known silence hallucinations ("thank you", "thanks for watching", ...) so they're dropped only when confidence is low. `0` disables the confidence + denylist gates (empty-text drop still applies). |
| `MEMQL_OPENAI_REALTIME_MODEL`  | empty            | OpenAI Realtime model id for the streaming ASR session. Empty = the provider default.  |
| `MEMQL_WHISPER_MODEL`          | `whisper-1`      | Used when `MEMQL_STT_PROVIDER=openai-whisper`.                                   |

#### Infra metadata

| Variable             | Default                   | Purpose                                                                          |
|----------------------|---------------------------|----------------------------------------------------------------------------------|
| `MEMQL_ENVIRONMENT`  | `development`             | Stamped on `system.startup` events and metadata enrichment.                      |
| `MEMQL_REGION`       | `local` (cascades from `MEMQL_ENVIRONMENT`) | Region label for events / metadata.                            |
| `MEMQL_GEOIP_DB_PATH`| none                      | Path to a GeoIP database; absent = no GeoIP enrichment.                          |
| `VERSION`            | not read                  | Ignored since memql#3998: the release is the link-time stamp in `core/buildinfo`, and neither this variable nor the `VERSION` file changes it. |

#### WebSocket tuning (rarely overridden)

All in `component/server/memqlws/env.go`:

| Variable                              | Default             |
|---------------------------------------|---------------------|
| `MEMQL_WS_DIAL_TIMEOUT_MS`            | `5000`              |
| `MEMQL_WS_WRITE_TIMEOUT_MS`           | `10000`             |
| `MEMQL_WS_MAX_CONCURRENT_REQUESTS`    | `4`                 |
| `MEMQL_WS_MAX_MESSAGE_BYTES`          | `33554432` (32 MiB); a session that has not signed in is held to 5 MiB at most |
| `MEMQL_WS_PING_INTERVAL_MS`           | `15000`             |

---

#### Logs (the log store)

Every node type persists its log lines to the `log_line` hypertable and the
MemQL OS Logs app reads them (epic memql#4893). Runbook: [Logs](logs.md).

| Variable                            | Default                       | Purpose                                                                                                                |
|-------------------------------------|-------------------------------|------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_LOGS_LEVEL`                  | `info`                        | The store's floor on this node: `debug`, `info`, `warn`, `error` or `off`. The console handler's level is untouched, so a node keeps printing what it printed. |
| `MEMQL_LOGS_MAX_LINES_PER_SECOND`   | `2000`                        | Per-node, per-second cap on stored lines (clamped 10..100000). Beyond it a line is dropped and counted on `memql_logs_dropped_total{reason="rate"}`; the node writes one stored warning per minute naming the drops, so the gap is visible in the Logs app. |
| `MEMQL_LOGS_RETENTION_DAYS`         | `30`                          | Fallback log lifetime when logLine has no `@retention` declaration (clamped 1..365). The declared policy takes precedence. The nightly sweep verifies each archive before deletion; with no archive, every line stays. |
| `MEMQL_LOGS_ARCHIVE_CONTAINER`      | `MEMQL_AZURE_BLOB_CONTAINER`  | The blob container the archive objects (`logs/<day>/<nodeType>.ndjson.gz`) land in. Empty means no archive is configured. |

#### Pipelines (the substrate)

The pipelines substrate runs each command step of a pipeline run as a Kubernetes
Job, created by the workbench node, or on one of the owner's machines,
dispatched by the agent node (epic memql#5478). Registered
`component: pipelines`, all optional; the pipelines component's
`memql-pipelines` ConfigMap sets the first two, and the workspace limit, on the
workbench. Runbook:
[Pipelines substrate](pipelines-substrate.md#environment-variables).

| Variable                              | Default             | Purpose |
|---------------------------------------|---------------------|---------|
| `MEMQL_PIPELINES_NAMESPACE`           | `memql-pipelines`   | The namespace the workbench node creates step Jobs and their Secrets in. It must be the namespace whose Role grants the engine's identity Jobs -- the pipelines component renders both into `memql-pipelines` -- or every create is a 403 and every step fails `pipeline_runner_unavailable`. |
| `MEMQL_PIPELINES_CLONE_IMAGE`         | none                | The image every step's clone init container runs, pinned by digest and providing `git`, `base64` and `tr`. Unset, the workbench node cannot run pipeline steps and refuses them, rather than guess which image to hand a repository token to. |
| `MEMQL_PIPELINES_NODE_POOL` | none | Select nodes labeled `memql.io/pipeline-pool=<value>` and tolerate only the matching `NoSchedule` taint, for both steps and isolation probes. A lowercase DNS label of at most 63 characters; malformed values refuse execution. Unset means Linux placement without a pool constraint. |
| `MEMQL_PIPELINES_ADMISSION_FILE` | none | Optional operator decision file on every agent and workbench. Version 2 separates global new-run admission from new cloud Job spending; legacy decisions gate both. Invalid, unreadable or expired decisions fail closed, and so does an unknown field, including `allowTrainRuns`, which went with release trains (2026-11-05): stop the writer emitting it before deploying an engine without trains. Globally held runs remain queued before their clock starts; cloud-only holds allow Fleet work, while cloud waits use the run deadline. Existing Job recovery and cancellation continue. See [run admission](pipelines.md#operator-run-admission). |
| `MEMQL_PIPELINES_RUN_MAX_MINUTES`     | `120`               | A run's wall-clock ceiling in minutes (clamped 5..1440): a step is given only the time left under it, and fails `pipeline_run_ceiling` when that runs out. Read by the agent and the workbench. |
| `MEMQL_PIPELINES_LOG_STORE_MAX_LINES` | `2000`              | How many lines of one step's output reach the log store (clamped 100..100000) before that copy stops with a `pipeline_log_capped` line; the full log is still archived to the Library. Read by the workbench (a cluster step) and the agent (a fleet step). |
| `MEMQL_PIPELINES_ARTIFACT_MAX_BYTES`  | `67108864` (64 MiB) | The cap on one step's artifact archive (clamped 1 MiB..2 GiB). Cluster Jobs stream verified files; the native-host byte transport additionally caps at 256 MiB. Collection or storage failure fails required Job artifacts with `pipeline_artifact_unavailable`. The Library's file and owner quota limits also apply. |
| `MEMQL_PIPELINES_STEP_MEMORY_MAX_MIB` | `8192` | Maximum explicit container command memory reservation in MiB on agent and workbench, clamped to 128..1048576. Invalid or nonpositive values use the default. Larger manifest requests are refused before cluster creation or Fleet dispatch. Unspecified memory and sidecars retain their runner defaults; size capacity for their combined limits. |
| `MEMQL_PIPELINES_STEP_CPU_MAX_MILLI` | `4000` | Maximum explicit container command CPU reservation in millicores on agent and workbench, clamped to 1..256000; 1000 means one CPU. Invalid or nonpositive values use the default. Larger manifest requests are refused before cluster creation or Fleet dispatch. Unspecified CPU and sidecars retain their runner defaults; size capacity for their combined requests. |
| `MEMQL_PIPELINES_CACHE_GC_PERCENT` | `0` | Opt-in cache reclamation at this percent of bytes or inodes used (enabled values clamp to 50..90). Requires filesystem locks shared across pods and `flock` in cached step images. Drain old cached Jobs before enabling. Do not enable on Azure Blob NFS. Reclaims compiler caches first, then remaining disposable caches if needed; runs during existing step initialization without waking an idle pool. |
| `MEMQL_PIPELINES_WORKSPACE_LIMIT`     | `20Gi`              | The size limit of every step's `/workspace` scratch volume, a whole number of `Ki`, `Mi`, `Gi` or `Ti`; anything else is the default. The ConfigMap sets it equal to the `memql-pipelines` LimitRange's default ephemeral-storage limit (20Gi locally, 8Gi on the cloud overlays, sized for their nodes' 32 GiB OS disks), which bounds the whole pod; a step that writes past either is evicted and fails `pipeline_step_disk_exceeded`. Read by the workbench. |
| `MEMQL_PIPELINES_RUN_RETENTION_DAYS`  | `30`                | Days after a finished pipeline run's latest version before the nightly sweep archives and deletes its records: [Operational record retention](#operational-record-retention). |

For the three clamped knobs, a value that is not a positive whole number falls
back to its default -- never to a bound, and never to "no limit" -- and a value
past a bound is clamped to it. The ceiling and both caps are read on the agent
and on the workbench, so set them where both read them: `memql-secrets`, which
every node reads.

## Concept-stored config

This is the table to look at when you ask "where do I put a new API
key" or "where do I change the default model".

The authoritative manifest is
[`scripts/secrets/manifest.yaml`](../../../scripts/secrets/manifest.yaml).
Every entry in the manifest is a name `go run ./scripts/secrets seed`
will look for in the `--env-file` you point it at, and push into the
running MemQL when it finds a value. Names absent from the env file are
skipped; the manifest is the allow-list, not the source of values.

### Default global secrets (manifest)

Stored in `v1:platform:globalSecret`, sealed under `MEMQL_MASTER_KEY`.

| Name                          | Kind             | Purpose                                                                                                                                   |
|-------------------------------|------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_IDENTITY_KEY_ENCRYPTION_KEY` | `integration`    | Master secret (>=16 bytes) wrapping the identity service's on-disk Ed25519 signing keypair. Required in production.                       |
| `MEMQL_EMAIL_AZURE_CLIENT_SECRET`   | `oauth_secret`   | Microsoft Graph client secret used by the **email integration**'s GraphSender. Legacy name `AZURE_CLIENT_SECRET` still accepted (fallback). |
| `NPM_PACKAGES_READ_TOKEN` | `integration` | Optional GitHub Packages read credential for owner-authorized native CI steps. No default, boot requirement or automatic provisioning; see [Pipeline package-read credential](#pipeline-package-read-credential). |

The calls capability seals three more itself, and no seeder writes them
([Calls](calls.md#environment)): `calls.media.bootstrap` and `calls.media.webhook`, the
media server's two key pairs, sealed by the bff at boot from the `MEMQL_CALLS_MEDIA_*`
values and sealed again when those change; and `calls.key-pepper`, 32 random bytes every
calls key is digested under, generated by the first boot that finds none and never
replaced, since every key's digest depends on it.

### Default global variables (manifest)

Stored in `v1:platform:globalVariable`.

| Name                          | Default                              | Purpose                                                                                                                                |
|-------------------------------|--------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------|
| `MEMQL_IDENTITY_BASE_URL`           | none                                 | Public origin of the identity service (e.g. `https://auth.example.com`).                                                               |
| `MEMQL_IDENTITY_VERIFIER_BASE_URL`  | matches `MEMQL_IDENTITY_BASE_URL`          | Override only when internal-mesh routing differs from the public origin.                                                               |
| `MEMQL_EMAIL_AZURE_TENANT_ID`       | none                                 | Entra tenant id used by the **email integration**'s GraphSender: the tenant that HOSTS THE SENDER MAILBOX (the Microsoft 365 tenant), not necessarily the AKS subscription's tenant (memql#4226; see [identity-service.md](auth/identity-service.md#email-delivery)). Legacy name `AZURE_TENANT_ID` still accepted (fallback). |
| `MEMQL_EMAIL_AZURE_CLIENT_ID`       | none                                 | Azure AD application id used by the email integration's GraphSender. Legacy name `AZURE_CLIENT_ID` still accepted.                     |
| `MEMQL_EMAIL_SENDER`                | none                                 | Sender address for transactional mail (e.g. `no-reply@acme.com`). Legacy name `MAIL_SENDER` still accepted.                             |
| `MEMQL_EMAIL_FROM_NAME`             | `MemQL`                              | Display name in the From header. Legacy name `MAIL_FROM_NAME` still accepted.                                                          |

### Variables consumed by the product frontend

These aren't in the manifest yet -- operators add them by writing the
`v1:platform:globalVariable` row directly (the `setGlobalVariable`
mutation, as a cluster owner) -- but they're documented here because they live in that
concept and are read by the product frontend's runtime config layer
(its publicConfig whitelist):

| Name                            | Typical value          | Consumer                                                                       |
|---------------------------------|------------------------|--------------------------------------------------------------------------------|
| `VITE_OPENAI_MODEL`             | `gpt-5`                | Default chat model on the frontend.                                            |
| `VITE_OPENAI_STT_MODEL`         | `gpt-4o-transcribe`    | Speech-to-text model.                                                          |
| `VITE_OPENAI_PROJECT_ID`        | `proj_...`             | OpenAI org / billing project id.                                               |
| `VITE_DEFAULT_LANGUAGE`         | `en-US`                | UI language.                                                                   |
| `VITE_ENABLE_ADMIN`             | `true` / `false`       | Admin panel feature flag.                                                      |
| `MEMQL_DEFAULT_TTS_PROVIDER`    | `tts1Hd`               | Forward-looking; whitelisted but not yet read by a consumer.                   |
| `MEMQL_DEFAULT_USER_LANGUAGE`   | `en-US`                | Same.                                                                          |

> `MEMQL_DEFAULT_PROVIDER`, `MEMQL_DEFAULT_CHAT_PROVIDER` and
> `MEMQL_DEFAULT_STREAM_PROVIDER` are **deleted** (epic memql#5137). Each named
> a vendor model in a deployment manifest, which put a routing decision
> somewhere no rule could see and no decision record could explain -- and since
> every concrete record is a paid model, each was a paid default with an
> operator's name on it. Chat and streaming resolve through the router at a
> LEVEL now; see [ai-routing.md](ai-routing.md). TTS is the one left, because
> the four levels are chat levels and a TTS call still names a provider.

The exact name on the MemQL side has to match the entry in the
frontend's publicConfig whitelist exactly. To add a new one: add it to
the whitelist, then either append it to the manifest and re-seed, or
call `setGlobalVariable(name: "...", value: "...")` directly as a cluster
owner ([who writes a variable row](#who-reads-and-writes-a-variable-row)).

### Per-tenant overrides

Anything in `v1:platform:globalSecret` / `v1:platform:globalVariable` can be
overridden per-tenant by writing the same `name` into
`v1:platform:partitionSecret` / `v1:platform:partitionVariable` with the tenant's partition
stamped on the row.

The resolver always tries the partition-scoped row first and falls
back to the global one. So a tenant with `MEMQL_SHOPIFY_ADMIN_TOKEN` in their
partition's `v1:platform:partitionSecret` will use their own token; everyone
else keeps using the platform default.

This is the BYOK ("bring your own key") path, and it does NOT extend to the AI
vendors: their credential is a projected Kubernetes token belonging to the pod,
not a value any tenant can supply. The DSL surface is
`resolveSecret("MEMQL_SHOPIFY_ADMIN_TOKEN")` and `resolveVariable("...")`; see
`component/memql/sense/builtins.go` for the builtin docs.

---

## The env file the seeder reads

`go run ./scripts/secrets seed --env-file=<path>` is the whole
concept-seeding surface. It reads a plain `KEY=value` env file, keeps
only the names the manifest lists, encrypts each secret under
`MEMQL_MASTER_KEY`, and upserts the row into
`v1:platform:globalSecret` / `v1:platform:globalVariable` over gRPC
against the running MemQL.

```bash
# Requires MEMQL_MASTER_KEY for sealing and MEMQL_OPERATOR_KEY for access.
# Set MEMQL_GRPC_ENDPOINT to the approved HTTPS BFF endpoint.
go run ./scripts/secrets seed --env-file=.env
go run ./scripts/secrets health     # gRPC handshake check: prints "ok"
```

The env file is **operator-local and gitignored**. It is a stash of
values, not a schema: the manifest decides which names mean anything,
and the row ids are derived (`secret-global-<slug>` /
`var-global-<slug>`) so a re-seed overwrites in place rather than
producing a second row.

> **This section used to describe a `~/.memql/dev-secrets.yaml` stash**
> with its own `masterKey:` / `secrets:` / `variables:` schema, plus
> init / list / export / one-off-set commands to manage it. The seeder
> reads a `.env` file and has never had those subcommands; nothing in
> the tree reads that yaml path (memql#4405).

In a cloud install:

- `MEMQL_MASTER_KEY` is set explicitly on the deploy target.
- Secrets and variables are seeded once against the cluster's gRPC
  endpoint, after which they live in the database.

### Pipeline package-read credential

The fixed seeder accepts `NPM_PACKAGES_READ_TOKEN` as an optional global
secret. Registering the name creates no token or stored value, adds no boot
requirement, and grants no pipeline permission. The existing seeder seals
the owner-provided value before calling `setGlobalSecret`; that mutation
expects ciphertext and must never receive a plaintext token as
`encryptedValue`.

For GitHub's npm registry, use an approved classic personal access token with
`read:packages` and existing Read access to the package. It does not need
`repo`, `write:packages` or `delete:packages`. A classic token cannot be bound
to one package or repository: its package access follows its owner's access.
Choose an explicit short expiration and authorize the organization for SSO
only when required. A fine-grained PAT or repository checkout token is not
the documented npm authentication route. See GitHub's
[npm registry authentication](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-npm-registry).

An existing approved credential may be reused only if its owner retains the
original and approves this native recipient. An Actions secret's name does
not reveal its value, scope or expiry; GitHub does not export that value.
The Actions job's temporary `GITHUB_TOKEN` is not a durable native credential.

After that owner approval, use the existing trusted operator environment for
the target cluster. It already provides `MEMQL_MASTER_KEY` for sealing and
`MEMQL_OPERATOR_KEY` for authentication; do not copy either into the browser,
a command argument or a repository. Prepare a private, permission-0600 file
outside the repository with only the `NPM_PACKAGES_READ_TOKEN` entry, and set
`PACKAGE_READ_ENV_FILE` to its path. From the reviewed MemQL checkout:

```bash
go run ./scripts/secrets seed --env-file="$PACKAGE_READ_ENV_FILE"
```

Other entries are skipped because this input contains no other values. The
row id is `secret-global-npm-packages-read-token`; a later seed of the same
name rotates that row through the existing mutation. Verify only name and
nonsecret metadata afterward. The seeder prints a short fingerprint, so keep
its output out of shared logs. Remove the temporary input through the
operator's secret-management workflow. Neither a pod environment variable
nor a partition secret substitutes for this pipeline's global-secret lookup.

The owner must separately allow the name for the pipeline or exact PR
qualification, and the intended step must declare it; see
[Pipeline secrets](pipelines.md#secrets). A successful seed does not prove a
registry download or native checks. Revoke the GitHub token when it is no
longer needed, accounting for other consumers if it was reused. Do not rely
on `globalSecret.active=false` as revocation: the current system-secret
resolver selects by name without filtering that flag. Removing a native
allowance prevents future handoff but cannot revoke an already handed-off
token; GitHub expiry or revocation does that.

The [registry regression](https://github.com/znasllc-io/memql/blob/main/component/envregistry/pipeline_package_secret_test.go)
checks optionality, boot requirements and default injection; the
[scanner regression](https://github.com/znasllc-io/memql/blob/main/cmd/envscan/scan/pipeline_package_secret_test.go)
keeps the external-name exemption exact. These tests do not establish live
provisioning or package access.

### Where the env file sits in the bootstrap chain

The bootstrap values (including `MEMQL_MASTER_KEY`) are seeded onto the
`memql-secrets` Secret by `make up` (`scripts/k3d/seed-secrets.sh`) and
reach the pods via `envFrom`, so every pod has the key in env from first
boot. The env file is only used by the concept-seeding step:

1. `go run ./scripts/secrets seed --env-file=<path>` reads it.
2. It encrypts each manifest-listed entry under the master key
   (resolved from the seeded `MEMQL_MASTER_KEY` env) and upserts the row
   into the right concept over gRPC against the running MemQL.

### Backing concept state up before a repave

There is no export command. `make down && make up` recreates the
database, so anything written directly with `setGlobalSecret` /
`setGlobalVariable` and never added to your env file is gone. Keep the
env file as the record: seed from it, and add to it anything you want to
survive a repave.

### Master-key resolution order (in process)

`component/secret/encryption.go` reads `MEMQL_MASTER_KEY` from the OS
env at first encrypt/decrypt call. There is no fallback. If absent
when an encrypted secret is accessed, the process logs a fatal error.
The seeded k8s Secret puts the key into the env before the pod's gRPC
server starts. Inside the pod, the value is just an env var.

For non-dev installs, set `MEMQL_MASTER_KEY` as a key on the
installation's Kubernetes Secret (`memql-secrets`). The yaml is never
deployed.

---

## How the cluster wires (peer discovery)

In cluster mode (multiple node-typed binaries), each non-BFF node
needs to know how to reach BFF, and BFF needs to know how to reach
each worker:

- `MEMQL_PARENT_ADDRESS` -- set on every worker (agent, planner,
  workbench). Tells the worker to dial BFF for outbound event
  forwarding.
- `MEMQL_WORKER_PEERS` -- set on every node that dials peers: BFF, and
  planner for its agent-only narrowing, and agent for its
  workbench-only narrowing under `MEMQL_WORKBENCH_REMOTE=1`. Comma-
  separated `type=address` list. First-boot seed only; once peers
  register themselves into `v1:cluster:node` (a global concept),
  DB-based discovery takes over. An entry whose type is not dialable
  (`agent`, `identity`, `planner`, `workbench`)
  or is otherwise unparseable is ignored, and the node logs a WARN
  naming the entry -- so a typo in the seed list is visible in the boot
  log rather than presenting as a peer that never appears (memql#3450).
- `MEMQL_WORKBENCH_REMOTE` -- set on the agent to require that workbench
  tool calls run on a workbench node. It is an **assertion**, not a
  preference: with it set and no reachable workbench peer, a workbench
  call is REFUSED (`no_workbench_peer`) rather than run on the agent's
  own disk (memql#3506). Silently degrading is what hid memql#3450 for
  its whole life.
- `MEMQL_WORKBENCH_LOCAL_FALLBACK` -- the explicit opt-in that restores
  the old degrade-to-local behaviour for an unreachable workbench. Off by
  default, which is the whole safety property: a fallback reachable by
  the *absence* of configuration fires exactly when nobody meant it to.
  See [workbench-runbook.md](workbench-runbook.md).

Both are bootstrap envelope vars -- they have to be in the env
before the gRPC server starts.

`deploy/k8s/overlays/local` (over `deploy/k8s/base`) has full worked
examples -- the engine mesh (utcp + agent + planner + workbench),
identity, and the local infra
(Postgres + Azurite). The product `bff` head and SPA live in the
downstream product pack's overlay, not here.

---

## Adding a new entry: decision tree

```
Is the value sensitive?
├── Yes → secret
│   ├── Tenant-overridable (BYOK)? → v1:platform:partitionSecret (default), with v1:platform:globalSecret as the global default
│   └── Instance-only?              → v1:platform:globalSecret only
└── No → variable
    ├── Tenant-overridable?          → v1:platform:partitionVariable (default), with v1:platform:globalVariable as the global default
    └── Instance-only?              → v1:platform:globalVariable only
```

If the value has to be available *before* MemQL connects to its
database (i.e. it controls how MemQL connects), it's a bootstrap
envelope var, not a concept entry. There's a strong bias against
adding new entries to the bootstrap envelope -- it requires a
deploy-config change every time it rotates.

### Adding a global secret

1. Append a row to `scripts/secrets/manifest.yaml` under `secrets:`.
2. Put `YOUR_NAME=<value>` in the env file you seed from.
3. `go run ./scripts/secrets seed --env-file <path>`.
4. Reference it from a provider/integration via `env("YOUR_NAME")` in
   `.memql` or `os.Getenv("YOUR_NAME")` in Go (the resolver chain
   works for both).

### Adding a global variable

1. Append a row to `scripts/secrets/manifest.yaml` under `variables:`
   and seed it the same way, *or* write the row directly with the
   `setGlobalVariable(name: "YOUR_NAME", value: "...")` mutation, as a
   cluster owner.
2. The DSL resolver returns it from `resolveVariable("YOUR_NAME")` or
   the same `env()` chain in provider auth.

### Adding a per-tenant (partition-scoped) entry

Call `setPartitionSecret` / `setPartitionVariable` directly, as a cluster
owner. The seeder writes global rows only -- the manifest carries no
partition-scoped entries -- and the partition dimension itself is
being retired (#56), so treat these two concepts as legacy surface
rather than the place to put new config.

---

## Reference: file paths

| File                                                                          | What it tells you                                                              |
|-------------------------------------------------------------------------------|--------------------------------------------------------------------------------|
| [`scripts/secrets/manifest.yaml`](../../../scripts/secrets/manifest.yaml)        | Authoritative list of dev-bootstrap secrets + variables.                       |
| [`scripts/secrets/main.go`](../../../scripts/secrets/main.go)                    | The concept-seeding CLI: `seed --env-file <path>` and `health`. Nothing wraps it in a make target. |
| [`scripts/k3d/seed-secrets.sh`](../../../scripts/k3d/seed-secrets.sh)            | Seeds the bootstrap envelope into k8s Secrets (run by `make up` / `make secrets`). |
| `dsl/platform/concepts.memql`                                                 | Schemas for global + partition-scoped secrets and variables.                   |
| `component/secret/encryption.go`                                              | NaCl secretbox + `MEMQL_MASTER_KEY` resolution.                                |
| `component/memql/ai_providers.go` (`resolveAuthPlaceholders`)                 | Provider-auth resolver (the env() / placeholder chain).                        |
| `component/memql/sense/builtins.go`                                           | DSL surface (`resolveSecret`, `resolveVariable`).                              |
| `component/config/config.go`                                                  | One-stop list of bootstrap env-var reads.                                      |
| `component/database/database.go`                                              | Database-tier env reads (DSN + tuning).                                        |
| `component/identity/config.go`                                                | Identity service env reads (the binary itself).                                |
| `component/identity/verifier/config.go`                                       | Per-node verifier env reads (bff/agent/planner/workbench/utcp).                 |
| `component/node/identity.go`                                                  | Node-identity env reads.                                                       |
| `component/server/memqlws/env.go`                                             | WebSocket tuning env reads.                                                    |
| [`deploy/k8s/overlays/local`](../../../deploy/k8s/overlays/local)               | Worked example of every required bootstrap env var for the local cluster.       |

---

## Operational notes

### Rotating a secret

Put the new value in your env file under the same name and re-seed:

```bash
# Requires MEMQL_MASTER_KEY. For a cloud install, point the same command
# at that cluster by setting MEMQL_GRPC_ENDPOINT in the calling shell.
go run ./scripts/secrets seed --env-file .env
```

A single row can also be written directly with the `setGlobalSecret`
mutation, which is what the seeder itself calls.

The old row is soft-deleted (`active=false`); `lastUsedAt` /
`rotatedAt` get stamped on the new row. The next decrypt picks the
new value; nothing else has to restart.

#### The one exception: the campaign unsubscribe signing key

`MEMQL_CAMPAIGNS_UNSUBSCRIBE_SECRET` does not rotate like the keys above,
because what it signs lives **outside** the cluster: an RFC 8058 unsubscribe
link sits in the recipient's mailbox for as long as they keep the message.
Replacing the value on its own invalidates every such link ever sent, which is
a compliance failure rather than a degraded feature.

It is therefore a **two-variable** rotation (memql#3458). Set
`MEMQL_CAMPAIGNS_UNSUBSCRIBE_SECRET_PREVIOUS` to the outgoing value in the same
change, and then leave it set — it is a permanent second *reader* key, not a
migration window. An old link keeps working forever, until a **second**
rotation retires the key that signed it; the window is counted in rotations,
not days. The worker warns at boot if this deployment has already sent campaign
mail while holding only one key.

Full procedure and reasoning:
[campaign-sending.md](campaign-sending.md#rotating-the-unsubscribe-signing-key).

### Backing up state before a wipe

There is no export command, so the env file has to BE the backup. Before
any `make down && make up` (or `make up-refresh`), make sure every value
you care about is in the file you seed from -- a row written directly with
`setGlobalSecret` / `setGlobalVariable` and never added there does not
survive the repave.

> This section used to document an export subcommand that pulled every
> active row back out and merged it into a local yaml. It has never
> existed (memql#4405).

### "Why is my provider giving 'no value' errors?"

Check the resolver chain in order:

1. Is the row in `v1:platform:globalSecret` /
   `v1:platform:globalVariable`? Read it back through the
   `globalSecret` / `globalVariable` query, e.g. in DSL
   `globalVariable({name: "MEMQL_IDENTITY_BASE_URL"})`.
2. Does the running MemQL have `MEMQL_MASTER_KEY` set in env?
3. Is the master key the **same one** that encrypted the row? If
   you regenerated it, the existing rows are unreadable -- re-seed with
   `go run ./scripts/secrets seed --env-file <path>` to overwrite under
   the new key.

### Local override without touching the env file

`setGlobalSecret` / `setGlobalVariable`, called as a cluster owner, write
directly to the running MemQL without modifying the env file. Useful for
one-off experiments.
Note that the next `make down && make up` recreates the database, and a
re-seed replaces the value with whatever is in the env file -- so put it
there too if you want it to last.

---

## Migration history

The current shape is the result of an 8-phase env-var refactor
completed 2026-04-25. Decision summary:

- **Two concept trees** (`globalSecret` / `globalVariable` and
  `partitionSecret` / `partitionVariable`) so per-tenant BYOK overrides
  fall back cleanly to the platform default.
- **NaCl secretbox** (XSalsa20-Poly1305) over AES-GCM for the
  encrypted half because it has a smaller surface, no nonce-reuse
  pitfalls when keys aren't rotated, and the Go stdlib has no native
  AES-GCM with built-in random nonces.
- **OS-env fallback stays** because providers initialize eagerly at
  engine boot, before the seed step has populated concept storage.
  The fallback keeps the BFF alive through that bootstrap window. A
  lazy per-request resolver or a post-seed engine-reload hook would
  let us retire it.

## What is set up, and what is not

An entry declared here is a slot something can fill. Whether a slot is
actually filled -- per module, per node and cluster-wide -- is
[configuration readiness](configuration-readiness.md): what the marks on an
app's Settings entry mean, why two replicas can disagree mid-rollout, why
"not reported" is a different answer from "not set up", and the `modules:`
block that declares it.

### Operational record retention

The cron-leader job `workJournalRetentionSweep` runs nightly at 03:40 UTC. It
archives complete historical versions, verifies the uploaded bytes, then removes
only the archived versions in bounded transactions. Failed verification preserves
the records. Active parent work, goals and user-owned runs remain protected; a
finished pipeline's runs, and its goal once no run of it remains, are the one
exception, on their own window.

These windows govern whole records. The superseded versions of a pipeline run
row expire much sooner, after one day, through the run concept's own
[declared retention](../language/memql.md#version-retention): the driver rewrites
the row on a heartbeat and after every step, and only its newest version is ever
read.

| Variable | Default | Records |
| --- | --- | --- |
| `MEMQL_WORK_SYSTEM_RUN_RETENTION_DAYS` | `30` | Terminal, unowned, goalless runs the scheduler fired on a schedule or on an event, their steps and closed approvals |
| `MEMQL_PIPELINES_RUN_RETENTION_DAYS` | `30` | Finished pipeline runs and their work journals, steps and closed approvals, then the pipeline's goal once no run remains. Native artifact receipts keep their authorizing journals until byte and Library cleanup completes, a step log still waiting in the legacy log enrollment list keeps its run's journals until it is enrolled or refused, and a live release candidate keeps every run it names, the runs it reused a step from and every attempt of its release. Generated files use [separate retention](pipelines-substrate.md#retention) |
| `MEMQL_WORKER_INVOCATION_RETENTION_DAYS` | `90` | Completed worker invocation history; also when the daily soft delete hides a row |
| `MEMQL_WORKER_INVOCATION_DELETED_RETENTION_DAYS` | `1` | Soft-deleted worker invocations of any outcome, counted from the soft delete |
| `MEMQL_SAFETY_CLASSIFICATION_RETENTION_DAYS` | `90` | Safety classification evidence |
| `MEMQL_SAFETY_OUTPUT_SCREENING_RETENTION_DAYS` | `90` | Safety output-screening evidence |
| `MEMQL_IDENTITY_AUDIT_LOG_RETENTION_DAYS` | `365` | Identity audit evidence |
| `MEMQL_WORK_MODELCALL_RETENTION_DAYS` | `90` | Model-call detail; the run retains its summary |
| `MEMQL_WORK_OBSERVATION_RETENTION_DAYS` | `180` | Observation detail; the run retains its summary |

Ages use the latest stored version. A worker invocation's soft delete is such a
version, so a soft-deleted invocation has its own window, counted from the soft
delete: a row hidden at 90 days is archived and deleted a day later, not 90 days
later. Runs with retained model-call or
observation detail, pending approvals, recent children, or a child that is not
the run's own -- an owned child of a system run, another person's child of a
pipeline's run -- stay until those constraints clear. A batch whose versions
exceed one archive object is split; a single record too large for one object is
kept whole and named in the sweep's result. An explicit environment setting
overrides a stored global variable; every window above except the two
journal-detail windows honors an existing global setting, including the legacy
`WORKER_INVOCATION_RETENTION_DAYS` global variable. Invalid/nonpositive values
use the documented defaults.

The sweep reads each window's records one UTC day at a time, oldest first, and
spends at most four minutes, shared among the policies; a backlog older than
that is retired over several nights, and the sweep's result marks the policies
that ran out of their share with `budgetExhausted`.

`MEMQL_WORK_ARCHIVE_CONTAINER` defaults to `MEMQL_AZURE_BLOB_CONTAINER`.
Archives use `retention/<UTC-day>/<sha256>.ndjson.gz`, with the original node
identity, timestamps, schema, metadata, provenance and payload. Archive lifecycle
is managed separately from database retention. No default age-based deletion
applies to other concepts, including catalogs, user files, goals other than a
pipeline's, and customer records. Generated pipeline files have the separate
storage-fenced policy described in [Pipeline retention](pipelines-substrate.md#retention).
