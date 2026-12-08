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
  fact that admin sounds privileged. Inside a client account it is no
  escape for a person the client boundary judges, and the tier's
  cluster-owner read arm does not apply to them there either
  ([Which rows](#which-rows)), except on an operator record (a kind of
  the pure cluster-owner tier) for a person whose STORED role is owner.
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
`v1:platform:site` carries the account grant, so a developer can write the
account-tied sites of the primary account and of every client account that
admitted them at a role that writes ([the client boundary](#the-client-boundary)):
any of those storefronts, live ones included, may be re-pointed at any store.
That is the same reach that already lets a developer pause, archive or delete
those sites, and it is accepted rather than overlooked. What bounds the stores is who makes them: every store row is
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

**Training carries one part only the owner role holds, `app:training/seed`**
(owner decision 2026-12-08). `execute app:training/seed` lets a person seed a
knowledge domain's corpus (`seedDomainContent`, `seedAllDomainContent`) or
train it by hand (`trainSpecialist`). Each of those spends model calls and the
cluster's embeddings and writes into a corpus other people's agents read, so
the part is seeded on owner alone, and the owner gives it to a person or a
group. No section is behind it. The engine's own training needs no part: a
domain's refresh cadence and a training request a person approved each open a
training run, and `trainSpecialist` recognizes such a run from what is stored
on it, provided it is called with the inputs the run was opened with. A run a
person derives from one (a fork, a branch, or a re-run that changes an input)
needs the part, as a direct call does.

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

A session signed in to an installed deployable is a token of its own kind: its
audience is the installation's with `:work`, and its `work_scope` claim names
the one Work destination it acts in. The audience and the claim must agree or
the token is refused, and a node that predates destinations refuses the
audience, so such a token is never read as a MemQL OS session
([Which Work destination a sign-in gets](sign-in-paths.md#which-work-destination-a-sign-in-gets)).
It is the person's own sign-in and carries their own role. It is not a place
to administer from: the acts reserved for a person in their own session
(`auth.RequirePersonSession`) refuse it and say to open MemQL OS.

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
| The UTCP endpoint | on every request |
| On the identity node: the `/me/*` handlers that need a signed-in person, the cards `/me/` and `/me/settings` draw from the caller's own row, the single sign-on fast path at `/authorize` and `/login`, the device approval page (`/device`), and the bearer routes that turn a token into something longer-lived: `POST /auth/badge/grant`, `POST /pair/codes` and passkey registration by bearer (`POST /auth/webauthn/register/*`) | on every request; identity verifies its own tokens and asks the same question with the claims it verified |

**Which credentials.** Only a person's own session: a JWT of class `user`. The
machine classes (`service_account`, `app_session`, `node`), a badge grant, a
role-test token and a PAT have no session row and carry no counter. They pass
this step untouched and stay bounded by their own lifetimes and their own
checks, as before.

The identity node is the exception. Nothing in front of its routes pins a
class to its surfaces, and every route there that asks this question acts for
the person the token names, so it refuses every other class first, including
one nobody has defined yet, without reading a row
(`identity.IsPersonsOwnSession`). A bearer route answers `403`
(`caller_class_rejected`, or the badge grant's own `terminal_class_rejected`);
a page sends the caller to sign in as it does a visitor with no token. A token with no `class` claim is a person's, because
every token minted for a person omits it, and is held to its rows like any
other ([identity-service.md](identity-service.md#what-ends-a-session-early)).

**What a failed check does.** Three outcomes, and the difference between the
first two is deliberate:

| The check finds | The caller gets | Why |
|---|---|---|
| The rows say no: session revoked, session unknown, person not active, token behind the counter | `Unauthenticated` on a stream, `401` over HTTP, with the reason (`session revoked`, `session not found`, `account not active`, `token revoked`) | A client answers this by refreshing. A refresh succeeds for a person whose role changed, who is back in seconds with the right role, and is refused for a revoked session or a deactivated person, who lands on sign-in |
| The rows could not be read | `Unavailable` on a stream, `503` with `Retry-After` over HTTP | It is never let through: that would make a revoked session usable whenever the database is slow. It is not `Unauthenticated` either: that tells a client its session is gone, and one slow minute would sign everybody out. A client retries `Unavailable` |
| A session no row holds | refused, as the first row | Every sign-in writes its row before the token leaves and nothing deletes one. A signed token with no row is a database restored behind live tokens, or a token that names no session; neither can be shown not to be revoked |

**On the identity node the check is each route's own, and a test holds it
there.** Identity verifies its own tokens, so no middleware stands in front of
its handlers. Its pages and bearer routes each call the same decision with
the claims they verified (`SessionStanding` in `component/identity/web`,
`sessionStands` in `component/identity/http`), and the admin gate and
`/admin/establish` ask the web one, because establish sets the token it is
given as the cookie the pages read. Five of them turn a token into
something that outlives it: the device approval page mints a new session for
another device, a pairing code is redeemed for a worker token, a passkey is a
new way into the account, a badge grant puts an operator on a shared
station, and `/admin/establish` makes the token the browser's sign-in on the
identity origin, from which single sign-on mints a session for each site the
person then opens. Three source gates fail the build on a function in one of
those packages that verifies a token and never asks about its session
(`TestEveryPageThatVerifiesATokenAsksWhetherItsSessionStands`,
`TestEveryBearerRouteAsksWhetherTheSessionStands`,
`TestEveryAdminRouteThatVerifiesATokenAsksWhetherItsSessionStands`). A JSON route answers a
refusal with `401` and one of `session_revoked`, `session_not_found`,
`account_not_active` or `token_revoked`, the codes an in-stream rotation
uses, and a check that could not be made with `503 session_check_unavailable`;
the badge grant keeps its own `terminal_*` codes. The device page bounces a
refused session to sign in, exactly as it does a signed-out visitor, so the
page still says nothing about a code to somebody who cannot approve it.

**It is wired once, and a node without it admits nobody.** The check is
installed on the verifier itself (`verifier.Verifier.SetStanding`, called by
`app.adoptVerifier`), and every surface above is handed that same verifier
and asks it. A verifier with no check installed refuses every person rather
than skipping the check. It used to be optional per surface: an interceptor
that compared the counter existed, as a variant no node installed, and the
session check was a separate middleware that the bff's two surfaces had and
the UTCP endpoint and in-stream rotation did not.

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

**The owner the edge names is checked, not believed.** The bff re-reads the
site row *under* that user and answers no site unless the row's own owner is
that user, compared bare (`readSiteAsOwner`, `app/transport_site_owner.go`, which
the access-code and calls surfaces share). The comparison is needed:
`v1:platform:site` admits a member of the site's account through its account
arm, so a row coming back is not yet the named user's. A site whose owner is a
primary person its client account does not count (nothing changes a row's
owner) reads as empty under that person; the bff then reads the account the
site records and reads the site again under the owner's borrow marked as
unattended work for that account, because the site's own work goes on in its
owner's name while that person reads none of it. The store is checked the same
way: it must be the site's own binding or its preview binding, so a stamp cannot
aim a row at somebody else's store.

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
| An HTTP request to the bff or the UTCP endpoint | at once |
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

#### Regression tests

| What it holds | Where |
|---|---|
| The decision, the two answers a failed check maps to, and that a verifier with no check refuses every person | `component/identity/verifier/standing_test.go` |
| The two reads over a real database: either spelling of the id, and a write on one replica read by another | `component/identity/session_standing_db_test.go` |
| A node's own HTTP middleware and stream chain: every token of a revoked session, every way of carrying a bearer, a role change, a deactivation, the gateway on a public prefix | `app/identity_http_middleware_db_test.go` |
| Two full nodes: a change through one ends a live stream on the other | `app/session_standing_replicas_db_test.go` |
| In-stream rotation, the timer, and the stream loop that can end a stream | `component/grpc/stream_standing_test.go` |
| The three sign-out messages, end to end | `component/grpc/revoke_handlers_db_test.go` |
| The UTCP endpoint | `component/utcp/http_standing_test.go` |
| Identity's own pages and badge grants | `component/identity/web/session_standing_test.go`, `component/identity/http/badge_grant_test.go` |
| Identity's own routes admit a person's own session and no other class: the `/me/*` pages, `/device` and single sign-on; the bearer routes; the admin gate; the PAT verifier's JWT path | `person_session_class_test.go` in `component/identity/web`, `component/identity/http`, `component/identity/admin` and `component/identity/pat` |
| Device approval, pairing codes and passkey registration, and that no route of either package verifies a token without asking | `component/identity/web/device_standing_test.go`, `component/identity/http/routes_standing_test.go` |
| The admin gate and `/admin/establish` admit only a session that still stands, and establish takes a token only from identity's own origin | `component/identity/admin/session_standing_test.go`, `component/identity/admin/establish_origin_test.go` |
| Identity's other pages take an unsafe request only from identity's own origin, MemQL OS's or a program: a sibling site holding a CSRF pair of its own changes nothing through `/device` or `/me/*` and finishes no sign-in through `/auth/magic-link/finish`, and no page on another origin reaches `/login` or `/auth/landing` | `component/identity/web/foreign_origin_test.go` |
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
- The stream's sign-out messages (`RevokeCurrentSessionMsg`,
  `RevokeSessionMsg`, `RevokeAllSessionsMsg`) read
  `authSessionsForSelfIncludingRevoked`, the caller's rows with dead ones
  included, and MemQL OS's Users app reads another person's through
  `sessionsForSubjectAdmin` (`update` on `principal`). Both key on the row's
  `subject`.
- **Sign-out reads every page.** Each of these reads pages at 50 rows, and
  every sign-out walks the cursor to the end: `/me/devices` and the stream's
  three messages reach a session however many newer rows the person holds. A
  read that cannot finish is an error and ends nothing; it is never answered
  from a shorter list. Before 2026-12-07 both took the first page as the
  whole set, so a session older than the newest 50 rows survived "sign out
  everywhere".
- **A person's id is stored in two spellings.** The sign-in that creates a
  person writes the id identity just minted, bare, as that first session's
  `subject` and as its first token's `sub`; every later sign-in writes the
  canonical `v1:identity:user:<id>`. The two `subject` reads therefore ask
  for both spellings of the id they are given, so the bare id a client sends
  and the canonical id a server holds answer the same rows. Before
  2026-12-07 they compared one spelling: "sign out everywhere" on the stream
  left the session a person signed up with standing, and the Users app
  listed only that one session. `authSessionsForSelf` keys on `userId`,
  which the engine stores canonical, and never had this fault.
- `MyAccessResult.session_id` names the session behind the current
  connection so a client can mark "this device" without decoding the JWT.

**Every new session mails the account** -- when, from where, and with what
(memql#4305). There is no action link in that message, deliberately: an
unauthenticated revoke link mailed to a shared mailbox is a
denial-of-service handle for anybody who can read the mailbox. The copy says
to sign in and revoke from the profile page. Refresh rotations never send
it; only a genuinely new session does. Audited
`sign_in_notification_sent`.

## The account a session acts in

**Push 1 of account switching records and carries this account; it does not
narrow access.** A person who belongs to two accounts still reads both, at the
same role and with the same apps as before. The client boundary, subscriptions,
write gates and cluster capabilities are unchanged. The OS account chooser,
dock name and Profile account list are Push 2, forwarded/work account binding is
Push 3, and authorization narrowing is Push 4.

### Recorded outside the token

Two plain PostgreSQL tables hold the state (`20261201100000_session_account`):

- `session_account` has one row per sign-in session, keyed by the bare
  `v1:identity:authSession` id carried as the token's `sid`. It records the
  person, the bare account id (empty means no account), how it was set
  (`default`, `chosen` or `door`), when, and the last node that wrote it.
- `account_last_used` has one row per person and remembers their last account
  for the next sign-in. Accepting an account invitation also writes it.

The account is neither a token claim nor a field on `authSession`. A refresh
keeps the same `sid` but rewrites the session row; during a rolling deploy, an
older identity node would reject a rewritten row carrying a field its concept
does not declare. A separate table leaves that path untouched. Neither table is
exported or backed up as data: a restored cluster defaults each session again.

### Defaulted, chosen and switched

At the first request that finds no `session_account` row, the engine writes one
from the first applicable rule:

1. the account of the live front door the request came through, when the person
   is in it, written as `door`;
2. the person's last account, while they are still in it and it is active;
3. their only account;
4. the existing `CallAccount` rule;
5. no account.

Rules 2 to 5 write `default`. A row whose account the person has left, or whose
account was archived, is reset by those rules on the next read. The later
`account_left` stream close is part of Push 4, not this one.

`myAccounts` lists the caller's active accounts and the role each gives them.
`accountSwitch(accountId: ...)` moves the caller's own session. Both are
builtins on the existing stream, not new HTTP routes. Both require a person's
own session with a `sid`; a badge, app session, forwarded actor or operator
credential cannot switch it. A switch is allowed only into an active account
the person is in, and writes the session row and last-account preference in one
transaction.

A successful choice attempts one `v1:identity:authActivity` row with action
`account_chosen` when the previous row was absent or `default`, and
`account_switched` otherwise. Its `detail` carries `fromAccountId` and
`toAccountId`, and `sessionId` names the session. A refused switch attempts one
`v1:identity:auditEvent` with action `account_switch_refused`, category
`authorization`, outcome `blocked`, and reason `not_in_account`; it announces
nothing.

These records are written after the switch commits and do not roll it back. If
an activity or audit write fails, the failure is logged **and returned to the
caller** rather than hidden. The session still switches, and the client can
retry; an ambiguous storage failure can leave a row whose response was lost.

### Announced and bound where the session is served

After the switch commits, the engine publishes
`sessionaccount.changed.<bareSid>` with the dedicated
`KindSessionAccountChanged`. A broadcast routing rule carries it to every node
type; receivers require both topic and kind, so an authored DSL publish on the
same topic cannot close a stream. Every receiving node drops its memo for that
session, and the gRPC server closes that session's open streams with
`account_switched` (gRPC `Aborted`, the `memql-close-reason` trailer, and
WebSocket close code 4001). The stream that made the switch is allowed a short
bounded drain for its in-flight reply. A busy stream also re-reads the row at
most every two seconds as a missed-announcement backstop; an idle stream reads
nothing.

The account is bound by `sid` at every entry point that serves the session:

- at stream open, into every request context the stream builds;
- again at an in-stream token rotation;
- on the bff's person-scoped HTTP routes, including the Library's byte routes
  and the account export download;
- on UTCP manual discovery and tool calls.

Stream open and rotation read through `SessionAccountFor`. HTTP and UTCP use a
bounded two-second per-node memo, which the announcement invalidates. A failed
read binds no account, is logged, and is not cached, so the next request tries
again. On an account front door, the edge strips any client-supplied door
header and stamps its own. The engine accepts that stamp only when it matches
the account resolved from the request's actual host. A native
`api.<reservedName>` request reaches the BFF directly and resolves the same live
door from its host alone.

New rows follow the bound account through `CallAccount`, and organization-owned
writes use it as their default organization. This is stamping, not narrowing:
Push 1 does not reject a write merely because it names another account.

### Retention

A daily engine pass on the identity replicas removes `session_account` rows
whose latest `authSession` version has been ended for at least **24 hours**:
revoked, past `expiresAt`, past the configured idle limit, or past the
configured absolute maximum. The absolute rule uses `firstAuthenticatedAt`,
falling back to the session row's `createdAt` as refresh does. The safety window
keeps a refresh racing the expiry boundary out of deletion, and a latest-version
fence in the `DELETE` skips any candidate whose session version advances during
the sweep. One replica holds a transaction-scoped PostgreSQL lease at a time; a
crashed holder releases it automatically. Missing or malformed session data is
kept rather than treated as ended, and `account_last_used` is always preserved.

Regression coverage lives in `component/memql/session_account_db_test.go`,
`component/memql/account_switch_builtin_db_test.go`,
`component/grpc/session_account_stream_test.go`,
`component/grpc/session_account_hop_test.go`,
`component/utcp/session_account_test.go`, and
`component/memql/session_account_retention_db_test.go`. The hop test uses two
real nodes, real event bridges and loopback NodeService streams; it is not a
single-node substitute for the cross-replica path.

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

For a person's own session, `MyAccessResult` also reports:

- `session_account_id` (field **15**): the bare account id the connection acts
  in. Empty means no account, or a credential with no session.
- `session_account_set_by` (field **16**): `default`, `chosen` or `door`.
  Empty means no session account is bound; a bound session in no account has an
  empty id with `default` here.

These are the engine's answers for this connection, not something a client
composes from its account list or decodes from a token.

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
receives, from outside the account too. Nobody manages a client account's people
from outside it: inside it a primary person has exactly the role the account gave
them, their primary rank adds nothing, and a role in one client account is no role
in another (client approval, [the client boundary](#the-client-boundary);
`TestAPrimaryDeveloperManagesAClientAccountOnlyOnceAdded`,
`TestInsideAClientAccountThePrimaryRankAddsNothing`,
`TestARoleInOneClientAccountIsNoRoleInAnother`). The primary account's role and
membership rules remain unchanged (`TestAccountHierarchyStaffRuleStaysOffThePrimaryAccount`).

A client's own owner and lower managers can invite people, organize custom groups
and distribute only the apps assigned to that account, and can place primary
staff in it directly ([Who may place whom](#who-may-place-whom)). Managers may
change only people below their own account role; ownership has a separate
transfer action, which the account's owner takes or the primary owner takes in
their place ([Replacing the owner of a client account](#replacing-the-owner-of-a-client-account)).
Client roles grant no cluster role.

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

- on the primary account, the cluster owner alone: a membership change there
  rewrites the person's cluster role;
- on a client account, only one of its own managers, Admin and above by the
  role the account gave them. Being the cluster owner or a primary developer
  gives nobody a way in from outside
  (`TestAPrimaryDeveloperOutsideAnAccountCannotAddItsPeople`). A manager who is
  also a primary developer or the cluster owner places anybody already on the
  cluster, primary staff included, at a role below their own
  (`TestAPrimaryDeveloperInTheAccountPlacesStaffBelowThemselves`);
- any other manager of a client account, judged by the role the account gave
  them and never by a cluster role, places only **primary staff**:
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

### Primary staff are in the accounts that admit them

Until client approval, every unscoped cluster operator at admin rank and above
was a standing member of every account-kind group, by rule and with no row.
**That rule now holds only for the cluster acting for itself**: the operator
credential and the server's own actors, whose scope still lowers to "any tied
row" (`TestTheClusterActingKeepsEveryAccount`). A person on the primary side
reaches the primary account and the client accounts that admitted them, read
from rows on every request ([The client boundary](#the-client-boundary);
`TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn`).

The **account rows themselves** are administration, not the account's data, and
keep their own line: staff (developer and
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
  nothing a client sends sets it. Somebody outside the account cannot write its
  memberships through account access management (`account_access_refused`),
  and a membership written for a primary person by any other path from outside
  does not count, because authority over the account is not the account's
  consent (`TestAMembershipGivenFromOutsideTheAccountDoesNotCount`,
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
`TestALifecycleRemovalDropsTheApproval`). An edit from outside the account is
refused, and nothing is written; the writer underneath still keeps what the
account approved for an edit that does not raise the role, and leaves the
membership uncounted for one that does, so an approval is never widened from
outside (`TestAnOutsideEditKeepsWhatTheAccountApproved`,
`TestAnOutsideEditCannotWidenAnApproval`,
`TestAnOutsideEditKeepsThePreviousOwnersPlace`).

The answer has two forms: `inAccount` over one loaded account, and
`clientAccountRoles` (`component/memql/client_accounts.go`) for every client
account at once, read from rows on every request, so a place given on one
replica is seen by the next request to another
(`TestTheResolverAgreesWithTheAccountState`,
`TestAPlaceGivenOnOneReplicaIsSeenByTheOther`).

### What client approval changes

Client approval is step 1 of the 2026-11-28 design record
(`docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md`).
Its first half added the records and rules below; its second half is the
boundary, which limits primary staff to the client accounts they are in
([The client boundary](#the-client-boundary)). With the first half:

- Primary staff who are in a client account read that account's own
  `v1:accounts:account` row
  ([Primary staff are in the accounts that admit them](#primary-staff-are-in-the-accounts-that-admit-them)). For an admin the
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
  so it is the primary owner, who stands in, that hands it to the client:
  changing a client account's owner is its owner's or the primary owner's to
  make, and never names primary staff
  ([Replacing the owner of a client account](#replacing-the-owner-of-a-client-account)).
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
  `TestManagingAClientsGroupsIsDecidedAboutThatClient` pins the client case,
  `TestManagingAGroupOfNoAccountIsDecidedByTheGroupsOfNoAccount` the group of
  no account).

### The client boundary

A client's data belongs to the client. **Primary staff reach the primary account and
the client accounts that added them, and no other client's rows.** The cluster acting
for itself, the operator credential and the server's own actors reach every account;
the operator credential is how the cluster is operated and is as powerful as the
database password, which is stated here and not solved
([operator credential](operator-credential.md)). The boundary is on from the release
that carries it, with no switch. The rule is
`component/memql/client_boundary.go`; its file header is the reference for how each
read and write path asks it.

#### Who is judged

One function decides whom the boundary applies to (`humanContentOperator`), in four
steps:

1. **Not a person** (no actor, the cluster acting for itself, the anonymous actor, a
   connector): not judged.
2. **An actor that acts for no person**: every id under `system:` and `cluster:`, the
   operator credential's (`cluster:operator`) among them, and the local development
   shim: not judged.
3. **A context whose role is not provably the person's own signed-in session** (borrowed
   authority, an actor the server built, an HTTP route's actor built from a token's
   claims, a forwarded hop, a badge, a role test): judged by the person's STORED role,
   read once per request, or by an operator's role on the context that is no stand-in,
   so a token minted before a demotion is still judged. A read that fails judges, and a
   person judged that way reaches no account but the one their work is marked for, not
   even the primary account.
   A person who holds the non-operator role their own sign-in read is never asked and
   costs no read.
4. **Otherwise**, the role their own sign-in read off their user row: judged when it is
   unscoped at admin rank or above.

Tests: `TestWhoTheBoundaryJudges`, `TestWhoTheBoundaryJudgesWhenTheContextIsNotTheirSession`,
`TestAStaleOperatorRoleOnTheContextIsStillJudged`, `TestAFailedRoleReadOpensNothing`,
`TestBoundaryMayJudgeIsTheJudgedTestWithNoRead`, `TestAPersonsOwnSessionReadsNoStoredRole`.

#### Which rows

**The predicate, in one sentence:** on a kind whose rows record an account, a judged
person reaches a row whose account is absent, is the primary account, or is an account
in their allowed set (the primary account, the client accounts that placed them, and
the account their work is marked for), or that is their own row. It is AND-ed onto the
read in SQL and asked of every row on its way out, so a page is never cut after it was
fetched, and both halves read one lowered expression (`TestTheBoundarySqlMatchesTheRowGate`,
`TestAPageOfAKindWithAClientsRowsComesBackFull`, `TestTheLoweredBoundaryHasTheStatedShape`).

- **A row with no account is untouched by the boundary**, and so is the primary
  account's (`TestRowsWithNoRecordedAccountReadAsBefore`,
  `TestPrimaryAccountRowsReadAsBefore`). Rows with no account have a rule of their
  own ([Rows with no account](#rows-with-no-account)).
- **A person's own row is never hidden from them.** On a kind whose owner is a named
  field and that is not an organization's (notes, Library files, shares they made,
  their goals and work, a preview they opened), the row that names them
  passes whatever account it records, for reads and for edits in place
  (`TestAPersonsOwnRowStaysTheirsWhateverAccountItRecords`,
  `TestAPersonEditsTheirOwnRowWhereverItIsRecorded`). It does not let anybody file a
  new row under a client account they are not in.
- **An organization's row, built or record, is the account's whoever it names.** A
  site, a package, a pipeline, a campaign and the records of what happened (deliveries,
  runs, deployments) are never a person's own row, and neither is the server's record
  of a site (a call's rooms, keys and history, an access-code visit). So a person who is
  not in the account does not read one in their own session, although it names them
  (`TestARecordAPersonMadeInAClientAccountIsNotTheirOwnRow`,
  `TestTheRowsThatFollowAnOrganizationRowAreClassified`).
- **No other route opens such a row**: not the cluster-owner arm of a person's own
  rows, not rank, not the developer read floor of pipeline runs or of a store, not the
  account grant (`TestTheClusterOwnerEscapeDoesNotOpenAClientsRows`, `TestRankDoesNotOpenAClientsRows`,
  `TestTheAccountGrantDoesNotOpenAClientsRows`,
  `TestAPrimaryDeveloperWithNoPlaceStillReadsNoClientStore`). The one exception is the
  owner role's operator records, below.
- **Writes are judged twice.** The stored row is asked the read's question ahead of the
  write guard's escapes, and a Viewer of the account changes none of its rows but their
  own; the row about to be stored must record only accounts the caller is in at Member
  or above. Internal origin lifts neither, because the actor is still the person
  (`TestAPrimaryPersonCannotEditAClientsRowThroughTheClusterOwnerEscape`,
  `TestAPrimaryPersonCannotCreateARowInAClientAccountTheyAreNotIn`,
  `TestAPrimaryPersonCannotMoveARowIntoOne`, `TestAViewerOfAClientAccountCannotChangeAnyOfItsRows`).
  The owner role's operator records are the exception, below.
- **Inside a client account the cluster-owner tier opens nothing more**, but for the
  owner role on its operator records (next point). For a judged person, on a row
  recorded under a client account, the tier's cluster-owner read arm and the write
  guard's cluster-owner escape do not apply, so the primary owner a client placed reads
  and changes what the account's own member at that role reads and changes: not
  another member's private folders, files, notes, beliefs or work. On the primary
  account and on rows with no account both apply as before, and the cluster acting for
  itself, the operator credential and server code stamping internal origin are
  unchanged. The rule covers a person's own agenda, booking hours and bookings too,
  which are outside the boundary's kinds: an owner-role person no longer rewrites a
  client member's agenda by its id
  (`TestAPlacedPrimaryPersonReadsWhatAClientsOwnMemberAtTheSameRoleReads`,
  `TestAPlacedPrimaryPersonChangesWhatAClientsOwnMemberAtTheSameRoleChanges`,
  `TestTheClusterOwnerArmsKeyMovesWithTheJudgedAnswer`).
- **The owner role keeps the operator records** (the owner's decision, 2026-12-01). An
  operator record is a kind of the pure cluster-owner tier, `@rowAuthz(clusterOwner)`
  with or without a read floor, whose rows record an account: a Shopify store and the
  data mirrored from it, the commerce records (quotes, credit limits and the like), a
  campaign's send jobs and suppressions, an account's front door and custom domains.
  For a person whose STORED role is owner, those rows are not cut, held or placed by
  the boundary in any account, whether or not a client admitted him and at whatever
  role it gave him, a Viewer's included: he reads them, changes them and files new ones
  as on the primary account, and the tier decides. Nobody else gains anything: a
  client's people's own rows hold him to the role the account gave
  (`TestAtEveryPlaceTheOwnerHoldsOnlyItsRoleOnAMembersPrivateRow`), a primary
  developer's or admin's read floor stays under the boundary, and a client's own people
  reach none of these rows (`TestAClientsOwnOwnerReachesNoOperatorRecord`). The role is
  read from his user row once per request, in his own session too, never off his
  session or token: a person demoted from owner whose session still says owner gets
  nothing, and a read cached while he was the owner is not served to him after
  (`TestTheOwnerRoleReadsAndChangesAClientsOperatorRecordsWithNoPlace`,
  `TestTheOwnerRolePlacedAsAViewerStillReadsAndChangesThem`,
  `TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing`,
  `TestTwoReplicasAgreeOnTheOwnerRolesOperatorRecords`). This holds until a person
  chooses the account a session acts in; then signing in to a client account holds the
  owner to that client's role on everything, operator records included.
- **Nothing changes owner.** On an organization's row recorded under an account, the
  engine puts the stored owner back on every write, whoever writes, the cluster itself
  included, and a deployable's paid call keys, a package's source credential, a
  pipeline's machines, an email rule's arming and a package's email sync all rest on
  that owner staying who it was. So a built row can name somebody the account removed,
  or somebody nobody placed, and that is a normal state
  (`TestNobodyChangesTheOwnerOfAnOrganizationRow`; the list is
  `component/memql/account_built_kinds.go`).

#### Unattended work

The server acts for a client's row in its owner's name: a shopper's form, a pipeline's
run, a campaign's send. Judged as that owner, the work would stop whenever the owner is
not in the account. So **every place the server acts for a client's row in its owner's
name marks the work as unattended for the row's account**, and a judged person's
allowed set gains that account for that work (`TestUnattendedWorkReachesItsOwnAccount`).

- **The mark belongs to one borrow.** It records who the actor is when it is set, and
  holds only while that person is still the actor: the borrow comes first and the mark
  wraps it (`TestTheMarkHoldsOnlyForThePersonItWasSetFor`). A request resolves one
  account scope per mark (`TestAMarkAddedInsideARequestIsSeenByItsScope`).
- **Each component marks in one function**, and the account it names is read off a row
  in the same call, signed into a link the server made, or read by the engine itself
  (`RecordedAccountOfRow`). What the mark is and why is `component/auth/unattended.go`;
  which functions mark, which functions their callers go through to get the same marked
  borrow, how many call sites each has and why is the gate's list,
  `TestOnlyTheServersOwnEntryPointsMarkUnattendedWork` (`unattended_callers_test.go`).
  This page keeps no second list.
- **What one person asked for, for themselves, is not marked, on purpose**: a single
  send made by hand, their own authored automation, an agent, a goal or a preview of
  theirs. Such work is judged as that person.

#### Open streams and authored automations

An open stream follows a place given or taken within two seconds on every replica: its
answers are read from rows, as every request reads them, and kept for at most two
seconds while events arrive (`TestAStreamStopsDeliveringAClientsRowsWhenThePersonIsRemovedOnAnotherReplica`,
`TestAStreamStartsDeliveringThemWhenThePersonIsAdded`,
`TestAStreamReadsMembershipAtMostOncePerWindow`). A stream a person's own sign-in
opened is judged as their own session (`TestAPersonsOwnStreamIsTheirOwnSessionAtFanOut`).

An event hands an authored automation a row's fields only when the row passes the
boundary for the automation's owner, or is recorded under the account the automation
belongs to; the same two-second window applies on every replica
(`TestAnOutsideAuthorsAutomationIsNotHandedAClientsRow`,
`TestAnAutomationOfAClientAccountKeepsReceivingItsRows`,
`TestBeingAddedOpensTheGateOnAnotherReplica`). Nobody the boundary does not judge is
affected, so a client's own member still receives fields of rows their tier would not
admit, as before (`TestAClientsOwnMembersAutomationIsUntouched`).

#### What a deploy does now

1. The boundary is on. There is no switch.
2. Nothing the server does for a client stops: every place it acts for a client's row
   in that row's owner's name is marked.
3. Primary people read only the client accounts they own or were admitted to. A
   primary person no client account has admitted, and who owns none, has the primary
   account only, whatever they built elsewhere.
4. The cluster owner opens Accounts, reads the preview under Client approval and runs
   it ([The one-time pass](#the-one-time-pass)). From then on the places primary people
   already had count, and whoever built something in a client account and had no place
   there is in it as a Developer.

Until the cluster owner runs it, a primary developer who built a client's site cannot
open it. Nothing in the product prompts the cluster owner to run it, so the notes of
the release say it first.

#### What stops, and what keeps running

Each line has its test in the design record's list, "What stops, what keeps running,
and what was decided for you"
(`docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md`),
where the questions put to the owner are listed too.

**Nothing changes owner.** A site, a package, a pipeline, a campaign or a rule keeps the
owner it has, also when that person is removed from the account. A deployable's paid
call keys, bookings and calls are kept under its site's owner. A package fetches its
source under its owner's own credential. A pipeline's fleet steps run on its owner's
machines. Only an email rule's owner may turn it on. A package's email sync takes a new
version of a template or a brand kit as a person's edit. A removed person reads none of
it in their own session.

**Keeps running**, although the person it is done for is not in the account, each
because it is marked:

- a shopper's form, an access code and a call on a client's deployable, from the first
  read of the site on;
- a pipeline: its runs open, finish, are cancelled and taken over, its heads and
  timings are saved, its notifications are sent, its old files are retired;
- a package: its automatic deploys, and the record a manual deploy opens;
- email: a campaign's send, a series, a journey, a newsletter's welcome, a rule's firing
  and its breaker's record, the mail a rate limit held back, the record of a provider
  bounce, the count of opens and clicks, an unsubscribe link and a recipient's pages in
  mail already sent;
- an automation recorded under a client account keeps receiving that account's rows;
- a wholesale application is still approved, linked, mailed and accepted;
- a review is still requested, and a reviewer's data can still be erased;
- a share's notice is written for a recipient who may read the file.

**Refused, on purpose**: what one person asked for, for themselves, once they are not
in the account.

- A single send they made by hand is not retried.
- Their own authored automation is not handed the account's rows, and anything done in
  their name that is not marked reads none of them and writes none there.
- The site preview's order observation.
- An agent, a procedure replay or an app session acting for them.
- Work they started while acting in the account stops at its next step.
- A direct share of the account's file with them is refused; a group share leaves them
  out; a file shared with them stops opening.
- A transfer of a leaver's rows skips the rows of a client account the person running
  it is not in, or is a Viewer of, and says which; it also says which organization rows
  the engine kept, and none of them moves ([Ownership transfer](per-row-authz-audit.md#ownership-transfer)).

**Limits, known and not solved.**

- What only a row's owner can do stays the owner's, and the owner may be outside the
  account: turning an email rule on, or off and on again; a pipeline's owner-keyed
  lists, the machines its steps run on and every pipeline act a person takes (cancel,
  re-run, run latest, a release, allowing a channel, its files and old logs); connecting
  or changing a package's source, and hiding or restoring a repository in the source
  chooser; a calls deployable's paid keys; a Shopify store's connection; a store's
  wholesale settings, which stay tied to a site of the same owner. The account's people
  edit such a row through the account and cannot do these.
- A rule therefore keeps running in its owner's name, and nobody else can turn it off
  and on. Its owner can still fire it through a borrow that is not their own signed-in
  session, such as their agent.
- A send made by hand that names a rule is retried as the rule's mail.
- A campaign send that its owner queued or scheduled before the account removed them
  still goes out: the job names the campaign's owner, not who pressed Send.
- The wholesale backfill reports an application whose owner is outside as not tied.
- An unsubscribe link from before links carried their account, signed by a person
  outside, records no opt-out.
- A primary person who is not in an account still reads and edits their OWN rows
  recorded there: notes, Library files, shares they made. Once account recording is on
  they cannot add a new one there, such as a new step of their own work or a new share
  of their own file; renewing a share they made still works.
- A call's records follow their site, so a primary builder outside the account cannot
  read them; a site preview stays its maker's own.
- A recipient the account removes keeps their share notice listed until the share ends.
- Nobody is in an archived client account, so export it before archiving it: after
  that no person passes the export and row tools' account check, only the cluster
  acting for itself and the operator credential ([Account export](../account-export.md)).
- A read of a row as it was at an earlier time is judged by the version it returns, so
  a row's history from before it moved into a client account stays readable.
- A mesh hop does not carry the mark: work forwarded to another node is judged there as
  the person it carries, by their stored role.
- A person promoted to primary staff is not judged until they sign in again; a demoted
  person's open stream is judged by the operator's role it still holds.
- A run that started before a removal keeps the fields of the row that started it.
- A linked calendar key on a site whose owner is outside the site's account reads as
  not active, and its bookings do not count toward that person's busy time; for a call
  room filed before account recording began, its media saves after the first go
  unmarked until the assignment job records the room's account ([Calls](../calls.md)).

#### The limit

**Inside a client account the role the account gave binds a primary person, and their
primary rank adds nothing**, the owner role's operator records apart
([Which rows](#which-rows)). The account's app list and their app assignment do not
bind them: a placed primary Developer opens every app their cluster role holds, even
in an account whose list is empty, while a Viewer holds no verb but `read`
(`TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds`,
`TestThePrimaryOwnerAddedAsAViewerCannotWriteInThatAccount`). The grants of the
account's own groups bind them in decisions about that account, as they bind its own
people, and nowhere else ([How a decision is resolved](#how-a-decision-is-resolved)).
A primary person outside the account is barred from every decision about it
(`TestAPrimaryPersonOutsideIsBarredFromEveryDecisionOfThatAccount`). Whether a client's
app list should also limit primary staff is the owner's to decide.

On the account's rows the tier's cluster-owner arm and escape do not apply to them
([Which rows](#which-rows)), but for the owner role on the operator records, and three
reaches that name a rank or a create rather than the cluster owner remain, stated and
not decided. The read floor: primary staff at developer rank and above whom the
account placed read its store rows and its pipeline runs from the developer floor, a
peer Developer's runs included (`TestAReadFloorStillReachesInsideAClientAccount` for
the store; the runs have no test); the owner role reads the store anyway, as an
operator record. The developer-peer privacy of the account arm does not bind the owner role,
so the primary owner the account made a Developer reads a peer Developer's rows the
arm shares (no test). And a create: a judged owner the account made a Member or more
can still file there, through the raw insert, a row naming another person as its
owner, which they then neither read nor change; and a demoted owner whose session
still says owner, placed at Member or more, can file there a row of a kind the tier
gives to the cluster owner alone, which he then neither reads nor changes, because the
tier's create admission reads the role on the context (no test).

#### The other ways in

Each route that did not pass through the row rules asks the same question.

- **Administering a client account from outside it (D14).** Primary staff outside still
  create it, edit its name, contact and domain and archive it, primary developers and
  the primary owner set its app list, and the primary owner also sees its people,
  read-only, and replaces its owner. Adding or
  removing its people, its groups, the apps given to its people and its invitations are
  its managers', refused `account_access_refused` to anybody else
  (`TestPrimaryStaffStillEditAndArchiveAClientAccount`, `TestPrimaryStaffStillSetAClientAccountsApps`,
  `TestThePrimaryOwnerStillSeesAClientAccountsPeople`,
  `TestAPrimaryDeveloperOutsideAnAccountCannotAddItsPeople`). An owner invitation is the
  exception: only the primary owner withdraws it, from the roster when he is one of the
  account's managers and through identity admin otherwise
  (`TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitationFromTheRoster`).
- **Joining by domain**: a primary person turns it on only as a manager of the account
  (`account_domain_join_refused`; `TestJoiningByDomainNeedsAManagerOfTheAccount`).
- **Export, the inventory, its rows and row moves** need the person to be the
  account's Owner or one of its Developers ([Account export](../account-export.md#who-may)).
- **A role test** of a client account's role needs the tester in that account
  ([Role testing](role-testing.md)).
- **A sign-in credential** for a person in a client account (an enrolment link, a new
  recovery key, a reset of their sign-in policy): a primary person mints one only as a
  manager of every client account that person is in (`client_account_not_managed`), and
  nothing is minted when that cannot be read
  (`TestMintingForAClientsPersonNeedsTheirAccountsManager`,
  `TestAnUnreadableAccountMintsNothing`).
- **An invitation** into a client account: a primary person issues one only with a
  role in that account above the one it gives, so one outside it is refused by
  that rule before any group is read (`account_invitation_role_refused`;
  `TestAnInvitationCannotGiveARoleAtOrAboveTheInvitersOwn`,
  `TestTheEnginesRefusalRefusesAnAccountInvitation`). Every group of the account
  it carries is asked the manager's question once more, from the account's rows
  (`client_invitation_refused`); after the role rule it refuses only when those
  rows answer differently from the roster just read, which a read that fails
  between the two produces, or an engine that cannot answer
  (`TestAnInvitationIntoAClientsGroupNeedsItsManager`). One that primary staff
  issued from outside before these rules places nobody when it is accepted
  (`account_invitation_refused`;
  `TestAnOldInvitationFromOutsideTheAccountPlacesNobody`,
  `TestTheOwnerRemovingAnIssuerEndsTheirPendingInvitations`). The one exception
  is an Owner invitation, which the primary owner sends from outside
  ([An invitation into an account](#an-invitation-into-an-account);
  `TestOnlyAnOwnerInvitationsOwnGroupSkipsTheManagersCheck`).
- **Grants** to a client account's group or person, and reading that person's access,
  are its managers' ([Who may write one](#who-may-write-one), [The reads](#the-reads)).
- **A client account's people list** (`groupPeople`) is shown to its managers and the
  primary owner only, and Fleet's share directory names no group of a client account
  the caller is not in (`TestGroupPeopleOfAClientAccount`,
  `TestTheShareDirectoryNamesNoGroupOfAClientTheCallerIsNotIn`). Both rules are for
  the people the boundary judges: a client's own people, a role scoped to one
  organization and the operator credential are answered as before client approval
  (`TestGroupPeopleIsAsBeforeForPeopleTheBoundaryDoesNotJudge`,
  `TestTheShareDirectoryIsAsBeforeForPeopleTheBoundaryDoesNotJudge`).
- **A Library share** of a client's file stops at the boundary
  ([Library](../library.md)).
- **A run's trace** is read only by whoever may read the run, and an unreadable run
  answers as an unknown one (`TestATraceIsReadOnlyByWhoeverMayReadTheRun`).

#### What it costs

Not measured at production's size. A judged person's request reads where they are
placed (their user row, every account row, their own memberships and the groups those
name), cache hits included, and off their own session their stored role, which the
owner role's own session reads too, once per request, for the operator records; a decision
about a client account loads that account's state over one directory read per request;
a judged stream reads where its person is placed once per two-second window while events
arrive. Measure statements and time per read for a judged caller, before and after, on
a database shaped like production's before the release. The design record's second-half
decisions carry the measured counts.

### Rows with no account

Step 3 of client approval takes access away and gives none. On top of a kind's own
rule, a row of an account kind that the account assignment job has judged and left
with no account (a **leftover**) is read and changed only by the person the row names
as its owner, by the primary owner and by the cluster acting for itself (design D5
and D16; `TestALeftoverRowIsReadOnlyByItsOwnerThePrimaryOwnerAndTheCluster`,
`TestALeftoverIsChangedOnlyByItsOwnerThePrimaryOwnerOrTheCluster`). Everybody else
is bound in every session: another person holding the owner role, primary staff, a
client's people, and work borrowed in anybody else's name. Internal origin lifts
nothing.

- **Which rows.** Engine-managed kinds whose rows the cluster does not provide for
  everybody: notes, Library folders and files, goals with their runs and steps,
  attachments, a store and its mirror rows. Not a stated kind (a site, a campaign),
  not a shared kind or what follows one, not a cluster-wide kind (nodes, sessions,
  audit events, logs, whose operator screens keep their role rules), not a public
  kind, and not a kind whose parent the row's id decides (Library artifacts and
  shares, outbox entries). The list and its tests are in
  [per-row-authz-audit.md](per-row-authz-audit.md#rows-with-no-account-client-approval-step-3).
- **Which of their rows.** Only once account recording is on and the job has
  finished a pass of the kind, and then only a row whose newest version is older
  than the job's last look, less a minute: a row written since may still be
  assigned, and reads and writes as before (`TestARowTheJobHasNotJudgedReadsAsBefore`,
  `TestARowTheJobHasNotJudgedIsWrittenAsBefore`). A leftover is a row waiting on a
  parent, one whose parent is a stated row with no account or is in conflict, one
  in conflict itself or left out by somebody deciding its conflict, or one whose
  owner is a person in no account whom the day-one list does not name
  ([People in no account](#people-in-no-account)).
- **One answer.** The SQL scan, the row gate and the write ask one expression, so a
  page comes back full and a read and a write agree about a row
  (`TestAPageOfAKindWithLeftoverRowsComesBackFull`, `TestTheWriteAndTheReadAgree`).
  Live subscriptions do not ask it: a live event is a version written now, which
  the rule admits anyway.
- **What to do with one.** Accounts lists the rows in no account for placing
  ([Account export](../account-export.md)); placing a row records an account on it,
  and the rule no longer applies to it.

**Limits.** A kind whose tier names no owner field (an attachment, a campaign's send
job, a Shopify mirror row) has no owner arm, so only the primary owner and the
cluster read its leftovers, its author included
(`TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly`). An edit by somebody the rule
admits re-opens a leftover until the job's next pass, about a minute later. A node
held by `MEMQL_ACCOUNT_STAMPING_ACTIVATE=false` applies none of this, so a hold on some
replicas and not others answers one leftover two ways. Every pass of a covered kind,
about once a minute, makes each node evict that kind from its result cache; not
measured at production's size.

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
(the site, the package and the campaign kinds, and an event of a client
account's shared calendar, whose author never changes;
`organizationOwnedConcept`,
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

The whole-user row transfer meets the same rule. It writes such a row, reads
it back, and lists it among the rows it left (`owner_kept`), never as moved; it
still stops part way on an organization's row that has no account
(`TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner`,
`TestARowTheEngineKeptIsReportedAsNotMoved`;
[Ownership transfer](per-row-authz-audit.md#ownership-transfer)). How
ownership should move, kind by kind, is not decided and not built.

A primary person a client account removed reads none of that account's rows in
their own session, what they built there included, while the server's own work
for those rows keeps running in their name because it is marked
([The client boundary](#the-client-boundary)).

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
cluster owner starts it, and nothing else does**: Accounts > Client approval
shows what a run made now would do (`clientApprovalPreview`, one read-only
transaction, no lock and no write) and runs it (`clientApprovalRun`). Both
builtins require `execute app:accounts/approval`, seeded on the owner role
alone, and their handlers (`integrations/accounts/approval.go`) also require
the caller's own signed-in session and a stored role of owner, so a role
authored and given the part, a badge, an app session or a call inside a run
is refused (`TestOnlyTheClusterOwnerPreviewsAndRunsClientApproval`). A run
must be confirmed with the word `run`. No runner, automation or boot step
calls the pass (`TestNothingStartsThePass`).

The preview and the run make one decision: the run makes it again under its
locks, from the rows read there, and writes exactly what it answered, so a run
does what the preview showed unless rows changed in between, and its answer is
what it wrote (`TestThePreviewWritesNothingAndTheRunDoesWhatItShowed`,
`TestTheRunSeesAChangeMadeAfterThePreview`). The plan also names the active
primary people who will be in no client account afterwards: the people the
boundary leaves with the primary account alone until a client admits them
(`TestThePreviewNamesThePrimaryPeopleWhoEndUpInNoClientAccount`).

It first finds, with no lock held, who owns something built in each active
client account. Then, in one transaction under a lock of its own and the
account authority lock, reading the accounts, people and memberships again:

1. the primary account names its owner, if it did not yet
   (`TestThePassNamesThePrimaryAccountsOwner`);
2. a client account owned by a primary developer or admin passes to the
   primary owner, and the previous owner keeps a Developer place with origin
   `boundary` (`TestThePassMovesADeveloperOwnedAccountToTheOwner`); a client
   account whose row names no owner passes to the primary owner too, and
   nobody keeps a place for owning it
   (`TestThePassGivesAnOwnerlessClientAccountToThePrimaryOwner`);
3. **existing places count as they stand.** A primary person whose newest
   membership row in the account's own group is active and does not count
   (somebody outside the account wrote it, or it was written before approvals
   were recorded) has that row written again with origin `boundary` and
   nothing else changed: the same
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
   (`TestThePassLeavesOutSomebodyTheAccountRemoved`). It is their newest row
   that says so: an older active row behind the removal is not written again
   (`TestThePassJudgesAPersonByTheirNewestRow`);
6. when steps 3 or 4 changed anything in an account whose owner is an active
   person who is not primary staff, it records the people it placed or made
   count, by id, name and email, in `client_boundary_notice`, for that owner
   to be told. The previous owner step 2 kept is not listed, and an account
   owned by primary staff gets no notice
   (`TestThePassCountsAnActiveMembershipAsItStands`,
   `TestThePassTellsNobodyWhenTheOwnerIsPrimaryStaff`). The account notices
   pass sends it (see [Account notices](#account-notices)).

A person the first step found who has a membership row by the time the locks
are held is judged by that row, never placed over it
(`TestThePassReadsRowsBeforeItLocks`). Something built between the first step
and the locks is not seen, and its owner is not placed by the pass (by
construction; no test pins the window).

Its completion is recorded in `client_boundary_state` in the same transaction,
so it runs once: a later run writes nothing and answers when the first was
made, and so does the preview (`TestThePassRunsOnce`,
`TestARunAfterTheRunWritesNothing`, `TestTwoReplicasRunItOnce`,
`TestTwoNodesRunningThePassPlaceEachPersonOnce`, in
`component/memql/client_boundary_pass_db_test.go`). A run pressed while
another node runs it does nothing and is refused in words,
`client_approval_busy` (`TestARunWhileAnotherNodeRunsItIsRefusedInWords`). A pass that fails half way
leaves nothing and runs again from the start, because everything it writes is
in that one transaction (`TestAPassThatFailsHalfWayLeavesNothing`). One thing
makes it fail every time: a membership row the concept's own schema refuses,
such as one a direct insert left with a role outside the four a membership may
carry. The pass then fails naming the account and stays not done until that
row is repaired. The preview cannot see this coming: it shows such a place as
one that starts to count. A row written through the engine carries a role the concept
declares, or none.

A run that completes the pass records it in the audit trail in the same
transaction: one `client_approval_run` event (category `admin`, target the
primary account) naming the cluster owner who ran it, with what it changed in
counts and no other person's name. A run that changed nothing is recorded too,
because running it is the cluster owner's decision either way and the pass is
done for good afterwards (`TestThePassJudgesAPersonByTheirNewestRow`). The
preview, a run that found the pass done, a run another node was making and a
run that did not commit record nothing
(`TestARunRecordsWhoRanItAndWhatItChanged`,
`TestARunOfClientApprovalIsAuditedOnce`).

On a cluster with nobody to give a client account to (the primary account
names nobody and there is no single active owner, or it names somebody who is
not an active user holding the owner role) the plan is Blocked with one
sentence, which the section shows with nothing to press, and a run writes
nothing and answers not done (`TestThePassWaitsForAClusterWithNoOwner`,
`TestThePassWaitsWhenThePrimaryAccountNamesSomebodyWhoIsNotAnOwner`,
`TestWithNoNamedOwnerThePlanIsBlockedAndARunWritesNothing`). A run
that changed something logs one line of counts, with no names
(`TestThePassSaysWhatItDid`). There is no switch.

**Its limit.** While the pass writes, it holds the account authority lock,
which every identity write in the cluster waits on, for one identity load
(every user, group, membership, invitation and grant), the account rows and
its writes. Finding who built what is done before the lock and does not hold
it. Measure the locked part on data the size of a large installation before
the pass is run there; nothing has measured it.

### Rolling this out

Roll forward. Client approval's first half added one field to membership rows
(`clientApprovedBy`) and three values of `origin` (`transfer`, `boundary`,
`creator`). An engine of the previous release does not declare them and refuses
to rewrite a row that carries one. During a roll, an edit of such a member can
therefore fail on a node that has not been upgraded yet, and after a rollback
those rows stay unwritable for the older release. (By construction, from how a
concept's schema treats a key or an enum value it does not declare; no test
runs two releases.)

Its second half adds one wire field, `primary_staff` on `MyAccess`
([What a client is told](#what-a-client-is-told)), and five flags to the
`accountAccess` roster (`inAccount`, `canManageMembers`, `seesPeople`,
`canTransfer`, and on a person `primaryStaff` with `placedBy`). A shell of the
previous release reads `every_account: false` for primary staff and offers them
no client until it is reloaded. A new shell talking to a node of the previous
release gets no roster flags, and the People tab then reads the role as that
release did.

Step 2 (replacing a client account's owner) adds one field to invitation rows,
`accountRole`. An engine of the previous release does not declare it and
refuses to rewrite a row that carries it, so during a roll an invitation naming
an account role that is accepted or withdrawn on a node not yet upgraded fails
there; an invitation that names none stores no key
(`TestAnOrdinaryInvitationStoresNoAccountRole`; the rest by construction, as
above). It adds `account_id` and `account_role` to `IssueUserInvitationRequest`,
and `canReplaceOwner`, `ownerInvitationPending`, `accountName` and each
invitation's `accountRole` to the `accountAccess` roster; on a client account
the roster's `canTransfer` and `seesPeople` now follow the primary owner rather
than every person holding the owner role. Its migration,
`20261129060000_account_notice`, adds the `account_notice` table and two
columns of `client_boundary_notice` (`tried_at`, `settled`), and notices are
claimed only by an engine that has words for their kind
([Account notices](#account-notices)).

Step 3 (rows with no account) adds no field, wire message or migration. Each node
decides on its own copy of the assignment job's progress, so during a roll a node
of the previous release, like a node held by `MEMQL_ACCOUNT_STAMPING_ACTIVATE=false`,
reads and changes a leftover as before, and the cluster answers one leftover two
ways until every node is upgraded ([Rows with no account](#rows-with-no-account);
by construction).

Step 4 (required accounts) adds the migration `20261129070000_account_required`
(`account_required_state`, `account_required_list`). A node serving before it ran
reads the day-one list as not recorded and answers as before
(`TestTheDayOneListIsReadPerPersonOnEveryReplicaAndHeldForTheRequest`). The pass
records the list by itself, once, as soon as a node of the release has the role
catalog and the primary account's row, so the people it lists are the people in no
account at that moment; read them on the installation before the release if they
matter ([People in no account](#people-in-no-account)). From the release on, a new
address that nothing places in an account waits as an access request
([User provisioning](user-provisioning.md#registration-modes)). It changes two wire
contracts the shell depends on: `IssueUserInvitationRequest` needs `account_id` or
an `acct-<id>` group, and an approval in `ReviewAccessRequestRequest` needs
`account_id` (it gains `account_id` and `account_role`); a caller that sends neither
is refused `account_required`. An invitation issued before the release that names no
account role is still accepted as it was issued, its groups placed as before (by
construction). It adds the builtins `accountlessPeople` and `accountlessPlace`, and
the part `app:accounts/placement` on the owner role.

### Replacing the owner of a client account

A client account's owner changes in two ways, both the `transfer` operation
of `accountAccessUpdate`: its owner hands it to one of its people, or the
primary owner replaces its owner, at any time and from outside the account
(design D10). The rule is `ownerChangeRefusal` and the change
`applyOwnerChange` (`component/memql/account_owner_change.go`), which asks
the rule itself before it writes anything, so no path that changes a client
account's owner goes around it (`TestAnOwnerChangeIsCheckedWhereItIsWritten`).

- **Who.** The account's owner, or the primary owner: the person the primary
  account names, held to an active user whose stored role is owner, and when
  it names nobody the one such user if exactly one exists (`primaryOwnerOf`,
  the one-time pass's rule). A second person holding the owner role is not
  the primary owner, and while the primary account names nobody and several
  people hold the role, nobody is
  (`TestOnlyThePrimaryOwnerReplacesFromOutside`,
  `TestThePrimaryOwnerIsWhomThePrimaryAccountNames`,
  `TestBothWaysOfNamingThePrimaryOwnerAgree`).
- **To whom.** A person in the account by the account's own say who is not
  primary staff and whose role is not scoped to another account. So nobody
  from the primary side becomes a client account's owner by any hand, the
  primary owner naming himself and the account's own owner included
  (`TestNobodyFromThePrimarySideBecomesAClientAccountsOwner`,
  `TestAMemberWhoseRoleBelongsToAnotherAccountCannotOwnThisOne`). A client
  therefore cannot hand its account back to primary staff; it can name
  another of its people or ask for the account to be archived, and whether it
  should be able to is the owner's to decide. The primary owner can also
  invite somebody new as the owner; the change is then made when they accept
  ([An invitation into an account](#an-invitation-into-an-account)).
- **Read from rows.** Who the primary owner is, and who owns the account, are
  read in the transaction that decides (`primaryOwnerInTx`), never from a
  node's memory, and the new owner is the owner on another replica at their
  next request (`TestTheNewOwnerIsTheOwnerOnAnotherReplica`).
- **One transaction.** The previous owner stays as a Developer when still
  active and is left out when not (`TestAPreviousOwnerWhoIsInactiveIsLeftOut`),
  the owner reference moves, the access revision advances, one audit event
  records it (`account_owner_replaced` for the primary owner's change,
  `account_owner_transferred` for the owner's own; category `admin`, target
  type `account`) and the notices are written. A failure anywhere writes
  nothing (`TestTheReplacementIsOneTransaction`). Handing over an account the
  primary owner stands in for is the same action, and he stays as a Developer
  (`TestThePrimaryOwnerHandsOverAnAccountHeStandsIn`). A previous owner who
  owns no other active account can be deactivated afterwards
  (`TestADepartedPreviousOwnerCanBeDeactivated`).
- **Announced, every time.** The primary owner's change tells the previous
  owner (unless he made it himself, on an account he stood in for:
  `TestThePrimaryOwnerHandsOverAnAccountHeStandsIn`) and the new one; the
  owner's own handover tells the new owner, since the previous
  owner made it. The new owner's notice lists every primary person in the
  account after the change and says they can remove any of them (design D12;
  `TestThePrimaryOwnerReplacesAClientAccountsOwnerWithAMember`,
  `TestOnlyThePrimaryOwnerReplacesFromOutside`). That a
  client's own handover is announced too costs one email per handover, and
  is the owner's to change.
- **Previewed.** `accountOwnerChangePreview` answers whether the change would
  be made and each notice it would send, in its words, and writes nothing. It
  answers only the two people who may make the change
  (`TestThePreviewWritesNothingAndShowsWhatTheChangeWrites`,
  `TestThePreviewRefusesWhatTheChangeRefuses`).
- **The roster** says who may: `canTransfer` is the account's owner or the
  primary owner, `canReplaceOwner` the primary owner, who also `seesPeople`
  from outside (`TestTheRosterSaysWhoMayChangeTheOwner`).

The primary account's own transfer, the cluster's owner moving, is unchanged
and writes no account notice.

### Account notices

A change to a client account that its people must hear about is announced
by email, with no link: the account's owner replaced or handed on, somebody
the cluster's owner placed in it ([People in no account](#people-in-no-account)),
and the primary staff the one-time pass placed there. The
messages say where to go in words (Accounts, the account, then People) and
replace anything shaped like an address in a name somebody typed
(`component/identity/emailsender/account_notice.go`).

- **Written with the change.** The change writes its notice into
  `account_notice` in its own transaction (`writeAccountNotice`,
  `component/memql/account_notices.go`), so a notice exists exactly when the
  change it announces committed
  (`TestANoticeIsWrittenOnlyWithTheTransactionThatAnnouncesIt`). Writing sends
  nothing.
- **Claimed once.** The engine's `accountNotices` automation, every minute at
  second 15 on one bff replica behind the `account-notices` lease, claims up
  to 50 owed notices and sends each through `component/identity/emailsender`
  (`integrations/accounts/notices.go`). The claim takes a notice in the
  statement that stamps it, so two replicas never take one
  (`TestTwoReplicasClaimDisjointNotices`); the lease is only a placement. A
  notice whose send failed is tried again half an hour later
  (`TestAFailedNoticeIsTriedAgainHalfAnHourLater`). A notice is told twice
  only when it went and the record of that could not be written.
- **Who is told** is read when the notice is claimed: the person it names,
  when they are active and have an address. The one-time pass's notice goes
  to the account's owner as the account row names them then, when that person
  is active, has an address and is not primary staff
  (`TestABoundaryNoticeGoesToTheAccountsCurrentOwner`). A notice nobody can be
  told is settled unsent
  (`TestANoticeNobodyCanReadIsSettledWithoutSending`).
- **Only the engine sends.** The builtin behind the pass,
  `accountNoticesSend`, refuses every caller but the engine's own
  automation, a cluster owner included, before it claims anything
  (`TestOnlyTheEnginesAccountNoticesAutomationSendsNotices`). A node with no
  mail sender claims nothing (`TestWithNoSenderInstalledThePassClaimsNoNotice`).
- **During a roll** an engine claims only the kinds it has words for, so a
  notice of a kind a newer release added waits for an engine of that release
  (`TestANoticeOfAKindThisEngineDoesNotKnowIsLeftForOneThatDoes`).

### An invitation into an account

Every invitation names the account its recipient joins and the role they take
there (`IssueUserInvitationRequest.account_id` and `account_role`; client
approval, steps 2 and 4), because accepting one places its recipient in an
account and nobody is in none (design D2, D3). It names the account, or carries
the account's own group (`acct-<id>`), from which the account is read; one that
does neither is refused, `account_required`, before anything about an account is
asked (`TestAnInvitationMustNameItsAccount`,
`TestAClientsOwnerInvitesThroughTheAccountsOwnGroup`). With no role named it
takes the least the account gives: Viewer on a client account, and on the primary
account the role its cluster role means, where a role the cluster authored and
scoped to no account means Viewer
(`TestAPrimaryAccountInvitationOfTheClustersOwnRoleIsAViewerThere`). Every group
it carries must be of no account or of that account
(`invitation_group_other_account`; `TestAnInvitationsGroupsBelongToItsAccount`).
Identity admin decides it from the account's roster, read as the inviter through
`accountAccess`, so the identity node keeps no account state of its own
(`component/identity/adminops/account_role_invitation.go`). Whoever the roster
refuses is refused the invitation in the roster's words
(`TestTheEnginesRefusalRefusesAnAccountInvitation`), and the roster answers only a
signed-in person, so the operator credential and the local development shim issue
no invitation (by construction; no test):

- **Below the inviter's own role there (design D8).** The role must be strictly
  below the one the account gave the inviter (`auth.MayManageAccountMember`), so
  only an account's Owner invites a Developer
  (`TestAnInvitationCannotGiveARoleAtOrAboveTheInvitersOwn`). On a client
  account the invitee's cluster role is viewer, or a role scoped to that
  account, and the account's own group (`acct-<id>`) is added to the groups the
  invitation carries; every group of the account is asked the manager's question
  once more, which after this rule refuses only on a read that disagrees with the
  roster ([The other ways in](#the-other-ways-in);
  `TestAClientAccountInvitationGivesViewerOrARoleOfThatAccount`,
  `TestAClientAccountInvitationJoinsItsOwnGroupAndKeepsTheManagersCheck`). On
  the primary account the role is the one the cluster role means: developer,
  admin, member for the user role, viewer for the viewer role
  (`TestAPrimaryAccountInvitationNamesTheRoleItsClusterRoleMeans`), and the
  cluster's own rules (who may admit anybody, a role the cluster has, one this
  inviter may name) are asked before the account's, because the cluster role is
  what such an invitation gives
  (`TestAPrimaryAccountInvitationAsksTheClustersRulesFirst`). A role that is none
  of the five is refused by name (`account_role_invalid`;
  `TestAnUnknownAccountRoleIsRefusedByName`).
- **Owner, on a client account, from the primary owner alone** (the roster's
  `canReplaceOwner`), at any time and from outside the account (design D10), so
  the account's own managers can neither send one nor stop one
  (`TestOnlyThePrimaryOwnerInvitesANewOwner`). His session must also be allowed
  to admit people, so a badge cannot send one. It is for somebody new, whose
  address belongs to nobody: a person already here is added to the account and
  then made its owner by the change above (`TestAnOwnerInvitationIsForSomebodyNew`).
  The invitee lands as a viewer of the cluster, in the account's own group and
  no other (`TestAnOwnerInvitationIsAViewerInTheAccountsOwnGroup`), and an
  account has one pending owner invitation at a time
  (`TestOneOwnerInvitationAtATime`). An account that removed the primary owner
  would refuse him its rows at the client boundary, so once his own checks have
  passed, the deployment files, stamps and withdraws the invitation's row for
  him (`TestAnOwnerInvitationIsFiledAndWithdrawnByTheDeployment`,
  `TestThePrimaryOwnerInvitesANewOwnerFromOutsideTheAccount`).
- **Only the primary owner withdraws an owner invitation**, through identity
  admin's `RevokeUserInvitation` from anywhere, and from the account's roster
  when he is one of its managers (`TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitation`,
  `TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitationFromTheRoster`). The roster
  refuses an archived account, so an owner invitation for one cannot be
  withdrawn (by construction; no test); its acceptance is refused, so it waits
  until it expires (`TestAnInvitationIntoAnAccountNoLongerActiveLapses`).
- **The email says which account and as what**: an invitation to be the owner of
  the account, or to join it at the role
  (`TestAnInvitationNamingAnAccountSaysWhichAndAsWhat`).
- **A re-send keeps the account.** MemQL OS re-sends an invitation by issuing a
  new one and withdrawing the old, with the row's account and role
  (`TestAResendKeepsTheInvitationsAccount`). For an owner invitation it withdraws
  the pending one first, because one is allowed at a time, and sends nothing when
  that withdrawal is refused (`clients/os/test/users/inviteAccount.test.tsx`); a
  new issue that then fails leaves the account with no pending owner invitation.

**Accepting it places the person** (`component/memql/account_invitation_accept.go`).
The identity node asks the engine twice, and the engine reads the invitation row
itself:

1. **Before anything is written**, whether it can still be accepted: the account
   must be active, and an Owner invitation's inviter must still be the primary
   owner of a client account. Otherwise the accept is refused
   (`account_invitation_lapsed`), no user row is written, and the invitation
   stays pending until it is withdrawn or expires
   (`TestALapsedOwnerInvitationIsRefusedWithNothingWritten`).
2. **After the user row and the accepted stamp**, in one transaction under the
   account authority lock, a place in the account's own group at the role, of
   origin `invitation` and added by the inviter
   (`TestAnAcceptedInvitationPlacesThePersonAtItsRole`). For Owner the invitee's
   Developer place comes first, then the owner change above, which keeps the
   previous owner as a Developer, records the invitation's id in its audit row
   and sends its notices (`TestAnAcceptedOwnerInvitationMakesThePersonTheOwner`).
   The order is the seam's: acceptable, the user row, the account, then the
   other groups (`TestAcceptCallsThePlacementAfterTheUserRow`).

- **The issuer's place is asked again.** A primary-staff inviter whom a client
  account no longer holds at Admin or above places nobody there (`issuerMayPlace`,
  the rule an invitation from outside the account already met), and
  `account_invitation_lapsed` is recorded in the audit trail
  (`TestAnIssuerRemovedFromTheAccountPlacesNobody`,
  `TestThePrimaryAccountDoesNotJudgeTheInvitationsIssuer`). Primary staff are
  known by their stored role whether or not they are still active, so one
  deactivated or deleted since is judged as a removed one
  (`TestADeactivatedPrimaryStaffInviterPlacesNobody`). The rank rule itself
  is not checked again: an inviter lowered or removed since, or an owner replaced
  since, still places at the role named at issue (by construction; no test).
- **An owner invitation that can no longer complete** (its inviter stopped being
  the primary owner after the first question) changes no owner. The invitee gets
  a Viewer place when the inviter may still place people in the account and none
  otherwise, and `account_owner_invitation_lapsed` is recorded either way
  (`TestAnOwnerInvitationLapsesWhenItsInviterIsNoLongerThePrimaryOwner`). Nobody
  from the primary side is made the owner this way either
  (`TestAnOwnerInvitationNeverMakesPrimaryStaffTheOwner`).
- **Settled once.** A second call writes nothing, whatever the account has done
  with the person since (`TestAcceptingTwiceWritesNothing`). Nothing is placed
  for an invitation that is not accepted or not this person's, or in an account
  that is no longer active or names no owner
  (`TestAnInvitationNotAcceptedPlacesNobody`,
  `TestAnInvitationIntoAnAccountNoLongerActiveLapses`,
  `TestAnInvitationGivesAnAccountThatNamesNoOwnerNone`).
- **The account's own group is the engine's.** The node's groups placer places
  every other group the invitation carries and leaves that one to the engine
  (`TestTheGroupsPlacerLeavesTheAccountsOwnGroupToTheEngine`); a node with no
  engine to ask refuses such an invitation at acceptance
  (`account_invitation_unavailable`; `TestTheAccountSeamsAskTheEngine`).
- **Read from rows**, so a change of the primary owner made on one replica lapses
  a pending owner invitation accepted on another
  (`TestAnAcceptedOwnerInvitationIsSeenOnAnotherReplica`).
- **A lapsed invitation says so.** Its page says it can no longer be accepted
  and to ask whoever invited them, under the audit reason `invitation_lapsed`,
  rather than the "try again" a passing fault gets; the invitation stays pending
  (`TestALapsedInvitationSaysItCanNoLongerBeAccepted`).
- **The step-up asks the same questions.** An invitation whose cluster role is
  admin or owner, which includes every Admin invitation into the primary account,
  is not accepted on its page: Accept emails a magic link to the invited address,
  and the invitation is spent when that link completes, through the same two
  questions, writes and placement as the page's accept
  (`TestAStepUpLinkCompletesTheInvitationItWasIssuedUnder`,
  `TestTheVerifierSpendsInvitationsThroughTheAcceptSeams`). The sign-in page's
  invitation form completes an invitation the same way. The invitation is read
  again when the link completes, and one withdrawn, spent, expired or lapsed since
  is refused with nothing written (`TestALinkWhoseInvitationWasWithdrawnWritesNothing`,
  `TestALinkWhoseInvitationLapsedWritesNothing`). Rolling it out: a link issued
  before this release, or by a node of the previous release during the roll, names
  the invitation by its token, so its finish refuses the invitation as one that can
  no longer be accepted, and pressing Accept again issues a new link (by
  construction; no test).

**Limits.** "One pending owner invitation" is read without a lock, so two issues
for one account at the same moment can both pass; each is then accepted as a
replacement, and the second replaces the owner the first made
(`TestASecondOwnerInvitationReplacesTheOwnerTheFirstMade`). A magic link issued
under an invitation for an address that already has a user signs that person in
as they are: an invitation creates a person and never changes one, so it stays
pending for its inviter to withdraw
(`TestAnInvitationLinkForAnExistingPersonSignsThemInAsTheyAre`). Every
acceptance makes two more authority reads on the identity node, and an invitation
that names an account role, which since step 4 is every new one, takes the
authority lock to place its invitee (not measured).

### People in no account

Every person belongs to an account (design D2): an active membership of an
account's group, or a primary-staff role, which is membership of the primary
account by rule. Step 4 of client approval gives the people who are in none to
the cluster's owner, who places each one (D13), and lands nobody new in the
primary account by default: membership there opens its shared rows. How people
arrive is in [User provisioning](user-provisioning.md#registration-modes).

**Who is in no account** (`accountlessFrom`, `component/memql/account_required.go`):
an active person who is not a role test's persona, is not primary staff by their
stored role, holds no role scoped to an account whose own group stands, and has no
active membership of an active group tied to an account, which is the answer a
call's membership read gives (`TestTheListAgreesWithWhatACallReads`). An account's
owner with no membership row there is in no account by this rule, because the
owner reference reaches none of the account's rows.

**The day-one list.** Every node runs the required accounts pass
(`RunAccountRequiredPass`, asked every 30 seconds by `AccountRequiredRunner` until
it has answered done once), with no switch and nobody's go-ahead, because it takes
nobody's access away. In one transaction, under its own lock and the account
authority lock, it:

- places every holder of a role scoped to an active client account who has no
  membership row of that account's own group, as a Viewer written by the engine,
  and advances that account's access revision, so an Accounts screen opened before
  must read again before it saves. A person the account removed, an account that is
  not active and a role scoped to the primary account are left alone
  (`TestAPersonWhoseRoleNamesTheirAccountIsPlacedInIt`,
  `TestThePassPutsNobodyBackAndNobodyIntoThePrimaryAccount`,
  `TestAPlaceByRoleAdvancesTheAccountsRevision`). An account with no active owner
  gets the place and keeps its row as it was, so its owner is not changed on the
  side (`TestAPlaceByRoleInAnAccountWithNoActiveOwnerLeavesItsRowAlone`);
- records every person then in no account in `account_required_list`, and the
  day in `account_required_state`
  (`TestThePassListsThePeopleInNoAccountAndPlacesNobodyElse`).

It runs once per installation: two nodes record one list, a node that finds the
pass's own lock taken answers not done at once, and a pass that fails half way
leaves nothing (`TestTheAccountRequiredPassRunsOnce`, `TestTwoNodesRecordOneList`,
`TestAPassThatFindsItsLockTakenAnswersNotDone`, `TestAPassThatFailsHalfWayRecordsNothing`).
It waits for the role catalog and for the primary account's row
(`TestThePassWaitsForTheRoleCatalog`, `TestThePassWaitsForThePrimaryAccount`), and
logs one line of counts, never names (`TestThePassSaysWhatItDidInCounts`). A
membership row at a person's place that names somebody else, which only a write
around the engine leaves, stops it every time until that row is repaired
(`TestARowAtAPersonsPlaceThatNamesSomebodyElseStopsThePass`). A person who arrives
later with a role scoped to a client account is placed by the same rule at their
first sign-in.

**Nothing about a listed person changes until they are placed.** The account a
person's call acts in (`CallAccount`, which their new rows record) used to be the
primary account for a person in no account. It still is before the list is
recorded and for the people the list names. Anybody else in no account (who
arrived in no account after the list, whom an account removed since, or a role
test's persona, which the list never names) acts in no account, and their rows
record none: nobody new is filed under the primary account
(`TestNobodyNewIsFiledUnderThePrimaryAccount`,
`TestAListedPersonsCallStillActsInThePrimaryAccount`,
`TestBeforeTheListIsRecordedNothingChanges`,
`TestTheListedAreThePeopleInNoAccountOnTheDay`). The assignment of existing rows
leaves such a person's rows with no account as well, and a row that follows one of
them, counting both with the rows kept without an account
(`TestTheAssignmentLeavesAloneTheFollowersOfAnUnplacedOwnersRow`); once judged, they
are [rows with no account](#rows-with-no-account), still their owner's. The list
keeps everybody it named, so a listed person placed and later removed acts in the
primary account again. A read of the list that fails is a failed read, never a
guess (`TestAFailedListReadStatesNoAccount`). So is a read of a row owner's role:
the assignment's batch fails and writes nothing, where it used to file the row
under the primary account as an owner nobody could resolve, and the job judges
nothing on a node that has not loaded the role catalog, without which a person
stored as viewer or user reads as nobody
(`TestAnOwnerWhoseRoleCannotBeReadFailsTheAssignmentBatch`,
`TestTheAssignmentWaitsForTheRoleCatalog`). The default is narrowed, not deleted:
once everybody on the list is placed it answers for nobody, and its code goes in a
later release, after production's list is read empty.

**The cluster's owner places each person**, from Accounts > People to place. The
builtins `accountlessPeople` and `accountlessPlace` require
`execute app:accounts/placement`, seeded on the owner role alone, and the engine
also requires the primary owner, in his own signed-in session
(`component/memql/account_placement.go`; `TestThePlacementBuiltinsRequireThePlacementPart`,
`TestOnlyThePrimaryOwnerPlaces`, `TestThePlacementBuiltinsNeedTheOwnersOwnSession`).
Each placement is one transaction under the account authority lock, in which the
person must still be in no account (`TestAPersonAlreadyPlacedIsNotPlacedAgain`):

- **the primary account**, at Developer, Admin, Member or Viewer: the person's
  cluster role becomes developer, admin, user or viewer, replacing whatever it was,
  as account access management's members operation does, and they get an
  `acct-self` membership at the role (`TestTheOwnerPlacesAPersonInThePrimaryAccount`);
- **an active client account**, at Admin, Member or Viewer, and at Developer only
  in an account the primary owner owns (D8). The account's owner is told by email,
  unless they are primary staff or the person placed
  (`TestTheOwnerPlacesAPersonInAClientAccountAndItsOwnerIsTold`,
  `TestTheOwnerMakesADeveloperOfAnAccountHeOwns`,
  `TestAnOwnerPlacedInTheirOwnAccountIsNotToldAboutThemselves`). The primary owner
  may place a person in a client account he does not own, below Developer; the audit
  row and the email are what protect the client, and whether he should is the
  owner's to decide;
- **never Owner** (`account_role_invalid`;
  `TestThePlacementGivesNoOwnerAndNoRoleItDoesNotKnow`). Deactivating a person is
  the Users app's suspend, which takes them off the list.

The transaction also writes the audit row `account_person_placed` (category
`admin`, target the account) and a new access revision on the account
(`TestTheOwnerPlacesAPersonInThePrimaryAccount`, `TestAPlacementIsOneTransaction`).
It refuses an account that names no owner (`account_owner_required`), so the store
never makes the primary owner that account's owner on the side; a client account
for a person whose role is scoped to another account; and a place that would not
count, such as one in an account whose own group is not written yet
(`TestAPlacementInAnAccountThatNamesNoOwnerIsRefused`,
`TestAPersonWhoseRoleBelongsToAnotherAccountIsPlacedOnlyInThePrimaryAccount`,
`TestAPlacementThatWouldPlaceNobodyWritesNothing`). The primary owner is read under
the lock, so a change of who the primary account names cannot slip between the
check and the writes (`TestAPlacementReadsThePrimaryOwnerUnderTheLock`), and the
place is read from rows on every replica (`TestAPlacementIsSeenOnAnotherReplica`).

**Rows written meanwhile stay where they are** when the person is placed: theirs,
among the rows in no account. The job files them under the account the person
joined the next time it reads them for its own reasons, a full pass of their kind,
a new version of the row or a pass within the minute it reads back; until then the
account does not see them, unless somebody moves them
(`TestTheAssignmentKeepsTheRowsOfAPersonPlacedLaterWhereTheyAre`).

**Limits.** A person who arrives after the list, writes rows in no account and is
then deactivated is no longer in no account, so the job files those rows under the
primary account, as it does for every owner it cannot resolve (by construction; no
test). The pass and each placement hold the account authority lock, which every
identity write waits on, for one identity load and their writes, bounded at 15
seconds; not measured at production's size.

### Two ways a person lands in a group

**An invitation carries them.** `IssueUserInvitationRequest.group_ids` names
the groups the recipient joins on acceptance. Validated at ISSUE, against an
active group and against the same rank rule `groupMemberAdd` applies -- because
the rank rule is about the INVITER, and the inviter is only present at issue.
The account's own group of an invitation that names a role in the account is
the engine's to place, at that role
([An invitation into an account](#an-invitation-into-an-account)).

**Their email domain matches.** Once an account has proven it owns its domain
(a TXT token at `_memql-verify.<domain>`, checked on the custom-domain
reconciler's schedule) and has `joinOnDomain` on, a person arriving with a
**verified** address on that domain joins the account's group. Never on an
unverified address -- an unverified claim is a string the provider did not
check, and joining on it is the same class of mistake as linking on it. Never
retroactive: it applies at arrival and to nobody already here.

### What a client is told

`MyAccessResult` carries `groups`, `account_ids`, `every_account` and
`primary_staff`, built from the same resolution the row gate uses.

- **`primary_staff`** is set for a person whose role is unscoped at admin rank or
  above: the primary owner, primary developers and primary admins. It is the
  engine's own answer to whom the client boundary judges, so it follows the
  person's stored role, not the role a badge bounds the session to. A client
  reads it, not `every_account`, to decide whether somebody is cluster staff
  (`TestMyAccessNamesAPrimaryPersonsAccounts`,
  `TestApplyAccessGrantCarriesThePrimaryStaffFlag`).
- **`account_ids`** is the resolved scope as bare ids. For a primary person it is
  the primary account (`self`) and the client accounts that admitted them, and
  `groups` leaves out a group whose account is not among them
  (`TestMyAccessListsAPrimaryPersonsGroupsOfTheAccountsTheyReachOnly`).
- **`every_account`** is now the cluster acting for itself, the operator
  credential and the server's own actors, and never a person. When it is set
  `account_ids` is empty, and empty then means *all*
  (`TestMyAccessReportsEveryAccountForTheClusterItself`).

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
[role test](role-testing.md) is decided about the cluster, and follows the rule
in both directions (`testingGate`, `component/identity/roletest/service.go`).
Its deny check reads the developer's group grants itself, so that a failed read
refuses, and asks which groups bind through the resolver's own function
(`auth.BindingGroups`): a deny on a client account's group no longer stops the
tests of a primary developer in that group, while any other group's deny still
stops all of them
(`TestAPrimaryDeveloperInAClientGroupThatDeniesCanStartARoleTest`). Inside the
account the deny binds as before: the client's own member, the primary
developer and the persona of the account's role, which joins its group, are
all refused there (`TestAClientMemberOfThatGroupIsStillBoundByItsDeny`, in
`component/identity/roletest/boundary_db_test.go`). What the developer holds is
resolved the same way, so a client group's allow does not count toward it, and
a test that `main` allowed only because of such an allow is refused.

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
after five checks, in this order. Each refusal is a typed code the OS prints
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
5. A subject that belongs to a client account is that account's managers' to
   grant to (`grant_client_not_managed`): a group tied to a client account
   needs the caller to hold Admin or above in it, and a person in client
   accounts needs the caller to manage them in every one of them, above the
   role each gave them. A group of no account, a group of the primary account
   and primary staff are subjects as before, and a caller the client boundary
   does not judge (a client's own people, the operator credential, the
   server's own actors) is decided by the four rules alone. The check is asked
   after the four above and never in place of one, so a client account's own
   manager cannot grant on their group while it holds a primary person who
   outranks them
   (`TestAClientsManagerCannotGrantOverAPrimaryPersonWhoOutranksThem`, in
   `integrations/rbac/client_grants_db_test.go`). Who manages an account is
   read from rows on every request, so a place given or taken on one replica
   decides the next grant on another
   (`TestAPlaceGivenOrTakenOnOneReplicaDecidesGrantsOnAnother`).

A subject that is not an active user or group is `grant_unknown_subject`; a
malformed call is `grant_invalid`; a revoke naming no active grant is
`grant_not_found`. A revoke applies the same five rules as a set, because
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
  per organization the person's scope reaches and never a merged one. A
  primary person's scope is the primary account and the client accounts that
  admitted them, so they get one row there per organization, as anybody does
  (by construction: the read resolves the person's own account scope,
  `ContextForPerson`; no test reads a primary person this way). A person whose
  scope reaches no organization has none: each app pair comes once with
  `accountId` empty, and no data verb has a row at all. For a group, the rows
  are its own active grants. It keeps
  the grant reads' floor -- a cluster role at admin or above, applied by the
  handler because a builtin carries no `@requiresRank` -- and nobody reads a
  person who outranks them (`access_subject_outranks_caller`). A client
  account's person or group is read only by a manager of that account, for a
  person a manager in every client account they are in, or by the cluster
  owner, who sees a client account's people whether or not he is in it;
  anybody else is refused `access_caller_not_permitted`
  (`TestReadingAClientsAccessNeedsAManagerOrTheClusterOwner`).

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

## Testing role behavior

Owners and developers can open temporary test personas in MemQL OS. See
[Role testing](role-testing.md) for the allowed roles, session lifetime, and
production data boundaries.
