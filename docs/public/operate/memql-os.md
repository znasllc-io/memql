---
title: MemQL OS -- operator guide
audience: public
status: stable
area: operate
sinceVersion: 0.20.0
owner: platform
---

# MemQL OS -- operator guide

MemQL OS is the browser workspace for one MemQL cluster. Open its apps to
manage execution resources, inspect data, work with artifacts, and follow agent
work. The engine performs the operations and enforces authorization; the OS
presents them through a shared desktop, session, and connection.

For the default local cluster, open `https://os.memql.localhost/`. Sign in with
that cluster's identity service. If setup appears, follow
[first-run setup](first-run.md). App availability follows your account's grants
and the cluster's configuration; a hidden app is not proof its data is absent.

Start with [the app map](#the-apps). The rest of this page retains the operator
and authentication reference.

The approved design direction is
[Supervised Visual Composition](supervised-visual-composition.md): direct visual
composition and supervised proposals in a shared workspace. Fleet provides
visual composition, persistent routing-policy editing, and typed Ask proposal
review. Proposal generation requires configured compatible inference. The
approved Deployables redesign is implemented and verified on the local deployment;
proposed Settings/Logs layouts still await approval.

Related: [identity](auth/identity-service.md), [access](auth/access-model.md),
[environment parity](environment-parity.md), [front door](front-door.md).

---

## Which cluster it manages

**The one it was served by. There is no cluster registry, and that is
deliberate.**

The VS Code panel reads `~/.memql/clusters.yaml` and authenticates with an
identity-issued JWT access token. Its credentials stay in editor SecretStorage.
A PAT does not authenticate this engine connection. A browser can do neither: it has no
filesystem, and a long-lived PAT where page JavaScript can read it would be
strictly worse than the OAuth flow the identity service already runs.

Derive-from-origin costs nothing -- no registry, no schema, no CRUD surface, no
sync problem -- and matches how an operator thinks about a web console: the
console at `os.prod.example.com` *is* the production cluster's console. It also
makes one class of mistake impossible: because the page and the stream share an
origin, the bundle cannot read cluster A while carrying a token minted for
cluster B.

**The cost, stated plainly: no multi-cluster switching.** An operator with
three clusters opens three tabs. That is an accepted trade, not an oversight.

Browser-local storage was rejected for the same job because it is per-browser
and per-profile: invisible to every other operator, invisible to the same
operator on another machine, and silently divergent from the `clusters.yaml`
the Cockpit and the VS Code panel share. A registry only one person can see is
worse than none, because it looks like one.

---

## How it authenticates

OAuth 2.1 authorization code + PKCE against the identity service, exactly like
any other browser client. **No PAT is ever involved, and no credential ever
appears in a URL.**

```
  browser                     edge (os.<domain>)          identity
     |                              |                         |
     |-- GET / --------------------->|                        |
     |-- GET /runtime-config.json -->|  (*)                   |
     |<-- {identityUrl, oauthClientId, authEnabled, domain} --|
     |                                                        |
     |== top-level navigation ================================>|
     |   GET /authorize?response_type=code&client_id=os        |
     |       &redirect_uri=...&state=...&code_challenge=...    |
     |       &code_challenge_method=S256                       |
     |                                        magic-link email |
     |<== 302 /auth/callback?code=...&state=... ===============|
     |                                                        |
     |-- POST /oauth/token {code, code_verifier} ------------->|
     |<-- {access_token} + Set-Cookie: memql_refresh (HttpOnly)|
     |                                                        |
     |== WebSocket /_memql/memql/ws, subprotocols ["bearer", <jwt>] ==>| (edge proxies to the bff, memql#3712)
     |                                                        |
     |   ...~70% of the token's TTL later...                   |
     |-- POST /auth/refresh (cookie) ------------------------->|
     |<-- {access_token}                                       |
     |-- rotateAuth on the LIVE stream -----------------------> (bff, via the edge proxy)
```

(*) `GET /runtime-config.json` is answered by `component/edge/runtimeconfig.go`
for EVERY hosted site alike, never a branch for this one
(`TestPlatformSiteHasNoSpecialCaseInTheServingPath`,
`component/edge/dogfood_test.go`). The cluster-wide fields (`identityUrl`, `identityApiBaseUrl`,
`authEnabled`) come from the domain-derived env
`component/envregistry/domain.go` sets at boot, and the one per-site field
(`oauthClientId`) is looked up by matching the requesting site's own hostname
against `MEMQL_IDENTITY_REGISTERED_CLIENTS` -- an unregistered site still gets
a 200, just with an empty client id.

**The OAuth client id is `os`.** It was renamed in memql#4984, which was safe
precisely because no bundle hardcodes it -- each reads its own out of the
document above.

`domain` is the fifth field and the one exception to "derived": it is
`MEMQL_DOMAIN` itself, the value every other derivation starts from, published
so that a client which has to **name this cluster** does not have to
reverse-engineer it out of `identityUrl`.

### Token storage, and the threat model

| Credential | Lifetime | Where it lives |
|---|---|---|
| Access token | ~15 min | A JavaScript closure variable. Nowhere else. |
| Refresh token | ~30 days | The HttpOnly `memql_refresh` cookie. The shell never reads it. |

Identity returns the refresh token in the `/oauth/token` and `/auth/refresh`
JSON bodies *as well as* in the cookie. The shell **deliberately takes only
`access_token`** (`clients/os/src/auth/identityClient.ts`); taking the other
would hand a 30-day credential to page JavaScript, which is the exact thing the
HttpOnly cookie exists to prevent.

**The trade in three sentences.** An XSS on this origin can read the in-memory
access token, so the split does not make XSS harmless -- it caps the damage at
one short-lived token for one live page instead of a 30-day refresh token an
attacker could exfiltrate and reuse from anywhere, which is the difference
between an incident and a persistent backdoor. The CSRF exposure accepted in
return is that the refresh cookie rides automatically on requests the browser
makes, and identity applies **no CSRF token** to `/auth/refresh` (the JSON API
in `component/identity/http` is mounted without the web package's CSRF
middleware) -- the defences are `SameSite=Lax` on the cookie plus identity's
exact-match CORS allowlist, which together mean a forged cross-site POST either
does not carry the cookie or cannot read the response. That is the right way
round: a token an attacker cannot *read* is worth more than one they cannot
cause to be *sent*, because the sent-but-unreadable case yields nothing.

`localStorage` was rejected for the access token because it **outlives the
page**: readable by any script that ever runs on the origin, at any later time,
including after the operator closed the tab -- and it syncs with the browser
profile. In-memory is strictly less exposure for no functional loss, since a
cold load rebuilds the session from the cookie in one request.

### Credentials are never in a URL

- The bearer rides the **WebSocket subprotocol** channel
  (`Sec-WebSocket-Protocol: bearer, <jwt>`, memql#2511), not the deprecated
  `?bearer_token=` query parameter, which leaks into every ingress access log.
- Access and refresh tokens travel in POST bodies and an HttpOnly cookie.
- The **authorization code** does appear on the callback URL -- that is
  inherent to the code flow, and it is precisely the design that keeps *tokens*
  out of URLs. The code is single-use, minutes-lived, and PKCE-bound to a
  verifier that never left the browser; identity audits a replay as
  `auth_code_replay`.

### Token rotation

The SDK owns rotation. `sdk/ts` `Connection` decodes the bearer's `exp`, fires
at 70% of the remaining TTL, calls the shell's `onTokenExpired` hook, and
installs the new token on the **live stream** via `rotateAuth`. A console left
open on a desk is never torn down and redialled just because a fifteen-minute
token aged out -- subscriptions survive.

---

## Required configuration

Nothing, on a cluster brought up by `make up` or from the k8s base: the site
row is seeded, the front-door rule and certificate SAN are generated, and the
OAuth client and CORS origin are derived from `MEMQL_DOMAIN`. What follows is
what those derivations produce, so an operator can check them.

### On the edge

The bundle is baked into the edge image at `/app/os` and the seeded site row's
`bundleRef` names it (`file:///app/os`). Only the edge builds it: the
Dockerfile's `spa-build` stage is selected by `SPA_DIST_STAGE`, which
`scripts/lib/engine_build_args.sh` sets for the local edge build and the
release matrix sets for the `edge` entry.

### On the identity service

Three values, all derived from `MEMQL_DOMAIN` by
`component/envregistry/domain.go` and set-if-absent at boot:

| Env | What it must contain |
|---|---|
| `MEMQL_IDENTITY_REGISTERED_CLIENTS` | a client `os` whose redirect URI is `https://os.<domain>/auth/callback` |
| `MEMQL_IDENTITY_CORS_ALLOWED_ORIGINS` | `https://os.<domain>` |
| `MEMQL_IDENTITY_BASE_URL` | `https://identity.<domain>` |

**A missing CORS origin is a silent sign-in death** (memql#3315): the browser
completes `/authorize`, then the `POST /oauth/token` fails at the preflight and
the page reports no token with nothing in identity's logs to explain it.

### Cross-origin XHR, only

`identityApiBaseUrl` is published EMPTY, which means same-origin: the browser
resolves `/oauth/token`, `/auth/refresh`, `/auth/logout` and
`/.well-known/jwks.json` against the site that served the page, and
`component/edge`'s `serveIdentityXHR` forwards those four paths to the
identity binary, along with the GitHub and Shopify completions, the identity
pages MemQL OS asks for in its own representation (`/login` among them) and
its passkey ceremonies (`identityXHRPaths`, `identityUIPaths`,
`isIdentityPasskeyRequest` in `component/edge/identity_proxy.go`). Sibling
hosts that share a wildcard certificate and an IP otherwise HTTP/2-coalesce,
and a Mac browser's `POST /oauth/token` lands on this site's SPA fallback --
200 HTML, no access token (memql#4154).

**Identity hears the visitor's address** (2026-12-06). The relay hands
identity one `X-Forwarded-For` entry: the address the edge's own limits use,
the right-most entry the front door wrote, else the edge's peer
(`visit.ClientAddress`). Identity's per-IP sign-in budget reads that header,
and its audit and session rows record it. The relay used to send its own peer
there, the ingress controller pod, so every sign-in from MemQL OS drew on the
budget of one of a few pods, which anybody could spend, and identity recorded
that pod as each person's address. Copying the front door's header on instead
would let a caller choose the address behind an ingress that appends to the
header. The test is `TestIdentityKeysAnOSSignInOnItsVisitor`
(`component/edge/identity_proxy_client_address_test.go`).

**The bff hears it too, and admin actions record it** (2026-12-06). The
relay to the bff (`newBFFProxy`: the stream, shopper forms, access codes and
calls) sends the same single entry where it used to send the ingress pod
(`TestTheBFFHearsTheVisitor`, `component/edge/proxy_client_address_test.go`).
The bff's WebSocket bridge opens each browser's stream to its own process, so
the stream itself comes from loopback. The bridge therefore vouches for the
address its request came from, in stream metadata carrying a key only that
process holds, so a client cannot vouch for itself
(`TestTheBridgeVouchesForTheAddressItsRequestCameFrom`,
`component/server/memqlws/client_address_test.go`). Every identity admin
action (`IdentityAdminMsg`: roles and profiles, invitations, enrolment links,
recovery keys, tokens, cluster settings) records that address on each audit
event it writes, and an enrolment link's row records it too
(`TestAnAdminActionNamesTheAddressItCameFrom`,
`component/grpc/identity_admin_source_address_test.go`). The rows a person
writes do not: the `geo.ip` in their metadata stays the stream's own view,
the bridge's loopback address, because the privacy notice describes a network
address on security records and not on what a person writes. A caller inside
the cluster can still reach the bff without passing the ingress and write the
header itself; what it can misstate is where it was, never who it is.

### Clusters with authentication disabled

`MEMQL_IDENTITY_ENABLED=false` makes every node admit its stream as a synthetic
`local-dev` cluster owner. The shell reads `authEnabled` from the runtime
config and skips the sign-in flow. **Never set it false in a cloud cluster.**

---

## Authorization is server-side

Every role gate in the shell is PRESENTATION. `system/roles.ts` decides which
apps and sections to OFFER, from the `clusterRole` the cluster reported; the
engine decides what any of them can actually read or write, per row, on every
call. Hiding a control an operator cannot use teaches them who can; it is not
what stops them.

Two consequences worth knowing:

- **A refusal is not a zero.** Where a section's own floor is looser than the
  floor on one read inside it, the section renders and that read comes back
  refused -- in the engine's own words, in surface, never as an empty list.
  Settings -> Cluster does this deliberately: it admits admin, and its
  infrastructure and provider reads are owner-only.
- **A role SET is not a floor.** Settings -> Integrations is
  owner-or-developer and explicitly not admin, which a ladder minimum cannot
  express (developer outranks admin). Settings -> Permissions lists what a
  session cannot see and names the requirement as it was written.

---

## The apps

| App | Use it for |
|---|---|
| **Fleet** | Machines, models and app execution resources, routing, and workbenches |
| **Files** | Library folders, artifact content, provenance, and versions |
| **Deployables** | Sources, builds, domains, serving state, traffic, and deployment history |
| **Nexus** | Goals, runs, steps, automations, and approvals |
| **Concepts** | Declared concepts, field definitions, and rows visible to your account |
| **Cluster** | Readiness, modules, data origins, agents, and the audit trail |
| **Training** | Training from Library files and reviewing knowledge |
| **Materializer** | Making a new file from a description, from your data, or both |
| **Calendar** | Your day’s events and linked Callkey bookings |
| **Email** | Campaigns, automations, audiences, templates and, for owners and developers, the capture inbox |
| **Stores** | Shopify store configuration, health, subscriptions, and mirror state |
| **Users** | People, roles, invitations, enrolment, and sessions |
| **Accounts** | Accounts the cluster works for and their configuration |
| **Logs** | Cluster log search and following events |
| **Bin** | Archived items and supported restoration |
| **Settings** | Appearance, access, AI configuration, identity policy, and diagnostics |

**Ask** is a shared interaction surface and desk widget. Inference and voice
availability depend on configuration. It does not imply generalized autonomous
control of every app.

Access is granted by app and section through the engine's access model, not by a
single universal role floor. The current roster is declared in
`clients/os/src/apps/registry.tsx`. An app's presence does not grant permission
to its operations. See [app access](auth/access-model.md).

### Calendar

Calendar opens the signed-in person's own events. Cluster and account owners
see their own calendars here too; nobody browses another person's agenda.

Each client account also has a **shared calendar**. The **Calendar** selector
beside **Today** offers Personal calendar and every client account whose
calendar you may open; it is hidden when there is none. An event published to
an account's calendar is seen by everybody who currently has Calendar in that
account, and by no other person. Primary staff see it only in an account that
placed them. A Viewer reads and changes nothing, and Add event, Edit and Delete
appear only where your role in the account allows them. Losing Calendar, or
your place in the account, removes every event of it from your view, including
the ones you published: an event belongs to its account, and its account and
author never change. The primary account has no shared calendar.

Choose a day to see its agenda in your browser's time zone. Use **Add event**
for a timed event, an all-day event, or a reminder with no end time. Select
a native event to edit or remove it. A recurring event appears on each day it
occupies. Selecting an occurrence opens the series, so editing or removing it
affects the whole series. A repeat rule with a named time zone follows that
zone through daylight-saving changes. Rules with only a numeric offset retain
that offset. If the engine cannot expand a rule, the agenda shows a notice
with a link to the series and still displays the day's other events.

A linked Callkey checks busy intervals when calculating booking availability.
Guests see the available slots. Personal OS events stay in MemQL OS. Creating or moving a booking updates its
calendar event, and cancelling removes it from the agenda. Manage the booking
in Callkey. After unlinking, a retained calendar copy can be removed from its
event details. See [linking a Callkey](auth/identity-service.md#link-a-callkey-to-a-memql-account).

### Materializer

The Materializer makes a new file and keeps a **composition**: what you asked for,
what it was made from, which models worked on it, and the resulting file.
**Materialized**, **Templates**, and **Recipes** open lists; choosing an item opens
its own page. Upload a file you already have through Files.

The plus in Materialized opens **Make a file**. Its steps cover the kind of file,
an optional template, **From**, **Describe**, **Name**, **Folder**, and organization.
From mixes Library files and records in one searchable tray. Picked items appear
above it and can be removed individually. Describe is optional. Name is checked as
you type, and the folder control shows where the file will go. Emails are not made
here: ask for one and you are told "Emails are made in the Email app."

A name alone can make a blank file. **Make the file** is available as soon as the
answers can be used, from any step. The floor says whether the file starts blank,
is written by a model, or will have a draft to review in the editor. If Inference
needs setup, people with permission can open its setup from the wizard.

| The request | What is made |
|---|---|
| A name and kind, with no description, sources or template | A blank Markdown, text, HTML, CSV or JSON file, with no model call. Word and PDF need something to write |
| Markdown described in words, with nothing picked or only Markdown files up to 32 KiB each and PNG, JPEG, GIF or WebP pictures up to 8 MiB each | A blank Markdown file whose description the client hands to the Library's revision workflow. You review its draft in the editor |
| Markdown described in words with any other file, a record or a query | A file written by the composer, which reads the supplied sources |
| A template, another kind of file or a package | A file written by the composer |

The OS offers each of these paths. Audio and video are not offered. A folder you
cannot read or that is in the Bin is refused before anything is written:
“That folder isn't available. Choose another folder.” You can choose another in
the Folder step.

After Make the file, the same wizard shows progress with **Stop** and **Leave**.
Leave lets the work continue. The finished file's page shows its kind, folder,
sources, description, models and provenance. **Open in editor** opens the file;
packages offer Download and Deploy it. A failed or stopped composition offers
**Start over** with its answers available to review. Archiving a composition
keeps its file in Files.

When the browser editor is selected, a blank or described file opens there by
itself once its Files entry is ready. For a described file, the window first sends
the description as you. If that hand-off fails, the file's page gives the reason
and the editor still offers Describe document. The revision workflow accepts at
most eight references within its total size limits; each reference beyond those
totals is named beside the made file. A file whose type or individual size cannot
be attached takes the composer path instead.

Templates take their look from a Library file. Add a template by choosing its
file, kind and name, with an optional description and organization. A recipe
keeps a reusable request: save one from an eligible made file, then open it in
Recipes to inspect its inputs and **Run it again**.

Files' **Add to this folder** menu offers **New file > Markdown file**. It opens Make a
file on Name, with Markdown and the current folder answered and a way back to
Files. Another app can supply the same starting setup, including sources and an
organization requirement. A setup is for one file and starts no work by itself.
Files' **Open in Materializer** opens the made file's composition page.

Every client creates files through the SDK's `materialize` path. A request id
belongs to one action, so a double click starts one file. The OS uses
`startMaterialize`, follows the live composition and Files feeds, and calls
`handOffDescription` for described Markdown. The editor follows the same SDK
contract. Guard tests prevent another creation path.

### Email

Email holds campaigns, automations, audiences, templates and, for owners and
developers, the capture inbox. Its own Settings hold each organization's
sending domain, senders, testing audience and brand. For the full guide see
[Campaign sending](campaign-sending.md).

**Brand.** In Email, Settings, each organization has a **Brand** row. Open it to
set the look that new emails take: colours, fonts, the logo, the signature, the
follow line, social links, the footer and the reply. A live preview sits beside
the fields, with any warnings about contrast or picture size. Warnings never
stop a save. Choose **Save** in the action bar when you are done. Changes apply
to emails made after the save. Templates that already exist keep their look.

**Templates.** A template that MemQL is writing appears at once in Templates,
marked **Writing**. The list checks again every two seconds while any template
is being written. Open the template to see "MemQL is writing this email", how
long it has taken, and **Cancel**. If the writing stops, the row shows
**Failed**. Open it to see why and to choose **Retry**. A finished email shows
as a normal draft. MemQL never publishes it. Emails are started from New email
in the editor or from Ask, not from the OS.

### Settings

Settings groups general preferences (About, Appearance, Ask, Apps), Access,
Cluster identity policy, Diagnostics, Benchmarks, Integrations, AI configuration,
Tokens, Keys, and this app's Logs. Which sections you see follows your grants.

The AI sections are **Doors**, **Levels**, **Rules**, and **Decisions**: where
inference can run, what a call needs, how it routes, and what actually happened.
Follow [AI settings](ai-settings.md) for the current controls and
[AI routing](ai-routing.md) for engine behavior. Older instructions to paste
OpenAI or Anthropic API keys into an OS "AI providers" page are superseded by
these source-specific setup flows.

Tokens distinguish personal and node credentials. Keys shows published identity
keysets and whether replicas agree. Cluster policy configures registration and
identity behavior; changes to token lifetimes apply when new credentials are
issued. Existing credentials do not silently acquire a new lifetime.

### What is deliberately NOT here

- **Deploy control.** Cutting a version, deploying and rolling back live in
  the VS Code extension's Deployments panel (`editors/vscode/src/deploy`),
  over `DeployControlService` -- see the
  [deployment console](deployment-console.md). Cutting an engine release is
  [release cutting](release-cutting.md).
- **Your own account.** Passkeys, sessions, personal access tokens, data export
  and the sign-in-policy switch are identity's own pages, at
  `identity.<domain>/me/{settings,devices,tokens,export}`. They are where the
  ceremony that registers a passkey has to run.
- **The server-rendered `/admin/*` console**, which answers `410 Gone`.

---

## Troubleshooting

| Symptom | Look at |
|---|---|
| Sign-in loops back to the sign-in page | `MEMQL_IDENTITY_CORS_ALLOWED_ORIGINS` must name `https://os.<domain>` exactly |
| `/authorize` answers 400 | the registered client's redirect URI must be the origin the bundle is served from, matched as an exact string |
| The browser reports a name mismatch at `os.<domain>` | the front-door certificate names exact hosts; check `os.<domain>` is a SAN and that the exact Ingress rule exists (`make frontdoor-hosts-check`) |
| Every asset 404s | the edge image was built without `SPA_DIST_STAGE=spa-build`, so `/app/os` is empty |
| A section is missing | it is role-gated; Settings -> Diagnostics lists what this session cannot see and why |
| A list is correct on load and never moves | the concept's `graph.node.*` events have no cross-node routing rule (`component/node/routing.go`) |
| Sign-in works, then fails, then works | the identity replicas disagree on their keyset -- Settings -> Keys |
