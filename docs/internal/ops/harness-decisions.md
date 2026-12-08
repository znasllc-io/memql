---
title: Harness decision map
audience: internal
status: stable
area: ops
sinceVersion: 0.30.9
owner: znas
description: Maintainer map of Apps delegation, evidence reuse, waiting and context recovery decisions.
---

# Harness decision map

This is a maintained implementation reference for agents and developers changing
the harness. Follow the [required documentation rule](../../../CLAUDE.md#harness-changes-document-decisions-and-paths-required)
and update this map when a covered path changes. User-facing behavior belongs in
[work context and recovery](../../public/ai/work-context-and-recovery.md).
These paths are shared across goals and projects; repository names, user-specific
paths and one task's acceptance criteria must not become routing rules.

## Work history across installed deployables

Work is kept apart by **destination**: MemQL OS, and each installed web
deployable, separately for what it serves and for its sandbox. A person signed
in to a deployable reads and writes only the Work started there. Work started
in MemQL OS stays in MemQL OS, and every row stored before destinations
existed is MemQL OS's. A destination narrows what a person reads and never
widens it: owner, account, stage and capability checks still apply inside one.

A destination is one string. Empty is MemQL OS. `site:<siteId>:production` is
what a deployable serves and `site:<siteId>:sandbox` is its sandbox
(`siteWorkScope`, `component/identity/work_scope.go`). The site id does not
change when a deployable is renamed, given another domain or promoted, so a
promotion keeps each destination's history. Shared TimescaleDB storage keeps
its existing time partitions; nothing is partitioned by destination.

**Status, 2026-12-08: running on one cloud installation since engine 0.35.0,
and checked there read-only.** Issuing a deployable's session is behind
`MEMQL_IDENTITY_DEPLOYABLE_WORK_ENABLED` (default false). That installation
turned it on at 02:17Z on 2026-12-08. A browser then signed in at one
deployable's production and sandbox addresses, and each page connected. The
connection rule admits only that destination's own session at those
addresses. No log or audit line names a session's destination, so this was
shown by behaviour alone. Both destinations showed no Work. The person's MemQL
OS goals, none of them stamped, stayed in MemQL OS. The check also found the
run feed defect fixed under
[A deployable's run feed reads its own destination](#a-deployables-run-feed-reads-its-own-destination).
Not yet observed:

- Work written in one deployable destination and read from another. The
  deployable had none.
- How a browser reads a malformed address. This is still reasoned from the
  code and the standards.

The operator's page is
[Work in a deployable](../../public/operate/deployables.md#work-in-a-deployable).

### Rows: the stamp and the two gates

**Eleven kinds are kept by destination** (`workScopedConcepts`,
`component/memql/work_scope.go`): goal, run, step, model call, approval and
observation, the Ask conversation, the two calendar event kinds, conversation
evidence and the work acknowledgement. A kind that is not on the list has no
destination. That is a decision for each one, and the ones not yet decided are
listed under [limitations](#known-limitations-and-open-decisions).

**The engine stamps the first version, and no later write moves a row**
(`stampWorkScope`, asked in `executeWrite`). The stamp is the destination of
the actor on the context. A caller that supplies another value is refused, and
so is any write to a stored row from another destination, internal origin and
the operator credential included ("work is unavailable in this scope"). No
stamp means MemQL OS and is never read as "any".

**A child is created in its parent's destination** (`validateWorkParents`):
one point read of the parent on a create or a change of parent. MemQL OS still
accepts a parent that does not exist, as it did before destinations. A
deployable's child needs a stored parent in the same destination.

**Every read is cut twice.** In SQL, before keyset pagination and the limit
(`workScopeScan`; a filter bound to no kind gets the same condition by kind),
and at the row gate (`workScopeAdmitsRow`, the first statement of
`rowAuthzAdmitsMode`), which reads, writes, a builtin's source rows and
subscriptions all pass. SQL alone would trust every hand-written reader. The
gate alone returns short pages that read as the end of a list. The plan-cache
and result-cache keys carry the destination, and a hand-written reader asks
`WorkScopeForConcept`. No actor and no origin is exempt.

The personal work directory and the OS browse queries check the current goal
and run before paging. A worker that picks a run up without the session
resolves the destination from the latest stored run and its owner before it
reloads the journal. Only the scheduled recovery and retention principals
visit more than one destination. A standing pipeline investigation rechecks
the owner's consent in the destination that recorded it before it opens work
there.

Tests: `TestWorkScopeSeparatesOneOwnersConversationHistory` and
`TestWorkScopeChecksChangedWorkParents`
([database](../../../component/memql/work_scope_db_test.go)),
`TestDeployableHistoryAcrossMemQLOSAndADeployable`
([database](../../../integrations/work/deployable_history_db_test.go)),
`TestStageInvestigationStandingScope`,
`TestASubscribersDestinationIsItsStreamsOwn`,
`TestTheTriggerGateInstallsTheWindowsOwnActor`.

### Sign-in: which destination a session is for

**The destination comes from the address the authorization code is sent to**
(`identity.WorkScopeForCallback`), and the site catalog says who answers at an
address. Identity declares the catalog it needs (`identity.WorkSiteCatalog`)
and `app/work_sites.go` adapts the edge's reads to it, because importing
`component/edge` closed an import cycle with the edge's tests and crossed a
module boundary (`component/identity` does not require the root module). A
node with no catalog refuses (`ErrNoWorkSiteCatalog`). It never answers the
empty destination, because the empty destination is MemQL OS. Two answers are
kept apart everywhere: a refusal (`ErrWorkHost`: `invalid_grant` at the code
exchange, `unauthorized_client` for the device grant, with a WARN line naming
the client and the address) and a catalog that did not answer (503, try
again). Tests: `TestWorkSitesResolveADeployableThroughTheCatalog`,
`TestWorkSitesOnANodeWithNoEngineRefuseTheSignIn`,
`TestWorkIsRefusedWhenTheCatalogCannotBeRead`.

**A client may declare the one deployable it signs in to**: `"site":
"<label>"` on its entry in `MEMQL_IDENTITY_REGISTERED_CLIENTS` or the extras,
checked at load (one address label; two different values for one client refuse
boot). Such a client is placed by `identity.WorkScopeOfSite`, and its order is
the rule:

1. the deployable must be installed at exactly `<label>.<domain>`;
2. where the catalog knows the callback's host (the deployable's own name, its
   sandbox name, a live custom domain), the catalog decides, and it must be
   the same deployable;
3. only a name the catalog gives to nobody can be the product's own front
   address, and only when it is one of the client's registered https
   callbacks, a sibling label under the installation's domain and not a
   sandbox-form name.

Every exit is that deployable's destination or a refusal: a declared client is
never handed a MemQL OS session, by a callback, a refresh or the device grant.
The engine names no product. This replaced a client id and a hostname compiled
into the resolver, a rule that existed for one product and for nobody else. A
product's own server asks the same function about a request that arrived at
it. Tests: `TestABoundClientSignsInOnlyToItsOwnDeployable`,
`TestAProductsServerPlacesARequestOnItsOwnDeployable`,
`TestAProductNameIsNotSpecialToTheEngine`,
`TestAClientDeclaresTheDeployableItSignsInTo`,
`TestAClientInBothListsKeepsItsDeployable`.

**Every other client is placed by the address alone, whoever the client is**:
one the configuration lists, one the engine ships, one that registered itself.
The empty destination is given only where the address is known to be a native
client's (a scheme of its own, a loopback name, an IP address), MemQL OS's own
callback, an account door's, a site the platform ships, or a name outside the
installation that the catalog gives to nobody. Refused: an address this server
cannot read, a web address with no host, a name under the installation's
domain that is nobody's, and an address where a deployable answers, unless the
configuration lists the client with exactly that callback, in which case the
destination is the deployable's.

- Trigger: the review of this change found the function answered MemQL OS for
  every client the configuration does not list, before it looked at the
  address. Registration asks for no sign-in, so a page a deployable serves
  could register a client, take the code at its own address and hold a MemQL
  OS session, with deployable Work on or off. It was reachable where
  `MEMQL_IDENTITY_OAUTH_DCR_ENABLED` is true (default false; the local
  cluster seeds it on).
- Alternative not built: give such a client the deployable's destination. Its
  session would end at its first refresh (the refresh rule below), and which
  pages are given sessions would stop being the operator's decision.
- Registration is unchanged and still accepts such a callback. It is dead at
  the exchange, the one place every sign-in passes.
- "Could not tell" is never MemQL OS. A browser and this server do not read
  every malformed address the same way (a browser reads `https:/name/` and a
  backslash after the scheme as a host), so an unreadable address is refused.
- Cost: an exchange whose callback is a web address other than MemQL OS's own
  asks the catalog (two lookups by name).

Tests: `TestAnUnboundClientIsPlacedByTheCatalog`,
`TestAClientTheConfigurationDoesNotListHasNoSessionAtADeployablesAddress`
([component/identity](../../../component/identity/work_scope_test.go)),
`TestTheCodeExchangeMintsASessionForItsCallbacksDestination`
([handler](../../../component/identity/http/work_destination_token_test.go)).

**Every site the platform ships is MemQL OS** (`siteWorkScope`, over
`frontdoor.PlatformSites`: the OS shell and the editor's page), and the
platform's own names are decided before the catalog is asked (`placeOf`), so a
MemQL OS connection costs no catalog read and does not fail when one does.
Only `os` used to answer the empty destination, which made the editor's page a
deployable no client could sign in to. Test:
`TestThePlatformsOwnSitesAreMemQLOS`.

**A refresh is bound to the origin it came from, and a credential rotates only
at the destination it was minted for** (`identity.WorkScopeForRefresh`). An
origin where the client has a registered callback expects that callback's
destination. From any other origin the answer is a refusal or the empty
destination, and the empty one only where MemQL OS could be what is asking.
Refused: a client that declares its deployable, an address registered to such
a client, an address a deployable answers at, a name under the domain that is
neither a role nor a site, and the literal `Origin: null`. A sandboxed frame or
a page with no referrer sends `null`, which makes it the one value a page can
choose, so it is refused before the credential is read. A caller that sends no
`Origin` is not a browser and is held to the destination inside its
credential. With no catalog the last step is an error, not a pass.

A refresh refused for its destination clears the cookie and its marker, so a
page does not ask again on every load, and is recorded on the person's sign-in
activity (`wrong_work_destination`). The session row is left as it is. A
deployable's refresh credential is stored under a digest with a label of its
own, so a build from before destinations finds no session and refuses, where
it would have rotated the credential into a MemQL OS session. MemQL OS
credentials are digested as before. Tests:
`TestARefreshIsBoundToTheOriginItCameFrom`,
`TestARefreshIsRefusedByItsOriginBeforeTheCredentialIsRead`,
`TestARefreshIsHeldToItsOriginAtBothEndpoints`,
`TestARefreshCredentialRotatesOnlyAtTheDestinationItWasMintedFor`,
`TestADeployablesCredentialIsStoredUnderADigestAnOlderBuildCannotCompute`,
`TestTheDeviceGrantIsNotForAClientOfADeployable`.

**A passkey sign-in hands its result only to a page that may hold it.** Every
other sign-in sends the browser to the client's registered callback. The
passkey ceremony answers the page that called it, and that page chose the
client, the callback and the PKCE challenge. A sign-in asserted on one of the
issuer's own pages (`Ceremony.IssuersOwnPage`: identity's origin, MemQL OS and
an account door's `app.` host, an allow list on purpose) is for whichever
client the page names. Asserted on any other page it gets a code for a
callback on that page's own origin and nothing else: a callback elsewhere is
refused (`callback_elsewhere`), the ceremony that mints no code is refused
(`first_party_elsewhere`), and identity's browser session is not started. The
page is read from the assertion the authenticator signed, not from the
request's `Origin`, which a server can type. Identity's passkey window answers
MemQL OS only.

- Not built: dropping a product's page from the passkey clients (it would
  change which pages may prompt, which the installation decided); requiring an
  `Origin` header at begin, finish or the exchange (a server types any
  header); refusing at begin (nothing is verified there).
- Operator text: [sign-in paths](../../public/operate/auth/sign-in-paths.md#passkey).

Tests: `TestAPasskeySignInHandsItsCodeOnlyToAPageThatMayHoldIt`,
`TestTheSessionOnlyCeremonyIsForIdentitysOwnPages`,
`TestASignInAssertedInsideTheEmbeddedPlanButtonIsRefused`,
`TestThePasskeyWindowDoesNotAnswerAProductsPage`,
`TestTheIssuersOwnPagesAreItsOriginAndItsShell`.

### The session: a token of its own kind

**A deployable's token names an audience of its own**, the installation's with
`:work` (`auth.WorkAudience`), beside the `work_scope` claim.

- Evidence: a session for a deployable was an ordinary access token with one
  more claim, so everything never taught the claim read it as the person's
  MemQL OS session: identity's bearer routes, the tools endpoint, every place
  that rebuilds an actor from "who, with which role", and any engine from
  before destinations.
- Chosen path: the JWT library checks the audience before a claim is read, in
  every build that exists, so a replica that was rolled back or not yet rolled
  forward refuses the token.
- Alternative not built: a new token class. A class is a claim each surface
  reads for itself after the token has verified, and a build from before this
  passes an unknown class through.
- Invariant: the audience and the claim say the same thing or the token is
  refused (`auth.SessionDestination`). Inside identity `VerifyAccessToken` is
  a MemQL OS session and nothing else, and `VerifyWorkAccessToken` a
  deployable's and nothing else. The verifier every other node uses accepts
  either and says which. A MemQL OS token is unchanged.

Tests: `TestADeployableSessionIsItsOwnKindOfToken`,
`TestATokenWhoseAudienceAndDestinationDisagreeIsRefused`,
`TestADestinationClaimThatIsNotADestinationIsRefused`,
`TestEveryIdentityBearerRouteRefusesADeployableSession`,
`TestIdentitysBearerRoutesRefuseADeployableSession`.

**Identity's routes take a MemQL OS session, with one exception.** A product
shows a goal's plan inside its own page, and that page holds the deployable's
session. The three plan approval routes
(`/auth/webauthn/goal-plan/{review,begin,finish}`) ask which destination the
request's `Origin` is, by the decision a refresh already makes, and admit
exactly the session for it: MemQL OS from a MemQL OS page, the deployable's
own from its page, nothing across. An origin nobody decided is refused. Two
gates hold the shape: `TestOnlyThePlanApprovalRoutesTakeADeployablesSession`
and `TestOnlyThePlanApprovalRoutesVerifyADeployablesToken`. Behaviour:
`TestAPlanApprovalIsMadeOnTheSessionOfThePageThatAsks`,
`TestAnApprovalMadeInMemQLOSIsRefusedFromADeployablesPage`.

**A connection is held to the address it arrived at**
(`identity.WebsocketAdmitsWork`). Where a site answers, the session must be
for that site and that destination exactly. At a name under the domain that is
neither a role nor a site, which is a product's own front address, a MemQL OS
session is refused and any other is admitted, because the bff has no row
saying which deployable the name fronts (the declaration is on the identity
node). Everywhere else the bearer alone decides. This is not a boundary
against the person who holds the token: the API host admits every session.
What it stops is a page at one destination running on a session minted for
another, which is what a session from before destinations is. A token rotated
in an open stream must be for the stream's destination
(`work_scope_reconnect_required`). Tests:
`TestAnOSSessionOpensAConnectionOnlyOnThePlatformsOwnNames`,
`TestASignedInUpgradeIsHeldToTheWorkDestinationDecision`.

**The tools endpoint states the session's destination on the actor it builds**
(`Config.ActingWorkScope`, `component/utcp`), so what a session does through
it is written where the session acts. Tests:
`TestADeployableSessionActsInItsOwnDestinationOverUTCP`,
`TestTheEndpointCarriesTheSessionsDestinationItself`.

### The actor: where a call acts

**An actor rebuilt for the person who already acts in a destination keeps it**
(`auth.ContextWithAccess`). The actor on the context decides first, then the
verified sign-in the request carries. It gives nothing to another principal
and does nothing in MemQL OS, and both spellings of one person's id are one
person. Trigger: many call sites rebuild an actor from "who, with which role",
and each would have dropped a deployable's call into MemQL OS.

**Code that has decided where to act says so**
(`auth.ContextWithAccessAsGiven`, the empty destination included). Its call
sites, each with its reason beside it: a forwarded call acts where its
assertion says; a recovered run where its stored row says; the sweep in the
destination each journal is stored in; a pipeline's investigation once per
destination its rules name; a subscription under its stream's own actor; the
authored-trigger gate under the window's own actor; the cluster's own work on
a stored row where the row is kept (below). A new call site is a decision and
needs its reason. Tests:
[component/auth](../../../component/auth/work_destination_actor_test.go),
`TestWorkScopeSurvivesTrustedOwnerPropagation`.

### Across nodes

The destination never travels implicitly.

- **A forwarded call carries it** (`ForwardedAuthority.work_scope`, field 17)
  under a second contract version, so an engine that predates it refuses the
  hop instead of serving MemQL OS's journal. A call with no destination keeps
  the version every engine accepts.
- **A run records it in its execution authority**, and the replica that
  executes or recovers the run restores it from the row.
- **A subscription asks the row gate under its stream's own actor**, so a run
  written on one replica reaches only the streams opened from its destination
  on another.
- **A row event thinned for the mesh keeps its destination**
  (`meshIdentityFields`). Absence is an answer, MemQL OS, so a thinned copy of
  a deployable's row must not arrive without it.

Tests: `TestWorkScopeSurvivesWireHop`, `TestWorkScopeLostOnTheWireFailsClosed`,
`TestWorkScopeHopIsRefusedByAnEngineThatPredatesIt`,
`TestUnscopedHopKeepsTheEarlierContract`
([wire](../../../component/node/work_scope_authority_test.go)),
`TestExecutionHopCarriesTheWorkDestinationToTheModelReceiver`,
`TestWorkEventsReachOnlyTheirDestinationAfterAMeshForward`,
`TestAThinnedRowEventKeepsItsWorkDestination`,
`TestARecoveredRunActsWhereItsRowSays`,
`TestTheSweepAdmitsEachJournalWhereItIsStored`.

### The cluster's own work on a stored row

The engine's triggers start from an event, on a context with no destination,
which is MemQL OS. A row kept in a deployable is unreadable and unwritable
from there, so before this rule the answer check failed on every succeeded run
of a deployable and the memory triggers on every update of one.

**The engine answers where one stored run or conversation is kept**
(`MemQLEngine.WorkRowDestination`), to the cluster acting for itself only: a
context with no actor, or a synthetic one. A person is refused, borrowed or
not, because where a person acts was decided at sign-in. It grants no row
access: one string, about a row whose id and owner the caller already named,
and the read that follows runs under the ordinary owner rules in that
destination. A row that is not found is an error and never "", because "" is
an answer. Its callers:

- the answer check borrows the run's owner in the run's destination, for the
  read, the model call and the write;
- the two memory triggers index a source where it is kept, so the evidence is
  recalled from there and from nowhere else;
- the computer-use kill switch is the person's decision about all their work:
  the cluster's own call lists the person's running runs in every destination
  and stops each from the destination it is kept in.

A person calling any of these keeps the destination they are acting in. Cost:
one read of one row's newest version per answer check and per indexing, on the
cluster's own path only. The answer check now runs for a deployable's
succeeded goal run, one bounded model call where there was none. Tests:
[handlers](../../../integrations/work/work_destination_trigger_test.go),
[lookup](../../../component/memql/work_row_destination_db_test.go),
[memory](../../../component/memql/work_memory_index_destination_db_test.go),
`TestRunningRunsForOwnerReachEveryDestinationOnlyWhenMarked`.

### What a call acting in a deployable does not do

Each of these is a refusal that says where to go, and each has an alternative
that is recorded and not built.

**An app answers and does not act** (`AppDoorForDeployableWork`,
`component/memql/app_provider.go`). An app session runs on the person's own
machine under a back-channel credential whose subject is that person and which
names no destination. Everything an app reads and writes through it is the
person's MemQL OS work, and the tools it calls back with would be refused as
coming from another destination. So a call acting in a deployable is refused
everything that has the app act: a whole step (the session door, a routed
Task), and a chat-door turn that carries a picture or a file, which the app
opens with a tool. A **tool-free turn** is served: one model call with no
tools, pictures or files (`AppCallRequest.ToolFree`), started inference-only
with an empty tool scope, and only on a machine whose live descriptor declares
that it runs the app without tools. The app is given no MemQL tool on such a
turn, so nothing of MemQL OS enters the answer. What Cockpit itself does with
the session's credential is under *What is kept where*.

- *Trigger.* The first product on a deployable makes one model call: a
  structured, tool-free turn pinned to the person's own app, with paid sources
  excluded. The rule built first shut every app door to a deployable, and
  nothing could serve that call.
- *Evidence used.* Where the actor on the context stands and the shape of the
  turn. No row is read.
- *Where it is asked.* The router's walk passes the app for a step
  (`AppSessionRefusalHere`), so the step goes to the route's next source: an
  app taken as a session winner has no chain behind it, and the step would
  park on a door no change to a machine opens. The walk also passes the app
  for a vision turn, and so does a lookup by name (`appTurnRefusal`): a vision
  winner has nothing behind it either. The app client refuses a turn with
  pictures or files before anything is sent or staged. The session provider
  refuses a step before a child run is opened. The agent's app gate
  (`admitAppSession`) refuses under its own code (`app_deployable_work`),
  which is where a forwarded call stops, and for a turn it admits it reports
  the condition on the machine. The replica holding the machine applies that
  condition to its live registration. A machine that does not declare
  tool-free turns, or says nothing, is refused by name and not under a gate
  code. Selection has given the call one machine by then, so what is tried
  next is the route's next source, not another of the person's machines.
- *Which machine.* Nothing after selection moves that refusal to a second
  machine, so selection is where the machine is chosen
  (`MemQLEngine.SelectAppForCall`, and the same choice in the order an
  embedded store keeps, `selectAppWithStore`). For a call the rule admits as
  a tool-free turn, the machines whose registration says they run the app
  without tools come first. The evidence is the persisted descriptor, read
  into the doors (`AppMachine.InferenceOnly`, false for a machine that
  reported no descriptor). It is a preference: when no machine says so the
  choice stands and the gate answers with its own sentence. A call in MemQL
  OS is not ordered by it. What each test covers:
  `TestAppSelectionDBGivesADeployablesToolFreeTurnAMachineThatDeclaresIt`
  runs the engine's selector on a database, on one node: machines that node
  holds, machines the doors mark as held by another replica, and a declaring
  machine that scores lower than the other.
  `TestTheDoorsSayWhichMachinesRunTheAppWithoutTools` covers carrying a
  registration's declaration into the doors; reading it off the stored row is
  `TestInferenceOnlySurvivesTheRegistrationRow` and
  `TestTheRoutingRowReaderKeepsInferenceOnly`.
  `TestSelectionOutsideTheEngineGivesADeployablesToolFreeTurnAMachineThatDeclaresIt`
  covers the embedded store's order.
  `TestTheSelectionStoreIsHandedWhatEachForwardedMachineDeclares` shows that
  a forwarding node hands the store that chooses what each machine's row
  declares, with another replica's machines offered for forwarding.
  `TestADeployablesToolFreeCallIsGivenTheMachineThatDeclaresItThroughTheHop`
  takes a call through the hop to the declaring machine. Its fixture chooses
  in the embedded store's order, so the engine's selector and the hop are not
  exercised together in one test.
  Limits: a row that says so for a machine whose Cockpit no longer does is
  still chosen, refused by the holder and not replaced by another machine;
  the older conditions that also need such a machine (an Auto goal's waiver
  for a tool-free turn, Kimi Code, and the inference-only layout schema) are
  decided after selection and get no such preference; and when the declaring
  machine is set aside for a lapsed sign-in, or under a route that takes any
  app (`app:*`) its app is set aside for a usage limit, the app client
  selects again, the call can go to a machine that does not declare, and the
  caller is then given that machine's refusal and not the sign-in or
  usage-limit one.
- *The sender and the holder read one destination.* The forwarding node
  applies the rule to the actor on its context, and the holder to the actor
  it builds from the forwarded authority. `ForwardAppCall` refuses before
  start when the destination the actor stands in is not the one the
  authority names, an authority that names none (MemQL OS) included
  (`work_destination_mismatch`), so a turn is not admitted under one
  destination's rule and then run and recorded under another's. Nothing is
  sent, and the walk records the refusal as this node's own and not as the
  holder's answer. No caller is known to separate the two; the comparison is
  there so that one that does fails closed
  (`TestAnAppCallIsNotForwardedWhenItsAuthorityNamesAnotherDestination`).
  It is made for the app call. The other forwards were not changed.
- *What still applies to an admitted turn.* Nobody to act for stays the first
  answer. A pin somebody else made, a goal that must stay in the Workbench and
  the kill switch each refuse it under their own code.
- *What is kept where.* The session's recording (a goal, a run, the answer as
  a step) is written under the context the call arrived on and is the
  deployable's (`TestAnAppSessionsRecordingIsKeptWhereItsCallActs`; the
  session runner opens the recording, records its actions and closes it
  under that context, `TestASessionsRecordingIsWrittenUnderTheCallersActor`).
  Other things the session leaves are not. These kinds are known to have no
  destination: the session's own row (`v1:worker:appSession`, which keeps the
  prompt and the structured answer), what Cockpit stores in the Library for
  it, and the router's decision record (see the by-products decision under
  known limitations). The credential is still minted and sent to the machine
  with every session. On a turn run without tools Cockpit asks the tools
  endpoint for nothing, so the app is given no MemQL tool that carries it.
  Cockpit uses it itself to store in the person's Library the session's
  transcript; the files the session created or changed in its workspace that
  Cockpit counts as output (not those under directories it excludes, such as
  `node_modules`, nor its own scaffolding, nor a file that holds the session's
  credential, which the manifest lists as left out), each as a file of its own
  or, when there are more than 32, in stored ZIP parts
  (`app-session-<id>-outputs-NNN.zip`), within its size and count limits;
  and, when it stored such a file, left one out or failed a store, an
  outputs manifest (`app-session-<id>-outputs.json`) that lists them
  (`cockpit/internal/worker/appsession`). For such a turn Cockpit starts Claude Code
  with an empty tool list, the Codex app-server with its shell, patch,
  multi-agent and web-search features off, and Kimi Code under a profile
  that lists no tools (`cockpit/internal/worker/harness`). That was read in
  the code and not run, and whether those switches cover every tool each app
  has was not established.
- *Consequence, on purpose.* A deployable's steps, and its turns with pictures
  or files, go to the route's next source, which may be a paid vendor account,
  and a route that names only apps fails them with the reason.
- *Alternatives.* No app door at all for a deployable: built first and
  replaced, for the trigger above. Sessions that act in a deployable: needs
  the destination carried through the session's credential, the worker
  stream, the tools endpoint and the recording, and is not built.
- *Not verified.* No machine, Cockpit or app was run. That a machine runs the
  app without tools is the machine's own declaration.

Tests:
[engine](../../../component/memql/app_provider_deployable_work_test.go),
[router](../../../component/router/app_deployable_work_test.go),
[agent gate and hop](../../../integrations/agent/worker/app_deployable_work_gate_test.go),
[recording](../../../integrations/work/session_recording_destination_db_test.go),
`TestTheExecutionDestinationCheckFindsARunOnlyWhereItIsKept`.

**No person-only act, and no Accounts call.** `auth.RequirePersonSession`
refuses a session for a deployable. Every act it gates administers the
installation or the person's own account (placing people, exporting an
account, moving rows between accounts, client approval, testing a role, a
person's vendor keys, letting a browser into a sandbox), and each reaches past
the deployable the session is for. Three things can say a session is a
deployable's and any one is enough: the actor stands in one, the sign-in names
one, the forwarded assertion names one. It is asked last, so a machine
credential or a borrow standing in a deployable is told what it is, not where
it is. Every call of the Accounts plug-in is refused too, reads and previews
included (`inMemQLOSOnly`, put on over the finished capability list so a call
added later is behind it): its reads ask only for a part and would show a
deployable's page another destination's work. From MemQL OS the account tools
do cover a deployable's work, which is what administering an account means: an
export carries every destination with its stamp, and a move changes whose a
row is and never where its work is kept. Tests:
[gate](../../../component/auth/person_session_work_destination_test.go),
[Accounts](../../../integrations/accounts/deployable_session_test.go),
`TestExportRunCarriesWorkFromEveryDestinationWithItsStamp`,
`TestAccountMoveChangesTheAccountAndLeavesTheWorkDestination`.

**No stored job is set up, changed or stopped** (`StoredJobRefusal`,
`guardStoredJobWrite`, `component/memql/work_stored_jobs.go`). A stored job
has no sign-in to go by: it fires later, from an event or a schedule, as its
owner, on a context that names no destination, which is MemQL OS. Set up from
a deployable's page it would run in the person's MemQL OS work. Three kinds:
an authored automation (arming and retiring), a responsibility, and an email
rule, whose row is read again every time it fires, so a change to the row is a
change to what an armed rule does. Asked before the store is read, and for the
two row kinds in `executeWrite` before the stored row is read, so a refused
write reads nothing. Alternative not built: record where a job was set up and
stand its later runs there, which makes the planner's sweep and the authored
scheduler destination-aware. Not a stored job: a row the engine does work for
on its own schedule with words the engine chose (a knowledge domain's refresh,
the Library's reading of a file, a pipeline's run). Tests:
[arming](../../../component/memql/work_stored_jobs_test.go),
[retiring](../../../component/memql/work_stored_jobs_retire_test.go),
[stored rows](../../../component/memql/work_stored_jobs_db_test.go),
[email rules](../../../component/emailrules/deployable_session_test.go).

**No transfer of a leaver's rows is run, and a transfer leaves a deployable's
Work where it is.** `transferRowOwnership` lists a person's rows in every
destination and writes each through the engine, and a stored Work row is
changed only from its own destination. So the transfer asks the engine before
it writes (`WorkDestinationWriteRefusal`, the function the write's own guard
asks) and leaves such a row with the reason `work_destination`. A transfer
from a deployable's session is refused before anything is read. A leaver's
Work in a deployable therefore stays theirs. Alternative not built: write each
such row under its stored destination with an actor built for it; whether an
heir should find that Work in the deployable is the owner's decision. Tests:
[transfer](../../../integrations/identity/ownership_transfer_destination_db_test.go),
`TestWorkDestinationWriteRefusalIsWhatTheWriteReturns`. Operator text:
[per-row audit](../../public/operate/auth/per-row-authz-audit.md).

**Nothing is learned from a deployable's runs, and a replay is held to its
goal's destination.** A learned procedure and a catalogued section have no
destination: they are offered to the person's goals wherever they are made. So
what one is learned from must not be a deployable's work, or what a person did
in one deployable would be replayed into another and into MemQL OS. The two
learning triggers fire for a MemQL OS run only and the pipeline declines in a
deployable for every caller. A deployable's goal can still be served by a
procedure learned in MemQL OS, with that procedure's recorded constants, and
it reads and writes Work in the goal's destination only. Tests:
[learning](../../../integrations/procedure/learn_destination_test.go),
`TestProceduresAreLearnedFromMemQLOSRunsOnly`,
`TestAServedReplayActsInItsGoalsDestination`,
`TestAReplayedUTCPToolReadsInTheDestinationItWasDispatchedIn`.

**The Library keeps no record of a deployable's Work, and a deployable's
session does not read MemQL OS's.** The Library is the person's and is read
from every destination, and its index row copies the source's title. So a
record whose source is a Work row is MemQL OS's (`workRecordAdmitsRow` at the
row gate, `workRecordScan` and the Library's own owner walk in SQL), and no
record of a deployable's Work is made, whoever asks (`validateWorkRecord`),
which is what makes the first rule true of every row stored before
destinations with no stamp and no backfill. What decides is the source the
record names, never its `kind`. The engine's own write on a deployable
session's behalf is held to the same rule in `executeWrite`. The calendar
promotion fires for a MemQL OS event only. Tests:
[stored rows](../../../component/memql/work_scope_library_record_db_test.go),
`TestWhichLibraryRecordsADestinationAdmits`,
`TestTheLibraryIndexesAMemQLOSCalendarEventOnly`.

### What MemQL OS pays

Measured on the local test database with no deployable in use. These are the
costs the review of this change found and removed, and the ones that remain.

- **The owner's run feed.** The feed is walked newest first and the walk cuts
  the page, so the destination is decided inside it, through a `CASE` after
  the newer-version probe has said the version is the latest
  (`component/memql/latest_scan_walk.go`). Beside the probe, the condition read
  the payload of every version the walk passed (pages 1, 2 and 12 of a MemQL
  OS feed: 2,578, 3,218 and 3,973 buffers, against 1,774, 2,218 and 2,623
  before destinations) and took the planner's estimate of the walk to its
  floor, the kind of estimate that once made production sort an owner's
  343,250 versions. Tests:
  [feed](../../../component/memql/work_run_goal_lookup_db_test.go),
  [walk text](../../../component/memql/latest_scan_walk_test.go).
- **A write to a stored Work row is one insert with no lock**, as before
  destinations. The first form put nine more kinds behind the row version
  fence: a run's update went from 3 statements to 9 (14.9 ms against 8.2 ms),
  and two writers of one row began to fail each other, which nothing that
  writes a run handles (the journal's heartbeat rewrites the run every 15 to
  20 seconds beside a person's cancel). It is not needed: a stored destination
  never changes, and an insert with no id is addressed by its content, which
  includes the destination. The fence covers a goal again and no other Work
  kind. Tests:
  [fence](../../../component/memql/work_scope_write_fence_db_test.go).
- **One point read of the parent** on the create of a Work child (23 buffers
  on the 17 chunks of the test database). Still paid.
- **The Library rule adds nothing**: with no destination the gate returns
  before it reads the payload and no scan gains a condition
  (`TestTheLibraryRuleAddsNothingToAMemQLOSScan`).

### A deployable's run feed reads its own destination

**A session in a deployable starts a run read from the deployable's own runs
once the lookup table can serve it** (`scanDrivers` and `workScopeDriver`,
`component/memql/latest_scan_lookup.go` and `work_scope.go`; lookup key 34,
`work.run.workScope`, migration `20261208120000_work_run_destination_lookup`).

- Trigger: production, 2026-12-08, after the switch was turned on. An
  installed deployable's page polls the person's run feed
  (`workRunSummariesForOwner`) every twenty seconds while it is visible. In a
  destination with none of the owner's runs the read took 8.15 s and was
  cancelled by the eight-second statement timeout; the same feed in MemQL OS
  took 1.45 s. The feed is walked newest first through the owner's versions in
  every destination, and the destination was decided only on the versions the
  walk kept, so a destination where the owner has few runs cost the owner's
  whole run history on every poll.
- Chosen path: a run's destination is a key of the lookup table. When the
  session acts in a deployable and no fine lookup term serves the read, the
  read starts from one range of that key, each run is read again at its latest
  version, and the walk is not taken. A coarse term (the run owner) is dropped
  for the destination, as it is for any fine term. MemQL OS writes no
  destination, so its runs have no entries and its reads do not change.
  Measured on the fixture of `TestWorkRunReadsDoNotScanTheOwnersHistory`: a
  deployable's first page 15,216 buffers walked and about 2,000 from the key;
  a destination with no runs 47,000 to 52,000 walked across runs, and 3 from
  the key.
- Fallback and stop conditions: the key is read only past the cluster's switch
  and while it is ready. Until the job has filled and checked it, and on an
  installation before the switch, the read walks as before: slow for such a
  person, never wrong. The key has no index on `MemoryNodes`, so the index form
  of a lookup is never used for it.
- Alternatives not taken: an index on `MemoryNodes` (refused by the build gate:
  every index is planned by every read of every chunk); keys for all eleven
  Work kinds (filling the journal kinds reads millions of versions with large
  payloads, and only the run feed is walked: the other kinds' reads cost a
  deployable what they cost MemQL OS); intersecting the destination with the
  owner's key (the owner's range is the run history, which an intersection
  reads in full).
- Invariant: the same rows. The destination cut admits a run only when its
  latest version carries the destination, and the key holds an entry for every
  stored version that carries one, so every run the cut admits is in the key's
  range. The filter, the destination cut and the row gate still decide each run
  at its latest version: the fixture's run of another person in the same
  deployable is found by the key and left out of the owner's feed.
- Known limitation: the key's range is the destination's runs, every owner's,
  read on every page and sorted. A deployable whose own history grows large
  pays that history per page. A read that a fine term starts (a goal's runs, a
  run's journal) keeps its own plan and decides the destination on the rows it
  finds.
- Not verified on production: how long the job takes to fill key 34 there, and
  the feed's cost once it is ready. The operator page lists the checks
  ([MemoryNodes lookups](../../public/operate/database-platform.md#memorynodes-lookups)).

Tests: `TestADeployablesWorkReadStartsFromItsDestination`
([plan](../../../component/memql/lookup_table_test.go)),
`TestWorkRunReadsDoNotScanTheOwnersHistory`
([rows, pages and cost](../../../component/memql/work_run_goal_lookup_db_test.go)),
`TestLookupsReadTheTableOnceTheSwitchIsOn`.

### Known limitations and open decisions

Decided, and a limit on purpose:

- In a deployable an app on the person's machine answers a tool-free model
  call and nothing else: no step is handed to one, and it is given no picture
  or file. A deployable's work has no standing work, automations or email
  rules of its own, cannot be administered from its own page, and has nothing
  learned from it. Its calendar events have no Library record.
- A leaver's Work in a deployable is not transferred.
- A client nobody listed has no session at a deployable's address.
- Sessions cannot be retired per deployable: the session row records neither
  its client nor its destination. Revoking everybody is the only wholesale
  tool. It is not needed for the separation, because a session from before the
  switch is a MemQL OS session, and at a deployable's address its refresh and
  its connection are refused.
- No oversight of a deployable's Work exists except through the Accounts tools
  in MemQL OS, which show an owner or developer holding the move part the
  display fields of an account's Work rows in every destination. The row gate
  itself exempts nobody: the operator credential and a cluster owner in MemQL
  OS read none of a deployable's Work.

Not decided, the owner's to decide before the switch is turned on where it
matters:

- **By-products with no destination.** A run's worker invocations
  (`v1:worker:invocation`, with `runId` and up to 1,024 characters of output),
  app session rows, files and generated outputs in the Library, and router
  decision records (`v1:router:call`) are the person's and are read from every
  destination. Stamp them as children of a run, or record that they are
  shared. A deployable's tool-free model call answered by an app is one
  source of them: the app session row keeps that call's prompt and structured
  answer, and Cockpit stores Library files for the session: its transcript,
  the workspace files it counts as output (each on its own, or in stored ZIP
  parts when there are more than 32), within its limits, and an outputs
  manifest (`app-session-<id>-outputs.json`) when it stored such a file,
  left one out or failed a store. The person reads them from every
  destination, MemQL OS included, and so does a cluster owner, as for any
  session.
- **Vector search ranks before the destination is applied**
  (`integrations/harnessrecall`, the similarity operator, the training
  corpus). No content crosses, but another destination's rows can fill the
  top-k window, so a search can come back short or empty. The fix is the
  destination condition inside the ranking SQL for the kinds kept by
  destination. Do it before the switch is on where a deployable will hold much
  of a person's work.
- **Two destinations creating one caller-chosen id in the same instant** are
  not fenced. Both read "absent", both insert, and the later version decides
  whose the id is, as for two owners racing on any owned kind. Nothing is
  disclosed by it; closing it needs every create to take the lock, MemQL OS's
  included.
- **The plan proof is keyed by owner, approval and artifact, not by
  destination.** The decision that spends it reads the run under the caller's
  session, which is.
- **One plan acknowledgement flag per owner** is shared across destinations
  (`memql_goal_plan_acks`).
- **An existence check with no destination** remains in
  `component/memql/pipeline_artifact_collection.go` (it proves existence only),
  and a write to an id held in another destination is refused with a sentence
  an unused id does not get, which tells a caller who already knows an id that
  it exists.
- **A child whose parent does not exist** is still accepted in MemQL OS. If
  that id is later created in a deployable, an unstamped child names a parent
  kept elsewhere. No read crosses.
- **An unlisted client's callback on a custom domain that is no longer bound**
  answers MemQL OS, like any outside name nobody answers at. A product's
  client declares `site`; remove a callback when its domain is unbound.
- **The derived `app` client** has a callback at `app.<domain>`, which is
  refused unless a deployable is installed at that name.

Found beside this change, older than it, and not changed by it:

- Identity's own person routes do not check a token's class
  (`VerifyAccessToken`; the standing check passes any class that is not a
  person's). An `app_session` token, whose subject is the person who owns the
  machine, is read there as that person's signed-in session. Confirmed by
  reading only.
- Where client self-registration is on, any website can register a client and
  be sent a code for a visitor who is already signed in, with no consent step.
- An emailed sign-in link can be requested by anybody for any client and
  completes on the device that asked once the person approves it from their
  mailbox. `signInPolicy=passkey_only` closes it for an account.
- The AI response caches are keyed by neither owner nor destination.

Not reviewed for this change: stream handlers that mint credentials from a
deployable's stream (worker tokens, badges, identity administration), the
shopper, access-code and calls surfaces, calendar sync writers, reads at a
past timestamp beyond the shared SQL path, and the non-graph event kinds.

### Switching it on, and going back

A deploy of this build with the switch off is not the earlier behaviour for an
installation whose deployable already signs people in. From that deploy on, a
sign-in whose callback is a deployable's address answers 503 until the switch
is on, a MemQL OS session is refused on a connection at a deployable's
address, and a plan approval from a product's page needs the deployable's own
session. Plan the two steps together.

1. Before the deploy, add `"site": "<label>"` to the registered client of any
   product that fronts its deployable with a server of its own. Without it the
   client is an ordinary one and its front address is refused.
2. Deploy every node. An engine from before this change refuses a forwarded
   call that carries a destination, and an older verifier refuses a
   deployable's token, so a mixed fleet fails closed, not open.
3. Turn `MEMQL_IDENTITY_DEPLOYABLE_WORK_ENABLED` on only after every identity
   replica runs this build. An older identity replica signs a deployable's
   page in with a MemQL OS session.
4. People sign in again at the deployable. Work they made from its page before
   the change is stored with no stamp, which is MemQL OS's, so the deployable
   opens with an empty history and the earlier work is in MemQL OS.

Going back: turn the switch off. Deployable sessions stop being issued and
refreshed, an access token already issued stands until it expires, and stored
rows stay where they are, unread from MemQL OS. Do not
roll the engine back past this change once a stamped row exists. An older
engine has no gate, so it would show a deployable's Work in MemQL OS, and its
schema does not declare the stamp, so it would refuse to update those rows.

## Pipeline security findings

The optional weekly security workflow consumes retained SARIF inside the
pipeline driver. `pipelineSecurityRemediation` owns goal statements and order;
native report operations own the current settings/source/lease gates and exact
artifact verification. A successful scanner may contain findings, so this path
does not use the failed-run maintenance trigger or its separate AI diagnosis
switch. `destination: goals` performs no GitHub report upload.

The native goal admission hashes the owner and stable source/finding identity.
Its shared database gate serializes replica retries. Existing goals retain
their first evidence, account scope and human decisions. A partial bootstrap
can create its missing run; an existing run is never restarted by another scan,
and a closed goal stays closed. New runs enter the ordinary goal compiler and
Work permission/budget/review path. Scanner text remains untrusted input and
cannot grant repository write or deployment authority. Goal completion still
requires the owner's acceptance.

Security settings are read again before selecting stages and before each new
goal write. Off prevents new security work without changing other pipeline
checks or cancelling existing goals. A scan failure, invalid SARIF or missing
receipt stops report delivery rather than claiming there were no findings.
Deduplication is durable across weeks; fallback identities without native
scanner fingerprints can change when indistinguishable sites are inserted or
removed. The report receipt links the goals and source digest, while the goal
keeps normalized evidence after ordinary artifact retention.

Regression coverage: `component/pipelinerun/security_schedule_test.go`,
`component/pipelines/security_findings_test.go`,
`integrations/work/pipeline_security_goal_db_test.go` and the Security settings
UI tests. Fixture and isolated-database coverage do not establish a completed
production scan. See [native security checks](native-security-checks.md) and
[pipeline operations](../../public/operate/pipelines.md#remediation-goals-from-retained-security-reports).

## Displaying work before classification

A goal can fail compilation before a classifier returns a title. The Hive
derives its label from the admitted goal and selected run. Ask projects the
same precedence from the run and the turn that opened it, using the routed
segment for a split request. A later rename wins, followed by an explicit
work name in the opening request, the classified title and a bounded opening
action. This uses existing owner-scoped reads and never schedules inference
or retries work to recover a label. The full request remains available in the
turn. See `TestDisplayTitle` and `TestAskTurnWorkTitleProjectsTheSavedGoal`.

## Delegation and return

Cockpit fetches the delegated UTCP manual before it starts a tool-using
provider. Discovery and every direct HTTP call use the session's current bearer.
The engine rechecks the actor, goal, captured capabilities and run lifecycle
on every request. A malformed manual, missing session tool or foreign call URL
fails preflight. Model-only runs skip the manual. An interactive local app
opens under the operator's account; supervised runs and attachments mediate
tool calls through the worker.

Codex uses app-server dynamic tools. Claude Code returns a tool request to the
worker and resumes with the native result. Both paths keep credentials in
worker memory, preserve mixed text/image responses and record the tool target
and argument digest. A Claude tool continuation adds a provider invocation
whose usage counts toward that turn. The worker bounds these continuations
and stops on cancellation or a rejected native call. A new passkey-approved
plan or a changed role is enforced at the engine, independently of a provider's
cached descriptions. See the [provider protocol tests](../../../cockpit/internal/worker/harness/utcp_test.go)
and [HTTP client checks](../../../cockpit/internal/worker/utcp/client_test.go).

A delegated App can finish its operations but return an invalid terminal
envelope. Both native lanes now retain that return before a separate format-only
conversion. `agentWorkOutcomeRecovery` permits one attempt; the private reply
stage records the attempt before inference, bound to the same execution and
guidance as reply review. The structured Apps door has an empty tool scope and
no inputs or images. Explicit model/effort routing and normal admission remain;
the original whole-prompt override cannot replace the conversion contract.
No operational provider is called again to fix a reporting format. A valid
conversion still passes evidence/completion review with operational continuation
disabled. A necessary substantive question uses the existing native feedback
capability; a missing envelope is never a question for the owner.

Source reads and stage writes fail closed. Another replica retains the consumed
attempt, and newer/different source context or guidance cannot be overwritten
with the saved draft. An uncertain inference attempt stops rather than granting
a fresh attempt. Successful conversion survives a later evidence-review failure.
The normalized conversion is also saved before rechecking guidance. If direction
changes while the step runs, Retry can review those retained bytes against the
new instructions without another conversion or operational turn. For the older
write gap, the native reader admits exactly one successful `workOutcomeFormat`
journal receipt after the same-generation consumed-attempt record, for the exact
owner/run/step and retained input. The owner-scoped query is capped at two rows:
zero or multiple matches, changed input/generation, cancellation, corrupt state,
or an unsuccessful receipt leaves recovery stopped. It reads no App prompt or
transcript and creates no new inference allowance. Fresh completion review is
still mandatory; retained output is not proof that new instructions are fulfilled.
This legacy journal adoption must originate in the step's first execution because
older model receipts do not name a rerun generation. Later versions must already
have their conversion in the durable stage; a timestamp alone cannot identify
a late response from a previous execution.
The version is read as of the consumed-attempt barrier: a reporting-only Retry
increments the current step receipt while keeping that original attempt valid.
`TestFormatRecoveryGuidanceRaceRetainsConversionWithoutReplay` covers the race,
`TestFormatRecoveryConsumedAttemptReadsCompletedReceiptWithoutNewInference`
covers the old gap, and `TestCompletedFormatReceiptRecoversOnlyOneOwnedAttemptOnPeer`
checks the actual owner-scoped journal and refusal cases on another engine.
`TestWorkDBAppReplySourceSurvivesReplicaChange` changes recorded guidance during
conversion in both provider lanes and verifies peer recovery through the real
adapter with one production call and one conversion.
Run-level reporting errors may outlive the recovered step. Before refusing an
otherwise empty stage, recovery scans the current owned step's App receipts.
An exhaustive scan with no operational App allows that new step to start; a
completed App without its checkpoint still stops, as does an incomplete scan.
The legacy recovery DB test and both adapter lanes cover this step boundary.
If the saved reporting decision names a different step, the native reader first
requires that exact owned origin to be done. Its run-level error then cannot
block a later step merely because that step has older App receipts. An unknown
decision binding or unfinished origin still stops; ordinary continuation gates
remain responsible for the later step's prior effects.
The exact pre-upgrade native `invalid delegated work outcome` failure can be
upgraded from the latest owned operational App's native handover and public
receipts. Its owner/run/goal/step/rerun/override and ended-success interval must
match; ordinary new work, changed execution and Apps paused for native questions
cannot borrow that result. There is no transcript fallback: absent prose remains
unknown and only retained public receipts can support the reconstructed answer.
The scan is bounded and missing proof leaves production stopped.
The existing failure question's Retry preserves this execution request rather
than minting a new rerun generation. The native recovery marker also selects a
deterministic stopped-recovery path, so a classifier cannot reinterpret it as
permission to redo operations. Budget and context ceilings still take precedence.
`TestFormatFailureRetryPreservesCompletedExecutionBinding` verifies the approval
write leaves model overrides, request, head and spend intact; the executing
replica then performs the source and stage checks above. An inconclusive final
completion review also stops without an operational continuation or replan. The
native dispatcher also recognizes the saved reporting failure as ready after
its Retry, without requiring the new version that an operational retry needs.
The answer claim still arbitrates replicas; the agent still enforces retained
source, generation and attempt checks. `TestWorkDBFailureRetryDispatchesOnceAndKeepsCompletedPrefix`
exercises the actual decision, readiness, claim and executor path for both kinds.

If dispatch never starts and the watchdog abandons the run, Nexus restores the
existing Resume work control from the exact saved Retry. The native gate permits
this only for watchdog abandonment, the same answered failure, an unchanged
failed step written before that answer, and an open, unaccepted goal. It restores
the reporting error for the agent's durable recovery, preserving request, model,
head and spend. Newer execution, cancellation, changed decisions or accepted
results refuse recovery. Reading the control never resumes work automatically.
The database test covers a lost dispatch; the UI recovery tests cover reload and
stale/cancelled controls.
Both compact run queries include `humanResumeId`, so a fresh Nexus list can
discover that saved answer without fetching execution inputs or private reply
state. `TestRunSummaryDBExcludesExecutionPayloads` verifies the real projections
and their owner gates as well as the compact response bound.

`work_outcome_recovery_test.go` covers both lanes, failed conversion, failed
review, restored attempt bounds, newer sources and substantive questions.
`TestLegacyOutcomeRecoveryReadsExactOwnedSessionSourcesOnPeer` checks the real
owned database path and rejects foreign, cancelled and superseded executions.
`TestWorkDBAppReplySourceSurvivesReplicaChange` exercises invalid as well as valid
App returns through the real adapter and durable store on two engine instances,
including the explicit model and effort at the formatting call. An inconclusive
review regression proves that no operational replan or terminal reply escapes.
These checks do not establish arbitrary model compliance or exactly-once delivery.
An exhausted conversion, malformed format or inconclusive completion review is
a reporting failure, not a failed mandatory journal write. Its marker prevents
operational replanning while the executor records the failed step and stopped
run. `ErrWorkCheckpointRequired` remains reserved for an unconfirmed journal or
checkpoint boundary; using it for review uncertainty leaves a misleading live
intent that the watchdog later abandons. Transport errors preserve their actual
underlying cause, including a genuine mandatory-checkpoint failure.

A completed operational turn now saves a private reply-review stage before its
separate evidence-review call. A transient review failure previously restarted
the entire operational turn on another replier. The checkpoint binds the full
result, terminal envelope and exact source messages to owner, run, goal, step,
rerun request, override and plan; a separate fingerprint covers current goal
input and chronological owner guidance. The adapter reads fresh ownership,
execution, cancellation and goal state before review and delivery. An answered
continuation must still pass its exact native checkpoint proof. Review calls
retain normal provider admission and spending gates; this record grants no tool
permission, model calls, completion claim or owner acceptance.

Both execution lanes save their exact final message sequence before handing a
successful result to review. This barrier also covers direct App completion
without a locally executed tool batch; an earlier progress marker alone is not
the completed source. The App-door test exercises both lanes and compares the
pending review's source with that durable final checkpoint, including exactly
one completed assistant response. Cross-package Fleet fixtures explicitly wire
their admission guard and verify reservation before dispatch; no production
budget gate is disabled to exercise the final checkpoint.
`TestWorkDBAppReplySourceSurvivesReplicaChange` covers the real adapter and
durable store in both lanes: an ordinary App greeting includes its final
response once, then a peer delivers that retained result without another App
session. A missing or failed final checkpoint prevents the review transition.

An unchanged retry reviews the retained result without production. Changed
guidance or appended operational receipts require fresh production from the
latest compatible source, retaining completed exchanges. The latest progress
checkpoint is never overwritten by an older draft: recovery counters, evidence
and guidance watermarks remain intact. Review helper capacity recovery carries
the current operational source in native context: its durable suspension names
that source, not the helper's compacted prompt. Later owner guidance therefore
resumes the operational checkpoint through the ordinary exact-proof path. If a
legacy or otherwise incompatible checkpoint has replaced that source sequence,
review-only retry remains possible, but fresh production is
refused until the sources can be reconciled; there is no silent fresh-turn
fallback. Evidence continuation remains bounded by the durable repair count.
Each pending/retired transition receives a separate observation ID so repeated
retirements cannot resurrect an intervening draft.

The pending stage is retained after delivery until the workflow settles the
step. A crash before that journal commit can cause another review and delivery,
but not another production turn. This is not exactly-once user delivery or a
general exactly-once tool guarantee. A failed initial checkpoint write stops
before review/delivery; it cannot manufacture a saved result. Pre-upgrade work
without this stage still follows ordinary source-checkpoint recovery. Malformed
storage, cancelled/closed work and changed execution refuse before reuse.
`TestReplyReviewRestartDoesNotRepeatCompletedProduction` reproduces the old
duplicate-production failure; restart/progress tests cover newer receipts,
guidance, missing proof and storage failure. `work_reply_checkpoint_db_test.go`
checks fresh-replica ownership, generation and repeated retirement ordering.
The integration test for helper recovery exercises real capacity suspension,
fresh-replica guidance and exact continuation proof without replacing source.

Human corrections sent through **Discuss in Ask → Send guidance** are durable
instructions for unfinished work. Previously they survived only in the immediate
decision checkpoint. A later permission receipt could make the older correction
archivable, and a fresh Apps worker could resume the superseded task. The native
guidance reader now retrieves answered corrections from the owner's approval
journal, including the current run and its root, on every normal guidance read.
An acknowledgment is not a delivery cursor. Each executing context reads the
owner-scoped chronological journal in pages, then checkpoints the exact consumed
prefix with its saved exchanges. Retry and replan generation changes do not
invalidate human direction about the remaining goal.

`workApprovalGuidanceForOwnerRun` selects only the owner's answered feedback,
with the same owner as decision maker. The reader validates the typed guidance
contract, decision time and run binding; approved commands and rejected requests
are not instructions. Approval and optional-answer queries follow every storage
page rather than mistaking the first query page for the complete journal. Sources
are ordered by human timestamp, then receipt ID for ties. The complete source
read currently uses memory proportional to the scoped journal and remains subject
to ordinary cancellation and read deadlines; active model delivery is bounded.

The former 16-message/16,000-character lifetime ceiling could accept a correction
and then prevent every subsequent resume before context recovery ran. Those
numbers now bound delivery pages, not the goal's lifetime. Each page is saved
verbatim with a constant-size count-and-digest cursor before compaction or another
read. Ordinary context checkpoints retain exact originals before deriving memory.
The agent drains the remaining pages before its operational model call. One
indivisible instruction is never clipped; genuine provider or checkpoint limits
still stop with its original retained. A late insertion invalidates the consumed
prefix and causes chronological rereading instead of being skipped by a timestamp
watermark. Final reply review rebuilds the same bounded, recallable context.

A cursor is restored only with the owned, generation-checked continuation. Source
identity, rather than rendered grouping or a growing lifetime ID array, controls
recovery rearming. An unchanged prefix on another replica is not new progress.
Acknowledgment revalidates that prefix and writes bounded batches; it makes no
completion claim. Existing old checkpoint ID arrays are read once when continuing
saved work, then replaced by the cursor. Storage failure stops before another
operation. None of these receipts, summaries or cursors grants permission, changes
spending limits, or authorizes replaying completed effects.

`work_guidance_pages_test.go` covers Unicode page reconstruction, late insertion,
changed source identity, storage pagination, another replica, and prefix-specific
acknowledgment. The agent guidance tests cover both execution lanes and interruption
between calls; recovery tests cover more than the former lifetime ID limit and
unchanged-prefix replay. The `paged-guidance` case in
`app/work_permission_guidance_db_test.go` resumes an actual suspended nested run
on a peer after forty corrections, preserves completed effects, and still requires
a new exact command grant. These tests establish delivery and enforcement, not
model adherence or successful completion of arbitrary downstream work.

The live Apps check exposed a second ordering seam: the newer correction was
present, but compaction had archived an older additive step override, and the
Apps delegate appended that override at the very end again. The guidance reader
now includes the exact current override instructions and dislike guidance at
the rerun's recorded `requestedAt`, before any later human corrections. Their
exact rendering prevents the delegate's missing-instruction fallback from
re-appending them. The two bounded override messages belong only to the current
step/context and do not alter model, effort, input or permission bindings. A
missing decision time refuses instead of inventing chronology. Explicit whole
session prompt replacement remains a separate contract for a fresh rerun. The
database regression
`TestStepOverrideKeepsItsPlaceBeforeLaterHumanCorrection` checks both older and
newer human corrections around the override and the flattened Apps prompt.

An approval continuation keeps the recovered handover at the last Apps delegate
boundary, including when the original rerun used whole-prompt replacement. The
delegate previously reapplied that old replacement after the engine had restored
the completed tool results, pending operation and latest recorded decision. The
saved continuation was intact, but the new App received only the original short
override and repeatedly restarted recovery. On a native continuation, the
delegate checks the run, owner, step, checkpoint/decision presence and override
fingerprint, then preserves the handed-over prompt verbatim. Model and effort
overrides still apply; a fresh explicit rerun still replaces its whole prompt.
This changes context delivery, not permission: dispatch continues to enforce
the approved operation, remaining use, expiry, revocation and local consent.
`TestSessionWholePromptOverridePreservesApprovedNativeContinuation` follows the
delegate through the actual AppSessionStart specification, checks completed
source and pending-operation retention, rejects mismatched bindings before
launch, and retains the fresh-rerun control. The existing database continuation
test covers cross-replica checkpoint/decision validation upstream. These checks
do not establish model adherence or completion of the downstream task.

Whole-prompt replacement must also reach checkpoint creation upstream. A live
rerun stored the current replacement correctly and launched its first App with
it, but the native context builder marked the older compiled section as active.
Every resumed App then recovered that obsolete instruction. The builder now
selects the executing step's nonempty whole-prompt override before assigning the
retention marker and skill-preparation hint. It does not append a duplicate
replacement after later human answers. Additive overrides keep their existing
chronological guidance path; an empty replacement retains the compiled section.
The final delegate still preserves the complete restored handover on native
resume. No checkpoint is rewritten, permission extended, effect replayed, or
owner/step/generation/override binding relaxed.

`TestWholePromptInstructionIsRetainedBeforeNativeCheckpoint` exercises the
installed context-builder entry with ordinary, additive, whole and empty
replacements. `TestWorkDBWholePromptSurvivesNestedPermissionResumes` reproduces
the old compiled instruction on the first checkpoint, then covers a fresh rerun
and two nested permission waits across engines, exact completed effects, later
human correction, unchanged source checkpoint and one-use permission consumption.
The model boundary is controlled; these tests do not prove downstream adherence.

Native approval resumes must not reinsert already archived question bodies.
The history builder previously loaded every answered feedback question, then the
checkpoint restorer deduplicated only exact messages still in active context.
Once a question had been compacted, the next approval made its original body
look new again. A live checkpoint grew by roughly 28 KB without any new tool
results. A validated continuation now projects only its current wait's recorded
answer from that query; its required checkpoint supplies the earlier history.
Fresh executions still load all answered questions. Late optional answers,
routed corrections and approval guidance keep their independent owner-scoped,
chronologically ordered reads at model/tool boundaries. Missing or changed
checkpoints still refuse; no immutable source or completed effect is rewritten.

`TestNativeContinuationDoesNotReinjectArchivedAnswers` reproduces reinsertion
and checks both permission and feedback waits plus fresh-execution controls.
The `archived-history` database case in
`TestWorkDBNativeContinuationProjectsExactDecisionOnAnotherReplica` runs the
installed context builder against stored historical answers and a compacted
checkpoint on another engine; it retains the memory, active instruction, exact
completed tools and current permission receipt without expanding those answers.
Existing late-answer and additive-correction ordering tests cover the separate
guidance paths. These checks prove context selection, not model adherence or a
measured latency improvement.

Final reply review must use current owner direction, not only the original goal
and conversation snapshot. A resumed execution could follow a replacement yet
its final reviewer reinstated an obsolete hold. The reviewer now reads the same
owner-bound, generation-checked guidance as execution on the finishing replica,
including a whole-prompt override at the rerun's recorded time. Later corrections
remain later. Original intent stays historical context; these instructions are
separate from source receipts and do not prove effects or grant an operation.
Missing lineage, unavailable guidance or oversized request context refuses the
review rather than silently omitting direction.

Only the review helper receives a copied override with instruction text removed:
the ordered request already contains it. Model, effort and level remain pinned.
This prevents the generic model seam from appending an older instruction after a
newer correction or an Apps door from replacing the review contract. The actual
execution override, checkpoints, permissions and completed effects are unchanged.
`TestReplyReviewUsesCurrentOwnerDirectionAfterRetryAcrossReplicas` reproduces the old
behavior for additive and whole-prompt reruns using a document-publication case,
then checks chronology, foreign-user exclusion, routing and immutability at the
structured model boundary. These tests establish context delivery, not model
adherence. This repair does not broaden the lookup continuation policy, retry an
input interruption or equate a successful turn with an accepted goal outcome.

The proactive context target includes exact current call arguments as required
input, including a prepared operation followed by a human approval. The
compactor cannot retire that call, so omitting it from the target caused an
otherwise valid continuation to refuse before reaching the model. Incomplete
call groups also retain their returned results until the protocol is complete.
Completed result bodies do not increase this floor: they can be referenced
from the journal. A later assistant response makes an older completed call
ordinary history again. This changes a history-compaction preference only;
actual model-window recovery retains its strict target and output reserve.
`TestWorkContextPreparedCallSurvivesApprovalWithoutRelaxingHardRecovery`
reproduces the refusal and verifies exact resumption without a model call,
while a deliberately smaller hard target still refuses. No command is run,
replayed or authorized by this calculation.

The newest recorded human decision stays exact independently of the first and
last human messages. Goal guidance can be reattached after a fresh approval;
using message position alone archived the decision while leaving the prepared
command in context. A new Apps session then searched nested history or repeated
inspection instead of continuing. Selection, tail-fit checks and the proactive
budget now count the same current receipt. Earlier decisions remain archivable;
tool-output quotations cannot replace a human receipt. This retention grants no
permission, proves no execution and changes no ownership, revocation, use-count
or spending checks. A strict provider limit still refuses when these exact
inputs cannot fit. `work_context_decision_test.go` reproduces the selection bug
and tests exact retention on two database-backed engines, with no effect replay
or summarizer call. This preserves the decision in context; it does not guarantee
that a model chooses the next action or that a UI result is correct.

Approving a desktop, file-write or HTTP session with a server-bound native
checkpoint resumes the existing execution generation. The old legacy-scope
branch created a new rerun on approval, invalidating the checkpoint immediately
after a successful operation and preventing subsequent visual verification.
The approval classifier recognizes the hashed native witness; actual resumption
rechecks its transcript identity, pending call, request hash, owner and execution
generation before reasoning or effects. Legacy requests without that witness
keep their existing retry behavior; rejection still stops the run. No completed
effect is replayed and no access duration is extended by this change.
`TestScopeCheckpointApprovalPreservesExecutionAcrossReplicas` reproduces the
generation replacement and checks all three session kinds, ordinary and rerun
executions, rejection and a forged pending-request hash with real storage on two
engines. It verifies decision and transcript restoration, not a live screenshot.

## Produced file readability

Apps output transport must declare the file's format without changing its bytes.
The Cockpit uploader previously used multipart's unconditional binary default,
so a retained JSON checkpoint had a valid digest but the text reader refused it.
The repair belongs in the producer: `ResolveLibraryMIME` continues to honor an
explicit type and `libraryReadFile` retains its owner, revision, MIME, UTF-8 and
size checks. Cockpit classifies the complete body conservatively before upload:
binary signatures survive, and text requires full UTF-8 and control-byte checks.
Only validated JSON with a JSON extension receives `application/json`; Markdown
and ordinary text remain format hints, never trusted instructions. Existing
opaque rows are not silently rewritten. A normal authorized upload/version is
needed to change their type; archive extraction and semantic indexing are not
added by this repair.

Cockpit's `TestLibraryPushContentTypePreservesBytes` covers both upload entry
points, exact multipart bytes, identity, binary signatures and misleading text
extensions/suffixes. `TestDocumentRevisionWorkflow/HistoryAndApproval/UploadedJSONReadAcrossEngines`
uses the real upload handler and persisted owner-stamped rows, then reads JSON
on a second engine without an artifact index. The same bytes under binary MIME
remain refused, and unauthenticated/foreign readers never fetch the blob.

## A stored file is not a failed push (2026-10-30)

The Library's upload route waits a bounded time for `indexFileOnCreate` to
promote a file, then answers 201 with the file ID alone
(`waitForPromotion` in `component/server/artifact_handler.go`). Its reasoning is
that the bytes are durable and the artifact will appear. Cockpit read that same
answer as a failed push and failed the whole app session.

**Evidence.** On production on 2026-10-30, three of five Claude Code sessions
ended failed with exit code 0 and a result in hand, reporting "server returned no
artifact id", and Ask showed the person a failure. Measured from MemQL OS at the
time, the lookup behind the wait took 0.8 to 4.5 seconds against its 3-second
budget, so one slow read can spend the whole wait.

**Chosen path.** Cockpit treats a file ID alone as stored. The output manifest
records that file by its file ID. An answer naming neither ID proves nothing was
stored and remains a failed push, which keeps the workspace for recovery.

**Alternative rejected.** Only raising the server's wait needs an engine release
and still leaves a bound that a slow enough read can exceed, so a late index row
could still discard a finished answer.

**Invariant.** `produced_artifact_ids` names artifacts only, because the engine
stamps provenance on each one. A file ID never rides in it.

**Known limits.** A file whose artifact was late gets no produced-by provenance.
The slow lookup itself is not addressed here. Regression tests:
`TestSession_AStoredFileAwaitingItsArtifactDoesNotFailTheSession`,
`TestPush_AFileIdAloneIsAStoredFile`, `TestPush_AnAnswerNamingNothingIsAFailure`.
A real Library upload with a late index row has been exercised only through the
test server until this build runs on a fleet machine.

## Knowledge requirements can change during execution

An initial role or skill binding is not a complete account of a goal's needs.
Repository discovery, an unfamiliar output format, a source conflict or a failed
check can expose a new requirement. The shared guidance makes identifying that
requirement the working model's responsibility, within its current reasoning
turn; it does not require the person to supply a technical procedure. No extra
classifier runs on every greeting or tool call, and no language-name switch in
the harness chooses a fixed engineering workflow.

`consultWorkKnowledge` provides an explicit next action for that new need.
`integrations/work/knowledge_consultation.go` accepts bounded need/context text,
checks current owner/run/step through the skill reader and retrieves a small
allocation of current reviewed instructions and Training. Initial skill context
remains frozen for replay; consultation gets a separate receipt. The broad goal
text is not automatically prepended to the narrow lookup, because it would keep
displacing the newly relevant specialty. Matching is lexical for skill selection
and semantic for Training. Neither score establishes readiness. The response
states `not-assessed`; applicability and unresolved needs remain model judgments
that must be checked against source and outcome evidence.

The Library gateway opens only the fixed reviewed-lesson reader and stamps
internal origin only for that call. Current source ownership, approval,
supersession, cancellation, inherited inference routing and spending checks still
apply. It returns the recorded availability status even with zero passages;
unindexed, unavailable and empty sources are not evidence of absence. It does
not run corpus installation, training or indexing on each consultation. Fresh
live consultations recheck publication; replay and a fork's shared prefix must
consume original tool receipts, not spend another retrieval or change history.
Journal failure is an error rather than an unrecorded successful consultation.

Research can continue through authorized concept reads, semantic memory recall,
artifact search and source readers. The tool makes its scope explicit: reviewed
knowledge consultation does not search all records or blob contents. Owned work
also receives `artifactSearch` directly; permissions remain in its existing
handler. A search result is a locator, not a claim of current contents or approved
Training. **Known coverage limit:** the existing Library similarity path ranks a
bounded cross-owner candidate pool before owner filtering. It can miss relevant
owned artifacts. It also lacks a uniform index-coverage receipt across all
concepts and artifact formats. These are remaining retrieval work, not fixed by
offering the tool. The [adaptive knowledge plan](../planning/adaptive-work-knowledge.md)
records the connected requirements and evaluation boundaries.

`TestSkillConsultationAdaptsWithoutRewritingInitialSnapshot` checks newly relevant
instructions, later deactivation and unchanged initial context across replicas.
`TestOwnedTrainingReadsReviewedTaughtSourcesAcrossReplicas` exercises the ordinary
caller gateway, actual returned passages, empty-corpus status, review changes and
replay/foreign-scope refusals with real storage. `TestKnowledgeConsultationReportsRetrievalWithoutCertifyingReadiness`
checks bounded composition and honest status. The owned-work prompt test checks
tool delivery across software, research, documents and answer-only sections.
These tests do not establish that a model will recognize every missing need;
that requires held-out goals, interaction evidence and measured interventions.

## Who may seed or train a knowledge domain (2026-12-08)

**Trigger.** `seedDomainContent`, `seedAllDomainContent` and `trainSpecialist`
spend model calls and the cluster's embeddings and write into a domain's
corpus, and any signed-in person could start one against any domain.

**Decision (owner, 2026-12-08).** One part, `execute app:training/seed`, seeded
on the owner role alone (`dsl/rbac/seeds.memql`) and given to others in
Users > Access. The two seeders declare it with `@requiresCapability`.
`trainSpecialist` asks for it in its handler (`mayTrain`,
`integrations/knowledge/train_specialist.go`), because the engine's own
training runs execute under their owner's stand-in role
(`auth.ContextWithPersistedOwner` with no captured grant), which the
annotation would refuse.

**Evidence the handler accepts in place of the part.** Internal origin, as at
every capability gate. Or the run's stored row, read through `workRunForOwner`
under the run owner and past the result cache: template `trainSpecialist`,
`triggeredBy` either `user.approved` (`work.TriggeredByApprovedTraining`,
written by `integrations/work/training.go`) or `refresh.cadence` (written by
the `knowledgeOpenRefreshWorkflow` recipe), and a stored input equal to the
call's arguments. The context's run is never evidence by itself: a person's
own goal, a compiled goal, a fork, a replay and a branch are runs too, each
with a trigger of its own.

**Alternatives rejected.** The annotation on `trainSpecialist` stops every
refresh and every approved request. Stamping internal origin on the template's
step would lift every other gate the step crosses, not this one.

**What opens a refresh (owner, 2026-12-08).** The cadence alone:
`knowledgeRefreshCandidateWorkflow` asks `knowledgeRefreshDue` and, when due,
takes the six-hour claim and opens the run. A second path opened a refresh
when a domain-updated event carried a `staleSignalCount` of three or more
(`RefreshCron.HandleDomainUpdated`, `knowledgeRefreshEligible`); nothing
subscribed the handler and nothing in this repository raises the count, so it
was removed rather than wired. The field stays on the concept, the seed stamp
still zeroes it, and a product that wants staleness to trigger a refresh
writes its own automation for it.

**Retries and re-runs.** A re-run keeps the run's row and may replace the
step's arguments (`common.StepOverride.Inputs`). One that changes only the
level, model or prompt keeps the stored input and is admitted; one that
changes an input needs the part, as does a derived run. A run row that cannot
be read refuses, naming the run.

**Who pays when a person starts one.** The part does not change the payer.
Model calls follow [Which account pays for a vendor call](#which-account-pays-for-a-vendor-call-2026-11-22):
the person's own key, or the cluster's account only for a holder of
`execute app:settings/clusteraccount`. Embeddings are always the cluster's
account, so the part is what bounds that spend and the corpus writes.

**Tests.** `TestSeedingAKnowledgeDomainRequiresTheTrainingSeedPart`
(`component/memql`), `TestTrainingADomainDirectlyNeedsTheSeedPart`,
`TestTheEnginesOwnTrainingRunsNeedNoPart` (runs the cadence's recipe and holds
the run it opens to the gate) and
`TestARunTheEngineDidNotOpenForThisTrainingNeedsThePart`
(`integrations/knowledge`), which fake the run read, and
`TestTheGateReadsTheEnginesTrainingRunFromTheDatabaseDB`, which writes the run
with `createWorkRun` and reads it back on another replica under the step's
stand-in role; `TestRefreshCron_AStaleSignalAloneOpensNoRefresh`
(`integrations/planner`) for the refresh trigger.

**Known limitations.** An approved request still admits any person who
approves training of their own specialist: the approval is the consent, and
that path was kept on purpose. A refresh of a domain with no owner opens its
run as the bare id `system`, which is not a system actor id
(`auth.IsSystemActorId` wants `system:`), so the router may find no account to
pay for it. That was read from the code and not observed on a cluster.

## Execution decision map

Explicit invocation is a supported automation entry path. The authoring emission
prompt previously described only event and cron triggers, causing a manual Work
request to return no constructs even though the loader accepts `@template`.
The prompt now distinguishes a caller-invoked template from an event/scheduled
automation: a template declares its args and carries no trigger; adding one
would introduce an unintended second execution path. Compilation still uses
Gate 1, and execution retains the caller's current authority, captured routing
and normal run lifecycle. This guidance creates no route grant and does not
bypass App delegation when the resulting automation actually calls an agent.
`TestTemplateIsAThirdWayToBeReachable`, `TestTemplateMayNotAlsoBeTriggered` and
`TestTheWorkTemplatesLoadAndAreCallable` cover the native loader contract. They
do not prove that a model will emit the requested automation correctly.

| Decision | Reason and resulting path | Implementation |
| --- | --- | --- |
| Select a model and execution route | Use the current policy and requested reasoning level. An Apps route does not grant tools, host access or ownership. Missing app-session wiring is a platform fault, not permission to open another machine. | [App session provider](../../../component/memql/app_session_provider.go) |
| Admit a delegated tool call | Recheck current ownership, agent role, captured tool ceiling, expiry and run lifecycle. Reject cancelled, superseded or foreign work. Shared storage allows the receiving replica to make the same decision. | [UTCP transport](../../../app/transport_utcp.go), [scope mutation guard](../../../component/memql/app_session_scope_guard.go) |
| Pause for information or access | Persist native context and exact server-observed public tool results before creating the request. Incomplete receipts or exceeded scan/byte bounds stop the pause path. App prose cannot certify an effect or reconstruct a continuation. | [Delegated source receipts](../../../component/memql/work_delegated_sources.go), [continuations](../../../component/memql/work_continuation.go) |
| Return after a native wait | Inspect the native control plane, including an answer that arrived before the app finished. Yield the old invocation without creating a second question or overwriting the resume. The adapter must expose this check to the agent loop. | [Human wait handling](../../../integrations/agent/human_wait.go), [production adapter](../../../app/adapters.go) |
| Rehydrate after an approval | Carry the exact new decision, then restore the required native checkpoint. Do not append the original conversation's source inventory to each approval: it is already represented in saved work, and repeated copies trigger unnecessary summaries. Fresh executions without a required checkpoint still receive that inventory. | [Work context](../../../integrations/agents/work_context.go), [continuation validation](../../../component/memql/work_continuation.go) |
| Resume filesystem state | An empty snapshot needs no restoration. A populated snapshot still requires supported restoration; do not substitute an empty workspace or replay completed effects. | [Automation resume](../../../component/automations/resume.go), [child continuation](../../../component/automations/child_continuation.go) |
| Associate returned evidence | The session runner supplies the native run and step, while the app supplies its reported model and effort. Resolve the owned artifact and its distinct backing file before stamping both; refuse missing, foreign or conflicting producer links. | [Artifact provenance](../../../component/worker/appsession_store.go), [session runner](../../../component/worker/runner.go) |

Returned Apps evidence is stamped as `app_session` on both the Library index
and its backing file. `producedByRunId` comes from the native invocation;
the file also records `producedByStepKey`, normalizing the session's canonical
step ID to the logical key used by Library filters and delivery receipts.
Reads use the owner's actor and a
fresh cross-replica view; only the trusted provenance mutations use internal
origin. File IDs are resolved through `sourceConceptRef`, not guessed from
artifact IDs. Non-file outputs receive the index stamp without an invented
file. An unbound conversation omits native identity fields, preserving any
existing association. A different nonempty producing run is refused rather
than rewriting history. These checks grant no access to another owner's data.

The index and file writes are separate, retryable read-merge operations. A
failed stamp is logged and returned to the runner without invalidating the
already completed app work; this is not an atomic two-row transaction or an
automatic backfill of older evidence. `TestAppArtifactProvenanceLinksOwnedFileAndRun`
executes the actual DSL against a required test database and covers both
rows, preserved bytes/metadata, unbound sessions, foreign/missing links and
conflicting runs. Runner tests verify native identity forwarding and that
unreported model/effort remain empty. MIME detection, file selection, duplicate
intermediates and byte-readback verification are independent of this repair.

`PrepareDelegatedFeedback` starts with the native context actually delegated,
including compacted memories and archive references. It appends only that app
session's observed exchanges in execution order and an unexecuted pending call.
It scans at most 16 pages of 16 receipts, with a 4 MiB retained exchange-content bound.
An individual source receipt exceeding 1 MiB records an explicit omission and
cannot be accepted as a complete continuation. These are refusal boundaries,
not permission to truncate evidence or silently reconstruct missing state.

Before counting retained bytes, a result larger than 64 KiB becomes an exact
reference to its already durable public source receipt. The call arguments,
call/result IDs and ordering stay intact; the reference carries the original
result's byte length, SHA256 and authorized `recallWorkHistory` arguments.
This avoids duplicating screenshot/document bytes in another archive and does
not invoke a summarizer. A missing source identity still refuses suspension.
The original per-receipt bound, scan bound and retained-content bound remain;
large call arguments cannot evade them. References make no semantic or success
claim and do not create Library files. Explicit artifact retention and image
inspection are separate steps. `TestDelegatedFeedbackReferencesLargeDurableResultsAcrossReplicas`
reproduces seven large results exceeding the old continuation bound and verifies
bounded resumption, unchanged originals, paired calls and recall on another
replica. The existing exact-feedback test covers unchanged small receipts.

`TestNativeContinuationDoesNotReinjectConversationSourcePreview` reproduces the
approval-resume duplication with a large source inventory and verifies that the
exact decision survives, fresh executions still receive source context, and a
mismatched decision is refused. This change affects prompt rehydration only; it
does not rewrite earlier checkpoints, discard journal records, or establish that
an operation ran. Existing continuation validation still refuses missing or
changed required checkpoints. Previously accumulated copies can still require
compaction, and end-to-end latency depends on the selected model and remaining
work; the regression is not a timing guarantee.

Default history discovery searches original tool fields across owned execution
receipts and compaction archives. Searching serialized consolidated context had
ranked newer recall requests, nested recalled answers, and generated call-ID
substrings ahead of the underlying evidence. The source search skips those
derived matches and reads at most eight pages of four records before yielding a
cursor. It does not silently fall back to recursive context search. Original
tool results saved only by compaction remain searchable, while explicit
checkpoint/conversation selectors retain exact bytes, indexes and offsets.
Argument-only matches select their completed tool result and identify the match
field; they never return raw assistant prose alongside the call. The bounded
directory filters excluded call arguments while preserving index slots.
Owner and earlier-conversation-run checks remain authoritative across replicas.
`TestWorkHistoryDefaultSearchSkipsRecallEchoesAndOpaqueIDsAcrossReplicas`
reproduces forty newer echoes and ID-only false positives ahead of an original
receipt, checks source hashes and archive-only recovery, and denies a foreign
owner. `TestWorkHistoryOriginalSearchPreservesOffsetsAndExcludesPrivateArchiveFields`
checks Unicode/JSON offsets, argument-only results and filtered directories.
These retrieval tests establish source selection and preservation, not improved
model completion time or successful downstream execution.

The active compiled instruction has a native retention marker separate from
the first and latest human messages. Approvals and guidance can arrive after
that instruction; they must not make its stage boundary eligible for summary
or archival. Context selection pins it verbatim, includes it in the retained
size floor, and passes a bounded excerpt into summary relevance. If the retained
instructions exceed a model's capacity, ordinary capacity checks still apply.
The marker retains a user-role message; it grants no permission or higher role.
Conversation history cannot supply the marker.

After exact checkpoint, owner and execution validation, resume restores the
instruction supplied by the executing automation. This repairs older checkpoints
whose unmarked stage instruction was compacted away. It replaces stale marked
copies and upgrades an identical legacy copy, while preserving completed tool
exchanges and later human corrections in order. It does not rewrite the saved
receipt. Empty or ambiguous current instructions fail rather than selecting a
contract arbitrarily. `TestWorkContextKeepsCurrentInstructionAfterApprovalAndGuidance`,
`TestRestoreWorkInstructionPreservesEffectsAndHumanCorrections` and the required
database continuation test cover retention, idempotence and exact effects across
replicas. This prevents instruction loss; it does not certify that a model obeyed
the stage, completed the work or delivered faster results.

Worker output backpressure must not prevent a disconnect from taking effect.
App chunks and model deltas watch the shared stream's cancellation while waiting
for buffer space. Delivery and channel closure are serialized, with the terminal
signal closed first to release a blocked sender. This preserves ordered output
while connected without letting an old connection prevent replacement.
Caller cancellation and model idle/operation watchdogs finish the local output
stream after requesting remote cancellation; a missing remote `End` must not
leave the parent's drainer waiting forever. The first terminal decision remains
authoritative if a late `End` arrives. These are invocation boundaries, not goal
lifetime limits or result acceptance, and local cancellation does not prove the
remote process stopped or that all artifacts returned.

The regressions in
[stream cancellation tests](../../../component/worker/stream_cancellation_test.go)
reproduce open drains after cancellation and a full app buffer ignoring a
disconnect. They also cover model idle/whole-call watchdogs, model backpressure,
late completion and concurrent send/finish under the race detector. These tests
establish the recovery defects independently; they do not prove that every live
offline report has the same cause.

## Computer capability discovery

The fleet catalog supplies a missing legacy `display=true` routing label from
a validated worker descriptor reporting computer use on Quartz or X11. This
lets current workers be discovered by existing display selectors without a
manual label. Explicit reported or operator labels still win; absent, invalid,
headless and unsupported descriptors do not infer a display. The projection
changes no stored registration, ownership, permission or consent. Action-level
dispatch and worker preflight remain mandatory.

The same projection is used on every replica through
`component/worker/fleetcatalog/store.go`. The required-database regression
`TestDisplayDescriptorSuppliesMissingRoutingLabelAcrossReplicas` covers supported
displays, explicit exclusions and invalid/headless descriptors. A routing-ready
display does not prove that a screenshot or UI interaction succeeded; those need
their own execution evidence.

### Reported worker failures

A worker denial or partial failure stays failed in both execution paths.
The dispatch builtin returns its receipt alongside a typed error, so a native
automation cannot journal the effect as completed. The canonical `workerHost`
and `workerComputer` tool handlers recognize only a receipt bound to that exact
tool and carry its immutable bytes through the ordinary result codec as a failed operation. UTCP reports the failure with an HTTP error. The cognition adapter classifies the reported failure as
non-retryable and retains its output. A generic transport error, an unrelated
tool, or a payload outside the declared worker result contract does not take
this path. Missing or invalid receipt evidence cannot authorize another dispatch.

This preserves the permission decision without turning a reported refusal into
a transport failure or a successful effect. Database-free coverage lives in
`TestWorkerBuiltinDoesNotCompleteAFailedForwardedEffect` and
`TestWorkerToolExecutionFailureKeepsOnlyTheDeclaredReceiptInBand`;
`TestWorkDBWorkerRefusalReachesCanonicalToolAndAdapter` checks the installed
tool and adapter on independent database-backed engines. Compile-only validation
of that last test does not establish its execution result.

### Native screenshots through Apps

After the existing tool and computer permission checks succeed, the UTCP
presentation adapter recognizes a successful `workerComputer` screenshot
receipt and supplies its exact PNG or JPEG bytes as UTCP image content. A
base64 string inside text is not a visual observation. Metadata, including the
worker receipt and coordinate scale, stays in a text block; an image-content
index, size and SHA-256 replace the duplicated base64 field. Both ordinary UTCP
and delegated Apps calls use this path. Delegated source recording saves the
exact image-bearing result returned to the app, so resume evidence agrees with
what was delivered rather than the old text-only representation.

The adapter accepts only the native successful worker envelope for the
screenshot action. It bounds encoded input to 4 MiB of image bytes and decoded
dimensions to 16 megapixels, validates the full PNG/JPEG and its declared size,
format and dimensions, and never fetches a URL or changes the pixels. Invalid
or oversized images retain their original text receipt with an explicit image
delivery failure. Capture is not retried and `isError` is not set for this
presentation failure: the underlying operation already happened. Failed
captures, unrelated tools and already structured UTCP content pass through.
No permission, owner, goal lifetime or native capture policy changes here.

The existing journal receipt-size limit still applies; the adapter does not
turn an oversized receipt into a Library artifact or relax retention bounds.
Image delivery, persistent artifact readback and inspection of the intended
interface are separate claims. A visible desktop screenshot of another app is
not a valid UI baseline. Test coverage in
`component/utcp/computer_images_test.go` checks both UTCP paths, exact delegated
recording, unchanged bytes, malformed/corrupt/oversized pixels and unaffected
tool results. Tests exercise both raw worker graphs and the engine's actual
single-text-block `ToolCallResult` envelope, preserving outer metadata without
duplicating its original image text. Mixed/already-image content passes through.
Live delivery and task-specific visual verification require
their own recorded observations.

## Claude print-mode prompt transport

The worker hands Claude Code one complete text prompt through a private stdin
pipe, closes it, and drains stdout/stderr concurrently. A large retained review
can exceed the host's per-argument `exec` limit before the CLI starts; text stdin
avoids that transport limit without truncating evidence or changing model context
limits. Claude's [input-error reference](https://code.claude.com/docs/en/errors)
documents stdin as an alternative to a positional prompt. Its
[print-mode guide](https://code.claude.com/docs/en/headless) documents a 10 MB
stdin cap; an upstream refusal remains a failed turn, not permission to shorten
the input or fall back to an incomplete argv prompt.

Only the harness owns this finite pipe. The engine cannot write interactive
input into a running App. Follow-ups are still separate authorized turns,
resuming the recorded session ID. Model/effort, response schema, tool grants,
workspace and UTCP boundaries stay in their existing flags. A missing pipe,
short write, write error or failed close terminates the supervised process group
and fails the turn even if a result event claims success. Cancellation stops the
same group, unblocking a pending writer; the process is reaped and no prompt is
automatically replayed. There is no new durable transport state to restore on a
replica change; the existing recorded session reference remains the continuation
boundary.

`claudeinput_test.go` exercises large exact input, EOF, output backpressure,
transport failures and cancellation without a real model. Existing Claude grant,
schema and resume cases preserve those contracts; app-session tests check stdin
through the actual supervisor and whole-process-group cancellation.
`TestClaudePromptLeaderExitClosesInputAndStopsDescendant` covers a CLI leader
exiting while a descendant keeps stdin open but redirects both outputs. The
supervisor's `Cmd.Wait` closes its `StdinPipe` writer before returning, which
unblocks input delivery; its failure then stops the remaining process group.
Group signaling uses the original spawned PID assigned by `Setpgid`, because
looking up the group after the leader has been reaped misses surviving children.
These tests prove byte delivery and lifecycle behavior, not a particular
installed Claude version's model response or successful review of a live PR.

## Evidence and reuse

| Decision | Reason and resulting path | Implementation |
| --- | --- | --- |
| Reuse existing research | Prefer relevant authorized originals when freshness and applicability are established; refresh only missing evidence when economical. This is shared guidance, not a guarantee of identical model choices or a grant of cross-goal access. | [Work reply guidance](../../../dsl/agents/prompts/workAgentReply.tmpl) |
| Distinguish an original from a preview | Project paired executed source calls/results. Exclude generated prose, secrets, pending calls and retrieval wrappers; keep the complete journal separately. Preserve historical indexes when projection rules change. | [Source projection](../../../component/memql/work_source_context.go), [history retrieval](../../../component/memql/work_history_sources.go) |
| Search older receipts efficiently | Scan at most eight four-row pages per call, stopping on matches or a useful directory. Keep the last cursor for older records. This reduces empty model round trips without making scans or response size grow with the full journal. | [History retrieval](../../../component/memql/work_history_sources.go) |
| Read a saved file | Resolve Library bytes through the configured storage integration and recheck owner, revision and content constraints. Metadata or a blob reference alone is not evidence that content was read. | [UTCP bootstrap](../../../app/transport_utcp.go), [Library integration](../../../integrations/library) |
| Retain versus reuse a working resource | Save useful deliverables and bounded supporting evidence with provenance. Keep checkouts and dependency caches as working resources; do not archive an entire repository by default. Preserve explicit omission/error records when a file cannot be retained. | Shared work guidance and the companion worker's artifact collector |

Exact source history selects the current owned run or an earlier run in its
saved conversation. An arbitrary run ID, even for the same owner, is not an
authorization grant. A checkpoint/message index addresses the unchanged source;
`nextOffset` pages its serialized characters and `cursor` searches older rows.
Byte recovery and content verification are different from semantic retrieval.

## Verify the delivered target

The shared [execution guidance](../../../dsl/agents/prompts/workAgentReply.tmpl)
distinguishes changed inputs, produced output and the target consuming that
output. This belongs in the common workflow prompt, not a Go-specific command
or a repository-name switch: a service may require compilation and restart, a
frontend may require a bundle rebuild, an interpreter may reload automatically,
and a document may require a fresh export. Discover the applicable procedure
from the project's instructions and current target, with bounded reads.

The automatic-reload path requires an observation that the target received the
change. The explicit-transformation path uses the supported authorized build,
export or load procedure and then checks the actual result. A later-stage path
hands off exact changed inputs, existing checks and the remaining delivery gap.
Source tests and mocks support these checks but do not prove that the requested
target changed. A build/content identity links the output to that target;
behavioral or visual inspection establishes the requested result. Retained
procedures carry their source version, scope and evidence so subsequent work
can check applicability economically instead of repeating setup research.

Authority is evaluated against the whole request and recorded decisions. Do
not ask again for a local rebuild or verification action already authorized;
do not turn source-edit permission alone into production deployment or broader
access. Existing native operation gates remain in force.

This is reusable model guidance, not a new deterministic deployment verifier,
an automatically promoted reviewed skill, or proof that a model obeys it. The
owned-turn prompt and delegation checks validate delivery of the instructions;
the supervised goal must still supply observed target identity and outcome
evidence. A screenshot of an old running build cannot close that evidence gap.

## Apps placement before the execution claim

A whole-step App session belongs to the agent that holds its computer's stream.
A single inference call can be forwarded, but the running session and its tool
conversation cannot. A retry previously let either agent win the shared run
claim; the streamless winner then reported no available App while another agent
held every eligible computer. Changing provider or granting computer access
would not repair that placement error.

For a persisted owner-selected `route:apps` or explicit `app:` source, the agent
reads the owned journal and current App doors before claiming. A local eligible
stream competes normally. An agent that sees only eligible peer streams yields
without consuming the claim. The probe restores the current persisted owner and
uses existing allow, sign-in, heartbeat, routing and quota filtering. It never
opens a session, changes the selection cursor, supplies an owner choice or grants
native computer tools. A read failure is unknown, not an empty fleet. With no
eligible door anywhere, normal execution can report its existing NoModel result;
placement neither silently falls back to paid inference nor waits indefinitely.
The actual execution gate still checks authority, cancellation and stream state.

Human settlement preparation remains first. A targeted model override keeps its
requested App; an override to another source and mixed-source replay histories
keep their existing placement. Auto and policy-chain routes retain ordinary
arbitration. This change does not migrate an active session or solve a later step
that changes sources, a stream that moves after preparation, or an unavailable
UTCP service. Those remain execution-time refusals with the existing journal and
recovery controls.

A stale Apps run can be recovered even when the maintenance leader executes no
steps. `work.run.recovery` is a scheduling hint on the existing durable run
lifecycle channel, not a graph write. It carries only run/owner identifiers and a
hash of the stored generation, routing and real heartbeat. Receivers re-read that
exact owned state, require it still to be stale and eligible, and use the same
run/answer claim. Delayed hints cannot adopt a newer answer or rerun.

The sweep waits at most two seconds for an actual recent shared claim, measured
on the same database clock that timestamps arbitration. A message
being sent is not execution or progress. Claim acquisition and the sweep's final
fresh-read/abandon decision share one run-specific Work decision gate, so neither
can invalidate the other's admission between read and write. Canonical and bare
run identifiers retain their historical claim spellings; the shared gate and
exact alias reads honor either existing claim with its unchanged lease rules.
A recent real claim
protects the claimant's first-heartbeat gap for only the existing heartbeat
window. An old claim never renews that protection; an unclaimed or dead run
still reaches its normal abandoned state. Unknown storage/delivery state is
reported and left undecided. No heartbeat, goal acceptance, result, permission,
new generation or separate execution lease is manufactured.

Regression coverage is split at the actual seams:
`TestWorkDBAppsRetryIsClaimedOnlyWhereTheComputerStreamLives` uses independent
engine caches, the production dispatcher preparation and real shared claims;
`TestAppDispatchDBClaimAndAbandonArbitrateAcrossReplicas` forces both decision-lock
orderings against PostgreSQL; the companion stale-state test covers old claims,
changed answers, cancellation and reruns. `TestRunRecoveryHintSurvivesRouteGapWithoutBecomingAGraphWrite`
exercises the existing durable delivery hop. App doors and the eventual model
invocation are fixtures in the dispatch test; these checks do not claim a live
computer session, UTCP readiness or production rollout was verified.

The maintenance leader can be the identity node, which is not a mesh node type
(2026-11-29). The cluster phase installed the run claimer, the recovery
publisher and the RunDelivery producer only for mesh nodes, so a sweep led
from identity answered "Apps recovery requires shared claim observation" on
every pass and the stale run was neither recovered nor closed for as long as
identity held the lock. A non-mesh node that hosts the Work integration now gets
the same strict claimer, the local bus as publisher and a producer-only
RunDelivery over a durable-only substrate (`app/work_recovery_off_mesh.go`); it
installs no dispatcher or compiler, so it still executes nothing, and the hint
reaches the agents through their durable consumers rather than the mesh. The
producer also publishes identity's own run writes durably, which is additive for
the reason the consumer claims before executing. Wiring test:
`TestWorkRecoveryOffMeshInstallsTheSweepsSeams`; the durable hop itself is the
test above. Not verified on a live cluster.

A failure that stops the sweep acting on one run (its authority cannot be
restored, its Apps recovery cannot be decided) is reported at WARN once per run
and path on each process, then DEBUG while it is the same failure
(`integrations/work/authority_notes.go`). A role-test persona's run whose
grant expired with its session fails that way permanently: nothing may act as
the persona without its live session, so no pass can resume or close it, and
the run stays in flight. Closing such runs when a test ends is an open owner
decision, not something the sweep does. Test:
`TestSweepReportsAStrandedRunsAuthorityOncePerRun`.

## Context pressure and optional work

### An answer received before the App stops

An approved invocation can take longer to unwind than the two-second dispatch
readiness wait. The decision event then leaves its answer claim unspent. The
local Ask trial exposed a missing wakeup: the App stopped seven seconds after
the answer, but the cron leader was an identity node with no dispatcher, so its
sweep abandoned the approved run instead of resuming it. The previous regression
explicitly invoked an agent's recovery entry and did not cover that topology.

After the executor saves its suspended receipt, `workRunDispatcher.report`
freshly checks the same answer, owner-readable run, execution generation,
cancellation and absence of running steps, then re-offers the ordinary run
event. The existing same-answer claim and execution fences remain authoritative;
there is no new permission, generation, replay rule, lease or polling interval.
An unanswered wait remains parked, a later answer follows its usual event, and
a stale settlement cannot adopt a newer rerun. The stopped invocation's cancelled
context is detached only for this bounded metadata read, retaining its actor;
dispatch independently restores persisted owner authority again.

`TestWorkDBHumanSettlementWakesWithoutExecutingSweepLeader` reproduces abandonment
with two peer engines, an early real permission decision, a delayed nested
receipt and an actual non-executing sweep integration. It checks same-answer
dispatch without a manual agent sweep, stale-answer/generation refusal and
duplicate event/settlement suppression. Existing recovery tests retain coverage
for claimant death, lease takeover, cancellation and uncertain effects. This
repair does not rewrite the trial's already-abandoned execution or make its
manual recovery an uninterrupted run.

Prerequisite recovery preserves prepared work. The shared execution prompt
distinguishes an operation that could not start from a produced result that
failed validation. It asks for the specific missing setup information, input
freshness checks, partial-effect reconciliation and the normally authorized
repair, rather than a new source survey or regenerated artifact. Reads should
deduplicate resolved aliases and retrieve bounded relevant passages. This is
goal-independent model guidance, not a new automatic installer, filesystem
grant, or guarantee that the model will choose the cheapest recovery path.

Known context-capacity refusals at a reasoning boundary use the existing native
model-call checkpoint suspension. Proactive compaction enters it directly after
its bounded attempts; provider overflow first tries the strictly smaller context
handoff. Both streaming and non-streaming loops preserve the current exchange
before returning `HumanWait`. A generic failed-step Retry creates a new execution
version and therefore cannot stand in for this suspension. No historical
waiting links are invented, and uncertain in-flight tool failures never enter
this path.

`workModelCallRecovery` supplies the capacity-specific question; the native
engine enforces zero further automatic retries for this case, unchanged owner,
run, goal and execution identity, and a saved checkpoint before publishing the
question. Another replica verifies that checkpoint and resumes the same child.
Storage errors, authorization failures and cancellation are not context-capacity
signals. `TestContextCapacitySuspendsExactPreparedWorkInBothLoops` reproduces the
lost suspension and checks a retained prepared call and completed effect.
The `context-capacity` cases in `TestWorkDBModelCeilingKeepsExactNestedProgress`
exercise actual nested journals, the public approval decision, peer dispatch and
resume without replaying the completed read or workflow prefix. The other cases
retain coverage for failed checkpoint writes, stale work and changed bindings.

Completed old calls whose arguments alone exceed the checkpoint model's input
window are archived before semantic compaction spends calls on smaller history.
This handles large file/image transfers without depending on a tool name or
task category. The same selector protects authority, the active instruction,
original/latest human requests, incomplete pairs and the latest exchange.
At most eight exchanges of at most 4 MiB are archived per pass, largest first;
each exact source is durable before its incomplete preview enters active
context. This creates no semantic summary and never replays an effect. Failure
to store an archive stops compaction; ineligible or larger exchanges remain for
the existing bounded path. `work_context_large_calls_db_test.go` reproduces
unnecessary inference before this ordering change and verifies zero summary
calls plus exact cross-replica readback afterward. Ordinary small receipts,
instructions and the fresh tail remain verbatim in that regression.

Capacity pauses and provider-call ceilings share the native checkpoint decision
path. The pause writer emitted `context_capacity`, but its classifier recognized
only `model_call_ceiling`; Retry consequently created an ordinary rerun with a
new generation and empty override, and exact checkpoint validation refused it.
The classifier now recognizes both exact failure kinds. Owner/receipt checks,
override equality and execution lineage remain enforced; capacity decisions do
not renew progress limits or grant operation permission. The required-database
`TestContextCapacityDecisionPreservesCheckpointGenerationAcrossReplicas` follows
the actual pause writer through Retry and guidance on another engine, retaining
the Astra/xhigh override, generation, spent budget and exact completed exchange.
This prevents new invalid reruns; it does not rewrite a previously failed run's
history or prove that its downstream work has resumed.

Memory-only history can remain over budget after the last fresh exchange has
been summarized. Semantic selection deliberately refuses to re-summarize those
derived claims, but sharing that restriction with exact archival stranded an
otherwise shrinkable context. The storage selector now accepts eligible
memory-only spans, including at the semantic pass's no-candidate exit. It keeps
the same pinned authority, original/current requests, newest decision, pending
calls and fresh exchange. The existing eight-storage-attempt bound and strict
size-reduction check remain; each exact source is durable before its reference
is published. There is no new model call, enlarged window, permission or effect
replay. `TestWorkContextArchivesMemoryOnlyHistoryWithoutAnotherSummary` reproduces
the capacity refusal and verifies both retained archive layers on a second
database-backed engine, immutable continuation bytes and refusal at a hard
target that cannot fit required inputs. This is a synthetic reproduction, not
proof that the live continuation has completed its downstream verification.

[Context management](../../../component/memql/work_context.go) first archives
bulky completed results, then uses a bounded semantic pass over complete older
exchanges. It preserves authority, current human direction and pending tool
protocol. After eight semantic attempts, exact archival of remaining completed
results gets a final chance to fit the target without more inference. A request
whose small calls and previews still exceed the target can offload whole older
completed exchanges, including arguments. This final pass makes at most eight
storage attempts of at most 4 MiB each and never calls a model. It uses the same
protected-unit selector and saves exact bytes before returning an incomplete
preview/reference. This handles dense histories that per-result offloading
cannot shrink, while refusing to fabricate a semantic summary. A request that
still cannot fit fails with its originals retained.

Semantic summary identity includes both source bytes and task relevance. This
prevents an old request's focused summary from silently answering a changed
request. It also means fresh human direction can legitimately cause new summary
calls. Exact archives remain reusable independently. Do not remove the relevance
key merely to improve a latency metric; assess instruction retention as well.

[Observation indexing](../../../component/memql/executor_mutation.go) happens
after the durable write and is optional. It skips administrative labels and
indexes meaningful summaries instead of archive hashes. Its five-second child
deadline preserves the caller's authority and earlier cancellation. Optional
knowledge search is bounded similarly; required instructions and evidence reads
must not be converted into optional failures. A failed vector write can reduce
semantic recall until backfill, but does not remove the exact journal source.

Optional Training similarity retrieval uses a five-second child deadline for
its query embedding. A timeout of that child records `embedding-timeout` on the
normal owner-scoped selection receipt and contributes no passages. Caller
cancellation, ownership/source failures, provider errors and explicit evaluation
lessons still propagate. This prevents a cold or busy optional inference door
from spending an entire turn before execution. Coverage includes
`TestOptionalTrainingVectorBoundsOnlyItsOwnWait` and required-database
`TestOwnedTrainingReadsReviewedTaughtSourcesAcrossReplicas`, including omission
readback on another engine. The Training interface is unchanged.

Conversation recall reserves time for its exact-source fallback. Semantic
search and lazy historical backfill share at most ten seconds, or half the
caller's remaining deadline when shorter. An initial provider failure skips
backfill rather than retrying the same unavailable embedding path. This bounds
optional work without changing the embedding worker's memory guards.

After that phase, source validation and exact phrase search use the original
authorized context. Caller cancellation still fails the request; it is never
detached. The response explicitly reports semantic unavailability, and an empty
exact phrase result does not imply that no memory exists. It may require another
phrase or page. `TestRecallMemoryKeepsExactFallbackAfterEmbeddingTimeout` blocks
the semantic provider until its deadline and verifies that another engine still
reads the owner's original conversation from the database, then checks caller
cancellation. It does not prove semantic retrieval or indexing is available.

## Progress windows and result acceptance

Time and model-call estimates bound a work window, not a goal's lifetime.
`integrations/work/progress_continuation.go` renews only after substantive new
source facts, native capability contracts or a verified human answer, under
the shared run decision lock. The
old three-automatic/sixteen-total caps and fixed two-hour context deadline are
removed. Monetary limits, scoped permissions, cancellation, per-operation
watchdogs and the existing stalled-loop detector remain independent.

A stale serving replica can still write a hard call/time stop using the retired
lifetime policy. Refresh every role that serves the affected path: the BFF's
interactive approval, the agent's execution and the planner's replan/remedy
each need their actual runtime build identity verified. A fresh agent pod alone
does not establish planner compatibility. Read startup build-identity logs;
do not launch the engine with an assumed `--version` flag (older binaries ignore
it and start another server). Local repairs use the supported role-scoped dev
build and must preserve unrelated release candidates and active CI.

After such a repair, the existing discussion action can reconsider a saved
hard replan call/time stop only if fresh owned state proves its versioned, already
renewed window covers recorded spend. The original approval remains unchanged;
guidance neither adds a window nor clears spend, credits or the evidence epoch.
The answer and release still use the ordinary receipt gate and exact wait, and
recovery after a partial write repeats the same fresh check. Genuine monetary
limits, exhausted windows, missing/malformed state, closed goals, cancellation,
foreign ownership and result reviews refuse. The saved replan reason survives
before the latest correction; inference still reconciles receipts and passes
explicit provider caps at admission. `TestStaleProgressStopRechecksExistingWindowWithoutRenewal`
and `TestProgressStopRecheckDBAcrossReplicas` cover this boundary, including a
lost release, a newly tightened monetary cap, idempotent recovery and a provider
hard cap that still refuses after recovery.

An `unevaluated` admission stop is a failed check, not measured exhaustion.
The same discussion gate may reconsider that saved replan inside its current
initial or renewed allowance, with complete recorded usage and current owner,
goal, wait and artifact checks. It never recognizes recovery by matching prose,
rewrites the old question, grants a phase claim, renews a window or clears
usage. New questions describe verification failure accurately and remain closed
until that gate succeeds. The retried native phase must still pass fresh logical
and provider admission; unavailable accounting or an explicit cap still refuses.
`TestUnevaluatedStopRecheckDBAcrossReplicas` covers a saved answer, failed release,
tightened monetary limit, peer recovery and unchanged cumulative accounting.

Provider admission recognizes compiler ownership, a claimed remedy's exact wait,
or an answer validator's exact completed version through private native context.
Ordinary waiting/compiling contexts cannot mint that evidence. Remedy and answer
check deadlines start before claim/preparation, so delays cannot extend their
claim window. Compiler ownership is rechecked against its persisted node and
heartbeat. Stale phases do not turn into execution authority when status changes.
Only current execution, compilation and remedy phases can renew progress from
fresh completed evidence; terminal answer validation cannot renew. The native
cross-replica tests in `provider_phase_db_test.go` exercise admission, claim
expiry, changed waits/owners/nodes, cancellation, progress-credit consumption
and unchanged provider caps. Runtime role versions must include these gates;
changing a saved run's status to bypass them is not a recovery procedure.

Recovery observes that same current cumulative window. `ModelCallBudget`
previously reloaded the original goal estimate after calculating the renewed
allowance, so a run beyond its first window appeared permanently exhausted to
compaction. This forced exact archival even when the current window could fund
a semantic checkpoint. The observation now uses the fresh progress-adjusted
allowance and unchanged reconciled usage. It cannot renew a window or admit a
call; provider caps, monetary limits and dispatch checks still apply. Unit and
cross-replica database regressions cover peer renewals, workload allowance
changes and usage retention without writes. This restores the compactor's
budget choice; it does not guarantee that a model follows archived evidence.

Counters never reset on renewal. A human-directed restart opens a new evidence
epoch; receipts older than that epoch cannot fund another window. Automatic
renewal does not advance that timestamp: doing so would discard receipts that
arrive during the read/write interval. Existing legacy cutoffs remain in force.
Receipt reads page beyond non-progress successes and consumed evidence, stopping
at a page with fresh credit. Each read has a 30-second watchdog and bounded page
memory; a failed page refuses renewal instead of asserting no progress.
Consumed facts have immutable, deterministic owned receipts;
only the latest 100 keys stay in the active index. The target window survives
a partial write, so a second replica can finish the update without reusing or
losing the credit. The textual source signal deliberately excludes opaque exec
output, polling and work notes; it does not certify task relevance or correctness.
Other effects need their own verified native evidence or scoped owner feedback.

Native agent and Apps/UTCP source receipts use the same bounded source-content
parser. The delegated recorder derives its protected digest only from a registered
query's executed result, never from model arguments or submitted prose. It keeps
the existing exact source exchange for recovery. Failed results, work journals,
opaque commands and equivalent source facts cannot supply another credit.
`TestDelegatedSourceReadsRenewProgressAcrossReplicas` executes a museum-note read,
records it through the delegated path and renews on a peer; unchanged, failed and
argument-forged results refuse renewal. The UTCP adapter's existing receipt test
covers dispatch forwarding into this recorder.

The provider boundary reserves actual attempts, including owned embeddings and
HTTP retries, under the same workload gate plus its admission gate. Its immutable
cumulative head is timestamp-fenced across peer clock skew. This replaces the
compiled 600-call lifetime backstop for governed work; an explicitly configured
call cap remains hard. Missing wiring, malformed accounting, foreign ownership,
closed goals and declared spending ceilings refuse admission. Old runs retain
their logical baseline and mark historical transport attempts unknown; they
cannot certify explicit hard caps or goal monetary limits without recovery.
Logical-answer reconciliation pages fresh receipts and removes confirmed entries
from its bounded pending index, rather than retaining every historical ID.
Provider admission reads that local logical total before taking either shared
gate; it never takes the local budget mutex while holding a gate. Logical
admission may hold that mutex while waiting to renew, so the reverse order would
deadlock. `TestProviderAdmissionDoesNotInvertConcurrentProgressLocks` forces that
overlap with a peer completion and verifies both admissions finish.

Provider admission also distinguishes execution from native work phases. A
`running`-only test incorrectly refused the compiler's first classification call:
the receiving planner had correctly claimed a run whose status was still
`compiling`. Widening that test to all waiting or finished runs would allow stale
contexts to infer after work stopped. The native entry paths instead attach a
private, call-local phase stamp after their existing admission gates. The shared
helper returns only binding data; each entry path creates its own context so
the package's no-returned-authority-context check remains enforced:

| Phase | Fresh evidence checked under the workload gate | Stop condition |
| --- | --- | --- |
| Compilation | The claimed planner's recorded node and heartbeat still match the compiling run. | Cancellation, a changed owner/goal or compiler, or any status transition. |
| Replan or repair | The waiting run still names the exact remedy kind, step and `since` value claimed by the receiving planner. | A later wait, human approval wait, cancellation, status change or expired operation window. |
| Answer validation | The designated answer-check path has selected an exact succeeded run revision and completed step version; its configured cross-replica claim still bounds the call. | A changed run or step version, cancellation, or the original check deadline. |

Each entry path constructs its stamp in the call that uses it. No helper
returns a stamped context: `TestNoMethodReturnsAContext` enforces that boundary.
The stamp keeps its original phase identity and deadline; provider admission
still checks fresh run evidence.

Ordinary waiting and terminal contexts remain refused. Even if a stamped run
returns to `running`, its old compiler or remedy context cannot borrow execution
authority. The answer-check path preserves its existing behavior when no claimer
is configured; that does not let a caller manufacture the private phase stamp.
Owner authentication, goal ownership, current cancellation and cumulative
provider reservations remain mandatory for every phase.

The remedy's ten-minute context and phase expiry start **before** its
fifteen-minute claim is acquired. The answer check's fifteen-minute context and
expiry start before its claim and prompt preparation. Claim latency, scheduling
delay and rendering consume these original windows; they cannot create another
window or leave inference running after its deadline. These per-operation limits
do not close the goal or reset usage. Compilation has a different durable
ownership contract: its recorded heartbeat prevents a later claimant from
restarting the same compile after a lease expires.

The stamps are native context values, not DSL arguments or serialized grants.
The provider boundary checks them before Fleet transport. A receiving planner
builds its own stamp from its newly admitted operation, without relying on
intake-node memory. A restart must return through the existing claim and recovery
path; retained accounting receipts survive independently of the temporary stamp.

The required-database tests in
[`provider_phase_db_test.go`](../../../integrations/work/provider_phase_db_test.go)
cover `TestProviderAdmissionCompileCrossesReplicaBeforeExecution` (including the
original refusal), `TestProviderAdmissionRemedyIsBoundToClaimedWaitAcrossReplicas`,
`TestProviderAdmissionAnswerCheckBindsSucceededVersionAcrossReplicas`,
`TestProviderAdmissionRemedyClaimDelayConsumesOriginalWindow`, and
`TestProviderAdmissionAnswerCheckCannotExtendClaimDuringPromptPreparation`.
They verify admission, stale-context refusal and durable accounting through
separate engines. They use a provider-boundary probe, so they do not establish
live Fleet availability or successful installed-cluster rollout; those still
require a fresh end-to-end inference on the deployed revision.

Admission and progress-credit receipts also bypass optional observation indexing.
Their labels contain no reusable finding, and embedding one while its accounting
locks are held would recursively request provider admission and deadlock. This
does not bypass an embedding's permission or spending checks: no embedding is
requested. Exact owned receipts remain durable and queryable.
[`TestAccountingReceiptsPersistWithoutRecursiveEmbedding`](../../../integrations/work/accounting_embedding_db_test.go)
exercises both writes through a real engine with indexing registered;
`TestWorkObservationIndexesMeaningInsteadOfArchiveLabels` retains meaningful
checkpoint indexing while excluding both administrative receipt kinds.

Regression coverage includes
[`TestProgressDBWorkflowAcrossReplicas`](../../../integrations/work/progress_continuation_db_test.go)
(400 facts, replay after eviction, partial-write recovery, more than 100
non-progress successes and an arrival during renewal),
[`TestProviderAdmissionsReserveAcrossReplicasAndKeepHardLimits`](../../../integrations/work/provider_admission_db_test.go)
(concurrent admissions, skew, monetary limits and legacy uncertainty), and
the [logical accounting tests](../../../integrations/work/runceilings_union_test.go)
(5,000 receipts and refusal of regressed reads). Provider estimates are not billing
reconciliation; no test invents unavailable historical transport usage.

Execution writers no longer close goals on success, failure or cancellation.
`workAcceptGoalResults` accepts an exact finished run revision only from its
owner's interactive request. It serializes with rerun, branch, replay and cancel, refuses newer or
live results, persists optional feedback and is idempotent for the same decision.
`cancelGoal` also refuses calls from running agents. A person can accept a useful
partial result, so acceptance does not require the model's success label.
Initial plan approval and final result acceptance are separate decisions.
New executions of a closed goal require the owner's interactive request;
an agent cannot undo an acceptance by replaying or branching the result.
`TestGoalAcceptanceDBPreservesOwnerDecisionAcrossReplicas` exercises acceptance,
refused model reopening, explicit owner continuation and stale acceptance refusal
through separate engines. Connecting result acceptance to the interface remains
pending; the endpoint alone is not a verified owner review experience.

Coverage: `TestProgressContinuationsRequireNewWorkBeyondLifetimeCaps`,
`TestProgressCanRenewAfterDaysWithoutALifetimeLimit`,
`TestProgressFeedbackEpochDoesNotRecycleOldEvidence`, the required-database
`TestProgressDBWorkflowAcrossReplicas`, and `TestAcceptGoalResultsRequiresExactHumanReviewedResults`.
These tests are not a months-long soak. Usage reconciliation still has its
separate fail-closed receipt tracking bound; it must not be described as
unbounded in-memory tracking or as owner acceptance.

## Recovery boundaries and remaining limits

An `inferenceUnavailable` wait with a retry time now reaches agents from its
run event, as transient retry waits already did. The cron leader can be a node
without an executor; asking only that leader to dispatch left restored
subscriptions waiting indefinitely. Each agent arms one local timer per exact
wait. A non-agent sweep reannounces an unchanged overdue wait with a heartbeat,
so agents that restarted after the original event can recover it too. That
backstop requires the updated sweep on the current cron leader. During a rolling
deployment an older product node can take the lease, so an agent also rebuilds
its timers from the durable in-flight projection after its own `system.startup`
event. The read uses the existing compiled maintenance principal and passes no
maintenance authority into execution. Each timer restores its run owner's actor.
Projection readiness is retried within a one-minute startup operation; failure
is logged and leaves the saved waits to later events or an updated sweep. Node
readiness is not blocked, and provider work does not run under that watchdog.

The timer re-reads under the restored owner's authority and claims a leased key
bound to the run, approval, wait start and retry time. Bare event IDs and canonical
projection IDs share one timer identity and the existing canonical claim spelling;
otherwise a late event could claim the same wait a second time. The executor checks that
identity and goal again; changed waits, cancellation, closed work and driver-owned
runs are refused. Recovery preserves any existing rerun request, completed
prefix, routing, overrides, usage and progress extensions. It does not consume a
new human answer, select a paid provider, or treat a cost-ceiling approval without
a retry time as automatic permission. A dead claimant leaves a lease for the
sweep to retry; fresh events alone are not proof an external effect is repeatable.

[`inference_waits_test.go`](../../../integrations/work/inference_waits_test.go)
covers early/duplicate timers, stale waits, cancellation and missed events.
[`TestWorkDBInferenceWaitRecoversAfterRestartWithoutReplayingPrefix`](../../../app/work_inference_recovery_db_test.go)
uses separate engines, the real Postgres claim and executor, a non-agent leader
or startup recovery without any scheduler announcement,
and held prior execution claims. It checks one unfinished effect under a saved
rerun request, refusal to repeat an unclassified effect without that request,
retained prefix, and unchanged usage/extension counts.
These fixtures do not certify a provider's actual account availability.

Failure Retry creates a new execution request but preserves the failed step's
latest admitted version override. Creating that request with an empty override
restored the compiled section prompt and default routing after an owner had
replaced them. The recovery path now copies the same step's instructions,
inputs, whole-prompt flag and model/effort; it does not borrow a neighboring
step's override, revive an older cleared override or restore a workspace
snapshot. `overrideRequestedAt` retains instruction chronology separately from
the new request's timestamp, so later owner corrections still take precedence.
Missing, malformed or future instruction times refuse recovery rather than
falling back to a bare run or assigning the retry's fresh timestamp.
The two-engine installed-builder regression covers failure decision through
resumed native input; unit tests cover empty, stale and different-step settings.
This does not make a new failure rerun an unchanged-checkpoint continuation or
grant permission to replay an operation.

Ordinary Ask follow-up routing considers preparing, running and waiting goals.
An abandoned goal is outside that active set, so ordinary intake can create new
work. Use the original request's explicit recovery/guidance controls when
continuing it; do not describe automatic routing to abandoned work as supported.

The software-development guidance asks for source discovery, visual and
interaction checks for UI work, native checks, authorized delivery and cleanup.
Those instructions do not prove that a particular goal completed them. Keep
actual source revisions, screenshots, tool receipts and CI results with the work.
Likewise, login guidance should request a separate browser tab and verified
resume; a written instruction is not an end-to-end login test.

## Regression evidence

| Contract | Regression coverage |
| --- | --- |
| Exact delegated checkpoint, native wait and early answer | [Delegated feedback database tests](../../../component/memql/work_delegated_feedback_db_test.go) |
| Owner, lineage and unchanged continuation bytes across replicas | [Continuation resume database tests](../../../component/memql/work_continuation_resume_db_test.go) |
| Original-source projection, wrapper exclusion and stable paging | [Source projection tests](../../../component/memql/work_source_context_test.go), [history database tests](../../../component/memql/work_history_sources_test.go) |
| Context exhaustion, exact archives and summary reuse on another replica | [Context selection database tests](../../../component/memql/work_context_selection_db_test.go), [fresh-result tests](../../../component/memql/work_context_fresh_result_witness_db_test.go) |
| Meaningful optional indexing and caller deadlines | [Work progress tests](../../../component/memql/work_progress_test.go) |

Required-database tests must run with `MEMQL_REQUIRE_DB=1` against the supported
disposable test database; a skipped test is not validation. Report the exact
commit and test result separately from live workflow evidence. These tests do
not establish complete UI delivery, arbitrary cross-goal freshness, all worker
artifact formats, or a completed login handoff.

## Package confirmation and connection loss (2026-10-25)

A production `0.31.2` confirmation was cancelled when its browser WebSocket
closed after a missed ping response. The BFF recorded `context canceled`
while closing the deployment and writing its audit; the heartbeat sweep later
recorded `deployment_abandoned`. The saved report and source snapshot survived.
This establishes request-lifetime coupling, not a proven WebSocket dispatch
concurrency defect. Background analysis already detached from the request;
confirmed execution did not.

The temporary bootstrap uses the existing Go SDK over native gRPC, under the
normal owner session, with a reviewed fresh parked-attempt receipt and one
exclusive durable confirmation intent. A lost response remains uncertain:
observe the exact deployment and never replay the call. The original temporary
operator's 8 top-level / 30 offline cases passed, including the actual SDK/protobuf result
boundary. That proof does not establish a successful live deployment or DSL
loading on every consumer.

MemQL OS now confirms a parked attempt in the background. The server claims the
existing parked row under the package's database gate before acknowledging;
concurrent synchronous confirmation shares that gate. Background confirmation
requires the saved report and, for a repository source, the saved snapshot, and
refuses a redirect to another attempt. Execution keeps the caller's authority,
detaches transport cancellation under a budget derived from the plan (thirty
minutes, plus each selected build's and asset's own), and retains durable Cancel,
heartbeat and bounded terminal bookkeeping. Cancel, parking and the abandoned sweep
re-read under the same gate, so none can act on a row another replica just claimed.
A call without `background` stayed on its request until 2026-11-02, below.

This is not a persistent job executor. Process loss, including a package's own DSL
restarting the bff running it, still abandons the attempt. A durable continuation
across that restart was reviewed separately and is not part of this path. Retry is
the recovery: it re-analyses the same snapshot and skips the roll when the active
pointer already matches, so a run lost to its own roll finishes on the next attempt.
Auto-deploy does not retry an abandoned run (`retryableAutoInfrastructureFailure`),
so an unattended one waits for a person.

`abandonedMessage` used to say "nothing was published" of every lost run. That is
true only before `rolling`, so the sentence now follows the stage the run reached.
Known limit: a run lost between writing the pointer and asking for the roll leaves
the nodes on the old tree, and a Retry sees the pointer match and skips the roll.
Those nodes pick up the new DSL at their next restart.

Regression coverage: `TestBackgroundConfirmationSurvivesClientAndHonorsReplicaCancel`,
`TestConfirmationClaimExcludesConcurrentReplicas`,
`TestConfirmationCancelRechecksAfterClaimOnAnotherReplica`,
`TestConfirmationRefusesCancelledAndForeignSavedRuns`,
`TestConfirmationSweepRechecksLatestClaimAndStillAbandonsLostRunner`,
`TestACallerLeavingAnUnconfirmedRunStillRecordsABoundedOutcome` and
`TestTheAbandonedSentenceSaysWhatTheStageCanHaveChanged`. The claim tests run
against a real database with a faked pipeline. A live browser disconnect and a real
self-roll on a cluster have not been exercised.

### Every confirmation detaches, and the sweep stops naming a lost node (2026-11-02)

The same failure reached production again at 17:51Z on `0.31.11`, which predates
the background confirmation above: `ping failed`, then `the hop to the workbench
node failed: context canceled`, then a close and an audit that could not be written
on the dead context. The sweep marked the row `abandoned` at 17:54Z saying "this
cluster lost the node that was running this deploy". The node was fine, and the
same deploy succeeded when pressed again at 17:59:57Z.

Background confirmation only covers a call that asks for it, and a confirmation
that named no parked run, a Go SDK call and a tab from before it was built still ran
on their stream. The context comes straight from there: `streamSession.
handleExecuteQuery` derives it from the stream's, and a client's cancel message ends
it too. So `Deploy` now detaches every run with `confirm: true`, through the same
`startConfirmed` the background path uses. A synchronous caller still gets the run's
outcome if it stays, and gets its own context's error if it goes first, while the
run goes on. An unconfirmed call stays on its request, because nobody has agreed to
anything yet.

What the caller's lifetime bounded, a budget now bounds: the saved report's when
there is one, otherwise a budget that covers every app the source last declared and
never fewer than eight, since the run has no report until it writes one. The heartbeat
lives and ends on that same context, so a stage stuck past the budget cannot keep a
row alive, and the sweep can close it.

`abandonedMessage` now says the run stopped reporting progress, as
`integrations/work/sweep.go` already does. No liveness check backs a stronger claim:
a heartbeat stops for a restart, a stuck stage or a database a node cannot reach, and
the row cannot be corrected afterwards.

Regression coverage: `TestACallerLeavingMidBuildLeavesTheConfirmedDeployRunning`,
`TestCancelStillStopsAConfirmedDeploy`,
`TestAConfirmedDeployThatFailsAfterItsCallerLeftClosesItsOwnRow`,
`TestAConfirmedDeployKeepsItsHeartbeatAfterItsCallerLeft`,
`TestAStageStuckPastTheBudgetStopsTheHeartbeat`,
`TestSynchronousConfirmationSurvivesItsCallerAndTheSweep`,
`TestConfirmedRunThatFailsAfterItsCallerLeftClosesWithTheRealError` and
`TestTheAbandonedSentenceDoesNotClaimANodeWasLost`. The two whose names begin
`TestSynchronousConfirmation` and `TestConfirmedRun` use real rows and two replicas.
The websocket itself is in none of them: they cancel the context it would have
cancelled, and no live browser disconnect has been exercised.

### A rollback outlives its caller too, and ends on the audit trail (2026-11-02)

`Rollback` ran entirely on the stream's context and has no row, so the coupling above
was worse here. It repoints each site and then moves the pointer and rolls, and a
connection dropped between the two left the sites back and the DSL not, with no record
of it anywhere. Its own comments say that state is what it exists to prevent.

It now follows the same rule. The row, the refusals and the reads a refusal depends
on stay on the request, since going away there changes nothing. Everything after
keeps the caller's authority through `context.WithoutCancel`. A caller that stays gets
the outcome, and one that leaves gets its own context's error and ends only its wait.
There is no Cancel to keep: a run's is honoured only before the roll, and a rollback
starts with the publish.

Ten minutes stands where the caller's lifetime was. A rollback is one row write per
site, one blob write and one patch per rolled workload, with nothing to build or
upload, so it does not need the thirty minutes a confirmed run gets for those stages.
Too short turns a slow database into the apart-state, and too long lets a rollback
somebody has given up on land over whatever they did since.

**Does it also need a durable record of how it ended? Yes, and that record is an
audit event, not a row.** A reply reaches only a caller who stayed, so without a record
a failure after the caller left would be gone. Logs alone are not enough: the store
drops lines under pressure by design and moves them to the archive after 30 days. A
rollback also left no trace of who did it, though it can change what the whole cluster
can do, and the deploy's own audit event exists to answer exactly that question. So
every attempt writes one `package_rollback` event, on a context that outlives the caller
and the budget, with the outcome, the real error and how far it got. The same facts go
in a log line first, stamped with the deployment's bare id, because that is what the Logs
button beside **Roll back to this** filters on, and because the trail is owner-only
while the roles holding the `publish` part by default (owner and developer) may read
logs.

The real error is the event's `failureReason`, and not a stable code as on a deploy's
event, because a deploy's row has the sentence and a rollback has no row. It is the one
field that shows as itself in the Audit section. That section also read `detail` as a
string, so every writer's object detail rendered blank, including the deploy's; it now
shows the object as it came.

A new `packageDeployment` row was rejected. Every reader of that timeline takes its
rows for deploys: the OS's reading of which attempt is live, the auto-deploy comparison
(`lastSucceededDeployment`) and `Rollback` itself, whose trust in a `succeeded` row is
why the concept is `@serverWritten`. A rollback row would change what each of them
means, and it is a feature of its own rather than part of this fix. A heartbeat and
sweep were rejected with it: they serve a run that lasts minutes and has a rail somebody
watches, and a rollback is a handful of writes.

What that costs, stated rather than discovered:

- A process that dies mid-rollback leaves no ending. Each thing a rollback moves gets
  its own log line, so those lines say how far it got, and rolling back again repeats
  what is already done.
- A stage that ignores its deadline holds the goroutine with nothing recorded, because
  no heartbeat stops to let a sweep notice. The real stages all take the context.
- Nothing serializes a rollback against another rollback or a live run, as before.
  What changes is that a person who reconnects and presses again now overlaps a first
  rollback that used to have died with the connection. Against the same target that
  repeats the same writes, at worst with a second restart. Against a different one,
  inside those few seconds, the two can interleave, as two tabs always could, and the
  trail shows both. The package's gate is no answer: opening, confirming, parking,
  cancelling and sweeping a run all take it with a five-second wait, so holding it
  through a rollback would fail them.
- A pointer that moved before its roll failed is the known limit a deploy has: the next
  attempt sees the pointer match and skips the roll. The line and the event say
  `pointerMoved` without `rolled`.

The OS used to show `stream closed` under the button when the socket dropped mid-call.
It now says the rollback may be going on and where to read how it ended.

Regression coverage: `TestACallerLeavingBetweenTheSitesAndThePointerLeavesTheRollbackRunning`,
`TestACallerLeavingARollbackEndsOnlyTheWait`, `TestACallerThatStaysGetsTheRollbacksOutcome`,
`TestARollbackThatFailsAfterItsCallerLeftReportsTheRealError`,
`TestADetachedRollbackIsStillBounded`, `TestARollbackPastItsBudgetSaysSo`,
`TestARollbackRefusedBeforeAnythingMovedIsOnTheTrail`,
`TestACallerGoneBeforeAnythingMovedStopsTheRollback`,
`TestARollbackLeavesALineForEachThingItMoved`,
`TestAFinishedRollbackIsOnTheTrailAndInItsLogs` and `TestRollbackAuditWriteIsStamped`.
`TestARollbackThatFailsAfterItsCallerLeftLeavesTheRealErrorOnTheTrail` and
`TestARollbackThatOutlivesItsCallerWritesThePackageUnderItsAuthority` use real rows and
the real `createAuditEvent`. As above, they cancel the context the websocket would have
cancelled, and no live browser disconnect has been exercised.

## Repository requests in owned Work (source candidate, 2026-10-25)

An owned goal can need a repository change while ordinary capability discovery
exposes functions without enumerating their assistant-tool aliases. The owned
Work scope therefore offers the already installed `inspectRepositoryAuthority`,
`requestRepositoryChange`, `repositoryChangeRequestStatus` and
`listRepositoryChangeRequests` tools. It adds each name once, only when its
actual tool contract is installed and the current actor matches the persisted
run owner with a goal. Ordinary chat, a foreign actor and a missing goal keep
their existing tool surface; an absent contract is not advertised.

This changes discoverability, not repository authority. The tools retain their
declared assistant/specialist role gates, and native requests still resolve
current source ownership, provider access and any required maintainer decision.
A host's owner or developer role alone cannot approve a foreign core repository. A
refused request follows the existing refusal/feedback path; adding its tool
name cannot manufacture an approval, replay an uncertain effect or reopen a
cancelled run. Restored owned Work reconstructs this scope from its persisted
identity on the execution replica, without borrowing an originating session.
Progress renewal, spending limits and explicit owner acceptance of goal results
remain unchanged.

`TestOwnedWorkOffersShippedRepositoryToolsWithTheirRoleGates` checks the actual
shipped contracts; `TestRepositoryWorkToolsRequireOwnedRunAndInstalledContracts`
checks the missing/foreign contexts. Existing persisted-owner and Fleet-lane
context tests cover the restored execution boundary. The live Ask-to-PR and
merge-queue journeys require separate verification against the installed release.

## Independent pipeline review restores its source owner

A scheduled PR review has no originating user session. Passing its synthetic
scheduler actor into the captured prompt leaves App routing with no person,
even though the review journal already names the authorized source owner.
`pipelineIndependentReviewContext` therefore rereads the active source binding
and matches its owner, repository and connection against the captured evidence,
then uses the existing persisted-owner resolver to load the actual local user
and current role. It preserves the call's existing origin, cancellation and run
accounting, carries verified forwarding authority to another replica, and clears
draft overrides through `repositoryIndependentReviewContext`. A prompt argument,
repository manifest or incoming actor cannot select that owner.

The driver still verifies the exact source, current provider grant, captured
policy and lease before the attempt and before recording/reporting its result.
An absent identity or removed/reassigned source stops before inference; a
provider failure leaves the ordinary attempt unresolved rather than replaying
it or inventing a verdict. Both full-file and complete-hunk prompts use the
same tool-free model seam and its existing admission, consent and spending
gates. No application permission or shared subscription session is created.

`TestPipelineIndependentReviewRestoresCurrentSourceOwner` exercises the real
captured-prompt seam with fake model output, separate database-backed engines,
no originating session, a scheduler and a foreign incoming actor. It checks
forwarded identity, fresh role changes, missing/changed source authority,
independent instructions and cancellation. The existing driver regression
`TestIndependentReviewRefusesLateAuthorityBeforePersistenceAndEffects` covers
late provider/policy refusal. These tests do not qualify a live App session or
a deployed PR review; those require installed-path verification.

## A refused app call moves on only when nothing ran (2026-10-29)

Production, engine 0.31.9: Ask with routing set to apps failed twice on one
machine. Codex was out of credits and the call stopped there, then Claude Code
failed with `OAuth session expired`, as it had since 2026-10-24. The
[spec](../../superpowers/specs/2026-10-29-fleet-app-readiness-design.md) records
what each app really reports.

**The proof** (`appPreWorkRefusal`, `integrations/agent/worker/app_inference.go`).
A failed session may move to another app or machine only when nothing ran: no
served model, no structured result, no recorded or dropped action, no tokens, and
no prose except the refusal's own sentence. Anything else may have caused effects
and is not run again, because that would repeat them. A step that stopped partway on
its usage or login is handed over rather than run again ("An app that stops partway
hands its work over", below). `usage.known` is not part of the proof. A Codex turn refused by its limit reports
no usage at all, which is why failover never fired for it. Stated tokens still
disprove it. The alternative, trusting the sentence alone, would replay a turn
that had already started tools. Tests:
`TestPreWorkRefusalRequiresNoModelWorkOrRecordedActions`,
`TestAppFallbackCrossesReplicaForARefusalReportingNoUsage`.

**Two refusals, because they are about different things**
(`appRefusalExclusion`, `component/memql/app_selection.go`). A usage limit is the
account's, so it rules the app out on every machine for the rest of the call:
trying each would open a session on each to hear the same answer. A login is one
machine's, so it rules out that machine's app and the same app elsewhere can still
answer. A pin stays its app either way, because the selector is asked for the
pinned app every time. When nothing is left, the caller gets the last refusal
rather than "no enabled app matches", which would send somebody to a setting when
their login has expired. The walk stops at 16 exclusions. Tests:
`TestAppRefusalExclusionMatchesWhatTheRefusalIsAbout`,
`TestPinnedAppNeverMovesToAnotherApp`,
`TestAppFallbackThatRunsOutKeepsTheLastRefusal`.

**The block is availability evidence, not permission to replay.**
`v1:worker:appSession.quotaRefused` and `authRefused` are stamped from the error's
words whatever the session did, and `appAvailabilityEvidence` reads the newest of
them and of a success, on any replica. A refusal blocks until the reset its
sentence names, and otherwise for a 15-minute recheck (`appRefusalUntil`). A login
has no reset, and a sign-in in a terminal writes no row, so the next call after
the window is what finds it. Test: `TestAppAuthRefusalDBBlocksOneMachineAcrossReplicas`.

**Codex's reset names no zone.** "try again at Nov 3rd, 2026 11:52 PM" is in the
machine's zone, which a cluster node does not know. Reading it as unknown blocked
an app out of credits for days for only 15 minutes, so every call met the refusal
again. It is now read as the earliest instant it can mean (UTC+14), so the block
never outlasts the real reset and can end up to a day early. A reset read as
already past takes the recheck, not no block. Test:
`TestAppRefusalUntilRechecksAResetThatHasAlreadyPassed`.

**Limits.** The classification reads each app's sentence, so a sentence neither
list knows is an ordinary failure: no failover and no block. The phrases were
measured on Claude Code 2.1.304 and codex-cli 0.162.1 against fabricated expired
logins, and on one real out-of-usage Codex. A real expired refresh token and
Claude Code's own usage-limit sentence were not reproduced here. Failing over a
signed-out Codex costs about 20 seconds of its own retries before the next app
starts; checking before routing is the follow-up that removes that wait. Neither
the failover nor the block has run against the production fleet.

## A machine measures whether its apps can answer (2026-10-29)

A file cannot say whether a login works, and neither can the apps' status commands,
which read the same file (measured, [spec](../../superpowers/specs/2026-10-29-fleet-app-readiness-design.md)).
So Cockpit asks each app the cheapest real question it offers and reports the answer on
`AppInfo.readiness`. Owner's brief: checked "in intervals every once in a while", with
limits "checked before exposing the app's route" by "a simple ping that doesn't waste a
lot of tokens".

**Measuring** (`cockpit/internal/worker/harness/readiness.go`). Codex reads
`account/read` and `account/rateLimits/read` over its app-server, spending nothing.
Claude Code has no such read, so it is `auth status` and then a ping. The order is the
spending guard: an API or proxy setting in the environment runs nothing, a login that
is not `claude.ai` is not pinged, and a ping whose init event reports an `apiKeySource`
other than `none` is stopped. Anything unreadable is `unknown`. Tests in
`harness/readiness_test.go` replay recorded streams.

**Scheduling** (`cockpit/internal/worker/apps/readiness.go`). One tracker for the
machine, because a login and a plan are the machine's whichever cluster asks, running
one check at a time.

| Decision | Trigger | Why | Test |
|---|---|---|---|
| Codex every 5 minutes, Claude Code hourly while working and every 15 minutes otherwise | the cadence | a check's price sets its rate; an hour-stale "ready" costs one failed turn at zero tokens, which then corrects the answer | `TestTrackerChecksOnEachAppsOwnCadence` |
| Skip while a session runs | the session brackets itself | the session will report what it finds | `TestTrackerSkipsAppsWithARunningSession` |
| A real turn counts as a check | `TurnResult.Readiness` | a busy machine never pings | `TestTrackerReusesARealTurnInsteadOfPinging` |
| At most 30 spending pings in 24 hours | a persisted log of checks that may have spent | the spend stays bounded whatever triggers a check | `TestTrackerStopsPingingAtTheCeiling` |
| Answers and the log survive a restart | `app-readiness.json` | a crash loop is the worst trigger there is | `TestTrackerSurvivesARestartWithoutSpendingAgain` |
| A refused ping does not count | `ReadinessSignal.Spent` | a signed-out machine re-checks often and spends nothing | `TestTrackerCountsOnlyWhatACheckSpent` |
| No check for an app no cluster allows | `apps.homes` | nothing is spent without the machine owner's consent | `TestTrackerChecksEachAllowedAppAndNothingElse` |
| Re-check on a login file change only while signed out | stat of the login files | a sign-in in a terminal tells nobody, and every Claude Code rewrites `~/.claude.json` | `TestTrackerRechecksASignedOutAppWhenItsLoginFileChanges`, `TestTrackerIgnoresLoginFileChangesWhileReady` |
| No ping during metered overage | `isUsingOverage` | each ping would be paid for | `TestTrackerDoesNotPingThroughMeteredOverage` |

**Only `ready` is admitted, with one exception.** Owner, 2026-10-30: "I shouldn't be
able to reach an app that is not online, that meaning like does not, is not ready, is
not connected." So a Cockpit that measures is taken at its word, and `unknown` is not
routed to. **The exception is a Cockpit that predates the checks,** which sends no word:
refusing it would take every current machine out of routing until it upgraded, which the
same brief ruled out, so it keeps the file-based answer it always had and a call it
refuses moves on. A Cockpit that measures always sends a word, `unknown` before its
first check, so the exception cannot admit an app a machine could not vouch for. It can
be deleted once no machine in a fleet reports silence. This replaced a first design
that left `unknown` selectable too. Tests: `TestRunnableHonoursWhatTheMachineMeasured`,
`TestAnAppThatCouldNotBeCheckedGetsNoDoor`, `TestTrackerReportsUnknownBeforeTheFirstCheck`.

**One check that cannot tell does not change the answer.** With `unknown` refused, a
ping timing out on a busy machine would take a working app away for 15 minutes. It keeps
the last answer and looks again within a minute, and a second one in a row is the
answer, because the app has then gone too long unchecked to vouch for. The checks then
return to the ordinary cadence, since an app on an API key will never say more. Test:
`TestTrackerKeepsItsAnswerThroughOneCheckThatCouldNotTell`.

**Routing** (`component/worker/apps.go`). `Runnable` adds the measurement, so the
`app:` label, doors, the session gate and the machine refusal are one answer. It takes
no clock, so every replica reading the row agrees, and labels cannot go stale by
themselves. Selection also re-reads the row (`appMeasuredNotReady`), because a door may
be a beat older than the read. Cockpit clears `signed_in` on `signed_out`, so an engine
predating the field is right too. Tests: `TestRunnableHonoursWhatTheMachineMeasured`,
`TestAppSelectionDBReadsReadinessOffTheRow`,
`TestAnAppTheMachineMeasuredAsOutOfUsageGetsNoDoor`,
`TestAnAppThatReportsNoReadinessKeepsItsDoor`.

**On a machine that measures, only a check ends a refusal** (`appBlockedUntil`). Owner,
2026-10-30: "we should keep a state and an interval checking for it until it becomes
available, then it can be used again." The block in the section above reads session
rows, and buying a reset or signing in writes none. So a `ready` measured after the
refusal clears it, and neither an older check, nor one that could not tell, nor the
reset passing does: any of those would send a person's real call to find out what the
machine reports anyway. The state lives on the row and in `app-readiness.json`, and an
exhausted app is asked every 15 minutes (Codex every 5) because a refused ask is free.
Credits count: Codex's plan window stays at 100% after they are bought, so the read
takes them first, and only spending being stopped outranks them. A Cockpit that predates
the checks has only the clock of the section above, so a real call still finds out
there, and a refusal moves on. Tests: `TestAppRefusalDBClearsOnANewerMeasurement`,
`TestAppRefusalDBOutlivesItsResetUntilTheMachineSaysSo`,
`TestTrackerRechecksAnExhaustedAppOnTheShortInterval`,
`TestCodexLimitsReadCreditsAndSpendControl`.

**The row moves for answers, not for checks.** A changed answer lands on the next beat
as a routing change. A check that only moved its time rewrites the row at most every 30
minutes (`appReadinessRowRefresh`), so "checked 20 minutes ago" can be up to that stale,
which a reader loses nothing by. Test: `TestAppsEqualIgnoresACheckInsideTheRowRefresh`.

**The Linux unit is why no Linux machine had completed a session.** Under `ProtectHome=read-only`
with only `~/.memql` writable, Codex's app-server exits at start, no login can be
written, and the default workspace cannot be created. `RestrictNamespaces` refuses the
sandbox shell commands need, and `MemoryDenyWriteExecute` kills Node.js. The unit now
leaves the worker's own home writable and drops those two; other users' homes and the
system tree stay read-only, which is what the unit said it was for. This is less
hardening than before, chosen because the alternative is apps that cannot run, and macOS
has no such restriction at all. Gate: `lib_test.sh` checks both places the unit is
written. A machine keeps the old unit until the installer runs again.

**Limits.** The cadence is a judgement, and a login that lapses on an idle machine reads
ready for up to an hour. Claude Code's refused-limit stream is shaped from the event's
own vocabulary, not recorded, because no plan here was out of usage. A Codex account
holding credits was not observed, so what a turn does then is reasoned from the read's
fields. Whether a LaunchAgent can refresh a Keychain login was not measured. The checks ran for real through
`memql worker apps --check` on this Mac and, against fabricated expired logins, under both
units in a Linux VM (systemd 255). They have not run on the fleet, and neither a real
successful Claude Code turn on Linux nor the tracker's schedule on a real machine has been
observed.

## Signing in to an app from Fleet (2026-10-29)

Owner's brief: an unauthenticated app gets "a sign-in button", and "right now there's a
button that says retry availability. That's not what we want." Fleet now shows each app's
state with its reset time and offers Sign in. Retry is gone, because the machine's own
checks do its job.

**What crosses and what does not.** Credentials stay on the machine: the app writes its own
login. A page's address and a device code cross the worker stream and sit on a
`v1:worker:appSignIn` row. A pasted code crosses to the waiting process and is written
nowhere; it is an authorization code bound to the verifier that process holds (PKCE). The
address and the code are cleared when the sign-in ends, though an earlier row version keeps
them, by then useless. Tests: `TestFleetAppSignInDB` reads every row version for the pasted
code, `TestAppSignInRefusalDoesNotEchoACode`.

**Who.** Only the machine's owner, at three points: the act reads through `modelSetupRow`,
which answers only for the caller's own machines, so a cluster owner gets the stranger's
refusal; the holder checks the verified authority and not the envelope
(`HandleForwardedAppSignIn`); and the row's tier is plain owner with no cluster-owner
bypass, unlike the model pull's, because a device code signs an account into a machine.
Tests: `TestFleetAppSignInDB`, `TestAppSignInRefusesAnyoneButTheMachinesOwner`.

**How it crosses replicas.** The act runs on the bff that took the call, the machine's stream
ends on one agent, and the row is what the person watches. A start is forwarded rather than
claimed from an event as a model pull is, because a pasted code must reach the same replica
without being written anywhere, so the forward has to exist anyway, and it makes "that
machine has gone" a refusal rather than a spinner. Test: `TestAppSignInCrossesTheHop`.

**Fallbacks and stops.** A machine whose Cockpit predates `AppDescriptor.sign_in` gets the
older Ask-driven Connect, because it would ignore the message. A code goes only to a sign-in
its stream started, because after a reconnect the process holding the verifier is gone. When
the stream ends the row closes as failed and the process stops. A sign-in stops itself after
15 minutes, and nothing sweeps the rows: Fleet reads a live status past `expiresAt` as over,
which is what covers a replica dying. A newer sign-in to the same app replaces an older one.
A cancel takes the sign-in off the stream at once, because the row then holds the person's
answer, and neither a last word from the machine nor the stream ending may rewrite it. A code
that could not be sent stays open, so the stream ending closes it.
On Linux, a home the service cannot write fails at the start with what to do, rather than
after the person has done everything. Tests: `TestAppSignInClosesWhenTheStreamEnds`,
`TestAppSignInCancelStaysCancelled`, `TestAppSignInCodeThatDidNotGoIsClosedByTheStreamEnding`,
`TestAppSignInCodeGoesOnlyToASignInThisStreamStarted`, `TestSignInStopsWithTheStream`,
`TestANewerSignInReplacesAnOlderOne`, `TestCheckLoginWritableSaysToUpdateTheService`.

**Retry's removal.** A measurement newer than a refusal now ends its block (the section
above), so nothing needs pressing. A machine still on a Cockpit that measures nothing has
no such measurement: a named reset blocks until then, even if credits were bought, and
success cannot clear it because the app is not selected. It clears when that machine's
Cockpit upgrades. `availabilityRetriedAt` stays on stored `appRouting` rows, unread, because
that field is a free object.

**Limits.** No real login has completed through this path. The flows were run against the
real CLIs in scratch config directories up to the page and a fabricated code, and the Fleet
states were checked against fixtures (`clients/os/qa/app-routing.tsx`), at desktop and phone
width, light and dark. Whether Codex's device code login is enabled for an account is that
account's setting; a refusal then reads as the app's own sentence. The row takes no lock: the
holder and the bff can both write it, so a `waiting` write already in flight when a cancel
lands could land after it. The row would then read as waiting until the person cancels again
or it expires. That is reasoned from the code and has not been observed.

## An app that stops partway hands its work over (2026-10-30)

Owner: "If during usage we run out of credits, then that's fine. We get the error
message, but actually what should happen is that instead of just saying, oh, I run out
of credits for Codex, it should now attempt Claude, for Claude Code to take over." Before
this, only a refusal proven to precede any work moved, and a step that had done work
failed with the app's sentence. Recorded actions have effects, so the next app is not
given the step as if nothing happened: it gets the step, what is established to have
happened, and where the work is, and it carries on (`component/memql/app_takeover.go`).

| Situation | What happens | Why |
|---|---|---|
| The app stopped on its usage or login, with a complete record | The next ready app takes over, told what ran | Those reasons are about the app, and it has finished its turn with no call in flight |
| The same, with a dropped action, an unread or short journal, or outputs not all in the Library | The step fails with the app's sentence, and says why nothing took over | Nobody could tell the next app what happened |
| Refused before any work | The next app gets the same prompt | Nothing happened, so there is nothing to tell |
| Any other failure, a crash or a timeout included | The step fails. Never run again automatically | An action may be half done |
| The stop has a structured answer | The step fails as before | It already has an answer |
| A pin or an Only strategy | Stays that app, and may only move machines on a login | A person chose it |
| A chat turn that ran no action | The same prompt goes to the next app, unless part of an answer was already shown | Nothing but tokens was spent, and a shown answer cannot be taken back |
| A chat turn that ran an action | Fails | It has no step, so it has no record to hand over |
| Nothing else is ready | The step fails with the app's sentence and "no other app is ready to take over" | The record stays on its run |

**The machine's word, not the sentence** (`AppSessionEnd.stop_reason`). Before any work a
sentence is enough, because nothing can be lost. After work, a failure whose words only
resemble a limit would put a second agent on top of whatever the first left half done. So
only the app's own protocol counts: `TurnResult.Readiness` on a failed turn. A Cockpit
that predates the field gets no takeover. The machine withdraws the word when an output
did not reach the Library, because a takeover carries on from what was left. Tests:
`TestSessionEndSaysWhenTheAppStoppedOnItsUsageOrLogin`,
`TestSessionEndWithdrawsTheStopWhenOutputsDidNotReachTheLibrary`,
`TestAppStoppedMidWorkTakesTheMachinesWordAndACompleteRecord`.

**What establishes what happened** (`completeStop`). The journal: the actions the machine
reported, and the MemQL tool calls the UTCP node recorded, read from the rows on whichever
replica holds the session. A recording write that fails is logged and swallowed, so a
journal holding fewer of the machine's actions than it reported takes the takeover back.
The app's own words travel too, marked as its account and not evidence, as the existing
rule says of a delegated narrative. The brief is bounded, keeps the most recent actions,
leaves out reads, and counts what it cuts. It goes on after any override, because a
person's whole-prompt replacement must not erase what has already happened. Tests:
`TestDelegateTakesBackAStopWithoutACompleteRecord`, `TestTheRecordSurvivesAWholePromptOverride`,
`TestAppWorkJournalDBReadsWhatAnotherReplicaWrote`,
`TestAppTakeoverBriefIsBoundedAndCountsWhatItLeavesOut`.

**Which machine.** A run's sessions share one directory on a machine, so the machine
holding the work is asked first, and the next app finds the files as they were left.
Another machine may carry on when it is the only one with a ready app: what reached the
Library is delivered as inputs, and the brief says the rest stayed behind. Chosen over
failing the step, because work there is usually redoable and the record warns against
repeating what reached outside. A session runs only on a stream this replica holds, so a
machine on a sibling replica is passed over, as it is for any session. Tests:
`TestAppSelectionDBPrefersTheMachineHoldingTheWork`,
`TestDelegateDeliversWhatReachedTheLibraryToAnotherMachine`.

**What a person sees.** The parent run gets a note naming both apps and both records, and
the child run of each session stays. The next app is asked to say in one sentence that it
took over. A takeover's recording starts in the middle, so its child run carries no goal
signature and procedure learning never mines it. Tests:
`TestDelegateGivesTheNextAppTheRecordOnTheSameMachine`,
`TestATakeoverSessionIsNoRecordingOfTheGoal`.

**Limits.** No real limit has been hit partway through a real turn: the streams are shaped
from the recorded refused turn with tokens added. A session has one chance at the machine
holding its stream, so with two replicas the other's machines are not considered. A person's
own route listing `app:codex` then `app:claude-code` stays on the first, because a session
winner's chain is itself alone; only the Apps route's `app:*` moves between apps. An action
that started a background process cannot be seen stopping. If pulling a delivered file fails
on another machine, that session fails as an ordinary failure.

## Pipeline AI runs local first (2026-10-29)

Owner brief, 2026-10-28: a pipeline's AI -- the independent PR review, a
failed run's diagnosis, the repository change a diagnosis requests -- runs on
the fleet's local models first, then a signed-in app, with a paid vendor as the
balance. On the production installation that day, the diagnosis of a failed
release parked on `inferenceUnavailable`: the app door refused, two local
models failed, an embedding model was tried as a chat model, and there was no
vendor to try. The [spec](../../superpowers/specs/2026-10-29-pipeline-ai-local-first-design.md)
records the evidence and the owner's decisions; this section maps the paths.

**A runtime that cannot compile the schema** (`cockpit/internal/worker/modelcall/ollama_schema.go`,
`ollamaSchemaRefused`). Ollama 0.33.3 answered both local models with
`400 Failed to initialize samplers: failed to parse grammar`; the llama.cpp in
Ollama 0.40.6 compiles the same schemas. A 400 to a `format` request with no
tools, whose error names the grammar, now takes the schema-in-prompt path the
501 already took: one retry on the same machine, the answer held to the whole
schema, otherwise the call fails. Any other 400 fails as before. Safe because
Ollama refuses before generating. The held-back answer reports runtime
progress, so the idle watchdog does not end a slow answer as a stall. Tests:
`TestStructuredCallTheRuntimeCannotCompileAsksInThePrompt`,
`TestStructuredCallKeepsOtherBadRequests`,
`TestTheHeldBackAnswerKeepsTheIdleClockAlive`. Takes effect only on machines
running a Cockpit release that carries it; upgrading Ollama removes the retry.

**A machine's failure keeps its code** (`component/worker/modelcall_failed.go`).
The stream's handle, the holder's forward response and the sender each kept a
failed call's machine code (`runtime_error`, ...) only as text, and the holder
replaced it with `model_call_failed`, so the decision record said `other`.
`ModelCallFailed` carries the code with each path's old text shape; the router
names `runtime_error`, `model_call_failed` and `worker_stopped` in its own words
and never puts the runtime's text in `considered`. `Code()` repeats a machine's
code only when it is a stable word (lowercase and underscores, at most forty),
because the decision line can be read by someone the machine was lent to;
anything else reads `model_call_failed`
(`TestAMachineCodeThatIsNotAStableWordIsNotRepeated`). The in-process loopback now
fails a call the way the real stream does. Tests:
`TestAFinishedCallWithAnErrorKeepsTheMachinesCode`,
`TestAMachinesFailureCodeCrossesTheModelHop` (planner to agent over the real
NodeService envelope), `TestAMachineFailureIsNamedOnTheDecisionLine`.

**Eligibility is decided per online machine** (`FleetModel.eligibleFor`,
`FleetMachine.serves`). The catalog's model-level flags are a union over every
registration, offline ones included, and one online machine's pre-#551 Cockpit
plus old offline registrations claimed tools and structured output for
`qwen3-embedding:0.6b`. A model is a candidate only through one online machine
that allows the purpose in its model setup and advertises every capability and
the context window itself (`fleetcatalog.Project` keeps each machine's
window). An embedding model never answers a non-embedding call, in the catalog
and in `ModelAttributes.Satisfies` (owner decision: "never", replacing
memql#6238's allowance for a model claiming both). Fixtures that set only the
union use `FleetModelAdvertisedOnEveryMachineForTest`. Tests:
`TestAnEmbedderIsNeverAChatCandidateEvenWhenAMachineClaimsTools`,
`TestACapabilityOnlyAnOfflineMachineClaimsServesNothing`,
`TestSetupAndCapabilityMustHoldOnTheSameMachine`,
`TestTheContextFloorIsTheServingMachinesWindow`,
`TestProjectKeepsEachMachinesWindow`, `TestAnEmbeddingModelAnswersEmbeddingCallsOnly`.

**A saved model setup returns to automatic through its own write**
(`fleetClearModelSetup`, `component/memql/fleet_model_setup.go`). The trigger is
the owner choosing Return to automatic on a machine's Models page. Saving cannot
do this: `fleetSetModelSetup` always mints a revision and `ModelSetup.Allows` reads
only an empty revision as automatic, so the same picks saved again stay capped at
32K and at one call at a time. The write stores an empty `modelSetup` block rather
than removing the field, because a read-merge only overwrites keys, and a null is
refused twice: `setWorkerModelSetup`'s required argument reads it as missing, and
the concept's schema types the field as an object. Every reader decides on the
revision, so empty and absent read alike, and a revision with no choices still
serves nothing. Saving and clearing share `writeModelSetup`, the one write path, so
own-machine admission, the row version fence and the revision check run in that
order on both and neither can write outside the fence. The fence refuses a
heartbeat just as it refuses a rival, so the write tries again, up to three times.
The revision check on the next attempt tells them apart: a heartbeat leaves the
revision alone and the write goes through, and a rival gets the plain "changed"
refusal. The clear runs no capacity or bound-embedder check, because automatic
narrows nothing and the machine's own memory gate still judges each call. A
machine already on automatic gets no new row version. The empty block survives
later heartbeats and renames, which carry it through the read-merge. Calls already
running finish, and a call waiting on the setup slot rereads the row after its
wait. Tests:
`TestAClearedMachineServesAnyModelItOffersAndContextsAbove32K`,
`TestClearingAModelSetupRefusesAStaleRevisionAndAMachineThatIsNotYours`,
`TestOnlyTheOwnerWriteCanClearAModelSetup`,
`TestARivalLandingAfterAdmissionRefusesTheAdmittedWrite`,
`TestAHeartbeatRacingTheWriteDoesNotRefuseIt`,
`TestAMachineReturnedToAutomaticAdmitsAnyModelAndALargerContext`,
`TestACallWaitingOnTheSetupSlotSeesTheMachineReturnToAutomatic`. Not verified on a
production machine: these run against a real database and fake worker streams.

**A tool-free app turn in an Auto goal is a model call**
(`integrations/agent/worker/app_gate.go`, `toolFreeTurnWaivesDestination`).
Pipeline maintenance opens the diagnosis goal for the owner with no route
choice, so its destination is Auto, and the gate refused every app session in
it as a move to the computer. A chat-door turn with no images and no inputs
already runs the app with no tools. The destination refusal is waived for such
a turn only when the goal is Auto (owner decision: an explicit Workbench goal
keeps its refusal), and only on a machine whose app descriptor declares
`inferenceOnly` (`worker.proto`, set by the Cockpit for `claude-headless` and
`codex-app-server`; absent reads false). The agent's local
selection, its forward and the holder all judge the machine; the holder uses
its live descriptor; an agent that does not hold the stream reads the claim off
the registration row through `workerservice.AppDescriptorFromMap`, the one
decoder both row readers use (the routing store once dropped the key, which
refused every machine a sibling replica held). A planner or bff sender runs no
gate and leaves the judgment to the holder. Session-door steps and turns with images or inputs
keep the refusal. Tests: `TestAToolFreeTurnInAnAutoGoalRunsOnAMachineThatDeclaresIt`,
`TestAToolFreeTurnSkipsAMachineThatCannotRunWithoutTools`,
`TestAnAutoGoalStillRefusesATurnWithInputs`,
`TestAWorkbenchGoalStillRefusesAToolFreeTurn`,
`TestTheSessionDoorStillNeedsDestinationConsent`,
`TestAToolFreeTurnIsJudgedOnTheHoldersMachine` (hop; shown load-bearing by
disabling the holder's check), `TestAnAgentWithoutTheStreamJudgesTheRegistrationRow`
(hop with an agent sender reading the real row), `TestTheRoutingRowReaderKeepsInferenceOnly`.
App SELECTION (`SelectAppForCall`) still pins one machine by score without the
claim: during a Cockpit rollout an app door can be skipped in an Auto goal while
an updated machine is online; the route moves to its next entry.

**The pipeline rule** (`dsl/rules/rules.memql` `pipelineLocalFirst`,
`dsl/policies/policies.memql` `localFirstStrongest`, `app/work_call_tags.go`).
Calls carrying the `pipeline` tag at `reasoning` take fleet:strongest, app:*,
federation:strongest in the order written; Auto ranks only the three general
chains. The tag comes from the review's own call attribution
(`pipelineCallContext`) and from the run context of a work run whose goal has
`requestedVia: "pipeline"`, read off the goal row on the replica doing the work
(`integrations/work.GoalCallTags`) by the agent's dispatcher and by the
planner's remedy, whose reasoning-level replan would otherwise take
reasoningParks' app-first order; `ResolveFor` adds the run's tags to a request
built outside the engine. A goal that cannot be read routes by the ordinary
rules and is logged. A goal a pipeline run opens itself (`agent()`, a compose)
routes by its own origin. Tests: `TestAPipelineReasoningCallMatchesThePipelineRule`,
`TestAutoLeavesThePipelineChainInItsWrittenOrder`,
`TestAFullSizeReviewSkipsTheLocalDoor` (a 1 MiB review's 266,240-token floor
exceeds a 262,144-token local window), `TestCallTagsFromTheCallerAndTheRunReachTheRequest`,
`TestExecutionHopCarriesTheRunsCallTags`,
`TestAGoalThatCannotBeReadLeavesTheRunUntagged`,
`TestTheIndependentReviewCallIsTaggedPipeline`,
`TestAPipelineGoalsReplanCarriesThePipelineTag`,
`TestResolveForAppliesTheRunsCallTags`, and the shipped-rule gates in
`test/dslconformance/local_first_policies_test.go` and the OS routing tests.

**Not verified here.** No change ran on the production cluster or on a fleet
machine. The grammar failure was not reproduced on Ollama 0.33.3 itself. The
app waiver helps only machines on a Cockpit that declares `inferenceOnly`. The
production installation has no vendor configured, so the third door stays
empty until the owner configures one. The `inferenceUnavailable` sweep did not
re-try the parked diagnosis after its `resumeAt`; that is not addressed here.

## Which account pays for a vendor call (2026-11-22)

Owner brief, 2026-11-21: API keys come back, as a person's own sealed secret
beside the cluster's federation, and the cluster's own work never spends one.
The [design record](../../superpowers/specs/2026-11-21-vendor-accounts-and-api-keys-design.md)
holds the decisions (K1 to K19); [API keys](../../public/operate/api-keys.md)
is the operator's page.

**The account is a second decision, after the model** (`accountsFor`,
`component/router/accounts.go`). Routing picks a vendor text record exactly as
before. Only then is "who pays" asked, and only after every gate that already
stood in front of a vendor: the run's no-paid-provider ceiling, the cost
ceiling, the context floor, the modality check. The alternative, a key as a
source of its own in a chain, would have let a route reach a paid model around
those gates and made "which model" depend on who was asking. Tests:
`TestPaidProvidersForbiddenStillStopsAKey`,
`TestTheCostCeilingIsAskedBeforeAnyAccount`, `TestAKeyPaidCallIsMeteredSpend`.

**Evidence used, and the order** (`KeysFor`,
`integrations/vendorkeys/resolver.go`; `chosenByActor`,
`component/router/chosen.go`). Who the call is for (`ResolveRequest.UserId`),
whether that authority was borrowed for a visitor (`ForVisitor`), and whether
the acting person made the choice themselves (`PinnedBy` or `RouteBy` equals
the actor). No person, or a synthetic actor: the cluster's account only. A
visitor: never a key. A choice of the actor's own: their default key, then keys
lent to them by `addedAt`, then the cluster's. Everything else, Auto included:
the same order, counting only keys whose owner switched Auto on. A choice
somebody else made is not a choice: an agent's stored pin is its owner's, and a
shared run keeps its opener's route. Tests:
`TestAChosenRouteIsPaidByThePersonsKeyThenLentKeysThenTheCluster`,
`TestAutoCountsOnlyKeysSwitchedOn`,
`TestWorkWithNoPersonIsPaidByTheClusterOnly`,
`TestAVisitorsCallIsNeverPaidByAKey`.

**The credential is evidence too, not only the subject**
(`auth.ChoiceIsThePersons`, `component/auth/choice.go`). Every stamp of "who
chose" takes the call's acting user, and an app session acts as the person who
owns the machine. The independent review found three ways the coding agent
holding one could name a vendor source as that person and have their default
key pay with Auto off: a provider hint on an agent turn, a `source` on a goal
it opens, and a model on a step it re-runs. So where a choice is made, the
credential it came on is recorded beside it: `ChoiceByMachine` on the request
for a direct call (`pinCredential` in `component/grpc`, `turnPin` in
`integrations/agent`), `byMachine` on the run's `routing`
(`memql.ContextWithGoalRouteChoice`, the one function every stamp of a turn's
choice goes through) and on a re-run's override (`overrideFromArgs`). A choice
so marked is still attributed to the person, because an app door reached
through a pin opens on their machine, and `chosenByActor` reads it as no
choice. Chosen path: a signed-in session and the person's own access token
count; an app session, a service account, a badge, delegated access and
borrowed authority do not. Alternative considered: refusing a source from those
credentials outright, which would stop an app from asking for the local route.
The mark describes the choice it travels with: `ApplyRunRouting` assigns it
when a run's choice replaces the request's own, and a step override assigns
its own. Fallback: anything unreadable reads as not the person's, which can
only stop a key being spent. Campaign composition marks its route as the
product's. Tests: `TestAChoiceIsThePersonsOnlyThroughTheirOwnCredential`,
`TestTheChoiceATurnStampsSaysWhoseCredentialMadeIt`,
`TestApplyRunRoutingCarriesAChoiceMadeByAMachine`,
`TestAModelOverrideMadeByAMachineIsMarked`,
`TestAGoalAnAppSessionOpensWithASourceSaysWhoChose`,
`TestARerunAskedForThroughAnAppSessionSaysSo`,
`TestAChatPinSaysWhoseCredentialMadeIt`,
`TestAHintedPinSaysWhoseCredentialMadeIt`, `TestChosenByActor`.

**Fallback: the next account for the same model, then the next model**
(`chainEntriesFor`, `accountHop`). The chain a fallback wrapper walks spells a
vendor record once per account that can pay (`<record>@key:<id>`, then
`<record>@cluster`). A failure the vendor attributes to the account
(`VendorAccountFailure`: refused, permission, credit, unavailable) moves to the
next account. Any other failure skips the record's remaining accounts, which is
the fallback that existed before. Stop condition: with no account left the
record is passed over like a shut door, each account's reason on its
`considered` line. A reason never names a key, because the record is readable
by every signed-in person. Tests:
`TestAccountFailureMovesToTheNextAccountForTheSameModel`,
`TestAnotherFailureMovesToTheNextModel`,
`TestNoAccountMeansTheModelIsPassedOverWithItsReason`,
`TestTheRecordNamesTheAccountAndNeverTheKeysName`.

**The cost guard's own stop is not the vendor's answer**
(`classifyVendorAnswer`, `guardStopErrorType`). The guard sits beneath the SDK
and answers a 402 of its own once the process budget is spent, and 402 is how
Anthropic says an account is out of credit. Read as that, it held a person's
key for an hour on every replica, mailed them that their account was empty in
the engine's own words, and sent the router to the next account for a call no
account may make. The guard's body carries an error type no vendor sends, and
the one function that reads an answer for what it says about an account reads
nothing into it. Test: `TestTheEnginesOwnBudgetStopSaysNothingAboutAKey`.

**A request that carries a key follows no redirect** (`keyBoundRedirectPolicy`,
`component/memql/vendor_account_middleware.go`). Go drops `Authorization` when
a redirect leaves the host and keeps every custom header, so a redirect from
Anthropic's address would have carried `X-Api-Key` to wherever it pointed. The
request's context is marked and the guarded client hands the 3xx back as the
answer, for the call path and for the check. Every other request keeps the
default policy. Tests: `TestAKeyDoesNotFollowARedirect`,
`TestProbeDoesNotFollowARedirect`.

**Freshness: nothing is remembered** (`integrations/vendorkeys/store.go`,
`asCluster`). Every answer reads the key rows and their state rows from the
database at the time of the call, on whichever replica makes it, skipping the
result cache (`memql.ContextWithFreshRead`; the concepts are also off the
default cache path). One resolution asks once per vendor (`accountMemo`) and
the memo dies with the resolution. The call itself judges its chain entry again
by name, so a key removed, paused or refused between resolution and call is not
spent. Group membership is the one cached input, with machine sharing's bound
of 30 seconds. Tests: `TestKeysForReadsRowsFreshOnEveryCall`,
`TestAnAccountIsJudgedAgainWhenTheCallIsMade`, and the two-engine tests in
`integrations/vendorkeys/hop_db_test.go`.

**Retained and temporary.** Retained: the sealed value (in
`v1:router:vendorKey`, under `MEMQL_MASTER_KEY`, and in the row's history after
removal), the key's settings, and what the engine observed
(`v1:router:vendorKeyState`). Temporary: the unsealed value, which exists
inside one vendor request on the node making it (`Secret`) and is neither
cached nor sent across the mesh. A forwarded call carries nothing about an
account: the node that makes the vendor call resolves it from the rows.
Neither concept publishes a graph event, and no client reads either row
(`clientUnreadableConcepts`).

**What a call learns is written from any replica, in evidence order**
(`observe`, `integrations/vendorkeys/observe.go`). Under the key's write gate,
a verdict older than the row's `evidenceAt` is dropped, so a slow "good" from a
call that started earlier cannot overwrite a later "refused". The evidence
time is when the request was SENT (`roundTrip`), not when its answer arrived: a
non-streaming call answers when generation ends, and dated on arrival a long
call that began before a revocation reported good afterwards and undid it. A
node with no gate pool does not write. A refused key is passed over until a
check or a served call says otherwise, and a key out of credit for one hour. A
rate limit or an outage is not a verdict. A check that succeeds on a key held
for credit ends the hold and claims nothing: a vendor lists its models whether
or not the account can pay, so marking it good showed "Working" for an empty
account and mailed its owner again at the next failing call. A key with no
record (an add writes two rows and the second can fail, with the cleanup after
it) is given one by its first verdict, and the daily check lists it first.
Tests: `integrations/vendorkeys/observe_db_test.go`,
`TestAVerdictIsDatedWhenItsCallStarted`, `TestCheckRecordsWhatTheVendorSaid`,
`integrations/vendorkeys/orphan_db_test.go`.

**Two passes act on a person's key with nobody asking, and both spend
nothing.** The daily check (`vendorKeysDailyCheck`, 04:40, `sweep.go`) lists
the vendor's models with keys idle for a day. It skips keys that may not list
models and keys held for credit, and stops asking a vendor after three answers
that say nothing about a key. The notice pass (`vendorKeysOwnerNotices`, every
ten minutes, `notice.go`) mails the owner of a key that stopped working, once
per fall. Each answers only to the engine's own automation of its name
(`auth.IsEngineAutomationActor`): not a person, a cluster owner included, and
not a bundle's automation of the same name.

The notice is not sent by the node that saw the fall, which is mid-request on
an agent or a planner as often as not, and mail has to be retried. The pass
reads the state rows instead. Under the key's gate it records that it is
trying (`noticeTriedAt`) before it sends, and after the send it records the
fall it told about (`notifiedAt`, the evidence time, so a key that recovers
while its mail is being sent still owes a notice the next time it falls). The
lease places the pass on one bff replica; the gate and the stamp are what make
it one mail. A failed send stays owed and is tried again 30 minutes later, with
no give-up. Tests: `sweep_db_test.go`, `notice_db_test.go`,
`component/automations/vendor_keys_daily_check_test.go`,
`component/automations/vendor_keys_owner_notices_test.go`.

**Permission and ownership.** Adding needs `execute app:settings/apikeys` and
a person's own session (`auth.RequirePersonSession`), and is refused inside a
run. Every predefined role holds the part, and the list of a person's own keys
asks for none (owner decision, 2026-11-22: a key's owner uses and manages it
whatever their role, and anybody signed in may add one). The first build put
keys in Fleet behind `app:fleet/keys` for owners and developers and listed a
person's own keys only to a holder of the part; a person who lost the role
kept a key that still paid for their calls and could neither see nor remove
it. The alternative of keeping Fleet as the home with a second, smaller page
for everybody else was refused for being two places for one thing. An operator
withholds adding from a person or a group with a deny in Users > Access.
Tests: `TestEveryRoleAddsAKeyAndADenyStopsOnePerson`,
`TestAPersonManagesTheirOwnKeysWhateverTheirRole`. A key's owner alone renames it, moves the default, switches Auto and lends
it. A cluster owner may read its facts, check it and remove it, and nothing
else. Every write to either row requires internal origin (`@serverWritten`), so
the builtins are the only way in. Tests: `builtins_db_test.go`,
`sharing_db_test.go`.

**A key's owner never changes, for any writer** (`guardOwnerHeld`,
`component/memql/owner_held_write_guard.go`). The independent review
found that `transferRowOwnership` moved keys like any owned row: a cluster
owner could take a developer's key by naming it, and an offboarding handed a
leaver's keys to their heir, still active and still a default. Internal origin
and the row tier's cluster-owner arm both admitted the write. Two things now
hold the rule. Both concepts are on the transfer's `stampedAtBirth` list, so an
offboarding skips them and completes. And the engine refuses a change of
`ownerUserId` on a stored row of either concept whatever the caller, keyed on a
change so a read-merge that carries the field through is untouched. A leaver's
keys stay theirs and stop serving, because their owner is no longer an active
user. Tests: `TestAVendorKeysOwnerNeverChanges`,
`TestTransferLeavesAPersonsApiKeysWhereTheyAre`.

**A person's source access is held to the same rule (owner decision,
2026-11-22).** The transfer moved `v1:platform:sourceCredential` and
`v1:platform:sourceConnection` too, and this predates the keys: the source
credential's own rule refuses a person's or a cluster owner's write of the
owner and admits internal origin, which is what the transfer writes. An heir
then fetched private sources as the person who left. Both concepts are now on
`stampedAtBirth` and on the engine's `ownerHeld` list, and
`TestTransferSkipsEveryConceptWhoseOwnerTheEngineHolds` holds the two lists
together, because a concept the engine refuses and the transfer does not skip
would fail an offboarding partway, with every earlier row already moved. The
chosen cost: a package that was handed over stops fetching, with
`credential_not_found` or `source_connection_unavailable`, until its new owner
selects a connection of their own on the Source stop. The alternative, moving
the access so transferred packages keep deploying, was the behaviour and was
refused. `v1:platform:externalConnection` (a person's selection of a Shopify
store) is not on either list and still moves; it carries no credential and was
not part of the decision. Tests: `TestAPersonsSourceAccessNeverChangesHands`,
`TestTransferLeavesAPersonsSourceAccessWhereItIs`.

**An organization role may add its holder's own API key (owner decision,
2026-11-22).** `auth.ScopedRoleMayUse` barred a role scoped to one
organization from every part of Settings but Access, whatever its rows or a
grant said: the rule dates from 2026-09-22, when every part of Settings was
cluster configuration. Part 2 added a part that is a person's own
(`app:settings/apikeys`) and did not revisit the bar, so "everyone adds their
own key" held for the five predefined roles only, and no operator could change
that for a client's staff. The owner's answer when asked: let them. Path: the
bar now exempts that one part (`scopedRoleSettingsPart`,
`component/auth/rbac_assignment.go`), so the role level and the grant levels
are consulted as for any role. Not barred is not granted: an authored role
holds the part when its author wrote it in, or through a grant to the person
or a group, and a deny still withholds it. Alternatives not taken: having
every authored role hold the part without a row (the rows are the truth of
what a role holds), and exempting `app:settings/clusteraccount` as well (that
one spends the cluster owner's money; not asked, still barred). Invariant: a
part added to Settings later is barred to organization roles until it is
listed. Tests:
`TestAnOrganizationRoleMayHoldTheApiKeysPartAndNoOtherNewPartOfSettings`
(`component/auth`), and through real rows, a catalog loaded from them and the
dispatch gate, `TestAPersonWithAnOrganizationRoleAddsAKeyOfTheirOwn`
(`integrations/vendorkeys`). Known limit: an organization's people still need
opening Settings and the part given to them; nothing grants either by default.

**The cluster's own vendor account is not a pool for everybody (owner
decision, 2026-11-22).** The first build offered it to every person as the
last account of every vendor call (K8). The owner's rule is bring-your-own for
everything a person does with a model, and a connected cluster account bills
his organization. Trigger: a vendor record the cluster can pay for is about to
be served for a call. Evidence: who the call is for (`ResolveRequest.UserId`,
stamped from the caller when empty) and the rows about that person. Path: no
person behind the call (`auth.ActsForNoPerson`) is the cluster's own work and
is paid without asking; a person is paid only when they hold `execute
app:settings/clusteraccount` (`MemQLEngine.clusterAccountOpenTo`, installed on
the provider registry at bootstrap as `ClusterAccountGate`). The part is seeded
on the owner role alone, by his decision, and given to others in Users >
Access. The person is judged from the principal table (`personSubject`): work
continued on a person's behalf carries a stand-in role, so the context's role
decides only for a person's own session. Alternatives refused: leaving it open
(his decision), and judging the context's role (an owner's own run would lose
the account). Fallback: a registry with no gate installed gives the account to
no person, the narrowing direction, and a test names who may use it instead of
a permissive default. Asked in the composition of a record's accounts
(`VendorAccountsWith`, lazily and once per answer, so a cluster with no vendor
account reads nothing), again at the call for `<record>@cluster`
(`VendorAccountUsable`), in readiness (`VendorDoorFor`: `ClusterSetUp` is the
old meaning, `Cluster` is "pays for this person"), and by the router for every
vendor candidate whose accounts are not composed: vision, speech,
transcription and images, and any record whose client takes no key, so the
rule does not depend on what kind of client a record has
(`clusterAccountGated`). Embeddings are never asked: the memory space is the
cluster's, one model for everybody. A visitor's call is judged by the person
whose authority it borrows: the person who published the site (a shopper
form, an access code) or deployed the workflow. Owner decision, 2026-11-23,
asked against paying for every visitor whoever published the site and against
paying for none: kept, because a publisher the owner has not allowed could
otherwise spend his account by putting a public form in front of it. Cost:
such a site's visitors get no vendor model until the owner allows its
publisher; machines the publisher owns or was lent still serve them.

Two paths reached a vendor without being walked, and each now asks. A PLAIN
record name resolved at the call (`accountAtCall`,
`component/router/accounts.go`): after a local model or an app fails when
called, the wrapper resolves the rest of the chain by name, and "available"
was the whole test, so a person the account is closed to was refused a
vendor's speech when no local model was online and served it, on the cluster's
account, when one was online and failed. And the Library's picture
description (`callerVision`, `app/ai_call_sites.go`): the extractor's provider
was resolved once, at start, for nobody, so the cluster's account described
every person's uploads. It is now resolved per call, with the uploader's
context.

Invariant: no call the router resolves FOR A PERSON is paid by the cluster's
vendor account unless its owner said so, embeddings aside. Known limit: an
operator who sets `MEMQL_STT_PROVIDER` to a direct OpenAI transcription path
dials OpenAI with the cluster's bearer outside the router, for every caller;
that variable is the operator's own choice and is not gated.
A vendor passed over at the call for this reason leaves no line of its own:
the person sees the error of the source that failed in front of it. Not
verified against a real vendor. Tests: `vendor_account_cluster_test.go`,
`cluster_account_gate_db_test.go`, in `component/router/accounts_test.go`
`TestTheClustersAccountDoesNotPayForAPersonItIsClosedTo`,
`TestTheVendorSurfacesWithNoKeyAskTheSameGate`,
`TestEmbeddingsStayOnTheClustersAccountForEverybody` and
`TestAPlainRecordNameResolvedAtTheCallAsksWhoTheClustersAccountPaysFor`; in
`app/vision_for_caller_test.go`
`TestAPictureIsDescribedByTheModelResolvedForItsCaller`; and across two
replicas over one database, in `integrations/vendorkeys/hop_db_test.go`,
`TestWhoTheClustersAccountPaysForIsReadOnTheOtherReplica` (granted and taken
back through one replica, read on the other, a resolved call included) and
`TestAKeyRemovedOnOneReplicaIsRefusedOnTheOther`. A fixture outside those
packages that calls a vendor record for a person says who the account pays
for (`SetClusterAccountGate`), because a registry a test builds has no gate.

**A call that names nobody is not the cluster's work (owner decision,
2026-11-23).** The rule above defined the cluster's own work by the ABSENCE of
a person, so a path that lost its caller, and the anonymous reader, were paid
by the cluster's account with no permission asked; the only trace was
`callerKind: unattributed`. Offered "find them first, then refuse", "refuse
now" or "keep it", the owner chose the first. Trigger: the cluster's account
is about to pay for a call (`ClusterAccountClosedTo`). Evidence: the call's
acting id and its context. Path, in order (`auth.ActsForTheCluster`,
`component/auth/cluster_work.go`): an id minted for the cluster's own actors
(`system:`, `cluster:`, a connector; an operator's service-account token may
carry a `system:` subject too) is the cluster's; a call that names nobody is
the cluster's when its context carries the cluster's own actor or a job wired
as the cluster's (`auth.ContextForClusterWork`); anything else that names
nobody is refused with `ClusterAccountUnnamedReason`, and the gate is not
asked; a person is judged by the gate. A call that names a person is that
person's whatever its context carries, a job's stamp included, so a job
resolves under a context that names nobody. WHO A CALL IS FOR IS WHAT ITS
REQUEST NAMES: the seams that build a request fill an empty acting id first
(the router from the access context, then the run's owner; the engine the
same), and the rule does not read a person off the context again, because
the keys are asked about by the id alone and reading the person there would
offer the cluster's account while leaving their own keys out.
Alternatives not taken: refusing before the sweep (would have stopped the
paths below unannounced), and keeping the absence rule (the owner's
bring-your-own rule leaked through every lost caller). Why a JOB and not the
system actor for wired work: `ContextWithSystemActor` puts a `system:` id on
the call, and the fleet reads the acting id to choose machines (blank reaches
the machines lent to cluster work, a named id only its own), so the job would
have lost the shared machines it reaches today; the job's name claims the work
and leaves the id blank, and it records `callerKind: system`.

The sweep, before the flip, traced every production path to a model (the
engine's prompt entry points, the router's direct callers, the stream
handlers, the boot-wired layers). Fixed: Ask's suggestions answered on a BFF
with no agent replica, a transcription opened on the node holding the speech
provider and an agent turn on a direct stream read the stream's context, which
carries claims and no access context, so they named nobody; they now take the
caller (`callerContext`, `component/grpc/ai_handlers.go`). The safety check
resolved its model at start for nobody and kept it, and was judged at each
call by the caller it screened; it now resolves and calls as a named job
(`resolveForClusterJob`, `app/ai_call_sites.go`), and the healer, which is not
wired today (`wireWorkHealer` has no caller), is written the same way for when
it is. A request built outside the engine inside a run (the agent replier's)
is the run owner's: the router reads `RunContext.OwnerUserId` when no access
context names anybody, as the engine seam already did
(`component/router/resolve_for.go`), and so does the cache-hit record
(`cache_served.go`). Left as they are: the planner's responsibility intake,
which nothing subscribes, and the context-free `Router.Resolve*` methods,
which nothing in production calls; both name nobody and would be refused.
Fallback: a path the sweep missed fails with the reason on its decision row
when it reaches a vendor, instead of spending quietly; a machine lent to
cluster work may still serve it, because the fleet reads a blank acting id as
cluster work, and its row then reads `callerKind: unattributed`. Invariant:
the cluster's account pays unasked only for work that says it is the
cluster's. Tests: `TestActsForTheClusterOnlyWhenTheCallSaysSo`
(`component/auth`), `TestACallThatNamesNobodyIsNotPaidByTheClustersAccount`
and `TestARequestThatNamesNobodyIsNotPaidUnderAPersonsContext`
(`component/memql`), `TestResolveForReadsTheRunsOwnerWhenNoActorIsOnTheContext`,
`TestAJobsStampDoesNotPayForAPersonItsContextNames`,
`TestAStructuredClientResolvedOnceWritesEachCallAsItsOwn` and
`TestCacheServedRowInARunNamesTheRunsOwner` (`component/router`),
`TestAClusterJobResolvesAndCallsAsTheJob` and
`TestTheSafetyCheckIsWiredAsTheClustersJob` (`app`), `caller_context_test.go`
(`component/grpc`). Known limits: read in the code
and not tested, an anonymous stream may send `ExecuteQuery`, and a builtin
that declares no capability (the `ai` builtin among them) checks no actor, so
an anonymous caller may reach a model call; the cluster's account no longer
pays for it, and whether it should be reachable at all is not settled here.
Not run against a real vendor.

**The cluster pays for its own machinery, even when a person's action starts
it (owner decision, 2026-11-23).** Trigger: a model call made by work the
cluster runs as itself after somebody's action: an automation an event or a
schedule starts (it runs as its own actor unless it inherits a person's,
`component/automations` `installRunActor`), the command-safety check screening
a person's command, repair. Path: such a call says it is the cluster's (its
actor, or its named job), so the cluster's account pays when it reaches a
vendor, and the person whose action set it off pays nothing and is not asked.
Alternative offered and declined: charging the person who set it off (their
key, or nothing for somebody without one). Why: these are what an owner or an
admin switched on, they behave the same for everybody, and per-person payment
would make them fail for anybody without a key. No code changed with the
decision; the paths and tests are the section above's.

**The record of a key-paid call that failed keeps the router's words, not the
vendor's (owner decision, 2026-11-22).** `v1:router:call` is readable by every
signed-in person, and its `errorMessage` held the error as the vendor wrote
it. For a key that sentence is about one person's account at the vendor: their
organization, their plan, a masked part of their key. `recordedError`
(`component/router/failure_reason.go`) writes the stable code and the router's
sentence instead whenever the decision says a key paid, for every failure and
not only one about the account, because a rate limit names the organization as
readily as a refusal does. The observed row and the `fallback_used` row both
go through it. The one other place a failed attempt's error is written down,
the door report of the ceiling refusal a wrapper answers before its next vendor
hop (`fallbackHopRefusal`), uses the same words when a key paid for the attempt
that failed. Alternatives: scrubbing the vendor's text (no list of what a
vendor may say exists), or hiding the field from the projection (a raw read
still returns the row). The key's owner reads the vendor's words on the key's
page, from the key's state. Not covered: the error a failed call returns to
its own caller is unchanged, and on the stream it was already a generic
sentence with an error id. The cluster's own account keeps the error's text.
Tests: `TestAKeyPaidFailureKeepsTheRoutersWordsAndNeverTheVendors`,
`TestACeilingRefusalAfterAKeyFailedNeverQuotesTheVendor`.

**A log line names a key by `logger.Subject`, never by an attribute called
keyId** (`keySubject`, `integrations/vendorkeys/store.go`). The production log
handler blanks the value of every attribute whose name contains "key", so every
warning in the package printed `keyId=<redacted>` and none said which key.
Test: `TestNoLogLineUsesAnAttributeTheHandlerRedacts`.

**Limits.** Nothing here ran against a real vendor: the vendors are test
servers answering as their documentation describes. A restricted OpenAI key is
recognised by the wording of OpenAI's refusal, which is not documented as
stable; a 403 that names no missing permission verifies nothing and saves
nothing. Vision, embeddings, speech, transcription and images are never paid by
a key. A person's non-default key at a vendor is never spent until a route can
name an account. `recordRouterCall` is reachable from a signed-in client, so a
key's activity counts only the rows the router wrote (`row.createdBy`), and a
call record a person wrote naming somebody's key changes no figure. The owner
notice is at-least-once: a mail that went, and whose record then failed to
write, goes again.

## Memory search embeds as its indexer (2026-11-24)

From the [memory-search design record](../../superpowers/specs/2026-11-23-memory-search-model-switch-design.md),
section 1 (the owner's decision 7): memory search is one index for the whole
cluster, and the owner provides it.

**Every memory-search embedding resolves as the binding's indexer**
(`EmbeddingIndexerForCall`, `component/memql/embedder_indexer.go`;
`resolveEmbeddingProvider`, `app/ai_call_sites.go`). Trigger: a `fleet:` model
was resolved for whoever asked, so an item was embedded on its writer's
machines, and an item written, or a search run, by somebody with no machine
offering the bound model was never embedded. The binding now records
`indexedBy` and `chosenBy`. For a fleet reference the request's `UserId`
becomes, in order: the indexer the context names (`ContextWithEmbeddingIndexer`:
the index job, or a caller already holding the binding); the active binding's
`indexedBy` when the name is its reference; else nobody, and the call is its
caller's as before. A vendor reference is unchanged: it runs on no one's
machines and the cluster's account already pays for embeddings. The engine's
attribution fills `UserId` only when a request left it empty
(`ai_attribution.go`), so the decision names the indexer. The binding is read
at most once per call, not at all when the context names the indexer, and a
failed read borrows nobody.

**The hop carries the indexer's assertion, and nothing else** (`EmbedAsIndexer`).
Trigger, reproduced in process: the bff embeds memory and holds no stream, so
every fleet embedding it makes is forwarded, and the receiving replica checks
the machine against the forwarded assertion's subject (`owner_mismatch`,
`integrations/agent/worker/model_forward.go`). A call resolved for the indexer
and carrying the writer's own assertion is refused before start. Chosen path:
for each call, the indexer's writer-scoped assertion
(`auth.ForwardedAuthorityForUser`, the model pull runner's and the deployer
fleet's form) is bound as the call's forwarded authority only; the actor stays
the caller, and the caller's context is unchanged after the call.
Alternatives: binding the indexer's whole context, as `deployer_fleet.go`
does, would run the call as the indexer, and a work run's provider admission
requires the actor to be the run's owner (`integrations/work/provider_admission.go`),
so every embedding inside another person's run would be refused; binding
nothing keeps the refusal. Invariant: the subject comes off the binding row or
the index job's run, never a caller's argument; it reaches only the embedding
call of a provider the router resolved for that subject; a test persona never
borrows, and its call fails closed.

**Release knowledge seeds stop waiting for an owned turn when the binding names
its indexer** (`integrations/knowledge/release_seeds.go`). The deferral existed
because the lifecycle actor is the cluster, which has no machines. A fleet
binding with no indexer, bound before indexers existed, still defers
(`fleet-authority-unavailable`) rather than manufacturing a person; an offline
indexer defers as `embedder-unavailable`, as before.

**The binding's writes** (`dsl/platform/mutations.memql`, all `@serverOnly`).
`flipEmbedderBinding` states the whole new model: an omitted previous
reference, indexer or chooser is written empty, and `reembedRunId` always is,
so a flip never inherits the previous model's indexer or the run that filled
the previous model's table. `setEmbedderBindingChoice` writes only the fields it
is given. `recordRetiredEmbedder` writes a retired model's row at
`retired-<16 hex>` (`RetiredEmbedderBindingID`, the hex of its vector table's
name), states the whole row each time so a stale `droppedAt` does not survive
a new retirement, and refuses any other id. All of it is binding rows in
Postgres; a replica holds none of it and reads the binding fresh on each call,
so a retry, a restart or another replica sees the same indexer.

**The indexer must still be an owner.** Trigger: every resolution that names
an indexer. Evidence: the engine's read of active users whose stored role is
`owner` (`IndexerIsActiveOwner`, cached 60 s per replica, so a demotion reaches
every replica within a minute and the hot path costs no read). Path: when the
indexer is not an active owner the embedding is REFUSED with a plain reason
(`ErrEmbeddingIndexerNotOwner`); writers log their usual "until backfilled"
line and a later backfill catches up once an owner chooses the model again.
Rejected: falling back to the caller, which would send memory text to a
writer's machine and mix two machines' vectors in one index. Stop: an owner
chooses the model. An EMPTY indexer is not refused: it is a binding made
before indexers existed, resolved as its caller until `adoptEmbedderIndexer`
names the first active owner whose catalog offers the model (boot readiness,
`WriteModuleReadiness`). A lookup that fails and has no earlier answer refuses.
One that panics clears the cache's reading mark on its way out, so the next
call reads again rather than the replica never reading the owners again
(`TestAnOwnerReadThatPanicsDoesNotStopLaterReads`).

**The automatic first choice** (`autoBindEmbedder`) binds only an ONLINE
embedding model of an active owner's catalog (their machines and the ones lent
to them), indexed by that owner, chosen by nobody. It never binds a vendor model
and never one only a non-owner's machine offers; with no candidate it binds
nothing and the next readiness pass retries. `setEmbedderBindingChoice`
read-merges the row, so every caller holds the binding lock
(`lockAskConversationKind(ctx, "active", "embedder-binding")`) around its read
and write (memql#5431). Tests: `component/memql/embedder_autobind_test.go`.

**Limits.** Embedding
resolutions write no `v1:router:call` row (`resolveDirect` has no observer),
so the indexer is named on the request and the resolution, not in a ledger
row. A test persona's memory-search embedding fails rather than running on its
own machines. Not verified on a live cluster. Tests:
`component/memql/embedder_indexer_test.go`; `app/embedding_indexer_test.go`,
through the real router; `integrations/agent/worker/memory_search_hop_test.go`,
across the hop in process (`-tags agent`);
`TestOwnedReleaseIndexing/ScheduledEmbedsAsTheIndexer` and
`.../ScheduledDefersWithoutInventingFleetAuthority` in
`integrations/knowledge/release_work_db_test.go`.

## One job rebuilds, backfills and flips memory search (2026-11-24)

From the same [design record](../../superpowers/specs/2026-11-23-memory-search-model-switch-design.md),
sections 4, 6 and 9. The index stores vectors and no text, so a missing vector
is made again from its row by the writer's own recipe (`memory_sources.go`).
One scheduled job does all of it (`component/memql/memory_index_job.go`,
automation `memoryIndexTick`, builtin `memoryIndexStep`): a switch's rebuild
into the new model's table while search keeps the active one, the flip, and
the backfill of what the active table is missing.

**Where it runs.** Every minute, for a 45 s budget plus a 10 s grace, PLACED on
the agent (`node="agent", lease="memory-index"`). Trigger: an embedding with a
machine model needs fleet inference, which an identity, workbench or edge
replica lacks (`app/cluster_worker*.go`); on the general cron leader the job
would have waited forever whenever the lease landed there. Inside a tick, the
job takes `pg_try_advisory_xact_lock(hashtextextended('memql:memory-index', 0))`
on a write-gate connection and returns at once when another replica holds it.
The transaction-scoped form on the gate pool, not a session lock on the request
pool: a session lock does not survive a transaction pooler, and the request
pool ends an idle transaction after 60 s. A replica that dies drops the lock.
The cost is recorded in the connection budget
([db-connection-budget.md](../../public/operate/db-connection-budget.md)): the
replica running the job holds one of its four gate connections for up to 55 s
of every minute, within the pool's cap.

**State lives in Postgres, and every write is fenced.** Two run rows,
`v1:platform:memoryIndexRun` at `switch` and `backfill`, carry the state, the
target, the indexer, the cursor and the counts. Every write states the whole
row (`recordMemoryIndexRun`) and is fenced to the version its writer read
(`writeMemoryIndexRun`, `ContextWithRowVersionFence`): an owner's Cancel on the
bff lands between two of the job's batches, and unfenced the job's next write
would put the run back to `indexing`. A refused write stops the tick; the next
one reads again. After a write, the witness for the writer's NEXT write is the
version its own write stored, as the mutation's result names it
(`TestARunWriteAnswersTheVersionItStored`). A plain re-read can return another
writer's version, which would then let the job's next batch pass the fence and
write over it (`TestAnotherReplicasWriteBetweenTwoBatchesSurvives`); a re-read is
only the fallback for a result that names no version, and is accepted only when
the row it reads is the row just written.
The job and the owner's builtins (`memorySearchSwitch`, `memorySearchCancel`
and `memorySearchSwitchAnyway`, `component/memql/memory_search_builtins.go`)
are the only writers and all go through `writeMemoryIndexRun`. A doubled tick (a lost lock) costs
duplicate embeddings, never a wrong row. No graph routing rule for the run
rows: nothing subscribes to their graph events (the OS polls the status), and
forwarding one would wake every node's graph subscribers per 32 items. Only
that rule is left out: like every graph write, each run-row write still emits
`cache.invalidate.v1:platform:memoryIndexRun`, which the `cache.invalidate.*`
rule carries to every node for its result-cache evictor, one small mesh event
per write.

**The cursor and the counts.** The cursor names one source and the last item
done in it; earlier sources in name order are done. A batch (32 items) that
embedded or failed anything is saved before the next batch, so a restart or
another replica resumes after the last item embedded and embeds nothing twice.
A batch of items already present is saved with the tick's end instead: losing
it costs presence checks, never an embedding, and the backfill walks every item
every ten minutes. Rows keep only their newest version past a day
(`@retention`). Counts are per walk: total = done + skipped + failed; unsourced,
set at a walk's end, counts the active table's entries no source rebuilds;
missing counts the items found absent or stale and left so (below). An
item its source cannot rebuild (a payload that does not decode, a lesson event
that does not read as a lesson, a lesson head with no receipt) arrives as a
`MemoryItem` with `Failure` and is counted failed and logged; a source that
cannot be read counts once. Nothing drops out silently. A walk resumed after a
wait from its beginning (an empty cursor) counts from zero: a `switching` run
parked before its flip resumes as a catch-up walk, and carrying the ended
walk's counts read progress above the estimated total and held the flip for
failures the owner had already answered with Switch anyway
(`TestAResumedWalkThatStartsFromTheBeginningCountsFromZero`). A page of a row
source reads only the columns the walk uses, `id`, `createdAt` and `payload`
(`memorySourceRowsQuery`): the full row's schema, metadata and provenance
crossed the wire for every item of every walk, and the backfill walks the
whole corpus every ten minutes (`TestTheSourceWalkReadsOnlyTheColumnsItUses`).

**What counts as missing.** An item is missing from the target when
its vector is absent OR older than its row's newest version
(`memoryIndexCurrent`): a vector is keyed by `(id, vector_field)` and carries no
text, so presence alone cannot see a row rewritten after it was embedded.
During a switch the writers write only the active table, so without this a row
the first walk embedded and someone then rewrote would answer from its old text
after the flip, and the backfill could never repair an edit whose live re-embed
failed. The rule runs in every walk: switch, catch-up, after the flip, backfill.
GUARD: every registered writer writes the row version first and the vector
after (the observation, conversation evidence, acknowledgement, catalog and
Library chunk writers), so a row embedded when it was written is never
embedded again; the version is the writer's clock and `updated_at` the
database's, so a vector within `memoryIndexClockSlack` (2 s) still counts as its
row's (`TestARowRewrittenAfterItsVectorIsEmbeddedAgain`,
`TestARowRewrittenDuringTheSwitchIsEmbeddedAgain`). A row whose id hashes its
own text is exempt: its text never changes under the id, and it is rewritten by
review stamps and every boot's re-seed. `MemorySource.ContentAddressed` asks
that of EACH row, never of a source, because one source holds both kinds. A
knowledge chunk is exempt only when its id recomputes as `chunkIdFor` of its own
domain, sourceRef, seq and text (`knowledgeChunkHashesItsText`): ingest, the
seed corpora and the canonical and release seeds. An LLM-seeded or bridge chunk
is keyed by `seedChunkId`, the recipe version, the domain and the index, and the
seed workflow writes every chunk each time it runs, so a re-run at the same
recipe version writes new text under the old ids; a Trainer chunk's id is its
caller's. Those are versioned, so the new text is embedded again, at the cost of
one embedding per rewrite (a review stamp included). The first backfill after
this lands re-embeds, once, every LLM-seeded, bridge and Trainer chunk whose row
was stamped after its vector: that catch-up is a one-time jump in the backlog,
not a fault. Tests:
`TestOnlyAChunkWhoseIdHashesItsTextIsPresenceOnly`, and
`TestCanonicalKnowledgeDB/MemorySearchKnowsAContentAddressedChunkFromItsStoredRow`
on the rows as the writers store them.

**Waiting is not failing.** An item is tried three times, then counted failed,
and the walk goes on; the next walk tries it again. When the model cannot be
reached at all (`memoryIndexWaitReason`: every door shut, no machine offering
it online, `ErrFleetUnavailable`, the indexer not an owner, no embedding
writer on the replica), the run goes to `waiting` with a plain reason, keeps
its cursor and counts nothing; the next tick tries again. A vendor refusal
waits too: counting every item failed during an outage would offer the owner
"Switch anyway" over an empty index. The indexer is re-checked before a
tick's first step that embeds or moves the binding (`indexerOwnerAnswer`);
a fleet model with no indexer waits, since it would resolve as the job and
reach nobody's machines. A check this replica could not make (no owner set
read yet) waits too, since an unconfirmed indexer is not trusted, but in
neutral words ("the cluster could not confirm who its owners are; the next
tick asks again"), never as the demotion it may not be, which would send an
owner to choose the model again for nothing
(`TestAnOwnerCheckThatCouldNotBeMadeWaitsWithoutSayingDemoted`).

**An item nobody answers is counted, and two in a row are a wait.** Trigger:
a machine that takes a call and never answers it says nothing a refusal would.
Each attempt was capped at 30 s (`memoryIndexItemTimeout`) and attempts
stopped at the tick's hard limit (the 45 s budget plus 10 s grace), so an item
over 30 s got at most two attempts a tick and then stopped the walk BEFORE
itself: never counted failed, the cursor never past it, retried first by every
tick for ever, with no wait reason, so no backfill counting walk ran either.
Chosen path: an attempt that runs out the WHOLE per-item timeout is not
retried in the walk, and an item whose every attempt did so is unanswered:
counted failed, the walk goes on, the next walk tries it again. The second
unanswered item in a row (`memoryIndexUnansweredInARow`) makes the run wait,
"the indexer's machines offering <model> are not answering" (a vendor model:
"<ref> is not answering"), that item not counted, as for a machine that is
offline; a waiting backfill then counts its backlog, and each tick tries the
item once more. The streak is `counts.unanswered` on the run row, so it
survives the tick between the two (a timed-out item takes most of a tick);
any answer, written or refused, ends it, and every new walk starts it at zero.
An attempt the tick cut short, given less than the whole timeout, is the
tick's time running out, and the item is tried again, first, next tick.
Rejected: keeping the retry (it is what stalled the walk), and a per-tick
streak, which never sees two 30 s items in one 55 s tick. Cost: a hung
machine's first unanswered item is counted failed. Tests:
`TestAnItemThatNeverAnswersIsCountedFailedAndTheWalkGoesOn`,
`TestTwoItemsInARowThatNeverAnswerMakeTheRunWait`, and the streak's round trip
in `TestARunWriteAnswersTheVersionItStored` (db).

**The backlog is counted, waiting or not.** Trigger: design
section 8's "37 items waiting: none of your machines offering ... is online",
which no count the job kept could say. A waiting walk stops at its first
missing item, and `counts.failed` is often 0 while it waits. Every walk that
ends now records what it left missing on the run: `missing`, the items found
absent or stale whose embedding failed (`counts.missing`), with `missingAt`. A
waiting BACKFILL also takes a counting walk at the backfill's cadence
(`count`): every source from the first, presence and staleness reads only,
nothing embedded, on its own cursor and tally (`counting`), so the embed
walk's cursor and counts stay put. It is saved with the wait at the tick's end
(losing it costs a re-read of presence), resumes on the next tick on any
replica, and its end records `missing` and `missingAt`. A fresh walk of the
same model keeps the last count until its own end. A switch's waits count
nothing: the screen's backlog is the active index's. Rejected: counting with
SQL, because a source's recipe and its lesson items are Go, and a count on
every status poll, which would walk the corpus each time. Tests:
`TestAWaitingBackfillStillCountsWhatIsMissing`,
`TestACountingWalkResumesFromItsOwnCursor`.

**The flip.** Automatic only when the catch-up walk left nothing failed and
nothing unsourced; otherwise `needsDecision`, the owner's move. A catch-up
walk that embedded what arrived meanwhile still flips (rejected: walking again
until a walk finds nothing, which never ends on a busy cluster); what is
written after it goes to the active table and the walk after the flip catches
it. `flipMemoryIndex` holds the binding lock around its fresh reads and writes
and fences the binding write to the version read under it (memql#5431).

**The flip is ordered steps, and every prefix is finished.** It is
not one transaction: the engine writes only through its mutations, each its own
statement, and the lock is on another connection. `switching` is saved first,
and the next tick finishes whatever prefix a crash left. What each prefix
leaves:

1. `switching` saved, nothing else: search reads the active model; the next tick
   runs the whole flip.
2. The active model recorded retired (`retireAt` = now + 30 days, its id derived
   by `RetiredEmbedderBindingID`), the binding not moved: its index is dated
   though still in use, which the daily cleanup never drops while it is active;
   the next tick records it again with a later date and goes on.
3. The binding moved (one row version, stating `reembedRunId` empty): search
   reads the new model; the semantic answer cache may hold the old model's
   answers, which no lookup matches (below); the run still says `switching`
   with no previous model. The next tick writes no binding, empties
   `semantic_ai_cache`, and records `finishing` with the previous model taken
   from the binding. It does so even when the indexer is no longer an owner:
   nothing in those steps embeds or chooses a machine, so the run is not
   parked; only the walk after the flip waits. A run that WAS parked here, as
   `waiting` with no previous model (a tick that had lost the job lock wrote
   its wait between another tick's binding write and its `finishing`, which
   the fence then refused), resumes to `switching` rather than `finishing`
   (`memoryIndexResumeState`), and takes the same steps without the indexer
   check: resumed as `finishing`, the cache delete and the previous model
   would never come. Only a binding the flip wrote counts, which records the
   model it replaced (`previousRef`); a binding naming the target that was
   written otherwise (a first binding, or by hand) left no flip part done,
   and its run resumes as `finishing`, where it once re-ran these steps every
   tick its indexer could not index.
4. The cache emptied, `finishing` not yet recorded: as 3, and the DELETE runs
   again.
5. `finishing` recorded: the flip is over, and the walk after it follows.

Only a `switching` run flips: `flipMemoryIndex` refuses `needsDecision`, which
Switch anyway leaves by writing `switching` for the tick to flip. Tests:
`TestAResumedFlipFinishesFromTheBinding` (another replica; the indexer no
longer an owner; parked as waiting after the binding moved),
`TestAWaitingRunResumesTheWalkItWasIn`, `TestOnlyASwitchingRunFlips`.

**The semantic answer cache follows the binding.** It was wired once
at boot with the model bound then (`WireSemanticCache`), so after a flip every
running replica went on embedding its keys and lookups with the replaced model,
refilling `semantic_ai_cache` in that model's space, and a replica restarted
later compared new-model lookups with those rows. Now each lookup and write reads
the binding (fresh, like every memory-search embedding), embeds with its model as
its indexer (`boundSemanticEmbedder`), and keys the row by the model as well as
the namespace (`semanticModelNamespace`), so a lookup never compares two models'
vectors, including a row a lagging replica writes after the flip's DELETE. The
cache is wired before any model is bound, and works once one is. Until then
every lookup and store of an enabled namespace fails open the same way, so the
log says it once when the cache enters that state and once when an embedding
works again, not at every call; each failure is still counted, and any other
embedding failure is logged as it happens (`logEmbedFailure`). LIMIT: the
table's `embedding` column is `vector(1536)` (migration 20260622000000), so it
holds only a model 1536 wide, as `embedding3Small` is; under any other width
(`qwen3-embedding:0.6b` is 1024), every lookup and store of an enabled
namespace fails at the column, is counted and falls through to a fresh call.
Nothing is enabled by default, so this costs nothing until an operator enables
a namespace; a column per width, as the vector tables have, is not built.
Tests:
`TestTheSemanticCacheFollowsTheBinding`,
`TestTheSemanticCacheIsWiredBeforeAModelIsBound`,
`TestTheSemanticCacheSaysOnceThatNoModelIsBound`.

**Limits.** Not run against a live cluster. The store path in the db tests is a
stub of `integrations/embedding`'s contract (this package cannot import it);
that integration's own tests hold the real one. A walk's `total` counts what it
has visited, so a progress figure for a running switch needs the active
index's count as its denominator. A row rewritten within the clock slack after
the job embedded it keeps the older vector until its next write. So does a row
rewritten between a batch's read and that item's embed: the job embeds the text
it read, and its vector, stamped after the rewrite, then counts as current. In a
backfill or a walk after the flip the target is the active table, which the
writers write too, so the job's late write can also replace the vector the
writer had just embedded from the new text. The window is one batch's
embedding time; closing it would mean reading each batch's newest versions
again after it embeds. A counting walk cut off when the model comes back keeps
its cursor and tally, and finishes at the next wait, stamping `missingAt` with
its end: the backlog then reads as counted later than some of it was, and may
count items the embed walk filled meanwhile, until the next count.
Tests: `component/memql/memory_index_job_test.go`
(the decisions); `component/memql/memory_index_job_db_test.go` (two engines over
one database: the lock, the resume on another replica, the flip, the width
change, the backfill, the waits); `TestTheLessonSourceReadsItsEventsFromPostgres`
in `integrations/library`.

## The owner chooses memory search's model; old indexes are kept 30 days (2026-11-24)

From the same [design record](../../superpowers/specs/2026-11-23-memory-search-model-switch-design.md),
sections 3, 6, 7 and 8. Six `@sdk` builtins behind Cluster > Settings > Memory
search, and one daily cleanup (`component/memql/memory_search_builtins.go`).

**Owner only, as parts.** `memorySearchStatus` and `memorySearchChoices` need
`read` on `app:cluster/memorysearch`; `memorySearchSwitch`, `memorySearchCancel`,
`memorySearchSwitchAnyway` and `memorySearchConfirm` need `execute` on it. Both
are seeded on `owner` alone (`dsl/rbac/seeds.memql`, mirrored in
`component/auth/rbac_model.go`): the model decides whose machines receive every
person's memory text, or which vendor account pays for all of it. An act is
recorded as a person (who started, who chose, who indexes), so the cluster
acting is refused.

**Every act is an active owner's, on top of the part** (`memorySearchOwnerGate`).
Trigger: Settings > Access can grant the parts to anybody, and the first cut
checked for an owner only when a machine model was chosen, because its chooser
becomes its indexer. A grantee could then bind a vendor model, start a vendor
re-index or confirm a vendor model nobody chose, and the flip recorded the
grantee as its chooser, so no owner was ever asked -- against design decision
2 and sections 2 and 8 (a vendor model is bound only by an owner choosing it;
owners only). Chosen path: the part stays the gate the builtin path checks, and
every act -- a switch to any model, a take-over, Keep (Confirm), Cancel and
Switch anyway -- first asks the per-replica owner set the resolver and the job
ask, before it reads or writes anything else; a caller who is not an active
owner is refused in plain words ("only an active cluster owner can change
memory search, and you are not one"). A person granted the part sees the page
and its state and acts on nothing: the status answers `mayAct` from the
caller's side (`execute` on the part through the builtin path's own capability
check, AND an active owner), both take-overs are offered only where it is true,
and the screen draws no act where it is false. Rejected: keeping the grantee's
vendor choice and documenting it, which made the docs match the engine instead
of the design. The cost, if an owner wanted a deputy: the deputy can only watch,
and relaxing it is one check. A replica that has not read the owner set yet
(its reads failed, or the first is still running) reports that failure
(`indexerOwnerAnswer`) instead of "you are not an active cluster owner", which
would be a guess. Tests: `TestEveryActIsAnActiveOwners`,
`TestStatusSaysWhetherTheCallerMayAct`,
`TestTheStatusAsksAnActsOwnGatesWhetherTheCallerMayAct` (db),
`TestAnOwnerCheckThatFailedIsReportedAsAFailure`,
`TestAnOwnerCheckWithNoSetToAnswerFromSaysWhy`.

**No builtin flips.** The binding moves inside a builtin only for a cluster's
FIRST model (`bindEmbedder`): nothing is indexed under another. Every other
change of model is a `switch` run row that the job's tick carries out. Trigger
for the rule: the flip is ordered steps that the next tick finishes from
`switching`, every prefix of it, and a builtin that died after moving the
binding would leave a run the tick never resumes. So `memorySearchSwitchAnyway`
(from `needsDecision` only) writes `switching`, and a switch over an active
index that holds no vector is written `switching` directly; either way the tick
flips within a minute.

**`memorySearchSwitch`.** No model bound: bound at once. A binding that lands
between that read and `bindEmbedder`'s own, under its lock, makes
`bindEmbedder` refuse with directions to Memory search, where the owner already
is; that refusal (`errEmbedderBindingActive`) is answered "changed meanwhile,
try again" instead (`TestABindingThatLandsMeanwhileIsAChangeNotADirection`),
and `bindEmbedder`'s own lock held elsewhere is said as the binding lock's is
(below). Otherwise a look before the lock says only whether a new switch
starts, so the new model can be probed as its indexer OUTSIDE the lock (a
machine call takes seconds); everything is then decided again under the binding
lock, from the run and the binding read there (a state that moved meanwhile is
"changed meanwhile, try again"):

- A switch before the flip refuses another model, before anything is probed.
  One held in `needsDecision` names Switch anyway and Cancel; any other says to
  cancel it or let it finish. Its own target chosen again is the take-over of
  the RUN's indexer (below), or nothing. The model in use chosen again is the
  take-over of the BINDING's indexer, the switch left as it is (below).
- A FLIPPED switch (the binding names its target; `finishing` or `waiting`) is
  the way out. Trigger: its walk after the flip embeds as the
  run's indexer, and with that indexer demoted or without the model every act
  was refused, while search refused queries and the previous model's kept index
  neared its drop. The model in use chosen again takes over the binding and
  sets the run's indexer to the binding's, so the walk resumes. Another model,
  switching back included, closes it `done` (its remaining walk is the
  backfill's, over the model it made active) and starts the new switch,
  fenced to the version the close stored. Cancel stays refused after the flip.
- No switch in progress: the model in use is the take-over or nothing; another
  model ensures the target's table and writes the run `indexing`. A table kept
  from earlier is reused: the walk embeds only what it is missing
  (`TestSwitchingBackReusesTheKeptIndex`).

A new switch starts only after the steps that can fail: the target's table
ensured, and the active index asked whether it holds anything at all, with
EXISTS (`hasVectors`) rather than a count, which would hold the binding lock
for a scan of a large index. A failure among them writes nothing, so a flipped
switch is never closed for a switch that did not start. Closing it and writing
the new switch are still two writes of one row: if the second is refused (a
writer between them) or fails, the flipped switch is closed, its walk is the
backfill's, and choosing the model again starts the new one
(`TestASwitchStartsOnlyOnceItsTableIsReady`,
`TestTheSwitchAsksTheActiveIndexOnlyWhetherItHoldsAnything`).

`bindEmbedder` still refuses to change an active binding, and now names
Cluster > Settings > Memory search. **An unfinished first binding is named.**
Trigger: a replica that dies between `bindEmbedder`'s two writes leaves a plan
that was recorded and never activated, and every other first model was then
refused as a binding that landed meanwhile, "changed meanwhile, try again",
for ever, with nothing saying what would clear it. The plan write is
`@createOnly` on the model and its width, which is what keeps a plan from ever
re-pointing a row that is active, so another model's plan cannot replace the
stuck one. Chosen path: the refusal names the plan's model
(`errEmbedderPlanUnfinished`, "an unfinished binding of <model> is in the way;
choose <model> to finish it"), which `memorySearchSwitch` passes on, and
choosing that model finishes the binding. Rejected: lifting `@createOnly`, which
would let a plan write move an active binding's model while its `activatedAt`
survived the read-merge. Limit: if the plan's model is never offered again,
the row has to be removed by hand. Test:
`TestAnUnfinishedPlanIsNamedSoItCanBeFinished` (db).

**The take-over (design section 1; `memorySearchTakesOver`).**
Choosing a machine model again makes the caller its indexer and chooser when
the indexer is empty, is no longer an active owner, or has no machine, own or
lent, offering the model for embeddings (online or not, as adoption reads it)
while one of the caller's does. Both catalogs are read as the cluster
(`readinessEvaluateContext`), so the answer does not depend on whose session
asks. A healthy indexer keeps it, and only an empty chooser is filled; a vendor
model has no indexer and only an empty chooser is filled (which also confirms
it). Rejected: replacing a healthy indexer, which would move every person's
text to another owner's machines for nothing, and taking over when neither
catalog offers the model, which would leave nobody able to index.
**It applies too when the indexer's machines are only offline**: none of the
indexer's machines offering the model is online while one of the caller's is.
Trigger: with catalog presence alone, an indexer whose laptop slept kept every
other owner from taking over while search by meaning failed for everybody,
against design section 1's pause and section 8's example ("none of your
machines offering ... is online"). Evidence: the fleet catalog's own online
flag on a machine that embeds with the model (`FleetMachine.Online`, which
`fleetcatalog.Project` sets while a replica holds the machine's stream, the
flag the router and the choices read; `memorySearchOffering`). Cost: an owner
whose machine merely slept finds another owner indexing when it wakes, after an
explicit act on the same model that re-indexes nothing. Tests:
`TestChoosingTheModelInUseTakesOverAnIndexerWhoCannotIndex`,
`TestAFlippedSwitchWhoseIndexerCannotIndexIsTakenOverByChoosingItAgain`,
`TestChoosingTheRunningSwitchsTargetAgainTakesItOver`,
`TestSwitchingBackDuringTheWalkAfterTheFlipStartsANewSwitch`.

**The take-over while a switch runs.** Design section 1 lets an
owner take over by choosing again at any time. Trigger: before the flip,
`memorySearchSwitch` refused the model in use as "another model", yet search
queries and every writer embed as the BINDING's indexer for the whole rebuild,
so with that indexer demoted or without the model, search stayed refused until
the flip. Chosen path: the model in use chosen before the flip runs the same
take-over as with no switch (`memorySearchKeep`, under the binding lock), and
the running switch is not written: its own indexer is the run's, taken over by
choosing its target (above), and the flip names that one. Rejected: moving the
run's indexer too, which would replace a run indexer who can index, and
leaving the refusal, which keeps search down for hours on a large corpus.
**The status says when it applies** (`takeOver`): whether the caller, choosing
the model in use again, would become its indexer -- the take-over rule asked
from the caller's side (`memorySearchOffersTakeOver`), false for the indexer
themself, a caller who may not act (`mayAct`, above), a vendor model, or no
caller. So Memory search offers the act only where it changes something. A
catalog or an owner check that cannot be read answers false, logged, and the
next read asks again; the status itself still answers. Tests:
`TestChoosingTheModelInUseDuringASwitchTakesOverTheBindingsIndexer`,
`TestStatusSaysWhenChoosingTheModelInUseTakesOver`.

**The switch says it too.** A running switch whose OWN indexer
cannot index was told only by its `waitingReason`, though choosing its target
again is the take-over of the run's indexer (above), and design section 1 lets
an owner take over at any time. So the switch summary carries `takeOver`, the
same rule asked for the caller, the RUN's indexer and the switch's target, and
`indexedBy` and `indexedByName` for the run's indexer, so the Switching row can
offer the act and say the waiting reason from the viewer's side. It is false
once the switch has flipped, when the target is the model in use and the row's
`takeOver` already answers for the one act there is, and once the switch is
over. The run's indexer's name is the binding's when they are the same person,
so a poll reads it once. Test: `TestTheSwitchSaysWhenChoosingItsTargetAgainTakesOver`.

**Fenced, answered, never retried.** Every run-row write goes through
`writeMemoryIndexRun`, fenced to the version the builtin read. A refused fence
reaches the owner as "memory search changed meanwhile, try again": the state the
act was decided on is gone, and deciding again is the owner's call. Switch,
cancel, confirm and the cleanup hold the binding lock around the reads they
decide on and their writes, which is what the flip holds. It is a try-lock: held
by another request, the act answers that the model is being changed elsewhere,
try again, rather than waiting. Any other failure to take it (no gate pool
wired, every gate connection busy, the database) is reported as the failure it
is, never as somebody else's change, and the lock's own words ("MemQL is already
working in this conversation", which are Ask's) never reach an owner
(`errAskConversationHeld`, `memorySearchLock`;
`TestOnlyALockHeldElsewhereReadsAsBeingChangedElsewhere`).

**A version stamped after the one read (memql#5431's third part).**
Trigger: a fence checks that a row did not change; it does not make the new
version later, and a replica whose clock lags the last writer's would stamp an
OLDER version, which every reader passes over as superseded. Every write of
these rows now carries a REQUIRED `versionTime`, stamped as its version:
`VersionTimeAfter(<newest version read>, now)` (`latestRowVersion`, read under
the binding lock where one is held). The writers: `writeMemoryIndexRun` (every
run row, after the version it is fenced to), the flip (the binding after the
version it fenced, the retired row after its own), `bindEmbedder`'s plan and
activation of a cluster's first model (each after the newest version, read
under its lock), `writeEmbedderChoice` (adoption, `bindEmbedder`, the take-over
and Confirm), and the retired rows Cancel and the cleanup write. The run rows
were already safe through the fence's own clock (`fenceWriteClock`); the
binding choice, the first binding's two writes and the retired rows were not.
Tests: `TestEveryWriteIsStampedAfterTheVersionItRead`,
`TestAFirstBindingIsStampedAfterTheVersionItRead` (the last versions stamped
an hour ahead).

**Cancel** holds the binding lock and is refused once the binding names the
switch's target (the switch happened; going back is a new switch). Otherwise the
target is recorded retired with `retireAt` = now + 30 days FIRST, then the run is
written `cancelled`: once the run says cancelled nothing else would ever date
the partial index, and the cleanup drops only dated ones. **Confirm** records the
caller as the chooser of a VENDOR binding with none, once, under the lock; a
machine model is never put to an owner this way.

**The status is one row** (`current`). `indexed` counts the active table, and
each replica keeps that count for 30 s (`vectorCountCache`,
`memorySearchIndexedTTL`): it is a `count(*)` of an index that grows with
every item, and every open screen polls every 5 to 30 s, so a poll inside the
window reads no table and the figure may lag the table by up to 30 s. A failed
count is not kept. Rejected: `pg_class.reltuples`, as fresh only as the last
ANALYZE and -1 for a table never analyzed
(`TestTheIndexCountIsKeptForAShortWhile`,
`TestTheStatusCountsTheIndexAtMostOncePerWindow`, db).
`backlog` is the backfill's last count for the active model of the items
missing from it (the run's `missing`: what its last completed walk left
missing, or what a waiting backfill's counting walk found), with
`backlogCountedAt`; `waitingReason` says why the backfill waits, if it does.
The switch's `counts.total` is what the current walk has visited and restarts
with each walk, so the summary's `estimatedTotal` gives the screen a
denominator: an ESTIMATE, `indexed + backlog`, with no walk of the corpus per
poll. `retained` lists the retired indexes still kept, leaving out any row that
names the active model or a running switch's target, and any past its
`retireAt`, which the daily cleanup drops at its next run: listed, it read as
kept until a day already gone, with Switch back offered over it
(`TestAKeptIndexPastItsDateIsNotListed`). `previousRef` is the model
the binding replaced, which is the kept index Switch back names: `retained` also
holds a cancelled switch's partial index, a model that was never in use.
`mayAct` is above, and so are `takeOver` and the switch summary's.

**The choices** are the embedding models of the caller's own catalog (their
machines and the ones lent to them), counted by the machines that embed with
them, and the vendor embedding records the cluster's own account is set up for,
each `paidByCluster`. "Set up" is the vendor-account predicate itself
(`federationReadiness`, `VendorDoorFor`'s `ClusterSetUp`: an available record
whose credential came through federation), applied to embedding records by
`federationEmbedderRecords`, which `federationEmbedders` now reads too. Who the
account pays for is not asked: an embedding is the cluster's work.

**A model too wide for the index is refused before anything is spent**
(`embeddingWidthRefusal`, `maxEmbeddingIndexDimensions`). Trigger: every
model's table carries an HNSW index, which pgvector builds only for a column of
at most 2000 dimensions, so `EmbeddingVectorTable` refuses a wider width. The
choices listed every federated embedding record, `embedding3Large` (3072)
among them: an owner confirmed, a paid probe ran, and then the table was
refused, on a switch and on a first binding alike. Evidence: the width a model
declares before it is called -- a vendor record's client (`Dimensions`, carried
on `vendorEmbedderRecord`) and a machine model's catalog row
(`catalogDimensionsFor`, which a fleet provider's `Dimensions` answers too).
Chosen path: the choices keep such a model listed, unavailable, with its hint,
as other unavailable models are; `memorySearchSwitch` refuses it before
`bindEmbedder` or the probe runs; and `probeEmbedder` refuses it after the
resolution, which calls nothing, and before the one embedding, so the
`bindEmbedder` builtin and the automatic choice are covered too. A width nothing
declares is measured by the probe (on the owner's machine, unpaid) and refused
by `EmbeddingVectorTable` before any table exists. Tests:
`TestAModelTooWideForTheIndexIsRefusedBeforeAnythingIsSpent`,
`TestTheProbeRefusesAModelTooWideForTheIndexBeforeEmbedding`,
`TestChoicesMarkVendorModelsAsPaidByTheCluster`.

**The cleanup** (`memoryIndexRetentionSweep`, daily at 03:25 UTC on the general
cron leader, five minutes after `logsRetentionSweep`'s 03:20 so the two nightly
cleanups do not start in the same minute; builtin `memoryIndexRetire`, refused
without internal origin) runs under
the binding lock, so it never reads the protected set and then drops a table a
switch or a flip made active meanwhile. It drops each retired table past its
`retireAt` and records `droppedAt`, except the active model's table and a
running switch's target, protected by NAME whatever a retired row says: a flip
that stopped part way dates the active model before the binding moves, and a
cancelled target can be chosen again (`TestTheActiveAndTargetTablesAreNeverDropped`,
`TestARetiredIndexIsDroppedAfterItsDate`). A held lock fails that run;
tomorrow's tries again, a day late costing disk and never an index in use. A
lock that could not be taken fails it too, and says so.

**What survives.** Everything is rows and tables in Postgres; a builtin keeps
nothing between calls, so a retry or another replica decides from what is
stored.

**Limits.** Not run against a live cluster. `indexed` may lag the active table
by up to 30 s (above). The backlog is as fresh as its last count:
the backfill's cadence, ten minutes, and while a switch runs the backfill
counts nothing. The probe and the store path in the db tests are stubs. The
screen's vendor cost line ("about N items", `confirmationLine` in
`clients/os/src/apps/cluster/memorysearch/MemorySearchSection.tsx`) is the
estimate `indexed + backlog`, the whole index, so switching to a vendor model
whose index is still kept (Switch back within its 30 days, or a cancelled
switch chosen again) states more items than the cluster's account pays for:
the walk embeds only what is missing there. A machine that holds its stream
but never answers leaves the run waiting "not answering", and no other owner
can take over, because the take-over reads a held stream as online. Search
embeds on that machine until it answers, or until an owner cancels a switch or
switches to another model. Tests:
`component/memql/memory_search_builtins_test.go` (the decisions, over the job's
map world, the job's tick included) and
`component/memql/memory_search_builtins_db_test.go` (two engines over one
database).

## A vendor model is chosen for a job, and API is a route of them (2026-11-22)

The third part of the [vendor accounts design](../../superpowers/specs/2026-11-21-vendor-accounts-and-api-keys-design.md)
(R1 to R7). [AI routing](../../public/operate/ai-routing.md#what-a-vendor-record-declares)
is the operator's page.

**A record says what it is for, and the selectors read only that**
(`validateProviderJob`, `VendorRecordsFor`, `component/memql/provider_job.go`;
`jobCandidates`, `component/router/selectors.go`). Trigger: a chain entry
`federation:strongest` or `federation:cheapest`, at the call's level.
Evidence: each vendor text record's declared `levels`, `rank` and price,
nothing measured. Chosen path: the records that declare the level, by rank or
by price, ties by name; the walk then filters by context floor, modality and
account. The alternative was the old behaviour, name order with no level, under
which the first record by name answered every job. A record with no level is
passed over and says so in `considered`; it still resolves by name, so a pinned
name keeps working. A record that serves OTHER levels is left out with no
line: noting each was eleven lines and about 1.2 KB on every call with the
shipped catalog, and the line said nothing a reader could act on. Speech,
transcription, image and embedding calls are not ordered by this rule: their
records are of other kinds and may not declare a level. The level read is the
one the call is SERVED at: a rule's `@level` moves the request before the walk
(`walkReq.Level = effective`, `component/router/router.go`). Read before the
rule, a strong call a rule had raised to reasoning was served by a record
that declares only strong, while its decision said reasoning. Tests:
`TestProviderJobRefusals`,
`TestALoadRefusesARecordWithABadJobAndKeepsItsNeighbours`,
`TestTheStrongestVendorIsTheHighestRankAtTheCallsLevel`,
`TestTwoReplicasOrderAlike`,
`TestAVendorSelectorChoosesForTheLevelARuleRaisedTheCallTo`,
`TestTheDecisionNamesARecordWithNoLevelAndNotTheOnesForOtherLevels`.

**The catalog's numbers are a reading of the vendors' pages on a day, not a
measurement** (`dsl/providers/providers.memql`, refreshed 2026-11-22). The file
says how a refresh is done and what each record declares. Three decisions are
not obvious from the numbers. A record's `contextWindow` is the prompt size
its one price is true for, which is smaller than the model's window where the
vendor charges more above a size; the cost is that the model is passed over
for a prompt it could have held. A name whose model the vendor shut down is
repointed to the stated replacement and declares no level, so a selector never
offers one model under two names. And ranks across vendors are an order, the
cheaper of two models of one tier first, not a claim about quality. Tests:
`TestEveryShippedVendorTextRecordDeclaresAJob`,
`TestEveryLevelHasARecordAtBothVendors`, `TestNoTwoRecordsOfALevelShareARank`,
`TestEveryRecordNameShippedBeforeTheRefreshStillResolves`,
`TestNoShippedRecordCallsAModelItsVendorShutDown`,
`TestProvidersForOneModelAgreeOnItsPrice`.

**A current Claude model is asked for structured output by format**
(`anthropicStructuredMode`, `anthropicFormatSchema`,
`component/memql/ai_anthropic_structured.go`). Trigger: a record whose params
say `structuredOutput "format"`. Why: Claude Opus 5.5 and Sonnet 5.5 answer a
forced tool choice with a 400, and a forced tool was the engine's only way to
ask Claude for JSON. Chosen path: the schema rides `output_config.format`,
fitted by a list of KEPT keywords, because the vendor documents what it
accepts and a keyword nobody listed is a refusal waiting for the first schema
that uses it. What is removed (a maximum, a length, a pattern) is written into
the field's description. The tradeoff: such a limit is asked for and not
enforced on these records. A record that says nothing sends the forced tool it
always sent. An OPEN object is refused before the request is sent, naming the
field (`fitFormatSchema`): one whose `additionalProperties` is anything but
false, or that declares no properties. The format takes closed objects only,
and closing one silently, which the first build did, made the vendor enforce
an empty object: the call succeeded and the caller got empty maps with nothing
saying so. Refused, the route's next source serves. Not fixed: a schema that
refers to itself, which the vendor refuses; the call fails as a vendor error
and the route's next source serves. The same records keep `maxTokens` under
21,333, the line above which the vendor's SDK refuses a call that does not
stream. Tests:
`TestACurrentClaudeRecordSendsOnlyWhatItsModelAccepts`,
`TestOnlyTheKeywordsTheFormatAcceptsRideTheSchema`,
`TestAnOpenObjectIsRefusedByTheFormatPathAndNamesTheField`,
`TestNoClaudeRecordDeclaresAnOutputLimitTheSdkRefusesWithoutStreaming`,
`TestARecordThatAsksForStructuredOutputAWayNobodyReadsIsRefused`.

**A reply a Claude model declined is a failure** (`anthropicDeclined`,
`ErrModelDeclined`, `component/memql/ai_anthropic_declined.go`). Trigger: the
stop reason `refusal` on any Claude path, streamed or not, and on the format
path also `max_tokens`, where text cut off mid-object is not the JSON asked
for. Before: the vendor's HTTP 200 was read as a reply, so a declined request
was an empty answer recorded as served, no other source was tried, and the
person saw nothing. The current models decline more often than their
predecessors and are the first records a selector tries. Chosen path: an
error, so the route's ordinary fallback serves from the next source; it is not
a failure of the account, so the same model is not retried on another account
(`VendorAccountFailure`). The decision line reads `failed when called:
model_declined` (`component/router/failure_reason.go`). The alternative, the
vendor's own server-side fallback, is a beta surface this engine does not
call. Tradeoff: a decline at a route's last source refuses the call where it
used to return an empty string; what a stream delivered before a decline has
already reached the caller. Read from the vendor's documentation, not
observed. Tests: `TestADeclinedRequestIsAFailureOnEveryPath`,
`TestAStreamThatEndsInADeclineEndsInAnError`,
`TestAStructuredReplyCutOffAtTheLimitIsAFailure`,
`TestADeclinedRequestIsNamedOnTheDecisionLine`.

**API is a built-in route that lists vendor sources only**
(`ValidateBuiltinRouteJobs`, `component/memql/routes.go`). It is edited,
saved under the routing document's revision and restored exactly as Local and
Apps are; the one rule it adds is asked in `SaveRouteOverride`, the only
writer of a cluster route, so it holds whichever caller reaches the document.
A call under `route:api` walks its sources and nothing else, as every route
does, and is refused naming the route. Tests:
`TestSavingApiRefusesANonVendorSource`, `TestApiCanBeEditedAndRestored`,
`TestACallUnderApiWalksVendorSourcesOnly`.

**Whether a vendor source can serve is answered per record and per level, for
the person** (`vendorServesNow`, `component/memql/routes_builtin.go`;
`VendorDoor.Payers`, `component/memql/vendor_account.go`). Before, one flag
answered every job as soon as any account could pay at any record, so a person
with a key at one vendor was told a job naming the other vendor's model was
ready. Evidence: the selector's own order at the job's level, over the
accounts `VendorDoorFor` already reads, at most once per vendor per read of
the routes; the composition of accounts is the one a call uses. The page can
still differ from a call in two ways it does not model: a call carries a
context floor from its prompt, which can pass over the record the page named,
and a call whose route a machine chose spends a key only when its owner
switched that on. Nothing is cached. Tests:
`TestApiIsReadyWithAKeyAndNoVendorAccount`, `TestApiReadinessIsThePersons`,
`TestApiReadinessAsksEachVendorsKeysOncePerRead`,
`TestALevelWithNoRecordMakesApiNotReady`.

**Auto is unchanged except for who pays** (`component/router/auto_rank.go`).
It ranks the same three shipped chains; their vendor hop gains the selector
rule above and the paying-account rule of the section before this one. Tests,
over the shipped policies and catalog:
`TestAutoStillRanksItsThreeShippedChains`,
`TestEveryShippedChainsVendorHopFindsAModelAtEveryLevel`,
`TestAutoSpendsAKeyOnlyWhenItsOwnerSwitchedThatOn`,
`TestEveryGateIsAskedBeforeAnAccount`.

**Limits.** Nothing was run against either vendor: the request a current
Claude model is sent was read from the vendor's documentation and its SDK's
source, and the request-shape test covers chat, tools and structured output,
not the two streaming paths. A route that lists the same vendor selector at
every level, as API ships, does not degrade inside itself: the walk skips a
level whose list equals one already walked, which was sound before a selector
read the level. With the shipped catalog every level has records at both
vendors, so it changes nothing today. A personal route cannot name the account
that pays for a vendor source (R5 of the design, not built), so a person's
non-default key at a vendor is still never spent. A vendor call that is not
text records no account kind, so History cannot show who paid for speech or a
picture. The two OpenAI audio models the catalog names are deprecated by their
vendor, with shutdown dates in early 2027 noted beside them.

## First pipeline PR qualification keeps approval on one attempt (2026-10-28)

Ordinary connect reads the default branch, so it cannot test a repository's
first native CI configuration before that configuration lands. A source owner
can instead preview an open, same-repository PR and qualify its exact head,
base and manifest digest with explicit compute permission, secret-name scope,
expiry and request identity. The typed builtin and generated SDK are the entry
point; there is no parallel HTTP action or private script granting execution.

The pipeline is created atomically in `qualification` state. That state reserves
the repository but remains outside automatic delivery, schedules, ordinary
manual runs and release builds. Its run carries create-only authority binding
the source, current owner and account, credential, provider repository and
installation, App identity, PR, execution policy and approved scope. Native
execution rechecks mutable authority before effects, including after restoring
the run on another replica. A later ordinary connect reads the default branch
again; qualification history cannot supply an ordinary delivery's policy or
deduplication result. Disconnect preserves the inactive origin as
`qualification_revoked`, including on repeated disconnect; generic disconnected
pipelines have manual-run behavior that a revoked qualification must not inherit.
Ordinary rerun cannot copy its approval.

The durable attempt exists before the first GitHub check creation request. An
uncertain response is recovered by observing the exact head, check name, App
and external run identity, across a bounded complete result set. Missing,
ambiguous or incomplete evidence cannot authorize another POST or establish
success. A crash between intent and the first POST can therefore leave an
unresolved attempt; cancel it before authorizing a new request ID. This trades
automatic recovery of that narrow window for an honest effect boundary.

`TestQualificationAuthoritySurvivesRealRowsAndReplacementDriver` exercises the
actual DSL rows, create-only scope and database gates with a replacement driver;
its provider and execution substrate remain fixtures.
`TestQualificationBuiltinsKeepAuthorityAndReceiptsAcrossEngines` checks typed
builtin dispatch, permission refusal, optional argument defaults and the actual
engine-to-protobuf JSON receipt through two engines with separate database
pools. It does not traverse a transport interceptor or a live SDK connection.
The qualification unit
suite covers exact-request retries, current authority refusals, ordinary-run
isolation and uncertain provider receipts. The GitHub adapter tests cover
pagination, duplicate receipts and incomplete observations, while the app
capture tests retain source-owner and PR head/base checks. These tests do not
qualify a deployed integration or any consumer repository. Live runs and
equivalent coverage must be verified separately. Required-check changes, merge,
release publication and controller deployment remain separate decisions.

## A queue controller outage costs a step time (2026-10-30)

Kueue's webhooks on Jobs in `memql-pipelines` failed closed, so a restart of its one
controller answered every Job write there with HTTP 500 `failed calling webhook`: for
12.7 s after a pod delete, and 5.5 s past API readiness after a cluster restart. The
runner reads any 5xx on a create as a create that may have landed, which is the right
reading of a lost response, so a new step failed `pipeline_execution_uncertain` in under
a second and the same attempt stayed failed. A replica with no isolation proof had its
probe Job refused, and its step refused `pipeline_isolation_unenforced`. Running and
suspended steps came through. The first installation with a queue holds 13 stranded
creation claims since 17 October, up to three in one second. That is the shape this
leaves, but other failures can leave it too, and they were not attributed.

**`mjob.kb.io` and `vjob.kb.io` fail open** (`deploy/kueue/install/webhooks.yaml`). A
queued Job needs neither hook to be safe: the runner creates it with `suspend: true`
itself, so a Job a hook missed waits, and the controller makes its Workload and admits
it in order when it returns. Only the workbench's Role can create a Job in that
namespace, so nothing else can use the gap to start a labelled Job unsuspended. Every
other hook stays `Fail`: no step writes those kinds, and a queue or flavor written during
an outage would go unvalidated.

Teaching the runner to wait was the alternative, since admission runs before storage and
a 500 naming that webhook proves nothing was stored. About ten lines made new steps wait,
but it reads an API server's sentence, and a takeover claim, a heartbeat and the probe
are each Job writes that need the same. A second controller replica shortens a drain but
not a cluster restart.

**`imagePullPolicy: IfNotPresent`** (`deploy/kueue/install/controller.yaml`). A cluster
restart makes a new pod, and upstream's `Always` then needs the registry: with none
reachable the controller stayed in `ImagePullBackOff` and every new step was refused until
the network returned. With this it was ready in 12 s, registry blocked. The kustomization
pins the image by digest, so it is the same bytes.

What survives: a Job created during an outage is an ordinary suspended Job with its
Secret and claim, so a replica change adopts it as usual, and its execution timeout starts
at admission. Its run's ceiling keeps counting. If the controller never returns, the step
fails `pipeline_run_ceiling` at that ceiling; that is the stop condition.

`TestAControllerOutageCannotRefuseAStepsJob` and
`TestTheControllerRestartsWithoutItsRegistry` (`deploy/kueue/install`) hold the rendered
values in CI, and `TestResourceQueueCreatesSuspendedJobAndReservesSidecars` holds the half
that makes failing open safe. `TestNewStepsWaitThroughAControllerOutage` (opt-in) runs real
runners against the real controller on both kinds of replica: it failed
`pipeline_execution_uncertain` before this change and passes after it, with each step run
once.

Verified on a disposable k3d cluster at the pinned k3s and Kueue, with the operator applied
directly. Not verified: AKS, reconciliation through Argo CD, a takeover by another replica
during an outage, and a controller that accepts connections and never answers, which would
cost each Job write up to the webhook timeout. An installation gets this when it moves its
Kueue pin. Why a local cluster now wants this queue:
`docs/superpowers/specs/2026-10-30-local-kueue-queue-design.md`.

## A pipeline run says why it failed outside its steps (2026-10-27)

A pipeline's workflow can fail after every step passed. On 2026-10-27 the
independent review above reached no model (`every_door_shut`) on memql PRs
6312, 6313 and 6318. The driver's verdict carried that reason to the work
run's journal only, so the required check read *Failed* over a stage table of
*Passed* and the MemQL OS run page said nothing more. The cause was found by
opening the Nexus work run.

The driver now builds such a verdict with `failedOutsideSteps`
(`component/pipelinerun/driver.go`). It covers a workflow error, a required
step blocked or never reported, an empty plan for a run whose work already
began or that re-runs only what failed, and a resumed plan that diverged after
every step had finished. In the
same write as the conclusion, `conclude` stores the code and the masked
sentence on the run row (`failureCode`, `failureMessage`, read as
`Run.Failure`). The final check run, recovery's republish on any replica and
the run page all read the reason from that row; none depends on a drive's
memory. A verdict that only restates a failed step (*Failed at ...*, or a
diverged resume that failed its unfinished steps with its message) writes
nothing, because the step rows already carry it.

Two existing places were rejected. The refusal fields mean the run ended
before any step ran: `Run.Refusal` makes the check run a refusal report with no
stage table, and the OS run list phrases an unknown refusal code as "the
repository could not be read". Notes, by contract, change no outcome, and the
run page draws them as warnings with note copy. The maintenance policy's
`failureCode` input still reads only `refusalCode`, so an installed policy
sees what it saw before.

`pipelines.CheckOutput` titles the run *Failed: \<reason\>* only when no step
failed; a failed step keeps the title. The summary lists the reason under
**Run failure** after the stage table, before any failed steps, within 2,000
runes (200 in the title), with the escaping and 65,535-byte field limits that
step messages get. The run page shows *The run failed outside its steps.* with
the reason as the notice's detail, and in place of "This run had nothing to
run." when no stage exists.

`TestAWorkflowThatFailsAfterEveryStepPassedSaysWhy` and
`TestARepublishedCheckRunStillSaysWhyTheRunFailed`
(`component/pipelinerun/run_failure_test.go`) drive a merge-group run whose
workflow fails after every step passed, through the real work journal. The
second republishes the final check run from a replica that never drove it.
The `TestCheckOutputOfARunThatFailed*` goldens pin the check copy;
`TestTheDSLStoreOverRealRows` round-trips the fields through the DSL on a real
database; the run page tests in
`clients/os/test/deployables/pipelines/runPage.test.tsx` cover the notice. A
live cluster run and a check run accepted by GitHub itself are not verified
here.

## Failed-run diagnosis reads bounded log excerpts (2026-10-29)

A pipeline run that fails on its first attempt opens one owner-bound analysis
goal (`work.OpenAnalysisGoal`, key `pipeline-maintenance:<run id>`) running the
product recipe `znasDeliveryDiagnosis` (memql-znas). On production between
2026-10-26 and 2026-10-29 it never produced a diagnosis. Apart from the 18 runs
no model could serve (memql#6375), it refused 34 failures before any model saw
them: 19 had zero or several failed steps, 9 had no execution journal, 4 had a
step log over its 64 KB check, and 2 had a failed step with no log. Each refusal
was an `error(...)`. The failure path (`component/automations/failure_path.go`)
recognises none of those sentences, makes one `classifySymptom` call, and parks
the run on a Retry or Abandon question that no retry can change. 49 such
questions were open.

The evidence behind the change:
- `StepResult.LogCapped` says only that the live log-store copy hit its line
  cap. The Library archive is complete up to 64 MiB, so refusing a capped step
  as "truncated" was wrong.
- The archive is secret-masked when it is captured, on MemQL's own node for
  both cluster and fleet steps (`integrations/pipelinesteps/capture.go`). The
  check-run tail is cut from the same capture, so an excerpt of the archive is
  masked the way the tail is and needs no secret value.
- `libraryReadFile` refuses anything over 2 MiB.
- A body cannot call a builtin once per list item, so reading several logs
  needs a builtin that reads several files.

The engine adds `libraryReadFileExcerpts`
(`integrations/library/read_file_excerpts.go`, `excerpt.go`). It reads up to
eight of the caller's text files, each on `libraryReadFile`'s path
(`readableTextFile`), under one budget of at most 64 KiB and at least 1 KiB a
file, shared max-min fair in ascending stored size. Each excerpt keeps the first
lines, the earliest lines matching the caller's RE2 patterns with three lines
before and twelve after while the window budget lasts (`matchedLines` counts
them all), and the end of the file, with every omitted range marked. The budget
bounds the output, markers included. A line is held to 64 KiB, matched on its
first 4 KiB and kept to 2 KiB, and at most 64 MiB is read. A file the caller
cannot read is its own `unavailable` entry, and every entry answers with the
bare `fileId`. A database or gate failure fails the call, so the failure path
can retry it. The builtin masks nothing and grants nothing: `label` is only
echoed back.

Any signed-in caller can call the builtin with their own file and patterns, so
its cost is bounded natively, not by the recipe:
- patterns compile to at most 1,024 RE2 instructions together;
- every call has a two-minute scan deadline (`excerptScanTime`), and a file it
  stops is reported as not excerpted in time;
- the version gate covers the row reads only and is released before a file's
  bytes are opened. A version's bytes are never overwritten, so a scan does
  not hold a gate-pool connection.

What a failed read of a file's bytes means (`excerptBytesFailed`, added
2026-11-01). The recipe reads an `unavailable` entry as a log that is gone, and
when every log has one it ends with a no-repair result and no retry. Before this
change every open or read error was such an entry, logged nowhere, so a storage
blip ended a diagnosis for good. An entry must be a fact no attempt changes, and
only these are:
- a stored key `openFileBytes` refuses;
- a blob that is absent (`azureblob.IsBlobAbsent`): a retired log, the service's
  `BlobNotFound`, or a stored value naming no object;
- the scan's own deadline passing, judged by the scan's context and never by the
  error, because storage's own timeout says the same words and may well pass.

Every other open or read error fails the call in one fixed sentence, "document
storage may be temporarily unavailable", and is logged with the file id, as the
entries above are. `transient.unavailable` retries that sentence after 30 seconds
(`workSpineRecovery`) inside the run's budget of three, and past it a person is
asked. The tradeoff is that one log's blip costs the other logs' results, which
the next attempt reads again; nothing is written, so repeating it is safe.

Alternatives rejected:
- The storage error's own text as the call's error. The symptom table reads the
  words: a 500 matches no rule and would cost a classifier call, and a path or a
  request id can hold a "403" or a "404".
- `isBlobNotFound`'s text match to tell a missing blob. Its "404" matches the same
  paths and request ids, and a read wrongly called absent is never tried again.
  `IsBlobAbsent` reads the service's code.
- A missing container as absent. Nothing retires a container, so that is a storage
  incident someone can put right. A credential storage refuses takes the same path:
  it is no blip, but the budget bounds it, and a person hearing about it beats a
  result saying the log is gone.

Colour codes (added 2026-11-01). vitest 5.0.5 colours its output with no terminal
and no `CI` variable; it stops only for `NO_COLOR`, `TERM=dumb` or
`FORCE_TTY=false`, and neither the step's Job nor the toolchain image sets one. The
`os-checks` step's test command, run with only `PATH` and `HOME` set and its output
in a file, printed 44 escape sequences in 14 lines, and `node:22-bookworm-slim`
printed 100 in a 30-line failure. The capture keeps every byte. vitest's failure line opens
with a code, so the recipe's `^ *(FAIL|×|✗) ` missed it. CSI sequences are now
stripped before a line is matched and from every kept line, and a kept line is
measured without them. A file returned whole keeps its bytes, because `complete`
promises the file itself; its lines are still matched without colour.

A floor per file (added 2026-11-01). `maxBytes` must leave each file 1 KiB. Eight
files in 1 KiB gave shares of 128 bytes, and a share too small for its markers
comes back empty: windows may take three quarters of it, and the markers take up to
126 bytes. Measured empty up to 466 bytes on a capped file whose every line
matches, and at 133 on one not capped. Refusing such a call was chosen over
documenting the empty result, because an empty excerpt reads as an empty log and
the recipe drops it silently, no caller asks for so little (the recipe asks 48 KiB
for three), and the property test's range then covers every share the handler can
hand out.

The recipe reads the first three failed steps with logs, in `seq` order, as
48 KiB of excerpts. It lists every failed step and the run's own
`failureCode`/`failureMessage`, keeps the quote check, the independent review
and `repositoryChangeRequest`, and treats model answers as proposals only.
Every stop a retry cannot change returns `{repair: "none", reason}`: the run
succeeds, the answer validator skips goals a pipeline requested
(`integrations/work/validator.go`), and no classifier call or question
follows. The goal still waits for the owner to accept or close it.

Two stop conditions stay errors on purpose, because restoring the source or
run and retrying can change the outcome:
- a lost, inactive or mismatched source;
- a failed run that can no longer be read.

Rejected alternatives (design record
`docs/superpowers/specs/2026-10-29-failed-run-diagnosis-evidence-design.md`,
section 8):
- a pipeline-bound evidence builtin;
- the check-run tail persisted on step rows, which is only the last 40 lines;
- a one-file reader;
- a new terminal failure code;
- re-masking with re-resolved secrets.

Release order is a hard constraint. On 0.31.7 the recipe's
`use library.builtins.{ libraryReadFileExcerpts }` does not resolve and strict
boot refuses the whole bundle. So the recipe deploys only with an engine that
carries the builtin.

Tests:
- `TestExcerpt*` and `TestCompileExcerptPatternsRefusesBadInput`
  (`excerpt_test.go`) cover the algorithm. A seeded property test walks every
  excerpt back to its file line by line, over every share the handler can hand
  out and, on every other seed, a coloured file. `TestTheExcerptFloorLeavesRoomForItsMarkers`
  and `TestExcerptOfACappedFileAtTheFloorIsNotEmpty` hold the floor.
- `TestReadFileExcerpts*` cover malformed input refused before any read, the
  budget split (including a wrong stored size), and a foreign file reported
  without a fetch. `TestReadFileExcerptsFailsTheCallWhenStorageFails` holds the
  call's sentence to `work.ClassifyByRules`, `TerminalFailureCode` and `ActFor`.
- `TestIsBlobAbsentReadsTheServiceCodeNotTheText` (`integrations/azureblob`) drives
  `DownloadStreamURL` through the real SDK against each answer storage gives.
- `ReadFileExcerptsAcrossEngines` in `TestDocumentRevisionWorkflow` is the
  database-backed two-replica case, malformed input and a storage failure included.
- memql-znas's `check-delivery-policy.go` drives the recipe through
  `workflowhost.Run` and compiles every pattern.

Not verified here:
- a diagnosis on production, which also needs a model that answers;
- excerpt quality on real failing logs;
- Retry on a question the old recipe raised. It reruns the failed step under
  the installed recipe and keeps the old run's prefix.
- A storage failure retried on a live run. The tests stop at the rules table, and
  a retry through the recipe depends on its read carrying no `on error continue`,
  true of memql-znas on 2026-11-01.
- Colour codes in a stored log read directly. No session can read one from a vitest
  step: the evidence is the reproduction above, and the 40 failed-step tails on
  GitHub held none, but none of them came from such a step.

Known limitation: a log that fits its share reaches the recipe with its colour
codes, escaped in the evidence, so it still counts more toward the 65,536-character
backstop than its text does.

## A stopped attempt stops waiting for a Job POST that can no longer land (2026-10-30)

On 2026-10-29 memql-znas run `131819ff` was cancelled. All 12 of its steps were
terminal by 16:21:13Z, and more than 12 hours later it still read `in_progress`
with `driverHeartbeatAt` advancing. Every recovery pass claimed it, answered the
cancel, and stopped at `cancelRunner`: each workbench replica answered
`cancel_failed`, because `cleanupReceipt` refused the attempt of
`checks.package-config`. That attempt's Secret had `memql.io/job-creation:
creating`, stamped 16:21:13.300Z, over no Job, and the run's stop marker was
created in that same second. The cancel ended the creator's context with its POST
unanswered. The protocol leaves `creating` in place on purpose, because the POST
may have landed, and the refusal promised to wait until the claim was reconciled.

Nothing reconciles a claim. Only the creator holding it can release it, and that
creator has no answer to go on, or is gone. So the wait had no end, and every
driver rightly kept the run unfinished on an unconfirmed cancel. The orphan sweep
deferred to the same missing step: any stop marker kept a `creating` Secret, with
its clone token, for good. On 2026-10-30 production held 13 such Secrets, the
oldest created 2026-10-17, and two more runs were in the same loop: `735780c9`
(claim 2026-10-24) and `defdc70b` (2026-10-25). `735780c9`'s attempt was retired
2 seconds after its claim and its run stopped 54 minutes later, which fits a step
failing `pipeline_execution_uncertain` whose receipt could never be cleaned up:
the same refusal reached with no cancel. Its row was not read, so that is an
inference.

`latePostWindow` (five minutes, `integrations/pipelinesteps/retirement.go`) ends
the wait. Once an attempt's stop marker has stood that long with no Job,
`cleanupReceipt` deletes the Secret and confirms, and `reapSecret` may collect it.
The window runs from the marker's `creationTimestamp`, which the API server
stamps, because the marker is the fence: `checkRetirement` reads it last before
every POST, so a POST leaves within one API call of a read that found none. The
slowest POST the fence lets through lands 180 s after the stamp: 60 s for the
marker's write to commit (the API server's default `--request-timeout`), 30 s for
the read's answer (`k8sRequestTimeout`), then 30 s on the client and 60 s on the API
server for the POST. The other two minutes are margin. Nothing that can take time
may be added between that read and the POST, and the attempt's marker must stay
the last one read. An independent review caught the fence reading it first: a
creator could pass that read, sit in the run marker's retries (10 x 30 s + 9 x 2 s =
318 s) while the stop and the whole wait came and went, and POST after cleanup had
confirmed (`TestAStopThatLandsDuringTheFenceStopsThePost`).

What a replica change, a retry or a pause leaves:

- **The stop marker stays**, for its own retention. It refuses a later creation
  and a delayed envelope, so a spent claim is never replayed. The claim is never
  returned to `queued`; it goes with its Secret.
- **The decision reads the API server and this replica's clock**, so any replica
  can make it. The creator's memory is not consulted, and a replica's death changes
  nothing.
- **A refusal inside the window stores nothing new.** The driver's durable cancel
  request or receipt stands, and recovery asks again under `abortBackoff`. The
  backoff gives about eight minutes in all, which is derived and not measured.
- **A Job that lands inside the window** is deleted as any Job is. One that lands
  as cleanup deletes the Secret is caught by the absence check, which reads again.

Rejected alternatives:

- **Timing from the claim's stamp.** A creator can spend over ten minutes after
  stamping it, retrying the fence's reads against a hung API server (two reads,
  ten attempts, 30 s each), and still send. It bounds nothing.
- **Concluding at once and leaving the Secret to maintenance.** The run would claim
  to have stopped while a Job could still appear, which `cancel.go` promises never
  to do.
- **Waiting for the run's deadline**, as the sweep does for an attempt nobody
  stopped. A cancel would read as running for up to the 12-hour ceiling.
- **A namesake placeholder Job**, so that a late POST answers 409. It needs its own
  retention and a timer to delete it, so it adds an object without removing the
  time bound.
- **A new `pipelineCancel` version.** The answer comes from API state, so a mixed
  rollout is harmless: an old replica refuses, and the agent asks again.

`TestACancelThatInterruptsAJobPostConfirmsOnceThePostCanNoLongerLand` reproduces
the production state with a second replica answering, and
`TestCancelHopConfirmsOnceAnInterruptedPostCanNoLongerLand` takes it through the
real executor and forward handlers with the creating replica dead. The driver's
half is `TestCancellationFailureRemainsUnfinishedUntilAnotherDriverConfirms`
(`component/pipelinerun`). `TestAnOldClaimStillWaitsOutItsStopMarker`,
`TestAPostTheLastReadMissedIsCaughtByTheAbsenceCheck`,
`TestASecretWithNoCreationStateWaitsOutTheWindowToo`,
`TestAnUncertainStepsReceiptCleansUpOnceItsPostCanNoLongerLand`,
`TestAStopMarkerWithNoCreationTimeDoesNotEndTheWait` and the
`TestMaintenance...` tests in `retirement_test.go` hold the rest.
`TestRetirementAgainstLocalKubernetes` ran the spent claim against a real k3d API
server, with the marker's own timestamp and the guarded delete.

Not verified: the path on production, the 60 s on AKS (it is the documented
default), and what the POST at 16:21:13Z did, because that second's logs went with
the pods and the rows were not read.

Known limits. A process frozen between its read and its POST for longer than the
margin can still create a Job, and so can a replica whose clock runs ahead of the
API server's by more than the margin (`fresh` already assumes clocks far closer
than that). The Job finds no Secret, so it has no clone token and none of the step's
secrets. A step that declares a secret cannot start, and any other, on a repository
that clones anonymously, runs with no credentials. Its attempt's receipt is already
written, so its result changes nothing, and the deadline and TTL it was created with
collect it, a queued one once it is admitted. Separately, and from before this
change: `create` has no fence between its first read and `CreateSecret`, so a Secret
can reappear after a confirmed cleanup. The next fence finds the marker and removes
it, and a Run that dies in between leaves it for the sweep at its run's deadline.

## A step that ran out of memory says so (2026-10-29)

On 2026-10-29 the second attempt of the `cockpit/v0.21.0` release run failed
at `tests.go-tests#1` with exit 137 and no failure code. Only the kubelet's
termination reason tells an out-of-memory kill from a command that exited 137
itself, and it is written on the pod alone. `Classify` read it into
`Observation.Detail`, but `decision` copies only the status, exit code and
failure into the step's result, and the driver's sentence for an exit with no
failure is *The step's command exited with status 137.* By the time anyone
looked, the Job and its pod were deleted and no cluster event named the kill,
so whether the step ran out of memory could not be established.

`stepEnded` (`integrations/pipelinesteps/classify.go`) now fails a non-zero
exit the kubelet calls `OOMKilled` with `pipeline_step_memory_exceeded` and
keeps the exit code: 137 when the command itself was killed, the command's own
code when the kernel killed a process it started and the command exited
afterwards. The sentence names the memory limit the step container shows on
the pod -- its `memoryMiB`, or the LimitRange default the API server admitted
-- and names none when the pod shows none, never another container's. A zero
exit stays a pass. The failure takes the existing path: the observation
recorded on the Job (`memql.io/observation`), which an adopting replica
settles by; the step row's `errorCode` and `errorMessage`; the check run; and
the OS copy for the code.

Two alternatives were rejected. A field on `pl.StepResult` for the kubelet's
reason would have needed every reader -- the driver, the check run, the run
page -- to learn it, where a catalogued code already reaches all of them. A
note changes no outcome, and the step has failed. The code is
`ClassFailure`, like `pipeline_step_disk_exceeded`: the step's own doing, so
it earns no automatic retry; whether an intermittent out-of-memory kill should
is a separate decision.

The out-of-memory rows of `TestClassify`,
`TestClassifyNamesTheMemoryLimitOnlyWhenThePodSaysIt`,
`TestClassifyNeverRepeatsTheStepsOwnTerminationMessage` and
`TestRunnerSaysAStepRanOutOfMemory` (`integrations/pipelinesteps`) cover the
classification, the limit, the step's termination message never repeated, and
the result and recorded observation through the runner's fake API server.
`TestEveryPipelineCodeIsCatalogued` and
`clients/os/test/deployables/refusals.test.ts` hold the catalogue copies
together. Not verified: a live cluster's out-of-memory kill through this
path, and the kubelet's `OOMKilled` for a killed child process (an exit other
than 137), which is a constructed case. A fleet machine reports no such
reason, so a fleet step killed for memory still reads as its exit code.

## Waiting pipeline steps move forward as their run ages (2026-10-29)

A run's ceiling counts from its start, queue time included, and a strict queue
admits by class first and age second, so age only breaks ties within a class. A
step of a low class, or one created late in an old run, can wait out the whole
ceiling and fail `pipeline_run_ceiling` without having started. On 2026-10-29 the
daily and weekly scans of the first installation with a queue did that behind
twelve hours of check and release jobs, and pull-request runs started at 06:00
were still waiting at 15:00. That installation added a CronJob of its own the same
day (memql-znas #277, #278). This moves it into the engine's
`deploy/k8s/components/pipelines-capacity`.

Every five minutes a pass (`memql pipeline-deadline-priority`,
`integrations/pipelinesteps/deadline_priority.go`) lists the runner's Jobs and
relabels each one that is suspended, in the named queue and not past its deadline:
past half its run's ceiling to `memql-pipeline-aged` (350), in the last quarter to
`memql-pipeline-expiring` (400), and, when an owner named its run with
`--boost-run`, to `memql-pipeline-boosted` (375) at any age. Kueue re-prioritizes a
workload that has not reserved quota when that label changes, and strict order then
accumulates room for the oldest Job of the highest class. A pass records
`memql.io/priority-promoted-from`, `-at` and `-reason` on the Job and prints one
JSON line. No event may start at these classes, so finding one on a Job says how it
got there.

**It stays a CronJob, and becomes Go on the workbench image.** The installation's
copy was Python on a borrowed image, chosen because its cost guard already pulled
that image. In the engine that would have been the first Python in any deployed
manifest, a third-party pin with no updater (the base-image digest refresh reads
Dockerfiles, and `.github/dependabot.yml` says why a pin nothing moves is only quieter
about being insecure), tests that run only if a step names them, and the runner's
label and annotation names restated across a language boundary. A subcommand needs
none of that: `integrations/pipelinesteps` is already linked into all seven node
binaries, the overlay's `images:` entry for the workbench retargets the CronJob from
the same line, the tests are ordinary Go, and the names are the runner's own
constants. Moving it into the runner as a loop would need no image or grant either,
and was rejected for three reasons: a bug would cost the process supervising every
running step rather than one failed pass; it would merge a list-and-patch grant into
the runner's; and an owner naming a run to go first, which happened six times on the
first day, would roll the workbench under running steps rather than edit a CronJob's
arguments. The price of the subcommand is sequencing: a component ahead of its image
fails every pass, loudly, until the image catches up, so an installation moves both
pins in one change. An installation that releases through the native receiver must
also bind the new image slot (`batch/CronJob/memql/pipeline-deadline-priority`,
container `promote`) in its `installation.json`, or `verifyImagesAndDiff` refuses
its next release naming that slot.

**Windows follow each Job's own ceiling unless stated.** The installation's windows
were 180 and 360 minutes of a 720-minute ceiling. Carried over as defaults they
would put every waiting Job of an installation on the 120-minute default in the top
class at the first pass, which erases the event order the queue exists for. So the
runner writes `memql.io/run-ceiling-minutes` on a queued Job, and an unstated window
is that ceiling's quarter or half: the same proportions, and the same numbers at
720. Two other sources were rejected. A flag or variable on the CronJob would be a
third copy of `MEMQL_PIPELINES_RUN_MAX_MINUTES`, silently wrong when forgotten, and
wrong anyway for a step already waiting when the ceiling changes. A `StepRun` field
would change `creationDefinition`'s hash and make queued steps uncertain across a
rolling upgrade. The ceiling read is the workbench's, the deadline the agent's;
`components/pipelines-long-runs` sets both alike. A Job with no readable ceiling (one
from before this) still takes a boost and any stated window; what would need the
ceiling is not guessed, because the only thing a guess could do is promote too much,
and with nothing else due the Job is left alone and counted `no-ceiling`.

**Off, windows and boosts are declared configuration**, patches in the layer that
composes the component, because each is an operator's decision rather than a vendor
protocol (`docs/public/build/integration-boundary.md`). Off is the CronJob's own
`spec.suspend`, which leaves every promoted Job where it is. Windows and boosts are
arguments appended to the container: `--window-minutes`, `--aged-window-minutes`
(`0` turns that tier off) and `--boost-run`. A boost ranks below expiring so it can
never be what makes another run expire, and takes a 32-hex run id so a pasted pull
request number is refused rather than matching nothing. The classes are not settings:
the promise that a Job only moves up rests on knowing their order without reading
them, which the grant does not allow. The installation's copy forgot a class once no
run named it, so a Job left at boosted when its run came off the list was moved down
to aged on entering that window (`TestARunDroppedFromTheBoostListKeepsItsClass`).

**The queue is `StrictFIFO`, now as the component's own value.** The component
shipped `BestEffortFIFO`, which the first installation patched away after backfill
starved 40 GiB database steps behind a stream of 20 GiB checks, and a promoted Job
means nothing in a queue that admits around it. Only suspended Jobs are touched: every
patch is a compare-and-swap on the `resourceVersion` the Job was read suspended at, so
one admitted or heartbeaten since answers 409 and waits for the next pass
(`changed-since-list`), neither a failure nor a relabelled admitted Job. A Job past
its deadline is left for the runner to fail, the ceiling is never extended (a step's
deadline is pinned in its creation definition), and preemption stays `Never`.

**The grant and where it runs.** Its own ServiceAccount in the mesh namespace, and one
Role in `memql-pipelines`: `list` and `patch` on `batch/jobs`, with no `get`, no
Secrets, no Pods and no Workloads. It holds no Secret and no database pool. It runs
outside the step namespace because that namespace's network policy denies the API
server's cluster address and its Jobs count against the steps' quota, and it stays
off the build pool because that pool is tainted, with no pool name to be one
provider's value. A pass holds no state: a missed tick is the next pass, a repeated one
finds everything `already-promoted`, a class and its provenance live on the Job and so
survive any replica change, a retried step is a new Job that starts at its event class
and is promoted at the next pass, and passes keep relabelling under `stopPolicy: Hold`,
so the order is ready when admission resumes.

**It reaches the installations that compose the component, and the local cluster is
one of them since 2026-11-04.** When this section was written a local cluster had no
Kueue and no queue: its steps waited for a slot under `count/jobs.batch` before a Job
existed, so there was nothing for a pass to reorder. The owner decided on 2026-10-30
to give it the queue, with local's own sizing rather than production's reservations
and without widening the AppProject the cloud shares; the next section is that
decision.

Known limits. A step created late in an old run starts at its event's class and waits
up to five minutes for its first promotion. A pass cannot read a class's value, so an
event class above 350 would be relabelled down: `priorities.yaml` says to keep them
below. Promotion reorders one queue and cannot make room it does not have. A step that
can never fit blocks a strict queue from its head, and promotion can carry one there;
that blocking was seen with a Job that did not tolerate the flavor's taint, and the
runner's Jobs do, so the case that remains is a step larger than the queue's budget.

`integrations/pipelinesteps/deadline_priority_test.go` carries the 20 decision and pass
tests of the installation's copy, case for case, and adds the windows
(`TestWindowsFollowEachRunsOwnCeiling`), the compare-and-swap
(`TestAJobThatChangedSinceTheListIsLeftForTheNextPass`) and the contract with the Job
the runner builds (`TestAQueuedJobTheRunnerBuildsIsOneAPassCanPromote`).
`subcommand_pipeline_deadline_priority_test.go` covers the flags, the line and the exit
codes, and runs the component's own command line. `component_test.go` renders the
component over all three instance overlays and over the patches an installation writes
(`TestAnInstallationSetsThePromoterFromItsOverlay`), and takes over the copy's five
manifest tests. One half of those stays with an installation: that its own event
classes rank below the promoted ones, since the engine ships no event class.
`TestAChangeToThePromoterRunsItsTestsInGoTests` asks the real selector that `go-tests`
reaches all of this, its YAML included. `TestAPromotedJobIsAdmittedFirst`
(`deploy/kueue/install`, opt-in) runs a real pass against the pinned controller, and is
what to run before moving the Kueue pin.

Verified on a throwaway k3d cluster with the pinned Kueue: the rendered component, its
Role, a scheduled tick of the CronJob and admission in promoted order, running a
workbench binary built from this source over `memql-workbench:local`, against Jobs
written in the runner's shape. Not verified: AKS, an image from the release pipeline,
reconciliation through ArgoCD, a release through the native receiver, or a step created
by a real runner in a queue.

## A burst of pushes runs the newest commit (2026-11-05)

Design record `docs/superpowers/specs/2026-11-05-owner-pushes-main-design.md`, D4.
The owner pushes straight to the default branch, and every push opens a full run. A
run is claimed and started the moment it opens, and queueing happens per step inside
Kueue, so three pushes in ten minutes started three full runs at once and the newest
commit's verdict arrived last. `component/pipelinerun/push_lane.go` gives each
pipeline's pushes one runner at a time and drops the commits a newer push covers.

**Trigger and opt-in.** A push run joins the lane when it is a full push from a webhook
or the poll and its OWN saved policy snapshot's `supersession` phase answers yes for
`{event: push, mode: full, previousMode: full, trigger}`. The portable
`pipelineSupersessionPolicy` answers no, so nothing changes until an installation opts
in. Two alternatives were rejected. A new policy role is a contract change for one
boolean. An environment variable is a second source of truth outside the snapshot, and
would change a waiting run's treatment when a replica restarts. Reusing the role keeps
the answer in the snapshot every run already saves, so every replica, retry and
recovery reads the same answer, and a later policy change reaches only runs opened
after it.

**Hold, not refuse.** `claimInLane` (lease.go) holds an unstarted lane run while
another lane-shaped push run of the pipeline executes: in progress whatever its lease,
or queued under a lease renewed within `leaseStaleAfter`. Nothing is written, so the
run stays queued, its check reads *Queued*, and its ceiling, counted from `startedAt`,
does not begin. Holding is judged on shape, not opt-in, so a run opened before the
opt-in holds the lane until it ends. A started run and a run asked to stop are never
held: a takeover after a lost replica and a cancel never wait on the lane. Membership
is decided before the gate (`pushLaneMember`, a fresh `RunByID`), because evaluating a
snapshot is more than a gated section should do and membership rests on fields a run
never changes. A lane that cannot be read fails the claim and the run stays queued for
recovery, the stance operator admission takes.

**Supersede on proof only.** A new lane push supersedes each waiting lane run (queued,
no driver) of its pipeline whose commit `CompareAncestry` proves a PROPER ancestor of
the new commit, when `readDefaultHead` names the new commit as the head
(`coalescePush`, supersede.go). The head and the compares are read with no gate held.
`cancelIfWaiting` (cancel.go) then concludes each run under its own gate, only if a
fresh read still shows it waiting, with the same fenced write a cancel of an undriven
run makes (`concludeUndriven`). It takes the gate the claim takes, so of a claim and a
supersede exactly one wins. Recovery's lane pass (`reconcilePushLane`) supersedes
toward a push run at the head that nobody asked to stop, which is how an older
commit's run that opened after the head's is dropped. Stop conditions: no token, a
failed or empty head read, no run at the head, an unproven ancestry, a run claimed
meanwhile. Each supersedes nothing and is logged. The invariant: a run is superseded
only while no agent holds it and while a run exists that tests a superset of its
changes.

**Starting the next.** The replica that concludes a lane-shaped run starts the next
waiting run itself (`advancePushLane`): the one at the head, else the newest queued.
Recovery does the same within a minute when that replica is gone, and leaves unstarted
lane runs out of its ordinary pass, so a held run is neither claimed nor logged every
minute.

**Soft, deliberately.** Each claim takes only its own run's gate, so two waiting runs
claimed at the same instant on two replicas can both find the lane free and both
start. A pipeline-wide gate around every claim would close that window and put every
claim of a pipeline behind one advisory lock for a fresh read. What it would prevent
costs one runner, so the claim stays on the run's gate, the stance supersede.go takes
for pull requests.

**What survives a retry, a pause or a replica change.** Nothing about the lane lives in
memory: membership is the saved snapshot, waiting is the row, the head and the
ancestries are asked again every time. A replica that dies holding a lane run leaves a
run in progress, which holds the lane until recovery takes it over and finishes it, or
a claimed run that never started, whose lease goes stale and then holds nothing. That
holds for a pod that restarts under the same name too: the run it claimed and never
started holds the lane for up to `leaseStaleAfter` (120 seconds) before recovery
resumes it, where an ordinary run is resumed at the next pass. A
superseded run keeps its row, its check run concluded `cancelled` and
`cancelledBy: superseded by <run>`. A force-push back runs its commit again (R37, now
for the default branch's head too), and `previousRunFailed` passes it over so the next
pass does not read as *recovered*.

**Tests.** `push_lane_test.go`: membership
(`TestOnlyAPushTheInstallationOptedInJoinsTheLane`), the hold
(`TestAWaitingPushIsNotClaimedWhileAnotherExecutes`,
`TestAFreshClaimHoldsTheLaneAndAStaleOneDoesNot`,
`TestALaneThatCannotBeReadLeavesTheRunQueued`), the hop between replicas
(`TestAWaitingPushStartsWhenTheRunAheadOfItConcludes`), the portable default
(`TestWithoutTheOptInEveryPushStartsAtOnce`,
`TestWithoutTheOptInTheClaimDoesNotReadTheLane`), recovery (`TestRecovery*`) and the
race (`TestAClaimAndASupersedeOfOneRunNeverBothWin`). `supersede_test.go`: superseding
from a webhook and from the poll, late deliveries, unknown heads, unproven ancestries,
executing runs, R37 for pushes and the gate order. Also `cancel_test.go`
(`cancelIfWaiting`), `notify_test.go`, `gate_discipline_test.go`
(`TestThePushLaneKeepsTheGateDiscipline`), `store_db_test.go`
(`pipelineRunsUnfinishedForPipelineEvent` over real rows) and `push_lane_db_test.go`
(`TestThePushLaneOverRealRows`: the hold, the supersede and the fenced conclusion
through the engine and the production advisory gate).

**Not verified, and known limits.** No live cluster has run the lane: it has run
against the package's fakes, and its query, hold and supersede against a real
Postgres. Production's
installed supersession policy does not opt in; until the installation adds the push
case, none of this runs there. A head whose delivery never arrives covers nothing, so
the runs waiting below it run one at a time, newest first. A superseded commit's push
check is cancelled rather than passed, which release preparation (D6) must read as
untested.

## The local cluster runs production's pipeline queue (2026-11-04)

The owner wanted every installation to get the deadline promoter, the local k3d cluster
included, and a local cluster had no Kueue: its steps waited for a slot under
`count/jobs.batch: 2` before a Job existed, so only production ran the queue's admission
path and no installer exercised it. On 2026-10-30 the owner approved the design record
`docs/superpowers/specs/2026-10-30-local-kueue-queue-design.md` (memql#6387): production's
controller, queue, flavor, strict order and promoter, with local's own sizing. Its first
step (memql#6396) made Kueue's two Job webhooks fail open and its image start
`IfNotPresent`, so a controller restart costs a waiting step time instead of failing a new
one `pipeline_execution_uncertain`. This entry is the other three steps.

**The same manifests, with local values.** The local overlay composes
`deploy/k8s/components/pipelines-capacity` in the layer of its `images:` block, so the
promoter runs the workbench image `make dev` imports, and a release install's image
override retargets both from one line. `make up` registers `deploy/kueue/application.yaml`
as the third operator, after cert-manager and CloudNativePG (`install_operator_stack` in
`scripts/k3d/up.sh`), on the stack's one shared deadline and before the mesh Application,
because an overlay synced without Kueue's kinds is refused as unknown kinds.
`_register_operator_app` now takes the manifest's path, since that file must stay out of
`deploy/argocd/apps/`, which the cloud's app-of-apps renders. Rejected: leaving local as
it was, which keeps the queue untested outside production; and an opt-in flag or a second
overlay, because the parity rule refuses a second way to deploy and the weekly install
legs would not run it.

**The checkout decides, because the script and the checkout can be from different
releases.** `make up` runs a checkout's own `up.sh`, but the editor's installer runs its
bundled copy against the release it cloned (`--repo-root`), and no release before this
change has `deploy/argocd/local/project.yaml` or an overlay that needs Kueue. So
`checkout_has_local_queue` asks the checkout for that file: with it, `make up` applies
the local project and registers Kueue; without it, the shared project and no Kueue,
exactly what that release always got. Applying the missing file would have stopped every
installer install of an existing release, the new offline fallback included, and
registering Kueue there would have added an operator whose Job webhooks, before
memql#6396, fail every Job in `memql-pipelines` while its controller is down. Found by
the final review; `TestUpAppliesTheSharedProjectToACheckoutWithoutTheLocalQueue` and
`TestKueueIsRegisteredOnlyForACheckoutWithTheLocalQueue` run both paths. The reverse skew
remains: an extension built before this change, installing a release that contains it,
applies the shared project and registers no Kueue, so that sync is refused. Such an
extension already fails every release from v0.31.3 on (the image tag, below), so it gains
no install that worked; the release's own extension is the one to use.

**`pods` is the only bound, and the step requests stay as they were.** Production reserves
each step container's full memory and disk limit, so its budgets mean what they say.
Locally that would never admit the engine's 8 GiB steps at Docker's minimum size, and two
behaviours measured for the record make a binding budget worse than slow on a laptop: a
step over the budget waits at the head of the strict queue and holds everything behind it
until its run's ceiling, and a budget larger than the node admits a pod that then sits
Pending until its deadline. So the queue admits two pods at once, the number #6018's
cold-build warning set; its CPU, memory and disk budgets (64, 64Gi, 256Gi) are more than
two step pods can request; the operator ceiling equals them, so the admission policy
admits the queue as committed on every later apply and save (Argo CD can create the
queue before the policy on a first sync, so the render gate is what proves the two
agree); `stopPolicy` is `None`, because the component's `Hold`
left every step suspended; and the LimitRange keeps 250m, 512Mi and 1Gi requests under
2, 4Gi and 20Gi limits (`overlays/local/pipelines-queue-values.yaml`). That departs from
the component's request-equals-limit rule on purpose. The cost is that local never
exercises a refusal by memory or disk, which `deploy/kueue/install`'s opt-in tests still
can.

**The Job quota is 32, and the workbench rolls with the queue.** Suspended Jobs count
against `count/jobs.batch`, so once steps queue it stops meaning concurrency; 32 is two
overlapping runs at the driver's `parallel(16)`, and past it the runner's slot wait still
works. The trap is the upgrade. A workbench that has not restarted creates unlabelled
Jobs, which Kueue neither admits nor holds, and under 32 they would all start at once,
which is #6018 again. envFrom restarts nothing when the ConfigMap gains
`MEMQL_PIPELINES_QUEUE`, so a `replacements` entry copies the queue's name onto the
workbench's pod template (`memql.io/pipeline-queue`), and the sync that adds the queue
rolls the workbench, as the first installation does for its priority classes. On a
cluster scaled to two workbenches the roll replaces one pod at a time
(`maxSurge: 0`), so until the new pods are ready the old one can still create
unlabelled Jobs under the raised quota: a window of seconds, not closed.

**Permissions.** The shared AppProject refuses the component's eight cluster-scoped kinds,
and widening it would allow `ClusterRoleBinding` to every Application on the cloud, where
no overlay renders them. So `make up` applies `deploy/argocd/local/project.yaml` unless
told otherwise: the shared file plus exactly those kinds. Two render gates gained
exemptions shaped exactly to the component's grants, and lost when a rule, verb,
subject or aggregation is added: the ClusterRoleBinding through which the engine identity
reads the ceiling and gets and patches the queue, each by resource name, and the
promoter's list and patch of Jobs in the steps' namespace under its own ServiceAccount.
Because the AppProject cannot narrow a kind by name, a further gate holds the local
render's cluster-wide grants to exactly that ClusterRole and binding plus the recovery
bundle's two ClusterRoles and one binding, which its own component test holds rule by rule
(`TestTheLocalOverlaysClusterWideGrantsAreTheReviewedOnes`), and the project file to one
document, since `make up` applies all of it with the person's own credentials. The mesh Application ignores the
ClusterQueue's `stopPolicy`, its four budgets and its change annotation, which are the
fields the first installation delegates, so selfHeal does not undo a save from the Cluster
app. Pool selection, namespace selection, preemption and the ceiling stay reconciled.

**What survives what.** The queue's state is in the API server, as a Workload beside each
Job, so a waiting step survives a workbench restart and another replica adopts it as
before, and a promoted class stays on its Job. Argo CD writes local's budgets when it
creates the ClusterQueue and leaves them to the owner after, so a later change to the
committed numbers reaches a new cluster and not an existing one. A cluster brought up
before this change gets the operator and the AppProject at its next `make up`; until
then, if its Application follows a revision that composes the queue, that sync fails on
the unknown kinds and the mesh keeps running what it had. An installer upgrade re-runs
`k3d.up`, which registers the operator, and moves no data, so no upgrade barrier was added.
The record wanted step 3 landed before step 4, to narrow that window for clusters that
run `make up` between the two. They landed together because each push to `main` starts a
three-hour run and the owner asked for one push; the owner's own local cluster follows a
branch, not `main`, so the window does not reach it. Known limit: `make up` waits for
Deployments, not for the sync's result, so if the queue's objects were refused on the
first sync (a Kueue webhook not yet serving, say) it would still report the cluster ready
while every step waited suspended. The inline Application has no `retry`; not seen in
the runs below.

**The pin moved, and the image tag with it.** A `--commit` install, which the weekly
`repair` and `round-trip` legs run, pairs the checkout's manifests with
`DEFAULT_STACK_TAG`'s images, so the promoter would have run v0.30.0's workbench, which
has no such subcommand. The pin moved to v0.31.12, the first release with it, and
`installSession.test.ts` records that floor. That turned up a second defect: since
v0.31.3 the release images on GHCR are tagged with the git tag's `v`
(`memql-bff:v0.31.12`) and have no bare tag, because the installation's publication
targets name `v<version>`. The installer stripped the `v`, so every install of a release
since then, the picker's `Latest` included, asked for images that do not exist.
`imageTagFor` now keeps the `v` from `FIRST_GIT_TAGGED_IMAGE_RELEASE` (v0.31.3) on and
strips it before, and a repair replays its recorded tag through the same conversion, so an
install recorded as `0.31.12` by an older extension is repaired as `v0.31.12`, the same
release in the spelling it was published under. If a publisher returns to bare tags, that
boundary needs an upper end. The release tooling makes the same bare-tag assumption
(`integrations/release/ghcr.go`'s `Check`, `scripts/release/release-engine.sh`), so it
reports releases from v0.31.3 on as unbuilt; that is outside this change.

Tests: `TestTheLocalOverlayComposesThePipelineQueue`, `TestTheLocalQueueIsBoundByPodsAlone`,
`TestTheWorkbenchRollsWithItsQueue`, `TestThePromoterRunsTheLocalWorkbenchImage` and
`TestTheLocalAppProjectAllowsEveryClusterScopedKindTheOverlayRenders`
(`deploy/k8s/overlays/render_local_queue_test.go`); `TestPipelinesCeilingAndLimitsAreValues`,
`TestTheQueueGrantIsExemptOnlyWhileItNamesItsObjects` and
`TestThePromotersGrantIsExemptOnlyAsItShips` (`render_pipelines_test.go`); the component's
own tests, which render the local overlay as it ships; `TestTheLocalAppProjectIsTheSharedOnePlusTheQueueKinds`,
`TestUpAppliesTheLocalAppProjectByDefault` and
`TestTheMeshApplicationLeavesTheQueuesOwnerControlsAlone` (`scripts/k3d/up_local_queue_test.go`);
`TestKueueIsTheThirdOperatorOnTheSharedDeadline`, `TestOperatorApplicationPinsItsFirstApply`,
the two checkout tests above and `TestTheProjectFileMayHoldOneDocumentOnly` (`scripts/k3d`);
`TestTheLocalOverlaysClusterWideGrantsAreTheReviewedOnes`; and
`editors/vscode/test/imageTag.test.ts`, with the pin's floor and the repair's spelling in
`installSession.test.ts`.

Verified on 2026-11-04 on a throwaway k3d cluster (k3s v1.32.13, Argo CD v2.13.3,
Kueue v0.20.2, Apple silicon), driven by `up.sh`'s own functions against a pushed branch
of this change, with the installer's image override at the new pin
(`ghcr.io/znasllc-io/memql-*:v0.31.12`):

- `install_operator_stack` registered Kueue third, and all three operator Applications
  were Synced and Healthy. The mesh Application synced every object of the composed
  overlay, "successfully synced (all tasks run)": the local AppProject let the eight
  kinds through.
- The ClusterQueue came up Active with `stopPolicy: None`, two pods and the large
  budgets, beside a Job quota of 32 and the LimitRange's old requests. The workbench
  rolled with `memql.io/pipeline-queue`, on the v0.31.12 image.
- Of three step-shaped Jobs, two were admitted and the third waited with "insufficient
  unused quota for pods ... 1 more needed" until one finished. Each admitted pod
  reserved 250m, 512Mi and 1Gi. With the queue in place the ceiling policy refused a
  `pods` budget of 3, and after a hard refresh Argo CD kept a delegated save
  (`pods: 1`, `stopPolicy: Hold`).
- A promoter pass started from the CronJob ran on the v0.31.12 workbench image,
  `IfNotPresent`, on the serving node, and found nothing waiting, as did the scheduled
  passes. The first scheduled pass failed `DeadlineExceeded`: its pod spent 3m16s
  pulling that image, past the Job's 120-second deadline. `make up` imports the image
  instead, so only a fresh installer cluster's first tick meets this; the next pass is
  the recovery.
- `TestPipelinesSubstrate`'s real runner created step Jobs that the queue admitted
  within a second, in three runs. `database.psql`, with its sidecar, secret and
  artifact, succeeded in two of them and one shard in one; isolation, cleanup and
  cancellation passed every time. Every failure was a clone that timed out: GitHub's
  git endpoint served this machine at 16 to 25 KB/s, measured from the host too, while
  other downloads ran at 1 to 7 MB/s. So the test as a whole was not green, for a
  reason outside the queue.
- With the shared AppProject in place, as on a cluster not yet re-run through `make up`,
  Argo CD refused the whole sync ("one or more synchronization tasks are not valid")
  and applied nothing, the workbench's annotation included; with the local project
  back, the sync completed.

Not verified: a full `make up` or installer run with this change, because the owner's
local cluster was running and holds the host ports, so `create_cluster`,
`seed_secrets` and `wait_for_workloads` were not run and the mesh had no secrets; the
older-cluster case with Kueue absent rather than the project; a green
`TestPipelinesSubstrate` at local's requests; the upgrade of an existing cluster; the
Cluster app's capacity section locally; cold builds under the queue; the weekly
install legs on the new pin; and Linux or amd64.

## Release trains are removed (2026-11-05)

**Trigger.** On 2026-11-05 the owner decided that only they move `main`, by
pushing to it, with pull requests off on the repositories that matter, and that
releases and deploys are done by hand ([design record](../../superpowers/specs/2026-11-05-owner-pushes-main-design.md),
D1 and D2). A release train landed pull requests, or, from `main`, published it
once a day, and its automatic deploy merged the installation pin through a pull
request. With pull requests off and `main` restricted to the owner, none of
those paths can finish, and the owner asked for the trains to be deleted, not
deprecated.

**What went.** The train coordinator and its every-minute tick
(`tickPipelineTrains`, lease `pipelines-trains`), express departures, standing
approval ("Publish by itself", "Deploy by itself") and the automatic deploy
with **Deploy newest release** and **Resume**: the builtins
`pipelinesTrainTick`, `pipelinesTrainExpress`, `pipelinesTrainStatus`,
`pipelinesTrainStanding`, `pipelinesDeployRelease` and
`pipelinesDeploymentResume`, with their queries, mutations and shapes; the
concepts `v1:pipelines:train`, `v1:pipelines:standing` and
`v1:pipelines:pipelineDeployment`; `v1:pipelines:run.onlyStages`; the GitHub
calls only a train made (`githubapp/train.go`); the packages train token and
owner login; the exact-commit ArgoCD sync (`integrations/argocd/sync.go`); the
release integration's train and deploy adapters; the MemQL OS Releases panel;
the `MEMQL_PIPELINES_TRAINS` setting; and `merge-as-owner.sh`'s `--emergency`
gate, which existed only because trains carried `main`.

**What stayed.** Releases by hand on Pipelines > Releases (prepare, approve,
publish, seal, catalog), ordinary pipeline runs, and installation proposals on
Cluster > Updates, including `proposeOverlay` and
`MEMQL_RELEASE_INSTALLATION_OVERLAY`, which back them.

**Stored rows.** No production row is purged. The three concepts are retired in
the concept-field ledger with waivers: nothing registers or writes them any
more, so their rows are inert history. `v1:pipelines:run.onlyStages` is retired
with a waiver too. A run row still carrying it would refuse its next write once
the field is no longer declared, but its only writer was the automatic deploy's
verification run, and production never ran an automatic deploy: on 2026-11-05 it
held no `v1:pipelines:pipelineDeployment` row and none of its newest 50 runs
carried the key.

0.31.15 shipped a repairing migration instead,
`20261105043000_pipelines_run_only_stages_retired`, and 0.31.16 withdrew it
before production ran it. Its one `UPDATE` tests `payload ? 'onlyStages'`, which
reads every stored run version; a run rewrites itself on each 30 s lease renewal
at about 76 KB a version, so production held an estimated 150,000 to 250,000 of
them. The migration pool keeps pgdriver's 10 s read deadline, and a statement cut
off there keeps the runner's lock (memql#5604), the stranding
`database-reliability.md` in the installation repository records for 2026-10-30;
every retry would have scanned again and stranded it again. A database that ran
0.31.15 keeps the migration in its ledger; nothing reads that row, and the waiver
holds there as everywhere. A retirement on a concept with a long history that
does need repair is a batched Go migration, as
`20260921000000_module_readiness_history_collapse.go` is.

**The head branch stays on the step wire.** `StepRequest.HeadBranch` and
`StepRun.HeadBranch` selected the train admission class; they now decide
nothing and are recorded for diagnosis. The workbench binds the whole `StepRun`
into a Job's creation definition, so dropping the field would change every
queued attempt's fingerprint and need a new `PipelineStepAction`, with a window
of refused steps, for no change in behaviour. A shared isolation proof again
asks the one live cloud decision before each probe POST: with no train class
there is no per-waiter allowance to weigh.

**Admission ordering.** `allowTrainRuns` left the run-admission file, and the
decoder still refuses unknown fields, so a decision that keeps writing it fails
closed and holds every new run and every new cloud Job (the "retired train
allowance" cases of `TestSplitAdmissionKeepsCostAndOperatorHoldsSeparate`).
Production's cost guard stops writing the field, and that change is deployed,
before an engine without trains. Rejected: ignoring the field, which would let
a guard written for trains believe it still admits something.

**Regression tests.** `TestSplitAdmissionKeepsCostAndOperatorHoldsSeparate`,
`TestCloudAdmissionRechecksIsolationProbeAllocation`,
`TestEveryPipelinesBuiltinResolvesToACapability` (35 builtins),
`TestStrictAutomationBoot_EmbeddedTreeIsClean` (195 automations),
`TestConceptFieldSnapshotIsNotStale` and
`TestRetiredConceptFieldsAreMigratedSafely`.

**Not verified here.** The migration against production's rows, and an engine
without trains reading production's admission file after the guard change.

## A failed release re-runs only what failed (2026-10-28)

On 2026-10-28 the owner lost engine versions 0.31.4 to 0.31.7 to one-step
release failures. The last was an editor lane whose Chromium download stalled
on one fleet Mac. A failed release could not be recovered: the saved release
refused any run but the one it recorded ("native release observation changed
its execution identity"), and `releasePrepareCandidateWorkflow` refused the
`pipeline_passed_earlier` receipts a failed-only re-run carries. Each failure
therefore cost a version bump, a pull request check and a full release run of
about three hours. Design record:
`docs/superpowers/specs/2026-10-28-release-failed-only-rerun-design.md`; the
connected workflow is in
[release-cutting.md](../../public/operate/release-cutting.md#recover-a-failed-build).

- **Trigger.** The owner re-runs a failed release attempt, usually its failed
  steps only, from the run page.
- **Planning** (`carryPassed`, `releaseChainFresh` in
  `component/pipelinerun/driver.go`). A release re-run never carries a step
  whose earlier result named artifacts, because a candidate pins artifacts only
  from the run it names. It carries nothing once the release's first attempt was
  opened more than 24 hours before the re-run (`releaseCarryWindow`, the
  evidence-reuse window). A read that does not answer stops the drive; a chain
  that cannot be followed carries nothing.
- **Attempt chain** (`releaseAttemptChain` in
  `component/pipelinerun/release_build.go`). Each observation reports the
  earlier attempts of the release run key, newest first, through `rerunOf`
  alone. A missing link, a different run key, an attempt that does not decrease
  or more than 50 attempts leaves the chain empty. Observation keeps working;
  nothing can adopt the attempt.
- **Adoption** (`adoptableBuildRun`, `integrations/release/build_adopt.go`). The
  saved release replaces its recorded run only with a descendant of a recorded
  attempt that completed without success, before any candidate or publication.
  The journal's SQL fence (`build_ledger.go`) admits exactly that change, so a
  replica holding an older view cannot write an earlier run back. A release
  blocked by a failed build keeps the `observe` action, which the OS release
  journey runs on every read; every other block keeps none.
- **Proof** (`carriedFrom`, `integrations/release/candidate_carried.go`).
  Coverage proves each carried step: the carrying run is a full release re-run,
  its chain stays inside the release and reaches attempt 1 within 24 hours, and
  the nearest earlier attempt that did not carry the step executed it as an
  artifact-free successful command (`pl.InspectCarriedReleaseReceipt`) with the
  same definition digest and packages. The recipe accepts
  `pipeline_passed_earlier` only together with that proof; anything unproven
  refuses the candidate, naming the step. Coverage repeats this on every read, so a live
  candidate holds these rows past retention
  ([why, and how](#a-release-reuses-the-run-that-tested-its-tree-2026-10-29)).

Rejected: a candidate whose evidence spans attempts (attempt 1's complete
evidence includes its failed step, its artifacts would be pinned from a failed
run, and the candidate format would change), and adopting only full re-runs
(saves the version bump and pull request check but not the long run; the design
adopts full re-runs too, which carry nothing). Reuse across events stayed off for
releases here (#6344), because a receipt from a push, pull request or merge-group
run has no chain inside the release. It came later with a proof of its own: see
[A release reuses the run that tested its tree](#a-release-reuses-the-run-that-tested-its-tree-2026-10-29).

Compatibility: `RerunOf` and `Chain` are omitted when empty, so a run without
re-run facts encodes exactly as before. Journals written earlier keep their
selection digest, and an older engine still decodes every journal that never
adopted a re-run; one that did is unreadable to it after a rollback
(`TestReleaseBuildRunEncodingKeepsEarlierJournals`). The runner's carry rule is
a subset of what the proof accepts: a step that declares `artifacts` or an
image build, or whose earlier receipt named an intent or a file, always runs
again, and the runner stops at the proof's 50-attempt bound.

Invariants: a successful or running recorded attempt is never replaced; a
prepared, approved or published candidate is never re-pointed; every artifact
in a candidate comes from the run it names; a carried step is accepted only
with a native proof tied by digest to a step that executed within the same
release run key. What survives a retry or a replica change: the chain is read
natively on every observation, adoption is recorded in the journal under its
fence, and the proof is recomputed from journal rows at candidate preparation.

Tests: `TestCarriedReleaseReceipt*` and
`TestReleaseBuildRunEncodingKeepsEarlierJournals` (`component/pipelines`);
`TestReleaseAttemptChain*`, `TestCarryPassedReleaseRerunsArtifactProducers`,
`TestCarryPassedReleaseRerunsDeclaredProducers`,
`TestReleaseChainFreshStopsAtTheAttemptBound` and
`TestReleaseRerunCarriesNothingPastTheWindow` (`component/pipelinerun`);
`TestAdoptableBuildRun`, `TestReleaseBuildAdoptsAFailedOnlyRerunOfItsRun`
(including a refused stale write-back), `TestCarriedChain*`,
`TestCarriedReceipt*` and the proven-carry case of
`TestCandidateWorkflowChoosesAllowedPlannedSkips` (`integrations/release`, the
last ones db-gated). Not verified here: a live release re-run on a cluster.
This change helps only after it ships in an engine release; the release that
carries it is still prepared under the previous rules.

## A release reuses the run that tested its tree (2026-10-29)

The 0.31.9 release run took 2h14m on production and its stages' own time added up
to under an hour; the rest was queueing on the single build node, repeating what
its pull request had just run. The owner decided on 2026-10-29 to let release runs
reuse the pull request's results on the same tree, keeping the release-only build
steps. #6344 had forbidden exactly this, because a release that reused a receipt
candidate preparation then refused could never be prepared, which lost 0.31.4 and
0.31.5. Design record:
`docs/superpowers/specs/2026-10-29-release-same-tree-reuse-design.md`; the connected
workflow is in
[release-cutting.md](../../public/operate/release-cutting.md#what-a-release-reuses).

- **Trigger.** A release's first attempt opening its work (`reuseSameTree`,
  `component/pipelinerun/evidence.go`). A re-run never asks: a whole re-run is
  someone asking for the checks to run, and a failed-only one carries inside its
  chain.
- **Identity** (`readTreeHash`, `component/pipelinerun/tree.go`). The driver reads
  the commit's tree from GitHub before the plan, for every run, and writes it to the
  run row, which is how a release finds sources (`pipelineRunsForPipelineTree`), and
  to the work input, where the proof reads it. A read that fails costs the run its
  reuse and nothing else: it neither offers nor takes it, and a release executes every
  step. Failing a pull request's checks over an optional read would be the worse
  failure. The input's tree stays out of a receipt's digest, so a rollback refuses no
  candidate that reused nothing. The digest still commits to the tree through the
  step's `treeFingerprint`.
- **Same check** (`treeFingerprintOf`, `definition.go`). The verification
  fingerprint with the tree in the commit's place and without `dependsOn`, which
  differs between a pull request plan and a release plan on one tree and never
  reaches the command. A verification step no longer receives `MEMQL_SHA`, so the
  commit is not an input. `checkoutHistory` disqualifies a step: it has inputs
  beyond the tree. Only `verification: true` steps get one.
- **Scope.** Twenty-seven of the release plan's steps today
  (`TestEngineVerificationStepsCompileTheSameForAPullRequestAndARelease`). Everything
  that declares artifacts or an image runs, whatever it reports too
  (`releaseProducer`). Rejected: reusing any artifact-free step by normalizing its
  environment, because a step that receives `MEMQL_EVENT` may branch on it, as the
  vulnerability scans do. So `go-checks` (reads `MEMQL_BASE_SHA`), `fuzz`,
  `utcp-conformance` and the two Cockpit lanes keep running.
- **Where the pass ran (the owner's decision, 2026-11-06).** A verification step
  may be `pool`. A pass one of the owner's machines produced counts for every
  reuse but a release's: `pipelines.InspectReusedReleaseReceipt`, which both the
  runner (`reuseGroup`) and the candidate proof (`ProveReusedStep`) call, refuses a
  receipt whose passing attempt (the last one the step's binding records) ran
  anywhere but the cluster, so the two halves cannot disagree. A row that records
  no attempt is admitted: every attempt is recorded since 0.31.12, and before this
  decision verification ran on the cluster only, so a candidate assembled earlier
  stays provable. Where the pass ran is no part of the receipt's digest
  (`TestWhereAPassRanIsNoPartOfItsDigest`).
- **Vulnerability scans run in every release.** They declare artifacts, they branch
  on the event (#6381), and they are not a function of the tree. A freshness bound
  was defensible, and rejected because the release would ship a report older than
  itself.
- **The policy decides after the native rules.** `pipelineEvidenceReuse` is asked
  about each source with its existing arguments, and the engine default stays
  `false`. Mode is the policy's to weigh rather than a native gate: a pull request
  runs `affected`, and the fingerprint binds what the step executed.
- **Slices** (`reuseGroup`, `adoptReleaseSlices`). A shard's slice follows the timing
  table, which every successful full run moves, so exact slices would almost never
  match. A step is judged with all its shards: when the source's rows hold exactly
  the packages the plan selected, the release takes the source's split, and either
  every shard is covered or none is. A failed-only re-run takes its attempt's split
  the same way, or a moved table would run every shard again.
- **The runner may not plan what the proof refuses.** This is the invariant. Both
  halves call `pipelines.SameTreeProblem` and
  `pipelines.InspectReusedReleaseReceipt` over the same rows. The runner judges age
  at the later of now and the run's start and the proof at the start, so the first
  implies the second (`TestSameTreeWindowOfTheRunnerImpliesTheProofs`).
  `TestAReleaseReusesItsTreeOverRealRows` runs the whole proof over rows the real
  driver wrote.
- **Proof and record** (`pipelines.ProveReusedStep`). It lives in `component/pipelines`
  because `integrations/release` is another module and cannot run the driver: both
  halves can call it there. Coverage re-derives the source on every read, and the
  candidate's `reusedFrom` must equal it, so client JSON cannot assert it. Absent, the
  field leaves the candidate's bytes and identity alone. The proof does not ask GitHub
  again: each driver read its tree from the commit object, and the journal is already
  the trust root for whether a test passed. One pass of coverage reads each row once
  (`forOnePass`), because a publication repeats it for every artifact.
- **Retention** (`retentionHeldBackSQL`, `integrations/work/operational_retention.go`).
  A live candidate holds the runs it reused from, the way an artifact holds its
  producer. A release's own rows stay while its artifacts are pinned, and a pull
  request has none, so without the hold a release would become unprovable a month
  after it was cut and its next overlay would be refused. Rejected: accepting the
  sealed record once the rows are gone, which would stop proving exactly when nothing
  else could notice. The hold is an uncorrelated `NOT IN`, read once per statement. An
  `EXISTS` per row detoasted every live manifest once per version, and an index does
  not help because the heap is a few pages; measured at 13 s against an 8 s statement
  timeout, which would stall retention for good
  (`TestRetentionHoldReadsTheCandidatesOncePerStatement`). A retired candidate holds
  nothing, and neither does an archived one, whose own rows leave on their usual
  window.
- **A candidate also holds its release's attempts** (the same function). A candidate
  from a failed-only re-run names one attempt, and coverage reads every earlier one on
  every read: `carriedChain` walks to attempt 1, and `passedEarlier` to the attempt that
  ran the step. Only the named attempt has a pinned artifact, so the others left on their
  window and the candidate's next overlay was refused. That dates from #6369, and
  `TestACandidateFromAFailedOnlyRerunStaysProvablePastRetention` reproduced it before the
  fix. The hold keeps every `release` run at the repository and commit of a component
  the candidate names, which is what every link must share (`sameRelease`) and what
  `pipelines.RunKey` is built from. The proof's rules did not change: with the rows gone
  it refuses as before. Rejected:
  - Listing the attempts in the manifest. It changes a new candidate's identity, cannot
    help a saved one, makes an older engine refuse it, and is one more claim coverage
    would have to prove.
  - Holding by the attempts' shared `workGoalId`. It must read the journal to learn the
    goal, so it ends with the named attempt's row. It misses an attempt refused before it
    opened work, which names no goal while the chain still reads its row. And it splits if
    a pipeline is renamed between attempts, because the goal id derives from the name.

  Cost, on a seeded hypertable of 30,000 versions in 8 chunks with 150 live candidates of
  43 KB and every row a release's, the worst case: the manifests are read once per
  statement, in about 4 ms. A page read goes from p50 30-34 ms to 34-38 ms and a guarded
  delete from 19-21 ms to 24-26 ms. The goal hold took 45 ms and 33 ms, since it reads the
  journal too. It over-reaches only to another pipeline's release of the same commit.

  Saved candidates need nothing, because every manifest already names both fields: they
  are held from the next pass. Rows that already left stay gone, and that candidate is
  refused as before. Failed-only release re-runs first shipped in 0.31.9 (#6369, merged
  2026-10-29), so at the 30-day default no candidate can lose its rows before 2026-11-28.
  A rollback refuses nothing: an older engine just stops holding.
- **A candidate also holds every run it names** (the same function). Coverage reads each
  run in `evidence[].workRunId` whole on every read (`completeRun`), verification reads its
  receipts, and an overlay asks both. The assembly format lets such a run be something other
  than a release: a component's runs must share its repository and commit, and "can cover
  different platforms or check suites". Nothing kept one with no artifact, so past the window
  an overlay was refused: `verify`, which it asks first, could not read the check, and
  coverage says "release run is unavailable".
  `TestACheckSuiteACandidateNamesStaysProvablePastRetention` reproduced this before the fix. The
  hold keeps the run and its `v1:pipelines:run` row by that name, inside the `NOT IN` that
  already read the reused sources, so the manifests are read no more often. A named run that
  is not a release has nothing else to read: `carriedChain` and `ProveReusedStep` each refuse
  a run that is not a full release. The proof's rules did not change. Rejected:
  - Dropping the `event` test from the attempts' hold. It is less SQL and 1 to 5 ms cheaper
    per statement, and it would keep every named run, since `verify` requires one to be at
    its component's repository and commit. But it also keeps every other run at that commit,
    which coverage never reads: a push of it, a pull request on it, its scheduled scans, all
    with their steps, for as long as the candidate is live, and only archiving or retiring
    ends that.
  - `CROSS JOIN LATERAL (VALUES ...)` for the two names, which is the plainer SQL. The planner
    memoizes the scan on each entry, which never hits (0 of 120,000) and fills `hash_mem`. At
    1,000 candidates a page read took 240 ms against this form's 98 ms.
  - `jsonb_path_query` over the manifest, with no `jsonb_typeof` test. The planner expects
    1,000 rows a candidate and stops hashing the list somewhere between 150 candidates, where
    it was hashed, and 1,000, where a page read took over 10 s. Unhashed, the list is still
    read once, so the loop count could not show it;
    `TestRetentionHoldReadsTheCandidatesOncePerStatement` now fails on an unhashed list too.
    The shipped form stays hashed because `jsonb_typeof(...)='array'` has the default 0.5%
    selectivity, which puts the limit past 250,000 candidates at a `work_mem` of 8 MB.

  Cost, on a seeded hypertable of 60,000 versions in 9 chunks with every row a release's,
  page read then guarded delete, p50, before and after. At 150 candidates of 120 entries
  (66 KB of JSON, 29 KB stored): 30.5 and 25.8 ms, then 34.0 and 29.7 ms. With no row a
  release's it adds about the same. At 1,000 such candidates: 71 and 68 ms, then 98 and 94 ms. At
  150 candidates of 1,024 entries, the most a manifest may hold: 113 and 103 ms, then 149 and
  145 ms. Every statement stays far inside the 8 s timeout.

  Saved candidates need nothing, because every manifest has always named its runs: they are
  held from the next pass. Rows that already left stay gone, and that candidate is refused as
  before. A rollback refuses nothing.
- **What survives a retry, pause or replica change.** The tree, the fingerprint and
  the evidence run are all on rows. `resume` and `reopenFromRows` restore them from
  the row before a step's call is declared again, because the run's definition
  fingerprint covers every call and a call that changed would refuse the candidate
  (`TestATakeoverKeepsWhatReuseDeclared`). A failed-only re-run carries a reused step
  like any pass. The walk stops at the attempt that reused it, whether or not that
  row settled as reused, since a failed stage may have blocked it first.

Stop conditions: anything unproven runs the step. A read that does not answer stops
the drive and recovery tries again, as `carryFromOriginal` does. If a candidate is
refused anyway, the release is stuck, because a successful recorded attempt is never
replaced (`adoptableBuildRun`): the installed policy can stop reuse for releases, and
the next version then executes everything.

Invariants: every artifact in a candidate comes from the run it names; a reused step
names none; a tree is compared only when both sides read it; only a directly executed
receipt counts; a source older than 24 hours at the attempt's start counts for
nothing; every other event still compares commits; every row coverage reads, for a named
run and for a carried or reused proof, stays while the candidate is neither retired nor
archived.

Tests: `TestSameTree*`, `TestReusedReleaseReceipt*`, `TestProveReusedStep*`,
`TestReceiptDigest*`, `TestAReceiptsDigest*`, `TestReleaseCandidate*Reused*`
(`component/pipelines`); `TestReleaseReuses*`,
`TestReleaseExecutesEveryStepWithoutAProvenSource`, `TestReleaseDoesNot*`,
`TestAFailedOnlyRelease*`, `TestATakeoverKeepsWhatReuseDeclared`, `TestTreeFingerprint*`
and the db-gated `TestAReleaseReusesItsTreeOverRealRows` (`component/pipelinerun`);
`TestReusedReceipt*`, `TestCandidateRecordOfAReuseIsWhatTheJournalProves`,
`TestACarriedReuseProvesAgainstItsSource` and `TestCandidateAssemblyRecordsAReusedReceipt`
(`integrations/release`, db-gated); `TestRetentionKeepsARunALiveCandidateReusedFrom`,
`TestRetentionKeepsEveryRunALiveCandidateNames`,
`TestRetentionKeepsTheAttemptsOfALiveCandidatesRelease` and
`TestRetentionHoldReadsTheCandidatesOncePerStatement` (`integrations/work`, db-gated).
`TestACandidateFromAFailedOnlyRerunStaysProvablePastRetention`,
`TestACheckSuiteACandidateNamesStaysProvablePastRetention` and
`TestACarriedReuseStaysProvablePastRetention` (`integrations/release`, db-gated) run the
real nightly pass and then the real proof, on a scratch database with the real schema.
`TestAReleaseReusesItsTreeOverRealRows` also holds that the real driver writes the fields
the attempts' hold reads.

Not verified: a live release on a cluster, or the time it saves. No test runs
`coverage` itself over rows the real driver wrote: `integrations/release` cannot run
the driver, so its tests use hand-written journal rows. The driver test runs
`ProveReusedStep` and what `completeRun` checks over real rows, which leaves the wiring
in `coverage` and assembly tested only over the hand-written ones. The holds on attempts and
on named runs have not run on a production journal; their cost above is from a seeded one.
Known limits:

- a pull request whose steps passed across a failed-only re-run offers only what its
  last attempt executed;
- an engine upgrade between a source and its release runs everything;
- a candidate whose earlier attempts or named runs left before its installation ran the
  holds stays refused, since no hold brings rows back;
- a retention window shorter than the time between a source and its candidate retires
  the source first, and preparation refuses it;
- rolling back to an engine from before tree hashes refuses a candidate with
  `reusedFrom`, and leaves a run row holding a `treeHash` unwritable, so a run in
  flight stops being driven;
- a reused step's log stays on its source, under that run's shorter retention.

The memql-znas `evidenceReuse` policy admits `push` and `merge_group` sources for a
release today and not `pull_request`, so reuse from a push turns on with the engine
upgrade, and a pull request's results are reused only once that policy admits them.
This change helps only after it ships in an engine release.

## A release takes the newest commit whose run passed (2026-11-05)

**Trigger.** The owner pushes to `main` directly, and `main`'s required check,
`MemQL / memql / push`, is reported only by a push run, which takes two to three
hours. `releasePrepareBuild` released the tip of `main` and refused while the
tip's run was going, so `main` had to sit still for a release
([design record](../../superpowers/specs/2026-11-05-owner-pushes-main-design.md), D6).
The connected workflow is in
[release-cutting.md](../../public/operate/release-cutting.md#which-commit-a-release-takes).

**Chosen path.** When a release request names no commit, which only preparation's
first read does, `inspectReleaseBuild` (`component/pipelinerun/release_build.go`)
asks `WalkReleaseSource` (`component/identity/githubapp/release_source.go`) for
the newest commit worth proving, then proves that commit with the unchanged
`ObserveReleaseSource`. The walk reads the head and its rules once, then
first-parent history from the head (a 100-commit history read, read again from
any first parent it misses), and examines at most `releaseSourceLookBack` (20)
commits, listing each one's latest runs per required check name. It takes the
first commit the proof's own verdict accepts (`releaseCheckVerdict`, shared, so
the two cannot disagree), and records every newer one as `pending`, `failed`,
`cancelled` or `missing` (`releaseCheckState`: a commit that can no longer pass
outranks one that may still). A request bound to a commit never walks, so every
later gate re-proves the commit the saved release chose.

- **Evidence used.** GitHub's branch head, applied rules and classic protection,
  first-parent history and latest check runs. Nothing is written.
- **A merge with no required check at all** is the one commit not passed over: it
  is offered to the proof, whose merged pull request fallback alone can judge it.
- **What is recorded.** `pl.ReleaseBuildSource.Walk` (head, bound, newer commits)
  inside the release's immutable selection, so the digest covers it. Preparation
  keeps the first, unbound inspection's record and copies it onto the bound
  inspection's source (`prepareBuild`); `selectionWalk` validates it on every
  read. A walk that passed nothing over records nothing (`Walk` is `omitempty`),
  so a release of a green head encodes exactly as before.
- **What survives a retry or a replica change.** Only a saved selection. A
  refusal saves nothing and the next **Check source** walks afresh. Preparing
  again while nothing newer has passed takes the same commit and finds the same
  intent (`buildRequestID` does not cover the walk), so it keeps the first record
  even when `main` has moved; a newer commit that passed is a new release.

**Alternatives rejected.** Stopping at the first commit that is not green: the
inner commits of a multi-commit push and superseded heads never pass, so a
release would stop at nearly every push. Walking every parent (`git log`
order): it would take a merged branch's commits, which were never `main`.
Walking on past a pick the proof refuses: the walk read it as green and the
proof found otherwise, so an older pick would hide why. A history read only as
long as the look back: a merge of a longer branch would end the walk at the
merge.

**Fallback and stop conditions.** Nothing green within the bound is the typed
`pl.ReleaseSourceUntestedError`, which preparation answers as the refusal
`release_source_untested` with its counts ("2 running, 1 failed, 17 untested").
Evidence the walk cannot read stops it with an error and picks nothing: a
truncated or changing listing, a run not bound to its commit and an App, the
required name reported by another App, two latest runs for one requirement, or a
history answer that does not start where it asked. A walk whose record does not
describe its choice (another repository, branch or bound; a pick it passed over)
is refused before any proof. The walk runs inside preparation's two-minute
budget, at about one GitHub call per commit examined plus three.

**Invariants.** A release is only ever of a commit `ObserveReleaseSource`
proved. The recorded newer commits never include the released one.

**Regression tests.** `component/identity/githubapp/release_source_walk_test.go`
(first parents, the bound, every state, the merge fallback, the re-read, every
abort, and `TestReleaseCheckStateAgreesWithTheProofsVerdict`);
`TestReleaseBuildInspectionWalksOnlyWhenUnbound` and its neighbours in
`component/pipelinerun/release_build_test.go`, with
`TestReleaseSourceLookBackMatchesTheOS`; `component/pipelines/release_source_walk_test.go`;
`integrations/release/build_walk_test.go`; and, db-gated,
`TestReleaseBuildSavesTheWalkThatChoseItsSource`,
`TestReleaseBuildOfAGreenHeadRecordsNoWalk`,
`TestReleaseBuildRefusesAnUntestedSourceWithoutSaving` and
`TestReleaseBuildRefusesAWalkThatPassedItsOwnCommitOver`
(`integrations/release/build_db_test.go`); the OS journey in
`clients/os/test/cluster/releaseJourney.test.tsx`.

**Unverified and known limits.** One read-only walk ran against `znasllc-io/memql`
on 2026-11-04, outside the engine and with a person's GitHub token rather than the
App's: it passed over a running head and a failed commit and took the next one,
which the proof accepted (2.7 s for the walk, 2.5 s for the proof). No walk has
run inside an engine, so the installation token's reach to the history read is
assumed from the proof's own GraphQL read, which it already makes. The tests use
a fake hub. An intermediate `--no-ff` merge with no run, inside a multi-commit
push, is offered to the merged pull request fallback, which refuses it, so
preparation reports that refusal until a newer commit passes. An engine from
before this change decodes saved journals strictly and refuses a release whose
walk passed a commit over, and the release list that reads it: during a rolling
upgrade until the old replicas are gone, and after rolling the engine back for
as long as such a release is among those the list reads.

## A push carries a verified step forward (2026-11-05)

The owner pushes to `main` with no pull request (design record
`docs/superpowers/specs/2026-11-05-owner-pushes-main-design.md`, D5), and every push
opens a full run that executed every verification step again, even after a push that
touched one package. A push now skips a verification step, or one slice of a sharded
one, as `pipeline_passed_earlier` when an earlier push executed it and the change
since leaves it untouched. The connected workflow is in
[pipelines.md](../../public/operate/pipelines.md#carrying-a-verified-step-forward-on-the-default-branch).

- **Trigger** (`carriesForward`, `component/pipelinerun/carry.go`). A push's first
  attempt, in full mode, on the pipeline's default branch, after same-commit reuse
  (`reuseVerification`) and before the work run opens. A re-run, a pull request, a
  merge group, a release and a scheduled scan never carry forward.
- **Opt-in** (`evidenceAsksRelation`, `evidenceAdmitted`). Only when the installed
  `evidenceReuse` template declares `relation`, read from the run's captured policy
  like `stageUsesPullRequest`. Such a template is told `commit`, `tree` or `ancestor`
  for every source. One that does not declare it is asked exactly what it was before,
  and never about an ancestor, so existing installations and the portable default
  are unchanged. Rejected: always passing the argument (undeclared arguments are
  tolerated), because a policy written for commits and trees would then admit
  ancestors without anyone choosing to.
- **Sources** (`carrySourceProblem`). The newest pushes from `PreviousRuns`, native
  rules first: success, never asked to stop, full, the same pipeline, owner,
  repository and branch, the same policy version, a work run, another commit, and a
  finish within 24 hours (`carryWindow`). The policy then decides each one, and at
  most four (`maxCarrySources`) are compared, because each costs a GitHub call.
- **Evidence** (`compareAncestry`). `CompareAncestry` must prove the source a proper
  ancestor and list the change whole (under 300 paths). A three-dot compare from a
  commit that is not an ancestor leaves out that commit's own changes, so anything
  less proves nothing. A failed compare skips the source and never fails the run.
- **Untouched** (`readChange`, `untouched`). The change is read through what
  `readPlan` selects an affected run by: the import graph and the block the plan was
  compiled from (kept on the driver as `planSpec` and `planGraph`), then the pinned
  `pipelinePackageSelection`, `pipelinePackageStepSelection` and
  `pipelineBucketIncluded`, asked in affected mode. A slice carries when the
  selection narrows and reaches none of its packages, when its step's bucket is not
  selected, or when the tree did not change (an empty compare, checked against the
  two tree hashes when both were read). A full selection, a whole-tree step on a
  changed tree, and coverage that stays `all` carry nothing. A native refusal of the
  policy's narrowing (`ResolveSelection`) carries nothing rather than failing the
  push.
- **Executed only** (`carrySourceRow`). The source row must be a done command with no
  artifacts, no evidence run and no `carriedFrom`, over exactly the slice's packages,
  under the same `carryFingerprint`: the verification fingerprint with a constant in
  the commit's place and no `dependsOn` (`carryFingerprintOf`), so it binds the engine
  revision, the policy version, the owner, pipeline, repository, compute, domain and
  the whole step. `checkoutHistory` gives none. A carried row is never a source, so a
  pass is never carried from a carry, and every slice executes at least once within
  24 hours. A slice the newest source carried, or whose change reaches it, stays
  undecided for an older source, judged against its own change.
- **Slices** (`carryFromSource`, `sourceSplit`). A push takes a source's split, as
  `reuseGroup` and `adoptReleaseSlices` do, when the source's rows hold exactly the
  plan's keys and packages; only before any slice of the step is decided, and only
  when the split carries something. The tracks are fingerprinted again, and the
  slices the push executes cover what the carried ones do not.
- **Record** (`decls`). A carried step's call names `evidenceRunId` (the run that
  executed it), `carriedFrom` (that run, its work run, commit, tree and the changed
  paths) and `carryFingerprint`, which every verification step declares. Its reason
  is *Inputs unchanged since \<commit\>; verified in run \<id\>.*, which the step check
  shows as a pass (`offerStepChecks` reads `evidenceRunID`).
- **Failed-only re-runs** (`carryPassed`). Outside a release, a re-run no longer
  carries a step its original took from another run (reused or carried forward): a
  re-run opened days later would otherwise stretch the pass past the window. A release
  keeps carrying such steps inside its own 24-hour chain.
- **Releases** (no change, fail-closed). `reuseGroup` requires executed rows, so a
  release executes every step the push of its tree carried, all its shards, and
  `ProveReusedStep` refuses a carried row either way a candidate could reach it: a push
  is no full release, and a reused receipt must be executed. The cost moves from push
  runs to releases, which are fewer.
- **This repository's bounds** (`memql-package.yaml`). The graph cannot see what a step
  runs beside `go test`, so `select.full` names `build-css.sh`, its `lib.sh`, `brand/**`
  (compiled into `component/identity/web`'s embedded stylesheet), and `db-tests`'
  runner and budgets; and the `gates` stage runs `gate-inputs` on every push, since its
  packages' tests read docs, scripts and `git ls-files`. A carried `go-tests` slice
  holding a gate package is then still checked on every commit.

Stop conditions: anything unproven runs the step. A `PreviousRuns` or `WorkSteps` read
that fails, a policy that errs or answers no verdict, and a `relation` declared with
another type stop the drive for recovery, as reuse does. A lost lease stops it; a
cancel ends the decision with what was already decided.

Invariants: a carried step stands on a receipt its source executed, within 24 hours of
the decision, at a proven ancestor whose change the pinned selection says cannot reach
it; a release never stands on a carry; a decision is journaled once and never made
again. What survives a retry, pause or replica change: the decision is in each step's
declaration before the work run opens, and `resume` and `adoptRows` restore
`carryFingerprint` and `carriedFrom` from the rows before any call is declared again,
because the run's definition fingerprint covers every call
(`TestATakeoverKeepsWhatCarryForwardDeclared`). A drive stopped before the work run
opened decides again from scratch, which is safe because nothing ran.

Tests: `component/pipelinerun/carry_test.go` (every rule above, the four-source bound,
the takeover, the failed-only re-run, a release over a carried push, the documented
opt-in, and `TestCarryFingerprintIsTheSameCheckAtAnyCommit`),
`TestACarriedStepShowsWhereItWasVerified`, and the db-gated
`TestAPushCarriesForwardOverRealRows`, which runs the real `PreviousRuns` query,
journal and proof over rows the driver wrote; `TestACarriedForwardStepStandsForNoRelease`
(`integrations/release`, db-gated); `TestEngineCarriedStepRunnersSelectEveryPackage` and
`TestEngineGatesRunOnEveryPush` (root package).

Not verified: a live push on a cluster, or the time it saves; the real
`CompareAncestry` against GitHub beyond `component/identity/githubapp`'s own tests.
Known limits:

- carry-forward is only as sound as the affected selection: a test that reads another
  package's files by path, or a step runner outside `select.full`, is invisible to it
  for up to 24 hours;
- an engine upgrade or any policy change between two pushes carries nothing;
- a failed-only re-run of a push executes what its original carried or reused;
- the false-green count (`component/pipelines/falsegreen.go`) cannot see a selection
  miss that a carried step hid, until the step executes again.

It does nothing until the installation's `evidenceReuse` template declares `relation`,
and helps only after the change ships in an engine release.

## A release publishes in one call (2026-11-01)

`cockpit/v0.21.1` (41 files, 736 MB, engine 0.31.9, 2026-10-30) could not finish
inside one `releasePublishBuild`, the Publish action on the Releases screen. The
connected workflow is in
[release-candidates.md](../../public/operate/release-candidates.md#publish-a-whole-release-in-one-call).

Evidence, and what each item turned out to be:

| Observed or read | Finding |
|---|---|
| Every per-target call re-verified the whole candidate (about 40 s), and 41 uploads took 1,698 s against a 5-minute limit | Reproduced: 5,084 artifact reads for one publish, with bytes in memory (`TestReleaseBuildPublishesManyFileTargetsInOneCall`) |
| A retry spent its limit in the recipe's draft loop | Confirmed: the recipe reads `drafts` once at its top, so every sibling called creation. Its promotion loop was worse: every sibling re-read every asset's bytes |
| An expired context failed the journal save, so the phase stayed `publishing` | Confirmed (`TestReleaseBuildActionCutOffByItsContextStillSavesTheJournal`) |
| A cut-off upload could leave an asset that refuses every retry (read from code, not observed) | Confirmed in code: `asset.matches` refused with `ErrConflict` forever. GitHub documents the `starter` state and that it "can be safely deleted" |
| The first call returned `uncertain` although GitHub held the draft | Cause not proven; list lag is assumed. A retry reconciled it |
| Found here: `withDraftUpload` held a transaction across the upload | The request pool ends a session idle in a transaction after 60 s, so an upload over 60 s failed after succeeding (`FATAL ... idle-in-transaction timeout`, reproduced at a shorter limit), and a retry failed the same way once readback alone took over 60 s. It also blocked every candidate read past its 8 s limit and pinned a request-pool connection for the whole upload |
| Found here: `verifyDownload` called every failed read a conflict | A dropped connection read as different bytes. Now only a read that finished and differed is a conflict (`TestPublishCallsOnlyACompletedReadAConflict`) |

Chosen path, and why each branch exists:

- **Uploads to the private draft share one verification** (`candidateVerification`,
  `publicationAction`). Trigger: a recipe calls an effect per target, and it is
  captured at prepare time in another repository. This skips reads of rows that can
  change, so it is not free. An upload still passes the gate before each of its inner
  operations, the ledger checks the exact approval in each effect's transaction, and its
  file's bytes are verified again before it is sent. Bytes sent to a draft expose nothing
  if the evidence has since changed.
- **Anything public verifies afresh** (`publicationAction.preparer(fresh)`): the promotion,
  and each registry or npm write. Without this a run record changing mid-call went
  unnoticed until sealing refused it, after the release was public with no signed catalog
  (`TestReleaseBuildPublicationRereadsTheEvidenceBeforeGoingPublic`). The price is one more
  read of every artifact per call. A window remains between that read and the seal,
  as it always did.
- **Settled groups answer from the journal** (`publicationAction.draft`). One release
  is shared by all its targets, so the first call settles the group. Creation is
  settled from `ready` on, promotion only at `published`; `promoting` goes on to
  reconcile natively, so no once-only fence is skipped. Approval is checked first
  (`TestPublicationActionCannotSkipApprovalForASettledGroup`). Alternative: have the
  recipe re-read the journal in its loops. Rejected as the fix because it would leave
  any other recipe quadratic and tie the engine's cost to a product's recipe. **memql-znas
  needs no change**: `znasPublishApprovedRelease` as it stands is the regression
  test's recipe.
- **No limit on the call as a whole** (`executeBuild`). Any fixed figure is a guess at
  a release's size and a network's speed, and 8 GiB is allowed. Stop conditions,
  kept distinct: per-operation watchdogs (`Publish` 30 minutes, `draft` and
  `publishWithWorkflow` one hour, `releasePublicationOperationLimit` 70 minutes over
  every recipe operation), the renewed lease, and the gate before every operation.
  A recipe loops only over the candidate's targets, so the call is finite.
  Alternative: resume in slices with the client re-invoking. Rejected: the owner asked
  for one call, and a closed page would strand it.
- **The call outlives its caller** (`context.WithoutCancel`). A 30-minute upload must
  not depend on a browser tab, and cutting it is what creates the incomplete asset.
  Claim and action checks stay on the caller's context, so a caller already gone
  starts nothing. Tradeoff: nothing can stop a running publication except the gate, and
  a `CancelRequest` is acknowledged as cancelled while the publication carries on.
- **The lease and the stored owner are checked before every inner operation**
  (`checkStoredOwner`, through the preparer's authority), only on an action that outlives
  its request. Trigger: its access context was fixed at admission and the stream that
  could have ended it is no longer attached, and one promotion can read bytes for minutes
  before its claim and PATCH. The authority is captured when the call starts and can only
  narrow the stored role. The operator key and a troubleshooting cluster are owners with no
  stored row, so they skip this (`TestStoredOwnerAuthorityByCredential`).
- **Leases renew while their holder lives** (`keepLease`, `lease.go`). The lease now
  bounds how long a dead holder blocks a release, not how long work may take. A holder
  that loses it, or has failed to renew for all but two renewal periods of its life, stops
  before another may legally claim it. The upload lease (3 minutes) is shorter than the
  build lease (6), so a retry that gets the build lease is never refused by its dead
  predecessor's upload.
- **An upload holds a durable lease and no transaction** (`withDraftUpload`). Promotion
  and renewal now refuse rather than wait, because a read blocked on a row lock would
  hit its 8 s limit anyway. Alternatives: a keepalive in the transaction (pins a
  connection and keeps the candidate row locked for the whole upload) or a dedicated
  pool (its 5-minute idle limit is shorter than an upload). The price is a schema change,
  two columns on `release_draft_intents` with constant defaults on a small table.
- **An interrupted upload recovers on the next publish** (`removeIncomplete`). It removes
  one asset, by ID, only when GitHub reports `starter` or `open` under the approved name,
  after re-checking the draft and tag and listing the asset once more. This adapter
  accepts only `uploaded`, so such an asset could never complete the release, and on a
  draft nothing public is lost. GitHub documents `starter` as safe to delete and leaves
  `open` undefined. Alternative: a separate owner action. Rejected: the approval already
  covers this name on this draft, and a separate step would be the hand-driven work this
  removes. A call never removes its own upload: one still incomplete after the wait is
  uncertain, and the next call clears it.
- **What cannot be recovered says so** (`release_asset_conflict`, `promotion_unconfirmed`).
  A conflict names its file and asks for the approved file back, not for its removal,
  because a file with a receipt is never sent again. A claimed promotion keeps its fence
  even when the read just before its PATCH fails, so that reason tells the owner to check the
  draft, publish on GitHub and press again
  (`TestReleaseBuildPublishExplainsAPromotionItCannotRepeat`). A conflict found once a
  promotion is claimed says so instead of "nothing was changed", because the PATCH may have
  landed (`TestReleaseBuildConflictFoundAfterTheClaimSaysThePromotionStarted`).
- **A promotion reads bytes before its claim and after its PATCH, never between**
  (`Lifecycle.Promote`, `stillObserved`). Trigger: a read failing between the claim and the
  PATCH sent nothing, yet left the draft `promoting`, and every later press hit
  `releaseDraftUncertain`. That read covered the whole release, up to 8 GiB, so the window
  grew with the release. Chosen path: the PATCH takes the proof `Observe` made earlier in the
  call, and goes only while the inventory, release and tag still match it, including every
  asset ID. The full read stays after the PATCH. Why this is acceptable:
  - The second read added little freshness. An asset read early in it was already one whole
    read old at the PATCH, tied to that moment only by the listing. Now the oldest proof is
    one read plus the claim's transaction old. "The bytes were read moments earlier" holds
    only for the last asset read.
  - GitHub's [asset API](https://docs.github.com/en/rest/releases/assets) offers `name`,
    `label` and `state` on an update and no way to change bytes, and refuses a same-name
    upload until the old asset is deleted; `gh release upload --clobber` deletes and then
    uploads. It does not say that the new asset gets a new ID, and that was not tried against
    the real API. So the inventory also compares the digest GitHub reports with the approved
    one (`asset.matches`); a draft asset read on 2026-11-01 at the pinned API version carried
    one. An asset with no reported digest rests on its ID alone.
  - The proof cannot come from anywhere else. `bytesRead` is set only by a byte read and stays
    out of the JSON, so a receipt reloaded from the journal cannot authorize a PATCH. A retry
    or another replica holds no claim to spend anyway. `observe` drops the old proof before it
    reads and the write requires a standing check, so a recipe that carried on past a failure
    still cannot spend what came before it
    (`TestCandidatePromotionCannotSpendAFailedCheckOrRead`).
  - Everything the inventory compares, the release's metadata and the tag still stop the PATCH,
    however they arrive (`TestLifecycleRefusesDriftBeforePromotion`, at both stages). An
    asset's `label` is not compared, as it never was.

  The price: two things the second read could have stopped are now found only after the PATCH,
  as `ErrUncertain` on a public release. A replacement a lagging listing does not show yet: the
  second read could catch it by asking for the old ID, if it reached that asset after the
  replacement, which favours the files it read last and small releases. So the last look now
  trusts the listing, and whether GitHub's lags is unproven (see the table above). And bytes
  changed under an unchanged ID and digest
  (`TestPromoteFindsBytesChangedUnderAnUnchangedIDOnlyAfterItsPatch`), which GitHub has no call
  for. The first needs a foreign writer in the seconds around the PATCH, which no order
  excludes, since our own uploads are fenced by the claim. Asking for each asset by ID in the
  last look would recover it, for up to 64 more requests in the window, on an unproven premise.
  Not done, because the window would grow with the file count again.

  Only a read with no usable answer repeats (`readFailed`: no response, a status other than 200
  or 404, or an unreadable body), for up to 15 s of delays (`settled`), because only the owner
  can recover it. An answer that differs, or a 404, stops the promotion at once: repeating it
  would let a lagging replica read past drift already seen
  (`TestPromoteDoesNotReadPastDriftItHasSeen`). The credential is fetched before the claim
  (`claimPromotion`), since a GitHub App credential is a network call and failing there leaves
  the draft `ready`. The recipe did not change, and its identity was measured rather than
  assumed: a throwaway test fingerprinting both lifecycle recipes' snapshots gave the same
  values on this change and its base, and the recipe's corpus entry is untouched. What stops
  an approval made on the old behaviour is `engineRevision`, part of the same identity, as for
  any engine build. Alternatives: no read before the PATCH, since `Observe` closes with the same
  reads. Rejected: it loses the last look at drift, and a PATCH sent into a blip strands the
  release just the same, while a read that succeeded is the best evidence it can land.
  Resetting the claim when nothing was sent: rejected, because a node that dies cannot tell
  anyone what it sent, so a reset would rest on the same guess the fence exists to refuse.
  Moving the byte read after the claim: rejected, it makes the whole read the window and
  changes the recipe's identity.
- **Reads after a write repeat for up to 15 seconds** (`settled`). Each read costs a GET
  and a stopped call loses the rest of a many-file run. Only the read repeats: the draft
  POST and each asset POST stay single. Still unseen afterward stays uncertain.
  `Promote`'s read after its PATCH and `EnsureTag` were left alone, with no evidence of lag
  and an existing recovery. If this was not list lag, this does nothing and the retry still
  reconciles.

Invariants: the draft POST and promotion PATCH stay once-only under their durable claims;
there is no automatic claim reset; a PATCH follows a complete byte read in the same call;
the exact approval is checked inside every effect; a complete asset is never knowingly
deleted or overwritten; no receipt exists without full readback of its bytes.

What survives a retry or replica change: publication receipts, the draft binding and its
state, the saved journal and the two lease rows. What does not: the verification memory,
a promotion's byte-read proof and the configured preparer, which die with the call. A killed pod saves nothing, so its
release keeps reading `publishing` until the lease lapses, then `uncertain` with
`publication_interrupted`; the journal keeps its phase until the next action writes one.

Tests (`integrations/release`, db-gated): `TestReleaseBuildPublishesManyFileTargetsInOneCall`
(41 files through the installed recipe, unchanged, with a lease shorter than the call),
`TestReleaseBuildRetryWithADraftStillCreatingSpendsOneCallOnIt`,
`TestReleaseBuildPublishRecoversAnUploadCutOffPartWay`,
`TestReleaseBuildPublishOutlivesItsCaller`,
`TestReleaseBuildPublishStopsWhenItsLeaseIsTaken`,
`TestReleaseBuildPublicationStopsWhenTheOwnerLosesTheRole`,
`TestReleaseBuildPromotionStopsWhenTheOwnerLosesTheRole`,
`TestReleaseBuildPromotionReadsNoBytesBetweenItsClaimAndItsPatch`,
`TestReleaseBuildPromotionHoldsItsCredentialBeforeItsClaim`,
`TestReleaseBuildPublishExplainsAPromotionItCannotRepeat`,
`TestReleaseBuildConflictFoundAfterTheClaimSaysThePromotionStarted`,
`TestCandidatePromotionCannotSpendAFailedCheckOrRead`,
`TestReleaseBuildVerifiesAfreshBeforeEveryRegistryWrite`,
`TestReleaseBuildViewTellsARunningPublicationFromAnInterruptedOne`,
`TestReleaseBuildViewOffersAnInterruptedPublicationAgain`,
`TestReleaseBuildNamesARealAssetConflictAndLeavesIt`,
`TestReleaseBuildNamesAConflictFoundAtPromotion`,
`TestReleaseBuildDoesNotCallADroppedReadAConflict`,
`TestPublicationActionAnswersASettledDraftWithoutRemoteWork`,
`TestStoredOwnerCheckReadsTheRealIdentityRow`,
`TestCandidateVerificationIsRememberedOnlyForItsExactIdentity`, `TestDraftUpload*`.
`TestKeepLease*` needs no database.
`integrations/githubrelease`: `TestPublishReplacesTheAssetAnInterruptedUploadLeftBehind`,
`TestPublishRecoversAnUploadCutOffPartWayOnAnotherHost`,
`TestPublishNeverRemovesAnAssetItCannotProveIncomplete`,
`TestPublishKeepsAnAssetThatFinishedWhileItWasChecking`,
`TestPublishLeavesOtherAssetsAloneDuringRecovery`,
`TestPublishDoesNotUploadOverAnAssetItCouldNotClear`,
`TestPublishReportsARemovalEvenWhenItThenFails`,
`TestPublishWaitsForItsOwnUploadToSettle`, `TestCreateDraftRereadsBeforeReportingUncertainty`,
`TestPromoteIsNotStoppedByAByteReadFailingAfterObservation`,
`TestPromoteReadsTheSameBeforeItsPatchHoweverLargeTheRelease`,
`TestPromoteRequiresACompleteByteObservation`,
`TestPromoteRepeatsAReadThatGetsNoAnswerBeforeItsPatch`,
`TestPromoteDoesNotReadPastDriftItHasSeen`, `TestLifecycleRefusesDriftBeforePromotion`,
`TestPromoteFindsBytesChangedUnderAnUnchangedIDOnlyAfterItsPatch`,
`TestPromoteSendsNoPatchToAReleasePublishedSinceItsObservation`.

Not verified: nothing here has run against GitHub or on a cluster. How GitHub reports an
interrupted upload comes from its documentation and third-party reports, and the fixtures
simulate it: an upload cut off mid-body has never been observed against the real API, nor
has the `DELETE` of such an asset. The time a real 41-file publish now takes is not
measured, and neither is whether list lag caused the first `uncertain`. That a re-uploaded
asset gets a new ID is inferred from GitHub requiring the delete first: GitHub does not
document it and it has not been tried against the real API.

Known limits:

- nothing but the gate can stop a running publication;
- a claim with no PATCH behind it leaves the draft `promoting`, which only publishing on
  GitHub resolves. The fence predates this change. Its window no longer grows with the
  release: after the claim commits, one check of the lease, the stored owner and the profile,
  then the inventory, the release and the tag, three GETs for a lightweight tag and eleven at
  most with annotated ones. Each GET has 30 s, and a read with no answer repeats over 15 s of
  delays, so one GET hanging on every attempt stretches this to about 165 s. What still strands
  it: those reads getting no answer throughout, or showing drift; the gate refusing (a lost
  lease, a lost role, a changed profile); the node dying in that span. A PATCH GitHub refuses
  or loses reads the same way, and a same-bytes replacement in that span strands a release the
  second read would have promoted;
- a replacement a lagging listing does not show, and bytes changed under an unchanged ID and
  reported digest, are found only after the PATCH, on a public release;
- `promotion_unconfirmed` does not name what stopped the promotion, because no error text
  enters the saved reason, so the owner has to look at the draft on GitHub;
- GitHub has no conditional delete, so an asset that finishes in the instant after the last
  read is still removed: re-sent if it was ours, lost rather than reported if it was
  another writer's;
- an upload from another caller, or a promotion, is refused while an upload runs, where it
  used to queue (and fail at the 8 s limit on anything slow);
- a single upload still has its 30-minute ceiling, and each of a promotion's two reads of
  the release has 30 minutes, which an 8 GiB release needs about 5 MB/s to manage;
- this reaches only releases prepared on an engine that has it: a saved release is bound
  to the engine revision that prepared it, so a release in flight across the upgrade must
  be prepared again.

## A GitHub check per pipeline step (2026-10-28)

The owner asked to see each step of a run on a pull request, not one check for
the whole run, sectioned by stage (approved 2026-10-28). Every step now writes
its own check run beside the run's; the connected workflow is in
[pipelines.md](../../public/operate/pipelines.md#a-check-per-step).

**Names, and why they cannot gate anything.** A step check is named after its
run's own check plus `/ <stage> / <step>` (`pipelines.StepCheckName`): GitHub
lists check runs by name, which gives the sections. Push, release and manual
runs keep their run's suffix, because two runs of different events on one
commit select different stages and must not overwrite each other's steps.
Stage and step names cannot hold a slash, so the name always has more
segments than any context a ruleset, a release source
(`githubapp.releaseChecks`) or the merge queue asks for by exact name; a step check can never satisfy or fail a required context
(`TestStepCheckName`).

**A writer per drive, off the run's path (the invariant).** A publish writes
the run's own check first and, only once that landed, hands the drive's writer
goroutine the token it minted and each step's newest state
(`offerStepChecks`). The writer sends one write at a time, a second apart,
keeping only each step's newest state, so neither the merge-gating check, a
step, nor the run row's conclusion ever waits on a step check. A step's check is created when the step first leaves
pending, not when the run opens: sixty creates at once would spend a third of
GitHub's per-minute secondary write limit, and several runs opening together
would exceed it. Rejected: creating every check queued at the start (the first
version, which the independent review measured at ~55 POSTs in one publish),
and writing inside the publish (it delayed the first step by tens of seconds
and the final row by up to the two-minute call budget). Tests:
`TestADrivenRunReportsACheckPerStep`, `TestAFailedStepsCheckShowsItsMaskedOutput`
(masked with the drive's secret values, like the run's check). The writer
composes from a copy of the run and pipeline that each offer hands it, never
from the drive's run row, which only the drive's goroutine touches: the race
detector caught a version that copied the row while the drive patched it. No
pipeline step runs this package under `-race`, so that check is a local
`go test -race ./component/pipelinerun/`.

**Rate limits and refusals.** A rate-limited answer pauses the writer for a
minute and keeps every state it still owes (`TestARateLimitedStepCheckPausesTheWriter`:
one limited create, then the rest). `githubapp` now also files a 403 carrying
`Retry-After`, or a message naming a secondary rate limit, as rate limiting
(`TestRateLimitIsRecognisedInBothSpellings`): before, such a 403 on a run's
own final write was recorded `refused` with the missing-permission note and
never retried, leaving a required check unfinished. A 403 creating a step check
is the missing permission and stops step checks for the drive
(`TestAMissingChecksPermissionStopsStepChecks`); a 403 moving a check the
writer adopted drops that one and creates the run's own. Anything else waits a
few seconds and is tried again; no failure fails the run
(`TestAStepCheckThatCannotBeWrittenNeverFailsTheRun`).

**At conclusion, and what survives.** The final publish hands the writer every
step's final state, a started step that never ended as cancelled; the drive
returns and the writer keeps trying for ten minutes, then exits. A drive that
ends without concluding stops its writer (`endStepChecks`), so no goroutine
outlives a drive that will not finish its steps. When GitHub took no completed
check at conclusion, recovery's republish of the run's own check also
completes the step checks the run left open (`settleStepChecks`,
`TestRecoverySettlesAConcludedRunsOpenStepChecks`). Step check ids live in the
writer's memory only; no row stores them.

**Steps that did not run here.** A failed-only re-run's carry
(`pipeline_passed_earlier` with no evidence run) writes no check: attempt 1's
pass stays on the commit (`TestARerunLeavesCarriedStepsChecksAlone`). A step
that reused another run's verification shows a pass naming that run
(`TestReusedEvidenceShowsAsAPass`). A drive that took a run over without
reading its plan again (`adoptRows`) now keeps the plan's skip, so a carried
step stays recognised across the hop (`TestATakeoverKeepsACarriedStepsPass`).

**Replicas.** A writer lists its run's existing step checks once, by external
id, the newest for each step, and moves them rather than creating a second
(`TestATakeoverAdoptsTheStepChecksAnotherReplicaCreated`, a real two-replica
hop). A writer whose drive lost its lease stops before its next write. A
listing that fails, or a commit with more than a thousand check runs (now an
error, not a silent short list), costs at most duplicates.

**Re-run on a step's check.** GitHub offers Re-run on every check an App
writes. `check_run.rerequested` for a step's check is resolved by its external
id at the re-requested commit: a failed run gets a failed-only re-run, a passed
one a whole re-run (`TestRerequestingAStepCheckRerunsItsRun`).

**Known limits.** A step check stays open when GitHub refused its final write
for the whole ten-minute window while the run's own check landed, or when the
agent restarted inside that window. A step that starts and settles between two
progress reports shows no *In progress* state. A manifest with several hundred
steps per event could push a busy commit past GitHub's thousand-run listings,
which release-source verification and merge-queue admission read; no cap is
enforced.

## Owner-scoped run reads cost what they return (2026-10-29)

On 2026-10-29 around 09:40Z, reads made as the cluster owner in MemQL OS hit
the eight-second statement limit (SQLSTATE 57014): `workRunsForGoal` twice and
`workRunningRunsForOwner` once. `workGoalForOwner`, `workApprovalsForOwner` and
`pipelineRunsForOwner` answered in the same minutes. The goal read is what
`cancelGoal` (Ask's stop, Nexus's close) and `workAcceptGoalResults` read
before they act; the running read was the computer-use kill switch's
selection. Neither failed for want of data: both read the owner's whole run
history to return a handful of rows.

**Why the history.** Every pipeline run is a `v1:work:run` owned by the
pipeline's owner, which in production is the cluster owner, and every step
boundary writes the run again. The run owner lookup index
(`memory_nodes_work_run_owner_lookup_idx`) was built for one person's runs
among many system runs; for this owner its range is the history. Two engine
behaviors met it (`component/memql/latest_scan_lookup.go`):

- The lookup ANDed every required string term into its id scan, so
  `goalId` -- which no index served -- was read from every version's TOASTed
  payload in that range.
- With two served terms ANDed, the planner cannot choose: PostgreSQL ignores a
  partial index's statistics when it estimates a payload equality, both
  ranges cost the default 0.5%, and the tie went to the owner index even after
  ANALYZE. A new index alone would not have fixed the goal read.

**Chosen path.** The lookup now ANDs only terms a lookup index serves, and
never a coarse one (`payloadLookup.coarse`, the run owner) beside a finer one;
every other term is decided once per candidate on its latest version. Migration
`20261029100000_work_run_goal_lookup_index` adds the goal lookup
(`memory_nodes_work_run_goal_lookup_idx`), so the goal read costs one goal's
runs. On a 9,600-version fixture the goal read went from 38,621 buffers to 32;
`workRunsForOwnerGoalSignature`, which ANDed `goalSignature` and `status` the
same way, from 38,615 to 27,117.

No index bounds "running now": it is a property of a run's latest version,
every run passes through it, and an index holds every version. An index-only
walk of every current run id was already measured past the limit cold in
production ([operational retention](operational-retention.md#bounded-current-run-recovery)).
The kill switch now reads the recovery projection, `work_run_heads`
(`runningRunsForOwner` in `integrations/work/recovery_heads.go`), and
`workRunningRunsForOwner`, which had no other caller, is deleted along with
its SDK methods.

**Freshness and replicas.** The kill switch does not refresh the projection:
`refresh_work_run_heads` claims the projector's state row with `NOWAIT`, so a
refreshing kill switch would fail whenever another replica's sweep was
projecting. It reads the heads at `running` plus every id in
`work_run_head_events`, then each candidate's latest version in the same
statement. A run written after its last projection is a candidate through its
event, so the answer matches a refreshed projection's. The projection lives in
the database, so any replica gives the same answer.

**Refusals.** The read refuses while the projection's backfill is unfinished,
while a capture trigger is missing or disabled, or while more than 10,000
events wait, because an empty list would read as "nothing to stop". The
readiness check and the read share one repeatable-read snapshot. A refusal
fails the kill switch visibly; the pre-dispatch gate refuses the owner's next
machine call either way.

**Ownership.** The read runs under the owner's borrowed authority, matches the
owner in both spellings in SQL and admits every row as fetched. It keeps the
DSL query's 500-run bound and its staged-data ruling is MUST-NOT-GATE: a staged
run that used the owner's machine must still be stopped.

**Regression evidence.** `TestWorkRunReadsDoNotScanTheOwnersHistory`
(`component/memql/work_run_goal_lookup_db_test.go`) runs the real queries as
the cluster owner over an owner-owns-everything history. It pins the lookup
SQL, the planned buffers and agreement with the concept-wide read.
`TestLatestScanKeysLookUpOnlyMandatorySetTermsOnALookupField` holds both lookup
rules on the rendered SQL without a database.
`TestRunningRunsForOwnerReadsTheProjectionNotTheHistory`
(`integrations/work/running_runs_db_test.go`) pins the answer, including runs
only a pending event names, row admission, the three refusals and a bound of
500 buffers over a 2,400-version history. The kill switch's selection tests
(`killswitch_test.go`) answer through the same seam. Both database tests need
`MEMQL_REQUIRE_DB=1`.

**The owner's feeds and the selective reads beside them.** A read narrowed by
the owner alone still enumerated the owner's whole range. It paid a heap fetch
per version of the owner's runs, because an expression index allows neither an
index-only scan nor TimescaleDB's SkipScan, plus one latest payload per run.
That covered `workRunSummariesForOwner` (Nexus's run list), `workRunsForOwner`
(the Training app and the procedure learner's pages), the procedure corpus read
(`workRunsForOwnerGoalSignature`) and the three Library revision reads. Two
mechanisms now bound them, chosen by measurement on 3,000 runs of 20 TOASTed
versions:

- **A newest-first walk** for a feed the owner term decides
  (`latestScanWalk`, `component/memql/latest_scan_walk.go`, over the new
  `memory_nodes_work_run_owner_walk_idx`). It walks the owner's versions in page
  order and keeps a version only when no newer one of its run exists, then stops
  at the page: 4,152 buffers for a page of 50 where the lookup took 97,252. The
  probe is a `NOT EXISTS` kept a per-row subplan by its `OFFSET 0`, because
  TimescaleDB excludes chunks for that at run time, and the page's `LIMIT` rides
  inside the walk (why, below). The cursor is
  pushed in as `createdAt <= t AND (createdAt < t OR id > i)`, because the
  engine's top-level `OR` sent the planner to a sort of the whole range
  (127,725 buffers for a deep page; 4,431 in this form). The walk is taken only
  when the filter, with the owner term and the concept assumed, is true for
  every row. A status or a signature can reject what the walk finds, and with
  nothing matching the walk cost 402,923 buffers, four times the lookup.
- **Partial lookup indexes for the selective reads**
  (`payloadLookup.partial`). `memory_nodes_work_run_signature_lookup_idx` holds
  only succeeded versions, one entry per finished run, and serves the corpus
  read because it requires `status == "succeeded"`.
  `memory_nodes_work_run_revision_lookup_idx` holds only
  `reviseLibraryDocument` runs and serves the revision reads, which name it.
  An index over every automation was rejected: a common automation, a
  pipeline's, would drive some other read with every owner's history. Measured:
  105 buffers through the signature index and an index-only scan through the
  revision index.

**The index did not make the planner walk (measured on production, 2026-11-01).**
Once the walk index existed there, the first version of this query still read the
owner's whole range and sorted it: 343,250 versions, 1.6 million buffers and
29.6 seconds against the eight-second limit. Every number above had come from a
fixture of three chunks, planned at the `timescaledb-ha` default of
`random_page_cost` 1.1. Production has ten chunks at 4. The plan turned on three
parts of the shape, and `latest_scan_walk.go` records what each one measured. The
`LIMIT` moved inside the walk, because an `ORDER BY` above a subquery plans it for
full retrieval. The probe became `NOT EXISTS`, because `found IS NULL` over a left
join is estimated at 0.5% and leaves a `LIMIT` nothing to stop early. It keeps an
`OFFSET 0`, because without one PostgreSQL makes an anti join that probes every
chunk (226,883 buffers, against 35,436). The same page now costs 87 ms on
production's data, and a page of 200 costs 976 ms. Production still walked at a
window of 1,000 and sorted at 5,000, the widening loop's ceiling. Rejected:
`SET LOCAL enable_sort = off` around the read, which also worked (126 ms) but puts a
transaction around every feed read for a plan a single statement can get. The
`LIMIT` cannot shorten a page, because `decidedByTerm` admits only reads whose
filter is true for every row the walk yields.

`TestWorkRunReadsDoNotScanTheOwnersHistory` pages the owner's feed to its end
on the real SQL, against the concept-wide read and its cursor, with no run
twice and the run the owner gave away gone. Its fixture now spreads over ten
chunks and plans at production's settings, which is what made the old query fail
it at 41,266 buffers with a sort. Pages 1, 2 and 12 cost 1,530 to 2,323 buffers
over about 9,600 versions of history, and `requireNoSort` holds the plan. The
corpus read costs 37 buffers and the revision read 40, and on production 7.6 ms and
4.5 ms with their indexes in place.
`TestLatestScanWalkTakesOnlyReadsItsTermDecides` pins when the walk is taken,
without a database, and `TestPayloadWalksAreTheMigratedWalkIndexes` holds the
walk registry to the catalog. Each new index is about 100 bytes per run
version, except the two partial ones, which hold a slice. The owner lookup
index now serves only the owner reads the walk does not take; dropping it is a
later migration, once the walk has served production.

**What production got (corrected 2026-11-01).** The buffer counts above come
from a migrated test database. Production never had three of these indexes, so
for days its reads ran as if this section's fixes had not shipped. Read on
2026-11-01 on 0.31.11: of the run indexes, only `goal_lookup` and `owner_lookup`
existed, and both identity replicas had logged `failed to acquire migration lock`
(SQLSTATE 23505) every 30 seconds, about 930 times each, since they started
eight hours earlier. Against 1,305,390 run versions, the owner feed fell back to
the owner lookup and read 339,637 versions at 1.6 million buffers in 72 seconds,
and neither the revision read nor the corpus read finished in 120. A fixture
cannot see this: `TestPayload*AreTheMigrated*` inspect a database the test
migrated. A read index is a claim about production only once its migration is in
production's ledger, so check that before reporting a read as bounded.

**Why the migrations stopped.** The runner keeps bun's lock when a migration ends
on a context or transport error, so that nothing overlaps a statement that may
still be running, and nothing ever releases it. The first migration the October 30
rollout (0.31.9) had to run was this section's goal index, a scan of every chunk
under an attempt deadline of 180 seconds, which the installation had raised after
the same thing happened on September 26. Production's files date it: the root index
was created at 04:36:19 and its chunk copies were still being written at 04:39:39,
past the deadline. The 15,625 attempts refused since, at four a minute, date the
lock row to the same moment, and the ledger stops at the migration before it. The
build finished and the lock stayed, with this section's other three indexes, every
later migration and every post-migration hook behind it and every pod Ready. The
pods from that rollout are gone, so no log says whether the deadline or a replaced
pod ended the attempt. Both take the same path.

**What a build costs there.** The same file times measure it. A pass that reads run
payloads took over 3 minutes 20 seconds across 3.6 GB of heap: 7, 138, 36 and 18
seconds for the four largest finished chunks, which is 2,400 to 14,000 run versions
a second. The site-access passes, built by hand on October 31, read no run payload
and took about 20 seconds each. Writes wait only while the newest chunk is scanned,
so a build's pause is that chunk's run versions at those rates, and it is shortest
just after a new chunk begins.

**Chosen path.** Three changes, each with its own reason:

- **An index build defers** (`deferInterruptedIndexWork`,
  `component/database/latest_row_index.go`). The runner's rule exists to stop
  overlap, and for a build the build lock already does: the orphan's backend holds
  it until it exits, and the next attempt takes it first and judges the index from
  the catalog. So every context or transport failure in an ensure ends the attempt
  with `ErrMigrationDeferred` and the lock is released. A chain advances one index
  at a time. Later migrations cannot start early, because bun runs them in order
  and this one reaches the ledger only once an attempt has seen its index complete.
  Hooks cannot run, because a deferred attempt records an error.
- **An attempt ending between migrations defers** (`migrationsForAttempt`,
  `component/database/database.go`). bun runs its ledger statements and every Up
  under one context, so a deadline landing just after an Up returned made the
  ledger insert refuse, which reads exactly like a statement cut off in flight, and
  the lock stayed with nothing running. That is how September 26 stranded it. Each
  Up now runs under the attempt and bun's own statements get five seconds past it.
- **A lock that stays says so** (`reportMigrationLockRefusal`). bun inserts a new
  row for each attempt and an attempt is bounded, so one row id seen for longer than
  twice the deadline, and at least five minutes, is no attempt. That logs an ERROR
  naming the next migration waiting and sets
  `memql_database_migration_lock_held_seconds`; `MemqlMigrationLockStuck` alerts on
  it. Deferrals dropped from ERROR to WARN so the ERROR means something.

**Rejected.** A longer deadline: it was the answer on September 26, it did not hold
past a larger table, and the startup probe bounds it. Releasing a stale lock
automatically: the row names no holder and the migration pool's `application_name`
is the node's own, shared with its request pool, so the catalog cannot establish
that the holder stopped. That is the runbook's to do until a holder has an identity.
(Since 2026-11-25 it has one: see
[The migration lock is the migration session](#the-migration-lock-is-the-migration-session-2026-11-25).)
Booting a check of the read registries against the catalog: reads would be no
faster for it, and the stuck lock is what needed reporting.

**What is still retained.** A plain statement inside a migration cut off on a
deadline or a lost connection keeps the lock, because nothing knows what an
arbitrary migration left running
(`TestMigrationReadTimeoutRetainsLockWhileBackendRuns`). A pod killed mid-attempt
leaves its row. Both are now reported rather than silent. (Superseded on
2026-11-25: both now keep the lock only while the statement runs; see
[The migration lock is the migration session](#the-migration-lock-is-the-migration-session-2026-11-25).)

**Regression evidence.** In `component/database/migration_lock_db_test.go`, a test
then named `TestAnIndexBuildThatOutlivesItsAttemptReleasesTheLock` held a real build
past two attempts and pinned the released lock, no second build, nothing in the
ledger and no hooks until the orphan finished; since 2026-11-25 it is
`TestAnIndexBuildThatOutlivesItsAttemptHoldsTheLockUntilItEnds`, with the session
lock's rules. `TestAnAttemptWaitingOnAnOperatorsBuildReleasesTheLock`
covers a build started by hand, `TestAnAttemptEndingBetweenMigrationsRecordsWhatFinishedAndReleasesTheLock`
the gap, by deadline and by cancellation, and `TestALockThatOutlastsAnyAttemptIsReportedAsStuck`
the report. All need `MEMQL_REQUIRE_DB=1`.

**How production recovered (2026-11-01 and 11-02).** Neither step needed a release.
At the owner's word the three missing indexes were built by hand, one at a time,
while the row kept the engine out. The builds came first because clearing the row
first would have started the next build under the same deadline. Each took about
3 minutes 40 seconds, and 16 writes failed across three pauses of 15 to 18 seconds
as each pass reached the newest chunk. The revision read then took 4.5 ms and the
corpus read 7.6 ms, cold. Row 623 was deleted by id on November 2 at 00:31:45 UTC,
after a script holding the row had re-checked that no build or DDL was running and
that every index was usable. At the next tick an identity replica recorded all five
waiting migrations in a quarter of a second, and both replicas ran the
post-migration hook. Nothing was rebuilt: the index files kept their sizes. The
refusals stopped, and no statement timed out in the minutes after.

**Not verified, and not fixed.** The runner's changes take effect in the engine
release after 0.31.11 and have not run on production, so until then a build past the
deadline can strand the lock again.
[The runbook](../../public/operate/env-vars.md#database-tuning) covers a lock left
behind. `MemqlMigrationLockStuck` reaches nobody on production yet: that cluster has
no prometheus-operator.

A page of the owner's feed still
visits each version of the runs on it, so a page costs its runs times their
versions. That is bounded, and no longer the history. `workSignedRunsForOwner`
(the procedure reuse sweep) stays on the owner lookup: its status term can
reject what a walk finds. The same sweep's `workAutomationStepsForOwner` and
`workGoalsForOwner` read concepts with no owner index at all, so bounding the
run read alone would not let the sweep finish.

## Personal work history follows the current goal and run (2026-12-05)

The directory checks the caller's current access to each goal before looking
up its attempts. A selected goal, linked calendar IDs or a local date range
narrow that set first. A caller-scoped surface receipt can supply the goal's
opening time. Otherwise the first retained goal version supplies it.

Run references may be bare or qualified and a run may move between goals or
owners. A complete lookup key finds candidate IDs and version timestamps
through its covering index. During a refill the retained goal-reference index
supplies the same candidates. Each candidate must pass the concept, owner and
row gates and have no later version. Attempt ordering uses its first retained
version. [Database regression](../../../component/memql/personal_work_db_test.go)

## A run's trace is read only by whoever may read the run (2026-11-29)

`workTrace` (`integrations/worktrace`) reads every version of a run, its steps
and its observations by run id in raw SQL, without gating any of them: a
trace with holes reads as "this never happened" (the staged-data ruling in
`reader.go`). Until the client approval work (step 1, Task B2) it asked
nothing else, so anybody holding a run's id read its whole trace, whoever's
run it was and whichever account it was done in.

- **Path.** Every call reads the run's newest row first and asks the
  per-row gate (`PluginContext.AdmitSourceRow`: the run's composite owner
  tier and the client boundary). It asks about the newest row because every
  engine read of the run is decided by that row. Gating every version would
  let an older, admitted version answer for a run the caller may no longer see.
- **Refusal.** A run the caller may not see gets exactly the answer an
  unknown id gets, an empty trace. A "forbidden" reply would confirm that
  the id exists.
- **Kept.** Once the run is admitted, its history is still read whole and
  the per-version events are not gated. The steps and observations belong to
  the run (`@belongsTo(account, via="runId")`).
- **Fallback and stop.** The plug-in refuses to construct without
  `AdmitSourceRow`, and the handler refuses a call when it has none. Nothing
  is retained between calls.
- **Regression.** `TestATraceIsReadOnlyByWhoeverMayReadTheRun`
  (`integrations/worktrace/trace_db_test.go`). Unverified: the SDK callers
  (`sdk/go`, `sdk/ts`) have not been run against a live cluster.

## The migration lock is the migration session (2026-11-25)

**Trigger.** Production's migrations stopped a third time during the 0.31.40 roll,
after 2026-09-26 and 2026-10-30. Identity replica `identity-65888dcfb-z9bzd` held
lock row 16971 when its process exited at 01:39:30Z ("database did not become
ready before engine init: context deadline exceeded"). Its CREATE INDEX for
`20261119120000` ran on server-side; writes on every pod failed with `lock timeout`
from 01:40 to 01:48Z while it finished. Both replicas then refused every attempt
and reported "the migration lock has outlasted any attempt". Four migrations waited
until an operator built six indexes by hand and deleted row 16971 at 02:14:48Z.

**Two causes.**
- *The lock.* bun's lock is a row in `bun_migration_locks`: `Lock` is a try-INSERT
  and `Unlock` a DELETE by `table_name`. A row lasts until something deletes it, and
  a process that ends without running its deferred `Unlock` (`os.Exit`, SIGKILL, an
  OOM kill, a lost node) leaves it forever. memql#6419 stopped the runner keeping
  the row on purpose after a build; nothing could stop a dead process keeping it.
- *The trigger.* `app/engine.go` waits a fixed 30 s for the database's `Ready`.
  `Database.Start` runs the first attempt synchronously in `prepareForRun`, before
  that wait begins, bounded by `MIGRATION_TIMEOUT_MS` (180 s on production's
  identity). When it deferred, the run loop's first ping ran a second attempt
  before `markStarted`, and the engine's 30 s ran out in the middle of it. The
  ledger dates it: the first attempt ran 01:36:00 to 01:39:00 (it recorded
  `20261117120000` at 01:38:41 and deferred inside `20261118120000`); the second,
  a new migration group, took row 16971, recorded `20261118120000` at 01:39:06,
  started the open-room build and was ended at 01:39:30.

**Chosen path.**
- *The lock is the session* (`component/database/migration_session.go`). An attempt
  runs every statement on ONE database session and holds the migration lock, a
  session advisory lock keyed by the schema bun's tables live in, on it. The
  session's pool can never open a second connection (`migrationSessionConnector`),
  so the backend holding the lock is the backend that ran the attempt's work. It
  releases the lock only by unlocking or exiting: at once when the process ends
  with the session idle; when the statement ends, when a cut-off statement still
  runs, so nothing overlaps the orphan and nobody releases anything; at the end of
  a normal attempt. The session dials the direct endpoint when one is configured,
  because a transaction pooler would spread its statements over other backends.
- *No driver read deadline on the session.* Every statement it sends carries a
  context deadline instead: the attempt's, the ledger's (now the attempt's plus
  five seconds) or a cleanup's. pgdriver's 10 s default would cut every long
  build, and with no second connection a cut ends the attempt.
- *A fence keeps engines that lock by row out.* 0.31.40 and earlier know only the
  row. While the session lock is held, the attempt also writes bun's row with a
  NEGATIVE id (`-nextval` of the table's sequence), which no older engine's row can
  carry, so an older replica's `Lock` fails on the unique key. An attempt holding
  the session lock that finds a negative-id row knows its writer's session, and
  every statement that session ran, is over, and clears it. A positive-id row is an
  older engine's: refused, reported once stuck, and released by the runbook, as
  before.
- *This node's own statement is waited for.* An attempt that finds the lock held by
  a backend this process's migrations ran on (pid and backend start) waits for it
  within the attempt and defers if the attempt ends first, which keeps
  `memql migrate` progressing. Any other holder refuses at once, as bun's try-lock
  did, so a starting replica never spends an attempt waiting for a sibling.
- *Startup does not wait on a second attempt* (`startupPing`,
  `component/database/database.go`). The run loop's first ping runs no pending
  attempt when the attempt `Start` just ran reached the database; the next tick
  resumes after `Ready`, while the engine starts, as a replica refused by a
  sibling's lock always has. A first attempt that never reached the database (a
  node started before Postgres) still migrates before `Ready` (memql#3879).
- *The stuck watch keys on the holder.* The ERROR and
  `memql_database_migration_lock_held_seconds` count only a stalled holder: a
  session connected but running no statement (a process that stopped migrating
  and kept its session; restarting it releases the lock) or a positive-id row. A
  holder running a statement starts the clock again, so the gauge keeps the
  meaning memql-znas's release gates read it by: migrations stopped until someone
  acts. A dead replica's eight-minute build no longer reads as stuck.

**Invariants.** At most one attempt among this engine's replicas holds the lock; no
statement an attempt started runs while another attempt holds it; the lock never
outlives the server-side work of the attempt that took it.

**Rejected.**
- *The lock on a dedicated holder connection* beside a pool that runs the
  statements: the holder dies with the process while an orphaned statement on
  another backend runs on, so the next attempt overlaps it. A shared lock on every
  working connection closes that, but database/sql retries a dead connection on a
  new one, which then runs a statement holding nothing.
- *A lease row with an expiry and a heartbeat:* a clock and a renewal loop, and it
  still cannot say whether a dead holder's statement is still running.
- *Clearing old rows after a timeout:* the row names no holder, which is why it was
  kept on purpose.
- *A longer engine-init wait:* it hides the second attempt instead of taking it off
  the readiness path, and the startup probe bounds it anyway.

**What survives a retry, a pause or a replica change.** Only the ledger, the fence
row and the server's lock are shared. A restarted process has no claim on its
predecessor's statements (`migrationBackends` is per process), so it is refused by
them like any replica until they end. The fence is temporary: written per attempt,
deleted at a normal end, cleared by the next attempt otherwise. A failed or
deferred attempt records an error, so no post-migration hook runs behind it.

**Known limits.**
- A session whose backend is ended from outside while its process lives
  (`pg_terminate_backend`, a server restart or failover) or sits idle five minutes
  (`idle_session_timeout`) loses the lock; the attempt can then touch the database
  no more and fails. Post-migration hooks run on another pool, so a session lost
  during them leaves them running beside the next attempt. They are short and
  idempotent.
- With `MIGRATION_TIMEOUT_MS=0` a statement's read has no bound but TCP keepalive.
- `memql migrate` still fails at once when another engine's session holds the lock,
  as it did when another engine's row did.
- A database with no DSN or migration connector (a custom `WithSQLOpener`, tests
  only) runs no migration (`errNoMigrationSession`) rather than one over a shared
  pool.
- A build still blocks writes to the chunk it scans. That, not the lock, is why
  writes failed from 01:40 to 01:48Z, and this change does not touch it.
- Not run on production yet: it ships in the release after 0.31.40. During that
  rollout the 0.31.40 replicas lock by row; the fence keeps them out, and a row one
  of them strands still needs the runbook.

**Regression evidence.** `TestAHolderKilledMidBuildIsRecoveredOnceItsStatementEnds`
(`component/database/migration_lock_killed_holder_db_test.go`) runs a replica in a
child process and SIGKILLs it while its CREATE INDEX waits on a writer's lock, then
pins no overlap while the dead holder's build runs and recovery with no operator
once it ends. On 0.31.40's runner it failed with the 23505 refusal production
logged. In `migration_lock_db_test.go`,
`TestAnIndexBuildThatOutlivesItsAttemptHoldsTheLockUntilItEnds` covers the build
(the fence, a refused sibling, this node waiting for its own build),
`TestMigrationReadTimeoutRetainsLockWhileBackendRuns` a plain statement, and
`TestASessionHolderIsReportedStuckOnlyWhileItRunsNothing` with
`TestALockThatOutlastsAnyAttemptIsReportedAsStuck` the two halves of the stuck
report. `TestReadinessDoesNotWaitForASecondMigrationAttempt` and
`TestReadinessWaitsForMigrationsWhenNoAttemptReachedTheDatabase`
(`migration_retry_test.go`) pin the startup rule; the first fails with the old
rule restored. `TestAMigrationSessionNeverOpensASecondConnection` and
`TestACutCollapseStepOnTheMigrationSessionDefers` (`migration_session_test.go`)
cover the connector and the readiness collapse on it. The database cases need
`MEMQL_REQUIRE_DB=1`. [The runbook](../../public/operate/env-vars.md#database-tuning)
says what an operator sees and does.

## A read since a watermark collapses only the versions since (2026-11-08)

A read returns each row at its latest version, and the key enumeration
(`latestScanKeys`, `component/memql/latest_scan_keys.go`) collapses a concept's
versions to their latest before the filter runs. A read bounded by
`row.createdAt >= <since>` therefore paid for the concept's whole history, and
the email statistics walk makes that read for each source every five minutes.
On 100,000 versions of 50,000 deliveries over 60 days, a steady-state page
(since five minutes ago) read 101,620 index entries and probed 51,591 payloads
to keep 648 rows: 1,106 ms at the `timescaledb-ha` default planner settings and
1,099 ms at production's.

**Chosen path.** `latestScanLowerBounds` pushes the bound into the enumeration,
which then collapses only the versions at or after it: the same page took 15.8
and 16.3 ms and probed 643 payloads. Only one shape is taken: a top-level AND
conjunct `createdAt >= X` on the intrinsic, with X a plan constant (an argument
or a literal, already folded by argument expansion), compiled by the filter's
own `compileCreatedAtComparison`. Every other shape enumerates byte for byte as
before:
- a term under OR or NOT, or inside a relationship;
- a comparison against a field, or any other operator;
- the payload lookup path, and the newest-first walk.

The pushdown is exact. A row whose true latest version is at or after X has
that version among the versions at or after X, and no newer version can be
before X. `latestMatchingNodes` still re-reads the true latest version.

**Rejected.**
- Walking the source in 24-hour `since`/`until` windows. A window cost what a
  page cost, 1.07 to 1.09 s whether or not it held rows, because the bounds
  applied after the collapse.
- Pushing an upper bound. It is not exact without a true-latest check of its
  own: collapsing the versions before Y returns an older version of a row whose
  latest is later.
- Pushing `>` as well. It would be as exact as `>=`, and is left out to keep
  the change to the one shape the walk writes.

**The production-plan class** (the walk's 2026-11-01 lesson above: a plan
measured at `random_page_cost` 1.1 over three chunks is not production's at 4
over ten).
- The bound is a constant on the hypertable's partitioning column, so
  TimescaleDB excludes the chunks before it while planning, at any cost setting.
- The planner has one new choice, and both answers cost the range: the covering
  `(concept, id, createdAt DESC)` index in DISTINCT ON order, or the retention
  index `(concept, createdAt, id)` from the bound followed by a sort.
- At production's settings over ten one-day chunks it took the range and the
  sort: one chunk, 230 entries, 48 payloads, under a millisecond.
- A first run, since four hundred days back, plans and costs as before.

**Tests.**
- `TestLatestScanKeysPushesOnlyATopLevelCreatedAtLowerBound` pins the trigger,
  and that every other shape's SQL is unchanged.
- `TestLatestScanLowerBoundReadsOnlyTheVersionsAfterIt` runs at production's
  planner settings over ten chunks. It pins the rows, the chunks, the entries,
  the size of the sort and the payload reads, and that an OR shape is not
  narrowed.
- The `written-since*` and `not-written-since` cases in
  `test/conformance/2026/expr/queryFilter/` carry a `history`, which the
  differential lane writes as versions. The lane fails when the bound is pushed
  from under an OR or a NOT, or as `>`.

**Still open.** A first-run backfill still costs about 1.1 s a page per 100,000
versions of a source, the collapse it always had. The bound excludes nothing
there.

## A read of one row is scanned through the latest-node function (2026-11-29)

Production's database was CPU-saturated on 2026-11-29 with almost no user
traffic, and for reads of one row the cost was planning, not execution. A named
by-id read (`emailConnectionStateById`, `clientAccountById`, `workRunById`)
built the latest-key form: `latestScanKeys` and a LATERAL payload probe, each
of which names the hypertable. The engine sends every statement with
its values inlined, so PostgreSQL planned that statement from nothing on every
call, across every chunk and every index of every chunk (14 chunks and 45
indexes there). Measured read-only on production for one
`v1:email:connectionState` row: 4.1 to 5.5 ms a read on a connection that had
planned it before, against 1.3 to 2.5 ms through `memql_latest_node`. The owner
approved building this the same day. Operator view:
[database-platform.md](../../public/operate/database-platform.md#reads-of-one-row-reuse-a-plan).

**Chosen path.** `latestPointScan` (`component/memql/latest_scan_point.go`)
builds the scan as `FROM public.memql_latest_node(<id>, <asOf>) AS mn WHERE
<the whole compiled filter>`, with the declared order, the keyset predicate and
the limit above it as before (`executeCombinedFilterQuery`). The statement
names no table, so it plans no chunk. Inside the function (migration
`20261127020000_latest_node_read`) the key read keeps one generic plan on the
connection, made again only when the hypertable changes under it (a new chunk,
an ANALYZE, an index), and the payload read is planned with the row's own
instant, so TimescaleDB plans the one chunk that holds it.

**The trigger, and only it.** A top-level AND conjunct `concept == C` beside a
top-level AND conjunct `id == X`: the terms `latestScanTerms` already reads for
the key enumeration. Every other read builds the statement it built before,
byte for byte:
- an id under OR or NOT, an inequality, an id inside a spec body;
- a membership (`id in [...]`), one id included, and a read of several ids;
- two equalities that name different ids (such a read returns nothing either
  way);
- a read with no mandatory concept.

**Why it returns the same rows.** The function yields row X at its newest
version across `"MemoryNodes"` and `memory_liveness`, at or before asOf when
the read has one, for a liveness concept and a plain one alike. The whole
compiled filter runs on that row in the same statement: the concept, every
payload term, the row-authorization terms and the staged-data conjunct. A
latest version that stopped matching (renamed, archived, moved to another
concept, staged, another owner's) is refused by that WHERE clause, which is
where the key enumeration's recheck used to refuse it. `latestMatchingNodes`
still reloads and rechecks what the scan returns.

**Before the lookup.** A read that pins one row and also requires a payload
term a lookup index serves (`latestLookupKeys`) is still one row: it is read
through the function and the term is judged on that row. The lookup would find
the same id from its index and then probe the hypertable twice more. The
newest-first walk and the Library scan decline every read that carries an id
term, so their precedence does not meet this one.

**Rejected.**
- Routing a membership of one id, or joining `unnest(ids)` to the function for
  several. Both are correct. Lists were left on the enumeration so that this
  change has one trigger, and a one-member list is what the tests read as the
  path every by-id read took before.
- Skipping the true-latest reload for a row the function returned. That row is
  already the latest at the scan's snapshot, so the reload is a second round
  trip of the same function (about 0.3 ms locally). It is kept because the
  staged co-gate and the in-process recheck are written against it; removing
  it is a change to `latestMatchingNodes` with its own tests.

**The production-plan class, and the function's key read.** A read by id is
also how a caller asks whether a row exists, so the function now answers for
ids nothing was written under and for rows last written long ago. Until this
change it ran only for ids a scan had already found. Its key read, as migration
`20261127020000` wrote it, was `ORDER BY "createdAt" DESC LIMIT 1`: the shape
TimescaleDB plans as an ordered walk of the chunks costed by its first chunk
alone, which on 2026-11-12 read a 5.5 GB chunk through its `createdAt` index
for a row about to be created and stopped an installation's pipeline runs
(`88159e2e7`, `versionsOfOneID` in `component/memql/executor.go`). An
independent review of this change found the function still had that shape.
- **Chosen path.** Migration `20261129030000_latest_node_read_by_id` gives the
  key read the shape the engine's other newest-version reads took then: the id
  matched with `= ANY` and sorted first. Ordered append needs the time column
  first, so it is ruled out, and PostgreSQL's own merge probes every chunk
  through an index the id leads, whatever the statistics say. The answer is the
  same instant.
- **What it costs.** One probe per chunk on every call, where a walk stops at
  the first chunk holding the id. At 20 chunks the scan touched 181 buffers
  against 104 and took the same 0.35 ms; at 54 chunks 317 buffers and 0.5 ms
  against 104 and 0.46 ms. It also takes one index entry per chunk, where one
  plan of the old shape sorted every version of a busy row (49 buffers for 401
  versions over five chunks, 21 now).
- **What was not reproduced.** Locally the old key read never read a chunk
  whole. In a fixture with that outage's ingredients (long ids, a busy row, a
  quiet newest day, and the same with a busy newest day never analyzed) it kept
  its id-led probes, with ordered append on and off: 15 buffers for an id with
  no version, 120 for a row whose one version is in the oldest of five chunks,
  against 1,257 pages for one full day. What it did there was plan as the
  ordered walk. The migration removes the plan class, not a failure seen here.
- The key read's plan lists the hypertable's chunks as they were when it was
  made, and a new chunk is where every new version lands once time moves on.
  Creating a chunk invalidates the plans that name the hypertable, so the next
  call plans again: a connection that had cached the plan returned a version
  written into a chunk created afterwards from another connection.
- Production's statistics were not consulted for this change. The plan above is
  the one PostgreSQL chose for the local fixtures.

**Across replicas.** The function is STABLE: its two reads share the calling
statement's snapshot. A connection keeps plans between calls, never row values,
and nothing is kept in the engine process, so a read made after another
replica's write committed returns that write. The result cache sits above the
scan and is unchanged, as is `ContextWithFreshRead`, which bypasses it.

**Measured** (local, one-day chunks, 44 indexes, production's planner settings;
`todoById` for a row with fifty versions a day, read by its owner past the
result cache, on the tree before this change and on this one, one after the
other). Scan is the scan statement's planning plus execution on a connection
that had run it before; whole read is the median of 201 on one connection.

| Chunks | Scan, before | Scan, after | Whole read, before | Whole read, after |
|---:|---:|---:|---:|---:|
| 16 | 4.1 ms | 0.3 ms | 5.4 ms | 1.5 ms |
| 20 | 4.8 ms | 0.35 ms | 6.5 ms | 1.5 ms |
| 54 | 26 ms | 0.5 ms | 28 ms | 2.0 ms |

The scan read 1,972 buffers at 20 chunks before, nearly all of them the
planner's, and 181 after. The first read on a new connection builds the
function's plans: 23 to 25 ms at 20 chunks, against 24 to 25 ms for the
latest-key form's first plan there. The figures recorded on production were
86.8 ms for the function's first call and 33 ms for the form it replaces, so
there a pool that opens connections often may pay more at each one than it
did; the request pool keeps four idle since `6069fc3f6`.

**Tests** (`component/memql/latest_scan_point_db_test.go`; the database cases
need `MEMQL_REQUIRE_DB=1`). Each case reads the equality and the one-member
list, holds both to rows written out by hand and each to its own scan
statement.
- `TestSingleIdReadReturnsTheLatestVersionThroughTheFunction`: a plain concept,
  a payload term the latest version fails, a row that left its concept, an
  absent id, asOf, the page forms, and a version written after a read.
- `TestSingleIdReadSeesTheObservationNewerThanTheVersion`: a liveness concept.
- `TestSingleIdReadRefusesAStrangerInTheScan` and
  `TestSingleIdReadWithholdsAStagedConceptInTheScan`: the refusal happens in the
  scan statement, which is the only statement such a read issues for the row.
- `TestSingleIdReadWithALookupTermIsStillOneRow`: the lookup precedence above.
- `TestOnlyAMandatoryIdEqualityPinsARead`: the trigger, and the shapes that
  must not pin.
- `TestTheMeasuredByIdQueriesScanThroughTheFunction`: the four named queries
  the production measurement named, read as the engine's own code reads them.
- `TestSingleIdReadPlansNoChunkOfTheHypertable` and
  `TestSingleIdReadOfAnAbsentOrOldRowProbesEachChunk`: the plans, at
  production's planner settings.
- `TestSingleIdReadSeesAChunkCreatedAfterItsPlanWasCached`: one connection,
  its plan cached, and a chunk created from another.
- `TestTheLatestNodeFunctionProbesEveryChunkByItsId`: the function's key read,
  taken from the installed function and planned as it plans there, held to
  what `TestNewestVersionReadsOfOneIDDoNotDependOnOrderedAppend` holds the
  engine's other newest-version reads to, on two layouts. It fails on the key
  read migration `20261127020000` installed.
- `TestLatestPointIDIsOnlyAMandatoryEqualityOnTheId` and
  `TestLatestPointScanCallsTheFunctionWithItsValues`
  (`latest_scan_point_test.go`) need no database.
- `TestFreshReadSeesAnotherReplicasWriteThisNodesCacheHasNotHeardAbout` reads
  `todoById`, which takes this path, through the result cache and past it.

**Still open.**
- The effect on production can be measured only after the release that carries
  this, with the reads in
  [database-platform.md](../../public/operate/database-platform.md#measure-query-latency-before-increasing-resources).
- The reload (`loadLatestNodes`) is now a second call of the same function for
  the same row. Removing it for a row the function scan returned would leave a
  by-id read one statement.
- The key read probes every chunk on each call. `"MemoryNodes"` gains a chunk
  every four weeks, so that grows by one probe a month.
- Other small reads still plan the hypertable on every call, and none is
  changed here: a one-member list; the relationship lookups
  (`executeFilterQuery`, an `id IN (...)` of one id when a row has one
  relative); and the group-membership read (`activeGroupIdsForUser`) that
  `planCacheSignature` makes for the cache key of a raw query string, and by
  the code of a query over a concept with an account tier. Measured for a raw
  query string: it is issued on every execution, the result cache answering
  or not, and took 2.0, 2.4 and 12 ms at 16, 20 and 54 chunks locally.

## The database measures its own planning cost (2026-11-29)

The saturation of 2026-11-29 (the section above) had to be reconstructed by
hand: nothing measured planning, indexes per chunk or connection churn, and
engine 0.31.40's 17 lookup indexes reached production four days earlier with no
measurement of what they did to every read. The owner approved "a scheduled
self-check that reports and alerts" and "a build gate", after being advised
against a system that adds or drops indexes by itself. Record:
`docs/superpowers/specs/2026-11-29-database-self-check-design.md`; operator
view: [database-self-check.md](../../public/operate/database-self-check.md).

**Chosen path.** The measurement is the engine's: `component/database/selfcheck`,
scheduled on the identity node only (`app/database_selfcheck.go`, called from
`build_identity.go`), ten minutes after start once migrations settle and daily
at 05:10 UTC. It logs each reading and exports it on identity's `/metrics`
(`component/metrics/database_selfcheck.go`); an installation's monitor routes
it. The ZNAS monitor (memql-znas `database-health`) adds the database pod's CPU
and the before and after of an install, and posts to the owner's Discord.

- *Why the engine and not the monitor.* The engine knows its schema, its reads
  and which indexes are rare by design, and holds the credential; the monitor
  holds no SQL credential by design and exists on one installation. A copy of
  the yardstick or the rare list in the monitor would drift from the engine.
- *Why identity.* It migrates, so its start after an install is the reading of
  the new release; it runs on every installation; the monitor already reads its
  `/metrics`. `TestOnlyTheIdentityNodeRunsTheDatabaseSelfCheck` holds it there.
- *Why no lease.* Each identity replica measures on its own session and exports
  its own reading, and the monitor takes the newest. A lease would be a row or a
  held session for a read-only minute a day.
- *Why a fixed yardstick.* The statement is the latest-row read the
  investigation timed on production, so a before and after of an install
  compares one statement and the first production reading compares with that
  day. The engine's current SQL is the build gate's to hold
  (`component/memql/planning_budget_db_test.go`).
- *Why buffers beside time.* Planning time is wall clock and rises with the
  contention it is part of; warm planning buffers are a count, identical on
  every run for a given schema, which makes them the gate's exact measure and
  the monitor's before-and-after.

**Read-only, and what survives.** Every statement the check sends is in a
read-only transaction of its own, with a 5 s statement timeout, a 2 s lock
timeout and its application name set by `SET LOCAL`: a session-level setting
would, behind a transaction-mode pooler, stay on a backend other clients get
next. The session is closed when the reading is done. It writes no row, so the latest reading lives
in the identity process's memory: a restart exports nothing until the next
reading. What survives an install is the monitor's: it keeps the last reading
under each engine version in its Event. Nothing in the check, its metrics or
its alerts changes an index, a setting or a row.

**Unused indexes, conservatively.** An index is named unused only with no scan
on any chunk copy, statistics and index both at least seven days old (the age
proven by object id order against a chunk created at least seven days ago),
every copy matched by name, no constraint enforced, and not rare by design
(`selfcheck/rare.go`, one entry: refresh-token reuse detection). The rest are
listed unjudged. TimescaleDB's own catalog is not read: its columns changed
between 2.27 and 2.29.

**Regression evidence.** `component/database/selfcheck/selfcheck_db_test.go`
(the whole check as a non-superuser on a read-only session, the yardstick
planning every chunk, the unused-index judgement, the rare list naming real
indexes, connection counting); `selfcheck_test.go` (thresholds, schedule,
parsing); `component/metrics/database_selfcheck_test.go`;
`app/database_selfcheck_test.go`; the gate and its proof that seventeen more
lookup indexes break its budgets.

**Not verified.** Nothing ran against production; its first reading is the
first production evidence. `pg_stat_statements` was read only in its absent
states; the available path has unit coverage of its arithmetic and no database
test, because no test database preloads the library.

## Lookups by a payload field read one shared table; "MemoryNodes" keeps 13 indexes (2026-11-29)

**Trigger and evidence.** Production's database was CPU-saturated on
2026-11-29 largely by planning: every read of `"MemoryNodes"` is planned
against every index of every chunk, 14 chunks times 45 indexes, and 29 of the
45 were partial lookup indexes that let one feature find rows by one payload
field (engine 0.31.40 alone added 14 for calls, and the database node went
from 40-45% to 64-82% CPU). Measured locally on a production-shaped copy,
planning a read by id took 2.28 ms with the 45 indexes and 0.75 ms with the
13 left. The owner chose the fast path of the design record
(`docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md`):
everything at install, no waiting days and no go-ahead along the way, and no
data deleted. Operator view:
[database-platform.md](../../public/operate/database-platform.md#memorynodes-lookups).

**Chosen path.** 27 lookups read `memory_lookup` (one entry per stored version
per key, 32 keys), kept by row triggers on `"MemoryNodes"` in the version's own
transaction (migration `20261129040000_memory_lookup_table`). The lookup job
(`component/database/memory-nodes/lookup_table.go`), on one node at a time
under a lease, drops five indexes nothing needs, fills and checks every concept
and marks its keys ready; once every key is ready and every running node has
advertised, a one-way switch turns on (the reader handshake of liveness and
account stamping); a minute later the job drops the 27 indexes. The read
(`lookupPlace`, `component/memql/latest_scan_lookup.go`) uses the index until
this node has read the switch as on, the table after for a ready key, and the
whole concept for a key being refilled. Every node copies the switch every
five seconds and before it serves (`component/memql/lookup_table_runner.go`).

**Why the rows are the same.** The table holds what the partial index held:
every version that carries the value, under the same condition. The read takes
only candidate ids from it and reads each at its latest version, where the
whole filter, row authorization and the staged-data gate included, decides.
Two fine-grained terms are intersected by id, which can only add candidates.

**Kept as indexes.** The work journal and the sign-in session lookups. Seven
hand-written statements read journal versions exactly (retention's delete
guards among them), and the revocation check let a request through when it
found no row; a missed entry there would be a wrong answer, not a slow one.
(Since 2026-12-01 the revocation check reads the session by the id its token
carries and no longer uses this lookup. Logout still does, and a missed entry
there leaves a session unrevoked, so the index stays.)

**Rejected.** Keeping the indexes and merging chunks (no help for writes or for
index builds that strand rollouts, and it erodes); a table of each row's current
value only (writers of one row would contend, deletes of a latest version need
the main table, asOf could not use it); one generic expression index (still one
per chunk, a GIN that cannot return ids in order, and every new lookup a
rebuild); the cautious rollout (seven days, compare-then-switch, holds), which
the owner rejected for an installation with no users yet.

**Fallback and stop conditions.** A step that fails drops nothing: keys that
are not ready keep the switch off and reads on the indexes, and the job retries
after a minute. Missing or disabled lookup triggers on the table or any chunk
(a trigger enabled for replica sessions only counts as disabled) send every
ready key back to filling, so lookups read whole concepts rather than a table
that gets no entries, and pause the job with an error; with the triggers back
the job refills every key by itself. A `TRUNCATE` of `"MemoryNodes"` does the
same, because converting a plain table to a hypertable truncates it while its
rows survive in the chunks (measured, TimescaleDB 2.29.0). A drop waits at most
500 ms for each lock, since every read and write of the table waits behind it;
one that times out holds every drop 30 s, so a long transaction on the table
costs one short pause per backoff, not one per step. A drop that fails
otherwise sets that index aside for ten minutes and the job goes on, so one
index never stalls the fill or the daily check. A refill (operator page)
bumps a key's generation, so a pass that began before it cannot mark it ready
(nor report that it did), and it never empties the table first: a node reads a
key as ready until its next reading of the switch after it is marked, so the
fill adds and removes entries per stored version instead, and entries of
versions that are gone take a separate delete.
Retries and replica changes keep nothing in memory that matters: a node that
takes the lease starts the unfinished concept over, and entries are keyed by
their content. The daily check reads the last two days' versions and repairs
what is missing or extra (`memql_lookup_table_repairs_total`). A node that has
never read the switch retries at every tick after a failed reading, since its
lookups go to indexes that may be gone; one that has read it waits a minute.

**Invariants.** No row of `"MemoryNodes"` is deleted or rewritten. No index is
dropped while another session builds one on the table, or before the switch
has been on for a minute. A new lookup is a key, never an index:
`TestMemoryNodesCarriesOnlyTheReviewedIndexes` fails the build on any index
outside the 13 reviewed.

**Tests.** `component/database/memory-nodes/lookup_table_test.go` (the lists);
`component/memql/lookup_table_test.go` (where a lookup reads, the statement);
`component/memql/lookup_table_db_test.go` (the migrated keys, every trigger
case, every key read three ways latest and as of a moment, a key being refilled,
the gate); `component/database/lookup_table_job_db_test.go` (the job end to end
on a scratch database: drops, fill, check, switch, exactly the 13 indexes left,
the daily check, a refill, a pass that began before a refill, a drop that waits
for its lock, a drop that fails, the lease, missing and replica-only triggers, a
truncate); `component/memql/lookup_table_runner_db_test.go` (the first reading
before the node starts, the handshake, the retry of a node that never read the
switch). Undoing each fix of the review made its test fail (checked once by
hand).

**Not verified.** Nothing on production or on TimescaleDB 2.29.1. The suites
ran on 2.27.1 (the local server), and the lookup and compression tests also on
2.29.0, the pipeline's database image. Not verified either: two engine replicas
over one database for the switch itself; the fill's duration on payloads of
production's size (estimated in minutes from one earlier index build there); the
plans that replace the five dropped indexes, measured on the local copy only; a
session that switches triggers off writing a keyed row (only the daily check,
within two days, or a refill would repair it).

**Known limitation.** A fill or check batch reads its versions in one snapshot,
so a version deleted or rewritten in place by a commit landing during that
statement can get back an entry its trigger just removed. The entry changes no
answer, because every candidate is read again at its latest version, but a
check counts it as a repair (a Warn line and `memql_lookup_table_repairs_total`)
and an entry of a deleted version stays until the operator page's delete
removes it. Row locks on every version read would close it at the price of
writing every page the fill reads, so it is documented rather than closed.

## Pipeline AI is off until the owner turns it on (2026-10-29)

The owner decided that a pipeline should mostly run by itself: AI review and AI
failure diagnosis are off by default, with a switch for each in Pipelines >
Settings > AI. Connected workflow:
[pipelines.md](../../public/operate/pipelines.md#ai-review-and-failure-diagnosis-are-off-until-you-turn-them-on).

- **Where the switches live.** The global variable `MEMQL_PIPELINES_AI`
  (`pipelines.AISettingsVariable`, `component/pipelines/ai.go`), JSON
  `{"review": bool, "diagnosis": bool}`. The OS
  saves it through `pipelinesAISettingsSave`
  (`component/pipelinerun/settings.go`, 2026-11-12): the engine writes the
  variable's row (`var-global-memql-pipelines-ai`, or the active row already
  carrying the name) for a holder of `execute app:pipelines/settings`, because
  a variable's row is written by a cluster owner or by stamped server code
  (`component/memql/platform_variable_write_guard.go`). The weekly security
  scans switch is saved the same way, through `pipelinesSecuritySettingsSave`.
  Regression tests: `component/pipelinerun/settings_test.go` and
  `settings_db_test.go` (two engines over one database).
- **Read at use, not at run open** (`Deps.aiSettings`,
  `component/pipelinerun/ai_settings.go`). A captured-policy switch would make
  every flip refuse the reviews in flight ("installed independent review policy
  changed", the fence in `independent_review.go`), which cost three pull
  requests a full CI run each on 2026-10-29. Read at use, a flip applies to the
  next review or failure and never to one already started.
- **Off is all-off.** Absent, empty, unparseable, or carrying an unknown field
  reads as both off (`ParseAISettings`, `TestParseAISettingsIsOffUnlessTurnedOn`),
  and so does a node without a variable reader.
- **Review gate** (`runDriver.independentReview`). Off answers what a pipeline
  without a reviewer answers, nothing, so the reviewed workflow returns and the
  run is decided by its steps: no capture, no model, no `MemQL / review` report
  (`TestAIReviewOffLeavesTheRunToItsOwnChecks`, `TestAIReviewOnStillReviews`).
  On, the installed policy's opt-in still decides
  (`TestIndependentReviewNoOptInAndPublicArgumentsCannotStart`).
- **Diagnosis gate** (`reconcileMaintenance`). Off turns the policy's
  `analysis` into `none` with "AI failure diagnosis is off in Pipelines
  settings.", so no goal opens; the policy's own `none` and `human` stand
  (`TestAIDiagnosisOffOpensNoGoal`, `TestAIDiagnosisOffLeavesAHumanDispositionAlone`).
  Recovery's maintenance pass reads the switch again, so a run left `pending`
  while diagnosis was on is decided under the switch as it is when recovered.

The other review and maintenance tests run with both switches on
(`bindTestWorkflow`). Not verified here: the OS toggle against a live cluster.
Known limit: a reader error reads as off and is not
reported on the run.

## A release records vulnerability findings and keeps going (2026-10-29)

The 0.31.8 release run (tag `v0.31.8`, `f19b3db57`) failed
`vulnerabilities.npm-vulnerabilities` on a moderate advisory for `vite` 6.4.4 in
`editors/browser`, published after its pull request's checks passed. The gate
fails on any advisory, a re-run cannot pass, and a release tag never moves, so
one advisory cost a new version and a full release run. The owner decided that
releases should flag findings, not fail on them.

- **Chosen path** (`memql-package.yaml`, the `vulnerabilities` stage). On
  `MEMQL_EVENT=release`, `go-vulnerabilities` turns govulncheck's exit 3
  (findings) into a warning, and `npm-vulnerabilities` runs
  `scripts/ci/npm-audit.py --report-only`. Both still run and keep their reports
  as artifacts, so a candidate pins the same evidence as before.
- **Invariant.** Only findings are relaxed. A scan that could not run or whose
  report cannot be read still fails the release (govulncheck's other exit codes;
  `--report-only` fails on an invalid report), so a broken scan can never look
  clean. Every other event still fails on findings, which keeps fixing an
  advisory a pull request's job.
- **Rejected for now.** Skipping the stage on releases: today's candidate
  workflow refuses a release whose steps were skipped for any reason but
  `pipeline_not_affected` or a proven `pipeline_passed_earlier`, so a skip would
  block the candidate rather than save time. A release now reuses its pull
  request's checks on the same tree (see
  [A release reuses the run that tested its tree](#a-release-reuses-the-run-that-tested-its-tree-2026-10-29)),
  and these scans stay out of that: they declare their reports as artifacts, and
  advisories change daily.
- **Tests.** `TestEngineSecurityScansDoNotTurnFindingsIntoSuccess` pins the
  release-only relaxation and that every other event still fails;
  `TestNPMAuditRejectsFindingsAndIncompleteReports` covers `--report-only`
  (findings pass, an unreadable report fails). Not verified here: a live release
  run with a finding.

## An npm advisory with no fixed release can be waived until a date (2026-11-17)

GHSA-fc5q-39xc-vjpf (picomatch ReDoS, high) was widened on 2026-11-17 to every
picomatch release up to 4.0.7, the latest, so no upgrade or `overrides` entry
could clear it. The scheduled scan failed `npm-vulnerabilities` on
`clients/os`, `editors/browser` and `editors/vscode`, and a failed stage skips
the stages behind it, so every run on `main` would have stopped before its
tests. picomatch reached only build and test tools there (vite, vitest,
`@vscode/test-web`): every install path was `"dev": true` in the lockfiles. The
owner chose an expiring exception.

- **Chosen path** (`scripts/ci/npm-audit.py`,
  `scripts/ci/npm-audit-exceptions.json`). An entry names the advisory id, the
  package, an `expires` date, the reason and who decided. A finding is waived
  only while all three hold: an entry names that advisory and that package;
  the date has not arrived (on it the finding fails again); and every install
  path npm reports for the package is `"dev": true` in the lockfile
  (`devOptional` does not count). A waiver is printed as a WARNING and recorded
  under `waived` in the step's `summary.json`.
- **Invariant.** A waiver never covers code that ships and never outlives its
  date. A malformed exceptions file makes the audit incomplete, which fails, as
  an unreadable report does. A finding no entry names fails as before.
- **Rejected.** An `overrides` entry (no fixed version exists); `--omit=dev` for
  the whole audit (it would hide every development advisory, not this one);
  skipping the scan.
- **Stop condition.** Remove the entry once a fixed picomatch is adopted. The
  date forces the decision by 2026-12-01 if none is published.
- **Outcome (2026-12-01).** No fixed picomatch was published. GitHub withdrew
  GHSA-fc5q-39xc-vjpf on 2026-11-18 (`withdrawn_at` is set; the record keeps
  `<= 4.0.7` and no patched version, so the API still looks unfixed). The
  registry reports nothing for picomatch 4.0.7, and `npm-audit.py` reads
  exceptions and their dates only when `npm audit` reports a finding, so the
  entry was already unused and its expiry changed nothing: against the live
  registry every lockfile passed with no waiver, with `--today 2026-12-02` and
  with an empty list. The owner had the entry removed on its expiry date. The
  file ships as `[]` and the mechanism stays for the next advisory that has no
  fix; a re-published picomatch advisory fails the audit until the owner
  decides again.
- **Tests.** `TestNPMAuditWaivesOnlyListedUnexpiredDevelopmentAdvisories`
  (waived; expired on the date; reaching a shipped dependency; an unlisted
  second advisory; a malformed file) and `TestNPMAuditExceptionsFileIsWellFormed`.
  Not verified here: a live pipeline run with the waiver.

## Pipeline capacity selection and spending holds

Only an explicit manifest `placement: pool` asks for shared capacity preference.
The driver's optional `computePlacement` role comes from the captured installed
delivery policy, evaluated with immutable run identity and no native operations.
The bounded result is copied into each step request and included in its existing
execution-definition fingerprint. If an authored clock expression changes that
answer on recovery, the journal refuses divergence before effects. An old snapshot or portable
default grants no cloud fallback; repository code cannot widen the operator's
policy. Dedicated native, image-build and privileged checkout paths keep their
own contracts. Current machine consent and resources remain independent gates.

Version 2 of the operator admission file separates a global new-run pause from
cloud spending. Cost holds can therefore leave eligible Fleet work running.
Workbench reads the live cloud decision again before each command or isolation
probe Job, including a later step in an already-started run. A held attempt saves
its exact queued definition before waiting; a new replica can recover that
positive evidence, while an uncertain dispatch remains uncertain. Existing Job
adoption, settlement and cancellation do not allocate and remain available.
Global waits precede the run clock; capacity and cloud waits after admission use
the existing run ceiling, without spending a command timeout before creation.

`TestSplitAdmissionKeepsCostAndOperatorHoldsSeparate` covers the versioned and
legacy admission boundary. `TestComputePlacementUsesCapturedPolicyAcrossReplicas`
and `TestComputePlacementRejectsUnboundedOrAmbiguousPolicy` cover captured source
and strict output bounds; `TestComputePlacementDecisionIsPartOfPoolRecoveryDefinition`
checks the recovery binding. `TestCloudAdmissionWaitSurvivesReplicaAndLateHold`,
`TestCloudAdmissionDoesNotBlockAdoptionOrCancellation` and
`TestCloudAdmissionRechecksIsolationProbeAllocation` cover the cloud effects.
These source regressions do not establish live Fleet availability, installed
policy activation or a completed Fleet-to-cloud CI journey; those require
separate verification against the selected deployment.

**Activation for the engine's own pipeline (2026-11-05).**
- *Trigger.* The owner saw a push run on 0.31.16 put its checks and tests on the
  cluster, and asked for the Fleet first with the cluster as the backup. No
  manifest step was `pool`, and the installation's resolver still named the
  profile without the `computePlacement` role.
- *Path.* The installation selected its fleet-first profile first (memql-znas
  `e680ccf`: 60 s for Fleet capacity, then cloud fallback, default retries). Then
  `memql-package.yaml` marked 23 steps `pool`: `go-checks`, both vulnerability
  scans, both gitleaks steps, `fuzz`, `os-checks`, the editor and Linux editor-host
  lanes, `utcp-conformance`, `proving`, `gate-inputs`, the ruleset audits, the CodeQL
  analyses and the SBOM. The order matters: under a policy without the role a
  `pool` step is Fleet-only and never falls back.
- *What stays `cluster`, and why.* Release output (images, release files, Cockpit
  release builds, fixtures), so a published artifact is built on the cluster.
  Steps with a repository token or SARIF upload, so no credential leaves the
  cluster.
- *Verification steps may move (decided 2026-11-06,* the owner's "Yes, all three",
  after asking for more checks to run at once). The engine accepts the 20
  `verification: true` steps as `pool` under one rule with two halves. The
  manifest moved them in its own later change, once an engine with this rule ran
  in production: a run is planned by the deployed engine, and before it one refuses a
  verification step that is not `cluster`, so landing both together would leave
  main's push run unplannable and the release that fixes it unreleasable. The
  rule's two halves:
  - *Evidence.* A Fleet pass counts between pushes (same-commit reuse and
    carry-forward have no surface condition) and never for a release
    (`pipelines.InspectReusedReleaseReceipt`, the reusable-verification scope
    bullet above). The alternative, dropping the flag to move them, would have
    cost every push its carry-forward and every release its reuse.
  - *Execution.* A release runs every `pool` step on the cluster
    (`component/pipelinerun` `executionStep`, used by `request`, `runStep`,
    `resumeAttempts` and `continueAttempts`). The plan, the journal and every
    fingerprint keep the manifest's `pool` step, because a fingerprint binds the
    step's placement and a release reuses a push's pass only when their tree
    fingerprints agree; only what the executor is handed and how its attempts are
    retried see the cluster. It hands a cluster step rather than a cluster
    attempt placement, which the executor refuses for a `pool` step when the
    installation's `cloudFallback` is off, and a release must run regardless.
    This covers every `pool` step of a release, not only verification: a
    release's scanner reports and SBOM are its own record too, and a release
    runs once a day, so the Fleet buys it little.
  - *Cost.* A release over a tree its push ran on the Fleet executes those checks
    again on the cluster.
  - *Tests.* `TestAReleaseDoesNotStandOnAPassTheFleetProduced`,
    `TestAReleaseRunsItsPoolStepsOnTheCluster` and
    `TestAPushCarriesForwardAPassTheFleetProduced` (`component/pipelinerun`);
    `TestAVerificationStepMayBeAPoolStep`,
    `TestAReleaseReusesOnlyAPassTheClusterProduced` and
    `TestTheReleaseProofRefusesAPassTheFleetProduced` (`component/pipelines`).
- *Invariant.* A `pool` step carries no credential or image build, and names
  `memoryMiB`: `TestEngineManifestCompilesForEveryOpening` and
  `TestEngineManifestRequiresConsentForMacEditorHosts`, with the reviewed contract
  in `test/fixtures/pipelines/delivery-after-bootstrap.yaml`.
- *Memory, found by the first run (2026-11-06).* `go-checks` ran on CyberPC and
  was killed for memory in `make arch-model`: with no `memoryMiB`, a cluster
  container gets the `memql-pipelines` LimitRange's 4 GiB and a Fleet container
  Cockpit's 2 GiB (`DefaultPipelineContainerMemoryMiB`). Every pool step now
  names `memoryMiB` (4096 where it had relied on the cluster default), pinned by
  `TestEngineManifestCompilesForEveryOpening`. A machine whose
  `pipelines.container_memory_mib` is lower refuses the step before it starts
  (`refused_before_start`), and the pool runs it on the cluster: the Fleet takes
  these steps only once a machine's policy allows their memory.
- *Tools and history, found by the re-run (2026-11-06).* With CyberPC and MSI
  Raider allowing 8 GiB, two more pool steps reached the Fleet and failed on MSI
  Raider. `inventory.sbom` could not find `cyclonedx-gomod`: a Fleet container runs
  as the machine's user with `HOME=/tmp`, so `go install` writes to `/tmp/go/bin`,
  which the image's `PATH` lacks; the cluster runs as the image's user, whose
  `GOPATH/bin` is on it. `sbom` and `go-vulnerabilities` now put
  `$(go env GOPATH)/bin` on `PATH` after installing. `secrets-current.gitleaks`
  timed out three times fetching the repository's full history from GitHub
  (exit 124, 17 minutes), against under two minutes on the cluster, so both
  gitleaks scans are `cluster` again.
- *Service tuning, found by the first push with verification on `pool`
  (3fe2e0ee1, 2026-11-06).* `tests.db-tests#4` failed on CyberPC with
  `too many clients` in `integrations/library`'s `TestDocumentRevisionWorkflow`,
  having passed on the cluster in every earlier run. The CI Postgres image tunes
  itself on first start (timescaledb-tune 0.19.0) from its container: the cluster
  gives a service the LimitRange's 4 GiB, which tuned to 50 connections, and
  Cockpit runs every service with `--memory=2g`, which tuned to 25. The suite
  peaks at 27 to 28: against the same image under Cockpit's limits it failed at
  25 and passed with the limit pinned at 100. The manifest pins
  `TS_TUNE_MEMORY: 2GB`, `TS_TUNE_NUM_CPUS: "2"` and `TS_TUNE_MAX_CONNS: "100"`,
  so both surfaces start the same database, sized to the Fleet's cap
  (`TestEngineManifestPostgresServiceTunesTheSameOnEverySurface`). Raising
  Cockpit's service memory instead would need a Cockpit release and still leave
  the tuning to each machine: the image's tune script drops its cgroup reading
  when the host has less free memory than the limit.
- *Not yet verified.* No release has run since verification steps became `pool`
  (the source tests above are the only evidence for the release rule). The first
  verification steps a push runs under it reuse nothing from earlier pushes, whose
  fingerprints bound `placement: cluster`. Linux container capacity on the Fleet
  is two machines (CyberPC and MSI Raider, 2026-11-06), and Cockpit ran one
  pipeline step per machine at a time (its exclusive `pipeline.lock`) until a
  machine's owner names more ([A machine runs as many pipeline steps as its owner
  allows](#a-machine-runs-as-many-pipeline-steps-as-its-owner-allows-2026-11-06)).
  The cost guard still writes version-1 admission, so a cost hold still stops
  Fleet work too.

Fleet CI owns the host build lock exclusively against workspaces and local
builds. Local model calls take no part in it, by the owner's decision of
2026-11-02. The fleet-first work had a call take the lock shared, so a call
waited for any step on its machine until the call's deadline, a step that started
during a call was refused, and a worker restart during a native step refused every
call until someone reconciled the step. That reached `main` and no machine ran
it: Cockpits up to 0.21.1 run the two side by side. Measured on production over
the 14 days to 2026-11-02, successful local calls that overlapped a step were no
slower than calls that did not: MSI Raider 21 calls at a median of 10.4 s against
48 at 11.2 s, Black MacBook Pro 6 at 6.1 s against 35 at 8.6 s. The slowest call
during a step, 531 s, began five minutes before the step, on a 14,657-token prompt
to `qwen3.8:27b`; the slowest without one, 239 s, was the same kind of call. A
third of the Kraken Desk's calls ran during a step. The headroom checks on each
side are the only limit between the two, and this has not been measured with
several steps on a machine.
`TestAModelCallAnswersWhileAStepHoldsTheMachine`,
`TestInferenceLeaseLeavesTheBuildLockFree`,
`TestARetainedBuildRecordDoesNotRefuseInference` and
`TestPipelineCapacityIgnoresAnInferenceFence` hold it.

Local model calls serialize inference separately and reserve every workspace
slot's full RAM cap. This keeps a goal's model/tool/model cycle
working without treating a live workspace as abandoned or charging host RAM
against a discrete GPU's VRAM. Unlocked retained workspace records still refuse
inference. `TestModelToolModelKeepsSameWorkbench` exercises both managers and
retained files; `TestInferenceReservesEveryWorkbenchSlotWithoutChargingVRAM`
covers the resource boundary.

A runtime's terminal response is separate from answer validity and delivery.
The activity witness clears after confirmed completion even when schema
validation or delivery fails, preserving that original error. Cancellation,
truncation and a reply lost before completion leave the witness fenced until
the time it records: the call's own deadline, at which its request is cut off
(that the runtime then stops is not verified; see below), or 30 minutes after it
began for a context with no deadline (no Cockpit limit bounds a local call, so the bound is chosen). A
fence only success cleared turned one routine cancel into a machine refusing
workbenches and model calls until someone removed the file by hand. A pipeline
step does not read the witness. Past its time the witness reads as absent; a
reader that excludes every writer (it holds `inference.lock`) removes it, and the
workbench, which does not, only ignores it, because a path-based removal there
could remove a record a call has just written. The local build guard (`scripts/lib/host_build_guard.py`, which
`make dev` runs) reads the end by the same rule for every record the Cockpit
writes, and leaves a witness past its end in place: it is another program's
record, which the Cockpit's next exclusive reader removes
(`test_inference_witness_past_its_end_admits_a_build_and_is_kept`,
`test_inference_witness_with_no_time_ends_the_bound_after_it_was_written`). On
text no Cockpit writes, its parser and Go's can disagree. A witness with no time (an older Cockpit's, or a write that did not
complete) ends 30 minutes after its file was written, so an upgrade clears it; a
symlink or directory is never read or removed. The headroom checks still
measure what is actually free, so a generation still finishing after its
deadline is bounded by them. `TestManagerReleasesOnlyCompletedRuntimeErrors`
exercises real runtime responses and a second manager against the durable
witness; `TestACancelledCallFencesTheMachineUntilItsDeadline`,
`TestAnInferenceFenceEndsAtTheTimeItNames`,
`TestAnInferenceRecordWithNoTimeEndsTheBoundAfterItWasWritten`,
`TestPipelineCapacityIgnoresAnInferenceFence` and
`TestWorkbenchIgnoresAnInferenceFencePastItsEndWithoutRemovingIt` cover the
expiry. Not verified: a live runtime that keeps generating past its caller's
deadline.

On macOS the pipeline headroom gate refuses a step for memory pressure only at
the kernel's critical level (4). At warn (2), which a busy Mac reads for long
stretches, the available-versus-reserve check decides, and a level the worker
does not know reads as pressure (`TestDarwinPressureBlocksOnlyAtCritical`). The
model-call admission keeps its own reading, in which warn is pressure: a local
call waits for headroom, up to its deadline, rather than being refused at once.
That reading is unchanged.

## A machine runs as many pipeline steps as its owner allows (2026-11-06)

- *Trigger.* The 09:19Z push run of 2026-11-06 (`3fe2e0ee1`) had 16 steps in
  flight and two Linux Fleet machines, CyberPC and MSI Raider, each allowing 8192
  MiB and 4000 milliCPU per step. Moving the 20 verification steps to `pool` made
  the run slower (73 min against 64): both machines were already full, because
  Cockpit took an exclusive flock on `pipeline.lock` for every step whatever the
  machine had room for, so the moved steps waited out `fleetWaitSeconds` and
  queued for the cluster.
- *Chosen path.* `pipelines.max_concurrent_steps` in `policy.yaml`, 1 through 8,
  default 1, so nothing changes until an owner names more
  (`PipelinesPolicy.ConcurrentSteps`). Each step holds a slot with its own lock and
  attempt record (`capacity.PipelineSlotFile`): slot 0 is `pipeline.lock`, written
  byte for byte as before, and slot *n* is `pipeline-slot-n.lock`. The steps of one
  process share one exclusive hold on `pipeline.lock`: the first takes it, the
  last to leave releases it (`cockpit/internal/worker/tools/pipeline_capacity_unix.go`).
- *Why one exclusive hold shared within the process.* `pipeline.lock` is also
  the fence Fleet workbenches (shared) and guarded local builds (exclusive)
  honour. flock has no mode that is shared among steps and exclusive against
  them, and holding it exclusively keeps every existing reader correct while any
  step runs: a workbench, the local build guard, an older guard or an older
  Cockpit. The cost: a second worker process on the same account is refused
  while the first runs any step. The supervisor runs every enrollment in one
  process (`fleet.go`), so only a legacy single-home worker run beside it pays.
  Rejected: steps holding the lock shared plus every workbench slot's lock shared,
  which is cross-process but makes an older guard miss a running step's record and
  adds a lock to every admission for a case the supervisor no longer has.
- *Two attempts of one step never overlap.* The engine retries a step on its
  last machine because "a machine still holding the old command refuses the next
  one" (`component/pipelinerun/attempts.go`). With one slot the lock did that. A
  slot now carries the dispatch's `RunId` and `StepId`
  (`integrations/pipelinesteps/fleet.go`, `dispatchStep`), and an attempt of a step
  still running in another slot is refused `pipeline_capacity_busy` even when a
  slot is free. A dispatch naming neither runs only alone.
- *Admission charges every running step in full.* CPU and memory add each running
  step's command and service limits to the new one's (Docker only for steps that
  use it), and the disk check asks `min_free_disk_mib` for each running step as
  well as the new one. A step still cloning has used almost none of what it will,
  and recording each step's use on its slot before it measures lets two
  admissions run at once with no lock of their own: each charges the other. It
  over-reserves by what running steps already use. Rejected for now: the
  workbench's credit of measured usage by exact container name
  (`workbench/headroom.go`). `docker stats` fails as a whole when one named
  container is gone, and reading other containers' names is what the probe
  deliberately avoids. Summed CPU keeps one CPU outside every step, as the single
  step's check did.
- *Reconciliation per slot.* An interrupted attempt is a slot record with content
  that no running step of this process holds. Admission reconciles every one
  before its step continues (`reconcileInterruptedPipelines`); the minute
  maintenance does the same while other slots run (`reconcileIdlePipeline`). A
  running slot's container, workspace and record are never read or touched. Any
  attempt left unreconciled keeps new steps out, as the one record always did;
  a reconciliation already under way answers `pipeline_capacity_busy`. A slot file
  with a name no Cockpit writes, or one that is not a regular file, is never
  interpreted. Records survive process death per slot, and the kernel releases the
  locks.
- *Caches and the other fences.* Cockpit never used `MEMQL_CACHE_LOCKED` or the
  cluster's cache gate (`integrations/pipelinesteps/wrapper.go`): the host build
  lock serialized pruning. Now an in-process count marks the caches running
  steps mount, which a prune neither measures nor removes, and no prune runs
  while any slot holds an interrupted attempt, whose container may still write.
  Steps of one cache scope share its directory, as cluster pods do. Every slot's
  admission checks `local-build.json` and the workbench records; workbenches and
  the guard read slot records (`capacity.PipelineSlotsPending`,
  `PIPELINE_SLOT_GLOB` in `scripts/lib/host_build_guard.py`).
- *The engine needs no change.* Routing keeps no in-flight count; a
  `pipeline_capacity_busy` is a refusal before start, after which the fleet runner
  waits and routes again (`integrations/pipelinesteps/fleet_capacity.go`). No slot
  count is advertised. Each running step holds one of the machine's HEADLESS slots
  on the engine's side (8 by default); a step beyond them would queue there for
  that machine instead of being refused and rerouted, which is why the policy
  stops at 8.
- *Tests.* `TestPipelineSlotsShareTheHostLockAcrossOneProcess`,
  `TestPipelineSlotsDefaultToOneStepAtATime`,
  `TestPipelineSlotsRefuseASecondAttemptOfTheSameStep`,
  `TestAnInterruptedSlotIsReconciledWhileAnotherSlotRuns`,
  `TestAnUnreconcilableSlotFencesAdmissionButNotTheRunningStep`,
  `TestPipelineSlotsOutliveTheirProcess`, `TestAnUnknownSlotFileIsNeverInterpreted`,
  `TestLoweringTheSlotCountCountsTheStepsStillRunning`,
  `TestPipelineStepsRunSideBySideUpToTheMachinesSlots`,
  `TestASecondAttemptOfARunningStepIsRefusedWhileASlotIsFree` and
  `TestAMachineNamingNoSlotsRunsOneStepAtATime` (`cockpit/internal/worker/tools`);
  `TestPipelineHeadroomChargesEveryRunningStepInFull`,
  `TestPipelineDiskAdmissionReservesTheMinimumForEveryRunningStep`,
  `TestPipelineCachePruneLeavesACacheARunningStepMounts` and
  `TestPipelineCachePruneWaitsForAnInterruptedSlot`;
  `TestWorkbenchWaitsForAnInterruptedPipelineSlot` (`workbench`);
  `test_an_interrupted_pipeline_slot_is_never_cleared` (`scripts/lib`).
- *Not verified, and known limits.* No machine has run two steps at once: the
  change needs a Cockpit release, and the release and each machine's opt-in are
  the owner's. Real Docker is not exercised with two slots (the tests fake the
  daemon or run native steps). A guard from an older checkout, or an older
  Cockpit on the same account, reads only `pipeline.lock`, so after a worker dies
  it misses an interrupted step in another slot. A machine with several slots
  is idle less often, and an `allow` or `repos` change reaches the engine only at
  an idle moment (the new answer still refuses a step routed on the old one).
  How many steps CyberPC and MSI Raider fit is unmeasured: summed CPU caps keep
  two 4000-milliCPU steps from starting on fewer than nine CPUs.

## Pipeline step attempts, retries and failover

A command step that fails for a transient reason is tried again, a bounded
number of times: in the same place, then on another eligible machine, then, for
a `pool` step whose installation allows cloud, on the cluster. Design record:
`docs/superpowers/specs/2026-10-28-pipeline-fleet-first-retries-failover-design.md`.
What owners and operators see is in
[Retries and failover](../../public/operate/pipelines.md#retries-and-failover)
and [the fleet](../../public/operate/pipelines-substrate.md#the-fleet).

**Trigger.** An attempt of a command step that did not succeed. The driver runs
the attempts (`runStep`, `component/pipelinerun/driver.go`). The steps it
delivers itself (a notification, a SARIF report, a repository change) never
reach the executor and are never retried; the manifest refuses `repeatable` on
the last two rather than ignore it.

**Evidence: the attempt's class and the row's history, nothing else.** The
executor classifies every attempt that did not succeed (`pipelines.AttemptClass`:
nothing ran, retry requested, outcome unknown, final), because only it knows
whether a dispatch reached a machine and what came back. It drops any class on a
runner's reply, and the driver reads an empty or unknown class as final, so a
replica of another version cannot make an ordinary failure retryable. "Nothing
ran" needs proof, since a wrong one runs a release step twice and a missed one
costs one retry. On the cluster almost nothing proves it: the runner reports
while the Job and its pod are alive, and the kubelet or the scheduler can still
start the command until the acknowledgement deletes them. The cluster's one
"nothing ran" is the agent's own `pipeline_runner_unavailable`, made before any
runner took the step and never on a recovery. On a machine the dispatcher's
`RefusedBeforeStart` verdict decides, and `pipeline_recovery_required` is an
unknown outcome because the Cockpit answers it after a command too. The codes
the engine itself makes when it refuses before sending (`worker_feature_disabled`,
`worker_feature_unavailable`, `pipelines_not_allowed`) are nothing ran only
beside that verdict: a reply carrying one unflagged takes the default class, so
another version's sibling cannot make an ordinary failure retryable. A refusal
that will not change within a retry's delay marks the machine not retried here:
Host commands off, pipelines no longer allowed, the machine's own policy or
container caps (`denied_by_policy`), and a reservation it cannot take
(`pipeline_capacity_unavailable`, which a record of interrupted work answers until
it is recovered). Exit 75 is a requested retry without `repeatable`, because the
command vouches; a timeout is final, because a hang and a stall look alike from
outside. The reasoning for
each code is in `integrations/pipelinesteps/attempt_class.go` and
`attempt_class_fleet.go`. The history is the row's `binding.attempts`; each
attempt's place is recomputed from the records before it (`placementOf`), never
stored.

**Chosen path.** The order is in the public page and in `chooseNext`'s comment
(`component/pipelinerun/attempts.go`), a pure function of the step, the run's
captured policy and the records, so every replica decides alike. Its less
obvious choices:

- After an unknown outcome on a machine, untried machines come before one return
  to it: only that machine's own reservation, refusing a second command, guards
  against two copies there.
- A repeatable `placement: cluster` step retries the cluster after an unknown
  outcome, up to `sameMachine` times, each after the previous attempt's Job,
  Secret and pods are confirmed gone. Otherwise it would get no retries, since
  nearly every cluster failure is an unknown outcome.
- A `pool` step reaches the cluster at most once, whatever ended its attempt
  there: the owner's cost bound on the one place that spends cloud.
- An unpinned failover answered nothing ran and not retried here, or naming no
  machine, means the fleet is exhausted for the rest of the step. The cluster
  rung comes next, never a pin on the last busy machine the wait named.
- A pool step's first attempt goes on to the cluster inside itself only when
  the fleet stayed full through `fleetWaitSeconds` and `cloudFallback` allows
  it: the fleet's own answer, which names no machine (`fleetPreferenceRanOut`).
  A refusal one machine made before start for another reason (its container
  caps, its policy, Host commands off), which the dispatcher verified
  (`RefusedBeforeStart`, not `RefusedByGate`), ends that attempt nothing ran,
  naming the machine, and the order decides: the same machine or another, then
  the cluster where `cloudFallback` allows, which covers a failed fleet as well
  as a full one. It was a final `pipeline_executor_error`, so a step declaring
  more than a machine's caps failed for good, while the same refusal on a later
  attempt read nothing ran. A refusal by the engine's own gate stays final.
- Waits, each at least a second because zero would mean no bound: a pinned
  machine at most the largest delay; a failover to another machine at most the
  largest delay too, or `fleetWaitSeconds` for a pool step whose policy allows
  the cloud and whose one cluster attempt is still ahead, because the cluster
  follows it; once that attempt is spent, the largest delay. A fleet step's
  failover used to
  wait until the run's ceiling, holding its stage's slot for hours where the
  step had failed at once, and a pool step's with no cloud one second, which
  ended the step on any busy fleet. No wait shortens a started command.
- A pool step whose installation allows no cloud waits for a busy or offline
  machine up to the run's ceiling, but its first attempt ends at once, nothing
  ran, when no machine could take it at all (no candidate and none offline:
  `noMachineToWaitFor`), as a fleet step's does. The retry order then routes
  once more after the first delay and ends the step. It used to wait until the
  ceiling, holding its stage's slot for a machine nobody was bringing; the
  owner chose to end it at once (2026-10-29). With the cloud allowed, the Fleet
  preference still waits `fleetWaitSeconds` for a machine before the cluster.
  `TestANoCloudPoolStepWithNoMachineAtAllEndsAtOnce` and the no-cloud rows of
  `TestChooseNextFollowsTheRetryOrder` cover it.
- A step whose last attempt only found the fleet exhausted settles with the
  failure before it (`failureToSettle`), so its receipt and the check run say
  three failed fetches, not `pipeline_no_machine_for_need`. The search stays in
  the history, and its own resources are acknowledged.
- Nothing widens: the executor refuses a place the step's placement or the
  captured `cloudFallback` does not allow (`refusePlacement`, a final
  `pipeline_step_invalid`).

**Alternatives rejected.** Retry loops in the DSL workflow: every installation's
workflow would change, recovery would rebuild loops over finished steps, and the
safety rules would still live in Go, so twice. Attempts inside the executor: the
journal would never see them, so a takeover would lose its place and the check
run could not show them. Accepting worker contracts 4 and 5 together:
`ActionContracts.Supports` is exact, so it would take a second requirement and
argument encoding per step kind, and the pre-release rule forbids compatibility
shims on Go wire contracts.

**Stop conditions.** `MaxStepAttempts` (8) whatever the policy says; the run's
ceiling (no wait begins into its last second, and no attempt starts with less
than a second left); the captured policy's limits; and `repeatable` for any
retry after an unknown outcome. A cancel during a wait settles the step
cancelled. A lost lease, a refused journal write, an unconfirmed cleanup or the
end of the workflow call running the step writes nothing more, and the row says
what comes next.

**The policy.** `pipelineComputePlacementPolicy` gains `retries`, and the driver
now reads the policy for every run with a command step (`selectComputePlacement`,
`readPlan`), because the limits apply to every step. So a policy phase that
errors refuses every such run, as `pipeline_stage_invalid` scoped
`computePlacement` and naming the field, rather than run it without the
operator's limits. A snapshot with no placement phase takes the portable
defaults (`sameMachine: 2`, `delaysSeconds: [30, 120]`, `otherMachines: true`,
no cloud): "no limits named" is the case defaults are for, and "no retries"
would let deleting a policy change how steps fail. Once a policy writes
`retries`, all three limits are required and a null is refused
(`parseRetryPolicy`), so the policy source always says how hard the installation
retries. The policy is captured with the run and bound into each step's recovery
definition, so no replica decides under other limits. Verification fingerprints
leave it out: evidence binds what a command computes, not where or how often it
ran.

**Invariants.** A command whose outcome is unknown runs again only when its step
is repeatable. `repeatable` means harmless to run again even while an earlier
copy may still be running elsewhere: a failover after an unknown outcome on a
machine does not wait for that copy to stop, because the machine is usually
unreachable, and a stop that cannot be proved would block the failovers that
matter. The earlier copy's late answer and artifacts are never filed. Between
attempts the row never reads finished, so the stage workflow and the check run,
which treat a failed step as final, see a running step.

**A qualification is read again before every attempt.** A qualification run's
authority is mutable (its pull request's head and base, the App, the source's
owner) and it expires, and a retry is a new effect that starts up to minutes
after the first was authorized. So `runStep` reads `attemptDeadline` at the
executor boundary of each attempt, not once for the step: a changed authority or
a passed expiry ends the step `pipeline_qualification_refused` having started
nothing more, and an attempt's deadline never outlives the expiry. Reading it
once would have let a retry start under an approval that no longer holds: a
pull request that moved or closed, a pipeline revoked, a qualification expired.
Covered by `TestAQualificationIsRecheckedBeforeARetry`.

**Ownership and consent.** Only the engine's pipeline purpose may pin or exclude
machines: `purposeRefusal` refuses either field on any other purpose
(`denied_pipeline_purpose`), so a model still cannot name a machine. Both narrow
the router's plan after its consent, contract and Host-commands checks and admit
nothing, and the replica receiving a forward re-checks all three. The router
skips a machine whose owner turned Host commands off (`HostCommandsOff`, also
true for a malformed setting, as admission reads it). One turned off after
planning refuses before send on the holding replica with the typed
`worker_feature_disabled`, locally or forwarded, and the dispatch moves on; an
agent's call does too, under its owner's fallback.

**What survives a replica change: the row.** Its attempt number,
`binding.attempts` (each record: attempt, class, code, message, surface,
workerId, machineName, nodeId, jobName, startedAt, finishedAt, logFileId and
notRetriedHere, every string masked) and `binding.nextAttemptAt`. The time is in
the binding, not the step's `resumeAt`, which the work spine's sweeps read for
parked work, and the binding is replaced whole on every write that names it, so
a receipt cannot keep a stale timer. A replica that takes the run over sends an
attempt with no record again as recover-only (on the cluster it adopts that Job
by name; on a machine the outcome is unknown, so a repeatable step continues and
any other fails `pipeline_execution_uncertain`), continues a recorded attempt at
the next once its resources are confirmed gone again and `nextAttemptAt` has
passed, and keeps a finished receipt. An attempt with no record on a row that
names a `nextAttemptAt` was taken back unsent (below) and is sent again as a new
effect. A history that does not lead to the row's attempt diverges the run
rather than guess.

**A drive that stops admitting work takes back what it had not handed over
(2026-12-08).** *Trigger:* a cleanup the drive could not confirm
(`failCleanup`, `component/pipelinerun/driver.go`): a receipt's
`AcknowledgeReceipt` failed, or so did the confirmation of a cancel. The drive
then drains, waiting for every step the workflow has in flight so their receipts
are kept, and stops for recovery. *Evidence:* on 2026-12-08 a push run stood "in
progress" for about five hours (03:27Z to 08:34Z) after one cleanup went
unconfirmed, while attempt 1 of a fleet step waited for a busy Mac (a fleet
step's first attempt waits for capacity until its run's ceiling,
`dispatchWhenCapacityAvailable`). Nothing else of the run was running, recovery
could not take it because the drive kept renewing its lease, and the push lane
held every later run on main. The drain ended only when the Mac re-registered
and the waiting attempt failed `pipeline_node_lost`; the recovery that followed
confirmed the cleanup two minutes later. The delay before a retry
(`awaitNextAttempt`, up to 900 seconds) and the workflow's slot wait had the
same flaw, and a pool step whose
fleet preference ran out could create a cluster Job during the drain. *Chosen
path:* the lease's admission (`lease.admitting`, `lease.go`) closes on the
cleanup failure as well as on every stop, and every step's executor call
carries it (`pipelines.WithAdmission`, `component/pipelines/admission.go`). The
executor answers `pipeline_admission_closed`, refused with nothing run, from each
point before it hands an attempt over: before routing, before each ask of the
fleet and during the pause between two, and before a pool step goes on to the
cluster. It never answers it to a recovery or stops a command that started. The
driver takes such an attempt back (`takeBack`): the row keeps attempt N and the
records before it and names a `nextAttemptAt`, a third shape that
`attemptsOfRow` reads as taken back, and the drive that carries the run on
sends attempt N again, at its place, as a new effect. The retry delay and the
slot wait end on the same signal. *Alternatives rejected:* bounding the drain by
time, because a started fleet command has no recoverable receipt and abandoning
it loses its outcome; retrying the cleanup inside the drive, because recovery
already confirms every cleanup before it starts anything; recording the attempt
as ended with nothing run, which would count toward the step's attempts and
delays and could exhaust a step over a cleanup; leaving the attempt in flight,
whose fleet recovery answers `pipeline_execution_uncertain`; a new attempt
class, which would touch every reader of the ladder for something that is not
an attempt; and ending the cluster's slot wait on the workbench replica, which
needs a cross-node protocol change for a wait bounded by other Jobs finishing.
*Fallback:* a take-back the journal refuses stops the drive with the row still
in flight, so recovery answers as it did before; an engine older than this one
reads a taken-back row as in flight, the same way. *Invariant:* nothing is
handed to a machine or a Job after the drive's admission closes, nothing that
started is abandoned, and a taken-back attempt is never counted as one that
ended. A first attempt's take-back leaves a binding with no record, so the next
intent or receipt of that step names the binding (`historyBinding`) rather than
keep the marker on an attempt in flight. *Known limits:* an ask of the fleet
already sent is answered first, within its dispatch timeout (the step's timeout
plus the clone slack); a cluster step waiting for a slot on the workbench
replica keeps the drain waiting until it gets one or the run's ceiling ends it;
a lost lease also closes admission, so a stale replica no longer starts a
waiting fleet attempt later, but it cannot write, so the replica taking over
still recovers that attempt as uncertain (that a loss closes admission is
tested, `TestADriveStopsAdmittingWorkAtEveryStopAndAtACleanupFailure`, but no
test drives a stale replica's wait end to end); and the resent attempt starts
its capacity wait and a pool step's preference again from the beginning.
*Regression tests:*
`TestCleanupFailureTakesBackAFleetStepStillWaitingForAMachine`,
`TestATakenBackRetryIsSentAgainWhereItWasPlaced` and
`TestCleanupFailureEndsAWaitBetweenTwoAttempts`
(`component/pipelinerun/cleanup_drain_test.go`);
`TestAFleetWaitForAMachineEndsWhenTheDriveStopsAdmitting`,
`TestAPoolStepGoesToNoClusterOnceTheDriveStopsAdmitting` and
`TestNothingIsRoutedOnceTheDriveHasStoppedAdmitting`
(`integrations/pipelinesteps/admission_test.go`). Operator account:
[Recovering an interrupted driver](../../public/operate/pipelines-substrate.md#recovering-an-interrupted-driver).

**Retained and temporary.** Retained: each attempt's record, its own log file in
the Library, and for a machine attempt its own `v1:worker:invocation`, whose
`reroutedFrom` names the last machine it moved from. Temporary: the check run's
*Retrying* line, published once the outcome is durable, gone when the next
attempt's own outcome is recorded, and not restated by a takeover.

**Published names.** The check run is public on GitHub for a public repository,
so it names a machine only by the display name its owner chose in Fleet, else
the first eight characters of its registration id, never the name the machine
reported, which is usually its hostname. `pipelines.MachineWords`
(`component/pipelines/machine_words.go`) is the one place that rule is written;
the attempt lines and the dispatcher's and router's refusal sentences, which a
failed step quotes whole, all call it, and the `pipelines_not_allowed` sentence
takes its contract number from `PipelineStepContract`. The independent review's
failed model call reaches the run-failure line as a stable code and the
router's own words (`router.FailureReason`, for example *failed when called:
every_door_shut: no door to a model is open for this call*), never as its text
(`TestAFailedReviewModelCallIsReportedByItsCodeNotItsText`). The original is
logged at warn level, tagged with the pipeline, repository, pull request and
head commit, and the router's call ledger keeps the provider's own message. When Host commands off is the
only reason a machine cannot take pipeline steps, MemQL OS names it and points
at the Fleet switch, not at `policy.yaml`.

**Queue priority and scheduled scans.** Each attempt is a new Job with its
event's Kueue priority class, set when it is created and never changed, so an
installation's controller that promotes waiting Jobs near the run's deadline
promotes a retry's Job like any other. Scheduled scans take the same route:
nothing in placement or the retry order reads the event, apart from the
installed policy, which receives it.

**Exit 75 for a stalled VS Code download.** The editor host runners exit with
`exitCodeFor(error)` (`scripts/vscode/download.cjs`). It answers 75 only for a
failure marked as it leaves `downloadVSCode`: a stall (a 2-minute idle limit, at
most three attempts), a transport failure, or the 20-minute total time limit. A
bad version, a missing receipt, a failed host test and anything thrown elsewhere
stay 1. `scripts/ci/editor-host.sh` passes the status through. Known limitation:
the 20-minute limit asks for a retry only when it ends before the step's own
`timeout: 25m` (the editor-host steps in `memql-package.yaml`). Everything before
the download counts against those 25 minutes (the dependencies, two `npm ci`
runs and the compiles, uncached on the darwin steps, which declare `caches: []`),
so with more than about five minutes of setup the step times out first, and a
timeout is final. The stall path is unaffected.

**Rollout.** With no other change, the deploy turns retries on through the
portable default policy, and an installed policy that names no `retries` gets
the same values. Placement does not change until a manifest marks a step `pool`,
which follows the deploy because an older engine's strict manifest decoder
refuses the key. Worker contract 5 is exact, so the engine and every machine's
Cockpit switch together: operator hold; let in-flight runs finish; deploy the
engine; upgrade every Cockpit; release the hold and watch the first run,
holding again if it fails. A hold cannot let exactly one run through (an
allowance admits every queued run), so the check follows the release. Only the
old engine's hold stops nothing but new runs: under this engine a hold also
stops new cloud Jobs of runs already started (the workbench reads the run
allowance before every new Job), so holding again after the release leaves
those runs' cluster steps waiting under their ceiling until it is released.
The contract-5 Cockpit release is cut while production still runs the old
engine, because its macOS steps need today's machines. The engine change leaves
`cockpit/VERSION` as it is: the contract-5 Cockpit release bumps it in its own
release PR, as memql#6372 did, because the version belongs to the release, and
eligibility keys on the contract number, not the version. The 0.21.1 it read was
stamped by memql#6384 for the last contract-4 release, so that number never names
a contract-5 Cockpit; 0.22.0 is the first version that does. The manifest change
cannot move a `verification: true` step: reusable verification requires
`placement: cluster` (`component/pipelines/verification.go`). Twenty steps
carry it, the Go and database tests and the node builds and tests among them,
so moving those waits on an owner decision: give up evidence reuse for them, or
extend reusable verification to evidence a machine produced.

**Regression tests.** Classification (`integrations/pipelinesteps`):
`TestAttemptClassTable`, `TestFleetAttemptClassTable`,
`TestAClusterVerdictMadeWhileTheJobIsAliveIsAnUnknownOutcome`,
`TestAClusterRunnerUnavailableIsNothingRanOnlyWhenTheAgentMadeIt`,
`TestAMachinesRefusalEndsAPoolStepsFirstAttempt`,
`TestAPoolStepOverAMachinesCapsReachesTheCluster` (agent tag). Order, stops
and waits: `TestChooseNextFollowsTheRetryOrder`, `TestAFailingStepStopsAtTheEngineCap`,
`TestAFailoverWaitsTheLongestDelayWhenNoCloudFollows`,
`TestAPoolStepRefusedOverAMachinesCapsReachesTheCluster`,
`TestAStepThatOnlyFoundTheFleetFullEndsWithItsRealFailure`,
`TestRunCeilingStopsTheRetries`, `TestCancelDuringARetryWaitSettlesCancelled`,
`TestARepeatableClusterStepRetriesAnUnknownOutcomeOnTheCluster`,
`TestHeldCloudGateMakesTheCloudFailoverWait`,
`TestAPlacedFleetAttemptNeverSpillsToTheCluster`,
`TestACloudAttemptOfAPoolStepNeedsThePoliciesLeave`,
`TestPinnedOfflineMachineWaitIsBoundedToo`. Policy and manifest:
`TestRetriesParseStrictly`, `TestEveryRunGetsAPolicyEvenWithoutPoolSteps`,
`TestRetryPolicyIsPartOfTheRecoveryDefinition`, `TestRepeatableManifestKey`.
Journal and takeover: `TestStepAttemptsAreVersionsOfOneRow`,
`TestResumeBetweenAttemptsContinuesAtTheNextAttempt`,
`TestAResumedRetryConfirmsTheEndedAttemptsCleanupFirst` and, with
`MEMQL_REQUIRE_DB=1`, `TestATakeoverMidRetryResumesOverRealRows`,
`TestATakeoverOfAnInFlightFleetAttempt`,
`TestATakeoverAdoptsTheClusterJobOfTheCurrentAttempt`,
`TestBetweenAttemptsTheStepNeverReadsFinished`. Two agent replicas in process
(`integrations/agent/worker`): `TestPinnedRetryReachesTheSiblingHoldingTheMachine`,
`TestExcludedMachinesAreSkippedAcrossReplicas`,
`TestPinAndExcludeAreRefusedOutsideThePipelinePurpose`,
`TestHostCommandsOffIsSkippedByTheRouterForPipelines`,
`TestHostCommandsTurnedOffAfterPlanningMovesOnAcrossReplicas`,
`TestMidCallFeatureWithdrawalIsNeverRepicked`. What is published:
`TestTheCheckRunNeverPromisesARetryTheRowDoesNotHold`,
`TestAStepReportSaysRetryingOnlyWhileItIs`, `TestMachineWords`,
`TestARefusalNeverNamesAMachineByWhatItReported`, the run page and Compute tests
in `clients/os/test/deployables/pipelines/`, and the exit-75 cases in
`scripts/vscode/download.test.cjs`. Across the mesh, with `MEMQL_REQUIRE_DB=1`:
`TestAFleetStepRetriedOnTheAgentReplica` (`test/pipelinehop`: a push delivered
on the bff, the run driven on the agent under the policy the bff captured, a
first attempt that ran nothing retried on the same machine). Scheduled scans:
`TestAScheduledPoolStepGoesToTheFleet` (`integrations/pipelinesteps`, agent
tag).

**Known limitations.**

- A repeatable cluster step's earlier attempt can start after its runner
  reported and before its Job was deleted, so it may have run in part; the two
  never overlap. Follow-up: the runner stops the pod when it decides a failure
  before start, so those codes could read nothing ran.
- `pipeline_recovery_required` is one Cockpit code for before and after a
  command, so a non-repeatable step meeting a machine that needs recovery fails
  as it did before retries. Follow-up: split the code. Likewise a runner site
  that answers `pipeline_runner_unavailable` before any Job exists reads as
  unknown until it has a code of its own.
- An unknown outcome on the only eligible machine cannot fail over: a macOS step
  with one Mac allowing pipelines fails as it does without retries.
- A step waiting between attempts keeps its stage's slot, and each machine runs
  one step at a time unless its owner's `pipelines.max_concurrent_steps` names
  more; then Cockpit still refuses a second attempt of a step it is running.
- A step wrongly marked repeatable can run twice, and a dishonest exit 75 is
  retried within the limits; review owns both.
- A failover to another machine waits for the check run's *Retrying* publish:
  one GitHub call, bounded at two minutes in an outage, and publishes go one at
  a time, so several steps retrying at once can queue behind each other.
- The model and app door texts (`fleet_inference.go`, `fleet_context_allocation.go`
  and `app_forward.go` in `integrations/agent/worker`) keep a machine's reported
  name, because they
  serve the owner's own screens, and words a machine's own Cockpit composes are
  quoted as they arrive.
- A wait for a busy machine that runs out marks that machine not retried for
  the rest of the step, although nothing ran there; a machine that frees up
  later is not tried again by that step.
- A failover onto a fleet that stays busy for longer than the longest retry
  delay (or `fleetWaitSeconds`, for a pool step the cloud follows) ends the
  step, or sends a pool step on to the cluster. That is never worse than no
  retry.
- After a takeover, a step whose attempt was in flight and whose secrets then
  fail to resolve settles without re-attaching to that attempt, so its Job N can
  go on running unacknowledged. It is bounded by the Job's
  `activeDeadlineSeconds` and `ttlSecondsAfterFinished`
  (`integrations/pipelinesteps/jobspec.go`): a leaked Job, not a second run.
- A pool step's attempt on a machine still asks the workbench to confirm its
  cluster cleanup (`AcknowledgeReceipt`, `integrations/pipelinesteps/receipt.go`),
  because a pool step does not require the fleet. With the workbench
  unreachable, the step stops the drive for recovery instead of retrying on the
  fleet. The step's final acknowledgement already depends on it the same way.
- A step settled with an earlier attempt's record (after a takeover, or after a
  last attempt that only found the fleet exhausted) reads failed even when that
  attempt was refused: the record keeps the attempt's class and code, not its
  outcome. Its code, words, place and log are that attempt's own; the check run
  says "failed" where the attempt said "refused".

**Not verified.** These tests prove the source contract and in-process replica
hops. Live fleet-to-cloud failover and a production maintenance window for the
contract-5 switch are not verified.

## Fleet steps prefer machines whose connection holds (2026-11-24)

A fleet or pool step tries machines whose connection to the cluster has not
dropped recently first, and a fleet step waits for a steady machine that is
busy with work rather than start on one whose connection dropped. Design record:
`docs/superpowers/specs/2026-11-24-network-aware-fleet-selection-design.md`
(decisions D1 to D11). What owners see is in
[Retries and failover](../../public/operate/pipelines.md#retries-and-failover);
the record itself in the workers runbook's "Connection drops" paragraph.

**Trigger.** A pipeline step's dispatch whose request carries a connection
window (`worker.Request.Connection`), which the fleet executor sets from the
run's captured compute placement policy (`connection.unsteadyMinutes`, default
120, `pipelines.ConnectionPolicy`). Only the pipeline purpose may carry it:
`machineNarrowingBinding` refuses it on every other purpose, as it refuses a
pin, so an agent's call keeps the owner's routing strategy untouched.

**Evidence: the cluster's own drop records, nothing else.** On 2026-11-24 the
one Mac allowing pipeline steps, on 2.4 GHz Wi-Fi, lost its stream eight times
in an hour and a half and failed the macOS lanes twice (`pipeline_node_lost`,
not retried for a step that is not `repeatable`). Round trip did not tell the
machines apart (the dropping Mac 299 ms, the other 360 ms), and the cluster's
own disconnect reasons do not separate a lost link from Cockpit reconnecting on
purpose: both log as `context canceled` or `superseded`. What does separate
them is known only to the replica holding the stream when it ends: whether a
new connection replaced it before the end was seen (`drainReason ==
superseded`), and whether work was in flight (Cockpit's `Runner.busy()` guard
means it never reconnects on purpose then). `classifyStreamEnd`
(`component/worker/connection_drop.go`) turns those into a drop; the replica
writes one append-only `v1:worker:connectionDrop` row (`streamSession.recordDrop`,
`component/worker/server.go`). A lost link wakes the receive loop and every call
waiting on the machine at once, so a call can leave its pending entry before the
closing stream counts it; it is tallied as it leaves (`callsLeftWithStream`),
after a loaded runner recorded no drop for a lost step on 2026-11-25
(`TestACallThatLeftWithTheStreamStillCountsAsWorkInFlight`). On that afternoon the rule counts seven of the
eight lost links, including the one that failed the lanes, and none of the
deliberate reconnects.

**Chosen path.** The dispatcher reads each candidate's drops inside the window
(`myWorkerConnectionDrops`, one read per machine, `@cache(0)`, through the
optional `ConnectionDropReader` on its store) after every consent and
narrowing, and `RoutePlan.ApplyConnection` orders steady machines first in the
strategy's order, then unsteady ones by fewest drops, then oldest last drop.
With `WaitForSteady` (every step but a pool step, `connectionPreference` in
`integrations/pipelinesteps/fleet_connection.go`) the candidate loop returns the
first steady machine's `pipeline_capacity_busy` refusal on reaching an unsteady
candidate, when that steady machine has work in flight (`hasWorkInFlight`: this
replica's live count when it holds the stream, else the registration's
`activeCount`, and then a RUNNING pipeline-step `v1:worker:activity` row, which
the replica sending a call writes before the call leaves -- the row count lags a
heartbeat batch, up to about 30 s, both ways: a run's fleet lanes are refused busy
seconds after the first takes the slot, and a machine whose step just finished
still reads busy), so the executor's capacity wait asks again; the unsteady machines ride on
`Result.PassedOver`, and the step's log names them. A placed attempt whose
bounded wait runs out while passing a machine over dispatches once more without
the wait before `waitRanOut`. The executor writes the reason into the step's log
-- for a step placed on an unsteady machine, above its own lines, because the
dispatcher calls `Request.OnStarted` on an attempt's first output, the one proof
before the result that the call started there (`attempt_started.go`); after the
step only for one that wrote nothing until it ended -- and, for a node loss on an
unsteady machine, into the failure. Fleet reads the
same rows for the machine's Details > Connection.

**Alternatives rejected.** Cockpit reporting how each connection ended (exact,
but a Cockpit release and every machine updated before it measures anything)
and Wi-Fi band and signal (a leading indicator, the most to build, a new kind of
data leaving the machine); waiting on every busy refusal (Cockpit says busy for
low disk and memory too, so one steady machine with a full disk would hold every
step a free machine could run); a list of drops on the registration row (the
drop is written as the replacing connection writes that row, and a read-merge
loses one of the two); the security audit trail as the source; round trip as a
signal; pool steps waiting and then going to the cloud (the owner chose no
extra cloud spend: the Linux machines drop about once a day).

**Stop conditions.** The preference never fails a step, and holds one only to
wait for a steady machine that is busy with work (D1): a failed drop read counts
that machine steady, a failed read of running steps counts no work, a step whose
only eligible machines are unsteady runs on the best of them, a pool step only
orders, a steady machine that refused for anything but busy-with-work is passed
as before, and a bounded wait ends with one try on the machines it passed over.
A first attempt's wait for a busy steady machine is bounded by the run's
ceiling, as every capacity wait is. The shipped placement template leaves
`connection` out (absence is 120): a run captures the template's source and a
re-run reuses it, so a template writing the key would make every run opened on
this release unrunnable again after a rollback to an engine that refuses it.

**Invariants.** It orders what the plan's consents, labels and contracts
admitted and admits nothing. Nothing a model writes can set it. A drop is never
filed for the cluster's own decision (drain, revocation, expiry). Every machine
a log line or failure names is named by its owner's display name or
`pl.MachineWords`, never its reported hostname, because those sentences reach
check runs. The model-probe exclusion from the work-in-flight set mirrors
Cockpit's `busy()`; if that guard changes, `WorkInFlight` must change with it.

**What survives a replica change.** Everything that decides: the drop rows (in
the database, written by the replica that held the stream, read by whichever
places the step) and the window (in the run's captured policy). The plan's
health and the passed-over list live for one dispatch on the dispatching
replica and are written to the invocation's routing record (`connection`,
`passedOver`). Nothing in memory crosses the mesh.

**Known limitations.** A lost link on an idle machine that the cluster noticed
before the machine reconnected is not recorded (one of eight on 2026-11-24). A
front-door restart that closes every stream at once records a drop for every
machine with work in flight at that moment. A machine that slept for less than
the keepalive window reads as replaced, and so does a re-pair or reclaim while
the old process is still connected. Cockpit stopping or restarting with work in
flight (SIGTERM, a service restart, an upgrade: `Runner.Close` does not wait for
`busy()`) is filed as a `workInFlight` drop, and so is an idle deliberate
reconnect that races a call the cluster registered as pending just before
sending it. With one eligible machine nothing is avoided; the step only says
why. A busy steady machine can hold a fleet step's first attempt until the
run's ceiling. A step that writes nothing until it ends gets its placement notice
after its output rather than above it. The window and the order compare stored
text, which is why every drop time is written at one width
(`workerservice.DropTimeLayout`, nine fraction digits) and a reader states its
window's start the same way; a row written in another width would order wrongly
inside one second.

**Not verified.** The classification on real streams in the cluster, and the
seven-of-eight figure beyond one afternoon of one Mac. The Fleet fact has
component tests and no browser check.

**Regression tests.** `TestConnectionPolicyParsesStrictly`,
`TestEveryRunGetsAPolicyEvenWithoutPoolSteps`, `TestRetriesParseStrictly`
(shipped template) in `component/pipelinerun/compute_placement_test.go`;
`TestConnectionDropsRoundTripAcrossReplicasAndOwners`
(`component/worker/fleetcatalog`, db); `TestClassifyStreamEnd`,
`TestAReplacedStreamRecordsOneDrop`,
`TestAStreamReplacedOnAnotherReplicaRecordsOneDrop`,
`TestAStreamLostWithWorkInFlightRecordsOneDrop`,
`TestAnIdleCloseAndADrainRecordNoDrop`,
`TestACallThatLeftWithTheStreamStillCountsAsWorkInFlight`,
`TestAStreamEndingWithOnlyAProbeRecordsNoDrop` (`component/worker`);
`TestConnectionDropsInOneSecondReadInTimeOrder` (`component/worker/fleetcatalog`,
db); the
`ConnectionHealth` and `ApplyConnection` cases, `TestPipelineTriesASteadyMachineBeforeAnUnsteadyOne`,
`TestPipelineDoesNotWaitForASteadyMachineThatCannotFreeUp`,
`TestAPoolStepDoesNotWaitForASteadyMachine`, `TestAllUnsteadyMachinesRunFewestDropsFirst`,
`TestAPinnedRetryIsNotReorderedButCarriesItsHealth`, `TestAFailedDropReadLeavesTheOwnersOrder`,
`TestNoDropsAndNoWindowRouteExactlyAsBefore`,
`TestConnectionPreferenceIsRefusedOutsideThePipelinePurpose`,
`TestPipelineDoesNotWaitOnAStaleCountForAMachineHeldHere`,
`TestPipelineWaitsForAMachineHeldHereThatIsRunningWork`,
`TestAPassedOverMachineIsNeverNamedByItsHostname`,
`TestTheFirstOutputSaysWhereTheStepStarted` and, across the hop,
`TestTheFirstOutputAcrossTheHopSaysWhereTheCallStarted`, and the hop test
`TestPipelineWaitsForASteadyMachineBusyWithWork` and
`TestPipelineWaitsForASteadyMachineRunningWorkTheOtherReplicaAdmitted` (the
row's count still 0, the sibling really running the first lane), and
`TestRunningPipelineStepsCountsAnotherReplicasRunningStep` (db)
(`integrations/agent/worker`);
`TestTheConnectionWindowReachesTheRequest`, `TestTheWaitNamesThePassedOverMachineOnce`,
`TestABoundedWaitEndsOnTheFreeMachine`, `TestAStepOnAnUnsteadyMachineSaysSo`,
`TestAStepOnAnUnsteadyMachineSaysSoBeforeItsOutput`, `TestDropCountsAreWordedAsTheyWereRead`,
`TestANodeLossOnAnUnsteadyMachineSaysItsConnectionHadDropped`,
`TestUnsteadyNoticesNameAnUnnamedMachineByItsId` (`integrations/pipelinesteps`);
`clients/os/test/fleet/connectionDrops.test.tsx`.

## A pipeline's work run is not beaten (2026-11-08)

The pipelines driver's lease is a pipeline run's liveness, and the `v1:work:run`
it compiled into is no longer beaten beside it (`guardJournal` and `reopened`,
`component/pipelinerun/lease.go` and `driver.go`; `WithRunnerOwnedLiveness` and
`Run.RecordDriver`, `component/workjournal/journal.go`).

- **Trigger:** every work run the pipelines driver opens or takes over.
- **Evidence:** a work run's `heartbeatAt` has one reader, the work sweep, and it
  reads a pipeline's run past in every shape (`runnerOwnsRecovery`,
  `integrations/work/dispatch.go`). The claim judges `driverHeartbeatAt` on the
  `v1:pipelines:run` row, and the OS keeps the field out of every fingerprint and
  shows it nowhere. Yet the journal's goroutine beat the work run every 20 s and
  the lease renewal every 30 s, each a whole version of the row: 6,912 versions
  of 25 runs in a day on production on 2026-11-06, 356 MB in the week of October
  29, each kept the 30 days its run is.
- **Chosen path:** the driver's journal carries `WithRunnerOwnedLiveness`, so the
  work run opens with no `heartbeatAt` and no heartbeat goroutine, and the lease
  renewal no longer writes it. The one field the beat also kept current, `nodeId`,
  changes only when the driver does: a takeover records it once at reopen, and
  the renewal retries a record that did not land.
- **Alternatives:** moving the beat into `memory_liveness`, as the worker status
  fields were on 2026-11-06, keeps a value nobody reads and needs a third reader
  handshake; a slower beat keeps the cost.
- **Fallback and stop conditions:** a failed node record never stops a drive; it
  is a record, not authority. A lost lease stops it as before, at the renewal's
  fresh read.
- **Invariant:** a takeover reads only the pipelines run's lease and the work
  run's step rows, so nothing it decides changed; the work sweep still never
  judges a pipeline's run. The Library pass and an app session's recording keep
  their heartbeat, because the sweep judges them by it.
- **Survives a retry or a replica change:** a run opened before the change keeps
  the last `heartbeatAt` it was given, which nothing reads, and is taken over the
  same way.
- **Tests:** the Postgres-backed `TestLeaseRenewalsWriteNoWorkRunVersionsOverRealRows`
  (ten renewals, a takeover and ten more leave the work run at 3 versions while
  the lease row still takes one per renewal, because the shared test schema
  keeps pipeline-run observation storage off; see the next section), `TestARunWhoseRunnerOwnsItsLivenessIsNeverBeaten`,
  `TestRecordDriverWritesTheNodeOnceAfterATakeover`,
  `TestAResumedRunKeepsWhatFinishedAndResendsTheSameAttempt` and
  `TestTheHeartbeatRenewsTheLeaseAndReadsACancel`.
- **Unverified:** no production run has been observed with the change; the
  saving is the 2026-11-06 measurement projected.

## A pipeline run's lease renewal is a current observation (2026-11-08)

The lease renewal no longer appends a version of the `v1:pipelines:run` row: a
write that changes only `driverHeartbeatAt` replaces the run's one row in
`memory_liveness` (migration `20261108190000_pipeline_run_lease_observations`,
`HasLiveness` and `EnablePipelineRunObservationsWhenReady` in
`component/database/memory-nodes/liveness.go`, the call in `schema_compactor.go`).

- **Trigger:** every renewal (`renew`, `component/pipelinerun/lease.go`), every
  30 s for each run a replica drives, once the cluster's switch is on.
- **Evidence:** a renewal writes `driverHeartbeatAt` and nothing else (`renew`
  sends a patch of that field alone, and `updatePipelineRun` stamps only the id),
  and each one appended a whole version with the ~14 KB `policySnapshot`: about
  three quarters of the 3,831 versions of 30 runs written in one day on
  production (2026-11-06). Nothing reads a superseded renewal.
- **Chosen path:** the store that already holds worker, cluster-node,
  readiness, custom-domain and sync-state observations, with
  `['driverHeartbeatAt']` as the run's observation list. A claim (new
  `driverNodeId` and `driverLeaseId`), the stage table, the work run, a cancel
  request and the conclusion stay versions, carry the observed heartbeat in
  through the read-merge, and clear the observation in the same transaction.
- **Why the lease stays sound:** every engine read merges `memory_liveness`; the
  claim's fresh read and recovery's list read see the observed heartbeat, so a
  takeover waits for the observation, not the newest version, to be
  `leaseStaleAfter` old. The row-version fence reads the newest `createdAt`
  across both tables (`ObservedRowsSQL`), so a decision made before an observed
  renewal is refused, and a fenced write is stamped after its witness, which
  the trigger's backdating rule needs.
- **Alternatives:** a slower renewal keeps the cost and lengthens a takeover;
  dropping `policySnapshot` from the versions needs a second content-addressed
  store and a lookup on every fresh read (left, `operational-retention.md`).
  Moving the Library pass's and app sessions' `v1:work:run` heartbeat the same
  way is not possible as the engine stands: `HasLiveness` turns off the work
  run's payload lookup and walk indexes.
- **Fallback and stop conditions:** the switch,
  `memory_pipeline_run_observation_storage.enabled`, stays off until every
  non-stopped node has advertised in `memory_pipeline_run_observation_readers`
  within 30 s; a reader of the two earlier handshakes does not count, and an
  offline node blocks it. While it is off every renewal is a version, as before.
  Once on it never turns itself off. The down migration folds each observation
  back into the run's newest version. The migration runs under a 5 s
  `lock_timeout` and takes `"MemoryNodes"` before `memory_liveness`, the order
  readers and writers take them, so a busy moment fails it whole and the next
  attempt retries.
- **Invariant:** the newest version of a run, observation included, is what
  every reader and every fence sees, and a lease is taken over only after its
  newest renewal is `leaseStaleAfter` old.
- **Retained versus temporary:** superseded renewals are not kept at all; the
  newest renewal survives the declared keep-latest retention (it judges within
  `MemoryNodes`, which keeps the newest business version) and goes when
  whole-run retention retires the run (the prune trigger's `WHEN` list).
- **Survives a retry, pause or replica change:** the observation is a row, so
  a restarted or other replica reads it; a driver paused past
  `leaseStaleAfter` loses the run to a claim, and its next write is refused by
  the fence and by the fresh read under the gate, as before.
- **Activation:** the compactor advertises the handshake only where schema
  references are enabled. On production they have been since 2026-10-14, so
  the switch turns on by itself once every replica runs an engine with this
  change: deploying it is the owner's decision. A cluster that never set
  `MEMQL_DATABASE_SCHEMA_REFERENCES_ACTIVATE=true`, as a local one, never turns
  it on.
- **Tests:** `TestLeaseRenewalsAreObservationsAcrossTwoReplicas`
  (`component/pipelinerun`, two engines over a private schema: ten renewals add
  no version and report no business write to a held journal, the other
  replica and its recovery list read the observed heartbeat, a writer fenced on
  the claim's version is refused, the takeover waits for the observation to
  age, a stage write carries it, retention keeps the newest version and the
  observation, the down migration folds it) and
  `TestPipelineRunObservationsWaitForTheirOwnReaderHandshake` (`component/memql`:
  the switch waits for its own readers, then holds; retiring the whole run
  prunes the observation).
- **Unverified:** no production run has been observed with the switch on, and
  the migration's lock behavior is reasoned, not measured on production's load.
  The OS run lists kept their plan on 2,000 local runs (one empty index-only
  scan of `memory_liveness` added); production's planner and data were not read.

## The driver writes a run in its owner's name, marked for the run's account (2026-11-30)

Every write of a `v1:pipelines:run` row by the pipelines driver borrows the run's
owner, who is its pipeline's owner, and marks the borrow as unattended work for the
account the run records (`ownerContext`, `runWriteContext`, `fenceRunWrite` and
`runAccountKey`, `component/pipelinerun/store_dsl.go`; client approval design
2026-11-28, step 1).

- **Trigger:** every write of a run: the opening (`CreateRun`), a claim, every write
  under the lease, a cancel, a conclusion, the poll's head and timing writes of its
  pipeline (`UpdatePipeline`), and the retention sweep's reads of a run.
- **Evidence:** nothing changes a run's owner, and the client boundary refuses a
  primary person a client account has not admitted every row of that account, under
  internal origin too. A run whose owner is such a person would open nothing, and a
  run already open could not be concluded, recovered or cancelled: it would stay open
  for good (Task B9, row 1).
- **Chosen path:** the account rides beside the row-version fence, from the same
  fresh read that sets the fence (`runAccountKey`, keyed by the run's bare id), so the
  account marked is the account of the version being written over, and no Store
  signature changed for it. `CreateRun` marks with the new row's own account, copied
  off the pipeline. A caller that holds the run uses `runWriteContext`, the fence plus
  the account; `fenceRunWrite` reads the run and does the same. The borrow comes
  first and the mark wraps it, because a mark belongs to one borrow
  (`auth.ContextWithUnattendedAccount`).
- **Alternatives:** an `account` argument on `UpdateRun` would have changed twelve
  callers and two test doubles; a context key without the run id would lend one
  run's account to a write of another. Leaving runs unmarked was refused: it stops a
  client's pipeline whenever its owner is not in its account.
- **Fallback and stop conditions:** a fence set without the account, a run with no
  account, or a create of a run that records none marks nothing, so the write is
  judged as the run's owner, as before the boundary. The retention sweep asks the
  engine for a run's account (`RecordedAccountOfRow`, one row per visit); an engine
  without that answer, or a failed read, marks nothing and the visit goes on as
  before.
- **Invariant:** the account a run's write is marked for is the account its stored
  row records, read in the same call; a person's own act on a pipeline (connecting
  it, making a channel) is never marked
  (`TestConnectingAPipelineIsJudgedAsThePersonWhoConnects`), and no borrow, mark or
  fence of a run is made outside `store_dsl.go` (`TestThePipelinesBorrowIsOneFunction`).
- **Survives a retry, pause or replica change:** the mark is a context value and does
  not cross the mesh. A takeover on another replica reads the run fresh under its
  gate and marks from that read (`TestAPipelineOpensAndFinishesARunWhenItsOwnerIsNotInTheAccount`
  drives a takeover on a second engine).
- **Tests:** `TestAPipelineOpensAndFinishesARunWhenItsOwnerIsNotInTheAccount`,
  `TestTheFilesOfARunAreRetiredWhenItsOwnerIsNotInTheAccount`,
  `TestTheLogsOfARunAreEnrolledWhenItsOwnerIsNotInTheAccount`,
  `TestARunWithNoAccountIsWrittenAsBefore`, `TestABorrowOfNoOwnerMarksNoAccount`; the
  gate `TestOnlyTheServersOwnEntryPointsMarkUnattendedWork` counts the call sites of
  `ownerContext` and of `ownerWrite` and `ownerRead`, the two the Store's writes and reads
  go through, so a new borrow through either is the owner's decision too.
- **Unverified:** every person-facing act on a run (cancel, re-run, run latest, a
  release, allowing a channel) still reads the pipeline or the run by its owner, so
  when that owner is outside the account nobody can take them; that is a stated limit,
  not solved here.

## The timing table learns from the steps it balances (2026-11-02)

The pipeline's timing table has one row per package and one reader:
`pipelines.Partition`, placing the packages of a step that declares `shards`. So
only such a step teaches it (`pipelines.Step.Balanced`, set at compile and read in
`runStep`). The rationale sits in `component/pipelinerun/timings.go`, and
[pipelines.md](../../public/operate/pipelines.md) states the rule for operators.

- **Trigger and evidence.** Every step that printed an `ok` line used to teach the
  table, and the last one read won. Through October 2026 `component/memql` flipped
  between about 800 s (`tests.db-tests`) and about 40 s (`tests.fuzz`). At 40 s it
  shared a `db-tests` shard with 24 other packages: 1209 s beside a shard of 79 s.
- **Largest across a run's steps, rejected.** It fixes `component/memql`, and `app`
  then weighs about 420 s from `tests.test-agent` against about 80 s in its shard.
  It also leaves the defect open: a failed-only re-run of `tests.fuzz` still writes
  40 s over 800 s, because the shards that measured the package are carried and
  report nothing. Replaying one run's real times through `Partition`, the shards
  beside `component/memql`'s ran 193 to 615 s under the largest times and 450 to
  501 s under the shards' own. The longest shard was 782 s under both, because
  `component/memql` alone sets it, so the re-run case decides this more than balance.
- **Declared, not split.** `Balanced` follows `shards` above 1 in the manifest, not
  whether the step split in this run. Otherwise a step whose packages all measured
  zero would run whole, teach nothing and stay whole.
- **Two sharded steps over one package.** The larger time takes the row, within one
  run, and the next run's figure replaces it. A table per step would be exact.
  Nothing needs that yet, because `go-tests` and `db-tests` select disjoint packages.
- **Retry, re-run and takeover.** `observed` lives in the drive's memory. A
  failed-only re-run and a replica that takes a run over teach what they ran of a
  sharded step, and every other row keeps its figure, stale at worst until the next
  full run.
- **Known limits.** A pipeline whose only sharded step never runs in a full run gets
  no rows and splits by package count. `wantsGoTimings` still reads the logs of
  steps that cannot teach, and the driver ignores the result: narrowing it would
  make learning depend on `Balanced` surviving every path to the runner, and if it
  did not, the table would stop learning with no error.

**Regression tests.** `component/pipelinerun/timings_test.go` and
`TestCompileBalancedIsWhatAStepDeclares`.

**Not verified.** The shard figures above are a replay of recorded times, not a live
run under this rule. The first successful full run on an engine with this change
rewrites the rows, and the run after it is the first planned from them.

## Fleet workspace continuation

The Fleet binding's original one-hour expiry accidentally ended productive
work even while the owner-authorized goal remained active. The binding now keeps
its owner, run and machine placement fixed while a native lifecycle renews the
bounded lease when fewer than thirty minutes remain. Each renewal rechecks the
active run, destination, enrollment and sharing. The receiver still enforces
its five-minute idle limit, per-operation cancellation, machine capacity and
pipeline exclusion. A longer-lived goal does not grant longer computer access.

An expired binding or typed receiver state-loss receipt requires an explicit
`workspace_recover` call naming the current generation. A row-version fence
allows only one replica to advance that generation. Recovery repeats the fresh
authority checks and prepares an empty generation on the same machine; it does
not promise restored files or run a command. Retained Library evidence is the
source for reconstruction. Completed effects and uncertain operations are never
replayed automatically. A changed machine, inactive run, withdrawn sharing or
stale generation refuses. Receiver tombstones remain; a new generation uses a
different identity rather than deleting an old tombstone.

The generation travels through both mesh forwarding and the machine constraint,
so an old capacity-queued call cannot execute inside a replacement filesystem.
`workerWorkbench` contract 2 requires generation-aware receivers. The database
regression `TestWorkbenchBindingDBChoosesOneMachineAcrossReplicas` verifies
native binding persistence, owner isolation and competing recovery. The tests
in `workbench_continuation_test.go` cover loss, no replay, stale queued calls,
sharing and cancellation. Cockpit's `TestActiveWorkbenchRenewsLeaseWithoutLosingFiles`
uses a controlled clock beyond two hours, and
`TestExplicitRecoveryUsesNewGenerationWithoutReplayingLostOperation` preserves
tombstones and distinguishes the replacement container. These tests do not
establish a two-hour live production run or restore ephemeral files.

## Feedback after a finished, unaccepted result

Ask routes a correction or request to continue to the latest finished result of
an open goal as well as to active work. `activeWorkRun` retains its original
meaning for queued-message projection. Closed/accepted goals, cancelled work,
children, and older results are not automatic-continuation candidates. Unrelated
requests still go to intake; ambiguous references still ask which goal. Discovery
uses an owner-scoped, one-row existence query for newer or nonterminal work, so an
older active run cannot disappear behind a page of terminal history.

`work.continueRun` requires interactive owner feedback, the exact observed run
version and an idempotency request id. Under one acquisition of the goal lifecycle,
workload and provider gates, it rereads ownership, open/unaccepted state, result
version, and conflicting work. Acceptance winning that gate prevents continuation;
continuation winning it makes the old acceptance stale. Unlike an explicit step
rerun, it never reopens accepted results. The request receipt and a native replan
wait are written together on the same run. Duplicate payloads reuse that receipt;
a changed payload under the same id refuses. All completed steps remain the fixed
prefix, including the former final answer. The replanner appends the remaining
work rather than asking the person to select a technical step or replaying an
old effect. The sealed source must be available before a request can dispatch.

Explicit feedback renews an execution window using the existing progress policy,
reconciled with the provider ledger when present, without resetting cumulative
usage, hard token/cost ceilings, permissions, or durable progress credits. Unknown
or malformed provider attribution refuses; native inference admission still checks
its actual phase, model route and operator limits before every call. The bounded
active evidence index starts a new feedback epoch, as it does at a progress question.

Each request has a stable observation identity and its original human timestamp.
The handler journals an intent before the run write, then seals acceptance after
it. The committed run receipt bridges a crash between those writes; an unrelated
pending intent never becomes guidance. Before replacing that bridge, another
continuation must seal the preceding receipt. Thus API-only feedback survives
later requests, and a retry of any accepted id cannot renew or dispatch again.
Observation phase writes use a timestamp strictly after the version read under
the same gate, including when another replica's clock is behind. An accepted
receipt never regresses to intent.

The run write commits continuation. A subsequent seal failure returns an honest
accepted response with `feedbackReceiptState: pending` and logs a repair diagnostic;
it cannot tell Ask the message was refused after work already resumed. A retry
seals that receipt without writing the run again. The guidance reader merges all
accepted observations with the run bridge, always using the same stable identity
and human time. A matching late Ask turn remains a delivery receipt but does not
rename or duplicate its instruction, so acknowledged page prefixes stay valid.
Routing reports continuation only after the handler acknowledges that same run.
A refusal remains attached to the selected goal instead of silently opening another.

Validation: `TestContinueFinishedResultDBAcrossReplicas` exercises two competing
replicas, durable retry, usage/prefix preservation, native replan context and
owner acceptance. `TestContinueConflictDBFindsOlderActiveRunBeyondHistoryPage`
checks long history and abandoned older work. `TestContinueFeedbackWindowUsesProviderSpendAndKeepsHardLimits`
checks actual provider counts and monetary refusals.
`TestContinueReceiptDBRecoversPostCommitFailureAcrossSkewedReplicas` checks partial
commit recovery, monotonic receipt phases, two API continuations and old-request
retry. `TestAskResultFeedbackKeepsCursorAcrossSealTranscriptAndLaterAPIRequests`
checks stable delivery across late transcript arrival and more than one query page.
The Ask continuation tests also cover chronological guidance, transport retry,
missing-transcript recovery, refused delivery, unrelated intake and ambiguity. `TestReplanFinishedResultAppendsWorkWithoutReplayingCompletedEffects`
runs the real plan validator and proves the new resume point follows completed
work. These are fixtures with the real database/plan validator; live rollout and
completion-disposition verification are reported separately.

## A step's journaled value and what crosses the mesh (2026-11-01)

A statement's bound value is journaled whole, because a resume rebinds it and
refuses (`ErrResumeResultMissing`) when a non-read statement recorded none. So a
step row can be large, and a byte cap on the journal is the wrong place to bound
it. The row stays whole; what is bounded is the copy of its event on the mesh
(`component/node/eventbridge_thin.go`).

- **Trigger:** a broadcast row event over 128 KiB on the wire. A step that binds a
  308 KB answer reaches it, because the row holds the value twice (`result` and
  `value`) and the event holds the row twice.
- **Chosen path:** the mesh copy drops its largest fields and marks them. The
  writer's own bus delivers the whole event; a live view elsewhere gets an id-only
  notification and re-reads the step; Go subscribers keep the small fields they
  decide on.
- **Alternatives:** capping `result` and `value` in the journal breaks resume;
  dropping the second copy of the value (`result` beside `value`) saves a factor
  of two and leaves the multiplication; a smaller mesh fan-out is a redesign.
- **Survives a retry or a replica change:** everything, since the store is
  untouched. The driving replica, a resume and a re-run read rows, not events.
- **Automations:** a thinned copy never fires one, since the claim key hashes the
  payload and the two copies would both run. The writer's node fires it.
- **Unverified:** the cost was measured on the real decode path and the behaviour
  is held by `component/node/mesh_oversized_row_test.go` over real streams; no
  production run has been observed with this change. Known limit: an automation
  loaded only on node types that did not write the row does not fire for a row
  this large, and the bridge's warning names every such row.

## A receipt records an engine result's rows once, without schemas (2026-11-06)

The decision above keeps a step's value whole. What a receipt stopped recording
is narrower: the parts of a query's or mutation's engine result that nothing reads
back (`component/automations/journal_step_result.go`).

- **Trigger:** a step whose result is a Bundle-backed `*memql.ExecuteResult` (a
  query's rows, the row a mutation wrote). Its receipt carried every node's
  concept schema and, for a statement that binds a name, the rows a second time
  beside `value`. Production's journaled mutation steps were about 5 KB each; a
  real `createWorkRun` result measured 12,030 bytes and its receipt now 510.
- **Chosen path:** never record a node's `schema`; record no `result` when
  `value` was recorded (`BoundRecorded`), since `value` holds the same rows in
  plain form. An unbound statement keeps its nodes, edges, root ids and meta
  minus the schemas. Flat outputs (a logic's or builtin's return, the 308 KB
  answer above) and the live `StepResult` are unchanged, and `resultFingerprint`
  is still taken from the live result.
- **Why resume does not need them:** a statement body rebinds each finished name
  from `value` (`resumedStatements`); `result` reaches only the resumed
  execution's record of steps it did not run again; a query too large to record
  as a value is read again. Readers of receipts read `value` first (Nexus step
  presentation, `work_follow`, replan evidence, compose).
- **Alternatives:** dropping a flat output's duplicate too was rejected: the
  answer validator and the replan prompt read `result.result` of those steps.
  Capping sizes breaks resume, as above.
- **Survives a retry or a replica change:** nothing moves. Rows written before
  the change keep their old receipts and resume from `value` as before.
- **Known limit:** `shouldIncludeResult`'s 100-node cut-off only recognizes a
  decoded map, so a query of more than 100 rows whose value was not recorded is
  still recorded whole in `result` (now without schemas). Resume reads such a
  query again rather than using it.
- **Tests:** `TestAMutationReceiptRecordsItsRowOnceAndNoSchema`,
  `TestBundleWithoutSchemasKeepsEveryOtherNodeField`,
  `TestJournaledResultLeavesEveryOtherResultAlone` and the Postgres-backed
  `TestResumeV1_DB_AMutationReceiptHoldsItsRowOnceAndNoSchema`, which resumes
  over a real mutation's stored receipt.

## An event firing records only the trigger it can read (2026-11-08)

A run's `triggerEvent` is written on its first version and copied by every
later one (each receipt's run write, the close), because the row is
append-only with a read-merge write. A graph event's payload is the whole row
that fired it, so a run fired by a staged inbound delivery copied the delivery's
headers and body, about 24 KB raw, into each of its versions. What it records
now is in `component/automations/journal_trigger.go`.

- **Trigger:** an event firing (triggeredBy `event:<topic>`) of an automation the
  loader could analyse (`computeJournalTriggerReads`, beside `computeReads`).
- **Chosen path:** the recorded payload keeps the keys its declared args bind,
  the `event.payload.<key>` paths its statements name, the dedup key's keys
  (`Automation.Reads`) and `id` / `nodeId`; a root run records the correlation
  its first attempt derived from the whole payload as its cause. One more key
  is kept whatever the body reads, `accountId`, because its reader is the
  executor and not the body (the next section).
- **Evidence it is enough:** resume rebinds args from the recorded payload and
  continues the recorded cause; adoption (a run with no steps) re-executes from
  it and recomputes a chain head from the dedup key's keys; the per-row budget
  reads `id` / `nodeId`; the run's account is read from `accountId` and the
  recorded topic; a body can no longer read `event.<field>` at all (refused at
  compile), only its args or the whole event.
- **What keeps the whole payload:** a body that hands `event` on or reads
  `event.payload` whole, a logic it reaches whose body names `event`, a call the
  function registry cannot resolve, any precondition, and every trigger that is
  not an event firing (a sub-automation's call, which child continuation compares
  whole; an http trigger; an operator's run). Of the shipped tree, 35 of 39 event
  automations are projected; the four that are not hand `event` to a logic.
- **Alternatives:** a separate write-once trigger row needs its own concept,
  reads and retention for every run; a storage-level reference for large
  subtrees is a storage format change. Both keep bytes nothing reads.
- **Survives a retry or a replica change:** the recorded trigger is the row's;
  a run recorded before the change keeps its whole payload and resumes as before.
- **Tests:** `TestJournalTriggerReadsAreWhatTheRunCanRead`,
  `TestARecordedTriggerResumesAsTheFirstAttemptRan` (through stored JSON, at the
  root and in a chain), `TestShippedEventAutomationsRecordWhatTheyRead`, and the
  Postgres-backed `TestResumeV1_DB_AProjectedTriggerResumesWithWhatItReads`: a
  firing with 38 KB of unread payload stores 4 versions in 3,652 payload bytes
  against 119,400 recorded whole, and resumes with the same args and cause.
- **Unverified:** no production run has been observed with the change; the share
  of production's event runs it shrinks is not measured, and the October sample
  predates the inbound handlers journaling only on write.

## A run acts in the account of the row that triggered it (2026-11-12)

Design record `docs/superpowers/specs/2026-11-12-account-row-ownership-design.md`,
section C. Every call into the engine acts in at most one account. Most calls
never state it and the engine resolves it from the actor
(`component/memql/call_account.go`). A run cannot be resolved that way: it acts
as the cluster, which belongs to no account. So the run's account is the account
of the row that started it, stated on the run's context
(`contextWithTriggerAccount` in `component/automations/executor.go`).

- **Trigger:** a run starts (`executeWithEvent`) or resumes (`ResumeFrom`). An
  adopted scheduler run re-enters `executeWithEvent` with its recorded trigger.
- **Evidence used:** the triggering event alone. Its topic names the concept
  (`graph.node.<action>.<concept>`), its kind is one of the node kinds, the
  concept's `@belongsTo` declaration comes from the concept registry, and the
  row's flattened payload carries `accountId`. A resume reads the same four off
  the trigger the run's row recorded, with the row's `callerSuppliedPayload`.
- **Chosen path:** the account is stated with `auth.ContextWithCallAccount`,
  right after the run's actor is set and before the journal opens, so the run's
  own row and every step find it. It is a context key and not an
  `AccessContext` field: the journal, the steps and borrowed authority each
  rebuild the actor beneath a run, and a field would be dropped at each.
- **What states nothing:** a concept that is cluster-wide or declares nothing
  (a field named `accountId` there means something else), a `stated` concept
  the organization rules do not govern (its own mutations wrote the value and
  nothing held it to the writer's accounts; `memql.TriggerAccountTrusted`), a
  row that has no account yet, a trigger that is not a row's event (a scheduled tick, a
  sub-automation's call, a compiled goal's dispatch), and every payload a
  caller supplied (`ExecuteWithClientEvent`, and a resume of such a run), for
  the reason such a run is kept at client origin.
- **Fallback:** a run that states nothing keeps what its caller stated, so a
  sub-automation acts in its parent's account. With nothing stated anywhere the
  engine resolves the actor: no account for the cluster's own actor, the
  author's for an authored automation.
- **Alternatives:** resolving the run's own actor gives no account for every
  core automation. Re-reading the triggering row when the run starts costs a
  read per firing and can find a later version than the one that fired. A
  field on `AccessContext` is lost at every rebuild of the actor.
- **Invariant:** a run is placed only by the write path's own event for a row
  whose account the engine filled in or the organization rules held to its
  writer's accounts. A field's name, a caller's payload, a value a concept's
  own mutations wrote unchecked, and the run's actor never place it.
- **Survives a retry, a pause or a replica change:** `recordedTrigger` keeps
  `accountId` in a projected payload whatever the body reads, and the topic is
  recorded whole, so a resumed or adopted run states the same account on
  whichever replica runs it. A projected run recorded before this change
  carries no such key and resumes with no account stated.
- **Across a mesh hop:** a step that forwards carries the account on
  `ForwardedAuthority.account_id`. `auth.ForwardedAuthorityFromContext` reads
  it off the context at the moment of the forward, a stream session's
  `forwardedPrincipal` reads it off its stream context, and
  `auth.BindForwardedContext` states it on the receiving node, over the node
  proto and over the run relay's JSON request alike. Two producers build a
  fresh system assertion instead of re-asserting one off the context, and so
  carry none: `integrations/workbench/build.go` and
  `integrations/pipelinesteps/executor.go`.
- **Tests:** `component/automations/call_account_test.go` (each condition, the
  caller-supplied refusal, the recorded key, resume, adoption and the relay
  hop), `component/node/account_authority_test.go`,
  `component/grpc/forwarded_call_account_test.go`,
  `component/auth/call_account_test.go` and the Postgres-backed
  `component/memql/call_account_db_test.go`.
- **Unverified:** the hop tests run two halves in one process. No run on a
  cluster of several nodes has been observed with the change.

## Current-step operation completion and retained partial effects

An execution previously could finish after an honest answer said its requested
operation was still unperformed. The operational step now requires a typed
completion disposition from the existing bounded reply check, including specialist
turns without a `respondToUser` envelope. Its contract combines the native current
step task, owned running step, and current owner guidance. Information requests,
conditional advice, later steps, and explicit owner deferrals do not require an
unrequested effect. Direct self-contained quick replies retain their bypass through the compiled
quick-reply recipe. Unclassified legacy agent turns receive the completion check;
their prose alone cannot establish an information-only task. Adopted turns without
a section task use the owned goal statement rather than treating a large source
document as the task. Long native instructions remain intact for ordinary routed
context admission and durable recovery; this adds no task-text length ceiling.

A satisfied operation must cite available, attributed same-run tool receipts.
Unused approvals, explicit transport errors, nonzero exits and truncated proof
cannot satisfy it. Saved domain data that describes failures remains valid source
data: only recognized receipt/transport status is checked mechanically. The model
still judges relevance and sufficiency, including reuse of a previously retained
artifact. This is a bounded semantic check, not transactional certification.

The native feedback, scope, model-ceiling, Training and knowledge fixtures route
reply review through the installed resolver and supply the strict completion
contract. They retain review-call and saved-receipt assertions; a missing provider
field must not be hidden by bypassing review or accepting a failed child step.
`TestWorkDBHumanDispatchPreservesScheduledRecovery` obtains the inference wait
identity from the installed event/timer path and retires its durable run after
each case. This keeps the subsequent all-owner startup recovery test meaningful:
it still rejects unexpected or duplicate deliveries instead of filtering them.
These fixtures compile locally without a database; execution requires native CI.

An unfinished disposition first uses the existing single durable checkpoint
continuation. Its attempt count, completed exchanges and pending reply survive a
replica change. If the operation remains unfinished, an encoded native control
receipt selects the normal replan path instead of successful delivery. Native
terminal and hard-limit signals retain precedence; quoted error strings inside
the encoded explanation cannot change classification. The explanation is exposed
only after that decision. Replanning spends the existing run retry budget; actual
budget exhaustion still requires the ordinary owner decision. The check grants no
permission and does not close or accept a goal.

A failed top-level step can contain completed effects. Before replacing it, the
planner reads bounded owner/run/step-scoped tool receipts, independently of model
prose. After installation, the new execution binding receives retained same-run
receipts independently of its generated replacement prompt. Completed prefix
bindings remain fixed. Foreign run receipts cannot certify the operation; missing,
oversized or crowded-out source previews explicitly require reconciliation before
an uncertain write. Source reads fail closed. Neither reconstruction nor a new
binding grants permission to replay a completed effect.

The authored `replanGap` prompt also states the current call grammar. An
observed replan tried `toString({ ... })`, which the language correctly refuses
as the removed object-literal argument form. New assembled objects must be bound
after the completed prefix and serialized through that binding. This is prompt
guidance, not a compiler relaxation, source rewrite, extra automatic model
attempt or permission to change completed definitions.
`TestReplanSerializesRetainedObjectThroughUnfinishedBinding` exercises both the
refused form and the valid replacement through compilation, Gate 1 and replan
installation. A valid replacement resumes at the new binding and preserves its
completed input and downstream consumer. This establishes accepted syntax and
prefix preservation, not that every model-generated replan will be valid.

Regression coverage includes `unfinished_step_test.go` at the real failure path
(zero classifier calls, quoted vendor errors, terminal precedence and retry
limits); `unfinished_operation_db_test.go` across independent engines through
`LoadReplanContext`, `InstallReplan`, `PrepareRerun` and `ResumeFrom`; and prepared
streaming/nonstreaming provider requests in `work_operation_sources_test.go`.
Reply completion tests cover specialist output, owner deferral, direct quick
replies, malformed dispositions, source attribution, refused/truncated evidence,
saved reports containing failure data, and bounded omissions. The database fixture
retains one first-file receipt and creates only the missing second-file receipt.
It establishes the native handoff and preservation contract, not arbitrary model
obedience or exactly-once effects. Live completion remains separately unverified
until the repaired runtime performs and retains the requested operations.

## Cost evidence and private machine research

| Decision | Reason and resulting path | Implementation |
| --- | --- | --- |
| Attribute provider usage to one attempt | Concurrent calls and fallbacks must not borrow a shared provider's last model or cache counts. Each observed attempt carries its own receipt cell; actual response fields replace estimates only when reported. Anthropic and OpenAI input/cache conventions normalize once. | [Usage context](../../../core/common/provider_usage.go), [provider adapters](../../../component/memql/provider_cost_usage.go), [router observation](../../../component/router/observation.go) |
| Estimate an API equivalent | Exact served-model mapping and dated official price snapshots permit reproduction. Unknown cache categories or aggregate context brackets produce ranges; aggregate model attribution is explicitly assumed. These estimates never establish actual billing or retrospectively price old unknown-model records. | [Token calculator](../../../core/costestimate/tokens.go), [reviewed quotes](../../../core/costestimate/prices.json) |
| Research a machine's utility | A separate sealed owner profile protects the precise address. The private builtin requires resolved user/personal-token authority, including the post-rotation and cross-node stamp. Research receives only locality and can propose evidence, never attest owner verification or confirm a tariff. Location revisions reject delayed results after a move. | [Energy boundary](../../../component/memql/fleet_energy.go), [research tool](../../../dsl/worker/tools.memql), [settings UI](../../../clients/os/src/apps/fleet/machines/MachineElectricity.tsx) |
| Admit a profile write | The native boundary validates ownership and bounds, fences both the machine registration and the energy-profile row (including its initial absence), then compares revisions before one owner-stamped internal upsert. A competing save invalidates that profile witness; a stale decision must be reread rather than retried as an overwrite. A concept-level raw-write guard prevents bypassing verification via another DSL spelling. Private builtin inputs declare `@secret`, which redacts diagnostics and excludes the callable from general capability discovery. Broader name-based diagnostic redaction is separate: ordinary `prompt` and `sectionKeys` remain discoverable without exposing their values in errors or logs. Public queries/events contain no private input projection. | [Mutation guard](../../../component/memql/executor_mutation.go), [builtin classification](../../../component/memql/builtin_converter.go), [redaction/discovery regression](../../../component/memql/builtin_input_privacy_test.go), [privacy tests](../../../component/memql/fleet_energy_test.go), [required-DB checks](../../../component/memql/fleet_energy_db_test.go), [prepared-decision race cases](../../../component/memql/fleet_energy_fence_db_test.go) |
| Retain an evaluation snapshot | Explicit selected artifacts, source/quality/coverage, independent verdicts and outside interventions prevent a runtime success or later repair from erasing a failure. ZIP verification establishes byte identity, while attributed review covers private free text/media. New categories extend the existing corpus; unimplemented oracles stay unverified. | [Case protocol](../../public/overview/evaluation-case-records.md), [archive utility](../../../scripts/proving/archive_case.py), [scenario catalog](../../../test/proving/goals/catalog.json) |

This slice is externally authored implementation. Local fixture screenshots and
unit checks do not count as MemQL performing its own feature work or as a live
utility lookup. Required-database checks and native CI must cover the final
revision before integration. Shared test/runtime capacity and the active Ask
run are not changed by this work.


## Interactive owner landing and bounded drafting (2026-11-06)

The installed recipe chooses the change and review order. Native `EditFiles`
expands exact unique spans inside the approved source scope; native `Land` owns
actor checks, immutable proposal identity and durable provider reconciliation.
Landing is absent from the drafting recipe's allowed operations and rejects a
Work run context. The GitHub adapter uses the current person's grant and a
single-parent, fast-forward-only update. A changed base fails rather than rebasing.
This is an explicit UI command, not a release train or standing approval.

Database regressions cover foreign owners, live workflow callers, revoked and
expired requests, changed provider permission and routing, and recovery on another
replica. Protocol tests exercise a pull-request-disabled provider, lost ref replies,
current owner credentials and a changed default branch. UI tests verify the
confirmation interval, exact commit argument, retained failures, sealed-release
history after profile changes and separate installation apply authority.

## Pinned Tailwind download recovery (2026-11-08)

Native Mac checks failed before testing when GitHub's browser download route
returned six HTTP 504 responses for Tailwind v4.1.11. The release metadata still
named the uploaded asset, and GitHub's documented asset API reached its storage.
`scripts/identity/build-css.sh` therefore tries that official API only after the
ordinary download retries fail. Existing pinned compilers and successful ordinary
downloads keep their current path; no mirror, credential or version change is used.

The fallback reads at most 1 MiB of metadata from the fixed upstream repository.
It requires the exact published tag, one matching platform asset, an uploaded
numeric asset identity, a positive size below 256 MiB and a SHA256 digest. It
constructs the API URL itself and permits HTTPS redirects only. Downloaded bytes
must match the recorded size and digest before entering the compiler cache or
being signed or executed. Temporary metadata and partial bytes are removed on
failure; API unavailability or missing verification data stops the build. The
digest proves agreement with GitHub's release metadata, not independent upstream
build provenance. A later retry resolves the same pin afresh.

`TestBuildCSSFallsBackToTheVerifiedOfficialAsset` in
`scripts/identity/build_css_test.go` covers the normal path, successful fallback,
refused metadata, failed requests and size/digest mismatch, including no signing
or execution on refusal. The existing compiler signature and version tests remain
in place. An isolated Mac validation downloaded through the real API helper,
verified and signed the pinned asset, and compiled the stylesheet successfully.
Native pipeline success is still required before releasing this source.

## Pinned installer tool download recovery (2026-11-08)

The native no-cluster installer fixture exhausted all six browser-route
attempts with HTTP 504 for the committed k3d v5.9.0 and mkcert v1.4.4 assets.
`scripts/install/install-binary.sh` now tries GitHub's official asset API only
after those retries fail, when curl and Python 3 are available. Successful
downloads, local files, non-GitHub URLs and wget keep their existing paths.

The fallback derives the repository, release tag and filename from the exact
pinned URL. It requires a published, non-prerelease tag, one uploaded asset with
that name, a numeric asset ID and a positive size below 256 MiB. Metadata reads
are bounded to 1 MiB. API URLs are constructed locally; URLs in the response
cannot redirect the lookup to a different repository or host. Transfers have
bounded time and size, with HTTPS-only redirects. Bytes must match the declared
size and the committed SHA256 before chmod or placement. An API digest must
also match that pin when present; older assets without one still require the
committed digest. No metadata response can update the pin. Failure removes
staged files through the existing cleanup trap and preserves the prior tool.

`TestInstallBinaryGitHubAssetFallback` reproduces the failed primary route and
covers exact recovery, older metadata, refused metadata, partial downloads,
size/checksum mismatch and preservation of the existing target. The full
installer script suite passes. Isolated network fixtures forced the primary
route to fail and fetched both real Linux assets through the API, verifying
their committed digests without executing them or modifying installed tools.
The native installer fixture must still pass before release publication.

## Toolchain startup and lazy Settings checks (2026-11-08)

The native provider qualification failed before starting any provider or test
because the worker's DNS resolver temporarily failed to resolve
`proxy.golang.org` while `go version` provisioned the selected Go toolchain.
`scripts/ci/delivery_artifacts.py` now permits at most three attempts for that
prerequisite, with two- and four-second backoffs. Every attempt and backoff
shares the original 600-second setup allowance, clipped to the fixture's
overall deadline. Only exit status 1 with the exact selected official toolchain
ZIP diagnostic and an allowlisted temporary DNS or transport error qualifies.
Configuration, checksum, certificate and compiler errors, test failures,
command deadline expiry and interrupted commands remain failures without retry.

The first diagnostic stays in `go-version.log`; later attempts use
`go-version-attempt-2.log` and `go-version-attempt-3.log`. A later success does
not erase the failure evidence. Offline subprocess fixtures reproduce the
observed DNS error, successful recovery, exhaustion, clipped deadlines and
permanent failures. They also prove ordinary Go test commands are not retried.

The OS shell's Settings gear check separately raced the real Settings module's
cold dynamic import against a one-second heading lookup. The test now checks
the immediate selected destination, awaits that same module inside React
`act`, and requires the real Appearance heading. Production loading and test
timeouts are unchanged. A temporary fixture delaying the real import by 1.5
seconds reproduced the original failure and passed after the correction; the
fixture is retained with validation evidence, not in the test suite. Native
checks remain required before releasing these changes.

## Passkey-reviewed goal work on an enrolled computer (2026-12-03)

Ask and OS goals can reuse the owner's current signed plan for an exact machine
operation. Fleet resolves one enrollment and records both its registration ID and
machine ID in the review. A matching operation can resolve Auto placement. An
explicit Workbench choice still requires approval to move the work. A different
machine, changed write content or wider path requires a revised plan. The
dispatcher keeps the normal caller and tool authorization and safety checks.
After waiting for capacity, the replica holding the stream checks the owner's
current kill switch, the live enrollment, the action's capability and the
current plan or session decision. Cockpit independently verifies its enrollment,
the arguments, local consent and filesystem or command restrictions.

A directory read can cover the stated subtree. An exact write or supported
single-file removal reserves the reviewed change once across replicas. A proven
pre-execution refusal releases that attempt. An ambiguous result keeps the
reservation for inspection. Opaque commands retain the existing exact command,
working directory and timeout approval. Interactive desktop, HTTP and file-write
sessions still need an expiring session grant for this run, agent, current
review and machine. Native approvals apply to that goal only. The separate UI
prototype's recurring pipeline repair is a local simulation.

The PostgreSQL checks in `TestGoalMachineClaims_DB` cover changed arguments,
re-enrollment, concurrent claims, cancellation-safe release and separately
approved commands and sessions. `TestGoalMachineAdmissionChecksLiveReceiver`
checks receiver-side refusal. The Cockpit worker tools and transfer suites
exercise the device policy, filesystem behavior and existing transfer flow.

### Human goal admission and continuation

Ask and Nexus share the same Work decision. The execution node inspects the
compiled automation and records the plan revision, concrete effects, and
destructive changes it can identify before dispatch. A tool with a newly
resolved effect can park the run for a revised plan. The identity service ties
the registered passkey assertion to the signed-in owner, exact review, plan
hash, and acknowledgement. Work consumes the one-use proof in the transaction
that records the decision and any first-use acknowledgement. A retry can
reconcile the graph projection from that durable decision.

For a direct input reference such as `args.requestId`, plan inspection binds
the value from the invocation. It reads the same parsed expression as the
executor, including when the template came from a saved JSON definition.
A changed request ID needs a new grant. Computed expressions and missing
inputs stay unresolved until execution can present their concrete effect.
The [argument binding tests](../../../app/work_goal_plan_test.go) cover both
representations. The [repository dispatch test](../../../app/work_repository_recipe_db_test.go)
checks the signed plan against the exact request ID before a provider read.

A step that parked before its first side effect can resume its exact named
call. A model step that already completed tools restores its saved receipts and
the unexecuted call IDs. The receiving replica checks the run, step, current
plan, and rerun request before resuming. This keeps completed work visible to
the next turn. The user reviews the final result separately.

The regression suite covers [Ask submission through the actual scoped write](../../../app/work_goal_passkey_ask_db_test.go),
[registered passkey challenges and concurrent redemption](../../../component/identity/http/goal_plan_db_test.go),
and [restoring signed model checkpoints across replicas](../../../integrations/work/goal_checkpoint_db_test.go).

### Retry an Ask planning failure on the same goal

On an explicit `retryWorkPlanning(runId, source)`, the server reads the
owner's original work and locks that goal against acceptance, cancellation and
another retry. It requires a failed compile on a live Ask admission, no saved
plan or steps, and no newer or live competing attempt. It derives the new run ID
from its predecessor, stamps the selected inference source, and preserves the
goal, frozen Spine, input, destination, and limits. Planner claim and passkey
review run normally. A lost response or a second click with the same source
gets the existing receipt. A different source for that same admitted retry
requires a new decision after the current attempt finishes.

The saved Ask turn follows the retry lineage when read. The source run retains
its failure for investigation. The [two-replica admission tests](../../../integrations/work/planning_retry_db_test.go)
cover delivery, authority, and prior execution.
