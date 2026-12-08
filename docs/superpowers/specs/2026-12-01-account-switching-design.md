---
title: Account switching -- a session acts in one account, chosen at sign-in and from Profile
audience: internal
status: approved by the owner on 2026-12-01; Push 1 (the engine records and carries the session's account) is on main; Push 2 (MemQL OS) is implemented and verified, with landing approved by the owner on 2026-12-08; Pushes 3-4 remain; plan docs/superpowers/plans/2026-12-01-account-switching.md
area: design
owner: znas
---

# Account switching

Date: 2026-12-01. Requested by the owner that day. His words are quoted where a
rule is his. Everything marked **(my call)** is the writing session's and is his
to overrule. A second reader checked the first draft against the code as somebody
who would have to build from it; what that changed is listed at the end.

## Why

The owner, 2026-12-01:

> "Under the profile, the user should be able to switch to another account if
> they're in multiple accounts, and that should be the same when logging in as
> well. When the user is logging in into MemQL, by default the last account that
> they selected, that's what would be selected to log in automatically. But they
> should also be able to change the account that they're logging into, and they
> should get restricted based on the role."

> "With one user account, a user can be part of multiple accounts, and even if
> you're a primary owner or primary developer, if you get access to another
> account ... when you log in to that account, you should be restricted to see as
> the role that you're playing in that account."

> "the primary owner has access to all his records and all system records. I mean
> the primary owner, not a normal owner of an account."

This is piece 3, "Sign-in and separation", of the
[accounts program](2026-11-12-accounts-program-design.md). That record decided
what a session bound to one account means (P24 to P36) and left its mechanism to
this piece. [Client approval](2026-11-28-client-approval-and-required-accounts-design.md)
then made a client account's data the client's, judged across all of a person's
accounts at once, and set aside "an account switcher, or sign-in bound to one
account" for later. This record is that later work.

## Already decided, and not reopened here

| Source | Decision |
|---|---|
| Accounts program P24 | A person in several accounts chooses one when they sign in. A URL that belongs to an account skips the chooser. A person in one account never sees one. |
| P25 | The chooser comes after the person has proven who they are, so nobody reads another person's accounts off the sign-in page. |
| P26 | The session is bound to one account. Role, apps and rows are that account's, enforced by the engine on every read and write. |
| P27 | A role is held per account. An owner who enters another account is not an owner there. |
| P28 | Inside any account, an owner or developer has full access to that account and none of the cluster tools. |
| P29 | The primary account's desktop shows the primary account's own things. Another account's are reached by switching into it, or through the Accounts app. |
| P31 | Switching happens in the Profile app and reloads the desktop behind the loading screen. |
| P33, P34 | Accounts, Identity, Cluster, Settings, Logs, Concepts, Pipelines, Fleet and Setup are in the primary account's desktop only, for owners and developers. Files, Bin, Deployables, Email, Materializer, Nexus, Ask, Training and Users are per account, by the role held there, each showing only that account's things. |
| P35 | Profile is for everyone, opened from the person's picture. It holds the account switcher, which is absent for a person with one account. |
| Client approval D5 | A row with no account is a system row, and the primary owner reaches it. |
| D7, D8 | A primary person gets into a client account only when that account adds them, at a role below the giver's. |
| D14 | From outside a client account, primary staff still create it, edit its name, contact and domain, archive it and set its apps; the primary owner replaces its owner and sees its people. |
| D16 | The operator screens for system records (nodes, sessions, audit events, logs) keep their role rules. |
| Client approval, "It has failed when" | A person's own row is hidden from that person. |
| Owner, 2026-12-01 (client approval, "Option A") | Until account switching exists, the primary owner keeps every client's operator records (the kinds only the cluster owner reaches: the store, the Shopify mirror, commerce, campaign send jobs) as himself, whether or not the client admitted him; the client's people's own records stay under client approval, at the role the client gave; primary developers and admins get nothing new. Client approval records and builds this interim rule before push B lands on `main` (the coordinator, 2026-12-01). **The end state this design delivers:** signed in to a client account, he is held to that client's role on everything, operator records included; signed in to the primary account, he has his primary powers, these operator records included. |
| Owner, 2026-12-01 (this request) | At sign-in the last account selected is selected by default and can be changed. |

## How it works today

Read on `claude/client-approval-b` (client approval push B, about to land on `main`),
at `dbcf8ba9e` and checked again at `cf3c7dce3`. Nothing below exists yet unless it is
named with a file.

**No session carries an account.** There is no acting account in a token, on the
`v1:identity:authSession` row, on `auth.AccessContext`, on the stream's hello or on
`ForwardedAuthority` as authority (`component/identity/jwt.go`,
`component/auth/access_context.go`, `component/auth/forward_authority.go`). MemQL OS
has no account state of its own and no switcher: its README and `ProfileApp.tsx` say
so, and the shell's QA fixtures deliberately do not simulate one.

**A person reaches all of their accounts at once.** The account scope
(`resolveAccountScopeMarked`, `component/memql/rowauthz_account.go`) is, for a client's
own people, every account their memberships name; for primary staff it is the client
boundary's allowed set: the primary account, every client account that placed them,
and an account their work is marked for (`client_boundary.go`). Each row is judged by
the account it records and the role the person holds there. A person's own row passes
whatever account it records (`TestAPersonsOwnRowStaysTheirsWhateverAccountItRecords`).

**The call's account is a rule, not a choice.** `CallAccount`
(`component/memql/call_account.go`) answers, in order: what an entry point stated
(`auth.ContextWithCallAccount`), nobody for no person, `self` for a cluster operator,
the scoped role's account, else the oldest membership; a person in no account acts in
the primary account only while client approval's day-one list names them. It feeds only
the stamp (`account_stamp.go`) and is documented as never an authorization input. For
the organization-owned kinds, `organizationDefaultAccount`
(`organization_ownership.go:65`) gives an operator `self`, a person with one account
that account, and refuses anybody else with `organization_required`. So MemQL OS
carries an `AccountPicker` in about thirty places, of two sorts: forms that choose where
a new record is filed (a site, a campaign, a template, a group) and administrative
choices that name the account an act is about (an invitation, an access request's
approval, a scoped role).

**Account roles are an overlay.** A client role never changes a person's cluster role
or adds a cluster capability (`account_access.go:151`). An account's own people hold
what their cluster role holds, bounded in decisions about the account by
`accountHierarchyDecision` (`account_access_policy.go:210`): a Viewer only reads, the
account's app list bounds the organization apps (Email, Deployables, the account
calendar), and Admin and above manage its people and groups. For primary staff inside a
client account the account's role bounds what they change, while their cluster role
still decides which apps they open; client approval left the app list binding them to
the owner.

**A role scoped to one account is already "one account at a time".** A role row with
`accountId` (`auth.RoleAccountScope`) is never a cluster operator, its scope is that
account only, its calls act there, and `auth.ScopedRoleMayUse`
(`component/auth/rbac_assignment.go:301`) bars it, grants included, from Cluster,
Concepts, Logs, Setup, every part of Settings but Access and API keys, and the
principal, role, admission, deployment and construct resources. Fleet needs
`MayManageFleet`. The function answers from the role's own scope, so it has no input
for an unscoped role acting in a client account.

**Streams resolve who the caller is once.** `ensureAccess` (`component/grpc/server.go`)
caches the actor for the stream's life, "clients reconnect to pick up role changes".
The account scope is re-read per request, and a judged stream re-reads where its person
is placed at most every two seconds while events arrive.

**Work that outlives a request keeps the account it was filed under.** A goal records
its account; its runs follow it (`via="goalId"`) and their steps follow the run. An
automation a row triggered acts in that row's account, and a resume states it again.
App sessions, procedure replays and restored run owners state no account and fall back
to the rule above.

**Sessions and tokens.** Every sign-in ends in one of two mint functions,
`issueSessionForUser` (`component/identity/http/token_session.go`, the code and device
grants) and `startBrowserSession` (`http/complete.go`, the cookie session), and both
write one `v1:identity:authSession` row through `createSessionRow`. The row's id is the
token's `sid`. A refresh (`refresh/rotate.go`) finds the row by its refresh-token hash,
re-reads the user row, and copies only the user id and `sid` into the new token, so
**`sid` stays the same for the life of a session** while anything carried only in an
access token is lost at the first refresh. Access tokens live 15 minutes. Streams ignore
the token's `role` and re-read the user row at open and at every in-stream token
rotation; the bff's HTTP routes use the claim. Personal access tokens are accepted only
by identity's installer route (`POST /release/installation-read`). App-session tokens
carry the owning user and the app session's id, with no session row. A badge (a shared
terminal's operator window) is a token with a role ceiling and no session id. A role
test runs on its own `mql_test_` token whose row already records the account it runs
in (`identity_role_test_sessions.account_id`). The MCP node accepts OAuth sessions that
act as the token's user. No step sits between an ordinary sign-in and the desktop
today.

**Sign-in in MemQL OS.** The shell runs OAuth with PKCE against identity's native
routes through the edge, keeps the access token in memory and the refresh token in an
HttpOnly cookie (`clients/os/src/auth/`), and reaches the desktop through `EntryPending`
and `BootCurtain`. Capabilities are re-read on connect, focus and after a grant
(`useEffectiveAccess.ts`); `MyAccess` once per connection. Live collections belong to
one connection and are dropped only by sign-out or a reload. The desktop document (its
items and its theme pack), app settings (Ask's among them) and the stored client scope
are keyed by nothing that names an account. There is no menu bar: the person's picture
is in the dock's status group and opens Profile, and it becomes Sign out when Profile is
denied.

**An account can have a front door of its own.** An account that proved its domain can
reserve `memql.acme.com`, served as `app.`, `api.` and `id.` hosts (front-door.md,
"Per-account front doors"). The edge's runtime configuration then names the account,
and identity uses the door's own WebAuthn RP id and redirect URI; the token is the same
as any other. Nothing reads that account yet. This is the "URL that belongs to an
account" of P24.

## What the owner decided in this conversation

| # | Decision | His answer |
|---|----------|------------|
| S1 | At sign-in, a person in several accounts sees the list of their accounts, after they have proven who they are, with the account they used last already selected. Continue (or Enter) takes them in; they can pick another first. A reload or a new tab does not ask again. | "List, last preselected" over going straight into the last account and switching from Profile |
| S2 | For a person in several accounts, the account the session acts in is named in the dock, just left of their picture; pressing it opens the list of their accounts. On a phone the top bar's title names it on the home screen. A person in one account sees no change. | "Dock, beside picture" over naming it only inside Profile |
| S3 | Pipelines can be given to a client account, as Email or Deployables are. Inside it, the account's Owner and Developers see only that account's pipelines and runs, with their logs, history and the usual re-run rules. The cluster's own pipelines stay in the primary account. This narrows P33, which kept Pipelines in the primary account only. | "Pipelines inside client" over showing a client's pipeline only on its deployable's page, to the pipeline's owner |

## The design

### Words

- **The session's account** is the one account a sign-in session acts in. Every
  session of a person has one, or none for a person in no account (client approval
  step 4).
- **Acting in an account** means that everything the session reads, writes and opens is
  decided in that account, at the role that account gave the person.
- **Primary staff** and **the primary owner** mean what they mean in client approval:
  an unscoped role at admin rank or above, and the person the primary account names as
  its owner.
- **System records** are the rows only the cluster owner reaches: the kinds whose tier
  is the cluster owner's alone (`@rowAuthz(clusterOwner)`, with or without a read
  floor, and no owner or account arm), the rows with no account that client approval's
  step 3 gives the primary owner, and the cluster-wide records the operator screens show
  (nodes, other people's sessions, audit events, logs).
- **An account's data** is every row recorded under it. **Its administration** is its
  people and their places: groups, memberships, invitations, access requests and
  account notices.

### 1. Where the session's account lives

**On the server, in one row per sign-in session, keyed by the session id the token
already carries (`sid`), in a table the engine owns (`session_account`).** Not in the
token, and not on the `v1:identity:authSession` concept. Tokens, refresh and the
identity service do not change.

- **Not a token claim**, because a refresh copies only the user and `sid` into the new
  token, so the account would have to be stored anyway; a switch would wait on identity
  to mint new tokens; and an access token minted before a switch would keep acting in
  the old account for up to 15 minutes.
- **Not a field on `v1:identity:authSession`**, because every refresh rewrites that row
  and an identity node of the previous release refuses to rewrite a row carrying a field
  it does not declare: during a roll, refreshes would fail and people would be signed
  out.
- **The row says** the session, the person, the account (empty for none), how it was
  set (`default`, `chosen` or `door`) and when. A switch rewrites it. A second table
  keeps **each person's last account**, one row per person, written at every choice and
  switch, and when an invitation places them (section 2).
- **It is read by session id**, from Postgres, wherever the session is served: when a
  stream opens, when a stream rotates its token, by the bff's HTTP routes that act for a
  person (the Library's file routes and the account export download), and by the MCP
  node for its OAuth sessions.
- **Neither table is exported or backed up as data.** Sign-in material never travels
  (P11), and a restored cluster starts each session again by section 2's rules.

### 2. Which account a new session starts in

At the first request of a session that has no row, the engine writes one, from the
first of:

1. **the account whose front door the request came through**, when the person is in it
   (P24). The engine resolves the door from the request's host against a live door row,
   as identity does, never from the header alone; such a row is set by `door` and
   counts as chosen;
2. **the person's last account**, while they are still in it and it is active;
3. **the only account they are in**;
4. **today's call-account rule** (`CallAccount`);
5. **none**.

Rules 2 to 5 write a `default` row. "In it" means what client approval says: a
membership that counts (for primary staff, one the account approved or the engine
placed for a recorded reason), being the account's owner, or primary staff in the
primary account by rule.

**Accepting an invitation makes its account the person's last account**, written by the
engine's acceptance (`account_invitation_accept.go`), so the first sign-in afterwards
preselects it. **(My call.)**

### 3. Choosing at sign-in (S1)

After the person proves who they are (passkey, email link, directory sign-in), MemQL OS
opens its connection and reads the person's accounts: each account they are in, their
role there, and how this session's account was set. When it was set by `default` and
they are in two or more accounts, the entry frame (`kit/EntryLayout`) shows **Choose an
account**: one row per account, its name and the person's role there as a quiet fact,
the primary account marked as such, and the session's default selected, which is the
last account in the ordinary case. **Continue** (or Enter) chooses it through the same
act as a switch, and only then does the desktop load behind the loading screen.

- **One account:** no list (P24). **No account:** no list; step 4's rules decide.
- **A front door:** no list; the session acts in the door's account. A person who is
  not in that account is told so, with Sign out, and shown nothing else.
  **(My call.)**
- **A reload or a new tab** of a session that has chosen shows no list.
- **Sessions signed in before this shipped** were set by `default`, so each shows the
  list once.

### 4. Switching (P31, P35, S2)

- **The dock names the session's account** just left of the person's picture, for a
  person in several accounts only (S2). On a phone, the top bar's title reads the
  account's name on the home screen, where it says "MemQL OS", and the app's name inside
  an app.
- **The list of accounts belongs to the shell, not to an app.** The dock's name opens
  it; Profile shows it as its **Accounts** section, absent for a person in one account;
  and no app grant takes it away, as none takes away Sign out today. So a person can
  always switch, also in an account whose rules deny them Profile. This makes the dock's
  name a second way into Profile's section, beside the picture (P35). **(My call.)**
- **Pressing another account switches.** When windows other than Profile are open, the
  press asks in place first ("Switch to Acme? Your open windows close.",
  `InPlaceAsk`), because a reload loses what they hold; with none open, it switches at
  once. **(My call.)**
- **The act** (on the stream, no new HTTP route) asks that the session is the person's
  own signed-in session (`auth.RequirePersonSession`), that they are in the account and
  that it is active; writes the session's account and the person's last account;
  records the switch (section 11); announces it across nodes (section 12); and answers.
  The shell then reloads the desktop behind the loading screen (P31): a new connection,
  new live collections, and capabilities and `MyAccess` read again.
- **Other tabs of the same browser** share the session. The shell tells them over a
  `BroadcastChannel` to reload; one that misses it has its stream closed by the engine
  and reloads then.
- **A switch that is refused** (the person was removed meanwhile) reads the list again
  and shows what is.

### 5. What acting in an account narrows (P26 to P29, and Option A's end state)

**Rows.** On every kind that records an account, a session reaches a row only when:

- the row records the session's account; or
- the row records no account and the kind's own rule admits it: a row the cluster
  provides for every account (a seeded skill, the OS site) is readable in every account
  and changed only from the primary account, as the row ownership design intended; a
  leftover with no account is reached by its author wherever they act, and by the
  primary owner in the primary account, as client approval's step 3 built; or
- **the row is the person's own and records an account they are not in**: what they made
  in an account they have left, or what the assignment filed where they cannot enter,
  stays theirs to read and edit from wherever they act, as client approval decided and
  tests. **(My call; it reconciles P34 with client approval's "a person's own row is
  never hidden from them".)**

A person's own rows recorded under another account they **are** in are reached by
switching there, which is P34's "each showing only that account's things": their notes,
files, goals, calendar entries and Ask conversations from that account wait for them
there. This is client approval's boundary predicate with the allowed set narrowed to
the one account, asked of everybody acting in an account, not of primary staff alone,
with the own-row exception kept only for accounts the person is not in. The same answer
in the same four places: the SQL predicate, the row gate, subscriptions and the write
guard.

**An account's administration keeps client approval's rules in every session.** The
narrowing is about an account's data. Who may read and change a client account's
people, groups, invitations and notices is decided as today (D14: from the primary
account, primary staff create, edit, archive and set the apps of a client account they
are not in, and the primary owner replaces its owner and sees its people). Moving rows
and exporting an account keep their own checks (P14, P13).

**In a client account,** the person holds the role that account gave them, on
everything (P27, P28):

- **Their cluster role counts there for no more than `user` (writer), the highest role
  that is not a cluster operator**; any other role counts as itself, so no account role
  raises anybody above their cluster role. The account's own rules then apply as they
  do for its people today: a Viewer only reads, Admin and above manage its people and
  groups, its app list bounds the organization apps (Email, Deployables, the account
  calendar, and Pipelines under S3), its groups' grants count. So a primary person the
  account placed at a role reaches what the account's own people at that role reach,
  and nothing of an operator: not the cluster-owner tier, not an operator's rank, not a
  read floor. This answers client approval's open question on the app list (P26) and
  closes its "read floor reaches inside a client account" limit. **(My call, from P27
  and P28.)**
- **No grant adds a cluster tool there.** The cluster tools are what
  `auth.ScopedRoleMayUse` bars for a role scoped to one account, plus Accounts, Identity
  and Fleet (P33); the function gains the session's account as an input, so the bar
  holds for an unscoped role acting in a client account, grants included.
- **No system record**, so the apps' Logs sections are not shown there either (Option
  A's end state: "signing in to a client account holds him to that client's role on
  everything, operator records included").
- **What belongs to the person is theirs in every account**, and no account's app list
  bounds it: Profile, the list of accounts, Sign out and their API keys. Their passkeys,
  sessions, access tokens, appearance, Ask preferences and machines follow them.
  **Model access does not change with the account**: who pays for a model call is
  decided as today, from the person's stored role, grants and keys.

**In the primary account,** the cluster role applies as today, on the primary account's
rows only (P29). A client account's rows are reached by switching into it, also by
primary staff the client placed; and a client's people never see the primary account's
rows, which narrows D6 ("primary-account rows behave as they do today") to sessions
acting in the primary account. **The primary owner also reaches every system record**,
a client's operator records included (Option A's end state). Primary developers and
admins reach the operator screens as their roles decide (D16) and nothing of a
client's.

**Writes and new rows.** A new row records the session's account: the call's account
becomes "the account they signed in to", the seam the row ownership design named. For
the organization-owned kinds the session's account is the default and the only choice,
and a write naming another is refused (`organization_forbidden`). So the pickers that
choose **where a new record is filed** go, and so does Statistics' "All my clients";
the pickers that choose **which account an administrative act is about** stay (an
invitation, an access request's approval, a scoped role, a group). A row of another
account cannot be changed from this session, except the person's own rows the rule
above leaves them.

**Pipelines in a client account (S3).** Pipelines becomes an organization app: a client
account holds it when its app list does, and inside it the app opens for the account's
Owner and Developers. Pipeline, run and channel rows stay readable through the account
arm they already declare. The route that serves a run's files to a developer who does
not own the run reads "Developer or above in the run's account" when the session acts in
a client account, where today it reads the cluster rank. Acts on a pipeline stay its
owner's, as the pipelines developer view and client approval decided.

### 6. Who is narrowed, and by what

Client approval needed a rule for who its boundary judges; this needs one for where a
context acts. In order:

1. **A person's own signed-in session** (the sign-in mark `LoadFromClaims` sets, and a
   `sid`): its session's account. When that read fails, the request acts in no account:
   it reaches nothing recorded under an account but the person's own rows that section
   5 leaves them.
2. **A request forwarded from such a session**: the account the originating node states
   on `ForwardedAuthority`, in a new field that carries authority, beside the call
   account it carries today. "No account" is sent explicitly. A forward from a node of
   the previous release carries no such field and is judged as today; that lasts as long
   as a roll does.
3. **Work in the person's name for something that records an account**: that thing's
   account. A goal's run, its restored owner, its agents, its app sessions and its
   procedure replays act in the goal's account (today they state none); an automation a
   row triggered acts in that row's account, an authored automation in its own; marked
   unattended work keeps client approval's marks. A switch moves none of it.
4. **Anything else in a person's name** (a badge window, an HTTP route whose token
   carries no session, borrowed authority that states no account): judged as client
   approval judges it today, across the person's accounts. A build check lists each
   such place, as client approval's unattended-work check lists its marks, so a new one
   must state an account or join the list with its reason.

**Nothing in the OS points at another account.** An approval or a result waiting in
another account is seen there; MemQL OS shows no unseen-update marks (`CLAUDE.md`). The
emails that exist today still go out. **(My call.)**

### 7. Credentials that are not a browser session

| Credential | Acts in |
|---|---|
| Cockpit's and the VS Code extension's sign-in (device code) | Its session's account, started by section 2's rules; `memql access` shows it. A command to switch is Cockpit and extension work, not this. |
| MCP OAuth session | Its session's account, read by `sid` on the MCP node. |
| Personal access token | Unchanged: it reaches only identity's installer route, which reads no account's rows. |
| App session | Its run's account (section 6, rule 3). |
| Role test | The account the test runs in, which its row already records. |
| Badge | As today (section 6, rule 4), until a badge records an account. |
| Service account, operator credential, local development shim, the server's own actors | No person: unchanged. |

### 8. One row per person becomes one per person per account

The desktop (`v1:os:desktop`), the operator agent's memory (`operatorMemory`), the
consolidation cursor and the per-person seeded agents take their id from the user id
today. Each becomes one per person per account, as the row ownership design said a
desktop would and P34 implies for Ask. An existing row stays the row of the account it
was stamped with. **What follows the person stays one per person**: the theme pack
leaves the per-account desktop for a place of its own, and Ask's preferences and the
other appearance settings stay keyed by person. MemQL OS keys the desktop cache, the
apps' stored views and the stored client scope by person and account.

### 9. A person in one account, or in none

**One account:** no list, no name in the dock, no Accounts section in Profile. Their
sessions act in that account, which changes nothing they can see, except that their
own rows recorded under an account they are not in stay theirs as before. **No
account:** no list; client approval's step 4 decides where their calls act.

### 10. Losing a place

When the person is removed from the session's account, or it is archived, their streams
there close within two seconds, nothing more is read or written there, and the shell
returns to the list, or straight into their one remaining account. **(My call.)**

### 11. Audit

- **Every choice at sign-in and every switch** writes one row of the person's sign-in
  activity (`authActivity`, the log of routine mechanics), naming the session, the
  account it left, the account it entered and how. The person reads their own; the
  cluster owner reads all. Two values join its closed `action` list. The row is
  written after the session commits and never rolls that commit back: a failed
  write is logged and returned to the caller, so the switch stands but is never
  silently unaudited.
- **A refused switch** writes an audit event (`auditEvent`, a security signal).
- What a client is told about primary staff entering their account is not in this
  work.

### 12. Across nodes

- **The state is a row in Postgres.** No node holds the session's account in memory
  except a stream's copy.
- **A switch announces itself**: an event naming the session, broadcast to every node
  by a routing rule, closes that session's streams wherever they are open
  (`account_switched`). A busy stream also reads its row again at most every two seconds
  while events arrive or requests come in, which catches a missed announcement and a
  lost place (`account_left`). An idle stream reads nothing and needs nothing.
- **Forwarded requests** carry the session's account as section 6, rule 2 says, and
  assertions minted fresh for work (`ForwardedAuthorityForUser`) state the work's
  account.
- **Subscriptions and the result cache key on it**: a stream's subscription gate uses the
  stream's narrowed scope, and the cache key names the session's account.
- **Proven with two engines**: a switch written through A closes a stream on B within
  two seconds; a forwarded AI call from a session in one account reads only that
  account's rows on the agent node; a removal on A ends the session's reach on B.

### 13. MemQL OS

- **What the shell reads**: `MyAccess` gains the session's account and how it was set,
  and one new read on the stream lists the person's accounts with their role in each,
  for the sign-in list, the dock name and Profile.
- **The sign-in list**: the entry frame, after authentication and before the desktop.
- **The dock name** and the shell's list of accounts, shown in Profile as Accounts.
- **The reload**: a switch is a fresh connection, live collections, capabilities and
  `MyAccess`; the role-test tab's separate-identity path is the closest existing
  shape.
- **Per account**: the desktop cache, the apps' stored views and the client scope keyed
  by person and account; no filing pickers; no "All my clients".
- **Interface rules**: `RecordList`/`RecordRow` for both lists, the kit's state word for
  the current account, `InPlaceAsk` for the switch, `EntryLayout` for the sign-in step,
  no badges; reviewed at desktop and phone sizes in both modes.

### 14. Rolling it out

What adds lands before what takes away, as client approval did:

1. **The engine records** the session's account, starts it by section 2's rules, answers
   the list and the switch, announces switches, and stamps new rows with it. Nothing is
   narrowed.
2. **MemQL OS shows** the sign-in list, the dock name and the list of accounts, keys its
   local caches by account, and files new records in the session's account by default.
3. **The engine adds what the narrowing needs**: one row per person per account and the
   theme's own place; Pipelines as an organization app, with the run-file rule; the
   goal's account for the work in section 6, rule 3; the new forwarded field, carried
   but not yet applied; the build check of section 6, rule 4. **Client accounts that
   already have a pipeline are given Pipelines in this step, so nobody placed there loses
   their pipelines; the release notes say so, and the primary owner can take it away.
   (My call.)**
4. **The engine narrows**: rows, the role per account, the cluster tools, system records,
   forwarded authority applied. Option A's interim rule becomes "while acting in the
   primary account". MemQL OS drops the filing pickers and "All my clients" in the same
   push.

During a roll, a node of the previous release ignores the session's account and answers
as today, and a new shell talking to an old engine reads no list and offers no switch.

## What it costs

Not measured; to be measured before step 4 is released, on a database shaped like
production's, whose CPU is short.

- Every read of a kind that records an account, by anybody acting in an account, carries
  one more condition, the one client approval already lowers for primary staff.
- A stream reads its session's row when it opens, when it rotates its token, and at most
  every two seconds while busy: one lookup by key in a small table.
- A switch writes two rows of the new tables, one activity row and one broadcast event.
- The result cache gains a term, so entries are no longer shared between two accounts of
  one person.

## Approaches considered

1. **The session's account on the server, keyed by `sid` (chosen).** Tokens and identity
   do not change; a switch is immediate on every node; each read costs one lookup by
   session id where the session is already being resolved.
2. **The account in the access token.** No read per stream, but the account would still
   have to be stored for refresh, a switch needs new tokens from identity, and a token
   minted before a switch keeps acting in the old account for up to 15 minutes.
3. **The account chosen per connection by the shell.** Each tab could act in another
   account, but nothing binds a credential to an account, every entry point would have
   to be told separately, and "the session is bound to one account" (P26) would not
   hold.

## Where this changes an earlier record

- **Client approval's own-row rule** is kept for accounts the person is not in, and gives
  way to P34 for accounts they are in (section 5).
- **Client approval D6** now holds only for sessions acting in the primary account.
- **Client approval's open question on the app list** is answered: inside a client
  account the list binds primary staff too, with their cluster role counting as `user`.
- **P33** loses Pipelines to S3.
- **P35** gains the dock's name as a second way to the list of accounts (S2).

## Not in this work

- What a client is told about primary staff entering their account.
- A Cockpit or VS Code command to switch accounts, and an account recorded on a badge.
- Switching in place on an account's front door: the list there opens another account at
  its own address, where its own sign-in applies.
- Links that carry an account, and opening one from another account.
- The end of the `accountIds` lists and scoping grants for export (left by the export
  and row ownership designs).
- P30 (the admin role as account administrator), P32 (storage) and the owner recovery
  key screen.
- The four faults found on the way (below).

## It has failed, even if its tests pass, when

- a session reads or writes a row of an account it is not acting in, other than the
  primary owner's system records in the primary account and a person's own rows in an
  account they are not in;
- a person's own row is hidden from them in every account they can act in;
- a query, a page, a live subscription and a write disagree about one row;
- a switch made through one replica is not honoured by a stream on another within two
  seconds;
- a goal started in one account acts in another after a switch;
- the primary owner, acting in a client account, reaches a system record or a cluster
  tool, or, acting in the primary account, cannot reach a client's operator records;
- somebody cannot switch back because an account's rules deny them Profile;
- somebody in one account sees a list, a name in the dock or an Accounts section;
- somebody loses an app or a pipeline on the day step 4 ships;
- a client's site stops taking its public forms, or its package stops deploying.

## What proves it

- Database tests through real engines for each rule in sections 5 and 6, with a paging
  test that a session in one account pages full pages of a kind holding several
  accounts' rows, and a subscription test that a stream in one account receives nothing
  of another's.
- Two-engine tests for section 12.
- The Accounts app's administration of a client account from the primary account, act by
  act (D14), after step 4.
- The sign-in list, the switch and the dock name in the OS suite, including the reload,
  the other-tab reload, a refused switch, a lost place and a session denied Profile;
  screenshots at desktop and phone sizes in both modes.
- The whole matrix (`make test`, the per-tag lanes, the gates, the OS suite and every
  database class the change touches, each on a fresh database), not the new tests
  alone.
- Documentation in the same push: `CLAUDE.md` (Authorization model),
  `docs/public/operate/auth/access-model.md`, `organization-ownership.md`,
  `per-row-authz-audit.md` and the OS README.

## Left to the builder

- The two tables' exact columns, their migration, and when a session's row is removed.
- The read that lists a person's accounts, its refusal codes, and the wording of the
  sign-in list, the dock name and the switch's question.
- Where the theme pack lives once it leaves the desktop, and how each one-per-person row
  derives its id per account.
- The places section 6, rule 4 lists on day one, and the reason for each.
- The order of commits inside each step of section 14.

## What the second reader changed

Corrected: the reason the session's account is not a field of the session row (only the
rolling-deploy argument stands; a read by id does not plan over the table's chunks); the
call-account rule (it has a day-one clause); the pickers (about thirty places, of two
sorts, not six forms); today's reach of primary staff inside a client account (their
cluster role still decides their apps); the phone's top bar; Option A, which is the
coordinator's relay of a decision client approval has yet to record and build. Added from
its findings: the own-row rule for accounts the person is not in, which the first draft
reversed without saying so; section 6, which the first draft lacked; what a role inside a
client account means in capabilities, and the bar on grants; the shell's list of accounts
that no grant can take away; Pipelines as an organization app with its run-file rule;
administration kept apart from data; the rollout reordered so nothing is taken away
before its replacement lands; the broadcast that reaches an idle stream; the door
resolved by the engine and the invitation's account recorded at acceptance; the theme and
Ask preferences kept per person; badges, the MCP node and the VS Code extension; the two
tables' place outside export; the cost section.

## Found on the way, not fixed here

Read in the identity code on 2026-12-01; each is a follow-up of its own:

- No production stream checks the per-person revocation counter: the interceptor that
  does is not installed on the bff (`component/identity/verifier/interceptor.go`,
  `app/transport.go`).
- A refresh does not refuse a person who has been deactivated
  (`component/identity/refresh/rotate.go`).
- Revoking a session is enforced against its first access token only, because the
  session row records that token's hash and a refresh never updates it
  (`component/grpc/auth_session_middleware.go`).
- A directory (OIDC) sign-in writes no redirect after it succeeds
  (`component/identity/http/oidc_callback.go`).
