---
title: Access Model
audience: public
status: stable
area: operate
sinceVersion: 0.9.0
owner: znas
---

# Access Model

> **Status (#56 complete):** the per-partition ACL layer is **gone**,
> not deprecated. Authentication + identity are unchanged;
> authorization is enforced **per row** -- see
> [per-row-authz-audit.md](per-row-authz-audit.md) for the four
> buckets (owned / granted / admin / public) and how each domain
> classifies its constructs.
>
> Measured in this checkout rather than asserted (memql#3305):
> `v1:identity:partitionAccess` does not exist in
> `dsl/identity/concepts.memql`; `"MemoryNodes"` has **no `partition`
> column** and its primary key is `(id, "createdAt")`; and
> `component/grpc/memql.proto` carries `reserved "partition"` in two
> messages plus `reserved "partitions"`. There is no envelope
> dimension under the DSL any more, so the per-row check is not
> defense in depth -- it is the only gate.
>
> What survives under the "partition" name is
> `v1:platform:partitionSecret` / `partitionVariable` in
> `dsl/platform/concepts.memql`. Those are **config storage** and
> derive nobody's visibility.

MemQL's authorization has three layers: **authentication** (who are
you), **identity** (which credential you're using), and
**authorization** (per-row checks inside the DSL: ownership /
grants / admin / public). This document describes the data model and
the enforcement points after the cluster's cutover to the in-house
identity service (`component/identity`).

For the registration / first-login flow see
[user-provisioning.md](user-provisioning.md). For the operator-side
narrative (env vars, deployment, key rotation) see
[identity-service.md](identity-service.md).

## Concept model

Identity concepts are cluster-wide: one row set, the same from every
caller's view. There is no scope annotation and no wire-level
selector that hides them -- `@scope("global")` / `@scope("partition")`
were retired with the rest of partitioning in #56, and authoring one
today is a load error (`dsl/_reference/_concept.memql` §5). What
limits who may *read* a given row is the per-row check described
under [Enforcement](#enforcement), nothing above it.

### `v1:identity:user`

The person. One record per human (or synthetic principal). Dedup key
is `primaryEmail`.

Key fields:

- `displayName`, `primaryEmail`
- `role` -- cluster-wide role: `owner` / `admin` / `developer` / `writer` / `reader`
- `internal` -- true when registration matched
  `MEMQL_IDENTITY_INTERNAL_DOMAINS`
- `preferences` -- theme, language, notifications, archive
  retention, and product-specific control settings
- `active`, `suspendedAt`, `suspendedReason`, `lastSeenAt`
- `legalAcceptance[]` -- append-only history of the Terms of Service and
  Privacy Notice versions the person accepted, written at sign-in
  ([legal-pages.md](legal-pages.md))
- `deletionScheduledAt` -- soft-delete request timestamp; honored by
  the `accountDeletionSweep` cron after the configured cooldown

### `v1:identity:identity`

A credential set owned by a user. One user can have many identities:

- A magic-link verified email (`identityType: "magic_link"`) -- the
  primary path, produced by the identity service's magic-link flow
- An OAuth token for an external app (`identityType: "oauth"`) --
  used by agents acting through user-owned external connections
- A Personal Access Token (`identityType: "api_key"`) -- CLI clients
  authenticate with `mql_pat_<...>`
- A service account (`identityType: "service_account"`) -- reserved
- A worker token (`identityType: "worker_token"`) -- used by
  Cockpit worker processes (`memql worker run`); admitted only on
  `WorkerService.Stream`

Key fields:

- `userId` -- owner (links to `v1:identity:user`)
- `identityType` -- the credential family
- `credentials` -- shape depends on identityType (see the concept
  file for the variant block)
- `usableByAgents` -- whether `v1:identity:delegation` can borrow
  this identity for agent work
- `active`, `lastUsedAt`

### `v1:identity:authSession`

One row per **sign-in**. Whichever flow signs a person in creates the row, and a
refresh keeps it: the new access token is a different token of the same
session. Every access token carries the row's id as its `sid` claim, and that
id is how a session is found on every authenticated request (see
[Session revocation](#session-revocation)).

Key fields: `userId`, `subject`, `tokenHash`, `expiresAt`,
`firstAuthenticatedAt`, `lastRefreshedAt`, `refreshTokenHash`,
`previousRefreshTokenHash`, `previousRotatedAt`, `revokedAt`.

`tokenHash` is the hash of the session's **first** access token. It is written
at sign-in and a refresh never rewrites it, so it identifies the session for
that one token and for no later one. Nothing checks revocation by it. Its one
reader is `POST /auth/logout`, which finds the session behind the first-party
cookie stamped at sign-in.

`previousRefreshTokenHash` + `previousRotatedAt` carry a 30-second
grace window for the IMMEDIATELY-PREVIOUS refresh-token hash. The
rotator accepts the previous hash inside that window, which fixes
the "client hard-refreshed mid-rotation" race where the server
already rotated the cookie but the browser aborted the response
before consuming the `Set-Cookie` header. Past the window the
previous hash is treated as stale. See
`component/identity/refresh/rotate.go`.

### `v1:identity:delegation`

Orthogonal. Grants an agent the right to act through a user's
identity for a bounded role / scope / lifetime. Also global-scoped.

### `v1:identity:invitation`

Token-hashed invitation credential for admin-issued user
invitations.

## The role catalog

**A role is a row, and the rows are the truth** (epic memql#5166). There is
no enum: `v1:identity:user.role` carries a SLUG naming a `v1:rbac:role`
row, and a cluster authors its own roles from the permissions that exist.

Five ship, seeded in `dsl/rbac/seeds.memql`:

| Role      | Slug        | Rank | Meaning                                                                  |
|-----------|-------------|-----:|--------------------------------------------------------------------------|
| Owner     | `owner`     |  400 | The cluster operator. The only role `auth.IsClusterOwner()` accepts.      |
| Developer | `developer` |  300 | Engineering power: authoring, inline DSL, deploy / cut-version. May ADMIT people (invitations, enrolment links) and read the user list; may not manage the accounts that result. |
| Admin     | `admin`     |  200 | User + cluster management. Not the same as owner -- see below.            |
| Member    | `user`      |  100 | Regular data producer. A user row spells this rung `writer`, which the role's `aliases` field records. |
| Viewer    | `viewer`    |   50 | Regular data consumer. Spelled `reader` on a user row.                    |

**Developer OUTRANKS admin, and the ranks are spaced deliberately.** The two
hold different powers rather than more and less of one, and the gaps exist so a
cluster can slot a role of its own between two rungs it already has -- a
"Support Lead" at 150, above Member and below Admin.

**Two vocabularies, one ladder.** The catalog seeds
`owner/developer/admin/user/viewer`; a user row carries
`owner/admin/developer/writer/reader`. `writer` is an alias of `user` and
`reader` of `viewer`, recorded on the role row's `aliases` field -- as DATA, so
no consumer keeps a translation table. Every gate accepts either spelling.

There is **no second, per-partition role**. A user has exactly one role and it
is cluster-wide.

### Capabilities

A role holds `v1:rbac:capability` rows: one `(verb, resourceType)` grant each.
The five verbs -- `read`, `create`, `update`, `delete`, `execute` -- are uniform
across every resource, and the resource vocabulary is an OPEN string, so a
product layer introduces its own kinds without an engine change. `effect: deny`
overrides an `allow` for the same triple; no v1 path writes one.

The engine loads both concepts at boot into a runtime CATALOG
(`component/memql/rbac_catalog.go`), installs it into `component/auth`, and
reloads it on the two concepts' graph events -- which are broadcast, so a role
created on one replica is real on all of them. Every `auth.CapableFor` call
and every `Can*` adapter resolves through it.

**A grant to a person or a group overlays the role's answer** (epic
memql#5294, the app access grants record). `v1:rbac:grant` carries one
`allow` / `deny` over one `(verb, resourceType)` for a `user` or a `group`
subject -- never a role. `auth.CapableFor(ctx, subject, verb, resource)`
resolves it: the role catalog first, then the actor's active group grants
(deny wins if their groups disagree), then the actor's own grants -- most
specific wins across levels, deny wins within one. Grants are read per
request and memoised beside the account scope, never cached, so a grant
written on one replica is honoured everywhere at the next request.
`MaintenanceActor`, the seed materializer, an automation's system actor and
borrowed authority are `Unranked` and are not consulted: they resolve as the
catalog alone. There is no role-shaped `auth.Capable` any more.

**An unknown slug holds nothing and ranks 0.** That is the fail-closed rule and
it has one consequence worth knowing: a role DEACTIVATED while somebody holds it
leaves that person resolving to nothing, everywhere, until they are re-roled.
`roleDeactivate` refuses while any active user holds the role or any pending
invitation names it; the one path around that refusal is a cluster owner editing
the row directly under the write escape.

Before the rows are readable -- the identity node's gates run before the seed
is -- a compiled MIRROR in `component/auth/rbac_model.go` answers for the five
base roles. `TestSeedMatchesCompiledMirror` fails the build when the mirror and
the seeds disagree in either direction.

### Authoring a role

`roleCreate`, `roleUpdate` and `roleDeactivate` (`dsl/rbac/builtins.memql`,
executed by `integrations/rbac`). The guards, each refusing by its own code:

| Guard | Code |
|---|---|
| The caller holds `create` (or `update`) on `role` | `role_not_authorized` |
| The slug is claimed by no role and no alias, retired ones included | `role_slug_taken` |
| The rank is strictly below the caller's own | `role_rank_not_below_caller` |
| The rank equals no existing rung | `role_rank_taken` |
| Every grant is a pair the caller holds | `role_grant_not_held` |
| A predefined role refuses every change | `role_predefined_immutable` |
| A rank change leaves every holder below the caller | `role_held_above_caller` |
| A retirement finds no holder and no pending invitation | `role_held` |

`createRole` and `createCapability` are `@serverOnly`: the guarded builtins are
the only way in, and the seed materializer reaches them under internal origin.

### Assigning a role

`auth.MayAssignRole` is the ONE rule, called by `SetUserRole` and by invitation
issue. The caller must hold `update` on `principal` (an INVITATION needs
`create` on `admission` or on `principal` instead -- there is no principal yet,
and the create-versus-update split is what lets a role invite people
without being able to re-role them), must outrank the target's current rung, and
must outrank the new one. Every account has exactly one owner. Changing that
owner requires an explicit account ownership transfer, which retains the
previous owner as a developer. Role assignment and invitations cannot add an
owner or demote the current owner. Nobody may assign a peer. A role holding a principal verb the caller lacks is refused whatever the
ranks say -- a custom role may outrank admin and hold fewer principal verbs, so
rank alone would let it mint an admin. The developer role holds every principal
verb from 2026-11-25 and manages people ranked below it, never an owner.

## What the role actually decides

Since #56 there is no ACL layer between the caller and the row, so a
role matters only where something reads it. Three places do:

- **`auth.IsClusterOwner()` -- `Role == RoleOwner`, and nothing else.**
  This is the sole escape in the row-authz write guard
  (`rowAuthzWriteEscape`, `component/memql/rowauthz_write_guard.go`),
  alongside internal server origin. `admin` is deliberately **not** an
  escape there, and is not inferred from the read side or from the
  fact that admin sounds privileged.
- **`@requiresRank("<slug>")` on a construct** -- an actor-rank FLOOR,
  validated at load and enforced at execution.
- **`@requiresCapability("<verb>", "<resource>")` on a construct** -- the
  GRANT half, same lifecycle. Declared together, both must pass. Legal on
  queries, mutations, logic AND builtins (epic memql#5288): most of an app's
  actions are builtins, so the builtin executor asks the same question the
  mutation and logic entry points ask.

**Apps are resources too** (epic memql#5288, app access grants design D7). An
OS app is the resource `app:<appId>` and a named part of one is
`app:<appId>/<part>`, in the open `resourceType` field. Opening an app is
`read` on `app:<id>`; a part is `execute` on the part. A part EXISTS by being
seeded on at least one role in `dsl/rbac/seeds.memql`, which is also what the
load-time vocabulary check reads -- so `@requiresCapability("execute",
"app:deployables/publsh")` refuses boot naming the known parts. The `read
app:<id>` seeds were written to reproduce the MemQL OS registry's hand-written
role floors exactly, app by app and floored section by floored section; the
registry now NAMES those resources (`requires: "app:<id>"`) rather than
stating floors, and `TestOsRegistryRequiresMatchTheAppSeeds`
(`component/memql`) fails the build when a manifest names a resource no seed
declares or a seeded app resource has no manifest. Deployables is the first app to
carry parts (`sources`, `deploy`, `publish`, `retire`, `domains`, `preview`,
`store`, `access`, `health`, and the pipelines parts `connect`, `rerun`, `cancel`,
`channels`, `settings`), all seeded on owner and developer; the mapping from part to
construct is the table in the design record, and the pipelines builtins' in
[Pipelines](../pipelines.md#connecting-a-pipeline). `access` -- the acts on a
deployable's access codes -- is judged against the deployable's own organization,
as `preview` is ([Access codes](../site-access-codes.md)). Two pipelines SECTIONS are
reads rather than parts: `read app:deployables/runs` (the Runs tab, owner and
developer -- the runs it lists are read owner-scoped, so a role that cannot
connect a pipeline would only see it empty) and `read app:settings/pipelines`
(Settings -> Pipelines and the marker under the gear, the owner alone). An app grant opens the DOOR; row
authorization still decides the CONTENTS (D4): a developer holding the deploy
part deploys only a package they can read.

`store` -- attaching the Shopify store a storefront fronts -- was owner alone
until `v1:shopify:store` took a read floor at developer (Connect Shopify, D3).
With both, **a developer may bind any storefront they can write to any store on
the cluster**, and that reaches further than the storefronts they own.
`v1:platform:site` carries the account grant, and staff (developer and above)
are standing members of every account's group, so a developer can write every
account-tied site: every client storefront, live ones included, may be
re-pointed at any store. That is the same reach that already lets a developer
pause, archive or delete those sites, and it is accepted rather than
overlooked. What bounds the stores is who makes them: every store row is
registered by a cluster owner or by server code (D15), so the Storefront token
a binding exposes is always one an owner or Connect Shopify chose. The part
attaches; it does not register, change, pause or resume a store, which the row
tier keeps a cluster owner's.

An owner who wants one developer kept out writes a user `deny` on `execute
app:deployables/store`. It is honoured on every write that CHANGES which store
a binding names:

- the serving binding: `updateSiteStoreBinding`, a `createSite` that binds, and
  a raw `insert()` that re-points `binding`;
- the preview binding: `updateSitePreviewBinding`, and a raw `insert()` that
  re-points `previewBinding`.

On every one of those the named store must also be one the caller can read.
A write that leaves a binding where it was is not asked for the part. Clearing
one through a raw write names no store, so it is not asked for readability, but
the organization boundary (memql#5598) asks the store part at the site's
organization for any change of either binding, clearing included, so the deny
holds there too. The two named mutations ask for the part on every call,
clearing included.

**Settings carries one part only the owner role holds,
`app:settings/clusteraccount`** (owner decision 2026-11-22). `execute
app:settings/clusteraccount` has the cluster's own vendor account pay for a
person's model calls. That account bills the organization the cluster owner
connected and is not a pool for everybody, so the part is seeded on owner
alone, and the owner gives it to a person or a group. It is not a door to
anything: no section is behind it. The engine asks it for the person a call is
FOR, from their stored role, groups and grants, never from the stand-in role
that work continued on a person's behalf runs under
([who the cluster's account pays for](../api-keys.md#who-the-clusters-account-pays-for)).

**Settings carries one part that every predefined role holds,
`app:settings/apikeys`** (vendor accounts design, K4 as amended 2026-11-22).
`execute app:settings/apikeys` adds an API key and is seeded on owner,
developer, admin, user and viewer: model access is bring-your-own for
everybody, and an operator stops a person or a group from adding keys with a
deny of the part. There is no `read` beside it. **Settings > API keys** has no
floor of its own, so it opens for everybody who opens Settings and is what
makes Settings open for a user or a viewer at all. The part gates the act of
adding and nothing else. What a caller may
do to a key that exists is decided by the key's own row and not by the part:
its owner changes, lends and removes it, a cluster owner may check and remove
it and may not change or lend it, and a person it is lent to pays with it
holding no part at all. A key is added only in a person's own session, never
by a token, a delegation or a step of a run ([API keys](../api-keys.md)).

**The Modules pack switch is a grant plus a declaration** (Connect Shopify
design, D4). Reading the inventory is `read` on `app:cluster/modules`, seeded
on owner, developer and admin -- the same name the OS registry puts on the
section, so the engine and the shell read one rule. Flipping a pack is the
cluster owner's for any pack. Anyone else needs BOTH `execute` on
`app:cluster/modules` (seeded on owner and developer) AND a pack that declared
itself a storefront pack (`dsl.RegisterStorefrontPack`); every other pack stays
owner-only, and an admin holds no switch at all. `AuthorizeSetPackEnabled`
(`component/memql/module_registry.go`) is the one function that decides, and it
also answers each pack row's `mayFlip`, so the OS draws a switch only where the
write would be admitted.

The write itself runs in `component/memql`, not in the gRPC handler, because it
is stamped internal origin and `component/grpc` may never stamp it
(`call_origin_conformance_test.go`). `SetPackEnabled` calls the gate, returns on
its refusal, and only then passes the stamp inline to the one `setPackEnabled`
Execute, keeping the caller's actor so the row's provenance is the person
(`component/memql/pack_flip_internal_origin_test.go` asserts the ordering).
`v1:platform:packState` stays `@rowAuthz(clusterOwner)`, and a direct
`mutation setPackEnabled` below owner is refused either way: on a pack that has a
row by the write guard, and as a create -- a pack's first row, or a row under an
id that differs from its `packDomain` -- by the create floor
(`component/memql/create_rank_floor.go`). The audited, storefront-checked path is
the only way through for a developer.

**A rank is a floor and a capability is a grant, and a cluster can hold one
without the other.** "developer and above" is a statement about the ladder;
"holds `update` on `principal`" is a statement about what a role was given.
Reach for the floor when the admitted set is a contiguous top of the ladder, and
for the grant when what excludes somebody is a permission rather than a rung.

Both replaced the slug-comparing specs `requiresAdmin`, `requiresOwnerOrAdmin`
and `requiresDeveloperOrAbove`, which are deleted. Those compared the role
string against literals, so they could not see a custom role at all --
`role == "admin"` is false for a rank-250 role holding every principal verb --
and a misspelled spec name is a missing conjunct nothing notices, while a
misspelled slug or resource here refuses BOOT.

The consequence is worth stating plainly: **a role is not a boundary
the engine applies on your behalf.** Row visibility comes from the
concept's `@rowAuthz` tier where one is declared, and from the
construct's own filter where one is not. The two annotations gate WHO MAY CALL;
they never narrow which rows come back.

## Enforcement

### Token verification

Every node binary other than `identity` runs the per-node verifier
(`component/identity/verifier`). A person's token is accepted in two steps.
Both must pass before a request is given an identity.

#### 1. The token is genuine

1. Bearer token is extracted from `Authorization`.
2. **PAT path** (`mql_pat_<...>`): rejected on bff/agent/etc.
   PAT verification is the identity binary's responsibility; CLI
   clients hit the identity binary directly.
3. **JWT path**: parsed for the `kid` header, validated against the
   JWKS-cached EdDSA public key. The verifier checks signature, exp,
   `iss`, and `aud`. Unknown `kid` triggers a one-shot JWKS refresh
   to handle rotation overlap.

#### 2. The credential still stands

A signature says a token was minted by identity and has not expired. It cannot
say what has happened since: that the person signed out, that an operator
ended the session, that the person's role changed, or that the person was
deactivated. Those facts are in two rows, and the token names both. So for a
person's own session token the verifier then reads them, each by id
(`component/identity/verifier/standing.go`; the reads are in
`component/identity/session_standing.go`):

| Row | Read by | The token is refused when |
|---|---|---|
| The session, `v1:identity:authSession` | the token's `sid` | no row has that id, or the row carries `revokedAt` |
| The person, `v1:identity:user` | the token's `sub` | no active person has that id, or the token's `revocation_epoch` is below the row's `revocationEpoch` |

**The counter.** A token is a snapshot. It carries the role the person had when
it was minted and the value of `revocationEpoch` then. The store raises
`revocationEpoch` on any write that changes the person's role
(`component/memql/account_authority_store.go`); nothing else writes it. A
token minted before the change is therefore behind the row and is refused. A
refresh mints at the current value with the current role, so a role change
ends stale tokens and not the session.

**Where it runs.** Everywhere a person's token is accepted:

| Surface | When |
|---|---|
| `MemqlService.Stream` | when the stream opens |
| An open stream | at every in-stream token rotation, for the token being rotated in; and on a timer, every five minutes, for the token the stream runs on (see [Stream lifecycle](#stream-lifecycle)) |
| The bff's HTTP routes: the WebSocket upgrade, `POST /memql/query`, the Library's byte routes, the account export download | on every request the verifier accepts |
| The MCP endpoint | on every request |
| On the identity node: the `/me/*` handlers that need a signed-in person, the cards `/me/` and `/me/settings` draw from the caller's own row, the single sign-on fast path at `/authorize` and `/login`, and `POST /auth/badge/grant` | on every request; identity verifies its own tokens and asks the same question with the claims it verified |

**Which credentials.** Only a person's own session: a JWT of class `user`. The
machine classes (`service_account`, `app_session`, `node`), a badge grant, a
role-test token and a PAT have no session row and carry no counter. They pass
this step untouched and stay bounded by their own lifetimes and their own
checks, as before.

**What a failed check does.** Three outcomes, and the difference between the
first two is deliberate:

| The check finds | The caller gets | Why |
|---|---|---|
| The rows say no: session revoked, session unknown, person not active, token behind the counter | `Unauthenticated` on a stream, `401` over HTTP, with the reason (`session revoked`, `session not found`, `account not active`, `token revoked`) | A client answers this by refreshing. A refresh succeeds for a person whose role changed, who is back in seconds with the right role, and is refused for a revoked session or a deactivated person, who lands on sign-in |
| The rows could not be read | `Unavailable` on a stream, `503` with `Retry-After` over HTTP | It is never let through: that would make a revoked session usable whenever the database is slow. It is not `Unauthenticated` either: that tells a client its session is gone, and one slow minute would sign everybody out. A client retries `Unavailable` |
| A session no row holds | refused, as the first row | Every sign-in writes its row before the token leaves and nothing deletes one. A signed token with no row is a database restored behind live tokens, or a token that names no session; neither can be shown not to be revoked |

**It is wired once, and a node without it admits nobody.** The check is
installed on the verifier itself (`verifier.Verifier.SetStanding`, called by
`app.adoptVerifier`), and every surface above is handed that same verifier
and asks it. A verifier with no check installed refuses every person rather
than skipping the check. It used to be optional per surface: an interceptor
that compared the counter existed, as a variant no node installed, and the
session check was a separate middleware that the bff's two surfaces had and
the MCP endpoint and in-stream rotation did not.

**What it costs.** Two reads of one row each, both by id, on every verified
request and stream open, and for each open stream every five minutes. A read
by id is answered through `memql_latest_node` and plans no chunk of the
hypertable; `component/memql/latest_scan_point.go` records what such a read
was measured at. A bearer the verifier did not accept, and any bearer on a
path the verifier skips, costs no read.

#### 3. The claims are attached

The verified claims (`sub`, `email`, `name`, `role`, `internal`,
`sid`) are stamped onto the request context using
`auth.ContextWithClaims` + `auth.BuildTokenInfo`, exactly as the
legacy auth path did. The identity-issued JWT no longer carries a
`partitions` claim.

### A shopper is nobody, and reaches exactly what a pack declared

A **shopper** -- a member of the public on a hosted storefront -- has no user
row, no session, no bearer and no actor. Not even an anonymous one: the
anonymous tier (`@rowAuthz(public)`, epic memql#4541) publishes a whole
CONCEPT, and the rows a shopper writes are owned by the merchant so they can
be moderated. So reach is declared **per route** instead (epic memql#5532,
issue memql#5550).

A pack names, in Go at registration time, the forms a shopper may post and the
reads a shopper may make. Nothing it did not name is reachable, on that pack or
any other, at any setting. The routes are
`POST /_memql/forms/{pack}/{name}` and `GET /_memql/reads/{pack}/{name}` on a
deployable's **own origin**, and four things stand in front of them:

1. **`site.shopperForms`**, off by default and off on every row written before
   the field existed. A site that did not ask for a public endpoint does not
   have one, and asking for one gets a 404 rather than a 403 -- the absence is
   the answer. Switching it on an existing deployable, either way, asks the
   `publish` part (deployables.md, Runtime settings).
2. **A rate limit** per address per site, and a **size cap**, both refusing at
   the edge before the request reaches the bff.
3. **No front-door rule.** The bff route is classified
   `servedButNotExternallyRouted`, so nothing at `api.<domain>` reaches it and
   the edge is the only way in.
4. **The declaration itself**, which bounds what a reachable request may name.

**The write borrows the site owner's authority** (`auth.ContextWithUserActor`,
the campaigns pattern). The merchant owns what is written through their
storefront; the shopper's name and email are fields on the row, never an
identity, and are never verified. A cluster-owned site -- one with no owner --
is refused outright rather than run under a synthetic actor.

**The owner the edge names is self-checking.** The bff re-reads the site row
*under* that user, and `v1:platform:site` is composite-owner tier, so a user
who does not own the site reads zero rows. A forged owner refuses itself, with
no comparison written down to get wrong. The store is checked the same way: it
must be the site's own binding or its preview binding, so a stamp cannot aim a
row at somebody else's store.

**What this does NOT do:** it does not authenticate the shopper, and nothing
here should be read as doing so. A route that needs to know *which buyer* is
asking -- their own quotes, their own credit limit -- needs a verified Shopify
customer as a constrained principal, which is recorded as the answer for that
case and is not built. Anything reachable this way is reachable by anyone.

### The unauthenticated HTTP surface is declared, not inherited

The verifier middleware is installed with `server.PublicPaths()`, an
explicit allowlist (health probes, JWKS, auth endpoints, metrics, the
concept API). On a verifier-consuming node **public is opt-in**: a
route is unauthenticated only because someone put it on that list.

Two binaries install no HTTP auth middleware at all -- the `identity`
binary (it is the JWKS authority and must not verify against itself)
and any node running `MEMQL_IDENTITY_ENABLED=false`. On those,
`PublicPaths()` is never consulted, so without a further check "public"
would become the default with no opt-out. That is how
`POST /automations/{name}/trigger` and `POST /automations/resume`
became unauthenticated on identity (memql#2937, memql#2908).

Every route such a binary serves through a path the check can see (the
"Scope" paragraph below states exactly which those are) must therefore be
accounted for by one of two declarations, and `createHTTPServer`
**refuses to boot** when one is in neither:

| declaration | meaning |
|---|---|
| `server.PublicPaths()` | genuinely public on every node |
| `server.HandlerAuthorizedPaths()` | not public, but authorizes inside the handler and fails closed with no credentials, so it is safe where no middleware runs ahead of it |

A **third** declaration exists, and it answers a different question from
those two (memql#3062):

| declaration | meaning |
|---|---|
| `server.SelfAuthenticatedPaths()` | reachable **without a MemQL credential on a node that DOES install the verifier**, because the route authenticates itself with a credential that is not a MemQL identity |

The first two cannot express a third-party webhook. `PublicPaths()`
would work, but it is matched with an open **prefix** walk, so listing
`/inbound/` there would exempt anything mounted beneath it later -- and
it would declare the route *unauthenticated* rather than
*differently-authenticated*. `HandlerAuthorizedPaths()` is consulted
**only** on a binary with no verifier, so on the bff -- which installs
one -- it never runs, and a webhook carrying a vendor HMAC instead of a
MemQL bearer is rejected before the handler's allowlist and signature
check ever execute.

Membership in the third tier means **the bearer middleware steps
aside**, not that the route is unauthenticated. Three properties keep
that narrow:

- **Matching is bounded to one path segment.** `/inbound/shopify`
  matches `/inbound/`; `/inbound/shopify/anything` does not, and neither
  does `/inbound/` alone. A route mounted deeper later cannot inherit
  the exemption, so granting one stays an explicit act.
- **An exempted path is one the mux will actually route to the exempting
  handler.** Where the middleware's view of the request and the mux's can
  differ, the request is not exempted: an encoded separator in the mount
  segment (`/inbound%2Fx`), and any spelling normalization would rewrite
  before matching -- a trailing slash (`/inbound/shopify/`), or trailing
  whitespace (`/inbound/shopify/%20`, `/inbound/shopify%20`). None of
  these is a path `POST /inbound/{source}` matches, so each would hand an
  exemption to whatever answers a request the self-authenticating handler
  never sees. Today nothing does -- but that is a property of the current
  route table rather than of the matcher, which is why the refusal is on
  the general property ("the path arrived already normalized") rather
  than on the trailing slash alone (memql#3128).
- **The route must independently fail closed.** A self-authenticated
  route must ALSO be declared in `HandlerAuthorizedPaths()`, which is
  what certifies that property, and
  `server.AssertSelfAuthenticatedRoutesFailClosed()` **refuses to boot**
  -- on *every* binary -- when the two lists disagree. That check runs
  regardless of whether a verifier is installed, because the hole it
  guards opens on the nodes where one *is*.

`POST /inbound/{source}` is the only member today. It fails closed twice
with no credentials: an unlisted source is `404` (the allowlist is empty
unless an operator populates it) and a listed one without a matching
HMAC signature is `401`.

One qualification, because the tier's whole justification rests on this
sentence. That holds for every source configured with a signature
scheme. A source configured `MEMQL_INBOUND_SOURCE_<X>_SIGNATURE_SCHEME=none`
is a **listed** source that accepts an unsigned request and stages the
row — `verify()` returns "unverified, no error" for that scheme, so the
handler proceeds and the staged row carries `signatureVerified=false`.
It is a deliberate per-source opt-in: the receiver fatals at boot if the
scheme is unset, and logs `source accepts UNVERIFIED requests` when it
is `none`. So it is loud rather than silent — but the fail-closed
property is **operator-configuration-dependent, not a property of the
code**, and the boot check certifies the declaration, not the
configuration.

The automations routes sit in the second list, justified by the
owner-or-admin checks added in memql#2938. They are deliberately **not**
in `PublicPaths()`: that list is consulted on every verifier-consuming
node, so listing them there would make them unauthenticated everywhere.

`/memql/ws` is also declared there, on narrower grounds: the upgrade
itself performs no auth check, but on a verifier-less binary it tunnels
to a gRPC chain of `OperatorAware(RejectAll)`, so it fails closed at the
next hop rather than in the handler.

Identity's own discovery documents -- `/.well-known/memql-config.json`
and `/.well-known/oauth-authorization-server` -- are declared in
`PublicPaths()` via `server.IdentityDiscoveryPaths()`. They reach the mux
through `Service.RegisterRoutes`, which the assertion does not see, so a
test reads their registration out of the source and fails if either stops
being declared.

**Scope differs between the two binaries, deliberately.** The identity
binary asserts the contract routes plus everything app code mounts
through `a.handleRoute` (7 paths today). Routes mounted by middleware
ahead of the mux, or registered via an aliased copy of it, are not yet
covered -- see memql#3004. A node running
`MEMQL_IDENTITY_ENABLED=false` asserts the contract routes only -- and
**not** because the other routes are safe on that node. They are not.
That mode disables authentication outright, and the details matter if you
are tempted to rely on it: "everything is the cluster owner" is true of
gRPC and not of HTTP (the local-dev admit path is a *stream*
interceptor); the Library's byte routes return 401 on the missing actor;
and the gateway middleware sits *ahead* of the mux and admits
`POST /memql/query` as the synthetic cluster owner. That is the toggle's
documented meaning, which is why it is loudly warned and must never be
set in staging or production.

The scope is a floor rather than a full check because a per-route "safe
unauthenticated" declaration would assert something false by construction
in a mode where nothing is authenticated. The identity binary gets the
wider scope because there the declarations mean something: that node
serves an unauthenticated HTTP surface **in production**.

**Being declared is not enough on its own -- it has to be declared in
time.** `createHTTPServer` reads the registered set once, and later build
phases still run after it, so a route mounted afterwards would be served
having never been checked. The set is sealed when it is asserted, and
registering after that point is fatal.

This authenticates nothing new. It makes leaving a route unauthenticated
an explicit, reviewable act rather than an omission. Registering a route
directly on the mux instead of through `a.handleRoute` fails an AST gate;
adding one to the contract without classifying it fails the
`ContractRoutes()` drift check; registering one too late fails the seal;
and either way the boot assertion is the backstop.

One thing the machinery deliberately does **not** do: stop you choosing
the wrong list. Putting a new route in `PublicPaths()` makes it
unauthenticated on every verifier-consuming node, and nothing fails,
because that is a legitimate classification -- it is how the health
probes and the JWKS feed are declared. The boot error names both lists
and states the test for each; picking between them is a review decision,
not a mechanical one. `HandlerAuthorizedPaths()` entries are guarded
against appearing in `PublicPaths()` as well, since for those two routes
the answer is already known.

See `component/server/unauthenticated_surface.go` and
`app/mux_registration_test.go` (memql#2939).

### Stream lifecycle

1. gRPC stream opens. The verifier validates the JWT, checks that the
   credential still stands (above), and attaches claims to the stream context.
2. First message reaches `handleMessage`. The access middleware
   calls `ensureAccess(ctx)` (`component/grpc/server.go`), which
   resolves the actor through `IdentityResolver.LoadFromClaims`
   (`component/auth/identity_resolver.go`):
   - `sub` must already be a canonical `v1:identity:user:<...>` id;
     every identity-service-issued JWT carries one, and anything else
     is rejected with `ErrUserNotProvisioned`.
   - It then runs **`userByIdSystem(userId)`** for the row that supplies
     Role and email. That query is `@serverOnly`, and it is the call
     that makes caller-scoping circular (#2800) -- the read that builds
     the actor cannot itself be filtered on the actor.
   The resolved `AccessContext` is cached on the stream.

   Note the query name. **`userById` is a different query**, gated by
   `@requiresCapability("read", "principal")`, and it is NOT the bootstrap. Naming it here
   was wrong for long enough that it spread to five other places -- two
   documents and three code comments (memql#2984); a reader who follows the citation to an
   owner-or-admin-gated query concludes the circularity constraint is
   imaginary.
3. **While the stream is open, its credential keeps being checked**
   (`component/grpc/stream_standing.go`). A stream stays open for as long as
   the client stays connected, and the role it acts with was resolved once, in
   step 2. So:
   - Every five minutes the stream re-checks the credential it currently runs
     on, by the same decision as stream open. The first check lands at a
     random point inside the first five minutes, so streams that a deploy
     reconnects together do not all read at the same instant afterwards.
   - A client swaps its token on a live stream with `RotateAuthMsg`. The token
     being rotated in is verified and checked exactly as at stream open, and
     becomes the credential the timer asks about. A refused rotation leaves
     the stream on the credential it had, and that one is then re-checked at
     once.
4. **The server ends a stream whose credential no longer stands**, with the
   same `Unauthenticated` status a new stream would get. The client refreshes
   and dials again; the new stream resolves the person's role from the row, so
   this is also how a role change reaches a stream that was already open.
   When the rows cannot be read, the stream is not ended on the first failure:
   it was checked at most five minutes ago, and ending every open stream
   because one read failed would turn a slow database into every client
   redialing at once. The check is retried after 30 seconds, and after three
   failures in a row the stream ends as `Unavailable`.

There is no further per-message envelope check after that. #56 removed the
per-partition ACL this step used to run (`CheckPartition` against the
caller's ACL, and a `listPartitions` post-filter trimming the response) --
the `partition` wire field is `reserved` in `component/grpc/memql.proto` and
nothing derives scope from it any more. What decides whether a given
message may read or write a given row from here is the per-row check
described in [per-row-authz-audit.md](per-row-authz-audit.md): the query or
mutation the message executes carries its own `owned` / `granted` / `admin`
/ `public` gate, evaluated against the `AccessContext` this step resolved.
There is no separate envelope-level gate above that to describe.

### Session revocation

A session is revoked by stamping `revokedAt` on its row
(`revokeAuthSession`). It is written when a person signs out
(`POST /auth/logout`, or the stream's `RevokeCurrentSessionMsg`), when a
person ends one or all of their sessions (`/me/devices`, or the stream's
`RevokeSessionMsg` and `RevokeAllSessionsMsg`), and by the refresh rotator
when a retired refresh token is replayed (`reuse_detected`).

From that write on, every node refuses **every token of the session**, because
the check reads the row by the token's `sid` and every token of a session
carries the same one
([Token verification, step 2](#2-the-credential-still-stands)):

| Where the token is presented | When the revocation takes effect |
|---|---|
| A new stream, on any node | at once |
| An HTTP request to the bff or the MCP endpoint | at once |
| An in-stream rotation onto a token of the session | at once; the stream is then ended if it runs on that session too |
| A stream that is already open, on any node | at its next check: five minutes at most |
| The stream the revocation was sent on | at once, after the reply |
| `POST /auth/refresh` and the refresh grant | at once (`session_revoked`) |

**Across nodes.** A session is revoked through one node and the request that
must be refused arrives at another. Nothing carries the change between them:
the row is the only state they share, so each node reads it, and both reads
ask for a fresh answer that the node's result cache can neither serve nor
fill. `app/session_standing_replicas_db_test.go` runs two full nodes over one
database and revokes through one while a client holds a stream on the other.

**Why by id, and what it replaced.** The check used to hash the bearer and look
the row up by `tokenHash`. The row holds the hash of the session's first
access token only, so every token a refresh minted matched no row, and a miss
was let through. Revoking a session therefore stopped its first token and no
later one; a client that had refreshed once kept working until its token
expired, and a stream that was already open kept working for as long as it
stayed connected. `sid` is the row's id and is in every token. It is written
bare in a session's first token and as the row reads back (canonical) in every
refreshed one; both resolve, and code that compares two session ids compares
their short ids.

**A path the verifier skips is not checked.** The reads are made for a bearer
the verifier accepted, so a bearer the verifier refused costs no session
read, and neither does any bearer on a public or self-authenticated path: its
handler does not read the bearer, and a revoked one is served there like
anyone else. The gateway is the exception that still holds: it claims any
`POST` ending in `/memql/query`, so `POST /healthz/memql/query` skips the
verifier and still forwards the bearer to the stream, and the check at stream
open refuses it there.

#### What each change does to somebody who is signed in

| The change | Their open streams | Their next request or stream | Their next refresh |
|---|---|---|---|
| Their session is revoked | end within five minutes | refused, `session revoked` | refused; they sign in again |
| Their role changes | end within five minutes; the client reconnects | refused once, `token revoked`; the client refreshes | succeeds, with the new role |
| They are deactivated (suspended) | end within five minutes | refused, `account not active` | refused, and recorded on their sign-in activity as `person_inactive` |
| The suspension is lifted | n/a | a token they still hold works again for what is left of its life | succeeds, for a client that still holds its refresh token; a browser that tried to refresh while suspended had its cookie cleared and signs in again |

Deactivating a person does not revoke their sessions. Nothing refreshes and
every token is refused while they are inactive, and whether a suspension
should also end the person's sessions is the operator's decision to make where
they suspend.

#### What it does not cover

- **Credentials with no session.** A service-account token, an app-session
  token and a badge grant already issued are not revocable; they end at their
  own expiry. A badge grant is *minted* only for a terminal whose session
  stands.
- **The five minutes.** A stream that is already open on a session that has
  just been revoked keeps working until its next check, except the stream the
  revocation was sent on. A stream whose check cannot be made keeps running
  for at most one more interval plus three 30-second retries.
- **The clock.** An open stream is not ended because its token has expired or
  because its session has passed its idle or absolute limit. Those are
  enforced where a token is minted (the refresh) and where one is presented (a
  new stream, an HTTP request, an in-stream rotation). A stream that simply
  stays connected is ended by a revocation, a change of role or a
  deactivation, and by nothing else.
- **Sign-in itself.** Whether a deactivated person can start a NEW session is
  decided by each sign-in route, not by this check. A session they did start
  is refused at its first request.
- **Three routes on the identity node.** The device approval page
  (`/device`), worker pairing codes (`POST /pair/codes`) and passkey
  registration by bearer (`POST /auth/webauthn/register/*`) verify a token's
  signature and do not ask whether its session still stands. Each turns a
  token into something that outlives it, so a revoked session's token can
  still use them until it expires.

#### Regression tests

| What it holds | Where |
|---|---|
| The decision, the two answers a failed check maps to, and that a verifier with no check refuses every person | `component/identity/verifier/standing_test.go` |
| The two reads over a real database: either spelling of the id, and a write on one replica read by another | `component/identity/session_standing_db_test.go` |
| A node's own HTTP middleware and stream chain: every token of a revoked session, every way of carrying a bearer, a role change, a deactivation, the gateway on a public prefix | `app/identity_http_middleware_db_test.go` |
| Two full nodes: a change through one ends a live stream on the other | `app/session_standing_replicas_db_test.go` |
| In-stream rotation, the timer, and the stream loop that can end a stream | `component/grpc/stream_standing_test.go` |
| The three sign-out messages, end to end | `component/grpc/revoke_handlers_db_test.go` |
| The MCP endpoint | `component/mcp/http_standing_test.go` |
| Identity's own pages and badge grants | `component/identity/web/session_standing_test.go`, `component/identity/http/badge_grant_test.go` |
| A live cluster (not run in CI; needs a throwaway session) | `test/clustere2e/session_revocation_test.go` |

#### The index on `tokenHash`

`memory_nodes_auth_session_hash_lookup_idx` was built for the old check, when
every verified request read a session by its token's hash. The check no longer
reads through it. It stays because `POST /auth/logout` still looks a session
up by the hash of the first-party cookie, and that read must not grow with the
number of sessions either. It does still visit each chunk's index.

**Building that index on a large table.** Migration
`20261030140000_auth_session_hash_lookup_index` builds it one chunk per
transaction, and **that is not free**:

- **It scans every chunk's heap, whatever the chunk holds.** Being partial decides
  what goes in, not what is read. The size of the table is what counts, not the
  number of sessions.
- **Writes wait, in two places; reads do not.** The build starts with a `ShareLock`
  on the table itself, and a write already open holds it back while every later
  write to any chunk queues behind it. It then holds a `ShareLock` on one chunk at a
  time, so writes to the chunk being scanned wait.
- **A build that outlives `MEMORY_NODES_DATABASE_MIGRATION_TIMEOUT_MS`** (30 s by
  default) defers the migration to the next attempt. The build carries on
  server-side, keeping the migration lock until it finishes, and the next attempt
  verifies it, so the rollout finishes without help
  ([how](../env-vars.md#database-tuning)). Whatever migrations follow wait until
  it does.

On a table whose heap will not scan inside that deadline, build the index first, in
a session of your own with no client deadline, and let the migration verify it:

```sql
CREATE INDEX memory_nodes_auth_session_hash_lookup_idx ON "MemoryNodes"
  ((payload->>'tokenHash'), concept, id, "createdAt" DESC)
  WITH (timescaledb.transaction_per_chunk)
  WHERE concept = ANY (ARRAY['v1:identity:authSession'::text]);
```

An older engine ignores the index. An engine that reaches the read before the index
exists still answers correctly, by scanning the versions of every session.

## Shared mailboxes and passkey-only sign-in

An account can be registered with a group alias -- `team@example.com`,
`support@example.com` -- and nothing about it says so. That matters more
than it looks: anyone who can read the mailbox can request a sign-in link
and enter the account, so **the account's real sign-in surface is the
mailbox's reader list**. Two fields on `v1:identity:user` make that fact
visible and give its owner a way to close it (memql#4300, design
`docs/superpowers/specs/2026-08-22-magic-link-hardening-design.md`).

### `sharedMailbox` -- a hint

Set at registration by a local-part heuristic in
`component/identity/registration/shared_mailbox.go`: RFC 2142 role names
(`postmaster`, `abuse`, `security`, `support`, `info`, `sales`, ...) plus
the common team names (`team`, `hello`, `contact`, `admin`, `ops`, `hr`,
`billing`, ...). Exact match on the local part, `+tag` stripped, case
folded.

**It gates nothing.** It drives copy: a warning on `/me` and `/me/settings`,
a note on `/login` when a matching address is typed, and a field the
console's Users app renders like any other. The user or an admin can set
or clear it; every change is audited `shared_mailbox_changed{by, from, to}`.

The heuristic is a guess, and both directions of correction matter: `info@`
belongs to plenty of solo operators, and a genuinely shared `orders-uk@`
will not be recognised. Matching is exact rather than substring precisely so
that `itzhak@`, `devon@` and `sales.rodriguez@` are not told their personal
accounts look like team inboxes.

### `signInPolicy` -- `any` (default) or `passkey_only`

`passkey_only` disables sign-in **links** for the account. A request for one
writes no row, sends no link, redirects the caller to `/check-email` exactly
as an ordinary request does, and mails a *notice* instead: "sign-in links
are disabled for this account; use your passkey; if this wasn't you, nothing
has happened." Audited `magic_link_refused_policy`.

The identical response is deliberate. If a passkey-only account answered a
sign-in request differently from any other address, the difference would be
an oracle for which accounts have hardened themselves. The only thing that
differs is which email arrives, and only the mailbox sees that.

**Turning it on requires at least one active passkey**, enforced by the
server and not merely by a disabled button -- a policy that can lock its
owner out is not a security control. The control lives on `/me/settings`.

**Rescue:** an owner or admin resets the policy to `any` over
`IdentityAdminMsg` (`ResetSignInPolicyRequest`), audited
`sign_in_policy_reset_by_admin`. The reset is one-directional by design:
there is no admin path to turn `passkey_only` ON for somebody else, because
that would let an admin lock a colleague out of their own account and
nothing operational needs it. It is the same trust level as issuing an
enrolment token for that user, which admins can already do.

### What this does not cover

**An enrolment or recovery link pasted into a mail to a shared mailbox
enrols whoever opens it.** They are shown to the issuing admin and never
emailed for that reason -- `adminops` returns the URL once, in the reply,
and stores only a digest. Nothing stops a human copying one into a message;
if that happens, the consequence is a permanent credential for any recipient.
Enrolment tokens and the owner recovery key are the designed "I lost my
passkey" routes and are deliberately unaffected by `passkey_only`.

## Sessions a user can see and end

Every session the identity service mints has a `v1:identity:authSession`
row, including the first-party browser-cookie session (`source=oidc_cookie`)
-- which for most of its life had none, and so could be neither listed nor
revoked (memql#4303).

- `authSessionsForSelf` (`dsl/identity/queries.memql`) is the self-scoped
  read: `row.userId == actor.userId`, no arguments, live rows only, and a shape
  that carries **no token hashes**.
- `/me/devices` renders it server-side, marks the current session, and
  offers per-session and revoke-all sign-out.
- `MyAccessResult.session_id` names the session behind the current
  connection so a client can mark "this device" without decoding the JWT.

**Every new session mails the account** -- when, from where, and with what
(memql#4305). There is no action link in that message, deliberately: an
unauthenticated revoke link mailed to a shared mailbox is a
denial-of-service handle for anybody who can read the mailbox. The copy says
to sign in and revoke from the profile page. Refresh rotations never send
it; only a genuinely new session does. Audited
`sign_in_notification_sent`.

## My Access

The caller's own identity -- user id, primary email, cluster-wide role, and
the current session id -- is one read: MemQL OS's shell makes it when it
connects (`query.getMyAccess()`), and the Cockpit's `memql access [<cluster>]` prints
it. The data comes from a dedicated gRPC message
(`MyAccessMsg` / `MyAccessResult`, `component/grpc/my_access_handler.go`).
There is no per-partition grant list to show any more -- the proto's
`partitions` field is `reserved` (`component/grpc/memql.proto`), and a role
is the only access-relevant fact a `v1:identity:user` row carries (see
"Role spectrum," above).

## Groups and grants

A cluster-wide role says what a person may DO. A group says whose rows they may
do it to.

`v1:identity:group` is a group; `v1:identity:groupMembership` is one person's
place in one. A group tied to an account -- `kind: "account"` for the one every
account gets by default, `kind: "custom"` for any other -- is what lets a
client's people reach that client's work: reads for any active member, writes
for a member whose role holds the verb.

That is not a second authorization mechanism. It is one more argument of the
tier every tied concept already declares:

```memql fragment
@rowAuthz(owner="ownerUserId", clusterOwner, account="accountId")
```

The engine ORs an account branch onto the concept's admission and resolves it
per request into the actor's account set, the way the rank scope already works
-- so **subscriptions decide with the same function**, and a member's live feed
carries their client's rows with no further work.

### Account roles and app access

Accounts marks the cluster's `self` account as **Primary account**. Every account
has one owner and can have multiple Developers, Admins, Members and Viewers.
The primary owner and primary developers choose which apps a client account
receives. Active, unscoped cluster roles ranked Developer or above have standing
management access to every client account without a membership row. A primary
developer manages a client as its Developer, unless they own that account, and
can add people below Developer. They cannot change the client's owner or another
developer, including primary developers with an older, lower client membership.
The primary account's role and membership rules remain unchanged.

A client's own owner and lower managers can invite people, organize custom groups
and distribute only the apps assigned to that account, and can place primary
staff in it directly ([Who may place whom](#who-may-place-whom)). Managers may
change only people below their own account role; ownership has a separate
transfer action.
Client roles grant no cluster role. Cluster Admins, inactive users and
account-scoped roles do not receive standing staff access.

Account managers receive the account's app access. Members and Viewers receive
apps assigned to them directly and through their custom groups. Explicit denials
still apply. Removing an app from the account removes access without requiring
every group's grants to be rewritten. Existing memberships without an explicit
app assignment retain their grants within that account ceiling.

Developers do not gain access to each other's private data from equal rank or
shared account membership. Explicit sharing remains separate, and the account
owner retains oversight. Query pagination and live subscriptions enforce the
same boundary.

Accounts' People view and Users' group views use a shared searchable multi-select
picker and named role choices. Failed writes retain the draft; stale permission
edits require a refresh. Role displays use names without numeric levels.

### What is declared, and what is not

`account="accountId"` on `v1:platform:site` and the campaigns concepts;
`account="accountIds"` on `v1:library:artifact`, `v1:work:goal` and the compose
concepts, whose rows may belong to more than one client. Not declared, on
purpose: `customDomain` (cluster-owner only), `knowledgeDomain` (public), the
work children, and the Library's backing rows.
[per-row-authz-audit.md](per-row-authz-audit.md) carries the list.

### The rows are the deployment's

Both concepts declare `@rowAuthz(owner="ownerUserId", rankVisible,
unowned="admin", clusterOwner)` with an `ownerUserId` that is **always empty**.
They are readable from admin rank and written only by Go builtins under
internal origin.

That is a decision rather than an oversight. A membership keyed as owner-tier on
`userId` would let a Member insert their OWN row into any client's group,
because an owned row admits its owner's inserts.

### Who may place whom

For account-bound groups, current account authority is checked transactionally:
Owner, Developer and Admin can manage only lower account roles. The owner cannot
leave their account before transferring ownership.

Who may put somebody who is not yet in the account into it
(`placesNewMembers`, `component/memql/account_access.go`):

- the cluster owner, in any account (an older rule; the hierarchy fixture's
  own setup, `seedHierarchy` in `component/memql/account_access_db_test.go`,
  places four people this way);
- standing staff (primary developers and above), in a client account, anybody
  who is not standing staff themselves (an older rule, pinned by
  `TestAccountHierarchyStaffDoesNotPlacePeerStaff` and
  `TestAccountHierarchyStaffRuleStaysOffThePrimaryAccount` in
  `component/memql/account_access_staff_db_test.go`);
- a client account's own Owner, Developers and Admins, judged by the role the
  account gave them and never by a cluster role, but only **primary staff**:
  people whose stored cluster role is unscoped and at admin rank or above. The
  role they give is strictly below their own, and the account's roster offers
  these people, by name and email, among its candidates
  (`TestAnAccountsOwnerPlacesAPrimaryPerson`,
  `TestAnAccountsOwnerPlacesThePrimaryOwner`,
  `TestAnAccountsDeveloperPlacesAPrimaryPersonOnlyBelowThemselves`,
  `TestTheRosterOffersPrimaryStaffToTheAccountsOwner`, all in
  `component/memql/client_accounts_db_test.go`).

Everybody else arrives through an account invitation. A client's manager who
names anybody else is refused with
`account_member_refused: add people through an account invitation first`
(`TestAnAccountsManagerStillCannotPlaceAStranger`).

For legacy unbound groups, `update` on `group`, plus rank governance: a caller may add or remove somebody
who ranks **strictly below** them, and may remove themselves. **Nobody adds
themselves** -- that is the escalation guard, not politeness. Note that
developer (300) outranks admin (200), so an admin may not place a developer.

Every refusal is a typed code the OS keys its copy on:
`group_self_add_refused`, `group_member_rank_not_below_caller`,
`group_account_active`, `group_not_active`, `group_capability_missing`.

### Staff are a rule, not rows

Everyone at **developer rank and above is a standing member of every
account-kind group**. Applied by the engine as a rule, not written as rows:
rows drift -- a developer hired next month is in no group until something adds
them -- and a rule does not. Their scope lowers to "any tied row", and to no
untied one. No query returns them, because there is nothing to return.

The **account rows themselves** follow the same line: staff (developer and
above among cluster operators, never a client-scoped role and never an unranked
server actor; `accountsStaff` in `component/memql`) read and manage every
client's `v1:accounts:account` row, whoever owns it. An admin's view of account
rows stays bounded by the concept's rank tier (`rankVisible`): accounts owned at
or below the admin's rank. The SQL filter and the row gate both ask
`accountsStaff`, so they never disagree about a row (a disagreement reads as a
short page, and a short page as the end of the list).

Because the primary owner stands in for an account an admin creates
([Creating a client account](#creating-a-client-account)), that rank bound
would hide from the admin the account they just made. So primary staff who are
in a client account also read its `v1:accounts:account` row, and edit it when
the account gave them Developer or above (`accountInRowAdmits` and its SQL
half, `component/memql/account_stand_in.go`; both read `clientAccountRoles`).
They read no other account the owner holds
(`TestAnAdminStillReadsAndEditsTheAccountTheyCreated`,
`TestAnOperatorBelowDeveloperInAnAccountReadsItsRowAndCannotWriteIt`,
`TestAnAdminDoesNotReadTheOwnersOtherAccounts`,
`TestAPageOfAccountsIsFullForAnAdminInSome`). For the creator this keeps the
read they had before the stand-in. For anybody else the account places, such as
an admin its owner adds, it is a new read of that account's own row.

### Client approval: who is in a client account

A primary person is **in** a client account when they are its owner, or when
an active membership of the account's own group (`acct-<accountId>`) counts.
For anybody who is not primary staff, the membership row places them, as it
always has (`TestAnOrdinaryMembersRoleIsUnchanged`). For primary staff a
membership counts only when one of these holds:

- **The account approved it.** `clientApprovedBy` on the membership names the
  person who gave it, who was then in the account at Admin or above and above
  the role given, and was not the person themselves. Account access management
  writes the field (`writeMember`, `component/memql/account_access_writer.go`);
  nothing a client sends sets it. A membership the cluster owner or standing
  staff write from outside the account is active and does not count, because
  their authority over the account is not the account's consent
  (`TestAMembershipGivenFromOutsideTheAccountDoesNotCount`,
  `TestAStandingRoleDoesNotApproveAboveTheRoleTheAccountGave`).
- **The engine placed them for a recorded reason.** `origin` is `transfer`
  (the previous owner's Developer place after an ownership transfer),
  `creator` or `boundary` (both below). The store refuses every other writer
  that would create one of these origins, or add, change or revive an approval
  (`holdMembershipApproval`, `component/memql/account_authority_store.go`;
  `TestThePreviousOwnerStaysInAfterATransfer`,
  `TestALifecycleWriterCannotApprove`,
  `TestALifecycleWriterCannotReviveAnApproval`).

A removal by any path ends an approval: a removed membership carries no
`clientApprovedBy`, and a person added back is approved again by whoever adds
them (`TestRemovingAMemberEndsTheirApproval`,
`TestALifecycleRemovalDropsTheApproval`). An edit from outside the account that
does not raise the role (the cluster owner adjusting apps, say) keeps what the
account approved, origin included; one that raises the role leaves the
membership uncounted, so an approval is never widened from outside
(`TestAnOutsideEditKeepsWhatTheAccountApproved`,
`TestAnOutsideEditCannotWidenAnApproval`,
`TestAnOutsideEditKeepsThePreviousOwnersPlace`).

The answer has two forms: `inAccount` over one loaded account, and
`clientAccountRoles` (`component/memql/client_accounts.go`) for every client
account at once, read from rows on every request, so a place given on one
replica is seen by the next request to another
(`TestTheResolverAgreesWithTheAccountState`,
`TestAPlaceGivenOnOneReplicaIsSeenByTheOther`).

### What client approval changes today

The first half of client approval adds records and rules. The boundary that
limits primary staff to the client accounts they are in is the next change and
is not built: standing staff still manage every client account as its
Developer, and primary staff still reach every account's rows. What does
change with this half:

- Primary staff who are in a client account read that account's own
  `v1:accounts:account` row
  ([Staff are a rule, not rows](#staff-are-a-rule-not-rows)). For an admin the
  account's owner adds, that row is new to them.
- An admin no longer reads the row of a client account another admin creates.
  The primary owner owns it now ([below](#creating-a-client-account)) and
  outranks them, and the account concept's rank tier (`rankVisible`) shows an
  admin only accounts owned at or below their own rank. Before, the creating
  admin owned it and a fellow admin read it as a peer. The same becomes true
  of an account another admin created earlier once the one-time pass has moved
  it (`TestTwoAdminsDoNotShareAnAccountsPlan`,
  `TestAnAdminDoesNotReadTheOwnersOtherAccounts`).
- A client account's Owner, Developers and Admins see primary staff, by name
  and email, among the people they can add
  ([Who may place whom](#who-may-place-whom);
  `TestTheRosterOffersPrimaryStaffToTheAccountsOwner`).
- A developer or admin who creates a client account is no longer its owner,
  so only the cluster owner can transfer it to the client: a transfer is the
  account owner's or the cluster owner's to make (`changeAccountAccess`,
  `component/memql/account_access.go`; by construction, no test names this
  case).
- A client account's group's grants no longer follow a primary person in it
  outside that account, allow and deny alike
  ([How a decision is resolved](#how-a-decision-is-resolved)).
- When a cluster operator manages groups, only some of their groups count, as
  in the engine's decisions about one organization: for a client's groups,
  that client's groups and the groups of no account; for a group of no
  account, the groups of no account alone. Another client's group and the
  primary account's group (`acct-self`) no longer count there; before, every
  group an operator was in counted (`requireOrganizationCapability`,
  `integrations/groups/guards.go`;
  `TestManagingAClientsGroupsIsDecidedAboutThatClient` pins the client case).

### Creating a client account

When a primary developer or admin creates a client account, the person the
primary account names as its owner (`ownerUserId` of the `self` account, when
that person is an active user who holds the owner role) stands in as the new
account's owner, and the creator is placed in it as a Developer with origin
`creator`
(`standInAccountOwner` in the store and `placeCreatorAfterCreate` after the
write, `component/memql/account_stand_in.go`;
`TestADeveloperCreatesAClientAccountAndTheOwnerStandsIn`,
`TestTheCreatorIsADeveloperOfTheAccount`, in
`component/memql/account_stand_in_db_test.go`). Only a create stands somebody
in; an update never moves an owner
(`TestAnAccountUpdateDoesNotMoveItsOwner`). The cluster owner who creates one
owns it, with no creator place
(`TestTheOwnerCreatingAClientAccountOwnsItAndGetsNoCreatorRow`), and a creator
the account later removes is not placed again
(`TestARemovedCreatorIsNotPlacedAgain`).

On a cluster whose primary account names nobody, or somebody who is not an
active user holding the owner role, the creator keeps the account, as before,
and nothing is refused
(`TestWithNoNamedPrimaryOwnerTheCreatorKeepsTheAccount`,
`TestAPrimaryAccountNamingAnInactivePersonStandsNobodyIn`,
`TestAPrimaryAccountNamingSomebodyWhoIsNotAnOwnerStandsNobodyIn`). The one-time
pass below moves the accounts that exist when it is run, once it can name such
an owner, and it runs once. An account created after the pass has completed, at
a moment when the primary account names nobody who can stand in, stays with its
creator, and nothing moves it later (by construction: `namedPrimaryOwner`
answers nobody and the pass does not run again; no test pins this).

### When somebody leaves a client account

A removal ends the person's place in the account and the approval it carried
([above](#client-approval-who-is-in-a-client-account)). **It changes the owner
of nothing they built.** A site, a package, a pipeline or a campaign of theirs
in the account keeps them as its owner and keeps running in their name: a
removal writes the account's own records, its memberships and its revision,
and never a row somebody built (by construction;
`TestThePassLeavesOutSomebodyTheAccountRemoved` shows a removed builder's site
still theirs after the one-time pass).

Nothing in client approval changes an owner, and for most of what people
build the engine would not let it. On a row of an organization-owned kind
(the site, the package and the campaign kinds; `organizationOwnedConcept`,
`component/memql/organization_ownership.go`) recorded under an account, the
engine puts the stored owner back on every write, whoever writes, the cluster
itself included (`TestNobodyChangesTheOwnerOfAnOrganizationRow`, in
`component/memql/account_built_kinds_db_test.go`). A pipeline and a release
channel are not on that list, so the engine's rule does not cover them, and
nothing here writes their owner either. The cluster relies on an owner staying
who it was:

- a deployable's paid call keys, bookings and calls are kept under the site's
  owner, and open nothing after the owner changes ([calls](../calls.md));
- a package fetches its source under its owner's own source credential, which
  never changes hands ([packages](../packages.md));
- a pipeline's fleet steps run on its owner's machines
  ([pipelines](../pipelines-substrate.md));
- only an email rule's owner may arm it;
- a package's email sync takes any new version of a template or a brand kit
  for a person's edit, and stops updating it in place.

The whole-user row transfer meets the same rule. It reports such a row as
moved while the stored owner stays, and it stops part way on a site that has
no account (`TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner`). How
ownership should move, kind by kind, is not decided and not built.

A primary person a client account removed still reads that account's rows
today, as all primary staff do. The boundary that ends that is the next change,
and with it the marking of the server's own work for a row such a person owns,
so that their sites, packages and pipelines keep running once they can no
longer read them. Neither is built: today two entry points mark such work (a
shopper's form and an access-code call) and nothing reads the mark
(`component/auth/unattended.go`).

### What people build, and the records of what happened

The one-time pass below asks who BUILT something in a client account. Fifteen
kinds count as built (`builtKinds`, `component/memql/account_built_kinds.go`): a
site, a package, a pipeline and its channels, and the campaign kinds people
build (campaign, series, journey, email rule, newsletter binding, sender
identity, audience, template, email layout, brand kit and test settings).
Records of what happened do not count, because an account holds thousands of
them and who made one says nothing about who works there today: deliveries,
engagement and consent events, journey enrollments, newsletter signups,
recipients, package deployments and pipeline runs
(`TestOnlyTheThingsPeopleBuildAreBuiltKinds`). Neither do a person's own
credentials, an access code and its session, or rows a person shares with
accounts by a list of accounts, such as Library artifacts and goals
(`TestOrganizationKindsAreTheSharedOwnedKinds`,
`TestTheBuiltRowsReaderReadsWhatPeopleBuiltInOneAccount`). A kind on neither
list is not asked about, and `TestEveryOrganizationKindIsClassified` fails
until whoever adds a kind to the core decides which it is. The lists decide
who is placed. They change the owner of nothing.

### The one-time pass

Accounts that exist before client approval are readied once per installation
by `RunClientBoundaryPass` (`component/memql/client_boundary_pass.go`). **The
pass is built and nothing starts it yet.** The next change gives the cluster
owner an action that previews it and runs it; until then nothing calls it
outside tests.

It first finds, with no lock held, who owns something built in each active
client account. Then, in one transaction under a lock of its own and the
account authority lock, reading the accounts, people and memberships again:

1. the primary account names its owner, if it did not yet
   (`TestThePassNamesThePrimaryAccountsOwner`);
2. a client account owned by a primary developer or admin passes to the
   primary owner, and the previous owner keeps a Developer place with origin
   `boundary` (`TestThePassMovesADeveloperOwnedAccountToTheOwner`);
3. **existing places count as they stand.** An active membership of a primary
   person in the account's own group that does not count (somebody outside the
   account wrote it, or it was written before approvals were recorded) is
   written again with origin `boundary` and nothing else changed: the same
   role, the same `addedBy`, the same apps. The role is not raised, even for
   somebody who built something there, and a row with no role counts as Viewer
   (`TestThePassCountsAnActiveMembershipAsItStands`). This keeps the previous
   owner of a transfer made before this release, whose Developer place carries
   no approval (`TestThePassKeepsThePreviousOwnerOfATransferMadeBeforeIt`);
4. a primary person with **no membership row at all** in the account's own
   group who owns a built row recorded under the account is placed in it as a
   Developer with origin `boundary`
   (`TestThePassPlacesABuilderWithNoRowAsADeveloper`);
5. a person the account removed is left out. Their row stays `removed`,
   nothing is written about them, and what they built stays theirs
   (`TestThePassLeavesOutSomebodyTheAccountRemoved`);
6. when steps 3 or 4 changed anything in an account whose owner is an active
   person who is not primary staff, it records the people it placed or made
   count, by id, name and email, in `client_boundary_notice`, for that owner
   to be told. The previous owner step 2 kept is not listed, and an account
   owned by primary staff gets no notice
   (`TestThePassCountsAnActiveMembershipAsItStands`,
   `TestThePassTellsNobodyWhenTheOwnerIsPrimaryStaff`). Nothing sends the
   notice yet: nothing reads the table (no test pins this).

A person the first step found who has a membership row by the time the locks
are held is judged by that row, never placed over it
(`TestThePassReadsRowsBeforeItLocks`). Something built between the first step
and the locks is not seen, and its owner is not placed by the pass (by
construction; no test pins the window).

Its completion is recorded in `client_boundary_state` in the same transaction,
so it runs once (`TestThePassRunsOnce`,
`TestTwoNodesRunningThePassPlaceEachPersonOnce`, in
`component/memql/client_boundary_pass_db_test.go`). A pass that fails half way
leaves nothing and runs again from the start, because everything it writes is
in that one transaction (`TestAPassThatFailsHalfWayLeavesNothing`). One thing
makes it fail every time: a membership row the concept's own schema refuses,
such as one a direct insert left with a role outside the four a membership may
carry. The pass then fails naming the account and stays not done until that
row is repaired. A row written through the engine carries a role the concept
declares, or none.

On a cluster with nobody to give a client account to (the primary account
names nobody and there is no single active owner, or it names somebody who is
not an active user holding the owner role) the pass writes nothing and answers
not done (`TestThePassWaitsForAClusterWithNoOwner`,
`TestThePassWaitsWhenThePrimaryAccountNamesSomebodyWhoIsNotAnOwner`). A run
that changed something logs one line of counts, with no names
(`TestThePassSaysWhatItDid`). There is no switch.

**Its limit.** While the pass writes, it holds the account authority lock,
which every identity write in the cluster waits on, for one identity load
(every user, group, membership, invitation and grant), the account rows and
its writes. Finding who built what is done before the lock and does not hold
it. Measure the locked part on data the size of a large installation before
the pass is run there; nothing has measured it.

### Rolling this out

This release adds one field to membership rows (`clientApprovedBy`) and three
values of `origin` (`transfer`, `boundary`, `creator`). An engine of the
previous release does not declare them and refuses to rewrite a row that
carries one. During a roll, an edit of such a member can therefore fail on a
node that has not been upgraded yet, and after a rollback those rows stay
unwritable for the older release. Roll forward. (By construction, from how a
concept's schema treats a key or an enum value it does not declare; no test
runs two releases.)

### Two ways a person lands in a group

**An invitation carries them.** `IssueUserInvitationRequest.group_ids` names
the groups the recipient joins on acceptance. Validated at ISSUE, against an
active group and against the same rank rule `groupMemberAdd` applies -- because
the rank rule is about the INVITER, and the inviter is only present at issue.

**Their email domain matches.** Once an account has proven it owns its domain
(a TXT token at `_memql-verify.<domain>`, checked on the custom-domain
reconciler's schedule) and has `joinOnDomain` on, a person arriving with a
**verified** address on that domain joins the account's group. Never on an
unverified address -- an unverified claim is a string the provider did not
check, and joining on it is the same class of mistake as linking on it. Never
retroactive: it applies at arrival and to nobody already here.

### What a client is told

`MyAccessResult` carries `groups`, `account_ids` and `every_account`, built from
the same resolution the row gate uses. **Read `every_account` first**: it is the
staff rule, and when it is set `account_ids` is empty and empty means *all*.

## Granting access

A cluster-wide role is set by an owner or admin over `IdentityAdminMsg`
(`Service.SetUserRole`, `component/identity/adminops/adminops.go`), audited
as `user_role_changed`. The admin screens that call it live in the MemQL
console, not the identity binary's own web app -- `/admin/*` on the identity
binary itself is now just its sign-in pages plus an `/admin/` root that
answers `410 Gone`. There is no separate partition-grant mutation to run:
setting the role is the whole of it.

## Grants to people and groups

A role says what everyone holding it may do. A **grant** says what one person,
or one group, may do over and above that -- or may not, whatever their role
says. It is the one axis the role catalog cannot express, and it is the
mechanism MemQL OS decides a desktop from (design record:
`docs/superpowers/specs/2026-09-11-app-access-grants-design.md`; epic
memql#5287).

### The concept

`v1:rbac:grant` sits beside `v1:rbac:role` and `v1:rbac:capability` and never
inside them. One row is one decision:

| Field | Meaning |
|---|---|
| `subjectKind` | `user` or `group`. **A role is never a subject** -- a role's abilities are edited on the role, and two places for one fact is how they drift |
| `subjectId` | the `v1:identity:user` or `v1:identity:group`, stored bare |
| `verb` | one of the catalog's five verbs |
| `resourceType` | the catalog's open string: `principal`, `deployment`, `app:deployables`, `app:deployables/publish`, or any kind a role can hold |
| `effect` | `allow` widens the role's answer, `deny` narrows it. Both are legal at every level |
| `grantedBy` | who wrote this version -- the audit answer, not the owner |
| `active` | revoking writes `false` as a new version at the same id, so the decision and its reversal are both history |

The row id is derived from `(subjectKind, subjectId, verb, resourceType)`, the
way a membership derives its id from `(group, user)`: re-granting writes a new
version of one logical row, never a second row. The tier is
`@rowAuthz(clusterOwner, rankFloor="admin")` with **no owner field at all** --
the row is the deployment's record of a decision, readable from admin rank
and written only by Go under internal origin. The obvious owner would be the
subject, and an owned row admits its owner's inserts, which would hand every
signed-in person a primitive for granting themselves an app.

### How a decision is resolved

One function answers every "may this actor do verb on resource" question --
`auth.CapableFor(ctx, subject, verb, resource)` -- at the requires-capability
gates, the data-plane gate, the groups guard and the role builtins. There is
no role-shaped `auth.Capable` any more. The rule, stated once:

1. The role catalog answers first, with its own deny-wins rule inside that
   level.
2. The actor's active **group** grants overlay it. If their groups disagree,
   deny wins, because no group is more specific than another.
3. The actor's own **user** grants overlay that.

**Most specific wins across levels; deny wins within a level.** A person can
therefore be handed an app their role lacks, or barred from one their role
holds, and a bar on a group can be lifted for one person in it. The
alternative -- deny anywhere wins -- was rejected because it makes "give this
one person access" fail silently whenever any group they are in says no.

**A client account's group binds primary staff only in decisions about that
account.** Primary staff are people whose stored role is unscoped and at admin
rank or above: the primary owner, primary developers and primary admins. They
can be members of a client account's group
([Client approval](#client-approval-who-is-in-a-client-account)): the account
admits them, the primary owner stands in for an account staff create, the
one-time pass records who already works there. In a decision about the cluster,
or about another account, every group whose `accountId` names a client account
(the account's own group and its custom groups alike) is left out of step 2 for
such a person, for an `allow` as for a `deny`. A client's deny on its own group
therefore does not bar the cluster owner from an app on the whole cluster, and
its allow gives a primary admin nothing there that their role lacks. In a
decision about that account the group binds them as it binds the client's own
people, so a deny on it still keeps them out of that organization's data, as it
always has (`TestAClientGroupsDenyBindsThePrimaryOwnerInThatAccountAndNowhereElse`,
`TestAClientGroupsAllowReachesAPrimaryAdminInThatAccountAndNowhereElse` and
`TestADecisionAboutAnotherAccountIsNotTouchedByTheFirstAccountsGroup`, written
on one replica and decided on another, in
`component/memql/client_group_grants_db_test.go`;
`TestScopedEmailStatisticsThroughWireHonorsOrganizationDenials`, in
`app/scoped_email_statistics_gate_test.go`).

- A decision about an account is the engine's per-organization decision
  (`organizationCapabilityDecision`, `component/memql/organization_ownership.go`),
  or the groups guard's decision about who may manage an account's groups
  (`requireOrganizationCapability`, `integrations/groups/guards.go`), which a
  cluster operator meets too. Each keeps that account's groups and the groups
  of no account, and names the account on the subject, so every group it
  carries takes part and no group of another account does, the primary
  account's included
  (`TestManagingAClientsGroupsIsDecidedAboutThatClient`, in
  `integrations/groups/organization_capability_db_test.go`).
- Whether the person is primary staff is read off the role the call carries,
  when that role is theirs, so an ordinary session costs no read
  (`TestOnlyASubjectWhoseRoleIsNotItsOwnCostsTheRoleRead`). Work under a
  person's borrowed authority carries a stand-in role. In a decision about an
  account the engine judges it by the role the person's row stores, so it gets
  their own session's answers
  (`TestBorrowedAuthorityOfAPrimaryPersonIsDecidedAsTheirOwnSession`); in a
  decision about the cluster it consults no grants at all (below); and asked
  directly which groups bind it, the engine reads that stored role, once per
  request. A call that carries a role below the person's own without being
  borrowed authority, such as restored work with no recorded grant (which runs
  as writer), is judged by the role it carries: for it a client's group binds
  in decisions about the cluster too, as before this rule.
- Nothing changes for anybody who is not primary staff. For primary staff, in a
  decision about the cluster nothing changes for a custom group tied to no
  account or for a group of the primary account
  (`TestAGroupThatIsNotAClientAccountsStillBindsAPrimaryPerson`). Managing
  groups is decided the way the engine decides about one organization (the
  first bullet): when a cluster operator manages a client's groups, only that
  client's groups and the groups of no account count, and when they manage a
  group of no account, only the groups of no account count. Another client's
  group and the primary account's group (`acct-self`) no longer count when an
  operator manages groups, where every group of theirs counted before.
- Only grants are narrowed. The person's memberships are untouched, so the
  group still lists them and what a client shares with its group still reaches
  them (the first test above asserts the membership is still answered).
- A failed read leaves the person's groups as they were, and is noted for a
  read that would rather refuse (`TestAFailedReadLeavesEveryGroupBinding`).

The question is asked in the one place every gate's group grants are read
(`readGrants`, `component/auth/grant_resolver.go`;
`TestAGroupThatDoesNotBindASubjectDecidesNothingForThem`,
`TestADecisionAboutAnAccountBindsEveryGroupItCarries`) and answered from rows by
the engine (`GroupsBinding`, `component/memql/rbac_grants.go`). Starting a
[role test](role-testing.md) meets the rule in one direction and not the
other (`testingGate`, `component/identity/roletest/service.go`). Its deny check
reads the developer's group grants itself and refuses on any deny, a client
group's included, so a client's deny still stops a primary developer's tests.
What the developer holds is resolved as a decision about the cluster, so a
client group's allow no longer counts toward it, and a test that was allowed
before only because of such an allow is now refused. Both fail closed, and the
gate is left as it is for the second half of client approval.

Grants are read **per request** and memoised beside the account scope; there
is no cache and no cross-node reload, so a grant written on one replica is
honoured everywhere at the next request. An unknown role, or a person with no
grants, resolves exactly as the catalog alone answers. `MaintenanceActor`, the
seed materializer, an automation's system actor and borrowed authority are
`Unranked` and are not consulted: a deny naming the person a worker borrows
must not stop the worker's own write on that person's behalf.

### Who may write one

Two `@sdk` builtins, `grantSet` and `grantRevoke`
(`integration.rbac.*`, beside the role builtins), write under internal origin
after four checks, in this order. Each refusal is a typed code the OS prints
beside the control.

1. The caller holds `update` on `principal` (`grant_caller_not_permitted`).
2. The caller holds the capability being granted or denied, resolved for
   themselves through the rule above (`grant_capability_not_held`). Nobody
   hands out, or takes away, an app they do not have.
3. The subject ranks no higher than the caller
   (`grant_subject_outranks_caller`). A user ranks as their role; a group as
   its highest-ranked active member, so a developer cannot deny an app to a
   group that contains the owner; an empty group ranks zero. An unresolvable
   rank -- the caller's or the subject's -- denies.
4. Nobody grants to themselves (`grant_self`), mirroring the membership rule
   that nobody adds themselves to a group.

A subject that is not an active user or group is `grant_unknown_subject`; a
malformed call is `grant_invalid`; a revoke naming no active grant is
`grant_not_found`. A revoke applies the same four rules as a set, because
lifting a deny is handing somebody the app and lifting an allow is barring
them from it. Only the owner can therefore write a grant that names an owner,
or a group an owner is in when the grant is written. The rule is asked at the
write: a grant written first binds whoever joins the group later. A grant on a
client account's group binds the primary staff in it only in decisions about
that account, whenever they joined
([How a decision is resolved](#how-a-decision-is-resolved)).

Every write lands on `v1:identity:auditEvent` with `targetType: "grant"`,
action `grant_set` or `grant_revoked`, `targetId` the grant row, and the
subject, verb, resource and effect in `detail`.

### The reads

- `grantsForSubject(subjectKind, subjectId)` and `grantsForResource(resourceType)`
  -- the by-person and by-app views of an administration screen, floored at
  admin through `@requiresRank`. `grantById(grantId)` is the detail read and
  what `grantRevoke` acts on.
- `effectiveCapabilitiesForActor()` -- the **caller's** resolved set and
  nobody else's: one entry per `(verb, resource)` the cluster knows (every
  pair any role holds, plus every pair a grant naming the caller adds), each
  `allow` or `deny` with a `source` naming the level that answered -- `role`,
  `group` or `user`. It takes no subject, so nobody can name anybody else, and
  it is deliberately **not** admin-floored: every signed-in person needs their
  own answer, because this is the read MemQL OS decides what to show from.
- `effectiveAccessForSubject(subjectKind, subjectId)` -- what **somebody
  else** can open, and why: the read an operator decides access from. It runs
  the functions the gates call, for the person named, rather than a
  restatement of them: role, then group grants, then person grants, an
  organization role's limits (`scoped-role-limit`), and the per-organization
  decisions the action guards make. One row `{verb, resourceType, held,
  source, sourceId, accountId}` per app door, floored section and part; a
  pair the engine decides per organization (opening Email, Deployables or
  Pipelines, the data verbs, an organization's deployable parts) has one row
  per organization the person's scope reaches and never a merged one. An
  operator has no per-organization rows, their scope reaching every
  organization alike: each app pair comes once with `accountId` empty, and no
  data verb has a row at all. The same holds for a person whose scope reaches
  no organization. For a group, the rows are its own active grants. It keeps
  the grant reads' floor -- a cluster role at admin or above, applied by the
  handler because a builtin carries no `@requiresRank` -- and nobody reads a
  person who outranks them (`access_subject_outranks_caller`).

The engine itself never reads through the admin-floored queries. Resolution
reads the rows through the engine's own graph-backed source under its own
identity, exactly as the role catalog is read -- a read floored at admin could
not serve a user-role actor their own deny.

### The OS

MemQL OS reads `effectiveCapabilitiesForActor()` once at sign-in and holds the
answer beside the role ladder (`clients/os/src/system/roles.ts`). Every app,
floored section and widget in the registry names a resource (`requires:
"app:<id>"`, `"app:<id>/<section>"`), and the shell draws it when the set
holds `read` on that name; a part of an app (`execute app:<id>/<part>`) hides
its control when missing -- Deployables names the part beside every act on
its action bar, its Head and its stops -- and a call that reaches the engine
anyway is refused with the `capability_not_held` code, which the shell prints
copy for beside the control. The registry is therefore a list of names and
never a second copy of the policy: which roles hold a name is the seeds'
business, and `TestOsRegistryRequiresMatchTheAppSeeds` pins the two.

**Settings > Access** (`app:settings/access`, seeded on owner, developer and
admin -- the grant reads' floor) is the administration surface, minimal by
decision. By person, one row per app, section and part with the engine's own
answer from `effectiveAccessForSubject`, never a restatement of it, said in
words: "Can open" or "Can't open", where it came from (a role, a group, a
grant to the person, an organization role's limit, or nothing granting it),
and the organization when the engine answers per organization, one line for
each. An organization's door (Email, Deployables, Pipelines) reads "Can open"
there only where the person can also read that organization's data, and a
part of one only where that door is open there and the organization's data
can be changed too, as the shell draws them. By group, each row says whether
the group's own grant allows it, denies it, or grants nothing. By app, the
roles that hold it and everyone granted it by name. The acts are buttons in
each row's act column, never where the answer is read, and only an act that
changes an answer is offered: Allow, Deny, and "Use role" to revoke a
person's own grant ("Remove" for a group's). A grant to a person counts in
every organization they are in, so a pair's acts are drawn once, never per
organization, and withheld only where they change nothing in any of them.
None is offered on a pair a role's limit bars, to a viewer whose role lacks
`update` on `principal`, or for the viewer themselves. An organization
role's limit covers the cluster's own surfaces, whatever the role's rows or a
grant say: Cluster, Concepts, Logs and Setup; every part of Settings except
Access and Add API keys (a person's own key is not cluster configuration);
and the principal, role, admission, deployment and construct resources
(`auth.ScopedRoleMayUse`). When the read refuses
-- a viewer below admin or holding an organization's role, or a person who
outranks the viewer -- a notice stands in place of that person's answers.
The governance refusal codes of a write render beside the row that asked.

### Deliberately not in the model

No expiry: a stale grant is revoked by a person, not by a clock. No role as a
subject. No live subscription to grant rows: the shell re-reads the effective
set on sign-in, on window focus and after a grant write in that browser, and
the engine honours a grant on the next request regardless -- so the lag is a
hidden control appearing late, never one that works when it should not.

## Who gets into MemQL OS

Two separate questions decide what a signed-in person gets.

1. **Is the cluster set up?** This alone decides who enters.
2. **Does this person have model access?** This alone decides whether they get
   Ask.

| Situation | What happens |
|---|---|
| The cluster is set up | Every signed-in person enters MemQL OS, whatever their own model access |
| A person with no model access, inside | No Ask: no button in the dock or the phone bar, no Ask widget, and nothing else opens it. Everything else their role gives them works |
| The cluster is not set up, and the person is not one of its owners or developers | Kept out, on the page *MemQL is not set up yet* ([first-run.md](../first-run.md#everybody-else-memql-is-not-set-up-yet)) |
| A cluster owner or developer | Always enters, to set the cluster up, and keeps Ask |

**The cluster is set up** when its `ai` readiness verdict is not
`unconfigured`. That verdict needs both a way to a chat model (a machine that
advertises a model with structured output and a context of at least 8192, a
machine with Claude Code or Codex allowed and signed in, or the cluster's own
vendor account) and an embedding model (a bound embedder, or a machine that
advertises one). A machine that is asleep still counts. Nobody's API key
counts: a key is one person's. On a cluster that is not set up, a key of their
own lets an owner or developer in and nobody else.

**Model access in MemQL is bring-your-own:** a person's own machines, apps and
API keys, the machines and keys others lend them, and the cluster's vendor
account only where the cluster owner allows it. MemQL does not pay for
anybody's inference on its own. MemQL OS asks the cluster at sign-in whether
any of these is set up for the person. The check is the `desktopAccess` builtin
on the stream (no HTTP endpoint); it spends no model call. With none set up
the person has no Ask. To take Ask from somebody who does have model access,
deny `read app:ask` to them or to their group in Users > Access.

**Who is exempt.** The cluster's own owners and developers, because they
configure the cluster: they keep Ask with nothing set up of their own, and
they are the ones a cluster that is not set up lets in. For Ask, the engine
reads the person's STORED role, fresh, and asks `auth.MayManageFleet` of it.
For entry to a cluster that is not set up, MemQL OS goes by the role the
cluster reports for the session, `owner` or `developer`. An `admin` is not exempt. Being the owner or
developer of one account does not exempt anybody; only the cluster's own owner
and developer roles do. A per-account exemption is approved but not built
(accounts program, P27 and P28). The two cluster owners the server itself
makes are exempt as well: the troubleshooting shim that admits every stream
when sign-in is turned off (`MEMQL_IDENTITY_ENABLED=false`), and the operator
credential's synthetic owner ([operator-credential.md](operator-credential.md)).
They are recognised by what the server stamps on them, never by a role a token
claims.

**What counts as set up.** Anything the person has set up counts, even when it
cannot answer right now:

| Source | Counts | Does not count |
|---|---|---|
| Machine, theirs or lent to them (directly or through a group) | a chat model with structured output and a context window of at least `MinimumContextWindow` (8192) on that machine, online or asleep | a model that only makes embeddings, a model below the minimum, a revoked machine |
| App (Claude Code or Codex) on their own machine | allowed by the machine, signed in, allowed by their own app routing, and ready, unmeasured, asleep or out of usage | measured signed out, or an app the machine or their routing disallows |
| API key, theirs or lent | usable (including not yet checked), or held for lack of credit | paused, refused, or its owner inactive; any key at a vendor whose calls this cluster sends to another address, since no key is ever sent there |
| The cluster's vendor account | where the cluster's account pays for them | no permission to use it (`execute app:settings/clusteraccount`), or the permission and no account set up |

A machine is judged by what it advertises for a model itself. A model's
figures across every machine are not used, because they include revoked
machines.

An app closed by the engaged computer-use kill switch still counts as set up:
the switch is a temporary stop, and the check does not read it.

**What a person with no model access sees.** The desktop, without Ask. No page
stands in their way and nothing tells them a reference. Ask appears by itself
once something is set up for them: MemQL OS asks again when the window regains
focus, when the connection returns, and every 30 seconds while they have none
and the tab is visible.

**How an administrator finds out why somebody has no Ask.** When the check
finds nothing set up for a person, the engine writes one line to the log
store, naming the person and each source it checked with why it did not count.
In Logs (an administrator, or anyone of higher rank), filter by component
`desktopAccess` and the person: the line's subject is the person's bare user
id, its message is *No model access is set up for this person: MemQL OS shows
them no Ask*, and its attributes are `reference` and `reasons`. See
[the line for a person with no model access](../logs.md#the-one-line-that-is-never-dropped-a-person-with-no-model-access).

The `reference` (`ERR-` and six lowercase hex characters) names the line.
Release 0.31.41 showed it to the person on a page; no surface shows it now,
and it is kept so a re-check can say which line it already wrote. A
re-check that passes back its reference with the same reasons writes nothing
and keeps the reference; changed reasons write a new line under the same
reference. Lines are bounded per person on each replica, three at once and
then one a minute; past that a check writes nothing and answers with the
reference it was passed, or with none.

The engine checks a passed-back reference for its shape and binds it to the
person it was made for, so MemQL OS never hands one person's reference to
another. That does not make a reference unique to one person: a call crafted
outside the OS can choose the `ERR-` value of its own line. It cannot put any
other text in the line, every line names its person as the subject, and the
bound above limits how many lines one caller can write. So read each line's
subject.

**The reasons a line can carry.** One sentence per distinct cause. Several
can appear together, always in the same (sorted) order, so a line changes only
when what is behind it changes. `<id>` is a lender's bare user id, named only
for something lent to this person; no machine or key is ever named.

| Cause | Reason |
|---|---|
| no machine at all, theirs or lent (a registered machine that offers no model looks the same to the check) | `no machine of theirs or lent to them offers a model` |
| a revoked machine of theirs | `a machine of theirs is revoked` |
| a revoked machine lent to them | `a machine lent by <id> is revoked` |
| every model on their machines and the lent ones only makes embeddings | `the machines theirs or lent to them offer only embedding models` |
| chat models, none with structured output and an 8192 context on its machine | `no model on the machines theirs or lent to them has structured output and a context of at least 8192` |
| no app on their machines is allowed and signed in | `no app on their machines is allowed and signed in` |
| no API key at all | `no API key of theirs or lent to them` |
| a key of theirs that does not count | `their own key was refused by <vendor>`, or `their own key cannot be used` |
| a key lent to them that does not count | `the key lent by <id> is paused by its owner`, `... was refused by <vendor>`, `... belongs to someone who is no longer an active user`, or `... cannot be used` |
| a vendor whose calls this cluster sends to another address | `this cluster sends <vendor> calls to another address, so API keys cannot be used here` |
| no permission to the cluster's account | `may not use the cluster's account` |
| the permission, and no account set up | `may use the cluster's account, but none is set up` |

**What it does when it cannot tell.**

- A check that fails takes nothing away: the person keeps Ask. An outage is
  not evidence that they lack access, and the server refuses their model calls
  either way. A read the engine could not complete (a machine, key or grant
  read that failed) is an error, never an answer of "nothing set up". That
  includes the reads routing answers around: when the read of the machines
  lent to the person, or of the groups a machine is lent through, fails,
  routing keeps their own machines and carries on, and the check answers an
  error.
- A failed RE-check keeps the answer MemQL OS already has, either way, until a
  check succeeds.
- A line that could not be stored changes nothing for the person: they have no
  Ask, and the answer carries no reference.
- On the way in, MemQL OS waits up to three seconds for the first answer, so
  the desktop is drawn knowing whether Ask belongs on it. An answer that comes
  later removes Ask when it lands.

**Ask follows the same sources.** When a model call cannot be taken, Ask names
what is offline (their machine, a lent machine, a lent key, their key, an app)
and whom to ask, and offers Fleet only to somebody who can open it.

**Limits.** Apps are read from the person's registrations through
`workersForUser`, whose first page of 50 is all the check reads, so a person
with more than 50 registered machines has only the apps on the 50 most
recently written counted. Machines are not limited by it: they come through
the catalog's own reads of the person's machines and of every machine lent to
them, which page at 200. The check does not close MemQL's API, the SDK or
Cockpit to a person with no model access; the server already refuses their
model calls, and the rule is about MemQL OS. MemQL OS hides Ask and the server
refuses the call: hiding is not the enforcement. A key added in Settings
brings Ask at the next check, within 30 seconds. Profile > Ask, the page of
Ask preferences, stays listed for a person with no Ask. Code:
`component/memql/desktop_access.go`, `component/logstore/access_hold.go`;
client: `clients/os/src/chrome/CoreGate.tsx` (who enters),
`useDesktopAccess.ts` and `desktopAccessContext.tsx` (the check),
`clients/os/src/ask/AskProvider.tsx` and `chrome/Shell.tsx` (Ask). The design
records are
`docs/superpowers/specs/2026-11-25-who-gets-into-memql-os-design.md` for the
rule and `docs/superpowers/specs/2026-11-24-desktop-access-design.md` for the
check.

## Out of scope (deferred)

- **Per-concept ACL beyond `@rowAuthz`.** Today access is at the granularity
  of a construct's declared tier (`owned` / `granted` / `admin` / `public`)
  or, for an undeclared concept, whatever its own filters happen to gate on
  -- see [per-row-authz-audit.md](per-row-authz-audit.md) for what's
  declared today and what remains undeclared.
- **Writer-vs-reader enforcement beyond the ExecuteQuery handler.**
  A `reader` issuing a mutation over `ExecuteQueryMsg` is now refused
  with `PermissionDenied` by the coarse data-plane capability gate
  (`component/grpc/data_capability_gate.go`, memql#3179): the handler
  resolves the caller's role and asks
  `auth.CapableFor(ctx, subject, "create", "data")` before the engine sees
  the query. That gate is **partial by construction** -- it sits at the
  handler layer, so it covers `ExecuteQueryMsg` and nothing else, and
  its complete residual-bypass set is enumerated with reasons in
  `dataPlaneGateExemptions` (same file):
  - **`CallToolMsg` is not gated at all.** It can reach mutation-backed
    tools, but the gate is wired into `handleExecuteQuery` only, and
    proxied agent-node calls arrive as forwarded auth, so gating it on
    the caller's own data-plane capability would refuse that path.

  Constructs reached in-process -- automations, the logic runner, the
  planner loop, node bootstrap -- are likewise not covered, by design.
  It is also the COARSE half only: it answers "may this actor write at
  all", never "which rows".

  Requests whose complete data access is covered by organization guards
  defer to those guards (`OrganizationDataPlaneEnforced`). This includes
  the released Deployables directory in its `deployables` mode and website
  statistics: each handler reads sites/packages under the verified caller,
  and a requested organization or site only narrows those readable rows.
  An organization role therefore needs no global data grant to reach its
  own directory or statistics. The directory's `sources` mode retains the
  global gate because it also reads personal credential provenance. The
  exception matches each builtin's name and executor, admits only plain
  arguments, and does not cover mixed requests, logic or related-data
  projections. The scoped role's global data denial remains in force.
  `TestScopedDeployableReadsPassTheTransportGate` exercises the wire gate
  with a verified forwarded identity;
  `TestOrganizationCollectionReadRequiresTheGuardedExecutor` pins its bound.
- **Identity-merge UI.** If the same human ends up with two users
  (different emails), there's no merge tool. Avoid by using
  `primaryEmail` as the dedup key at registration.

## Related

- [user-provisioning.md](user-provisioning.md) -- registration modes,
  invitations, magic-link flow.
- [badge-operator-grant.md](badge-operator-grant.md) -- shared-terminal
  operator attribution: registered badges exchange into short-lived,
  role-ceiling-clamped class="badge" grants (memql#2513).
- [identity-service.md](identity-service.md) -- operator-side
  narrative.
- [docs/public/language/authoring-rules.md](../../language/authoring-rules.md)
- [docs/internal/planning/roadmap.md](../../../internal/planning/roadmap.md) -- deferred follow-up work.

## Testing role behavior

Owners and developers can open temporary test personas in MemQL OS. See
[Role testing](role-testing.md) for the allowed roles, session lifetime, and
production data boundaries.
