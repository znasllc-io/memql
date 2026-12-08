# `clients/os` — MemQL OS

The platform's desktop shell, served at `os.<domain>` (second named
front-door site, memql#4705). A real desktop over the cluster
(memql#4710): desks, windows, dock, files, widgets, Ask.
Design: `docs/superpowers/specs/2026-08-26-memql-os-desktop-shell-design.md`.

**Shell build** in About and Diagnostics identifies the compiled client bundle.
The release image's SPA stage passes the native builder's pinned `MEMQL_RELEASE`
as `MEMQL_OS_BUILD`; the server's runtime version is not used. Direct OS builds
may set `MEMQL_OS_BUILD` explicitly. When it is empty or unset, Vite retains the
private OS package version as its reproducible development fallback.
`TestSpaBuildReceivesThePinnedReleaseStamp` guards the separate Docker stage's
argument scope and its handoff to the OS build command.

Sign-in requires a secure browser context with the Web Locks API. The OS
serializes refresh-cookie responses across its tabs, including the initial
session probe. Browsers without that capability refuse sign-in rather than
race cookie rotation; credentials stay in memory and HttpOnly cookies.
Signed-out users enter the OAuth/PKCE login flow automatically, without a
separate landing-page button. The production login form shows both email-link
and passkey actions; the local installation remains passkey-only. Unavailable
identity services retain a retry view instead of an automatic redirect loop.
The normal OS authorization and callback stay in the current document, retain
one-use PKCE/state validation, and create a fresh credential source for each
sign-in. Identity handoffs share one quiet entry frame; initial cluster entry
waits briefly for readiness and setup facts before revealing the destination.
An unavailable readiness feed still opens the desktop after that bounded wait.

Identity and ownership setup live in OS. Before probing a session, OS reads
identity's `/auth/setup/state`: only an explicit `unclaimed` answer opens the
ownership wizard. Either unreadable bootstrap/owner signal shows an unavailable
view. The server reads the operator's `MEMQL_DEPLOY_PROVIDER`: only an exact
`docker-local` enables local setup without email. Local setup requires a passkey
and all subsequent local interactive sign-in uses passkeys; its contact email is
not verified. `azure`, absent and unknown values retain hosted verification:
email first, then mandatory passkey registration. Neither email verification nor
an enrollment grant is an owner session. After both required steps, `CoreGate`
decides who enters, on one question: whether the cluster reaches a model. While
it reaches none, owners and developers get the inference setup screen, unless
their own API key can pay (`inferenceStatus.keyAccount`, `chrome/keyLetsIn.ts`),
and everybody else gets the page "MemQL is not set up yet". Once it does,
everybody enters. A person's own model access (`desktopAccess`,
`chrome/useDesktopAccess.ts`, read once in `DesktopAccessScope`) decides only
whether they get Ask: with none set up, `canAsk` is false and the Ask widget
leaves their registry
([What an owner sees first](../../docs/public/operate/first-run.md)). Organization name is required; setup configures the existing
`self` account, stamps its owner, and ensures its account group and owner
membership before sealing the claim or issuing a session. Every step is
idempotent under the same claim lock. The optional “Title in organization” is
profile text (`primaryRole`), never an authorization role.

Setup's **Joining the cluster** step and **Settings → Cluster → Policy** share
one joining-policy editor. Invitation only is the initial default and requires an invitation; Approved
email domains allows exact listed domains (other domains may request access,
but must be added before they can be invited); Admin approval queues requests;
Open registration admits anyone after email verification. These are admission
rules, independent from the optional internal-domain list: after admission,
matching people receive the internal default role, other people start as
Readers, and an invitation's explicit role wins. Since client approval's step 4
admission also needs an account: a new person with no invitation gets in only
when a primary-staff role, a role scoped to a client account or a domain join
places them, and anybody else lands in Access requests with no account and no
session ([User provisioning](../../docs/public/operate/auth/user-provisioning.md#registration-modes)). Changes apply to subsequent
admission decisions and provisioning across replicas; existing accounts keep
their roles. Outstanding credentials retain their existing lifetime. Local
passkey-only installations retain that sign-in restriction in every mode.

**Users → Access requests** reviews pending requests. Approval names the account
the person joins and their role in it, and offers "Approve and invite" only once
both are chosen; it issues an invitation through the existing admission
authority, whose rules for an account apply. The roles follow the account, as
identity takes them: on the primary account one role of the cluster's own ladder
and no account role (identity derives it); on a client account a role below the
reviewer's own there and, as the cluster role, Viewer or one of its own roles. An address keeps one pending request,
however often it tries. Rejection requires a note.
A shared database lock serializes competing reviews. Creation and review events
broadcast across nodes. Notification recipients are optional; an empty list
uses cluster owners and admins. Notice throttling is shared across replicas,
and failed delivery leaves the request available for review.

Your picture opens Profile directly, on desktop and phone. Profile contains
your name and photo, storage, passkeys and sessions, personal access tokens,
personal sign-in preferences, Appearance, Ask, Apps, About and Diagnostics.
It has no Launcher tile, dock pin or app-selector entry. Sign out is inside
Profile; when Profile is unavailable to a session, Sign out remains in the
shell corner. Identity administers the installation's sign-in policy and brand,
access requests, signing keys, service tokens and audit trail. Email verification, invitations, recovery, and
external OAuth consent also render in OS. Old identity page URLs hand off to
`/identity/...`, carrying their parameters in the fragment rather than OS access
logs. Identity remains the authority: its structured representation requires the
exact configured OS origin (or a verified account front door), credentialed
requests, and CSRF on mutations. OS fetches the existing native identity and passkey routes through Edge on its
own origin, so its host-only security/session cookies work with third-party
cookies blocked. HTML identity URLs still hand off to OS; native routes are
exact-path and representation-gated, and unsafe requests still require their
original Origin and CSRF pair. OAuth/PKCE and device-bound email verification keep their existing protocol.

The Accounts program's app relocations keep existing capability names and
backend checks. A fixed map in `system/appDestinations.ts` preserves the old app
and section grant together, including custom grants; it does not grant unrelated
sections in the destination app. Old personal Identity links open Profile. Old
Settings links open their new home: Language in Concepts, app Access in Users,
and Benchmarks in Cluster. Cluster facts appear in Overview, and Data lives in
Settings beside Integrations. Accounts no longer offers its unusable billing
credential minting page. Generated agent-navigation metadata uses the same
admission conjunction. The Access editor shows the current destination while
retaining the original resource ID; the former Cluster grant controls both
Cluster facts and Identity sign-in policy. An older custom role with no
`app:profile` decision can reach only the personal sections its original
Identity or Settings door admitted; an explicit Profile deny wins. Saved deep
links resolve before destination-section admission. Desktop documents do not
persist windows.

The engine records, defaults and switches a session's account, announces
switches across nodes, binds the account at the stream, HTTP and UTCP entry
points, and reports it through `MyAccess`; the shell reads the `myAccounts` and
`accountSwitch` builtins. A person in multiple accounts chooses at entry with
the last account preselected, sees the current account beside the dock picture
and as the phone home title, and can switch from Profile → Accounts. The shared
shell list remains reachable when Profile is denied. A confirmed switch tells
the session's other tabs and reloads into fresh connection and module state;
`account_switched` and `account_left` stream closes are the fallback. An engine
without the session-account fields gets no list or switch controls.

Desktop caches, app views, client-scope choices and upload-resume records are
keyed by person and session account, with one legacy-value migration into the
first current-engine account. Theme and Ask preferences stay person-scoped.
New organization records default to the session's account. The narrower
row/role authorization boundary remains the later engine push: the UI does not
simulate it with a local account selection. Import and storage top-ups remain
separate unfinished pieces; production stamping/export activation stays under
its existing operator hold.

Passkeys keep their existing RP IDs. The identity host publishes
`/.well-known/webauthn` for WebAuthn Related Origin Requests from OS. Passkey
operations require a current browser with related-origin and WebAuthn JSON
support. Hosted email sign-in remains subject to account policy. Shared challenge
storage, a durable enrollment record and a fail-closed PostgreSQL ownership lock
coordinate replicas. Failed ceremonies can be retried; an attestation saved before
a transient graph-write failure resumes with the same credential and user IDs.
A lost enrollment cookie resumes through the registered passkey, or through a
new verification of the original hosted email. No competing claim can replace a
reserved owner. The setup table is private authentication state, never graph data
or client-visible session authority.

- **Desks** hold at most two auto-placed windows (solo centered, borderless
  or resting on one half, two-up split of the borderless area,
  swap/throw/snap by drag);
  a third app spills onto a new desk. Windows minimize to the dock,
  full-screen, close; apps navigate sections inside their one window. The
  rules are in DESIGN.md, "Windows on a desk".
- **Desktop items**: files are Library artifact shortcuts, with no dot,
  drawn with the Library tile's glyphs at the one size both surfaces share
  (the "ONE SIZE" block in `styles/index.css`). A file that cannot open yet
  (still uploading, or made on a computer that is offline) is drawn dim and
  still selects, moves and files (dropped on a folder while uploading, it
  goes in once the upload lands). Opening it does nothing and is not
  remembered, so nothing ever pops open later: an open that ran after the
  click would be refused by Safari's pop-up blocker. One line under the name
  says the rest: "Upload failed -- retry", "Computer offline", or "Ready" for
  about three seconds after an upload lands, when it can be opened
  (`items/deskFileState.ts`).
  Every icon behaves like
  a desktop icon (epic memql#4842): single click SELECTS, double-click or
  Enter OPENS -- a file hands off to VS Code, a folder opens the Files app
  scoped to it under the Desktop place. A desk folder is a SHORTCUT to a
  `v1:library:folder`: desk create/rename are Library mutations (rename
  from the item's context menu), and remove-from-desk removes the shortcut
  and never archives. The under-icon folder popover the foundation shipped
  is gone -- the Files window is the one folder surface. Widgets are
  desk-resident cards; Ask ships first.
- **Ask** is chrome, not a module: the dock orb and the desk widget open the
  same streaming surface. A window's title bar carries neither Ask nor a
  search button (José, Nov 19 2026): search lives in each app's page, on its
  `Refine` control. The dock's Ask opens with the focused window's context
  (what its app noted through `askContext`, e.g. a selected Bin item, plus the
  visible page's declared data); the phone's orb does the same for the open app. It takes dictation (#4747):
  hold the mic to talk, tap it to keep listening. Each turn uses the same durable
  work engine as Nexus. Its goals remain visible in Nexus; message menus offer
  copying and activity inspection. Explicit Stop cancels the durable goal; closing a viewer
  only detaches and never resubmits work. Conversation checkpoints and execution progress belong
  to the shared engine.
- **Roles**: one predicate (`system/roles.ts`) gates apps and app sections
  from `MyAccess.role` — the SLUG the person's user row carries, resolved
  against the ladder read from `activeRoles`, so a role this cluster authored
  for itself gates exactly like a seeded one (epic memql#5166). Presentation
  only — row authz stays the engine's. A requirement is a LADDER MINIMUM (`{ min }`) or an explicit SET
  (`{ any }`), and the set form exists for exactly one reason: Settings ->
  Integrations is owner-or-developer and the ladder puts `admin` between the
  two, so `{ min: "developer" }` cannot leave it out (epic memql#4819).
  The minimum stays the default and the common case — reach for the set only
  when a requirement is genuinely non-monotonic, and say why where you
  declare it.
- **Theming**: `--os-*` token packs on the root (`data-os-theme`); mode
  (light/dark/system) is orthogonal. The Fold wallpaper is two static tonal
  planes derived from the active theme's ground and ink. All themes use the
  same approved geometry; no graph, animation or canvas runs behind windows.
  The desk numeral keeps its own theme token and placement. A pack is DATA,
  and Themes in the Launcher is the drawer that sells them (#4745). Windows,
  widgets and sheets re-inherit the tokens but do NOT carry the attribute.
- **Persistence**: `system/store.ts` (`DesktopStore`) — versioned
  localStorage; desks, items, pins, theme. Never windows.
- **The interface language**: [DESIGN.md](DESIGN.md) — the twelve
  rules every app surface follows: Head-first sections,
  filters behind one Refine affordance, quiet sort, the control line,
  one container grammar. When a rule and a surface disagree, the surface
  is wrong. For UI/UX work, start with the repository's
  [memql-ui-design skill](../../.agents/skills/memql-ui-design/SKILL.md), which
  loads this language, Supervised Visual Composition and the available
  `frontend-design` skill. Follow the [design and verification workflow](DESIGN.md#applying-them),
  including the owner's minimal-interface preference and real-browser review.
- **Return positions**: shared window navigation restores each page and nested
  scroller on Back and breadcrumbs, including delayed reads. Tabs and fresh
  navigation start at the top, including a click on the active tab.
  Use stable `Head navigationKey` values for record pages and `usePageScroll`
  for workspace view identities; never add app-specific scroll cleanup. See
  [the interaction rule](DESIGN.md#returning-to-the-same-position).
- **Loading and nested navigation**: every app uses content-shaped, text-free
  skeletons for missing content, keeping accessible status labels off screen.
  Use `RecordListSkeleton`, `ContentSkeleton`, or `InlineSkeleton`; preserve
  loaded content during refresh and show failures separately. Sibling views
  inside a page use `LocalTabs`, like Fleet's Model Library and machine detail.
  Filters and saved preferences are not tabs. See [the rules](DESIGN.md#loading-is-the-shape-of-the-content-never-a-message)
  and [coverage](qa/loading-and-navigation.md).

- Phone keeps its own chrome (tab bar, one app at a time, Ask sheet);
  layout is keyed off pointer/hover, never width alone.

Pure state machines live in `src/system/` (tested without React); chrome
in `src/chrome/`; the app/widget contracts in `src/system/registry.ts`;
the shared kit in `src/kit/`. Every app is real: Settings, Fleet, Users,
Deployables, Training, Files (#4721), Accounts (#4800), Campaigns
(#4827), the Materializer (#4977), and the operator surfaces the portal
was the only home for -- Concepts and Cluster (epic memql#5009) -- the
last stub went with Files, and `StubApp` with it.

**Connections are shared platform settings.** `modules/connections` owns the
GitHub account/organization interface, Shopify store connection wizard and the
provider tabs reused by global Settings and Deployables Settings. The shell
retains one collection per connection concept. Provider callbacks return to the
app and Settings surface that began authorization. An app selects a connected
resource for its own work; it does not create a private copy of the account.
GitHub retains its existing personal credential and installation records.
Shopify uses personal `v1:platform:externalConnection` selections pointing at the
integration's store record; removing a selection changes no store or deployed
site. New selections require verified provider authorization on the server.

Ordinary connection screens never ask for client secrets or API tokens. Shopify
registration is operator configuration; an unconfigured installation shows the
setup requirement. Shopify store selection starts on Shopify, never in a manually entered domain
form. The OS preserves the signed App URL launch through sign-in; the server
verifies it before beginning session-bound authorization. Storefronts identify
Shopify development stores as Sandbox and require review before replacing the
active store. The sandbox and production stores may have different Shopify owners.
Storefronts choose an authorized store using the shared wizard
and keep serving design previews until connected. A storefront's Store is the
first of the connections on its page (`StorePiece`, for a person who holds the
store part). See [Connect Shopify](../../docs/public/operate/shopify-connect.md).

A storefront's Visit action opens a page in the deployable's place
(`Deployables > <name> > Visit`, never a dialog) offering **Testing** and
**Production**, with each URL and its connected store. Both use the same
published build. Testing has a stable `test--<hostname>` address; Visit opens it
with private access handled automatically. Production always uses its own
binding, even when the browser holds a Testing session. Either destination may
use a sandbox, both may use the same store, and an unconnected destination shows
design preview. Every other kind of deployable has one address, and its page
links straight to it in a new tab.

On the Visit page, a deployable whose calls are on but whose sandbox has no
calls runtime (`sitePreviewReadiness` reports `sandboxCalls: false`) gets one
caption under the destinations: calls are not available on the sandbox. Only
the engine knows the installation's calls mapping, so the page never guesses.

A deployable's **Statistics** (lucide `ChartLine`, after Logs in its head, and
absent on a draft, which has never served) opens a page in its place
(`Deployables > <name> > Statistics`, `apps/deployables/statistics/`), drawn
with the kit's statistics pieces ([DESIGN.md, Statistics](DESIGN.md#statistics)):
who came, then Pages and Sources, Countries and Devices, then Health. A list
holding more than eight rows offers "All pages" (sources, countries, devices),
which opens the whole list one step further down the trail, never a pop-up. The
period is `statisticsPeriod` in the app's settings, shared with the Overview's
Websites section, which adds up every deployable the person may read, kept to
the client they chose, in one `siteStatistics` call that names no deployable,
and remembers that client in `statisticsScope`.

## Right-click belongs to the shell

**The browser's context menu is OFF by default and opted back INTO**, at the
shell root (`chrome/browserMenu.ts`, attached to both `os-root` elements).
Back / Reload / View Page Source over a desktop window is the loudest tell
that this is a tab.

The default is inverted at the ROOT rather than audited per element on
purpose: suppressing per element means every new control is one somebody
forgot, while suppressing at the root means a new control is silent unless it
asks to speak. A surface with its own menu (the desk background, a desk item,
a dock pin) still calls `preventDefault` and shows it; the root handler
running afterwards is a no-op.

**Three exceptions, because there the browser's menu IS the feature** and the
shell has no replacement for it: an editable field (cut/copy/paste — without
it, someone with no keyboard shortcuts cannot paste a worker token), a live
text selection (copy), and a link with an href (copy address). The rule is
"nothing happens where nothing is offered", not "nothing ever happens". When
the shell grows its own clipboard menu, that list shrinks.

## The rail stops short of the corner

A scrolling box is a rectangle inside a container that clips to a radius, so
the last stretch of the rail runs under the curve and is cut off. Of the three
obvious fixes only one works: a scrollbar is painted in its own gutter at the
box's edge and **cannot be moved inward**, and "move it up" is the same
operation as shortening it. So the TRACK is inset -- the thumb never travels
into the curved band, the content still scrolls end to end, and no layout
moves.

The inset is `var(--os-radius)` rather than a fitted number: a point further
than r from the corner in either axis is outside the curve by construction, so
it stays correct if a window is ever rounded more. A hand-fitted value would
silently start clipping again that day.

**Setting `scrollbar-width` or `scrollbar-color` switches Chrome to the
standard scrollbar, which ignores every `::-webkit-scrollbar` rule.** This is
the trap, and it is silent: the first cut applied both standard properties to
`*`, which made the whole `::-webkit-` section inert -- the inset thumb, the
transparent corner, the suppressed end buttons and the track inset -- and
Chrome drew its own bar with stepper arrows, the bottom one sitting in the
rounded corner. It looked deliberate, which is exactly why it survived a
design pass: a tinted, rounded rail is what you would expect those rules to
produce. The standard properties are therefore scoped to engines that have no
pseudo-elements, with `@supports not selector(::-webkit-scrollbar)`.

It was found by tinting `--os-rail` hot pink in a scratch harness and looking
at it. **If a scrollbar rule seems not to apply, tint it before theorising** --
the failure mode here is a rail that renders plausibly while none of your CSS
is running.

Firefox exposes no track geometry under `scrollbar-width: thin`, so its rail
is still clipped there. Known, and not worth a scripted custom scrollbar --
that trades a cosmetic clip in one engine for a scroll surface that behaves
like the platform's in none of them.

## Live surfaces: the arrival cue (the rule, not a suggestion)

Every live list in the OS renders through `kit/LiveList`, and the reason is
this cue. When a subscription changes something a person is looking at, the
change announces itself **once, quietly, and then it is gone**. It is never a
count, never a badge, never anything that waits to be dismissed -- an unread
marker turns news into a chore, and this is the opposite of that.

The mechanism is already built; what a new surface has to get right is what it
feeds it.

- **A new row rises and rings.** An updated row rings only. Both decay on the
  clock (`live/arrival.ts`, `TICK_TTL_MS`), not on the next data change, so a
  quiet list settles by itself.
- **The ring is a `box-shadow`, never a background.** Almost every row paints
  its own opaque plate, and a background animation underneath one is invisible
  -- it costs the same and announces nothing. This was live for a while and
  fired on nothing.
- **Reduced motion still gets a cue**, held for the life of the tick and then
  removed. "No animation" left those readers with no signal at all, which is a
  different failure from the one the setting asks about.
- **A HEARTBEAT IS NOT NEWS. This is the one that goes wrong.** The
  `fingerprint` prop decides what counts as a change, so anything named in it
  announces itself. Liveness fields -- `lastSeenAt`, `lastSeen`, `lastUsedAt`
  -- move on a timer for every row forever, and naming one turns the whole
  list into a strobe on a 15-second cycle: the standing badge this cue exists
  not to be. Fingerprint what a **person** would call a change (a rename, a
  revocation, a status flip, a label edit) and leave liveness to the thing
  that already displays it continuously, the dot.
- **A resync is not an arrival.** The reducer treats any snapshot following a
  non-live state as a baseline, so a reconnect does not re-animate the world.
  Re-baseline deliberately when a FILTER changes, by keying the `LiveList` on
  it -- revealing rows the browser already had is not the cluster sending
  them.

`test/fleet/machines.test.tsx` pins both directions: the cue fires on a
rename, and stays silent on a heartbeat.

## Fleet, the first real app (memql#4729)

Fleet retains one machine feed for the OS and one app-session and routing-policy
feed per Fleet window. All use the shared retain/reconnect lifecycle: events
fold in place, reconnects reseed after subscription restoration, and teardown
releases listeners. Caller-scoped feeds include the actor in their identity and
apply the named read's owner filter to incoming events (including cluster owners).
Workspace feeds also filter owners; model downloads filter owner and machine;
workbench replicas filter node type. App-session details retain a separate scoped
feed only while open because list reads omit recording details.

Equipment's Recent work shows the latest five matching sessions from the loaded
recent history. All app sessions opens Activity only when this machine has more
than five loaded sessions. Both views share one
feed; a payload event causes no additional list read. Machine Activity retains
durable queued/running/terminal receipts and completed tool calls, alongside
app sessions and the earlier model ledger. The holding agent writes activity
for both local and forwarded calls; model activity contains no prompts or output.
Computed catalogs, recommendations, inference choices and routing facts use
`useGraphRevision` to invalidate from their persisted inputs, with reconnect
and focus recovery. Reads with no broadcast source retain `AutoRefresh` recovery.
Do not poll healthy graph feeds or automatically repeat probes or writes.
Failed initial reads also need recovery, even if a collection has no prior rows.

By-id live rereads use the SDK's quoted string literal for every opaque row ID.
The OS test connections decode that literal before looking
up their seeded rows, including escaped characters and spaces. Treating the
quoted value as a bare token silently misses the row and leaves stale UI data;
opening a seeded detail alone cannot prove that its subsequent reread worked.

Browser return uses `live/resume` for coalesced focus, visibility, online and
page-restoration events. `OsConnectionProvider` wakes the existing connection;
SDK reconnect attempts are serialized. `ConnectionNotice` owns delayed feedback
in both desktop and phone chrome; short interruptions never blank an app.
`useLiveCollection`, `useGraphRevision`, `AutoRefresh` and Ask recover reads from
this lifecycle. Typed transport loss is distinct from a refused read or an
uncertain write. Never suppress the latter or automatically resubmit it.
Mobile Ask occupies all content below the shell header. A recovered waiting
snapshot replaces a stale streaming counter with its needs-input card and opens
the matching run in the phone's Nexus view.

Machine tabs end with **Activity**, then **Settings**. Apps shows the platform's
supported apps directly, separating installation, sign-in, permission and
subscription reports. Missing setup starts an owner-scoped work goal for the
selected machine; only a subsequent Cockpit report changes readiness.
Settings contains General
controls, inline Sharing and reported machine information in the same section
grid. Sharing's live counts use the retained machine feed; directory reads
invalidate when source records change and recover through the visible view's
refresh lifecycle. There is no separate
Sharing tab. Fleet's app-level Settings still contains the app's preferences.
Routing labels and sharing use `CardCollectionEditor` with `CardCarousel` for
the same search/add line, editable cards and paging. Sharing searches the
authorized directory and edits grants; it does not create or rename identities.


`src/apps/fleet/` is the promotion of the foundation's read-only exemplar
into the whole app: **Machines** (rename, operator labels, remove,
per-machine detail, and the guided cockpit install), **Routing** (routes,
rules, the machine choice and the history of what served -- see
`src/apps/fleet/routing/`), **Workbenches** (per-plan workspaces by replica),
and its own **Settings**.

**API keys live in Settings, not Fleet** (`src/apps/settings/apikeys/`): a
person's own keys at Anthropic and OpenAI and the keys lent to them. Fleet
opens for owners and developers only, and a key's owner must always be able to
reach it, so the section sits beside Vendors with NO floor of its own. It is
the one Settings section a user or a viewer holds, which is what puts Settings
on their desktop. Adding a key is the part (`execute app:settings/apikeys`,
seeded on every predefined role).

**"The cluster's account is set up" and "it pays for me" are two facts**
(owner decision 2026-11-22). `inferenceStatus.federationConfigured` is the
first and is the same for everybody. `clusterAccountOpen` is the second: the
cluster's vendor account pays for the cluster's own work, and for a person only
when its owner allowed them (`execute app:settings/clusteraccount`). Every
surface that says a vendor can serve THE READER reads the second through
`clusterAccountPaysFor` (`src/apps/settings/routingFacts.ts`), which falls
back to the first on an engine that predates the rule. The Access editor names
the part by what it grants ("Use the cluster's vendor account"), as it names
`app:settings/apikeys` "Add API keys": neither has a section to be named
after.

**API keys is deliberately NOT a live surface.** A key's rows publish no graph
event, by design: an event carries the whole row, the sealed value included, to
every subscriber. So there is no collection to `retain()` and none may be
added. The section reads through the `vendorKey*` builtins (`useVendorKeys`),
reads again after every write of its own, and catches what somebody else
changed (a key lent to you, a key the vendor refused) with `AutoRefresh`. The
pasted key is typed into a `conceal` input (`kit/controls`), which is
uncontrolled on purpose so the value is never written into the page's markup.
It lives in the wizard's own state and the field's value, leaves in the one
call that adds it, and is never in a draft store, the page context Ask reads,
a client error report or browser storage.

Five things about Fleet generalize to every app epic after it:

- **A flow the person walks away from lives ABOVE the section.** The guided
  install (`fleet/addMachine/`, design record
  `docs/superpowers/specs/2026-09-08-cockpit-install-wizard-design.md`) is
  a PAGE that replaces the Machines list (rule 11) over the kit `Rail` and
  `ActionBar`, and its state -- the draft, the minted token, the matched
  registration -- is held by `FleetApp` through `useAddMachineFlow`, because
  the section unmounts on every section change and the person is in a
  terminal for minutes. The token never touches storage; closing the window
  is the same act as "leave, keep the token", and the page says so. The
  registration is MATCHED by the mint's identity, never counted: the
  population grows for every reason but this one. The pure reading
  (`addMachine/flow.ts`) is tested on fixtures; the page through the fake
  connection. The install step presents the install command and, when asked
  for, a second local-model setup command. `CopyField` copies only from its explicit copy icon and confirms success in place. The standalone token is available
  under “Connection token”; it is still never persisted. Shared `TrailRow`
  provides the single contextual help entry on desktop and phone, with a
  placeholder modal until the walkthrough video and option documentation ship.

- **A live surface must be RETAINED.** A `LiveCollection` opens its
  subscription and runs its seed from `retain()` and from nowhere else;
  `subscribe()` only registers a listener. A surface that subscribes without
  retaining renders "Loading from the cluster" forever, with nothing thrown
  and nothing logged. `live/useLiveCollection.ts` is the one place that
  contract is honoured — use it rather than constructing a collection.
- **Check the routing rules before deciding a concept is dark.**
  `v1:worker:registration`, `v1:worker:routingPolicy`, `v1:worker:appSignIn`
  and `v1:workbench:workspace` carry explicit broadcast rules
  (`component/node/routing.go`); `v1:cluster:node` carries one through the
  `v1:cluster:*` wildcards in the same file. Machine activity and invocation
  receipts now broadcast created/updated events, and `v1:router:call`
  broadcasts creates. Model profiles, catalog reviews/research settings and
  embedding bindings also broadcast their changes. Computed reads subscribe
  to those real inputs rather than inventing a virtual concept stream.
  The first cut of Fleet got
  `v1:cluster:node` wrong -- reasoning from the absence of a rule with the
  concept's NAME in it, rather than reading the patterns -- and printed the
  mistake on the page as operator-facing copy.
- **Errors render in surface, never as toasts** (`fleet/ui.tsx`): a
  refusal is usually the server's own sentence and belongs beside the
  control that produced it.
- **Per-app settings** are their own versioned, sanitized store
  (`fleet/settings.ts`) rather than a corner of the desktop document, so an
  app learning a checkbox cannot cost anyone their desks.

## Resource browsing and session retention

Use `RecordList`/`RecordRow` for resource directories and `LoadMore` with
`usePagedCollection` for their data. Rows use spacing, plain metadata and
status text; horizontal row rules and boxed chips are suppressed within the
shared row. Names, descriptions, provenance, actions and keyboard focus remain.

Browse reads return ten recent records. Search and resource filters run on the
server before pagination; the cursor is opaque and the server owns its order.
A selected record has an independently authorized by-id read, so an older link
never requires walking the directory. A displayed partial count is marked with
`+` or `shown`; exact folder/facet counts come from separate authorized reducers.
Complete finite choice catalogs remain explicit, demand-driven editor reads.
When two paged feeds form one ordered list, `useMergedPagedCollections` exposes
another ten only after both current frontiers cover that window with enough
projected rows, or are exhausted. While an initial source is unresolved or live
removals leave holes, the view exposes only a provably ordered prefix. It fills
holes up to the already-requested limit, without growing that limit or reading
when every consumer is hidden/closed. Failed repairs stop and expose the normal
retry/reconnection state; an unknown empty prefix is never claimed as empty.
Page counts alone cannot prove the merged records are the most recent.
Overlapping repairs/advances share one promise across windows; a Load more click
during repair still requests the next ten. A transport interruption, abort or
busy no-op is not page completion; a successful sibling is retained for retry.

`live/sessionCollections.ts` owns one store per authenticated connection.
Collection keys include every query argument; committed visible consumers retain
them. Closing a window stops its subscriptions after a five-second navigation
grace period while preserving rows, cursors and loaded page depth in memory.
Reopening shows that cache immediately and repairs missed changes in the
background. Sign-out closes the store; a document reload starts a new session.
No resource cache is persisted to browser storage. Legacy composed feeds that
close over component setters explicitly opt out of retained caching.

The SDK subscribes before seeding and reconciles buffered events by version.
Identical graph filters share one wire subscription, and individual consumers
release independently. Computed views request compact ID-only notifications and
coalesce bursts before refreshing. Session-backed reads own resume recovery;
periodic refresh controls disable their separate resume trigger. Computed
views pass `onPaneResume` to `useGraphRevision` and request
`reseed({ ifIdle: true })` for that courtesy repair: reopening after the grace
period must not queue a second copy of the repair started by session retention.
Actual graph invalidations still use ordinary `reseed()` so a change during an
in-flight read queues a following read instead of getting lost. Scoped detail readers reject unrelated event IDs before
rereading. Unseen id-only directory events trigger a coalesced bounded refresh;
older full-payload events cannot grow a partially loaded recent directory with
unrequested historical rows. Reconnect, load-more failures and late responses
preserve the last usable answer and never replace a newer live update.

Regression evidence, fixture sizes, access checks and reproducible timings are
recorded in [the resource-list audit](qa/resource-lists.md) and
[engine execution evidence](../../docs/internal/qa/os-list-performance/README.md).
Timing is measured separately; deterministic tests enforce row/page/request and
payload bounds, correct cursors, authorized scopes and race handling.

## Users, the second app (memql#4733, rebuilt by epic memql#5167)

`src/apps/users/` is People, Groups, Roles, Logs and Settings: three nouns,
three lists, and a page for every record. It was a roster, a separate
invitations list and three admin actions in a panel appended beneath the list;
nothing in the shell created a role, drew a group, or connected a person to
either without switching sections.

Five things about it are the rules a FOURTH app gets wrong by default.

- **The roster is TWO FEEDS, and there is no Invites section.** An invitation
  is a person who has not arrived, so `PeopleSection.tsx` joins `searchUsers`
  and `pendingUserInvitations` through `useTwoFeedView` and `roster.ts` folds
  them into one list. Answering "who is on this cluster" in two places made
  somebody looking for a colleague know first whether that colleague had
  accepted -- which is the thing they were trying to find out. The join must
  go through `useTwoFeedView`: a `useLiveView` transform that read the second
  feed caches against the FIRST snapshot, so a row arriving on the second one
  while the first is unchanged is folded into nothing, silently.
- **Read the routing rules for BOTH your concepts, and expect them to
  differ.** `v1:identity:user` carries a `created` broadcast and deliberately
  NO `updated` one -- the row churns on `lastSeenAt`, so broadcasting updates
  would strobe the mesh forever. `v1:identity:invitation` carries both,
  because an invitation is a human action, and so do `v1:identity:group` and
  `v1:identity:groupMembership`. That asymmetry is the whole exemplar (an
  acceptance moves a row off the list live) AND the whole cost: a role change
  produces no event, so `PersonPage.tsx` re-reads **on open** and every write
  hands its accepted value back. Do not add the missing rule.
- **The offered rungs mirror `auth.MayAssignRole`, and rank alone gets it
  wrong.** `assign.ts` is that mirror, rule by rule, and two of them are the
  reason it cannot be `rank < myRank`: developer (300) ranks ABOVE admin (200)
  and holds strictly fewer `principal` verbs, so rank alone would let a
  developer mint an admin who can then re-role anybody; and an account-scoped
  role is holdable only by a member of that account. `RoleSelect` shows human
  role names; unavailable choices carry an explanatory hint. Ownership is
  transferred in account settings and is never an assignable role option.
  The server remains the authority for every change.
- **There is NO membership feed, and there must not be.**
  `v1:identity:groupMembership` is one row per person per group in the
  cluster, forever, including the removed ones the concept keeps as history --
  so `useGroups.ts` reads `membersOfGroup` per opened group and
  `groupsForUser` per opened person. Both are still LIVE: the subscription is
  scoped by CONCEPT and cannot be scoped by argument, which is exactly what
  `inScope` is for. The roster's group facet costs one read of the ONE group
  somebody picked, and none when they pick nothing. Nobody stands in a client
  account's group by rule any more (client approval design 2026-11-28, step 1):
  a primary person is in the primary account by their role and in a client
  account only where its own rows place them, so the group page has no
  "Managed by" band, and a primary person's page lists their membership rows as
  anybody's are, under one sentence saying a client account counts them only
  where its People lists them (`test/users/person.test.tsx`,
  `test/users/groups.test.tsx`).
- **The grid's vocabulary is pinned to the seeds.**
  `ROLE_GRID_VOCABULARY` in `apps/users/grid.ts` is a single-line literal, and
  `component/memql/role_grid_os_parity_test.go` holds it equal to the (verb,
  resourceType) pairs `dsl/rbac/seeds.memql` grants -- the way `OFFERED_KINDS`
  is pinned to the site enum. A pair the OS offers that no seed names is a
  checkbox nothing can store: the write succeeds, the row lands, no resolver
  asks that question, and the person sees a permission that does nothing. A
  pair the seeds grow that the grid does not draw is a permission nobody can
  grant from the shell. Both sides keep working, which is why it is a gate and
  not a review note.

Account management uses `AccountAccessEditor` from both Accounts and Users.
Its `accountAccess` response is a reduced, account-scoped roster. Client managers
never need the global user directory. Read-on-open/reconnect snapshots show their
read time and offer Refresh; successful writes replace the snapshot, and a server
revision refuses stale edits. `accountAccessUpdate` commits batches, ownership
transfer and app assignments atomically. Primary developers and the primary owner
choose a client's app ceiling, from outside the account too; its owner, developers
and admins manage that account, while members and viewers receive apps directly or
through custom groups. Managers receive the account's app ceiling. Owner is a single
account reference, never a membership role.

`MultiPicker` in the kit reuses Fleet's search-and-add interaction for people,
groups and apps. It retains checked choices across search, paging and failures.
`RoleSelect` and `RoleTag` show readable names without numeric rank graphics.
`GroupPicker` and the cluster role picker remain domain adapters over these shared
controls. `InvitationDelivery` preserves the one-time link when delivery fails.
The account roster includes scoped pending Viewer invitations and their revoke
control; invitation issuance still uses the IdentityAdmin credential lifecycle.

The existing global directory and legacy unbound/archived group views retain
their scoped live feeds. `refusals.ts` maps integration refusal codes, with
`test/users/refusals.test.ts` checking that new codes remain named; a refusal
is read once the frame the server puts round an engine error is taken off
(`describeRefusal`), as every builtin refusal arrives in it.

Every section is a view union with ONE `Head` per view, the
`DeployablesSection` sibling-views form, and `test/users/layout.test.tsx`
walks all of them: two Heads in one scroller is the tell DESIGN.md rule 11
names, and this app was one of the two that appended a panel beneath its list.

## Deployables, the third app (memql#4725, recomposed by epic memql#4885)

`src/apps/deployables/` is what this cluster serves for people, and the one
flow that composes it, deploys it and manages it afterwards. Three sections --
**Map**, **Deployables**, **Settings** -- where there were five: Actions, Sites
and Packages retired, because "create a deployable, give it an address, bind a
domain, tie it to a client" was four screens for one intention. The map is
untouched and stays first.

Ten things about it are new rules rather than repetitions of the apps before
it. The first nine are the compose epic's, and they are the ones the next
multi-step surface in this shell will get wrong by default; the tenth came out
of the Packages half this passage replaces and survived it unchanged.

- **THE RAIL IS THE FORM.** Composing a deployable, watching it deploy and
  reading its standing status are ONE vertical device, top to bottom: Source,
  What it is, Where it lives, Build, Live. Not a stepper beside a status
  panel, not a wizard modal, not numbered circles with Next and Back. The
  order is a law the pipeline enforces (`stage -> roll -> publish`, reversed
  on rollback), which is what earns a sequenced device at all -- normally the
  most over-used structure in software design. The Head's ONE action follows
  the state; the next unanswered stop is the open one; an earlier stop reopens
  on click. A stepper would have been a second device beside the rail, and a
  refusal at step four would page somebody back to step one to re-read it.

- **`railFor` READS THREE WAYS, AND EACH MODE READS DIFFERENT ROWS**
  (`page/rail.ts`, pure, no DOM; `page/Rail.tsx` draws the result).
  `deploy` is the six-stage reading over one `DeploymentRow`, reproduced
  exactly -- its tests moved into the mode unmodified, because the D6 rail was
  already right and a rewrite of a correct reading is a rewrite of its bugs
  back in. `standing` reads the target's five stops off the rows: the package,
  the NEWEST run whatever its status, and the site. `compose` reads the same
  five stops as INPUTS -- answered, being answered, not reachable yet, or
  parked by a refusal.

  Two consequences worth knowing before adding a fourth mode, because neither
  needed one. An IN-FLIGHT run is reported inside `standing`: the stop the run
  is at is `current` and every later stop is `ahead`, which is how "the same
  stops report progress during a deploy" is true with three modes. And a
  REFUSED run does not dim the stops after it -- a site that was live before a
  redeploy failed at Build is still serving, and a rail reading it as "not
  reached" would be lying about the one fact somebody came to check. The
  skipped-stage rule survives unchanged and is still the point: a prebuilt app
  draws Build skipped, "its built output is in the source", because a person
  counting missing steps cannot tell a fast deploy from a broken one.

- **A KIND'S SHAPE LIVES IN THE TARGET REGISTRY, NOT IN THE PAGE**
  (`targets.ts`). A target states its address stop, its build surface, its
  live states and its row, and every stop renders from it -- so the page has
  no branch on "which kind is this", and the Build epic changes what the Build
  stop SAYS rather than where it is. `web` is the only registered target;
  ios / android / macos are the design's table and not code, so nothing
  renders a control for them. **`OFFERED_KINDS` is a single-line literal on
  purpose**: `component/memql/site_kind_os_parity_test.go` reads it out of the
  file and holds it equal to `v1:platform:site.kind`, the way
  `TestFleetOnlineWindowMatchesTheClients` holds the online window equal across
  client and engine. A kind the OS offers and the enum does not is a form
  somebody can fill in and nothing can store.

- **THE HEAD HAS ONE ACTION AND IT FOLLOWS THE STATE** (`page/head.ts` names
  the state, `headActionFor` in `page/rail.ts` answers it): Analyze, Deploy,
  Make it live, Deploy the update, Retry, Redeploy -- plus the quiet Ask and
  Open beside it. **Null is a statement, not a gap.** A system-owned row, an
  archived deployable, an archived source and a reader each get NO lifecycle
  control rather than a disabled one, for the reason this app already gave
  once: six greyed-out buttons are six controls somebody has to read past to
  learn they are not for them. A run at a non-terminal stage also gets none --
  a button beside a moving rail is a button competing with it.

- **THE LIST IS ONE `LiveList` OVER THE SITE FEED, JOINED CLIENT-SIDE TO THE
  PACKAGE FEED.** One row per thing that serves or will, so a package with two
  apps is TWO rows sharing a source, grouped under it -- not one row somebody
  has to open to discover it is two things. Each row carries the standing rail
  in its `compact` form: the same five marks, no labels, each carrying its
  label as its accessible name. A row is read as the shape it opens into.

- **THE PENDING-RUNS FEED IS THE FOURTH FEED AT THE APP ROOT.**
  `packageDeploymentsPending` retains active work and review gates, never full
  deployment histories. Leave preserves analysis and the list shows Analyzing;
  opening its row resumes Configuration or Review from persisted run state.
  Cancel targets the exact run, using the same durable cancellation flag on
  every replica. `packageDeploy(background:true, confirm:false)` persists the
  run and returns its ID before fetching; request teardown does not stop it.
  Terminal runs leave the pending feed. Registered sources with no report keep
  a setup row, so a failure after leaving is still reachable in its timeline.
  An unplaced, stopped setup offers Discard with name confirmation; a scoped
  app offers Deactivate instead, leaving sibling apps alone. Leave only navigates.

- **A CREDENTIAL IS A CARD, AND THERE IS NO TYPE THAT COULD HOLD THE VALUE**
  (`sources/rows.ts`, `sources/useSourceCredentials.ts`). `CredentialRow`
  projects label, host, fingerprint and status; it has no field for a token,
  so a row that carried one would be dropped here rather than rendered. There
  is no chip, fact or tooltip in this app that could show a value.
  **`lastUsedAt` is the heartbeat rule's second sharpest case** after
  `lastCheckedAt`: the fetches of every source under a credential write it,
  the ten-minute poll feed included, once an hour while any of them runs, so
  naming it in the arrival-cue fingerprint would ring the card on a timer for
  as long as anything tracks a repository. The fingerprint is label, status, host and fingerprint;
  `lastUsedAt` and `revokedAt` are displayed and never rung.

- **A STOP OWNS ITS OWN REFUSAL** (`page/stops/*`, one component per stop).
  Every refusal renders AT the stop it belongs to -- the OS's headline above
  and the server's sentence beneath, verbatim -- and the rail marks that stop
  stopped and every later one unreached. A refusal with no known code renders
  under a NEUTRAL heading with the server's sentence alone, never under a
  guessed one: `packages/refusals.ts` keys copy by code, and
  `test/deployables/refusals.test.ts` reads `component/packages/refusal.go`
  AND every inline code raised across that package, so a code the engine can
  emit and this build has no name for fails the build rather than reaching a
  browser unnamed. No toasts, no dialogs, no `window.confirm` -- a refusal
  inside a modal that then closes is a refusal nobody can re-read.

- **SOURCES HAS ONE CATALOG; SETTINGS DOES NOT REPEAT IT.** A configured
  repository is the record, with its GitHub identity, organization or personal
  target, repository and branch shown together. Credentials and installation
  bindings supply verified access metadata; they are not separate Sources
  rows or sibling Accounts/Repositories lists. Open a source to manage its
  access and repository settings. Settings links to that same catalog rather
  than rendering a second credential roster. Creating or restoring a source
  belongs to Add deployable. Removing its catalog entry is separate from
  archiving its deployment lifecycle or disconnecting its shared GitHub grant.

- **A CUE AND A STANDING MARK ARE DIFFERENT STATEMENTS, and the update needs
  both.** The arrival ring says "this just changed" and decays on the clock;
  the update chip says "there is a newer version than the one you are running"
  and stays until the live site runs it. A deployable's page reads that off the
  runs it holds (`updateWaitingFor`), because promoting a candidate re-points
  the site and never moves the source's own `deployedVersion`; the list's
  source word still reads the source's record. A cue alone would make the news
  visible only to whoever happened to be looking. A chip alone would make it arrive in
  silence. `updateAvailable` is named in the fingerprint DESPITE being written
  by a ten-minute poll, because the engine's feed only writes it when the
  upstream actually moved -- so a flip is news by construction rather than a
  heartbeat.

The rules the app was built on in memql#4725 all still hold, and three are
worth restating because the recomposition tested each of them:

- **ONE FEED PER CONCEPT, RETAINED AT THE APP ROOT.** The list, the map and
  the page are readings of ONE retained `LiveCollection` of sites, and a
  second `useSites()` inside the map would open a second subscription and run
  a second seed, free to disagree with the first about what the cluster holds
  -- the one failure an app that is a picture and a table of the same thing
  must not have. **The rule is per CONCEPT, not per app**: sites, packages and
  credentials are three concepts and three feeds, and three concepts cannot
  disagree because they describe different things. The parked-runs feed above
  is the fourth, and the reason it is written down is that it is the only one
  that needed an argument.
- **`v1:platform:site` BROADCASTS BOTH created AND updated**, unlike
  `v1:identity:user`, which broadcasts creates and deliberately not updates
  because the row churns on `lastSeenAt`. That asymmetry is what makes the
  headline true with no engine work: a CI publish through
  `POST /sites/{id}/bundles` flips `bundleRef` on a node nobody in the browser
  is talking to, and the row changes under the person watching it. The same
  went for this epic's rows -- `v1:platform:sourceCredential` needed broadcast
  routing rules in `component/node/routing.go` before the Sources group and a
  Source stop's credential chip could be live. Read the ROUTING RULES before
  deciding what a concept's live feed does.
- **NOTHING IS INSERTED LOCALLY.** A created site, a new credential and a new
  source each arrive on their own broadcast with the arrival cue, exactly like
  one somebody else created. The Source stop marks a `bundleRef` flip because
  the VALUE changed, not because a tick fired -- an `updated` tick fires for a
  rename too, and a marker driven by it would announce a publish that did not
  happen.

Two things the app deliberately does not do, both inherited and both still
true. There is no raw `bundleRef` editor anywhere (a field that accepts any
URI is a way to point a live site at nothing). And a `systemOwned` row renders
NO lifecycle controls at all: the seeded OS site is exempt from
the lifecycle entirely, the server refuses those writes regardless
(`component/memql/platform_site_status_guard.go` is the gate), and the
presentation is the courtesy.

### The recomposition (epic memql#4937), and the four rules it left behind

Design record:
[2026-09-04-deployables-recomposed-design.md](../../docs/superpowers/specs/2026-09-04-deployables-recomposed-design.md).
The rendered pass that accepted it, and the four defects it caught with the
whole suite green:
[2026-09-04-deployables-recomposed-visual-qa.md](../../docs/internal/ops/2026-09-04-deployables-recomposed-visual-qa.md).

The app above was measured in a browser on a live cluster and found to carry
**5,069px over 5.9 viewports** on one deployable page: two stacked `os-head`
elements, thirteen rails at three different meanings, 36 controls -- with
Pause at y=2412, Archive at 2499, and "archive this source **and every app it
produced**" at y=885, three sections higher than either. Six controls read
"Retry", carrying two different promises. Four rules came out of fixing it.

- **A LIST AND ITS DETAIL NEVER SHARE A SCROLL COLUMN** (DESIGN.md rule 11).
  This app held `selectedSiteId` and rendered `<DeployablePage>` as a SIBLING
  of `<LiveList>`, so selecting a row appended a whole page beneath the list.
  Every other app already did better -- Bin puts the detail beside the list in
  its own scroller, and Campaigns, Users, Accounts and Training do variants --
  so this was the one app that had not adopted the pattern the shell already
  had. It is four sibling views now (list, deployable, source, history) plus
  compose, one at a time, one Head each. **The Map is not an exception**: it
  used to render the same 5,000px page under the picture and now shows a card
  with the way in.

- **ACTS FOLLOW THE STATE, IN ONE PLACE** (rule 12, `kit/ActionBar`), and the
  decision is a PURE function (`page/acts.ts`) so the table is what gets
  asserted. **An illegal act is ABSENT, never disabled** -- that is not a
  preference, it is the bug: a draft rendered an ENABLED "Archive this
  deployable" that `validateSiteStatusTransition` refuses, and had no control
  anywhere that could reach the `disabled` state that guard demands. The only
  lifecycle control a draft offered was one the engine rejected.

- **A SOURCE IS A THING, WITH ITS OWN PAGE.** The credential, the auto-deploy
  switch, the run history and the archive-the-source cascade used to render
  inside the Source stop of EVERY app the source produced. Two consequences,
  both measured: `usePackageDeployments` reads the PACKAGE's timeline, so a
  two-app source drew the identical 2,600px history TWICE; and the cascade --
  which archives every app -- sat 1,614px above the page's own archive, on a
  page about one of its siblings. A control that destroys a sibling, easier to
  reach than the one that destroys what you are looking at, is not a layout
  problem.

- **THE STOP THAT IS OPEN IS THE ONE THAT IS A QUESTION** (`openStopFor`,
  pure). A settled stop is one line -- mark, label, its answer, a chevron. A
  run in flight opens the stop it is at; a REFUSED run opens the stop it
  stopped at, which is the case that carries the reading: opening Live to say
  "the build failed" sends somebody to repair the wrong thing.

- **A RUN BELONGS TO THE APPS IT NAMES** (memql#4953, `runCoversApp` /
  `runForApp` / `siblingRunInFlight`). `usePackageDeployments` reads the
  SOURCE's timeline, and the page used to take `rows[0]` off it -- the newest
  run of the whole package, whatever deployable it was about. Everything then
  derived from the wrong run: a serving `storefront` read "Building" while
  `web` deployed, drew its own later stops as `ahead`, rendered the sibling's
  report and refusal as its own, and offered a Cancel that killed `web`'s
  deploy from a page about `storefront`. A run records `scopedTo` now -- EMPTY
  meaning the whole source, which is what every row written before it was --
  and the page, the list's compact rail and the parked-run mark all ask.

  **The half that is easy to lose while fixing it**: the wrong reading was the
  only thing stopping two concurrent runs of one source. There is no gate for
  that in the engine, and a roll rewrites one pointer and restarts the cluster
  onto it. So the page keeps its own state and its own words, and the acts that
  would START a run are absent -- not disabled -- until the source is free,
  with the line that already explains the state explaining that too. Removing a
  wrong reading can remove a right behaviour that was leaning on it.

Two smaller ones worth knowing. **`transform` does nothing to a non-replaced
INLINE element**, so a disclosure chevron needs `display: inline-block` or it
silently never turns -- jsdom cannot see it, and it reads as a control that
does not respond. And the bar is a **grid row, never `position: fixed`**: the
desk plate is CSS-transformed and becomes the containing block for any fixed
descendant, which is the same trap the Logs jump pill records.

### One vocabulary, activation, and a source archive that frees its names

Design record:
[2026-09-05-deployables-states-activation-and-source-archive-design.md](../../docs/superpowers/specs/2026-09-05-deployables-states-activation-and-source-archive-design.md),
written from the owner's walkthrough of the app on a live cluster.

**EVERY STATE WORD COMES FROM `words.ts`**, and there are seven: Inactive,
Not deployed, Built, Live, Offline, Archived, Deleting. The bar, the list's
chip, the source page's app list, the rail's Live stop and the compose flow's
end all read it. The enum did not move (`live` reads Live, `disabled` reads
Offline, a `draft` with real files reads Built and one with the placeholder
reads Not deployed). `Published`, `Unpublished`, `Publish`, `Unpublish`,
`Make it live`, `Paused` and `off` are gone from every surface: after Deploy
the bar read "Deployed", then "Published 1 app", then "It is not serving yet",
and Deploy sounded final while Published sounded live. The verbs are **Go
live** / **Take offline**, **Activate** / **Deactivate**, **Archive** /
**Restore**, **Delete** (and *Discard* for a draft) -- one name, one promise.

**A SOURCE'S APP IS NEVER ARCHIVED; IT IS DEACTIVATED.** A standalone
deployable climbs the D10 ladder (`Offline -> Archived`, the name kept, then
`Delete`, the name released), because its bundle is its only copy. A source's
app is reproducible from the source, so it has ONE destructive act from every
state, live included: `packageDeactivateDeployable` releases its custom
domains, deletes its site (the write the uniqueness probe reads, so the address
is free at that instant), disarms auto-deploy when it was the source's last
app, and puts the name on the source's off-list. The confirmation is the APP'S
NAME, not its hostname -- the address is generated now and is not what a
person calls the thing. `acts.ts` decides which ladder a row is on from
`packageId`, not from `pkg`: an app of an ARCHIVED source has no package in the
active feed and is exactly the row whose name still needs freeing.

**ARCHIVING A SOURCE DEACTIVATES EVERY APP IT PRODUCED, THEN ARCHIVES THE
SOURCE.** The cascade used to archive each site, and an archived site holds
its hostname, so a re-added source could not take its addresses back. It no
longer refuses while an app is live: the confirmation on the source page names
the live addresses and says they go offline the moment it is confirmed.
`packageRestore` still does not cascade; the apps come back inactive.
`package_has_active_deployables` is retired.

**SKIP IS DEACTIVATE, AND A CLICK NEVER ACTS.** An app skipped at the gate
lands on the off-list as before; what changed is the click. It used to turn the
app back ON with no page and no confirmation, and the next click started a
deploy. Every declared row -- inactive or not, in the list or on the source's
page -- now opens the compose flow scoped to that app: an inactive one with a
notice at the top and **Activate** on the bar, a merely-declared one with
Analyze. Nothing is written until the bar's act is pressed. The scope reaches
the FORM now (`appsToPlace(..., only)`), not only the wire: opened for `web`,
Where it lives used to ask about `storefront` too, with a Deploy/Skip pill on
each and "2 of 2 apps" on the bar.

**THE ADDRESS IS GENERATED, AND CHECKED WHILE IT IS TYPED.** The seed is the
Generate button's own draw (`seedAddress`), because every source declares
`storefront` and `web` and the second person on a cluster found them taken at
the end of the flow. Two engine-native reads, `siteHostnameCheck` and
`customDomainCheck`, run the write guards' own shape and uniqueness rules
without reserving anything; `useAddressChecks` asks after a 350ms pause, the
line under the field reads "checking", then "free" or the policy's own
sentence, Generate draws again until a free name comes back, and Deploy is out
of reach until every address going out has checked out
(`placementsComplete(..., verdicts)`). The guard still decides on the write.

**ONE SOURCE, ONCE.** A write guard beside the hostname policy
(`platform_package_source_policy.go`) refuses a `v1:platform:package` create
naming a repository and ref another ACTIVE package already tracks, normalised
(scheme, `.git`, trailing slash, case, the SSH form); archived packages do not
count. The Source stop asks the same question off the packages feed
(`duplicateSource`) and, knowing the probe's default branch, reads "" and
`main` as one ref there, which the engine cannot.

**THE FLOW ENDS ON BUILT, WITH GO LIVE BESIDE DONE.** A first deploy leaves
the site `draft` with real files, deliberately; the bar says Built in the one
vocabulary and offers Go live right there, so the two-step is one screen.

**A CONFIRMATION IS THE THING'S NAME.** A standalone types its address label
(`storefront`, not `storefront.memql.<domain>`), and the server's
`confirmationMatches` accepts the label or the whole hostname. A source's app
types its manifest name; a source types its own.

### A run can be stopped, up to the roll

`cancelled` is a fifth terminal status on `v1:platform:packageDeployment`, and
it is **not a flavour of `failed`** for the reason `abandoned` is not: nothing
broke and nothing was published. The distinction between the two is WHO
DECIDED -- abandoned is a loss the cluster OBSERVED, cancelled is a choice
somebody MADE, and collapsing them reports a person's own click back to them
as a fault.

The verb FLAGS the row and ends nothing; the node running the attempt closes
it at its next stage boundary, so the timeline can never claim a run stopped
while its build is still going somewhere. The flag rides the HEARTBEAT rather
than a poll of its own, which is what lets a long single stage -- the build --
learn about a cancel within one beat. **The last checkpoint is immediately
before the roll**: from `staging_dsl` on, a roll restarts the cluster onto
staged MemQL, and stopping half way through is worse than either finishing or
not starting, so the ASK is refused there rather than setting a flag nothing
will read. A PARKED run is the one exception the capability closes itself --
nothing is running, so nothing would ever read the flag, and leaving it would
let the abandoned sweep blame the cluster for a person's decision.

### A filter re-baselines through `useLiveView`'s key

Revealing rows the browser already had is not the cluster sending them, so the
Archived flip must not fire the arrival cue for every newly-visible row.
`viewKey` is where a re-baseline is expressed (`live/liveView.ts` rebuilds on
it), and it is one line rather than an unmount.

### The map is plain SVG, and that is enforced

Nexus was the platform's ONE 3D surface and paid for it with a lazy
chunk and a guard of its own. This map answers a flat question -- which host,
which site, which bundle -- so a WebGL renderer would buy it nothing while
making every OS window carry the largest dependency that surface had.
`test/deployables/map.test.tsx` scans the module graph for a three.js import
AND checks the package manifest, because a static import is only one of the two
ways one gets in. Both halves carry the reachable positive that makes an empty
offender list evidence about the tree rather than a statement about the regex.

`map/layout.ts` is a pure function from rows to positioned nodes and edges, and
`map/viewport.ts` is the pan/zoom arithmetic -- both fixture-tested with no DOM
and no GPU, which is the Nexus precedent for purity without its renderer. Two
of their rules are worth knowing before editing them:

- **The layout sorts its own input.** The collection folds events in the order
  the cluster sent them, so a map that depended on input order would reshuffle
  on an update -- exactly when somebody is watching it.
- **A shared bundle is ONE node with two edges into it**, deduped within its
  domain group and centred on the bands it serves. That is the fact the picture
  carries and a table cannot. It is deduped per GROUP rather than globally
  because an edge running the width of the canvas between two domains costs
  more legibility than the fact is worth -- a bundle serving sites under two
  domains is drawn once per domain, which is also a true reading of it.
- **Zooming keeps the point under the cursor under the cursor.** It is two
  lines of algebra and it is written down once, in `zoomAt`, rather than
  re-derived inside a pointer handler. `touch-action: none` on the canvas is
  load-bearing and invisible when it goes: without it a finger scrolls the
  window and the gesture simply does not exist on a phone.

### The write half

The app itself carries no role. `v1:platform:site` declares the composite tier
(`@rowAuthz(owner="ownerUserId", clusterOwner)`), so every signed-in person has
deployables of their own to read and the engine decides how far the list
reaches. What is gated is presentation over writes the Go hostname policy,
`sitePublishFromArtifact` and the pipeline remain the authority on: rank 200
and above for the write controls, and the OWNER rung for a client's own domain
and a CI-pushed source.

- **The slug rules are mirrored for a keystroke-rate answer, and say so.**
  Cluster-wide uniqueness and the cluster-owner exemption are deliberately NOT
  mirrored -- a browser cannot answer either -- so those refusals arrive from
  the server and render verbatim, because the server's sentence names the
  colliding site and a friendlier paraphrase would drop the one fact that
  helps.
- **A placement is one write, not three.** `packageDeploy` takes
  `{hostname, accountId, ownDomain}` per app and the pipeline applies the two
  optional halves itself, under the caller's actor, as the same calls this app
  makes. So there is no client-side follow-up write to get half-done, and a
  refused domain lands on the deploy's own outcome for the Where-it-lives stop
  to render rather than as a second failure somewhere else on the page.

### Custom domains: the Where-it-lives stop (memql#4805)

`page/stops/Domains.tsx`, mounted as the deployable page's Where-it-lives stop
for a cluster owner (epic memql#4885), is a client's own domain bound to a
site -- the add flow, the two DNS records to create, the live typed status, and
the remove. It was a panel of its own before the recomposition, and moving it
onto the stop is the whole point of the stop: the address, the client and the
domain are one question asked in one place. Three things about it are worth
knowing before touching it.

- **The surface is TWO RECORDS AND WHAT WE SEE AT THEM.** Somebody reading this
  is a tab away from a registrar's form whose fields are called Type, Name
  and Value, so a record renders as exactly those three parts, in that
  vocabulary, each separately copyable -- a single "copy record" button would
  hand them a line they then have to take apart. Beneath it sits the server's
  `failureDetail` verbatim: the typed reason says WHICH record is wrong and the
  detail says what is IN it, and somebody editing a zone file needs both. That
  pairing is the whole design.
- **`lastCheckedAt` is the heartbeat rule's sharpest case.** The sweep touches
  every non-terminal binding every two minutes forever, so naming that field in
  the arrival-cue fingerprint would strobe the list on a two-minute cycle. The
  fingerprint is `status | failureReason | failureDetail`; the timestamp is
  displayed continuously instead, which is the right home for something always
  true and never news. `test/deployables/domains.test.ts` pins both directions.
- **A STEPPED RAIL IS HONEST HERE, which is unusual.** The four stops are a real
  sequence a binding cannot skip, so the order carries information -- "the
  records check out, we are waiting on a certificate" is a different situation
  from "the records are wrong". `removing` / `removed` are deliberately OFF the
  rail: they are a different journey that can start anywhere, and a fifth stop
  would say a removed domain had got further than a live one. It is a rail of
  its own inside a stop of the deployable's rail, and that is fine for the same
  reason the deploy rail is: the sequence is the binding's own law.
- **There is no re-check button anywhere, and the stop says why.** Retries ride
  the sweep's schedule (design D5) -- a button would invite hammering a
  recursive resolver and an ACME endpoint. An absent control with no account of
  itself reads as something somebody forgot to build, so the footer says what
  DOES happen rather than apologising for what does not. The deploy does not
  wait on any of it: the app is live at its cluster address and the domain
  stays "waiting on your DNS records" beside it.

### Builds, and a run that gets lost (epic memql#4900)

Builds are real now, so three things the surface says are rules rather than
repetitions of what the app already had.

- **A HEARTBEAT ARRIVED, AND THE FINGERPRINT DID NOT MOVE.** A running deploy
  writes `heartbeatAt` every fifteen seconds, and every one of those writes
  broadcasts the whole row. `deploymentFingerprint` is still `status` alone,
  which is this app's arrival-cue rule at its sharpest: the cue would fire
  hardest for the run somebody is already watching move. `autoDeploy` goes the
  OTHER way, into the PACKAGE fingerprint -- it is a field somebody else can
  flip, and the consequence is that pushes start deploying themselves.

- **`abandoned` IS NOT A FLAVOUR OF FAILED.** A run that stopped reporting
  progress gets its own terminal status, its own word in the timeline ("lost",
  never "failed"), and copy saying nothing failed, without saying a node was lost,
  which the sweep cannot know. The natural reading of a stopped deploy is that it broke; this one did not, and
  the surface's job is to say so before somebody debugs a build script that is
  fine. Two readings came out of a BROWSER rather than jsdom, which renders the
  same DOM and asserts nothing about either: a lost run was appearing under
  "Deploying now" beside a rail that had stopped, and the rail was drawing it
  as having stopped at Analyze because the evidence rule reads fields a stage
  WRITES and a run that dies part-way writes none of them. The fix for the
  second is `stoppedAt` on the row, and it outranks every inference.

- **RETRY AND REDEPLOY ARE DIFFERENT PROMISES, so they are different buttons in
  different places.** The Head's Retry deploys the source again. Retrying a
  LOST run deploys the bytes that run had already fetched, so it lives on the
  attempt that names the run and nowhere else -- two controls both reading
  Retry and doing different things is the thing being avoided. The auto-deploy
  switch is on the SOURCE stop for the same reason: it answers "when this
  source moves, then what", which is a property of the source rather than of
  any one run.

### Access codes: who a deployable is for (design record 2026-10-29)

A lock after Statistics in a deployable's head (after Logs on a draft, which has
no Statistics icon) opens its **Access codes**
(`apps/deployables/access/`): the codes in label order, a short Add form, and
Regenerate, Change expiry and Remove on each row. The engine side, the wire a
visitor's page speaks and the limits are in
[site-access-codes.md](../../docs/public/operate/site-access-codes.md); what the
panel decides is below, and it decides almost nothing: validity is compared with
the engine's clock on every request, so these words only say what a row says.

- **ABSENT, NOT DISABLED** (DESIGN.md rule 12). The control is drawn when
  `can.access` holds (the `access` part, `parts.ts`), the deployable is not
  `systemOwned`, and it has a `packageDeployableName`, because a code opens a
  gate that only a package's own deployable can declare. An illegal act on a row
  is absent too: a code minted under another organization offers only Remove.
- **GUEST ACCESS IS A PART ABOVE THE CODES** (design record 2026-11-08). The
  guest pass is the row `siteAccessCodesForSite` marks `guest`, and
  `useAccessCodes` splits it from the list (`guestPass`), so the code list never
  shows it and no step shows a code. Off is a sentence ("Off. Only someone with a
  code can open it.") and one act, Allow guests, which is a code's Add form
  without the code (Name prefilled "Guests", Opens, Subject when the gate reads
  `accessSubject`, Ends). On is one row: what it opens, when it ends, when a
  guest last opened it, and two acts, Change end date and Turn off, which asks in
  place ("Everyone in as a guest is taken out now."). Regenerate is never drawn
  on it, since it has no code, and Allow guests is absent with no gate or no
  owner, as an illegal act is everywhere here. Only one pass stands at a time; the
  engine's refusal is shown as written. The QA harness has `access-guest`,
  `access-guest-form`, `access-guest-ask`, `access-guest-date` and
  `access-guest-empty`.
- **THE PLAIN CODE IS IN NO ROW.** The reply to a mint or a regenerate is the only
  place it ever exists, so `useAccessCodes` holds it in React state, no row type
  has a field for it, and it goes when the NEXT WRITE STARTS, not when a question
  opens: somebody who asks and answers Keep it has changed nothing, and an
  uncopied code gone from under them would cost a regenerate to learn that.
  Done is held by `InPlaceAsk` for the other side of the same race -- the second
  click of a double-click on Create must not press what the first one brought and
  throw away a code shown once. It is the one loud thing on the surface.
- **THE PAGE WAITS WHILE IT HOLDS THE ONLY COPY.** The codes are a page of the
  deployable, not a dialog (2026-11-03). The panel tells the page (through
  `onBusyChange`) when a write is out or a new code is on screen, and the page
  offers no Back, in its Head or its trail, until it is not. Left with a write
  out, the reply lands in nothing: the old code is dead and the new one was never
  seen. Left over a new code, that code is gone for good and a regenerate is the
  only recovery. Done is the way out, which costs one deliberate click.
- **A LOST REPLY IS NOT A REFUSAL.** A write whose reply never came
  (`isTransportInterruption`), or came without the code, ends `unknown`
  (`WriteOutcome`) rather than `refused`. The panel says in words of its own
  (`UNANSWERED`) that it may have been saved, because the socket's mean nothing to
  a person, then closes the form or the question and puts the list back in view.
  A refused write leaves its draft waiting for another try. An unknown one must
  not: trying again from a draft could mint a second credential beside one nobody
  holds, so the list is what gets looked at next.
- **NOTHING HERE IS A LIVE FEED.** Neither concept publishes graph events (D14),
  so a collection over one would draw a list that never moves. Both lists are
  builtins (the shared organization gate judges builtins and mutations, never a
  query), read through `useReading` and read again after each write, as
  `usePreview.ts` does. The re-read is a REVISION and not `reread()`, which is
  ignored while a read is out: a read that started before a write landed answers
  with the world before it, and would otherwise stand.
- **THE WORDS SAY WHAT THEY CAN BACK** (`access/expiry.ts`). "Expires in 8
  minutes" has the exact time behind it, the last minute has its own word,
  because rounded it reads as zero minutes and zero reads as expired, and an
  unreadable expiry counts as past, as the engine's regenerate does. "Not opened
  yet" is a claim about the secret's whole life, and sessions are retired at 30
  days, so past that it says "Not opened in the last 30 days"; an opening older
  than the secret belongs to the one it replaced.
- **A QUESTION STANDS WHERE THE ACT WAS ASKED.** Regenerate and Remove ask under
  their own row and say what stops working. An expired code's Regenerate asks for
  a new expiry, because the engine refuses one without it. A refusal is read
  through `refusalSentence` and stays on screen after its row has gone, which is
  what a regenerate of a code somebody else removed needs: the re-read takes the
  row, and the question under it, away.

The QA harness has fixtures for it (`access`, `access-empty`, `access-minted`,
`access-no-gates` and `access-refused`), and `test/deployables/accessCodes.test.tsx`
holds the presence rules, the shown-once rule and each confirmation.

### Pipelines: delivery management

The dedicated Pipelines app owns Overview, Repositories, Changes, Runs,
Releases, Logs and Settings. Shared pipeline components remain under
`apps/deployables/pipelines/`; their implementation location does not make
Deployables their navigation owner. Deployables exposes contextual source
facts and links, while Cluster Updates selects this installation’s release.
Legacy saved routes and GitHub callbacks resolve to Pipelines.

Settings > Security contains the installation-wide **Weekly security scans**
switch. It is off unless `MEMQL_PIPELINES_SECURITY` explicitly enables it.
The repository manifest defines the scheduled security stages; ordinary checks
keep their existing schedule. New findings create remediation goals under the
pipeline owner's account. Turning the switch off prevents future scan runs
and new remediation goals; runs and goals already in progress may finish.
The switch moves only after reading the saved configuration, keeps
its last value on failure, and follows configuration changes from other windows.
`test/pipelines/securitySettings.test.tsx` covers enable/disable, refused and
unconfirmed saves, read recovery, external updates and keyboard focus. Browser
fixtures are documented in `qa/README.md`; they change no installation state.

Repository read access is distinct from write authority. `RepositoryChange`
reads the backend’s fresh repository authority, creates an immutable bounded
request, and opens its saved Nexus goal or approval. Installed roles never
establish upstream repository ownership. Request history is server-backed;
connection failures do not become a claim of read-only access or empty history.

Preparation reads the exact owned run, independently of scope approval. A
terminal failure or a waiting run with a recorded error exposes its reason and
**Revise request**; a waiting run without an error remains in progress. Revision
preserves the statement and paths but creates a new immutable request only on
explicit submission. A completed proposal takes precedence over an earlier
execution error. `test/pipelines/repositoryChange.test.tsx` covers these states;
the QA views `repository-preparation-waiting-error` and
`repository-preparation-waiting` exercise the rendered distinction.

- **TWO MORE FEEDS AT THE ROOT, AND TWO ON THE RUN PAGE.** The caller's
  pipelines and runs are retained by `DeployablesApp` like every other concept
  here; a run's work steps and Library files are retained by its page while it
  is open, keyed by the work run. Every one re-applies its read's scope to
  events (`inScope`): a subscription is scoped by concept, so a cluster owner's
  carries every owner's runs, and two runs at once fold into each other's step
  lists without it -- `runPage.test.tsx` holds that, and its negative control
  fails when the scope is taken away.
- **THE RUNS LIST RINGS WHEN A RUN HAS AN ANSWER.** The cue is LiveList's own
  (`useArrivals`), fed the finished runs alone, because a run moves for minutes
  and ringing on every stage would be the strobe the cue exists not to be. The
  rows are drawn by the section rather than by `LiveList` because they sit
  under day headings.
- **THE STOPS ARE THE RAIL, TURNED SIDEWAYS, AND THEY ARE TABS.** `StopsAcross`
  draws the kit rail's own marks and states (`StopGlyph`, promoted on this
  second use) on one horizontal thread; it is a `tablist`, because the stops
  choose what the panel shows. They are read from the step rows -- the run
  row's stage table moves only at stage boundaries -- and a FAILURE DOES NOT
  DIM THE STOPS AFTER IT: a stage an earlier failure kept from running reads
  "Not run" at full strength, which is a decision, not "not reached".
- **THE CONNECT FLOW IS HELD ABOVE THE SECTION** (`connect/useConnectFlow.ts`),
  the way `useAddMachineFlow` holds a machine's install draft: React state on
  `DeployablesApp`, never storage, so leaving the page mid-read or mid-connect
  keeps the answers and still lands the reply, and both tabs' pages are views
  of the one flow. A reply that arrives after Cancel, or after the flow moved
  to another source, is dropped. The page itself is pure readings over that
  state (`connect/flow.ts`); whether "your fleet" exists is the one rule in
  `pipelines/fleet.ts`, which Settings -> Pipelines reads too.
- **THE MARKS HOLD STILL.** The deploy rail pulses its one running stage; a
  list of runs and a stage's steps can hold several running at once, and a
  page of pulses is the perpetual motion `SUPERVISED-VISUAL-COMPOSITION.md`
  rules out, so `pipelines.css` stops the kit's animation for every pipelines
  mark and the running stop keeps the reduced-motion ring.
- **SAVED TO YOUR LIBRARY IS A FACT.** The runner keeps every step's full log
  in its owner's Library before it reports, so the run page offers "Open the
  full log" and says the log is saved, rather than offering to save it; a
  failed step's last lines are the tail of that file, read through the
  Library's content route with one suffix Range.
- **A STEP'S ATTEMPTS ARE ON ITS ROW, AND THE PAGE ONLY READS THEM.** A step the
  engine retried carries every ended attempt in `binding.attempts`
  (`stepFromRow` -> `StepRow.attempts`, malformed entries dropped), and the
  run page lists them under the step in the failure account's own column and
  type -- one line each, where it ran (the machines feed's NAME, "your fleet"
  when it cannot name one, never an id), how it ended in the page's words (a
  code's copy headline, else the attempt's own message, else "Failed"; never
  the code) and a link to that attempt's own log. Only a step with two or more
  attempts, or one still going, is annotated; a step that ran once has one
  record and no story. A running step with an attempt behind it reads
  **Retrying** (the check run says the same word for the same state), on the
  attempt after the last that ended. **The last attempt of a failed step says
  only "Failed" and offers no link**: the account below it already says why
  and offers the same log (rule 7). Covered by `runPage.test.tsx` and
  `words.test.ts`; rendered with `pipeline-run-retried` / `-retrying`. Not
  verified live: a cluster with a real fleet failing over.
- **"YOUR FLEET" MIRRORS THE ENGINE'S ROUTER, HOST COMMANDS INCLUDED.**
  `pipelines/fleet.ts` counts a machine only if the router would offer it a
  step: unrevoked, contract 5, its own `pipelines` label, and the owner has not
  switched Host commands off (`ownerFeatures.headless`, read as the engine reads
  it: a setting never saved is on, a malformed one is off). The connect flow
  and Settings > Pipelines read the one rule.
- **WHEN THE SWITCH IS WHAT KEEPS A MACHINE OUT, THE COPY SAYS SO.** A machine
  whose own policy allows pipelines and whose owner switched Host commands off
  needs a switch in Fleet, not a policy edit, so `machinesWithHostCommandsOff`
  names the machines that switch ALONE keeps out (a machine its policy also
  refuses is not named: turning the switch on would change nothing for it) and
  the copy points at it instead of `policy.yaml` -- Compute's remedy and its
  "your fleet is not offered" caption (`needsRemedy`, `fleetNotOffered`), and
  Settings > Pipelines' fleet line (`fleetSentence`), which says it only when
  no machine takes steps: while another does, a machine its owner switched off
  is a choice and not a problem. Every case where the policy is the cause keeps
  its wording and its pinned test. **THE ENGINE'S "HOST COMMANDS" IS FLEET'S
  "COMMANDS AND FILES"**: the router and its refusals say Host commands, and
  the machine's Settings (Owner-only features) label the same switch Commands
  and files. The copy says both, once each -- "Host commands are off for MSI
  Raider. Turn on Commands and files in its Fleet settings" -- so the owner who
  read the engine's words on a failed step can find the control. The control's
  label is one constant, `HOST_COMMANDS_SWITCH`, held to Fleet's label by
  `words.test.ts`. Rendered with `pipeline-connect-host-commands-off`
  (`&click=Connect pipeline`) and `settings-pipelines-host-commands-off`. Fleet's
  own per-machine "Pipeline steps" fact still reports the machine's POLICY ("Allowed
  by this machine's policy") and is untouched; "Commands and files: Disabled"
  stands beside it.
- **NOTHING HERE IS A SECOND COPY OF A RUN'S STATE OR OF ITS RULES.** The
  words are `pipelines/words.ts` (the check run's own words), the bar is the
  pure `pipelines/acts.ts` (an act the engine would refuse is absent: no re-run
  while a newer attempt of the key runs, none for a fork or a disconnected
  pipeline, Re-run failed only with a failed or cancelled step), and the
  pipelines parts (`connect`, `rerun`, `cancel`, `channels`) are read GLOBALLY,
  never per organization -- a pipeline is acted on by its owner alone.
- **A DEVELOPER SEES EVERY RUN AND ACTS ON NONE BUT THEIR OWN** (design
  record 2026-11-24). At developer rank or above with a cluster-wide role the Runs list reads
  `pipelineRunsBrowseAll` and a run by id `pipelineRunView`. On a run
  somebody else owns, the page reads its steps and pipeline files through
  `pipelinesRunDetail` (again whenever the run row moves: the step rows'
  events are the owner's), the log tail through the content route's
  `pipelineRun` pointer, and offers no Re-run, Cancel, Open in Files or
  follow-up goal. `runPage.test.tsx` and `runsSection.test.tsx` cover it.

## Training, the fourth app (memql#4737, re-keyed to the Library in memql#4970)

`src/apps/training/` is teaching MemQL from files: a dropzone into the LIBRARY,
a worklist of the caller's files moving through the analysis, an explicit act
that teaches a knowledge domain from one, a review queue over what that
produced, and a browser of the domains it feeds.

**THE APP NAMED TRAINING NEVER TRAINED, until the re-key.** It uploaded into
the caller's daily cognition space, and the completion path there writes a
`v1:knowledge:document` through `mutationCreateDocument` -- a mutation declared
in no `.memql` file in this tree, with its error swallowed at the call site
(`component/server/plan_store.go:244`). So an upload produced a summary and no
knowledge chunks, and the review queue could only ever show chunks some other
path had written. Nothing on screen said so: a plan reached `succeeded` and the
queue was empty, which is a completely plausible answer.

Keyed to the Library the loop is real, and it is TWO ACTS rather than one: a
file lands as `v1:library:file` and the analysis pass reads it into fileChunks,
and then `libraryTrainFile(fileId, domainId)` ingests those into a domain as
`documentChunk` rows with `source: "fileUpload"` -- which is exactly what the
review queue is for. The surface says so, because hiding the second act is what
made the first one look like it had done something.

A cluster owner can enter a domain ID in the existing Teach form, including
the first domain on an empty cluster. The picker still lists catalog and
chunk-derived domains. Entry uses the same `libraryTrainFile` authorization and
does not create a domain catalog row or approve knowledge. After teaching, the
app re-reads its domains and offers Review; new passages remain pending until
somebody explicitly approves or rejects them. Other roles keep the picker and
the server's existing domain-write authorization.

Review and Domains group chunks with a document back-reference by that document;
other chunks use their declared provenance, keeping uploaded files, chat additions,
Trainer Agent output and seeded content distinct. Source references remain intact.
Review shows the complete passage before a decision; long text and references wrap
within the Training window.

**The section is a WORKLIST, not a log.** Every file is a row that says where it
is and offers exactly the act legal from there -- rule 12 applied per row,
because here the state is per row. `unreadable` (a photograph, a zip) offers
NOTHING: no act would make it teach something, so a disabled Teach beside it
would be a control whose only purpose is to be refused.

**THE FILE LEADS AND THE RUN DECORATES.** Two live feeds, and the ordering
matters: the upload route writes the file row synchronously inside the request,
and the analysis pass writes `v1:work:run` from a detached goroutine on
whichever node took the upload. A surface that waited for both would show
nothing for the first moments of every upload. The run earns its place by
carrying what the file row cannot say -- twelve passages of which nine are
searchable, or a photograph with nothing in it, both of which end at `ready` on
the file row.

**The client-side owner filter is GONE**, and that is a security gain rather
than a simplification. `v1:planner:plan` declared no row-authz tier, so its
subscription admitted every subscriber and other people's plans reached this
browser to be filtered here. `v1:library:file` and `v1:work:run` both declare
the composite owner tier, so admission runs on the subscription too
(memql#4309) and they never arrive.

Four more things about it are new rules rather than repetitions of the three
apps before it.

- **A CONCEPT FIELD IS NOT A READABLE FIELD, and the omission is silent.**
  `documentChunk` declares `validationStatus`, `source`, `documentId`,
  `superseded` and the rest; `documentChunkFull` projected none of them. A
  review queue built against that read would have selected on a key no row
  carried, found nothing, and rendered "nothing awaiting review" against a
  cluster full of unvalidated chunks -- an empty list being a completely
  plausible answer is what would have made it survive review. Before rendering
  a concept you have not rendered before, read what its SHAPE projects, not
  what its concept declares. Two shapes grew here, and the growth is the
  feature: `documentChunkDomainLite` gained `validationStatus` so ONE
  `allDocumentChunkDomains` pass yields a complete per-domain rollup, instead
  of a per-domain page walk that counts the first fifty and calls it a total.

- **NOT EVERY FEED IS LIVE, and the honest move is to say which.**
  `component/node/routing.go` carries broadcast rules for `v1:work:*`, so the
  analysis list is live with no engine work: the analysis pass opens a run and
  finishes on a detached goroutine, and the transitions land under the person
  watching. (It carried `v1:planner:*` rules for this until memql#5053 retired
  the plan concepts and narrowed those to `v1:planner:responsibility`; the
  spine's own rules are what make the feed live now.) It carries NONE for
  `v1:knowledge:*`, so the
  chunk surfaces are on-demand reads that print when they were read and re-read
  on window focus. A `LiveList` over the knowledge side would render "Loading
  from the cluster" and then a list that silently never moved -- worse than a
  plain one, because the caption would be claiming wiring that is not there.
  Adding the missing rule is not this app's call: chunk writes are
  high-volume, which is the same ground `v1:worker:invocation` is excluded on.

- **A hosted surface reaches a bff-root route through the marker, and the
  marker had to learn this one.** The OS is served by `component/edge`, so a
  bare same-origin POST to `/spaces/{id}/attachments` resolves to no file in
  the bundle and takes the SPA fallback: index.html, 200, an upload that
  stored nothing and said it worked. `upstreamPath` strips `/_memql` for the
  bff's own roots, and `/spaces` joined `/artifacts` there (memql#4738). The
  transport names that failure explicitly when it happens anyway -- an HTML
  body means the site answered, not the cluster.

- **A WINDOW SITS INSIDE THE DESK PLATE, AND THE DESK PLATE TAKES FILE
  DROPS.** `Desktop.tsx`'s `onHostDrop` turns a dropped file into a Library
  artifact and a desk icon, and a `WindowFrame` renders inside it -- so an
  app's own drop target must `stopPropagation`, or ONE file is uploaded TWICE,
  to two different places, and the second upload is one nobody asked for.
  Stop it on `dragover` too, and stop it even when the target is DISABLED:
  otherwise the desk's own dragover allows the drop and dropping a file on a
  visibly-disabled control produces a desktop icon, which is a stranger answer
  than nothing happening. "Nothing happens where nothing is offered" is the
  same rule the right-click section states.

- **An app that uploads somewhere the shell's provider does not point at
  builds its own, from a CAPABILITY.** `items/upload.ts`'s `UploadHandle` is
  generic over its result now, because the desk's drops return a Library
  artifact and this one returns an attachment; the whole progress /
  in-surface-failure / retry vocabulary is written against that shape, so the
  alternative to a type parameter was a second copy of it. The bearer comes
  from `auth/context.tsx` -- a context handing out `bearer()`, never the
  string, which is the rule `auth/source.ts` already stated and had no way for
  an app to honour.

### What it deliberately does not do

The owner's scenario for this app is entity-level -- "MemQL identified a new
customer, should I add it?" -- and the concepts that would carry it
(`domainEntitySchema`, `entityIndex`, `validationEvent`) are declared in no
`.memql` file in this tree. So the reviewable unit is the CHUNK, which is what
`validationStatus` is actually attached to, and the app says so on the page.
Likewise a domain card is labelled by its `domainId` because
`v1:knowledge:knowledgeDomain` is product-owned and has no list query at all --
that is the truth this engine can tell, not a placeholder. Attaching a domain
to an agent rides `skill.domainIds` and lands with the Agents surface; the
affordance is present, inert, and says where the feature went.

## Files, the fifth app (memql#4721)

`src/apps/files/` uses the shared local tabs: **Library, Desktop, Materializer,
Shared with me, Bin**. Library includes every live file, including files filed in folders or
shown by the other tabs. Folders open in the same workspace; Back and breadcrumbs
preserve the current location. A file opens a full-page detail view with labels,
clients, compact actions and a plain version list. Neither list uses provenance
circles or an inspector beside the list.

File details share the list's full page gutters. Origin appears under Details;
a matching Materializer composition and recorded generation sources take
precedence over machine upload attribution. Version entries without recorded
upload attribution say "Saved in MemQL" rather than inferring a browser upload.
Labels follow their description and input in details; file list rows do not show
label chips. The browse filters by label, source and client from the search
panel's kind menu, as groups under the kinds of file (Jesús, Nov 20 2026; closing
the panel clears them). Open remains a text action; desktop,
download and Delete use named icons. Delete moves the file to the Bin, where it
can be restored until purged.

Downloads preserve the byte response's filename, MIME type and contents for all
file types, including ZIP and tar.gz archives. The streaming worker sends both
filename disposition forms and a filename-bearing URL for Safari; the buffered
fallback uses the same response metadata. An HTML app fallback is never saved
as the requested file. Ask's saved-file links and artifact actions use this same
authenticated download path without navigating away or opening an empty tab.

**Add to this folder** offers Upload files, New folder and New file, with no
heading. New file is not an action: hovering it (or Right arrow / Enter) opens a
side menu of the kinds of file it can make, the kit's `Submenu`: every kind the
Materializer writes, in its order and words (Markdown, Web page, Plain text,
Spreadsheet (CSV), Data (JSON), Word document, PDF; Nov 20 2026 call). Each opens
Make a file set to that kind, the current folder, and a way back to Files; the
first five can start blank, Word and PDF ask what to write. Searching, Bin,
Materializer and the Library root name no destination folder. The kinds are
absent when Materializer cannot be opened.

Ordinary uploads are independent copies. Host-path tracking belongs only to
explicit folder backups; see the [upload contract](../../docs/public/operate/library.md#uploads-and-folder-backups).
Backups use a plus action, a full-page form, a schedule, and a hidden-file switch.

- **FILTERS PRECEDE PAGINATION.** `libraryArtifactsBrowse` and its oldest-first
  companion apply archive, kind, source, account, labels, folder and text filters
  on the server. Each filter has an independent retained cursor. Exact folder
  counts and label choices use `libraryBrowseFacets`, which reduces one
  authorized current population in one database read. It sends counts and
  labels, without transporting every artifact to the browser. Backing file
  metadata is read for the selected inspector.

- **DERIVED FILTERS AND ORDERS RETURN TEN-ROW PAGES.** The Head's search button
  opens a hidden panel (DESIGN.md, after rule 3). Name, Size and Kind ordering,
  file-type filters, and Added windows use `libraryBrowsePage`. The server reads
  the authorized population once, applies the derived question, and returns
  ten rows plus a continuation cursor. It reads size metadata only for Size;
  the browser no longer drains every artifact and file page before answering.
  Extension, MIME and format rules are shared in
  `integrations/library/file_kinds.json`. Cursors carry the filter scope,
  caller and initial time bound, so another replica can continue them while
  rechecking current authorization. Live file-size changes reseed Size pages.
  A source population above 100,000 fails explicitly and asks for narrower
  folder/search scope; it never produces truncated counts or a partial sort.
  Tests: `test/files/places.test.tsx`, `test/files/filters.test.ts`, and
  `integrations/library/browse_page_db_test.go`.

- **RECURSIVE ACTIONS REQUIRE COMPLETE MEMBERSHIP.** Folder archive previews
  read every page of the selected subtree, including archived files. Execution
  rereads that scope before building its archive/delete plan. A ten-row browse
  page must never be used to decide that a folder is empty. The directory and
  destructive-action regression cases live in `test/files/directory.test.tsx`.

- **ONE UPLOAD PATH, PINNED.** Every surface -- desk drop, upload button,
  drop-onto-window, drop-onto-folder -- rides `items/edgeUpload.ts`:
  one-shot at or under 32 MiB, chunked resumable sessions above, resume by
  re-drop from a 7-day localStorage ledger, refusals verbatim.
  `test/files/onePath.test.ts` fails the build on a second call site, with
  the provider itself as the reachable positive.

- **OPENING A DESK FOLDER IS OPENING THE FILES APP** (epic memql#4842,
  reversing the foundation's under-icon popover). Double-click, Enter, or
  the menu's "Open in Files" lands the window on that folder under the
  Desktop place, carried by the shell's open intent -- fresh window and
  already-open window alike. The desk stays subscription-free by
  construction now: no desk gesture opens a feed, and the one folder
  surface is the app, so the projections and the cue contract cannot fork.

- **AN ACTION THAT ANSWERS COMPUTES BEFORE IT APPLIES.** The desk's
  `sendFileToDesk` / `sendFolderToDesk` / `placeFolderShortcut` return
  placed / focused / full, computed from a state ref and then applied. The
  older "let outcome; set(updater); return outcome" shape reads its answer
  from React's EAGER updater evaluation, which runs exactly when the fiber's
  queue is empty -- the first call answers correctly and the second answers
  "full" against a desk with one file on it.

- **A RAW CONTROL BYTE IN SOURCE MAKES THE FILE INVISIBLE.** The tree
  walker's path separator (`TREE_PATH_SEP`, uploadTree.ts) is written as the
  six-character escape for U+001F, never pasted as the byte itself: a
  literal control byte turned the file binary to grep and to every
  repo-walking gate while its tests stayed green. `uploadResume.ts`'s own
  key separator was the second one to be found this way and is now written
  the same, as the escape for U+0000.

- **SHARING A FILE IS ASKED AT THE FOOT OF THE RAIL** (Nov 2026). One click
  on a file you own and still have, outside the Bin, shows "Share with" and the
  engine's share directory (`libraryShareDirectory`, read once); choosing a
  person asks for 1, 7, 10 or 30 days, or shows Renew and Stop sharing for
  someone who already has it. The panel is absent for an archived file,
  somebody else's file, a file shared with you, and without
  `execute app:files/share` (rule 12). A file's active shares are a live
  collection on `v1:library:share`, owned by the sharer, so a share, a renewal
  and a stop arrive as events; Renew is `libraryShareFile` again with the days
  the share was given. **Shared with me** lists the caller's
  `v1:library:shareNotice` rows (owned by the recipient, so a new share appears
  while they look) and never reads their own Library. A shared file offers
  exactly Download (the same content route and download path) and Save to my
  Library (`librarySaveSharedCopy`); it cannot be dragged to the Bin. Reads:
  `src/apps/files/useSharing.ts`; tests: `test/files/sharing.test.tsx`.

- **FILE ACTIONS STAY IN THE FOOTER.** File details and version history scroll
  above the shared `ActionBar`. The current state sits left; Delete (or Restore
  in the Bin), Send to desktop, Download and Open sit right, with Open primary
  and last. ZIP files offer Download instead of Open. Confirmation and action
  failures stay at the footer too. New files are uploaded from the Library;
  Files has no manual Upload new version action, including in row menus.

- **VERSION HISTORY UPDATES AUTOMATICALLY.** Editor and generated revisions
  remain available in the file's history. The app's existing retained
  `v1:library:file` subscription invalidates the history when its head version
  changes, including writes on other replicas. No second subscription is
  opened. `AutoRefresh` checks every 15 seconds while visible and on return
  online/focus, recovering missed events and failed reads. It never refreshes
  hidden panes or overlaps a busy read. In-flight reads abort on file changes
  and unmount; the last successful history stays visible during recovery.

## Account domain defaults

Accounts → select an account → Settings → Domains assigns multiple domain names and a
default domain and sender. `configureAccountDomains` validates these settings
on the engine; the account's existing organization authorization applies.
`apps/accounts/defaults.ts` is the shared source of creation suggestions for
Deployables, Email, automations and signup forms. A deployable starts with
`<slug>.<defaultDomain>`; an explicit manifest domain or typed value (including
an empty value) wins. A single active sender matching the account's default
domain is suggested unless the account names a different default sender.
Missing or disabled explicit senders require another choice.

These are defaults for **new work**, not a bulk edit of existing resources.
Absent assigned domains use the existing profile domain; an explicitly empty
list opts out. Domain assignment neither proves ownership nor enables user
joining. Custom-domain DNS/TLS checks and email-provider readiness still run.
The domains needed by Shopify connections and cluster transport are separate
configuration and do not inherit these defaults.

## Accounts, the sixth app (memql#4800)

`src/apps/accounts/` is the client registry: the companies this instance does
work for, and what of the cluster's is theirs. It is the first app whose
subject is not something the cluster owns, and four things about it are new
rules rather than repetitions of the five before it.

- **A TIE SURFACE BELONGS TO THE DOMAIN THAT OWNS THE CONCEPT, NOT TO THE
  KIT.** Four other apps render and edit an account tie -- Deployables,
  Files, Users, Training -- and every one of them imports `AccountPicker` and
  `useAccountOptions` from `apps/accounts/`. That is deliberately not a
  promotion into `kit/`: the kit is the OS's shared VOCABULARY (rows, chips,
  notices, the live list), and a picker over one domain's concept is not
  vocabulary. Putting it there would make every app depend on a concept most
  of them otherwise know nothing about. `useAccountOptions` retains one shared
  connection-scoped collection for its key, so multiple pickers share the seed
  and wire subscription. Disabled or hidden pickers do not start a catalog
  read. The account directory uses a separate ten-row browse query; the complete
  account-choice catalog is requested only by editors that need valid options.

- **THE PEOPLE BAND IS FIRST, AND IT COUNTS PEOPLE RATHER THAN ROWS** (epic
  memql#5167). It is the band the inventory is about: the people are who the
  deployables, the files, the knowledge and the campaigns are FOR. Two reads
  fill it -- `groupsForAccount`, then `membersOfGroup` per group -- and it
  counts DISTINCT people, because somebody in two of a client's groups is one
  person and summing memberships would report a number nobody could reconcile.
  It does NOT synthesize memberships for primary staff, who no longer stand in
  every account by rule (client approval, step 1): a band that added them would
  be deciding who works for the client, on a screen about the client.
  Opening it hands off to Users on the group by intent rather than listing
  members here -- membership is managed on the group's own page, and a members
  list in this ledger would be a second place to manage it.

- **THE DOMAIN RAIL IS A RAIL BECAUSE ITS STOPS DEPEND ON EACH OTHER** (epic
  memql#5167, and the walk it draws is epic memql#5165's). There is a domain,
  ownership of it is proven, joining can THEN be turned on, and a MemQL name
  can then be reserved; four panels would draw the same fields and say nothing
  about that order. Three things in it are decisions rather than layout: the
  ownership record is three SEPARATELY copyable parts, because a person is
  pasting them into three fields of a registrar's form; the Joining stop shows
  NO CONTROL before the proof rather than a disabled one, because the engine
  refuses `domain_not_verified` and a checkbox that can only fail is one
  somebody has to read past; and nothing anywhere has a Check-now button,
  because the reconciler walks on its own schedule and a button could only lie
  about DNS propagating. `domainLastCheckedAt` moves on a timer (an unchanged
  failure is restamped every thirty minutes), so it is out of the arrival
  fingerprint -- while `domainStatus` and `joinOnDomain` are in it, because a
  domain that became proven is what a person would call a change.

- **ORGANIZATION OWNERSHIP IS ENFORCED BY THE ENGINE.** Campaigns and
  deployables require one organization. The first ownership form requires the
  cluster organization's name. Its reserved `self` account cannot be archived
  or deleted; its name remains editable. The UI defaults from authoritative
  `MyAccess.primaryStaff/everyAccount/accountIds`: cluster staff (a primary
  person, or the cluster acting for itself; `isClusterStaff`) use `self`, a
  client with one authorized organization uses that organization, and multiple
  memberships require an explicit choice. The engine independently resolves
  the default, checks current membership and app grants, verifies references
  belong to the same organization, and stamps the persisted `accountId`.
  Creating or owning a row does not bypass another organization's boundary.
  Group grants do not grant cluster administration. See [Organization ownership](../../docs/public/operate/auth/organization-ownership.md)
  for the full resource audit and existing-data policy.

- **THE LEDGER IS WHO, THEN WHAT** (account row ownership, section H). The
  People and Guests bands say who the client's people and invited guests are.
  The inventory says what the account holds: one line per area, from ONE
  builtin, `accountInventory`, which counts every concept's rows recorded
  under the account; an area opens in place to list its concepts. It replaced
  four bands (deployables, files, knowledge, campaigns), each one query over
  one population. Guests stayed because the inventory counts invitations but
  cannot say who was invited. The inventory, and the primary account's
  "Existing data" panel (`accountAssignmentStatus`: held, waiting for every
  node, running, finished, and the rows that need a decision), are drawn only
  for a holder of `execute app:accounts/inventory`; for anyone else they are
  absent. Missing per-account totals in the status are "not available right
  now", never zero.

- **THE LEDGER IS AN ON-DEMAND READ, DELIBERATELY.** The inventory is a count
  over every concept, so no event could keep it current, and a ledger where
  two bands move and the rest do not is worse than one where none do. So the
  People tab and the inventory each print when they were read and re-read on
  demand.

- **ONE ACCOUNT IS A PAGE OF TABS** (design record 2026-11-12-account-export,
  section K), the Fleet machine page's shape: `LocalTabs` under the heading,
  the trail `Accounts > <name> > <tab>`, each tab its own scroll position.
  **Details** is the facts, read-only (profile, domain and its proof, front
  door, status), with quiet copy on what is worth pasting; **People** is the
  People and Guests bands; **Data** is the inventory and, on the primary
  account, Existing data, and is absent with the inventory part; **Settings**
  is every edit (the profile form, domains, the domain rail with joining and
  the MemQL address, Archive). `AccountPage.tsx` is the one place that knows
  the tabs and their order, and each tab is its own file. The section holds
  the chosen tab beside the open account, so the domain wizard returns to the
  tab it was opened from and another account opens on Details; visited tabs
  stay mounted, hidden, so a draft survives a look elsewhere.

- **MOVING ROWS IS A SECOND PART, `execute app:accounts/move`** (design
  record 2026-11-12-account-export, sections I and K). For a holder, a kind's
  line in the inventory opens its rows (`accountRows`, loaded on scroll, with
  `Refine` for search) as a page under the trail, `Accounts > <name> > Data >
  <area> > <kind>`; the tabs stay mounted and hidden behind it, so Back lands
  on Data where it was read. Choosing rows brings one bar with one act, Move to
  account, which opens the wizard "Move rows" (`accountRowsMove`, previewed on
  Review, then for real; followers follow in the background and are not
  waited for). A row that follows its parent is a plain line, not a choice. On
  the primary account, "Awaiting a decision" (Place, the same wizard with the
  conflict's candidates first; Leave out, asked in place) and "In no account"
  come from one call, `accountUnplaced`, and replace Existing data's own list
  of those rows. That call's counters cover engine-managed kinds only. **Browse**
  under "In no account" follows the declared concept registry on
  demand, independently of the account inventory, and opens the same rows page
  with an empty account id. It does not infer account ownership from the
  declaration: `accountRows` validates the kind. This reaches unassigned stated
  kinds too; placement still requires the existing move preview and confirmation.
  The same registry picker is available through **Browse** in **Inventory**,
  independently of its counts, including a count limit or read failure. It
  opens rows under the account being viewed; the unassigned action alone uses
  an empty account id. Both controls require the move part and leave kind
  validation to `accountRows`.
  Refine stays available while the first page loads, fails or is empty. A
  canonical row id or bare UUID reads that exact row through `accountRows`,
  without scanning the kind, and only if its newest head is in this account
  (or in none on the unassigned page). Other text still filters one page's
  display values; an empty filtered page retains its continuation. Rows show
  their canonical id to distinguish equal titles; selection retains the stored
  id and survives another search, so several exact matches can share one review.
  Without the part, the inventory stays counts, nothing opens
  and none of these reads is asked.

- **THE EXPORT TAB IS THE PART `execute app:accounts/export`** (sections F, G
  and K), between Data and Settings, absent without it. Not ready, it names
  the five conditions (`accountExportReadiness`) and offers no Add; ready, it
  lists the exports (`accountExports`, on scroll, re-read every 3 s while one
  is active and 15 s otherwise) with the Add control that opens "Export this
  account". The wizard's Contents counts from the page's ONE inventory reading,
  shared with the Data tab. The passphrase is held in the wizard's own state
  for its one step and dropped when the step is left: never in storage, a log
  or a URL. Download goes through `downloadFromPath`
  (`files/actions/download.ts`), the Files app's plan and runners over another
  content path, `/_memql/accounts/exports/{id}/content`, with the bearer.

- **CLIENT APPROVAL IS THE CLUSTER OWNER'S, AND IT RUNS ONCE** (client approval
  design 2026-11-28, step 1). A section of its own, `requires:
  "app:accounts/approval"`, seeded on the owner role alone: the one-time pass
  that makes the places primary people already have in client accounts count
  (`component/memql/client_boundary_pass.go`). It reads
  `clientApprovalPreview` when it opens, NOT LIVE, because the plan is a
  decision over the whole installation and no event carries it. Until the run
  it says so in one sentence and shows one block per account where something
  changes -- the owner change (Owner: "Moves from Dana to you"), who starts to
  count and at which role, who is placed as Developer, who is told -- then the
  primary people left in no client account. Its one act, Run client approval,
  stands in the action bar and asks in the bar first, restating the counts. A
  plan that changes nothing still offers it, because the run is what records
  that the installation was looked at; a Blocked plan says its sentence and
  offers nothing. After the run the section shows the RUN'S OWN ANSWER, which
  can differ from the preview (the engine decides again under its locks), and
  from then on the date. It is no start page (`ACCOUNTS_START_SECTIONS`), and
  somebody who reaches it without the part is told who runs it and nothing is
  read. `test/accounts/clientApproval.test.tsx`.

- **PEOPLE TO PLACE IS THE CLUSTER OWNER'S, ONE PERSON AT A TIME** (client
  approval design 2026-11-28, step 4, D13). A section of its own, `requires:
  "app:accounts/placement"`, seeded on the owner role alone; the engine also
  requires the primary account's owner in his own session
  (`component/memql/account_placement.go`). It lists `accountlessPeople`, the
  people in no account, by name, address and cluster role, read when it opens,
  after every act, and quietly every minute while in view (`AutoRefresh`), never
  live: no event carries the list. Each row keeps three acts where they stand
  while one asks its question under the row: **Place in the primary account**
  (a role; the question says it opens the primary account's shared work and,
  when it does, what their cluster role becomes), **Place in a client account**
  (an active client account, then a role; the question says nobody is told when
  the reader or the person placed owns the account, and otherwise that its owner
  is told by email unless they are a primary person, which the shell cannot tell)
  and **Deactivate** (the Users suspend, with a reason it waits for). The role
  starts at the one their cluster role already gives: Member for a member,
  Viewer for anybody else. Developer is offered only for an account the reader
  owns, and while Developer is chosen only those accounts can be (DESIGN rule 5).
  A person whose role belongs to another account is still offered the client
  act, because the shell's ladder carries no account scope; the engine refuses
  it in words. The act stands once the
  question can be answered and is held a moment after the question changes
  (`InPlaceAsk`). A placed person reads "Placed" until the list read after the
  act takes them away; a refusal is said in words from the account refusal
  table with the cluster's own text under it, and the list is read again. An
  empty list says "Everybody has an account." It is no start page, and
  somebody who reaches it without the part is told who places people and
  nothing is read. `test/accounts/placement.test.tsx`.

- **THE PEOPLE TAB OFFERS WHAT THE ENGINE ACCEPTS FROM ITS READER** (client
  approval design 2026-11-28, step 1). `AccountAccessEditor`'s roster says where
  the reader stands and what they may do -- `inAccount`, `canManageMembers`
  (Admin and above in the account), `seesPeople`, `canTransfer` and
  `assignsApps`, computed by the engine (`component/memql/account_access.go`,
  `roster`) -- and a control the engine would refuse is absent, not disabled. On
  a client account a primary person outside it no longer manages its people: one
  who can only set its apps sees the apps and one sentence ("This account has not
  added you. You can set which apps it may use; its owner or a manager adds
  people."), and the primary owner sees its people read-only with the transfer
  control, which shows on `canTransfer` and never on the role. Each primary
  person in the account carries one line saying how they came in, from the
  roster's `placedBy`: "Added by <name>", "Stayed when ownership was handed
  over", "Created this account" or "Counted or placed when client approval was
  run"; the owner's role already says Owner. A refusal is said in words from ONE
  table, `apps/accounts/refusals.ts` (`account_access_refused`,
  `account_member_refused`, `account_domain_join_refused`,
  `account_owner_required`, and since step 2 `account_transfer_refused` and the
  owner-invitation codes), read through the frame the server puts round an
  engine error, with the server's own sentence under it; a code the table does
  not know keeps the surface's neutral sentence. The four flags are required and
  never stood in for by the role: a roster without them is refused as an
  incomplete answer.
  `test/accounts/people.test.tsx`, `test/accounts/domain.test.tsx`.

- **REPLACING A CLIENT ACCOUNT'S OWNER** (client approval, step 2, Task C5;
  `AccountOwnerChange.tsx`). Shown on `canTransfer`. The account's own owner is
  offered "A member"; on a client account the primary owner (`canReplaceOwner`)
  is also offered "Invite a new owner", by email, unless an owner invitation is
  pending (the engine allows one
  at a time, so the pending one is shown with its email and expiry and, to the
  primary owner only, Withdraw). "A member" lists the account's people who are
  not primary staff (`primaryStaff`) and not the owner, because the engine
  refuses a client account's owner who is on the cluster's staff; the primary
  account keeps its own rule and lists everybody but the owner. On a client
  account choosing a member asks `accountOwnerChangePreview`, which runs the
  change's own rule read-only and words each email as the mail will read; a
  refused preview shows its sentence and no confirm, and a node with no renderer
  says so instead of showing blanks. The primary account has no preview (the
  engine previews no transfer of it: that transfer is the cluster's own and sends
  nothing), so its confirm is offered as soon as a person is chosen, saying that
  they become the cluster's owner, who becomes a developer, and that nobody is
  emailed. An invitation previews nothing: the emails go when the person
  accepts, and the panel says so. The confirmation restates who becomes owner,
  that the current owner becomes a developer and who is told, and is answered in
  place (`InPlaceAsk`). Withdraw calls identity admin's `RevokeUserInvitation`
  (the roster refuses the primary owner's withdrawal from outside the account),
  and an owner invitation is said once, in Ownership, never with a roster
  "Revoke invitation". The invitation's link is held by the editor so a quiet
  roster re-read (`refresh`) does not lose it. Limits: identity admin's refusals
  carry no code on the wire (the reason is in its audit row only), so an
  invitation refusal shows the server's sentence under a neutral one; and the
  issue's answer carries no invitation id, so an invitation just sent can be
  withdrawn only once that re-read has listed it.
  `test/accounts/ownerChange.test.tsx`; the QA scene is `qa/accounts-owner-change.html`
  (`who=primary|owner|self`, `self` being the cluster's owner on the primary
  account; `pending=true`, `mode`, `width=narrow`).

- **A REFUSAL IS NOT A ZERO.** `invitationsForAccount` carries
  `@requiresRank("developer")`, so below that floor the engine refuses the read.
  The band renders "Not yours to read" plus the server's own sentence, and
  never a count -- a `0` there would be this window inventing a fact about a
  client. The inventory renders a refusal the same way, with a retry. Each
  read settles on its own: one `Promise.all` would let one refusal decide the
  state of reads that succeeded.

- **THE FIRST-RUN CARD IS GATED ON A ROW, NOT ON A FLAG.** It renders when
  `v1:accounts:account:self` carries no `configuredAt`, read off the feed the
  list already holds rather than through a second by-id read -- one source of
  truth for the row that decides whether a form or a list renders. First-owner setup configures this same row; older installations can save
  an ordinary `updateClientAccount`, which stamps the field, so the answer
  lives in the cluster and the card is gone for everybody at once. Nothing is
  remembered in this browser, and no other OS surface gains a prompt: a
  first-run question that ambushes somebody mid-task is one they dismiss, and
  a dismissed question needs somewhere to be remembered.

  While the feed is still seeding, NEITHER renders. An unconfigured self row
  and a feed that has not arrived look identical from the gate, and guessing
  wrong shows a setup form to somebody whose company was named months ago.

### What it deliberately does not do

The Users bullet of the tie task asks for an optional account picker on the
**guest-invite send flow**. There is no guest-invite send flow anywhere: a
guest invitation was space-scoped, and the space concept and the whole guest
half of the invitation flow went with the conversational product (epic
memql#4988). The field stays on the concept and the invitation list RENDERS
the tie wherever a row carries one, which is how invitations already written
keep reading back. Nothing writes one today.

Training's domain tag is likewise render-and-filter only, which is what the
design asks for: nothing about routing, attachment or agent behaviour
consults `knowledgeDomain.accountId`, and `domainsForAccount` is the only
query in the tree that mentions it.
## The Bin, the seventh app and the only dock FIXTURE (memql#4784)

`src/apps/bin/` is the archive: everything you threw away, what it was, and
where it came from. Five things about it are new rules rather than repetitions
of the six apps before it.

- **A TRASH CAN THAT CANNOT DESTROY ANYTHING IS A DIFFERENT OBJECT, and the
  app says so on the page.** Every trash can anybody has used is a waiting room
  for deletion; an archive in MemQL is an append-only re-version carrying
  `archived=true`, so the bytes stay, every earlier version stays, and there is
  no expiry anywhere in the product. A surface that looked like a trash can and
  quietly behaved differently would be read as one -- so the difference is
  stated in the header line, in the empty state, and in the settings section
  where somebody goes looking for the retention control that does not exist.
  An absent control with no account of itself reads as something nobody got
  round to building.

- **ONE DRAG CONTEXT NOW SPANS THE SHELL** (`chrome/dragScope.tsx`). The desk
  and the dock owned a `DndContext` each and are SIBLINGS in the layout, so a
  drag begun on a desk icon or in a Files window could never resolve a drop in
  the dock -- dnd-kit only considers droppables inside the context the drag
  started in. That was invisible until something needed to cross the line.
  Handlers claim an id PREFIX and register a REF: a hook that re-registered
  when its closure changed would re-register on every render of the desktop,
  and its cleanup would unregister mid-drag. The alternative -- native HTML5
  dnd for this one target -- is the two-implementations-of-one-behaviour shape
  the arrival-cue section warns about, with "the desk icon can be dragged to
  the Bin but the Files row cannot" as the bug nobody notices for a month.

- **A FIXTURE IS NOT A PIN.** `dockFixture` on the manifest puts the Bin in
  the dock in every session and keeps it OUT of the pin list -- including out
  of a stored desktop document that names it, because a fixture that is also a
  pin can be dragged out of the strip and lost. Pins roam with the desktop; a
  fixture is a property of the shell, so no upgrade path and no corrupt
  document can leave somebody without one. Its context menu offers no pin
  control at all rather than a disabled one.

- **THE BIN IS NOT DRAWN AS A DANGEROUS THING.** Amber is `warn` and red is
  `error` everywhere here, and an archive is neither. The drop target lights in
  the ACCENT, like every other "yes, here" affordance in the OS. (The CONFIRM
  keeps the shell's existing confirm language, matching the Files inspector --
  two different confirms for one action is worse than a colour that leans
  cautious.) A **folder** dropped on the Bin is REFUSED and told where to go:
  archiving a folder is a recursive walk whose confirm names the live count
  inside it, and a dock icon cannot count that. A file from the COMPUTER is
  refused out loud, and `stopPropagation` runs in both drag phases -- the dock
  sits over the desk plate, whose own handler would otherwise upload it at the
  exact moment somebody meant to throw something away.

- **THE STORY LEADS, AND IT IS SAID EXACTLY ONCE.** Where a file came from is
  the fact that decides whether you still want it -- a client's laptop in March
  is a different decision from an agent's output yesterday -- so the row's
  quiet middle is the provenance and the detail panel's header is the machine
  block: its name, its presence, the absolute path (selectable in one gesture,
  because the reader is a window away from a file manager on that machine), and
  the origin link state. Where a machine is named the header SENTENCE stands
  down, rather than announcing the same machine twice in eighty pixels. The
  rows carry no presence dot at all: it means "is that machine reachable right
  now" everywhere in this shell, which beside an archived row is both
  irrelevant and misleading -- a file whose origin is gone would show green for
  as long as the machine that no longer holds it stays awake.

Two smaller things. The list merges TWO feeds (`live/mergedView.ts`, promoted
out of this app when Deployables' list needed the three-feed form), and
`useLiveView` cannot do that: it caches against ONE upstream snapshot's
identity, so a folder arriving while the artifacts are unchanged folds into
nothing -- the list never moves, nothing errors, the folder is simply missing.
And "was filed in" resolves against the ARCHIVED folders, because
`libraryFolders` carries `archived != true` and a folder that went to the Bin
with its contents is invisible to every other surface in the product.

### The Bin tab

Bin is the last Browse tab. It shows archived files and folders, with folder
navigation and Restore in the row menu and file details. Restoring a file whose
folder is still archived moves it to Library root. Purging remains in the Bin app.

### The Materializer tab

Materializer shows live files whose backing file is named by a composition’s
`outputFileId`. Empty or failed compositions do not create placeholder file rows;
archived outputs belong in Bin. Folders scope this same subset. **Open in
Materializer** opens the composition’s finished-file page in Materialized, and
appears only when that app can be opened.
The composition feed is retained once at the app root, alongside the file feeds.

### Folder-backup state

Backup status belongs in Backups. Ordinary file rows and folders carry no status
circle or origin-link chip. The backup view reads explicit `backupWorkerId` and
`backupPath` fields, never inferring an enrollment from upload provenance.
Absent status means no report yet; it must not be presented as synchronized.

### Folder backups

The `v1:library:watchedFolder` feed is retained once at the Files app root.
Each record names a machine, directory, destination and `intervalMinutes`.
The plus action and Edit open a full-page form. Pause, resume and stop retain
copied files. Last-check timestamps are status facts, not arrival cues.
Failures stay beside the operation that failed, and local machine policy can
refuse a directory even when its owner requested the backup in Files.


## Calendar

Calendar opens the signed-in person's agenda for the selected day, in the browser's
time zone. The month picker uses local calendar dates. The paged
`calendarOccurrencesInWindow` read includes overlapping events, all-day events and
point reminders. Each supported recurring occurrence has its own agenda entry.
An unsupported repeat rule appears with a notice that its dates are unavailable.
Opening a date shows its occurrence time. Editing opens the first event in the
series, and both edits and deletions apply to the entire series. The agenda
and by-id detail read refresh while visible because calendar event payloads have no
graph broadcast rule. Leaving an editor open preserves its draft during these reads.

Add event creates a native event. Editing writes the changed fields and deletion
uses the calendar's soft-delete mutation after confirmation. Callkey bookings appear
as synced events and keep their scheduling controls in Callkey. Calendar's door is
`read app:calendar`; its log viewer has the same admin floor as other app logs.

Each client account also has a **shared calendar**. The Calendar selector in the
agenda's head offers Personal calendar and every active client account whose
calendar the person may open (`calendarAccountChoices`); with none to offer it is
not shown. An event published to an account's calendar is seen by everybody who
currently has Calendar in that account, and by no other person: somebody in the
account (primary staff only where the account placed them) to whom Calendar is
open there. For the account's own people Calendar must be among the account's
apps and the apps it gave them; primary staff hold it by their own role, as they
hold every app there, so the account's app list does not limit them. A Viewer reads
and changes nothing; Add event, Edit and Delete appear only where the role allows
them (`canWrite`, `canUpdate`, `canDelete`). Authorship gives no access: a person
who loses Calendar or their place in the account no longer sees the events they
published there. An event keeps the account and author it was published with. The
primary account has no shared calendar, and personal events and Callkey bookings
stay on the personal agenda. The engine's rule is `component/memql/account_calendar.go`.

## Email

`apps/email/EmailApp.tsx` owns Overview, Campaigns, Automations, Audiences,
Templates, Inbox, Logs and Settings. Inbox and Logs follow their own access
gates. The app keeps opened sections mounted behind hidden panes so edits and
wizard answers survive navigation; `AutoRefresh` pauses with those panes.

Six retained root feeds carry campaigns, audiences, templates, senders, event
rules and journeys. Composed reads carry each campaign's repeating series,
each organization's testing audience and each audience's signup forms.
`useEmailRecordFeeds` retains the composed feeds once per window. Queries
establish membership; CDC events fold with full-precision version ordering,
and omitted payloads re-read through the authorized path. A capped list says
that some records are outside its loaded window.

Delivery ledgers, campaign statistics, tests, roster samples, signup welcomes
and journey enrollment counts are ordinary reads because their volume does
not belong in broadcasts. The shared refresher reads them while visible,
keeps the last answer during a new read, cancels stale requests and stops when
the window is parked. An absent figure stays absent, rather than becoming zero.
The send bar divides the campaign's total into sent, skipped, failed and pending;
engagement rates use delivered recipients as their denominator.

Every record opens its own page, with one heading and one pinned action bar.
`acts.ts` and the per-noun action tables offer only legal actions. Adds use the
kit Wizard and Rail; list questions live in Refine. An audience's import
report stays in place until Done, including unreadable line samples. No Email
surface deletes a record; archive, restore and retirement retain history.

The automation Flow is a vertical trigger, sequence of Send, Confirm and Wait
cards, and End. Its inspector sits alongside at wide widths and beneath the
selected card in narrow windows. Arrow keys move focus, Alt+arrows reorder,
Delete removes and Escape returns focus from the inspector. Step IDs survive
reordering, editing and saves. Counts follow the engine's enrollment state:
Confirm shows waiting rows, Wait reads the next step's active rows, and End
shows completed, exited and failed rows. Activation uses the reviewed revision.
Describe validates without writing; Save draft and Turn on are explicit actions.

`words.ts` owns user-facing status vocabulary. `Preview` keeps formatted HTML
styles inside a sandboxed frame, offers plain text, and renders unresolved tag
issues beside the result. Templates and organization layouts use editor drafts
with exact-revision saves and retain the author's work on refusals. Settings
chooses one organization for domain, sender and testing controls; the operator
organization may use the cluster sender.

## Logs, the ninth app -- and a section on every other one (epic memql#4895)

`src/logs/` is the reading surface over the cluster's log store, `src/apps/logs/`
is the app (Stream, Search, Settings), and every app's `*_SECTIONS` now carries
`{ id: "logs", name: "Logs", requires: "app:<id>/logs" }` right before its
settings section -- a capability RESOURCE seeded at the log store's admin
floor (epic memql#5289), not a role floor. Five things about it are rules the next live surface gets
wrong by default.

- **THIS CONCEPT DOES NOT BROADCAST, AND THE TAIL POLLS.** `v1:observability:logLine`
  rows never enter the graph -- the store answers from its own hypertable --
  so no `graph.node.*` event exists for a subscription to receive, and a
  `useLiveCollection` over it would render "Loading from the cluster" and then
  a list that never moved. `useLogTail` runs one baseline (`logsTail` with no
  cursor: the newest lines, oldest first), then polls with the newest row's
  `occurredAt` and `id` as the keyset cursor every two seconds while the
  document is visible; an empty answer is "nothing new". A facet change is a
  different reading and re-baselines: the rendered call string is the key.
  There is deliberately NO arrival cue on a log line -- a log is nothing but
  arrivals, and a cue that fired on every one would never stop.

- **`logsSection` IS REQUIRED ON EVERY MANIFEST, like `settingsSection`, and
  it must be admin-floored.** Every read on the log store is admin-and-above
  in the ENGINE (spec L3, enforced in the Go handler), so a section offered
  below that floor opens on a refusal for everyone in it and reads as "this
  app is broken". `logsSectionProblem` checks both existence and the floor --
  on the section, or on the app when the app's own floor is at or above admin
  (the Logs app names its Stream). `AppLogsSection` reads the app's SLICE:
  lines tagged with the app id OR about a concept the app owns, which the
  engine ORs into one scope predicate; the concept list is generated
  constants, never composed ids.

- **THE FRONT END'S OWN LINES ARE CAPTURED, AND THE CAPTURE CANNOT RE-ENTER
  ITSELF.** `src/logs/capture.ts` wraps `console.error` and `console.warn`
  (calling through -- nothing is silenced), listens for window errors,
  unhandled rejections and `pagehide`, and batches to `logsRecordClient`
  through the connection the shell already holds: flush every two seconds or
  at twenty lines, at most fifty per call, a queue cap of two hundred with
  the oldest dropped and counted, identical lines collapsed with
  `attributes.repeat`, `rate_limited` dropped and never retried. The queue is
  module state and never React state, the send is unawaited with its
  rejection swallowed, and a `busy` flag routes anything the capture path
  itself throws or logs to the ORIGINAL console only. Credential-looking
  attribute keys and bearer material in a message are stripped where the
  line is made. `resetCaptureForTest` exists because the installer is
  once-per-page by design.

- **A RENDER ERROR STAYS IN ITS WINDOW.** `chrome/WindowErrorBoundary` wraps
  every app body, keyed by window: React would otherwise unmount the whole
  tree above an uncaught render error -- every window, the dock, the desk --
  in response to a fault in one app. The boundary shows a Notice with the
  error's own sentence and a "Reload app" that remounts the body, and it
  REPORTS the line with the app id and section exactly, from props, where the
  capture's focused-window context can only guess.

- **THE WINDOWED LIST IS A FIRST USE.** Nothing else in the OS is virtualized
  and nothing else needs to be; `src/logs/WindowedList.tsx` renders the rows in
  view plus an overscan at a fixed row height per density, and is promoted to
  `kit/` on the second use rather than invented as an abstraction from one.
  Its `follow` is the PARENT's state: the list reports scrolling away from the
  bottom (and back), and the parent decides what that means. The jump pill
  is absolute against the list's relative root, never fixed -- the desk plate
  is CSS-transformed and becomes a fixed element's containing block.

## The Materializer and the one way a file is made

`src/apps/materializer/` makes files and shows their composition records. Its
visible tabs are **Materialized**, **Templates**, and **Recipes**; Settings holds
preferences and prerequisite setup. The app id is `materializer`, and its records
live in `v1:compose:*`. The shared creation and navigation contracts live in
`src/items/materialize.ts` and the SDK. Design records:
[Materializer app](../../docs/superpowers/specs/2026-10-12-materializer-app-design.md)
and [one creation path](../../docs/superpowers/specs/2026-10-11-materializer-front-door-design.md).

### Make a file

The plus in Materialized, Start over, and a starting setup open the shared
`Wizard` in `MakeWizard.tsx`. The model in `make.ts` decides its steps, answers,
opening step, status and request. The steps are Kind of file, Template when
relevant, From, Describe, Name, Folder and Organization, followed by File while
making. Optional answers start usable; a blank file needs only a name. Make the
file is offered from any step once the answers can be used. The Name field uses
the SDK's `fileNameProblem`, including the same words used in the editor.

`Ingredients.tsx` mixes readable Library files and available record types in a
searchable From tray. Picked items appear as removable cards, with record counts.
The file list shows the twenty newest until a search narrows it. Marked record
types come first; the setting to offer every record type includes usable
unmarked types. A record without a list query is not offered. Feed groups load
as skeletons, and errors stay beside the group they affect.

`FolderSelect` shows the Library root and usable folders. A setup's inaccessible
folder stays visible as Unavailable folder; the client does not silently replace
it with the root. The cluster checks the chosen folder before writing and its
refusal stays in the wizard, where the Folder step can correct it. An email
template requires an organization and starts with the person's default one when
available. Other kinds can have no organization. Inference setup is offered only
to people who can perform it.

The floor tells the person whether the request starts blank, produces a model's
file, or produces a draft to review in the editor. Audio and video are not
offered. Requests follow this table in the OS, the SDK and the engine:

| The request | Path |
|---|---|
| A name and kind, with no description, sources or template | Blank Markdown, text, HTML, CSV or JSON, with no model call. Word and PDF need content |
| Markdown described in words with nothing picked, or only Markdown files up to 32 KiB each and PNG, JPEG, GIF or WebP pictures up to 8 MiB each | Blank file followed by the person's Library revision request |
| Markdown described in words with any other file, a record or a query | Composer reads the sources and writes the file |
| A template, another kind of file or a package | Composer writes the file |

The SDK's `readDescribedMarkdown` reads missing Library file facts before
starting; its shared predicate determines the route. Every picked Library file
travels with `content: true`, so the composer can read it when that route is
chosen. The model uses the same predicate over known rows to describe the path
on screen. Unknown or unreadable facts never promise an editor draft. The
engine's copy tests hold file types, blank formats, packages and filed names to
the OS model.

Materialized, Templates and Recipes use ten-row server-filtered directories.
The composition page independently reads its record by ID and batches status
reads for unfinished visible/selected runs. Provenance sources and model
contributions remain in these composition metadata rows; execution input
snapshots remain separately authorized. Template and recipe pickers load their
complete catalogs only when an editor needs them. `test/materializer/feeds.test.tsx`
checks paging, older-record search, reopen retention and batched run lookups;
`component/memql/compose_browse_db_test.go` checks real DSL pagination, archive
filtering, writer isolation, cluster-owner access and response bounds.

### Making and the file's page

Starting keeps the wizard in view. File becomes its current step; the status
moves through Starting, Composing and Writing the file, with elapsed time.
**Stop** requests cancellation. **Leave** leaves the work running and returns to
the app that supplied the setup when it is available, or to Materialized. A live
ready, failed or cancelled result opens its page only while that wizard is still
showing the same work. It does not move a window the person has taken elsewhere.

`CompositionPage.tsx` replaces the list and presents the file's kind, folder,
sources, description, optional template and organization, models, provenance and
creation time. It shows the composition's own provenance sentence. A model mark
names the model and opens its run where permitted; it does not copy the file's
contents. Blank and described files have their own captions and say No model
when none wrote them. Description and attachment notices stay beside the file
and are announced through a mounted status region.

`pageActs` keeps the permitted actions to at most three, primary last. A ready
file offers Open in editor, with Save as recipe when the request can run again.
A package offers Download and Deploy it. A failed or stopped record offers Start
over, which puts its answers back into Make a file for review. Archived records
can be restored and their existing files opened; archiving a composition leaves
the file in Files.

For a blank or described request with the browser editor selected,
`editorOpening.ts` reserves a tab during the person's Make press. It navigates
only after the file's Library index entry exists and, for described Markdown,
after the description hand-off has settled. Refused, failed or stopped work
closes the reservation. A browser refusal is shown beside the file and Open in
editor remains available. With the desktop editor selected, opening stays an
explicit action. A composed file is also opened explicitly.

### One way to make a file

Every client uses the SDK's `materialize` contract. The OS calls
`startMaterialize` and follows retained live collections for compositions and
Library artifacts, then calls `handOffDescription`; editors use
`followComposition` through `materialize`. No app writes a new Library file or
calls the compose builtins through another path. `test/onePathCreate.test.ts`
and the editor's matching guard fail on a competing creation path. Uploading an
existing file remains an upload.

A request id belongs to one action and survives retry, so a double press starts
one composition. Changed inputs use a new id. The description's comment and
revision ids derive from that request. The cluster enforces authorization,
format, folder and stored request consistency.

A described Markdown file is created blank. `descriptionHandOff.ts` waits for its
ready composition and Files entry, then sends the description as the person,
through the Library's revision workflow. A work run cannot do that on the
person's behalf. It attaches the picked files within the Library's total limits
(at most eight references) and names any excess beside the made file. Individual
file types and sizes were already checked when choosing the route. A hand-off
failure leaves the file usable and the editor offers Describe document. Nothing
polls here; closing the window before the hand-off leaves the composition's
statement for the person to continue from. A Stop that races with file creation
keeps the file and records that its description was stopped before sending.

### A starting setup

A sender imports `src/items/materialize.ts`, never `apps/materializer/`:

```ts
actions.openApp(MATERIALIZER_APP_ID, MATERIALIZER_COMPOSE_SECTION, composeIntent({
  format: "markdown",
  folderId,
  sources: [{ kind: "library_file", ref, label }],
  returnTo: { appId: "files", sectionId: "browse" },
}));
```

A setup starts no work. `readComposeIntent` keeps supported formats and source
kinds, complete return addresses, and opaque ids exactly as received. Emails are
not made here: a setup that asks for one (`outputKind: "email_template"`) is read
as an ordinary file, and emails are composed in the Email app. The wizard applies the
setup together to a fresh draft and opens the next unanswered step; Files' New
file > Markdown opens Name. Leaving abandons the draft. Its first made file keeps
the way back only for that trip; Start over creates a new draft without it.
The way back appears only when the shell holds the destination app and the
person may open it. Section ids are shared constants: `composer` for a setup,
`materialized` for a composition's page. A running composition intent opens the
making stage.

### Templates, recipes and Files

Templates and Recipes use live lists and pages that replace their lists. Add a
template is a wizard over an existing Library file, its kind, name, optional
description and organization; ZIPs are excluded. Template pages show their file,
format, description, organizations and declared inputs, with Archive or Restore.
Recipes show the saved kind, folder, sources, description, template and
organization. Run it again starts a fresh composition. Unavailable folders remain
visible and the cluster can refuse them.

Settings selects the opening tab and starting kind and uses switches for Include
archived and Offer every record type. File creation does not set goal budgets;
the engine enforces the goal's accepted ceilings.

A composition has one record and its output has one file. Materialized answers
what was made and how; Files answers where the file is. Files' New file > Markdown
file sends its current folder and return address. Open in Materializer opens the
composition's page through `MATERIALIZER_MADE_SECTION`. A failed composition
without an output has no Files placeholder. This app never edits a file tree;
Files never edits a composition.

## Ask conversations and voice

The sheet and desk widget use `AskSurface`, backed by a shared conversation
session. History, draft, selected conversation, live voice and Activity stay
consistent across both surfaces. `SdkAskTransport` calls the server's
permission-scoped MemQL agent; test transports live under `test/ask`.

Message actions live in each message's upper-right menu: Copy message, Copy
details and View activity. Hover and keyboard focus use the same quiet wash as
Fleet Details, and touch keeps the menu button visible. The header has no
Activity action. Returning from activity restores the message's focus and the
conversation's draft and scroll position. Events are recorded on request turns;
a request, its acknowledgment and its result share that turn's activity. Copy
details identifies the selected message and explicitly records that scope.
Unrelated turns and unassociated dictation are excluded. Behavior is covered by
`test/ask/messageInteractions.test.tsx` and `test/ask/activityPanel.test.tsx`.

Quick replies stay inline. Longer requests return a durable queue receipt, free
the composer, and continue as independent Nexus runs. `AskWorkQueue` shows up to
three cards above the composer. With more cards, they fold into one "N tasks in
progress" card that opens the conversation's runs in Nexus. A card opens its
run. Navigation and polling submit no task.

Ask routes a message to the work already running. While the conversation has an
active goal (preparing, working or waiting), `RunAsk` routes each new message
before intake with one fast model call, the `askMessageRouting` recipe in
`dsl/os/automations.memql`. The person never names the goal. The call can update
one goal or several, split off a new request, ask which goal is meant, or offer
to stop a goal. With no active
goal there is no call and intake runs as before. A message with attachments, or
over 4,000 characters, goes to intake too. The call runs under the person's own
route (Auto, Local, Apps, API or theirs) and appears in Activity as "Routing
message". If routing is unavailable, or its answer is invalid twice, the
message goes to intake and Activity records the fallback. Retrying a turn id
returns its saved outcome and never routes or delivers a second time.

The goal receives the message word for word; the model only picks destinations.
What the goal does with it depends on its state:

- **Preparing or working:** work guidance, read at the goal's next step. It
  stays with the goal for the run's whole life, so retries, repairs, re-plans
  and a person's re-run keep it. Queued, then Received once a model call has
  used it. Not received only if the goal ends before reading it.
- **Waiting on something other than the person** (a timer, a retry, a repair, a
  re-plan, a sub-run, an outside event): the same guidance, read when the goal
  resumes.
- **Waiting on the person's question:** the message is the answer. Answered.
- **Waiting on a permission:** `work.decideApproval` takes the message as a
  correction, and nothing is approved. Sent, not approved.
- **Waiting for progress direction:** the message answers the saved-work
  checkpoint. Answered. At the overall limit, the request cannot take further
  guidance and the message is Not delivered.
- **Waiting on a request that takes no messages,** such as a plan review: the
  message is not delivered. Not delivered also covers a goal at its guidance
  limit, a request that refused the message, and a goal whose run belongs to
  another conversation, such as a Nexus run shown in a private Ask conversation.
  Work guidance recorded here is never read there; a request that goal waits on
  can still take the message.

A routed message is at most 4,000 characters. Routed guidance and late answers
to optional questions each hold at most 16 messages and 16,000 characters per
run.
Guidance never grants permission or raises a limit; see
[Work context and recovery](../../docs/public/ai/work-context-and-recovery.md).

What the person sees:

- **One caption per goal** under the message, "To {title} · {label}"
  (`routeLabel`): Queued, Received, Answered, Sent, not approved, Saved, Not
  delivered or Not received. The byline keeps its Guidance tag.
- **One line of reply,** a normal MemQL message. A split message shows the reply
  first, then the new request's own answer or acknowledgment with its usual work
  link. When a delivery or a confirmed stop failed, the cluster replaces the
  model's line with a plain account: where the message went, then each
  confirmed stop ("Stopped {title}." or "{title} couldn't be stopped. Try
  again."), then each stop question the message asked ("Stop {title}?").
- **A new title** on the goal when the message changed what it is about. Every
  snapshot re-projects each caption's title from the run, and the card and Nexus
  prefer the run's `title` over intake's `classification.workTitle`.
- **A stop question** on the goal's card: "Stop this work? It can't be
  resumed." with Keep and Stop. The question sits beside the card's open
  control, not inside it, in the kit's `InPlaceAsk`, so presses are held for a
  moment after it appears (`DESIGN.md` rule 12). The reply asks it too ("Stop
  the weather check?"). Nothing stops until the person presses Stop
  (`askStopDecision`) or answers yes, and a card with an unanswered question is
  never folded into the count. A live call has no cards: it speaks the reply,
  and a clear yes confirms.
- **A question about which goal is meant,** when that is unclear. Nothing is
  delivered. The next message settles it, and both messages go to the goal
  chosen.

`askConversationSnapshot` projects progress from persisted runs on any replica.
`conversationFeed` keeps the acceptance in place and places a completed result
at its completion time with the goal's title. Polling must preserve a newer
local stream and reject stale reads after conversation selection changes.
Waiting approvals keep their separate approval discussion path: Discuss in Ask,
Send guidance and the saved-work continuation controls are unchanged.

The message field's control row holds Attach, **Where** and **Route**. Where
independently chooses Auto, Workbench or Computer for the next submitted goal.
Route chooses which models serve the message. Auto, the default, routes each
step automatically; Local uses local models, Apps uses Claude Code or Codex, and
the person's own routes sit under Yours. A route that is not ready is shown with
its reason and cannot be chosen, and Manage routes opens Fleet. Both controls
default to Auto and changing Route preserves Where. Apps with Workbench is
disabled in either selection order; Auto and Computer remain available with
Apps. Descriptions stay inside the menus in enabled and disabled states, with
no selection-triggered warnings. A saved incompatible pair remains visible
with its draft, but cannot be sent until the person changes either control.
Auto retains the engine's destination-consent rules; it grants no computer
access and does not introduce a new resource scheduler. Text captures both
choices when the message is sent, and
live voice captures Where when the call starts, in both cases before
asynchronous conversation creation; changing a control never rewrites accepted
work. Nexus uses the same kit selector, labelled **Run work on**, for a new
goal. The saved run carries the Where choice through background execution and
child goals. Moving between execution destinations requires the owner's
recorded approval; selecting Computer does not grant filesystem access.

Background acknowledgments carry a persisted `acknowledgedAt`, independently of
the final result's `endedAt`. The queue reads the durable `workStatus`; accepting
background work does not mean it is still queued. If acknowledgment generation
is unavailable, show the task card without an empty assistant message and retain
the work link on its eventual result. A late classification must reconstruct
the same acknowledgment and timestamp after reconnecting to another replica.
Human questions and scoped computer approvals use the existing Nexus inbox and
footer actions. Journal polling is bounded to a visible active run, since model
calls and observations are deliberately not broadcast collections.

The microphone dictates into the editable composer. Press-and-hold ends an
utterance on release; a short tap keeps listening until the next tap. Review
before sending is the default, with immediate submission and hold-Space
available in Settings → Ask. The routed ASR result may arrive only after the
utterance ends; do not promise partial transcripts for every provider.

Talk with MemQL is a separate live call. It joins a private LiveKit room and
replaces the transcript with the MemQL mark and call controls. The controller
runs in Go on an agent node, using routed ASR, the same Ask tool loop and
sentence TTS. Local and federated routes can be mixed, with male and female
voice choices. It currently uses the ASR/chat/TTS pipeline rather than OpenAI's
native Realtime speech-to-speech protocol.

Audio contracts to preserve:

- Dictation capture is mono PCM16. `pcm16.ts` resamples across capture blocks;
  declaring an encoding does not convert MediaRecorder's WebM/Opus bytes.
- Transcript callbacks replace the accumulated field; they do not append it.
  The composer remains focusable while the microphone writes to it.
- `Permissions-Policy: microphone=(self)` allows the browser to request access.
  Camera and geolocation remain closed. A denied microphone is a standing
  explanation, and text remains usable.
- Only one surface may own the microphone. Closing or cancelling capture
  releases the device; leaving a live room cancels the associated model work.
- Dictation levels update a CSS property from the animation loop, outside React
  state. Reduced-motion preferences apply to both microphone and call cues.
- The response estimate follows the selected route and stops near its end with
  Still working. It never acts as an inference timeout. Provider calls and
  tool execution belong in Activity, rather than permanent composer chrome.

There is no microphone picker: the browser owns per-site device selection.
Provider and model choices follow MemQL's route policies. Deployment, local
models, limits and telemetry details are documented in
[Ask conversations and voice](../../docs/public/operate/ask-and-voice.md).

## Themes, the marketplace (epic memql#4745)

`src/themes/` is the pack format, the loader that refuses a broken one, three
built-in packs, and the drawer that sells them. Five things about it are new
rules rather than repetitions.

- **A PACK IS DATA, NOT A STYLESHEET.** The foundation's `tokensHref` could
  be neither validated (a fetched stylesheet is opaque to the page that
  fetched it) nor trusted (a pack setting `--os-cell-w` breaks the desk grid;
  one zeroing `--os-duration-cue` disables the arrival cue for a reader who
  never asked for reduced motion). A pack is JSON carrying VALUES and the
  shell writes the CSS. Values are whitelisted by character set -- the posture
  `component/edge`'s `validHost` takes, and for the same reason.

- **A THEME CHANGES HOW THE OS LOOKS, NEVER HOW IT BEHAVES.** The format
  carries 20 colour/depth tokens twice (dark and light). The Fold wallpaper
  derives its two planes from ground and ink; packs contain no graph parameters. The type scale, the radii, the grid cell and the motion
  durations are not in it at all. A marketplace must not be able to sell a
  desktop that will not scroll.

- **THE ACCENT IS NOT A STATUS COLOUR.** Amber is `warn` and red is `error`
  everywhere in this shell, so an amber-accented pack puts the status hue on
  every primary button and live dot in the OS. Accents come from the cool half
  of the wheel; a test refuses a hue between red and yellow.

- **THE STORE IS A DRAWER, BECAUSE THE PRODUCT IS THE DESKTOP.** Pointing at
  a card restyles the desk, the dock, the wallpaper and every open window
  behind the panel; leaving snaps them back. That is why the Themes tile
  CLOSES the Launcher (a full-screen glass overlay would hide the preview),
  why the drawer takes the right edge, and why its backdrop is the one modal
  backdrop here that does not tint. Ask is the precedent: a surface whose
  subject is the desktop itself cannot be a window on the desktop. Focus
  previews too -- a keyboard reader who could only preview by choosing would
  be shopping by trying things on permanently. The preview is session state,
  absent from `documentFromState`, so a pointer cannot roam anybody's machine.

- **A CARD IS TWO MINIATURE DESKTOPS, DRAWN FROM THE PACK'S OWN VALUES.** Not
  a swatch strip (six colours say nothing about what they do) and not a
  screenshot (it goes stale, and it cannot show the other mode). The pair is
  the epic's per-pack light-and-dark verification made visible;
  `test/themes/contrast.test.ts` is the same verification as a number.

`installedPacks` lives in `DesktopDocument` -- so a theme roams with the desk
it was installed on -- added WITHOUT bumping `version`, which is the
icon-group lift's precedent: a bump discards the desktop of anyone on an older
bundle, and nobody should lose their desks because a theme list arrived. Packs
are re-validated on the way IN rather than trusted because they were stored.

Where packs come from is a CSP question, not a preference: the edge answers
`connect-src 'self' ...`, so the OS cannot fetch one from a vendor's origin at
all. Today they ship in the bundle or arrive as a file somebody drops on the
drawer; the cluster's own Library is the productized next step, and the
commerce cut is recorded in
`docs/superpowers/specs/2026-09-01-os-voice-themes-handoff-design.md`.

## Nexus, the tenth app (the work spine, sub-projects A and B)

The Goals, Runs, Approvals and Automations directories use ten-row browse
queries with server search and retained page depth. Goal/run/approval detail
reads are independent of their directory; scoped batched joins retrieve the
status and relationship evidence needed by visible rows. Keep captured inputs,
compiled workflows and document outputs out of retained navigation summaries.
Execution receipts load for the open run; complete run reads remain available
to replay and other authorized consumers.

`src/apps/nexus/` is the goal surface: what a person asked the system to do,
drawn as a place the work arrives at, plus the runs that carry it out, the
automations it learned, and the places it had to stop and ask. Design records:
[the work spine](../../docs/superpowers/specs/2026-09-05-work-spine-design.md)
(sections B, D, E and I) and
[Nexus on MemQL OS](../../docs/superpowers/specs/2026-09-05-nexus-os-app-design.md).

**IT WAS THE WORK APP UNTIL epic memql#4785, and the rename is a decision
rather than a repaint** (that record's D1, owner-answered). Sub-project A
shipped a Work app over the `v1:work:*` rows; sub-project B was specced to draw
the same populations plus a map, Automations and Replay. Two apps both listing
goals and both holding an approvals queue is the shape ten manifests in
`registry.tsx` write down against, and here it would be worse than a stale
label -- an approvals inbox that two windows disagree about is a run somebody
thinks they unparked. Nothing the Work app earned was thrown away; what changed
is that the GOAL, rather than the run, is what the app is about.

Twelve things about it are new rules rather than repetitions of the nine apps
before it. The first five came with sub-project A and hold unchanged; the last
three came with epic memql#5414 (versions, verdicts and the reuse ratio).

- **RECORDED CLASSIFICATION IS NOT A COMPLETE ACCOUNT OF MODEL USE.** The
  spine retains its weight and text cues, but the automation journal can mark
  a structural parent deterministic while nested work calls a model. Function
  steps can also lack a classification. Present these as workflow activity or
  model use not reported; preserve raw kinds in technical details. Do not turn
  either into a claim that the work was free or reached no model.

- **ABSENT IS NOT ZERO.** The owner-scoped model-call receipts supply the same
  token and call readings in the run summary and Usage panel. Estimated and
  incomplete readings keep those qualifiers; a page of receipts is not a full
  run total. Unknown values say “Not reported”. Run budget accounting remains
  separately available in execution details. A goal heading is a short excerpt
  with its complete request available, and closing it asks for a brief explicit
  confirmation in the action bar rather than retyping that request. The native
  interactive authorization and cancellation-at-step-boundary semantics remain.

- **A HEARTBEAT IS NOT NEWS, AND THIS IS THE SHARPEST CASE IN THE SHELL SO
  FAR.** Fleet's heartbeat moves every fifteen seconds and the Domains sweep
  every two minutes; a running run writes `heartbeatAt` at EVERY STEP BOUNDARY
  and broadcasts the whole row each time. Naming it in `runFingerprint` would
  ring hardest for the run somebody is already watching move. `spent` is out
  for the campaigns app's second reason instead: the counters must RE-RENDER
  live -- that is the point of watching a run spend -- and must not RING, and
  the fingerprint is the only thing separating those. `test/work/rows.test.ts`
  pins both directions.

  The counterpart is that **a parked run wears a STANDING MARK**, not a cue: a
  run can wait for days, and a ring that decays on the clock would be seen only
  by whoever happened to be looking when it parked. That pairing is the
  Deployables update chip's.

- **APPROVALS ARE THE APP'S REASON TO EXIST, AND THE DECISION IS MADE BESIDE
  THE EVIDENCE.** Every human gate in the spine is one `v1:work:approval` row
  and the run does not move until somebody decides it -- the defect the design
  record names about the old planner is that its gates were canvas cards on a
  cognition space, and an engine-only cluster registers no canvas concept, so
  those approvals were already invisible. A one-click Approve in the list is
  the obvious design and the wrong one: `artifactHash` is over the exact
  command, patch, message or draft, and the builtin refuses a decision whose
  artifact moved. So the inbox is a triage list (oldest first -- a queue is
  answered from the front, and there is deliberately no sort control) and the
  acts are on one bar beside the classifier's evidence, rendered in the data
  voice and never paraphrased: the rule id is where somebody goes to change the
  policy.

  **A routing review is nobody's own.** The nightly evidence fold raises it as
  the cluster, so the person's own approval reads never list it; the inbox and
  the overview merge it in from `workRoutingReviews`
  (`useRoutingReviews`), which answers an owner or developer and nobody else.
  Its buttons carry its own options ("Add the rule", "Remove the exclusion",
  "Leave routing as it is"), because approving changes routing before the
  decision is recorded. Row admission sends a row nobody owns to cluster
  owners only, so a developer is sent no update when one is decided: the
  section re-reads the routing reviews and the open review after deciding one.

  Progress-limit questions use ordinary feedback: **Keep working**, **Stop
  here**, or the person's own words in Ask. Work can earn three automatic
  continuation windows from new completed task operations, within its original
  overall limits. Numeric budget controls have been removed. Legacy budget
  requests can only be closed. A saved answer whose release failed remains
  recoverable after reload, without changing that answer or granting another
  window.

  Approvals open in place with Back to the list. Failure questions offer
  Retry and Abandon even when a historical row says `planReview`; their offered
  option values identify the failure contract. They do not imply a proposed
  repair or a permission grant.

  Typed computer permissions name the machine and exact directory read or
  command, working directory and time limit. **Allow once** is the default;
  remembering a scope is an explicit choice. Legacy broad requests remain
  **Allow for this work**. Saved permissions are nested under Approvals and can
  be revoked individually.

  An expired computer-access request keeps **Discuss in Ask** while its run
  still waits on that exact request. Guidance can resume the saved work to
  request fresh permission; it does not renew the expired grant. Approval
  and advisor actions remain unavailable on the expired request.

  **Discuss in Ask** reuses the request's conversation. Discussion messages and
  explicit **Ask another agent** investigations are read-only child work;
  neither decides the request. The composer remains editable during advice.
  **Send guidance** submits the human's draft only when the server says the
  waiting work can accept it. A recorded answer that did not resume offers
  **Retry continuing**, using the exact stored guidance, including after a
  reload via **View request** on the persisted guidance message. Retrying never substitutes a newer composer draft or grants access.


- **THE JOURNAL IS NOT LIVE AND SAYS SO; THE STEPS FEED BELONGS TO THE PAGE.**
  `v1:work:goal`, `run`, `step` and `approval` broadcast; `modelCall` and
  `observation` deliberately do not, on volume grounds (one row per model
  request, one per tool result). A `useLiveCollection` over either would render
  "Loading from the cluster" and then a list that silently never moved, which
  is worse than a plain read because the caption would claim wiring that is not
  there -- so the journal reads when asked, prints when it looked, and says
  what that costs. And the STEPS feed is retained by the run page rather than
  by the app root: a per-run timeline at the root would subscribe a window to
  every step of every run this person owns to draw one of them, which is the
  rule the Deployables app wrote down about deployment timelines.

  **`workStepsForOwnerRun` carries `@unbounded`, which excludes `sort`**, so
  the timeline is ordered by `seq` client-side. A timeline drawn in fold order
  reshuffles itself the moment any step updates -- exactly when somebody is
  watching it.

- **THE ROAD'S WEIGHT IS THE RAIL'S INK, AND THAT IS THE WHOLE MAP.** The
  beacon map (`BeaconMap.tsx`, over the pure `src/nexus/scene/`) says the same
  sentence as the step rail with the same marks: thin across the stretches that
  cost nothing, thick where the machine had to think. A person learns the
  vocabulary once and reads both drawings with it, which is why
  `kindCalledAModel` was moved into the leaf -- the rail, the road and the
  receipt are three surfaces reading one rule, and for a moment they disagreed
  about whether a `decision` step called a model.

  **The x axis is DEPENDENCY DEPTH, not `seq`.** Steps that can run at the same
  time share a column, which is a fact about `dependsOn` rather than a
  rendering convenience. A chain draws a straight road, which is the correct
  picture of a chain. Two densities get two devices: a FOLD is horizontal (a
  maximal stretch of finished columns, collapsed to one segment carrying its
  count) and a CLUSTER is vertical (one column with more parallel steps than
  the threshold). memql#4974 asks for that folding under the word "phases";
  there is no phase ROW in the spine, so it is applied to the structure that
  does exist.

  **What came out of it is the fifth lane, and it took a schema change to
  earn.** The portal's map hung artifacts and authored constructs off the task
  that made them, and this map could not: `producedByPlanId` and
  `sourcePlanId` both named `v1:planner:plan`, so nothing pointed a produced
  thing at a run and drawing one would have meant inventing a join -- the one
  thing a picture read as evidence must not do. memql#5053 re-pointed both at
  `v1:work:run`, and the `made` lane draws the artifact half.

  Four things about that lane are decisions rather than defaults. It is
  anchored to the BEACON and not to a step, because `producedByRunId` names
  the run and picking a step to hang it off -- the last one, the one that was
  running when the file appeared -- would be a guess drawn as a fact. It sits
  BELOW the approvals, because an approval is a demand and an artifact is a
  result, and burying a pending demand under a result would hide the one node
  on this map that is waiting on somebody. Its label is the one below-road
  label that does NOT hide until hover: a binding answers "which model ran
  step 7", which nobody scans for, while a produced file answers "what did
  this make", which is what a person opens the map to find out. And an
  ARCHIVED artifact is drawn faint rather than dropped, because a goal that
  produced something and had it archived is a different history from a goal
  that produced nothing.

  The node is a LABEL and not a door, which is a finding rather than a
  preference: opening a file belongs in Files, and the shell handoff would
  reach an intent handler that reads `place` and `folderId` and consumes
  anything else -- so wiring the click would open the Files window on whatever
  it was last showing and select nothing. That is a click that looks like it
  worked, and it wants a change to Files rather than one here.

  **`v1:authoring:bundle` is not drawn yet.** This paragraph used to say it
  could not be, because it carried no broadcast routing rule; it does --
  `component/node/routing.go` forwards every `v1:authoring:*` event
  (memql#4542). A live feed over it would move like the artifact half does,
  so drawing it is a client change nobody has made yet, not missing wiring.

  **No WebGL, and it is enforced rather than intended.** MemQL OS carries none
  by owner requirement; `test/deployables/map.test.tsx` is the shell-wide guard
  and it now names both maps, so an empty offender list is evidence about the
  tree rather than about the regex.

- **REWIND IS A MODE, AND IT IS NOT `replayRun`.** Rewind draws the goal at an
  earlier moment out of rows this browser already holds; Replay opens a NEW run
  served from the journal and costs money. A surface that used one word for
  both would have people spending by dragging a slider. The moments come from
  `events()`, which invents nothing -- a step that says it is done and never
  says when produces no tick -- so the scrubber's ticks are evidence.

  **A moment is addressable and it is NOT a URL.** memql#4975 asks for "a
  moment as a URL" and this shell has none to give: a window's state is not in
  the address bar, and the one module that touches `location`
  (`deployables/sources/connectReturn.ts`) exists to SCRUB an OAuth return out
  of it. The moment rides the shell's actual deep-link primitive instead --
  `openApp("nexus", { goalId, at })`.

- **AUTOMATIONS IS LIVE, AND THE LADDER IS A WORD.**
  `v1:authoring:construct` broadcasts, through the `v1:authoring:*` patterns in
  `component/node/routing.go` (memql#4542). A first cut looked for a rule NAMING
  the concept, found none, and printed a not-live caption beside "Look again" --
  the Fleet mistake this README's routing-rule rule exists to stop. The list and
  a learned procedure's page follow the construct and the ladder's policy row as
  live collections, so a procedure whose ladder moves on an agent node moves on
  screen. Construct is owner-tier, so the subscription delivers a person's own
  rows exactly as the read does. The arrival cue fires on a rung change, a
  status flip or a promotion arriving -- never on the counts and replay times a
  shadow comparison rewrites every time it runs.

  `reliability` is 0..1 and it is NOT a probability of success: it climbs on a
  matched-fingerprint success and decays on mismatch and on disuse. Printing
  "62%" invites a reader to treat it as odds, so the rung is a word and four
  ticks -- with **"not yet proven" kept distinct from "struggling"**, because a
  template nobody has run has earned nothing and one that has been run and kept
  missing has earned less than nothing.

- **THE ROLE MIRROR IS AN ABSENT FLOOR WITH AN ACCOUNT OF ITSELF.** memql#4976
  asks for `@requiresRank` on the constructs this app calls, mirrored by the
  manifest. Doing that honestly produces no app-level floor: every `v1:work:*`
  concept declares the composite owner tier, so a goal is yours and row
  admission decides which rows a read reaches on both the query and the
  subscription path -- a rank floor over "your own goals" would say a writer
  may not read their own work. The builtins gate in their handlers, because a
  builtin's annotation set carries no `@requiresRank`. The ONE floor in the app
  is on its Logs section, and that one IS a mirror: every read on the log store
  is admin-and-above in the Go handler. An absent control with nothing said
  about it reads as something nobody got round to.

- **A STEP HAS VERSIONS, AND THEY ARE DRAWN ON THE SPINE THAT ALREADY EXISTS**
  (epic memql#5414). Running a step again, making an earlier version current
  and branching from a step keep every version; the run's `head` says which is
  current. A step with more than one version carries a quiet stack of ticks
  beside its node -- the same ink-not-hue vocabulary as the thread -- and the
  step detail's version picker (`v1 v2 v3`, the current one marked) selects
  which version the facts, the verdict and the acts are about. The timeline is
  grouped by step KEY: an attempt is a version of a step, not a step of its own.
  The version history is `workStepVersions`, a builtin, because the standard
  reads collapse an append-only row to its newest version.

  **The acts follow the selection** (rule 12): nothing selected -> the run's own
  acts; a step selected on a finished run -> `Make current` (absent on the
  current version), `Branch from here`, `Run again`. While a re-run is in flight
  the step acts are absent and the bar says what is running. `Run again` and
  `Branch from here` open ONE composer (`kit/Dialog`): only the fields a person
  changes are sent, a deterministic step is asked only for its inputs, a session
  step's recorded prompt is prefilled, the floor says the consequence ("Runs as
  version 4. The step after it runs again. Anything they changed outside the
  run is done again."), and a refusal shows verbatim with
  the draft kept. Nexus no longer calls `forkRun`, which re-executes a run from
  its first step with different variables; `branchRun` serves the prefix by
  reference.

- **A VERDICT IS PRESSED ONLY AFTER THE SERVER HAS IT.** Like and Neutral save
  on click; Dislike first asks what was wrong on the AI Fluency framework's
  three axes ("The result", "The approach", "The behaviour"), and `Save` is
  ABSENT until one is chosen -- the engine refuses a dislike without an axis,
  and a control that could only be refused is not offered. A later verdict is a
  new row; the newest is the one shown. The answer validator's pre-filter
  verdict sits beside the person's, never above it, with "It disagrees with you"
  when the two differ; it is a line of evidence, not a second verdict control.

- **THE OVERVIEW'S REUSE RATIO IS A MEASUREMENT OR IT IS ABSENT.** "Reusable to
  goal-specific" counts constructs by their EFFECTIVE label (a person's override
  wins over the evidence); constructs the sweep has not labelled are their own
  "Not yet labelled" segment, and with nothing labelled the figure is absent
  (`Figure` semantics), never "0 to 0". The threshold in its explanation is read
  from `feedbackPolicyCurrent`, not written into the copy.

### What the browser found that the suite could not

The whole suite was green over every one of these, because jsdom lays nothing
out. They came out of a rendered pass in both modes, which is the acceptance
DESIGN.md asks for. Sub-project B's own pass is the second list, below A's.

- **A flex item's default `min-width: auto` refuses to shrink below its
  content.** A goal statement is a SENTENCE rather than a name, so it pushed
  `.os-row` to 856px inside a 664px column and the list scrolled sideways --
  `white-space: nowrap` on the text inside does nothing, because the item
  around it is what will not give. It is scoped rather than added to
  `.os-row-name` in the kit: every other list in this shell names a thing, and
  letting those start truncating would change eight apps to fix one.
- **The hairline was invisible, so there was no thread.** At `--os-rail` (ink
  at 14%) a 1px line does not render against the dark ground, and the spine
  appeared only where a reasoning step drew it in ink -- four unrelated marks
  rather than one thread thickening.
- **An empty aside reserved half the window** on both Goals and Approvals to
  say what a clickable row already says (rule 9). It is absent when there is
  nothing in it, which is the shape Bin already had.
- **A button centres its own text**, so a goal statement long enough to wrap
  drew its second line centred inside a left-aligned paragraph.
- **The context outlived the identifier.** `flex: 1 1 auto` on the run row's
  "what it is for" line and a shrinkable name meant the NAME lost first, so a
  narrow column drew "re..." beside the whole of the goal it belongs to.

The map's pass (sub-project B, epic memql#4785) found twelve more, and four of
them were rules rather than pixels -- which is what a drawing costs. The last
three came from the EMPTY half of the pass, which is the half that is easy to
skip and the half where copy goes wrong.

- **`min-height: 100%` carried the acts off the bottom of the window.** A goal
  view is a map, a band, a rail and a receipt, so the page grew and the action
  bar went with it: the acts sat below a forty-seven-step rail, which is the
  same as not having them. The page is the window's height with a scrolling
  BODY and the bar as its floor, exactly as the run page already was.
- **FITTING ONCE FITS THE EMPTY WORLD.** The rule was "frame the layout on the
  first render that can measure, then never again", which protects somebody who
  put the map where they wanted it. On a live feed that first render has no rows
  yet -- so the map framed three nodes at maximum zoom and held that view while
  a road, a fan-out and a beacon grew off the right edge. It now follows the
  layout's extent UNTIL THE FIRST GESTURE and stops dead after it: until
  somebody steers, there is nobody to be rude to.
- **"Never zoom in past 1" is right for a dense map and wrong for a sparse
  one.** The Deployables map has boxes and blowing them up reads as a diagram of
  nothing; a goal's world is a thin road with four stops, and at 1 it drew as a
  small band in the middle of a wide canvas with nothing around it. `fitTo`
  takes a per-map ceiling now, defaulted to the old behaviour.
- **A tall canvas is wrong for a wide, flat subject.** At the Deployables
  clamp, nearly half the canvas was empty above and below the road -- which
  reads as a picture that failed to load rather than as a road with room.
- **An invented class gets the browser's own bullets.** `.os-list` does not
  exist in this stylesheet, so the automations catalog drew a `<ul>` with the
  UA's discs and indent. No other list in the shell has them; every one either
  goes through `LiveList` or brings its own reset, and a plain read has to bring
  its own.
- **The beacon's label was the page title, said twice and truncated.** The goal
  statement under the ring was the same sentence as the `<h3>` four lines above
  it, elided. Cut; the count stays, and the beacon's `<title>` still carries the
  statement for a reader who cannot see which page they are on.
- **A count drawn outside a capsule leaves an empty capsule.** The fold's
  "6 done" was rendered as a node label above the pill, like every other node's
  -- so the road carried a blank lozenge with a number floating over it, which
  reads as a gap. It sits inside.
- **A rewound page showed two moments at once.** The map was drawn `at` the
  scrub position and the RAIL beneath it was live, so the map said three steps
  had landed while the list under it said eleven. Both narrowings now come from
  the same two functions in `scene/`. In the same pass: the map's caption
  printed a raw RFC3339 stamp directly above a scrubber printing the same
  instant in a person's format, and a step that had not started yet still drew
  the model that ran it -- a binding is recorded at dispatch, so a rewind has to
  drop it.
- **A goal parked on a person offered no way to answer it.** The bar drew the
  pause and said "replay and fork wait until the run finishes", which is true
  and beside the point: the run does not move until somebody decides the
  approval. `Answer it` is the primary act while it is parked, and the detail
  carries the classifier's own reason.
- **The goal that needed a person was sorted LAST.** Newest-first put a goal
  parked on somebody under two that wanted nothing, which was visible the first
  time this rendered with three rows in it. Live work is its own band above the
  rest, and the sort control orders inside each band -- so it still does what it
  says and a goal never jumps the queue for being new. The view's key carries
  the live SET rather than the runs, so `running` -> `waiting` re-baselines
  nothing and the arrival cue stays off a heartbeat.
- **`Rewind` was offered on a goal with nothing to scrub.** A goal with no runs
  still dates its own creation, so a `count > 0` guard put the act on a picture
  it would redraw unchanged. Rule 12 says an illegal act is absent, and "does
  nothing" is illegal: the guard is `> 1`.
- **The action bar told somebody to select from an empty list.** "Select an
  automation to arm or retire it", under nothing. An absent control needs an
  account of itself; an instruction for a list that does not exist is worse than
  silence.

## Concepts, the twelfth app (epic memql#5009, memql#5010)

`src/apps/concepts/` is the concept-AGNOSTIC surface: every kind of thing
this cluster declares, what each one declares, and the rows it holds. It is
the one place a person reaches a concept nobody built a screen for, which is
why the VS Code extension's row handoff lands here -- the portal answered
`/concepts/:id` and nothing did after the retirement.

Four things about it are new rules rather than repetitions.

- **THE DECLARED-AGAINST-OBSERVED JOIN IS THE FEATURE, and both directions
  of it are defects with no other symptom.** A field list alone is the DSL
  file read back, and an author can already read the DSL file. A **declared
  field nothing writes** reads exactly like one whose value happens to be
  empty, so a mutation that quietly stopped setting it looks like data that
  is merely absent; an **undeclared key** is invisible to the DSL and to
  every shaped read, because a shape can only project declared fields.
  Every observed claim is SCOPED to its sample -- `presentIn` is a count and
  the sentence names how many rows it rests on -- because a field missing
  from 200 loaded rows is evidence and not proof. The declared half comes
  from `concept.fields` rather than from a JSON Schema riding on a row, and
  **empty `fields` is a real answer that is not "no fields"**: it means this
  server publishes no shape, so it has its own state instead of collapsing
  into an empty list.

- **CONCEPT ROW ARRIVALS USE AN EXPLICIT CHANGE BAND.** Concept browsing uses
  ten newest-first rows and retains loaded pages for the session. Search covers
  registered public text/enum fields through the ordinary authorized engine
  query plan; secret fields are excluded. Its cursor binds the concept, search
  and field selection. Events do not insert rows into the inspected page:
  changes appear in a band and Reload refreshes the retained page window.
  Id-only events are reread through the authorized by-id path before counting,
  so the band never claims a new row the person cannot read. A disconnected
  walk retains inspected rows and says it is reconnecting; it cannot claim an
  unread concept is empty or a partial sample is exhaustive.

- **A CONCEPT WITH NO `@displayCard` GETS ITS ID, NOT A GUESS.** The
  tempting fallback -- `name`, then `title`, then `label` -- is a guess that
  renders as a fact: a row whose `name` field holds something that is not
  its name appears under a heading that is simply wrong, with nothing saying
  it was inferred. An id is always true. The hint is honoured and the
  RENDERING is the OS's own: `sdk/ts-viewkit` renders HTML strings for the
  VS Code webviews, and pulling in a package to read four field names would
  be a dependency bought for a lookup.

- **AN EMPTY ROW WINDOW SAYS "NOT READABLE BY THIS ACCOUNT".** Row admission
  decides what reaches this browser, so an empty answer means "none that you
  may read". "This concept is empty" would be the window inventing a fact
  about the cluster.

### Arriving with a concept named in the address

MemQL OS has no router -- a window carries an app and a section, not a path
-- so the equivalent of the portal's `/concepts/:id` is `?concept=<id>`,
read once at module scope in `main.tsx`, scrubbed from the address bar with
`replaceState`, and turned into an open intent by a dispatcher in this app's
tree. That is the GitHub-connect return's shape line for line
(`apps/deployables/sources/connectReturn.ts`), including where each half
lives: the capture is strictly earlier than `AuthProvider`'s own read of the
query string, and each reader removes only its own parameters.

An EMPTY value is not a request -- honouring it would open the app on its
list and make a broken link indistinguishable from a working one. And a
person whose role does not admit the app opens nothing: `openApp` refuses an
app the actor cannot see, so a link is not a way past the launcher's gate.

## Cluster, the thirteenth app (memql#5011)

`src/apps/cluster/` is what this cluster is made of and how it is going:
**Readiness**, **Modules**, **Mesh**, **Data origins**, **Agents** and the
**Audit trail**. Read-only inspection, no preferences.

**Settings is what you SET; this is what the cluster IS.** That is the split
against Settings' own Cluster section, which holds policy and this session's
diagnostics. Two surfaces may share a name where they are the same subject
at two scopes -- the precedent is the Logs app and the Logs section every
other app carries.

- **THE SECTION FLOORS ARE MIRRORS OF ENGINE GATES, ONE BY ONE, and two of
  them correct the issue that asked for this app.** Modules is
  `{ any: ["owner", "admin"] }` and **not** `{ min: "admin" }`:
  `AuthorizeModuleRead` is `auth.AtLeastAdmin`, which is
  `roleHasCapability(role, "create", "principal")`, and `rbac_model.go`
  withholds that from developer. Under the one ladder developer ranks 300,
  ABOVE admin's 200, so the floor form would admit exactly the role the
  engine refuses -- the second genuinely non-monotonic gate in the shell
  after Settings -> Integrations. Data origins and the Audit trail are
  `{ min: "owner" }`, matching `actor.isClusterOwner==true` on
  `syncStatesAll` and `recentAuditEvents`.

- **THE AUDIT TRAIL'S OWNER FLOOR IS THE ONLY THING THAT CAN STOP THAT
  SURFACE LYING.** Row admission returns ZERO ROWS, NOT AN ERROR, so a
  non-owner reaching `recentAuditEvents` gets `[]` with no refusal anywhere
  in the reply -- and an empty list says "nothing happened" to precisely the
  person who is not allowed to check whether anything did. There is no
  client-side repair: whatever the surface renders, it is guessing which of
  the two states it is in. The floor is the whole mechanism, so it must not
  be relaxed to the app's own `{ min: "admin" }` for symmetry. The portal
  shipped this list with no client-side gate at all.

- **THE AGENTS FLOOR IS EDITORIAL AND SAYS SO.** `v1:agents:agent` declares
  NO row-authz tier, so `activeAgents` / `allAgents` / `agentById` return
  every agent in the cluster -- `systemPrompt` and `providerConfig` included
  -- to any authenticated caller. This app does not widen that, and its
  floor is presentation over an ungated read rather than a mirror of a gate;
  what it buys is that a generic operator surface does not make the standing
  undeclared-tier long tail trivially DISCOVERABLE as well as reachable,
  which are not the same fact. `agentAuthorization` is the opposite case:
  `@rowAuthz(owner="userId")` means that list is the caller's own grants and
  nobody else's, **even for an owner**, and the section says so -- a
  cluster-wide heading over a self-scoped list is a claim it cannot support.

- **A CONCEPT FIELD IS NOT A READABLE FIELD, and this app hit it twice.**
  `agentAuthorization.action` and `agent.lineage` are both declared on their
  concepts and projected by NO shape these queries bind, so no client read
  can return them. They are absent from the surface rather than rendered
  blank; adding either is a DSL change that fans out to the SDK-gen gates.

- **FIRST RUN IS A PLACE, NOT A GATE.** The portal blocked its console until
  inference and a passkey were acknowledged, and that gate was client-side
  only, latched per session, and skippable in one mode -- it enforced
  nothing. It was a signpost wearing a gate's clothes. Readiness keeps the
  two facts it surfaced (`inferenceStatus`, `passkeysForSelf`), states each
  with where to fix it, and blocks nothing. The trade-off is real and is
  recorded rather than hidden: a brand-new owner who never opens this app is
  not told. The OS's position is that a first-run question which ambushes
  somebody mid-task is one they dismiss, and a dismissed question needs
  somewhere to be remembered.

- **THE MODULE ENV SURFACE NEVER SHOWS A SECRET'S VALUE**, and the pack
  switch is not a live toggle. `ModuleEnvVar.value` is empty for a secret by
  engine contract and there is no reveal call; `setPackEnabled`'s
  `restartRequired` is ALWAYS true in v1, because a flip changes what each
  node reads at its NEXT BOOT rather than what a running node has loaded.
  An `integration` or `node-type` gets a sentence explaining why there is no
  switch instead of a disabled one (rule 12).

### Temporary invitation polling

Cluster > Runtime > System automations exposes invitation polling only for a
loaded automation whose graph names `builtin reviewsPollDueRequests`. An older
bundle calling the direct dispatcher does not show controls that it cannot honor.
This is a narrow operator control in the automation detail; the existing
technical facts remain below it, with cancellation fixed at the pane's bottom.

`reviewsPollingStatus` checks cluster-operator authority before reading and
returns `mayManage`; the form appears only after an authorized answer. The
normal full-scan interval is 15 minutes. A test accepts 1–14 whole minutes and
a duration of 1–1,440 whole minutes; 300 minutes is a suggested initial value,
not a minimum. Cancel test restores 15-minute polling. A scan already admitted
may finish. The one-minute scheduler heartbeat reads the durable gate; it is
not a full scan each minute when normal polling is in force.

Expiry is a server decision and survives browser closure and service restart.
The browser refreshes read-only status through `AutoRefresh`, never writes on
a timer, and uses the server's clock and effective interval even when its own
clock differs. Reads and writes are fenced against stale connection replies;
failed or uncertain writes reread status without automatically repeating the
write. The operator's draft survives ordinary refreshes. This cadence covers
all stores scanned by that automation, separate from a store moderator's
whole-day invitation eligibility delay.

Behavior regressions are in `test/cluster/reviewPolling.test.tsx`; fixture-only
browser scenes and actions are documented in `qa/README.md`.

### Storage warning

Owners see a compact capacity warning above the dock when the instance's
existing database monitor reports a data or recovery-log volume above 80%.
Review storage opens Readiness, where the report gives usage and its measurement
time. The owner-only stream read checks the monitor's current database identity;
missing or stale readings are unavailable. A last-known warning survives a read
failure and clears only on a fresh complete report. The shared feed polls once
per minute while visible and connected, stops on role change, and never writes
another health record. The browser QA views `storage-warning`, `storage-healthy`,
`storage-missing`, `storage-stale` and `storage-loading` exercise the states.

### Releases

Cluster → Releases is the owner's review history. It shows immutable component
versions, source commits, verification evidence and exact publication destinations.
Approval rechecks the whole candidate; publication is a separate action on one
artifact and destination. An interrupted publication remains unresolved until the
native adapter reconciles it. A completed record proves verified readback at that
time, not continued remote availability. The screen never retries writes on its own.

The candidate journal is SQL authority, not a broadcast graph collection. Visible
pages read it serially every twenty seconds and on reconnect. Failed reads preserve
context and remove state-changing actions until a fresh read succeeds. Configuration
and artifact storage failures do not hide durable candidate/publication history.
Navigation carries the owner-only `app:cluster/releases` resource; native owner and
candidate ownership gates remain authoritative.

Cut release uses the matching live run when the directory owns it. Otherwise,
each new journal observation refreshes its exact run read without adding a second
poll timer. The read also binds the work-run identity once assigned, so the early
queued snapshot cannot contradict the later build. Source, tag, pipeline and work
identity checks still reject a different execution. Progress preserves the selected
step and focus and never submits a build, retry or publication.

Preparation accepts either a configured assembly plan or an opt-in release profile.
Profiles bind their current configuration identity and completed source runs; the
installed recipe resolves artifact names and versions before the owner reviews the
candidate. Either listing can fail without hiding the other. Destinations are read
from the selected candidate's native binding, including profiles whose source
differs from a retained legacy assembly.

Approval, draft creation, artifact publication and release promotion remain separate
explicit actions. Once every publication and file promotion is verified, “Add to
release catalog” records the signed publication evidence after confirmation. Its
completion comes from a fresh candidate read, including recovery from a lost reply.
Unavailable catalog metadata does not hide candidate history or imply an absent
record. Installation is a separate choice; publication alone does not update it.
A sealed release does not re-resolve current publication targets when reopened
after an engine upgrade. Its installation handoff carries the exact candidate,
catalog digest and display label through the Cluster app intent; receiving native
authority remains mandatory.

Repository change requests support GitHub's explicit owner-push policy. A prepared
branch has an exact diff link and a separate confirmation before `main` moves.
The UI offers this only with fresh own-source authority and a fresh saved proposal.
The server independently checks ownership, policy, revocation and the exact commit.
Installation proposals use the same separate confirmation when operator configuration
selects `landingMode: "owner_push"`. A landed pin becomes a reviewed installation
choice; it does not apply a plan. Reconnecting and status refreshes never land changes.

### Memory search

Cluster > Settings > **Memory search** (`src/apps/cluster/memorysearch/`; design
record `docs/superpowers/specs/2026-11-23-memory-search-model-switch-design.md`,
section 8; operator's guide `docs/public/operate/memory-search.md`) is where an
owner sees which model memory search uses, whose machines
index it, how many items the index holds and what waits, and changes it. Settings
links to it with a row showing the model in use. Fleet's model board keeps the
bound model locked and says where to change it, to whoever can open Memory
search; anybody else reads that a cluster owner can change it, since a page they
cannot open is no answer to where (`memorySearchWhere`, `memorySearchChooses`
and `memorySearchKeeps`, `src/apps/fleet/machines/modelSetup.ts`, say it for the
board's caption, its refusal, the Models page's help and the Routes job board's
Search and memory job).

- **THE PART IS THE GATE, AND ONLY AN OWNER ACTS.** The section and the link
  row require `app:cluster/memorysearch`, seeded on the owner alone, which the
  engine's builtin path checks before any of the six `memorySearch*` builtins
  runs; a person without it reads nothing and is offered nothing. Every act is
  also an active cluster owner's, whatever was granted: the status's `mayAct`
  says from the reader's side whether they may act, and the page draws no act
  where it is false, so somebody granted the part sees the page and its state
  and acts on nothing. The Start page does not offer the section: it is a page
  of Settings.
- **POLLED, NEVER SUBSCRIBED.** The status is a row the engine computes per call
  and the index job's run rows have no graph routing rule, so the page reads it
  every 5 s while a switch runs and every 30 s otherwise, only while visible and
  connected (`useReleaseRead`). Every act answers the status after it, shown at
  once; a refusal is the engine's sentence beside the act, and the status is read
  again. No act is repeated.
- **EVERY CHANGE ASKS FIRST**, in place (`InPlaceAsk`), saying what happens: the
  whole index rebuilt in the background on your machines and the ones lent to
  you (which receive everyone's memory text too), or on the cluster's vendor
  account with the estimated item count, search keeping the current model
  until the rebuild finishes, and the current index kept for 30 days. While a
  switch runs before its flip, no other model and no Switch back is offered (one
  switch at a time); its progress shows the items done, clamped to the ESTIMATED
  total (the index plus its backlog), with Cancel. A switch held for failed or
  unrebuildable items offers Switch anyway and Cancel.
- **WHAT THE PAGE TAKES AWAY DOES NOT TAKE FOCUS WITH IT.** A question that
  closes, an act that succeeds or a read that moves the section removes the
  control that had focus; focus then goes to the model the choices hold checked
  (as Fleet's board does after Clear), else the first that can be chosen, else
  the Change model section itself, and never to an act such as Cancel. Only
  focus that was still in the page is given back: focus the reader took to
  another window is not pulled into this one when a read swaps a section.
- **SWITCH BACK NAMES THE MODEL THE BINDING REPLACED** (`previousRef`), never a
  cancelled switch's partial index, which `retained` also lists; it is offered only
  while that model can be chosen.
- **THE TAKE-OVER IS OFFERED ONLY WHERE IT CHANGES SOMETHING**: when the status's
  `takeOver` says choosing the model in use again would make you its indexer,
  as "Index on my machines", during a switch too (search and new items embed as
  the binding's indexer until the flip); and when a running switch's own
  `takeOver` says choosing its target again would make you the RUN's indexer,
  as "Re-index on my machines" on the Switching row, held with Cancel. A wait is
  said from the reader's side: "your machines", or the indexer's by name -- the
  binding's for the backlog, the run's for a switch, which need not be the same
  person.
- QA views: `memory-search*` (`qa/README.md`). Tests:
  `test/cluster/memorySearch.test.tsx`.

### Mesh (epic memql#5338)

`src/apps/cluster/mesh/` answers the question an operator arrives with -- is
any node deaf to the cluster's broadcast events, and which -- from the `mesh`
report every node writes on its own `v1:cluster:node` row once a minute
(operator doc: `docs/public/operate/mesh-event-delivery.md`). A band counts the
states, one sentence names the nodes that need a look (each name opens its
node), and the list groups the running nodes by type. A node's page holds its
counts and its links, laid out as the streams it opened and the streams opened
to it.

- **MESH HAS NO FLOOR OF ITS OWN.** `v1:cluster:node` declares no row tier, so
  every signed-in user can already read these rows; a section floor would be
  editorial, not a mirror of a gate. It inherits the app's.
- **EVERY VERDICT IS JUDGED AGAINST THE REPORT, NOT THE BROWSER.** "Quiet" is
  five minutes with nothing heard before the node's OWN report (`lastSeen`),
  and "Starting" is three minutes of uptime at that report. Against the
  browser's clock an old report of a busy node would read as quiet.
- **NOT REPORTED IS NOT ZERO.** A row with no `mesh` object -- an older
  release, or a node before its first heartbeat -- draws every figure as the
  kit's absent dash and says "Row last written", never "Report written". A
  zero would say "looked, and heard nothing", which is what a deaf node says.
  Identity reads "Sends only", and its page is "What it sends".
- **A HEARTBEAT IS NOT NEWS.** `meshFingerprint` is the verdict, the health and
  the set of links. Every counter moves on every report, forever; naming one
  would ring the arrival cue once a minute per node.
- **THE SEED COLLAPSES HISTORY; THE FOLD KEYS BY THE PAYLOAD'S OWN `id`.** The
  row is append-only, so the seed keeps the newest version per id. The spec
  passes no `rowId`: the fold keys an event by its payload's bare `id` whatever
  a spec says, and a custom key that disagreed would put every live update
  beside the row it updates rather than on it.
- **NO DRAWING OF THE WHOLE MESH.** The bffs link to nearly everything, so a
  graph of every link at sixteen replicas is a hairball that hides the one node
  worth finding. A node's OWN links are drawn on its page, where there are few
  enough to read, and a peer linked both ways sits in both columns because two
  streams exist.

## Update discovery

MemQL OS does not display unseen-update dots or guide users through navigation
with change markers. Update and setup controls live in their normal app sections.
The shell neither subscribes to attention receipts nor writes acknowledgments.
Historical receipt rows and the existing DSL/SDK contracts remain available for
stored-data and client compatibility; the OS no longer consumes them.

### GitHub Sources

A repository source identifies a verified GitHub account, its organization or
personal account, and a repository. Saved access bindings allow multiple GitHub
identities and installations to coexist and be reused across repositories.
Selection never infers the first or latest credential.

Add a deployable offers saved repository paths or Add source. New source setup
asks one question per screen: GitHub account, organization (or personal account),
then repository, each confirmed by Continue. Together those choices describe the
source. Settings owns adding accounts and organization access. The wizard selects only saved
accounts and organizations; an accent text action takes people to Settings to add
or manage them. With no configured account and organization, the repository method
shows an amber marker and opens Settings. ZIP and CI remain usable. Back preserves
drafts; changing an identity clears organization and repository choices, and changing
an organization clears the repository. Configuration follows with branch, name,
deployment mode and the separate MemQL owning account.

Analyze registers the repository
and starts its analysis. A saved repository is silently reused only with the same
GitHub binding and MemQL ownership; its history never impersonates a different
selected identity. Progress marks the visible step, not merely prefilled values.

**Pipelines → Repositories is the single configured repository catalog.** Each row projects the
GitHub identity, organization or personal target, repository and tracked branch
from the saved package and its verified access records. The MemQL owning account
is separate attribution. There are no duplicate repository or account catalogs,
and Pipelines Settings links here without duplicating the credential roster. Opening a
source exposes its access, repository settings, deployables and history. Missing
personal metadata is labelled unknown; the repository URL cannot establish the
GitHub identity that authorized it.

Repository setup uses Pipelines’ Add repository wizard. Deployables retains
deployed app management and contextual repository links. Remove
source hides that configured package from the catalog and saved choices; it
preserves the package ID, automatic updates, deployment history, running sites,
shared credential and installation binding. Adding the same active configuration
again restores or reuses that record atomically. Identity, installation binding,
MemQL owner/account, repository and ref participate in reuse, so another identity
or account never silently inherits its history. Archive and restore remain
separate lifecycle actions. An installation binding without a configured
repository never creates a Sources row.

Existing repositories retain their original installation relationship and
revalidate live access on fetch. Disconnect GitHub is a separate identity-wide
operation: it revokes that identity's authorization and affects future fetches
for every repository using it. Removing a source does not disconnect GitHub;
neither operation uninstalls the shared GitHub App.

Connect adds another identity. Reconnect explicitly names a stored credential
and refuses a different numeric GitHub identity. OAuth uses PKCE and single-use
shared state bound to the initiating live MemQL session. The installation setup
return is neutral; protected Connect establishes the personal authorization.
Per-identity database locks serialize callback upsert, refresh and disconnect
across replicas, with uncached credential reads inside that boundary.

The backend verifies owner, credential, installation and repository access on
list, probe and create. Browser-provided provider claims cannot mint bindings.
Source and credential changes, viewer changes and unmount invalidate pending
reads and draft selections. Source creation and repository registration prevent
duplicate submission; late responses cannot deploy a replacement flow. GitHub
setup, refused access and pending organization approval stay visible in Add
source. New connections do not offer pasted tokens; existing stored credentials
remain manageable.

### Branch deployment policy

Repository sources use the existing backend `autoDeploy` policy. Creation
and deployable details offer Manual and Automatic. Existing missing/false
values remain Manual; existing true values remain Automatic. Policy is
source-wide, applying to every app built from that source.

Both modes detect versions using the verified webhook and ten-minute poll.
Webhook revisions match the tracked branch/tag; a webhook without enough
information to resolve the default branch waits for the poll. The poll
updates only the source whose head it resolved. Automatic reconciles pending
updates even when detection did not change, so changing Manual to Automatic
includes a waiting revision on the next check. Explicit policy changes start
a new automatic-attempt epoch, permitting a previously stopped revision to
run while deduplicating webhook/poll attempts within that epoch.

Automatic keeps the existing build-plan confirmation gate: new apps, changed
commands or other plan changes still require review. Switching to Manual
stops automatic work at safe boundaries before staging/rolling/publishing.
Work already across that boundary finishes to avoid a partially rolled
cluster. Detection continues, and the serving version stays available.

Manual pending versions can be inspected through **Available version** in the
deployable's Versions area or the source page, including sources that have not
deployed yet. Inspecting a version neither deploys nor removes the available update.

### Storefront connections and testing

The composition map's Store entry owns Testing (`previewBinding`) and
Production (`binding`). Both selectors use the user's shared Shopify
connections and may name any authorized store, including the same sandbox.
Changing one binding never clears or changes the other. Storefronts show no
candidate selection, preview grants, store checks or promotion action; a design
update reaches both URLs. Candidate previews remain available for other kinds.

Ask text, dictation, live voice and cluster setup: [Ask conversations and voice](../../docs/public/operate/ask-and-voice.md).


### Ask navigation destinations

The app manifest owns agent navigation as well as window chrome. App and section
IDs must be stable. Declare record destinations in `records` with the owning
section, an intent ID field, the authorized named list query, and display-label
fields. Implement that intent in the app through the same selection state a
person uses. Do not automate DOM selectors, manufacture clicks, or repeat a
server mutation from a browser execution event. Unsupported record destinations
must be reported honestly instead of opening an unrelated page.

The engine catalog is generated from `OS_REGISTRY`. After changing destinations,
run `MEMQL_UPDATE_NAVIGATION=1 npm test -- test/ask/navigationContract.test.ts`
from `clients/os`; normal tests refuse a stale catalog. Server and browser both
check current access. Include an app test that proves its intent reaches the
actual detail page, including arrival while a different tab is selected.

A navigation event holds a quiet window/tab glow long enough to be seen. Only
an explicitly bound action control receives a control cue; reads and unrelated
tool completions must not move focus or erase a navigation cue. No fake cursor.
