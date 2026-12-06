---
title: Client approval for primary staff, owner replacement and required accounts
audience: internal
status: built. Approved by the owner on 2026-11-28; step 1's first half (what adds) reached main on 2026-11-29; step 1's second half (what takes away), steps 2 to 4 (replacing a client account's owner, rows with no account, required accounts) and the owner's Option A (D17) were finished and verified on 2026-12-01
area: design
owner: znas
---

# Client approval, owner replacement and required accounts

Date: 2026-11-28. Decided by the owner in conversation that evening. His words are
quoted where a rule is his. Everything marked **(my call)** is the writing session's
and is his to overrule. A second reader checked this record against the code as
somebody who would have to build from it; what that changed is listed at the end.

**For the owner, step 1 as built:** [What stops, what keeps running, and what was
decided for you](#what-stops-what-keeps-running-and-what-was-decided-for-you).
**Steps 2 to 4 as built**, each default chosen in his absence and each builder's
call with its test: [Step 2, replacing a client account's owner](#step-2-replacing-a-client-accounts-owner-2026-11-30),
[Step 3, rows with no account](#step-3-rows-with-no-account-2026-11-30) and
[Step 4, required accounts](#step-4-required-accounts-2026-11-30).

## Why

A client's data belongs to the client. Holding the primary owner's or a primary
developer's role must not, by itself, open a client account's rows. Today it does.

Routes through the row rules:

- every unscoped operator at admin rank or above is a standing member of every
  account (`resolveAccountScope` answers `everyAccount`; groups-and-grants design D6);
- for the organization-owned kinds an operator is admitted before the scope is even
  consulted (`organizationOperator`, `rowauthz_account.go:657`, `rowauthz_enforce.go:474`);
- a concept declared `@rowAuthz(owner=..., clusterOwner)` lets the cluster owner read
  every one of its rows, whichever account they are recorded under;
- `rankVisible` and `rankFloor` let a higher rank read a lower rank's rows.

Routes that do not go through the row rules at all:

- the account export and the row moves read an account's rows "with no per-row
  admission" (`integrations/accounts/move_builtins.go:20`), and the owner and
  developer roles hold both parts;
- a role test starts a session as a test persona that can join a client's group
  (`component/identity/roletest/service.go`);
- a primary person with the people-management verbs can mint a token or an enrolment
  link for a client's person and sign in as them;
- the operator credential and the local development shim are admitted as the role
  `owner` (`component/grpc/operator_stream_interceptor.go:109`).

A first implementation exists on the local branch `hold/client-approval-boundary`
(13 commits, 200 files, +4,546 / -1,232). It was kept off `main` on 2026-11-28
because its rule reached further than the owner intended and failed 8 unit tests and
at least 38 database tests in `component/memql`. It hid rows with no account from
everybody but their author, the cluster owner included, hid other people's personal
rows in the primary account from primary staff, and judged unattended work by the
person whose authority it borrows, which stopped it. This record states the rule the
owner confirmed and how it lands.

## What the owner decided

| # | Decision | His words |
|---|----------|-----------|
| D1 | One primary account, created with the cluster. Client accounts are separate. Each account has exactly one owner. A client account can exist before it has an owner of its own. | "there can only be one owner per account"; "I can create a client account ... without setting up an owner for it" |
| D2 | Every person belongs to at least one account. The primary owner and primary developers belong to the primary account. One person, one email, can belong to several accounts. | "Every user should be assigned to an account. We should make it a requirement." |
| D3 | An invitation says which account the person joins. | "you should be selecting an account" |
| D4 | A row a person writes is recorded for that person and that account. | "all the rows that are written are for that account and that user" |
| D5 | A row with no account is a system row. | "the owner is the only one that should have access to those" |
| D6 | The boundary restricts primary staff only on rows recorded under a client account. Primary-account rows behave as they do today. | chose "client account rows" over the wider rule |
| D7 | A primary person gets into a client account only when that account adds them. Nobody adds themselves. | "the account owner is the only one that should be able to add me" |
| D8 | Nobody gives a role at or above their own, with no exception. Only an account's owner makes someone a developer, and that someone may be the primary owner. | "They can only add users below themselves ... only an account owner can add someone else as a developer" |
| D9 | People who have no account today are assigned to the primary account, never as its owner. **D13 replaced the automatic placement; "never as its owner" stands.** | "assigned to the primary account for now. Not as an owner though." |
| D10 | The primary owner can replace a client account's owner at any time, and the change is announced. | "a primary account owner should be able to change a client account owner if necessary"; chose "Any time, announced" |
| D11 | It is built in small steps on `main`, not by finishing the held branch whole. | chose "Small steps on main" |
| D12 | When a client account gets its own owner, nobody from the primary side is removed. The previous owner becomes a Developer of it, the primary developers already in it stay, and the new owner is told who they are and can remove any of them. Somebody removed passes what they own in the account to its owner. On the day this ships, accounts that already have a client owner are treated the same way. | "Yes, all five" to the recommendations put to him |
| D13 | People who have no account today are not placed automatically. The owner gets the list and places each: the primary account, a client account, or deactivated. This replaces D9's automatic placement. | same |
| D14 | Primary staff not in a client account can still create it, edit its name, contact and domain, archive it and set which apps it may use, and the primary owner can replace its owner and see its people. They can no longer add or remove its people, give its people access, export it or move its rows. | same |
| D15 | When a primary developer or admin creates a client account, the primary owner stands in as its owner and the creator is in it as a Developer. | same |
| D16 | The operator screens for system records (nodes, sessions, audit events, logs) keep their role rules. "Owner only" (D5) applies to the leftover rows of account kinds that have no account. | same |
| D17 | (2026-12-01, "Option A", relayed by the coordinator.) The kinds of the pure cluster-owner tier, `@rowAuthz(clusterOwner)` with or without a read floor (a Shopify store and its mirrored data, the commerce records, a campaign's send jobs), stay with the primary owner role acting as himself, inside and outside client accounts, whether or not a client admitted him and at whatever role it gave him. Everything else is held to the role a client gave. Interim until a person chooses the account a session acts in. | "I thought those belong to system, and I thought that the primary owner has access to all his records and all system records. I mean the primary owner, not a normal owner of an account."; "even if I'm a primary owner or developer, if I'm given a role in that client, I can only access and act as that role for that client." |

Proposals of mine that he approved ("Yes, they stand"):

- **P1.** While a client account has no owner of its own, the primary owner stands
  in as its owner and can work in it and add people. Once it is handed to the
  client's owner, the primary owner is out until added back. **D12 replaced the
  second half:** the primary owner stays as a Developer, and the new owner decides.
- **P2.** When a person is in several accounts, things that belong to an organization
  (sites, campaigns, stores) keep asking which account at creation, and personal
  things (notes, files) go to the first account the person joined. No account switcher
  is added to MemQL OS in this work.
- **P3.** The boundary is built first, the required account on invitations last, and
  production is read before any deploy.

## Goals, non-goals and what would make this a failure

**Goals.** D1 to D10, each proven by tests that run real engines against a real
Postgres, on two engines where a decision crosses replicas.

**Not in this work.**

- An account switcher, or sign-in bound to one account.
- Any change to how rows are shared inside the primary account.
- The shared account calendar. It rides in the held branch and returns as its own
  step after these four. **Ported on 2026-11-30, beside steps 2 to 4 rather than
  after them, and adapted to the boundary as built ([The shared account calendar,
  after the four](#the-shared-account-calendar-after-the-four)).**
- A release or a deploy. Each step is a push to `main`; releasing is a separate
  decision of the owner's.

**It has failed, even if it passes its own tests, when:**

- a client's site stops taking its public forms, or its package stops deploying,
  because of who may read its rows;
- a row with no account is hidden from the primary owner, or a person's own row is
  hidden from that person;
- the primary owner can name themselves, or another primary person, the owner of a
  client account, or a membership a person gave themselves counts as approval;
- a query, a page of results, a live subscription and a write disagree about one row;
- the rule is a configuration switch with two behaviours to keep working.

## How it works today

Read on `main` at `6069fc3f6`. Production runs 0.32.4 (read from its health
endpoint on 2026-11-28), which contains everything described here.

**Who reaches an account's rows.** `component/memql/rowauthz_account.go` resolves a
caller's account scope. A person at admin rank or above with an unscoped role gets
`everyAccount`. Anybody else gets the accounts their active group memberships name
(`membershipsFor`). The scope feeds the `account=` argument of `@rowAuthz`, in the SQL
predicate and in the row gate. **A stream resolves its scope once and keeps it**
(`component/grpc/server.go`); only the organization-boundary kinds read membership
again for each event (`AdmitSubscriptionRow`, `rowauthz_subscription.go:158`).

**Accounts and roles.** The account hierarchy of 2026-11-26 is on `main`
([design](2026-11-26-account-hierarchy-design.md)). A client account's people are the
members of its group `acct-<accountId>`, with the role Developer, Admin, Member or
Viewer, and Owner is the one person `accounts:account.ownerUserId` names. In the
primary account an operator holds a role by rule, with no membership row. The reads
and writes are the builtins `accountAccess` and `accountAccessUpdate`
(`component/memql/account_access.go`), validated again at the store
(`component/memql/account_authority_store.go`, under a Postgres lock). What matters
here:

- **The cluster owner can already replace any account's owner.** A transfer is
  allowed to the current owner and to the cluster owner (`account_access.go:626`), to
  any active member of the account, a primary person included, and nothing announces
  it. A person who owns an active account cannot be deactivated.
- **The cluster owner manages every account as its Owner, and every primary developer
  and admin manages every client account as its Developer** (`manager()`), which
  includes placing people in it.
- **Whoever creates a client account is its owner.** `createClientAccount` needs
  admin rank and stamps the creator (`dsl/accounts/mutations.memql:98`). The store
  gives an ownerless active account the single active primary owner only when a write
  names no owner at all.
- **A client's role does not bound a primary person.** The per-account role and the
  app ceiling are skipped for operators (`accountHierarchyDecision`,
  `account_access_policy.go:40`).

**Unattended work runs on a row owner's authority.** A shopper form and an access
code act as the site's owner (`component/server/shopper_handler.go`,
`access_handler.go`), a package reads its credentials and writes its deployments as
the package's owner (`component/packages/credentials.go`), a pipeline's store writes
as the run's owner (`component/pipelinerun/store_dsl.go`). A client's sites, packages
and pipelines are usually built by a primary person, so the rows name one.

**Which account a row is recorded under.** `component/memql/account_stamp.go` fills
`accountId` on engine-managed kinds from the row's parent, else from the call
(`component/memql/call_account.go`). For a person the call's account is the primary
account for an operator, the account of a scoped role, else the oldest membership,
**and the primary account when the person has no membership at all**. That last
clause is a silent default: such a person is in no account's roster and reads none of
the primary account's shared rows. Recording is behind a one-way switch
(`AccountStampingEnabled`), and a background job assigns rows written before it
(`account_assignment.go`, state in `AccountAssignmentStates`). Tests run with
recording off, so almost no fixture row has an account.

**Kinds of concept.** `@belongsTo(account)` is engine-managed. `stated` kinds name
their own account and give an absent one a meaning of their own (a role with no
account is a cluster-wide role). `shared` kinds use "no account" to mean a row the
cluster provides for everybody (seeded skills, agents, the OS site), and the children
of such a row stay without an account for good (a knowledge domain's chunks, the OS
site's health and traffic). `@belongsTo(cluster)` kinds never have an account: nodes,
sessions, audit events. Their own role rules decide who sees them.

**Membership of the primary account's group is a grant.** It opens the primary
account's shared rows (sites, packages, pipeline runs, campaigns, audiences) to the
member at whatever their cluster role holds: a viewer reads them, a user edits them.

**Invitations and arrivals.** `v1:identity:invitation` carries optional `groupIds`
and an optional `accountId` that is "a LABEL on an invitation, never a grant". The
invite page (`clients/os/src/apps/users/InvitePage.tsx`) has an optional Groups step.
Open and domain-restricted registration create a `reader` in no account
(`component/identity/magiclink/verifier.go`).

**Measured on the local cluster only** (recording on since 2026-11-19): 35,510 newest
rows carry an account and 8,913 do not, nearly all of them cluster-wide or shared
kinds. Production's rows were not read.

## Approaches

1. **Small steps on `main`, lifting code from the held branch (chosen, D11).** Four
   pieces, each landing alone with the whole suite passing. Each is small enough to
   prove and to revert, and production can take them one at a time. It costs more
   pushes, and some of the held branch is rewritten.
2. **Finish the held branch.** Most of the machinery exists, including approval
   records and the Accounts screens. It is 200 files written for a wider rule by an
   author who ran only the new tests, so every file would need auditing for behaviour
   nobody asked for, and it would land as one large change to who can read what.
3. **Land the held branch behind a switch.** Rejected: two behaviours to keep
   working, against the rule that the engine has one.

## The design

"Primary staff" below means a person whose role is unscoped and at admin rank or
above: the primary owner, primary developers and primary admins. **(My call: admins
are included. The owner named owners and developers; admins hold the same standing
membership today, and leaving them out would leave the route open.)**

### Step 1. Client approval

**Being in a client account.** A primary person is in a client account when either
holds:

- they are that account's owner; or
- they hold an active membership in its group that somebody else put there who had
  the authority to give that role at the time: the account's owner for Developer, a
  member above the role for anything lower (D7, D8).

A membership a person gave themselves never counts. One given by a primary person who
was not in that account never counts. Two memberships are written by the engine and
do count, because each is announced to the account's owner, who can end it (D12):
the previous owner's Developer place after a transfer, and the Developer places the
one-time pass writes on the day this ships.

**Standing in (D1, D15).** A client account with no owner of its own is owned by the
primary owner, whoever created it. A primary developer or admin who creates one is in
it as a Developer. `createClientAccount` stops stamping its caller as owner unless the
caller is the primary owner.

**A primary person outside a client account owns nothing in it.** That is what lets
the boundary hide the account's rows from them without stopping anything. Three
things keep it true: they cannot create a row there (below); a person removed from
the account passes what they own in it to the account's owner, by the transfer a
leaver's rows already get, which leaves a source connection with the person who made
it; and the one-time pass below. **Not built that way: nothing changes owner, so a
built row can name somebody outside its account, and the server's work for such a row
is marked instead ("Nothing changes owner" and "Unattended work is marked, not
inferred", under Decisions made while building).**

**The one-time pass on the day this ships.** For every client account: an owner who
is a primary developer or admin is replaced by the primary owner and kept as a
Developer (D15); every primary person who owns a row in the account and is not in it
is placed in it as a Developer (D12); and the account's owner, when that is a
client's person, is sent the list.

**How much and how long. (My calls.)**

- Inside a client account a primary person has exactly the role they were given
  there. Their primary rank adds nothing: one added as a Viewer views. This removes
  the operator exemption in `accountHierarchyDecision` for client accounts.
  **Narrowed by D17 (2026-12-01): the kinds of the pure cluster-owner tier (a store,
  its mirrored data, the commerce records, a campaign's send jobs) stay with the
  primary owner role in every account, decided by his stored role, until a person
  chooses the account a session acts in.**
- Approval is recorded when it is given and lasts until somebody removes the person.
  Replacing the owner, or removing the person who added them, removes nobody else.

**What changes for primary staff acting in their own sessions.**

- Their account scope is the primary account plus the client accounts they are in.
  `everyAccount` and the `organizationOperator` admission remain only for the cluster
  acting for itself.
- A row recorded under a client account they are not in is not theirs by any of the
  row routes above. This is one predicate on account-recorded kinds, AND-ed for
  primary staff: the row's account is absent, is the primary account, or is a client
  account they are in.
- They cannot create a row in, or move a row into, a client account they are not in.
- Rows under the primary account and rows with no account are untouched by this step.

**The other ways in are closed in this step too. (My calls, from the rule that there
is no back door.)**

- Exporting a client account, and listing, moving or placing its rows, need being in
  that account as its owner or a developer.
- A role test may join a client's group only when the tester is in that account.
- Minting a sign-in credential for a person in a client account is for that account's
  managers. A primary person outside it cannot.
- **The operator credential stays outside the boundary.** It is how the cluster is
  operated and is as powerful as the Postgres password. This is stated, not solved.

**Unattended work keeps running.** A site's public forms, a package's deployments and
a pipeline's writes act for the row they belong to and are not a person reading. They
are not judged by this boundary, and after the one-time pass no such row in a client
account is owned by somebody outside it. **Built differently: such a row can be owned
by somebody outside its account, before the pass and after it, because nothing
changes owner; every place the server acts for it in its owner's name marks the work
for the row's account, and the marks are listed by component in the gate
(`unattended_callers_test.go`).**

**Administering a client account from outside it (D14).** Kept for primary staff:
creating it, editing its name, contact and domain, archiving it and setting its app
ceiling. Kept for the primary owner alone: replacing its owner (step 2) and seeing
its people, which that needs. Ended unless the person is in the account: adding or
removing its people, grants to its people and groups, exporting it, and listing,
moving or placing its rows. This narrows the 2026-11-25 developer-access record:
a primary developer onboards a client as a Developer of the account they created.

**The same answer in four places.** The SQL predicate (so a page is never short), the
row gate, subscriptions and the write guard. The held branch has the hooks for the
first, second and fourth (`AccountScopeExpression.ContentConcept`,
`contentRowAllowed`, `validateContentPlacement`); the predicate behind them is
replaced by the one above. **Subscriptions are new work:** today only the
organization-boundary kinds notice a membership change on an open stream. The
requirement is that a primary person removed from a client account stops receiving
that account's rows on streams already open, within seconds and on every replica.

**What a deploy of this step does.** A primary developer or admin keeps the client
accounts where they own something, as a Developer of each, and loses the rows of
every other client account until somebody adds them. The primary owner keeps every
account he stands in for. A client's own owner is told who from the primary side is
in their account. **Built differently: the deploy keeps nobody anywhere by itself.
The boundary is on from the deploy, and the places come when the cluster owner runs
client approval from Accounts (see "What a deploy does now", below).**

### Step 2. Replacing a client account's owner

The cluster owner can already do this, silently and with any member. This step makes
it safe:

- **Who.** The primary owner only, on any client account, at any time (D10).
- **The new owner** is a person who is not primary staff: an active member of that
  account, or somebody newly invited as its owner, in which case the change takes
  effect when they accept. Never the primary owner themselves. **(My call, unchallenged.)**
  **Built: the rule binds the account's own owner's handover too (open question 1),
  and a person whose role is scoped to another account is refused as well.**
- **One transaction** under the account authority lock: the owner reference moves,
  the previous owner becomes a Developer of the account when still active and is left
  out when not, and the account's access revision advances, as a transfer does today.
  Handing over an account the primary owner stands in for is this same action, so he
  stays as a Developer (D12).
- **Announced.** An audit event records who replaced whom, and an email goes to the
  previous owner and to the new owner through `component/identity/emailsender`, with
  no action link, for the reason the new-sign-in notice has none. The new owner's
  email lists every primary person in the account and says they can remove any of
  them (D12). **Built: the change writes its emails as rows in an outbox
  (`account_notice`) inside its own transaction, and the engine's `accountNotices`
  automation sends them; a client's own handover is announced to its new owner too
  (open question 5).**
- **Afterwards** a departed previous owner can be deactivated.
- **In MemQL OS** the action lives on the account's People tab and shows the
  announcement it will send before it is confirmed. **Built; an invitation shows
  no announcement, because its emails go when the person accepts.**

This makes access deliberate and visible, not impossible. Whoever runs the cluster
could still appoint a person they control. The record and the emails protect the
client.

### Step 3. Rows with no account

This step only ever takes access away. It gives nobody a row they could not read
before.

- **Which rows.** Engine-managed kinds, except those that follow a `shared` parent,
  whose rows the cluster provides for everybody. A `stated` kind's absent account
  keeps its own meaning. Cluster-wide kinds (nodes, sessions, audit events, logs) are
  not touched: their operator screens keep their role rules (D16). **Built: public
  kinds, and kinds whose parent the row's id decides row by row (Library artifacts,
  shares and share notices, outbox entries), are left out too (open question 9).**
- **The rule.** On top of the kind's own rule, such a row is admitted only for the
  primary owner, for the person the row names as its owner, and for the cluster acting
  for itself. A row the assignment job would not guess an account for stays its
  author's until it is placed, and the Accounts app already lists those for placing.
  **Built: a kind whose tier names no owner field has no owner arm, so its leftovers
  are the primary owner's and the cluster's alone, their author included.**
- **When it applies.** On a cluster where account recording is on and the assignment
  of existing rows has caught up for that kind (`AccountAssignmentStates`). Before
  that, a row with no account is ordinary, because nothing has been assigned yet. This
  follows the one-way state that exists and is not a new switch. Tests run with
  recording off, so this step's own tests turn it on; the existing suite cannot catch
  a mistake here. **Built per row (open question 8): where recording is on on the node
  asked, a row is cut only when its newest version is older than the kind's
  `verified_through` (the job's last finished pass) less the job's one-minute
  late-commit slack.**

### Step 4. Required accounts

- **"Has an account"** means a membership row in some account's group, or holding a
  primary operator role, which is membership of the primary account by rule.
  **Built (`accountlessFrom`): an active membership of an active group tied to an
  account, a primary-staff role, or a role scoped to an account whose own group
  stands; a role test's persona is never counted, and an account's owner with no
  membership row is in no account.**
- **Invitations (D3).** An invitation names an account, the primary one or a client,
  and a role in it. Acceptance writes the membership in that account's group. The rank
  rule of D8 is checked at issue against the inviter's role in that account. The
  invite page's account step becomes required. **Built; the account may be read from
  the account's own group the invitation carries, a role left out takes the least
  the account gives, and at acceptance only the issuer's place is asked again, not
  D8.**
- **Arrivals with no invitation. (My call.)** A domain join keeps joining that
  domain's account. Anybody else waits, with no account and no access, until somebody
  with the authority places them, as an access request does today. Nobody lands in the
  primary account by default. **Built, with two more ways in: a primary-staff role
  (a directory group's mapping, or the internal default set to one) and a role scoped
  to a client account. The cluster's internal domains and directory sign-ins wait
  like anybody else (open questions 2 and 3), and an address keeps one pending
  request.**
- **A person whose role is scoped to one client** is placed in that client's account,
  which their role already names. **Built: as a Viewer (open question 10), once by the
  day-one pass and at the first sign-in of anybody arriving later.**
- **Everybody else who has no account today is placed by the owner, one by one
  (D13).** Nothing is automatic, because membership of the primary account opens its
  shared rows. The Accounts app lists them, each with three actions: place in the
  primary account at a role, place in a client account at a role, deactivate. Until a
  person is placed nothing about them changes. **Built (Accounts > People to place);
  the owner may place into a client account he does not own, below Developer, and its
  owner is emailed (open question 4).**
- **The silent default** in `CallAccount` keeps answering for the people still on
  that list and for nobody new. It is removed when the list is empty. **Built: narrowed,
  not removed, until production's list is read empty (open question 12).**

### After the four

The shared account calendar comes back as its own step. Then
`hold/client-approval-boundary` is deleted. **The calendar is ported (2026-11-30;
`component/memql/account_calendar.go`). The held branch is still there; it is
deleted when this build is cleaned up, after the four steps land.**

## What every step proves before it is pushed

- Database tests through real engines for each rule, and a two-engine test wherever
  a decision made on one replica must hold on another: a membership added on A is
  honoured on B without a restart, and a stream open on B stops delivering a client's
  rows within seconds of the person being removed on A.
- For step 1, a paging test: a primary person not in a client account pages through a
  kind that has that client's rows and gets full pages of what they may read. And a
  test that a client site's public form and a client package's deployment still work
  when the person who built them is not in the account.
- The whole matrix, not the new tests alone: `make test`, the per-tag lanes, the
  gates, the MemQL OS suite, and every database class the change touches, each on a
  fresh database. The held branch failed here because only its new tests were run.
- Documentation in the same push: `CLAUDE.md` (the standing staff rule in
  Authorization model), `docs/public/operate/auth/access-model.md`,
  `organization-ownership.md`, `per-row-authz-audit.md`, and the invitation text in
  `user-provisioning.md` for step 4.
- For MemQL OS changes, the project's interface rules (`clients/os/DESIGN.md`).

## Before any release reaches production

With the owner's approval for the read, production is checked for:

- whether account recording is on, and the assignment state of every kind;
- each client account: its owner, and whether that owner is primary staff;
- rows in each client account that name a primary person as their owner, counted per
  kind and per person;
- rows with no account, counted per engine-managed kind;
- client accounts whose owner is a primary developer or admin;
- people with no membership who are not primary operators, with their roles.

Added for step 1's second half, which is on from the deploy (2026-11-30):

- every built row under a client account whose owner is primary staff and not in that
  account (there will be some: that is what client approval is for), and one of each
  kind exercised on a copy of production's data, to catch server work nobody marked;
- statements and time per read for a judged caller, before and after, on a database
  shaped like production's (see "What it costs" under the second half's decisions);
- the notes of the release say, first, that the cluster owner must open Accounts >
  Client approval, read its preview and run it, and that until then a primary person
  no client account has admitted reaches only the primary account and the client
  accounts they own.

Added for steps 2 to 4 (2026-11-30):

- the people in no account, read before the release: step 4's pass records them as
  they are when a node of the release first runs it, with no switch, and from then on
  a person in no account who is not on that list acts in no account;
- for the kinds step 3 covers, the rows with no account per kind and the result
  cache's hit rate before and after, since each pass of such a kind evicts it from
  every node's cache;
- the account authority lock's hold during the day-one pass, on data the size of
  production's.

## Known limit closed: the calls speech worker (2026-12-06)

Client approval left the speech worker unable to process a deployable in a client account,
because it read the site as the operator, a cluster owner, whom the boundary refuses there. The
worker credential (`mql_cwk_`,
[calls-worker-credential.md](../../public/operate/auth/calls-worker-credential.md)) reads the
site as the deployment, only where that deployable turned processing on, and the boundary itself
is unchanged: the cluster owner's own sign-in is still refused a client account it is not in.
Test: `TestWorkerProcessesAClientAccountDeployableWithoutAdmittingTheOperator`.

## Left to the builder

- How approval is recorded on a membership row. The held branch added
  `clientApprovedBy` beside the existing `addedBy`.
- The exact predicate shape and how much of the held branch's code is lifted.
- How an open stream learns of a removal. **Decided: from rows, at most two seconds
  late on every replica (second half, below).**
- Refusal codes, audit event names and the wording of the emails.
- The screens, within the interface rules.
- The order of commits inside a step, with one constraint for step 1: what adds
  (the approval record, the role bound, the stand-in rule, the transfer on removal
  and the one-time pass) lands and has run before what takes away (the scope, the
  predicate and the closed routes). Step 1 is several pushes, not one.

## What stops, what keeps running, and what was decided for you

Step 1 as it is built, on 2026-11-30. Each line names the test that holds it; a line
that no test holds says so. [Access model](../../public/operate/auth/access-model.md#the-client-boundary)
repeats these lists without the questions.

**What a deploy does now, in this order.**

1. The boundary is on. There is no switch.
   [`TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn`]
2. Nothing the server does for a client stops: every place it acts for a client's row
   in that row's owner's name marks the work for the row's account.
   [`TestOnlyTheServersOwnEntryPointsMarkUnattendedWork` keeps the list]
3. Primary people read only the client accounts they own or were admitted to.
   [`TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn`]
4. A primary person no client account has admitted, and who owns none, has the primary
   account only, whatever they built elsewhere. [`TestARecordAPersonMadeInAClientAccountIsNotTheirOwnRow`,
   `TestABuiltRowsOwnerOutsideTheAccountIsRefusedInTheirOwnName`]
5. You open Accounts, read the preview under Client approval, and run it.
   [`TestThePreviewWritesNothingAndTheRunDoesWhatItShowed`,
   `TestOnlyTheClusterOwnerPreviewsAndRunsClientApproval`]
6. From then on the places primary people already had count.
   [`TestThePassCountsAnActiveMembershipAsItStands`]
7. Whoever built something in a client account and had no place there is in it as a
   Developer. [`TestThePassPlacesABuilderWithNoRowAsADeveloper`]

Until you run it, a primary developer who built a client's site cannot open it, and
nothing in the product tells you to run it: the notes of the release that carries this
must say so first. Nothing starts it for you. [`TestNothingStartsThePass`]

### 1. Nothing changes owner

- A site, a package, a pipeline, a campaign or a rule keeps the owner it has, also
  when that person is removed from the account.
  [`TestNobodyChangesTheOwnerOfAnOrganizationRow` for a site and a package;
  `TestThePassLeavesOutSomebodyTheAccountRemoved`; nothing in this work writes a
  pipeline's owner, by reading]
- A deployable's paid call keys, bookings and calls are kept under its site's owner,
  and after a change of owner they would open nothing.
  [no test of a change of owner; `integrations/calls/store.go`, `asOwner`]
- A package fetches its source under its owner's own source credential, which never
  changes hands. [`TestSomebodyElseInTheAccountCannotConnectThePackagesSource`]
- A pipeline's fleet steps run on its owner's machines.
  [no test of a change of owner; `pipelines-substrate.md`]
- Only an email rule's owner may turn it on.
  [`TestSomebodyElseInTheAccountCannotArmARuleWhoseOwnerIsOutside`]
- A package's email sync takes a new version of a template or a brand kit as a
  person's edit. [no test; `component/memql/account_built_kinds.go` lists it]
- A removed person reads none of it in their own session.
  [`TestABuiltRowsOwnerOutsideTheAccountIsRefusedInTheirOwnName`,
  `TestAPackageOfAClientStillDeploysWhenItsBuilderIsNotInTheAccount`]

### 2. Keeps running, although the person it is done for is not in the account

Each of these is a mark, and each was decided for you.

- A shopper's form, an access code and a call on a client's deployable work from the
  first read of the site on.
  [`TestAShopperFormAnAccessCodeAndACallWorkOnASiteWhoseOwnerIsNotInTheAccount`,
  `TestTheSurfacesStillFindASiteWhoseOwnerIsNotInTheAccount`]
- An access code's session is written on such a site.
  [`TestAnAccessSessionIsWrittenOnASiteWhoseOwnerIsNotInTheAccount`]
- A call starts and sets up its media on such a site.
  [`TestACallIsStartedOnASiteWhoseOwnerIsNotInTheAccount`,
  `TestACallSetsUpMediaWhenTheSitesOwnerIsNotInTheAccount`]
- A pipeline opens and finishes its runs, records a cancel, is taken over by another
  replica, saves its heads and timings, and sends its notifications.
  [`TestAPipelineOpensAndFinishesARunWhenItsOwnerIsNotInTheAccount`]
- A run's old files are retired and its old logs are enrolled for retention.
  [`TestTheFilesOfARunAreRetiredWhenItsOwnerIsNotInTheAccount`,
  `TestTheLogsOfARunAreEnrolledWhenItsOwnerIsNotInTheAccount`]
- A package still deploys on its own, and a deploy somebody in the account starts
  still opens its record.
  [`TestAPackageOfAClientStillDeploysWhenItsBuilderIsNotInTheAccount`]
- A campaign is still sent when somebody in the account presses Send, and a scheduled
  send still comes due. [`TestAClientSendsACampaignWhoseOwnerIsNotInTheAccount`]
- A series opens its next occurrence, a journey keeps enrolling and advancing, and a
  newsletter's welcome is still sent.
  [`TestAJourneyASeriesAndAWelcomeKeepRunningWhenTheirOwnerIsNotInTheAccount`]
- An email rule keeps firing, and its breaker still records a pause.
  [`TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount`,
  `TestABreakerPauseIsRecordedWhenTheAuthorIsNotInTheAccount`]
- Mail a rate limit held back is still sent, a rule's and a pack's row's.
  [`TestARulesDeferredMailIsStillSentWhenItsOwnerIsNotInTheAccount`,
  `TestAPacksDeferredRowMessageIsStillSentWhenItsOwnerIsNotInTheAccount`]
- A provider's bounce is still recorded when the sender has become a Viewer, left the
  account or been deactivated. [`TestAProviderBounceIsRecordedWhenTheSenderLostTheirPlace`]
- Opens and clicks are still counted. [`TestAnOpenIsCountedWhenItsSenderIsNotInTheAccount`]
- An unsubscribe link and a recipient's pages in mail already sent still work.
  [`TestAnUnsubscribeUpdatesTheRecipientWhenItsSenderIsNotInTheAccount`,
  `TestARecipientsPageOpensWhenItsSenderIsNotInTheAccount`]
- An automation recorded under a client account keeps receiving that account's rows,
  an email rule's among them. [`TestAnAutomationOfAClientAccountKeepsReceivingItsRows`,
  `TestARulesAutomationStillReceivesItsAccountsRows`]
- A wholesale application is still approved, linked, mailed and accepted, and the
  store's people still publish documents and add buyers.
  [`TestAnApplicationIsApprovedWhenItsMerchantIsNotInTheAccount`,
  `TestAnAcceptanceThroughAShopperFormRestsOnThePacksOwnMark`,
  `TestAnApplicationsEmailIsRecordedWhenItsMerchantIsNotInTheAccount`,
  `TestTheStoresPeopleActOnASiteWhoseOwnerIsNotInTheAccount`]
- A review is still requested, and a reviewer's data can still be erased.
  [`TestAReviewIsRequestedAndAReviewerErasedWhenTheOwnerIsNotInTheAccount`,
  `TestALinkIssuedByHandIsWrittenAsTheSitesOwnerWhoIsNotInTheAccount`]
- A share's notice is written for a recipient who may read the file, a Viewer of the
  account among them. [`TestAViewerOfTheAccountReceivesTheShare`]

### 3. Refused, on purpose: what one person asked for, for themselves

Once that person is not in the account:

- A single send they made by hand is not retried.
  [`TestASingleSendMadeByHandIsNotRetriedOnceItsSenderIsOutside`]
- Their own authored automation is not handed the account's rows.
  [`TestAnOutsideAuthorsAutomationIsNotHandedAClientsRow`,
  `TestAnEventFiresAnOutsideAuthorsAutomationOnlyForRowsTheyMayRead`]
- Work done in their name that is not marked reads none of the account's rows and
  writes none there, their automation's run included.
  [`TestABorrowedPrimaryPersonIsJudgedByTheirStoredRole`,
  `TestABuiltRowsOwnerOutsideTheAccountIsRefusedInTheirOwnName`]
- The site preview's order observation is refused.
  [no test; `integrations/sitepreview/order.go`]
- An agent, a procedure replay or an app session acting for them is judged as them.
  [`TestWhoTheBoundaryJudgesWhenTheContextIsNotTheirSession`]
- Work they started while acting in the account stops: its next step is refused.
  [`TestWorkStartedInAClientAccountStopsAfterItsOwnerLeaves`]
- A direct share of the account's file with them is refused before anything is
  written. [`TestADirectShareOfAClientsFileWithSomebodyOutsideIsRefusedBeforeAnythingIsWritten`]
- A group share leaves them out. [`TestAGroupShareLeavesOutTheMemberWhoIsNotInTheAccount`]
- A file shared with them stops opening. [`TestASharedFileStopsOpeningWhenItsRecipientLeavesTheAccount`]
- A transfer of a leaver's rows skips the rows of a client account the person who runs
  it is not in, or is a Viewer of, and says which.
  [`TestATransferMovesWhatItMayAndListsWhatItSkipped`,
  `TestAViewerOfTheAccountLeavesItsRowsToo`]
- The transfer also says which organization rows the engine kept: none of them moves.
  [`TestARowTheEngineKeptIsReportedAsNotMoved`]

### 4. Limits, known and not solved

What only a row's owner can do stays the owner's, and the owner may be outside the
account. The account's people edit such a row through the account and cannot do these:

- Turning an email rule on, or off and on again. A Developer the account placed does
  not even read another developer's rule, as before.
  [`TestSomebodyElseInTheAccountCannotArmARuleWhoseOwnerIsOutside`]
- A pipeline's owner-keyed lists, and the machines its steps run on.
  [`TestOnlyItsOwnerSeesAPipelineInTheOwnerKeyedLists`]
- Every pipeline act a person takes: cancel, re-run, run latest, a release, allowing a
  channel, the run's detail, a SARIF report, cleaning up its files and adopting an old
  log. The owner, outside the account, cannot reach them either.
  [no test; `component/pipelinerun`, each act reads the pipeline or the run by its owner]
- A source's page shows its pipeline only to the pipeline's owner, and a notify stage
  finds a channel only among the owner's own.
  [no test; `pipelineForPackage`, `pipelineChannelForOwnerByName`]
- Connecting or changing a package's source, and hiding or restoring a repository in
  the source chooser. [`TestSomebodyElseInTheAccountCannotConnectThePackagesSource`;
  hiding and restoring: no test, `component/memql/source_connection_write.go`]
- A calls deployable's paid keys. [no test; `integrations/calls/store.go`, `asOwner`]
- A Shopify store's connection: only the store row's owner manages or reconnects it.
  [no test; `integrations/shopify/connections.go`, `managedTarget`]
- A store's wholesale settings stay tied to a site of the same owner, so a store whose
  site somebody else rebuilds cannot be tied again.
  [no test; `packs/wholesalepack/settings.go`]

Other limits:

- A rule therefore keeps running in its owner's name, and nobody else can turn it off
  and on. [`TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount`]
- A rule's owner outside the account can still fire their own rule through a borrow
  that is not their own signed-in session, such as their agent.
  [no test; `component/emailrules/fire.go`, `authorsFiring`]
- A send made by hand that names a rule is retried as the rule's mail.
  [no test; `component/campaigns/deferred_send.go`]
- A campaign send that its owner queued or scheduled before the account removed them
  still goes out: the job names the campaign's owner, not who pressed Send.
  [`TestAClientSendsACampaignWhoseOwnerIsNotInTheAccount`]
- The wholesale backfill reports an application whose owner is outside as not tied.
  [no test; `packs/wholesalepack/backfill.go`]
- An unsubscribe link from before links carried their account, signed by a person
  outside, records no opt-out and answers an error page.
  [`TestALegacyLinkOfASenderOutsideIsNotMarked`]
- A primary person who is not in an account still reads and edits their OWN rows
  recorded there: notes, Library files, shares they made. This is intended.
  [`TestAPersonsOwnRowStaysTheirsWhateverAccountItRecords`,
  `TestAPersonEditsTheirOwnRowWhereverItIsRecorded`]
- Once account recording is on, they cannot add a new row under one of those there,
  such as a new step of their own work or a new share of their own file; renewing a
  share they made still works. [`TestWorkStartedInAClientAccountStopsAfterItsOwnerLeaves`;
  no test for the share]
- A call's records follow their site, so a primary builder outside the account cannot
  read them; a site preview stays its maker's own.
  [`TestARecordAPersonMadeInAClientAccountIsNotTheirOwnRow`,
  `TestTheRowsThatFollowAnOrganizationRowAreClassified`]
- A recipient the account removes keeps their share notice listed until the share
  ends; opening the file is refused. [`TestASharedFileStopsOpeningWhenItsRecipientLeavesTheAccount`]
- Nobody is in an archived client account, so export it before you archive it: after
  that no person passes the export and row tools' account check. The cluster acting
  for itself and the operator credential still pass it but cannot export or move rows,
  which need a person's own session, so an archived client account cannot be exported.
  [`TestAnArchivedClientAccountsRowsAreReadByNobodyFromThePrimarySide`,
  `TestRequirePersonSessionRefusesEverythingElse`]
- A read of a row as it was at an earlier time is judged by the version it returns, so
  a row's history from before it moved into a client account stays readable.
  [no test]
- A mesh hop does not carry the mark: work forwarded to another node is judged there as
  the person it carries, by their stored role.
  [`TestWhoTheBoundaryJudgesWhenTheContextIsNotTheirSession`]
- A person promoted to primary staff is not judged until they sign in again; a demoted
  person's open stream is judged by the operator's role it still holds.
  [`TestBoundaryMayJudgeIsTheJudgedTestWithNoRead`,
  `TestADemotedPersonsStreamIsJudgedByTheRoleItsSignInResolved`]
- A run that started before a removal keeps the fields of the row that started it.
  [no test]
- A linked calendar key on a site whose owner is outside the site's account reads as
  not active, and its bookings do not count toward that person's busy time.
  [no test; `integrations/calls`, `nativeCalendarKeys`]
- For a call room filed before account recording began, its media saves after the
  first go unmarked until the assignment job records the room's account.
  [no test; `integrations/calls/media_signal_store.go`]
- On a deployable in a client account that never admitted the processing operator,
  processing and transcription answer `processing_not_available`: the media worker's
  lease, publish and room discovery read the site as the operator, a cluster owner, and
  the boundary refuses that person the site. You decided on 2026-12-01 to fix this after
  the push ("Fix after the push"): the follow-up gives the media worker access limited
  to the deployables that turned processing on, and is built with the Callkey capacity
  work. Deployables in the primary account are not affected.
  [no test; `integrations/calls/processing_operator.go`]
- A membership row with a role the concept refuses makes the client approval run fail,
  naming the account, and the preview does not show it coming.
  [no test; `component/memql/client_boundary_pass.go`]
- A transfer of a leaver's rows still stops where it stands at an organization's row
  with no account, and before anything moves when the leaver owns an account.
  [`TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner` for the first]
- No screen runs that transfer yet; one that does must show the rows it left.
  [no test]
- Inside a client account the cluster-owner tier no longer reaches a primary person
  but the owner role on its operator records (D17), and three reaches that name a rank
  or a create do. The read floor: primary staff at developer rank and above whom the
  account placed read its store rows and its pipeline runs from the developer floor, a
  peer Developer's runs included; the owner role reads the store anyway, as an operator
  record, and a pipeline run is no operator record.
  [`TestAReadFloorStillReachesInsideAClientAccount` for the store; the runs: no test]
- The developer-peer privacy of the account arm does not bind the owner role, so the
  primary owner the account made a Developer reads a peer Developer's rows that the
  account arm shares, which its own Developer does not. [no test;
  `component/memql/account_access_policy.go`, `resolveDeveloperPeers`]
- A create takes the cluster-owner escape still: a judged owner the account made a
  Member or more can file there, through the raw insert, a row naming another person as
  its owner, which they then neither read nor change. And the tier's create admission
  reads the role on the context, so a demoted owner whose session still says owner,
  placed at Member or more, can file there a row of a kind the tier gives the cluster
  owner alone, which he then neither reads nor changes. The owner role files such rows
  in any account, as D17 says. [no test; `component/memql/rowauthz_insert_stamp.go`,
  `create_rank_floor.go`]

### 5. For you to decide

Each with what was done meanwhile.

- How should ownership of a built thing move, kind by kind? Meanwhile it does not: D12's
  last clause (a removed person's things pass to the account's owner) is not built.
  [`TestNobodyChangesTheOwnerOfAnOrganizationRow`]
- Should a client's app list bind primary staff who are in the account? Meanwhile it
  does not: the role the account gave binds them, and in decisions about the account so
  do the grants of its groups. [`TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds`,
  `TestAClientGroupsDenyBindsThePrimaryOwnerInThatAccountAndNowhereElse`]
- May an explicit share cross the boundary, as the account's consent for that one file?
  Meanwhile it may not. [`TestADirectShareOfAClientsFileWithSomebodyOutsideIsRefusedBeforeAnythingIsWritten`]
- Should an authored automation be handed only rows its author's tier admits, for
  everybody? Meanwhile only the boundary is asked, and only about the people it judges;
  a client's own member still receives fields of rows they could not read, as before.
  [`TestAClientsOwnMembersAutomationIsUntouched`]
- The whole-user transfer reported organization rows as moved when the engine had kept
  their owner. It now says which rows it left and why, and still stops where it stands
  at an organization's row with no account.
  [`TestARowTheEngineKeptIsReportedAsNotMoved`,
  `TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner`]
- You approved two places that mark work as unattended, a shopper's form and an access
  code. Every place that marks now, with the reason for each, is the gate's list.
  [`TestOnlyTheServersOwnEntryPointsMarkUnattendedWork`, `unattended_callers_test.go`]
- An account's own managers see the name and email of primary staff as people they can
  add. [`TestTheRosterOffersPrimaryStaffToTheAccountsOwner`]
- Should a provider's consent event be filed under its campaign's account? Meanwhile it
  names none, so for a campaign whose owner is primary staff it is refused, as before.
  [no test; `component/campaigns/feedback_ingest.go`]
- Should a cluster owner outside a client account keep disconnecting its pipelines?
  Meanwhile he can, as before. [no test; `component/pipelinerun/connect.go`]
- The operator credential and the server's own actors reach every account; the
  credential is as powerful as the database password. This is stated, not solved.
  [`TestTheClusterActingKeepsEveryAccount`, `TestOnlyAnAccountsOwnerOrDevelopersHandleItInBulk`]
- Seen on the way and not changed: erasing a reviewer returns before redacting when the
  request's own write fails. [no test; `packs/reviewspack/erase.go`]

### Decided for you while building, each yours to overrule

- Who the boundary judges is read from the person's stored role whenever their context
  cannot show that its role is their own signed-in session's.
  [`TestWhoTheBoundaryJudgesWhenTheContextIsNotTheirSession`,
  `TestAnAuthorsWriterContextIsJudgedByTheirStoredRole`]
- A token still carrying an operator's role after a demotion is judged.
  [`TestAStaleOperatorRoleOnTheContextIsStillJudged`]
- A person holding the non-operator role their own sign-in read is never judged and
  costs no read. [`TestBoundaryMayJudgeIsTheJudgedTestWithNoRead`]
- When a judged person's role cannot be read, they get no account for that request but
  the one their work is marked for, the primary account included. [`TestAFailedRoleReadOpensNothing`,
  `TestAFailedRoleReadHoldsForTheOwnSessionOfTheSameRequest`]
- A call's records and an access-code visit follow their site and are not a person's
  own rows; a preview grant and what it observed stay their maker's.
  [`TestTheRowsThatFollowAnOrganizationRowAreClassified`]
- A second person borrowed inside marked work keeps the first person's reach, as before.
  [`TestANestedBorrowInsideMarkedWorkInheritsTheFirstPersonsScope`]
- A run's trace is read only by whoever may read the run; before, anybody who knew the
  run's id read it. [`TestATraceIsReadOnlyByWhoeverMayReadTheRun`]
- A campaign's queued send is the campaign's own work and keeps going; only a single
  send made by hand is one person's wish.
  [`TestAClientSendsACampaignWhoseOwnerIsNotInTheAccount`,
  `TestASingleSendMadeByHandIsNotRetriedOnceItsSenderIsOutside`]
- A rule is fired with its account's reach only when the call is its own owner's and
  not their signed-in session. Anybody else fires it only as themselves, unmarked:
  somebody who cannot read the rule fires nothing, and anybody who can (a client's own
  member, a primary person in the account) can call the fire builtin directly, with an
  event of their own, and send the rule's mail in their own name, as before this step
  (for a row-address rule the recipient is read off that event). The builtin is not
  gated to the generated automation.
  [`TestOnlyTheRulesOwnFiringIsMarked`,
  `TestAnybodyWhoReadsARuleFiresItAsThemselvesByACallOfTheBuiltin`]
- A pack's held-back row message is sent like a rule's.
  [`TestAPacksDeferredRowMessageIsStillSentWhenItsOwnerIsNotInTheAccount`]
- A bounce is recorded with the operator's reach the receiving server gave it, so a
  sender who became a Viewer or was deactivated still has the outcome recorded.
  [`TestAProviderBounceIsRecordedWhenTheSenderLostTheirPlace`]
- A deployable's public surfaces read its site plainly first, and only when that finds
  nothing read it again for its account, requiring its owner to be the one the edge
  named. [`TestTheSurfacesStillFindASiteWhoseOwnerIsNotInTheAccount`]
- The operator credential and the server's own actors pass the bulk tools' account check
  for any account, so they keep listing and counting its rows; exporting and moving rows
  need a person's own signed-in session, which refuses them all, as before; a person
  needs to be its Owner or a Developer.
  [`TestOnlyAnAccountsOwnerOrDevelopersHandleItInBulk`, `TestRequirePersonSessionRefusesEverythingElse`]
- A client's manager may not grant on their group while it holds a primary person who
  outranks them. [`TestAClientsManagerCannotGrantOverAPrimaryPersonWhoOutranksThem`]
- A client's deny on its own group no longer stops a primary developer's role tests;
  inside that account it still binds.
  [`TestAPrimaryDeveloperInAClientGroupThatDeniesCanStartARoleTest`,
  `TestAClientMemberOfThatGroupIsStillBoundByItsDeny`]
- Client approval also gives you a client account whose row names no owner.
  [`TestThePassGivesAnOwnerlessClientAccountToThePrimaryOwner`]
- It judges each person by their newest membership row.
  [`TestThePassJudgesAPersonByTheirNewestRow`]
- The previous owner of an account it moves to you is placed as a Developer, whatever
  role their own row held. [`TestThePassMovesADeveloperOwnedAccountToTheOwner`; a row
  that held another role is not tested]
- A run pressed while another node runs it is refused in words.
  [`TestARunWhileAnotherNodeRunsItIsRefusedInWords`]
- A run is recorded in the audit trail, in the run's transaction, as `client_approval_run`
  naming who ran it and what it changed in counts, also when it changed nothing.
  [`TestARunRecordsWhoRanItAndWhatItChanged`, `TestThePassJudgesAPersonByTheirNewestRow`]
- Turning on joining by domain needs a manager of the account; on an archived account a
  primary person may not. [`TestJoiningByDomainNeedsAManagerOfTheAccount`; the archived
  account: no test, `component/memql/account_authority_store.go`]
- An open stream, and the gate that hands rows to an authored automation, follow a
  removal within two seconds on every replica.
  [`TestAStreamStopsDeliveringAClientsRowsWhenThePersonIsRemovedOnAnotherReplica`,
  `TestBeingAddedOpensTheGateOnAnotherReplica`]
- A stream a person's own sign-in opened is judged as their own session.
  [`TestAPersonsOwnStreamIsTheirOwnSessionAtFanOut`]
- A Viewer of a client account changes none of its rows but their own.
  [`TestAViewerOfAClientAccountCannotChangeAnyOfItsRows`]
- Inside a client account the cluster-owner tier gives a primary person nothing more:
  on its rows the tier's cluster-owner read arm and the write guard's cluster-owner
  escape do not apply to them, so the primary owner a client placed reads and changes
  what its own member at that role does, and no longer reads its members' private
  folders, files, beliefs and work. The operator credential still reaches them; it is
  the break-glass.
  [`TestAPlacedPrimaryPersonReadsWhatAClientsOwnMemberAtTheSameRoleReads`,
  `TestAPlacedPrimaryPersonChangesWhatAClientsOwnMemberAtTheSameRoleChanges`]
  You overruled the rest of it on 2026-12-01 (D17, "Option A"): rows the tier gives
  the cluster owner alone, such as a client's quotes, its store and the store's
  mirrored data, stay with the owner role in every account, decided by the stored
  role, until a person chooses the account a session acts in.
  [`TestTheOwnerRoleReadsAndChangesAClientsOperatorRecordsWithNoPlace`,
  `TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing`]
- The server's marked work writes in the marked account although the person it borrows
  holds no role there that would let them.
  [`TestAShopperFormStillWritesToAClientsSiteWhoseBuilderLeft`,
  `TestUnattendedWorkKeepsTheAnswerItHasToday`]
- Work in a primary person's name that names no organization for a site or a campaign
  is refused, as before, rather than filed under the primary account; only their own
  session takes the primary account by default.
  [`TestABorrowedPrimaryPersonsOrganizationRowWithNoAccountIsRefusedAsOnMain`]

## Decisions made while building

Made by the building session on 2026-11-28 and 2026-11-29, after the owner approved
this record and asked for it to be built end to end. Each is the builder's and is
his to overrule. The reasons are from reading the code. The list below is the first
half of step 1 (what adds); [the second half](#second-half-what-takes-away-2026-11-30)
(what takes away) follows it, and what it decided for the owner is listed, one line
each, in [What stops, what keeps running, and what was decided for you](#what-stops-what-keeps-running-and-what-was-decided-for-you).

- **Who "the primary owner" is.** The person the primary account names
  (`ownerUserId` of the `self` account), when that person is an active user who
  holds the owner role. Not "the one user whose role is owner": the store keeps a
  cluster to one owner, but test databases hold many, and the test harnesses of
  several components create client accounts as a developer and rely on owning
  them. A primary account that names somebody who does not hold the owner role
  stands nobody in. The one-time pass names the primary account's owner before it
  does anything else.
- **A cluster with no owner.** A developer or admin who creates a client account
  there keeps it, as before, and nothing is refused. The one-time pass, when it is
  run, answers "not done" until the cluster has its owner, then moves the accounts
  that exist when it runs. It runs once: an account created after it has
  completed, at a moment when the primary account names nobody who can stand in,
  stays with its creator and nothing moves it later.
- **How a client admits a primary person.** Before this work nobody but the cluster
  owner and primary developers could place a person who was not yet in an account;
  a client's own people could only invite. An account's own managers (Admin and
  above in it) can now place primary staff, at a role below their own. They see
  primary staff, by name and email, in the list of people they can add. They still
  cannot place anybody else who is not in the account.
- **What counts as approval.** A membership counts for a primary person when the
  person who gave it was in the account at Admin or above and above the role given
  (`clientApprovedBy` on the membership row), or when the engine wrote it for one
  of three recorded reasons (`origin` is `transfer`, `boundary` or `creator`).
  A removal by any path ends it. A membership the cluster owner gives from a
  standing role, without the role in the account to give it, does not count. An
  edit from outside the account cannot widen an approval: one that does not raise
  the role keeps what the account approved, and one that raises it leaves the
  membership uncounted.
- **Nothing changes owner.** D12's last clause, "somebody removed passes what
  they own in the account to its owner", is NOT built. It was approved on the
  builder's statement that a working transfer of a leaver's rows existed, and that
  statement was false: the whole-user transfer reports an organization's rows as
  moved while the engine puts the old owner back (see "Found on the way" below).
  A first build of the clause added a write of its own that went past the engine's
  rule. The review of this whole half found what that rule protects, and the
  build was taken out. On `main` the engine restores the stored owner on every
  write to an organization-owned row recorded under an account, and these key on
  a row's owner:
  - a deployable's paid call keys, its bookings and its calls are kept under the
    site's owner, and after a change of owner they open nothing;
  - a package fetches its source under its owner's own source credential, which
    never changes hands;
  - a pipeline's fleet steps run on its owner's machines;
  - only an email rule's owner may arm it;
  - a package's email sync takes a new version of a template or a brand kit for a
    person's edit.

  What happens instead: a removed person's built rows keep their owner and keep
  running. The second half marks the server's work for such a row as unattended,
  so it goes on once the boundary stops that person reading it; in their own
  session they will read none of it. The fifteen kinds people BUILD (a site, a
  package, a pipeline and its channels, a campaign and its series, a journey, an
  email rule, a newsletter binding, a sender identity, an audience, a template,
  an email layout, a brand kit and test settings) are still told apart from the
  records of what happened, but only to decide whom the one-time pass places.
  How ownership should move, kind by kind, is the owner's to decide.
- **An admin who creates a client account** keeps reading and editing that
  account's own record through their Developer place in it. Without this the
  stand-in would have hidden from an admin the account they had just created.
- **Unattended work is marked, not inferred.** Where the server acts for a row with
  nobody reading, it marks the work with the row's account. In this half two places
  do: a public form and an access-code call. A build check fails when another place
  starts marking, because each one is a way around the boundary and is the owner's
  to decide. The second half adds more, one function per component, and the build
  check lists them with the reason for each (`unattended_callers_test.go`).
- **The one-time pass** is recorded in a table of its own, with no switch, and
  runs once. Nothing starts it but the cluster owner, from Accounts > Client
  approval, after a preview (second half, Task B11). It counts existing places as
  they stand:
  an active membership of a primary person that nobody in the account gave is
  made to count with the role it already says, never raised, which also keeps the
  previous owner of a transfer made before this half. It places a primary person
  who built something in the account and has no membership row there as a
  Developer, as D12 says. It leaves out somebody an account removed, and does
  nothing else about them. What it would tell a client's owner is kept in a second
  table, only for an account whose owner is an active person who is not primary
  staff, and it lists the people the pass placed or made count, not a previous
  owner it kept; step 2 sends it. It finds who built what before it takes any
  lock, so the account authority lock is held for one identity load and the
  writes; that part is to be measured before the pass is run on a large
  installation.
- **A client account's group binds primary staff only in decisions about that
  account.** A group grant replaces the role's answer for every member of the
  group, and this half puts primary people in clients' groups in three ways (the
  account admits them, the primary owner stands in, the pass). A client's deny on
  its own group would have barred the cluster owner from an app on the whole
  cluster, and its allow would have given a primary admin an app their role lacks.
  For primary staff the groups of a client account are therefore left out of
  every decision that is not about that account (one about the cluster or about
  another account), allow and deny alike, while in a decision about the account
  they bind them as they bind the client's own people, so a deny on a client's
  group still keeps them out of that organization's data as on `main`, and the
  grant writer's rank check is the one on `main`. Nothing changes for anybody
  who is not primary staff, and for primary staff, in decisions about the
  cluster, nothing else changes for a custom group with no account or for a
  group of the primary account. Managing groups is decided as the engine
  decides about one organization, for a cluster operator as for the client's
  own people: for a client's groups only that client's groups and the groups of
  no account count, and for a group of no account only the groups of no
  account. So when an operator manages groups, another client's group and the
  primary account's group no longer count, where `main` counted every group of
  theirs. Starting a role test is decided about the cluster and follows the
  rule both ways (second half, Task B12): its deny check asks which groups bind
  through the resolver's own function, so a client's deny on its own group no
  longer stops a primary developer's tests while every other group's deny
  still stops all of them, and what the developer holds is resolved the same
  way, so a client group's allow does not count toward it and a test `main`
  allowed only because of such an allow is refused. Inside the account the
  deny still binds them, and the persona of the account's role carries it.

### Second half (what takes away), 2026-11-30

How the rule was built. Each choice made for the owner is listed, one line each with
its test, in [What stops, what keeps running, and what was decided for
you](#what-stops-what-keeps-running-and-what-was-decided-for-you); this part records
the mechanism and what it costs.

- **Who is judged** is one function, `humanContentOperator`
  (`component/memql/client_boundary.go`), in four steps. Not a person (no actor, the
  cluster acting for itself, the anonymous actor, a connector): not judged. An actor
  that acts for no person (every id under `system:` and `cluster:`, the operator
  credential's among them) or the local development shim: not judged. A context
  whose role is not provably the person's own signed-in session (borrowed authority,
  an actor the server built, a token's claims, a forwarded hop, a badge, a role test):
  judged by the person's stored role, read once per request, or by an operator's role
  on the context that is no stand-in; a read that fails judges. Otherwise the role
  their own sign-in read (`TestWhoTheBoundaryJudges`,
  `TestWhoTheBoundaryJudgesWhenTheContextIsNotTheirSession`,
  `TestAStaleOperatorRoleOnTheContextIsStillJudged`).
- **What they reach** is the allowed set: the primary account, the client accounts
  `clientAccountRoles` places them in (read from rows on every request), and the
  account their work is marked for. A failed read of their role leaves only the
  marked account (`TestAnUnattendedAccountJoinsTheAllowedSet`,
  `TestAFailedRoleReadOpensNothing`).
- **The predicate** is one expression per kind, AND-ed onto every read of a kind that
  records an account and asked of every row on its way out: the row's account is
  absent, is the primary account or is in the allowed set; on a kind whose rows are a
  person's own, or the row names the caller as its owner. An organization's row,
  built or record, is never a person's own, and neither is the server's record of a
  site (a call's rows, an access-code visit). The SQL half and the row gate read one
  lowered expression, so a page is never cut after it was fetched
  (`TestTheBoundarySqlMatchesTheRowGate`, `TestAPageOfAKindWithAClientsRowsComesBackFull`,
  `TestTheLoweredBoundaryHasTheStatedShape`).
- **Writes are judged twice.** The stored row is asked the read's question in the
  write guard ahead of its escapes, and a Viewer changes nothing in the account but
  their own rows; the row about to be stored is held to accounts the caller is in at
  Member or above. Internal origin lifts neither (`TestAPrimaryPersonCannotEditAClientsRowThroughTheClusterOwnerEscape`,
  `TestAPrimaryPersonCannotCreateARowInAClientAccountTheyAreNotIn`,
  `TestAViewerOfAClientAccountCannotChangeAnyOfItsRows`).
- **Inside a client account a primary person has the role it gave them** and their
  primary rank adds nothing; outside it they are barred from every decision about it
  (`TestAPrimaryPersonOutsideIsBarredFromEveryDecisionOfThatAccount`,
  `TestThePrimaryOwnerAddedAsAViewerCannotWriteInThatAccount`). The account's app list
  and their app assignment do not bind them, which is the limit the owner is asked
  about (`TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds`).
- **The cluster-owner tier opens nothing more inside a client account** (the
  controller's ruling on the whole-branch review, 2026-11-30). On a row recorded under
  a client account the tier's cluster-owner read arm and the write guard's
  cluster-owner escape do not apply to a judged person, so the primary owner a client
  placed reads and changes what its own member at that role reads and changes. The
  arm is ANDed in SQL with a node the read lowers per caller, the row gate asks the
  same expression, and the guard holds the escape for such a stored row
  (`component/memql/client_boundary_cluster_owner.go`). It covers every kind with the
  arm or the escape whose rows record an account, the `v1:calendar:` kinds included,
  which is how the escape reached a client member's agenda. The primary account's rows,
  rows with no account, the cluster acting for itself, the operator credential and
  internal origin are unchanged, and the result cache needs no new term: the node
  lowers by the judged answer, which the `boundary:` term states, and by the role on
  the context, which the actor term names
  (`TestAPlacedPrimaryPersonReadsWhatAClientsOwnMemberAtTheSameRoleReads`,
  `TestAPlacedPrimaryPersonChangesWhatAClientsOwnMemberAtTheSameRoleChanges`,
  `TestTheClusterOwnerArmsKeyMovesWithTheJudgedAnswer`). The owner narrowed this
  ruling for his own role (D17, next bullet).
- **The owner role keeps the operator records** (D17, the owner's decision "Option A",
  2026-12-01, relayed by the coordinator). His words: "I thought those belong to
  system, and I thought that the primary owner has access to all his records and all
  system records. I mean the primary owner, not a normal owner of an account." And on
  a client's roles generally: "even if I'm a primary owner or developer, if I'm given
  a role in that client, I can only access and act as that role for that client."
  - *What.* An operator record is a kind of the pure cluster-owner tier,
    `@rowAuthz(clusterOwner)` with or without a read floor, whose rows record an
    account: 83 kinds on this branch, the Shopify store (the one with a read floor),
    the 65 kinds mirrored from it and its compliance jobs, nine commerce kinds, a
    campaign's send jobs and suppressions, two email records (a connection's state and
    a send operation), an account's front door and custom domains, and the outbox. For a
    person who acts in the owner role by their stored role they are exempt from the
    boundary's read half, its write half (the Viewer's rule included), its placement,
    the stamp's check of an account a write names, and the previous bullet's hold:
    in every client account, with a place or without one, at any role
    (`ownerKeepsOperatorRecord`, `component/memql/client_boundary_cluster_owner.go`).
    The tier then decides, as on the primary account's rows
    (`TestTheOwnerRoleReadsAndChangesAClientsOperatorRecordsWithNoPlace`,
    `TestTheOwnerRolePlacedAsAViewerStillReadsAndChangesThem`,
    `TestTheOwnerRoleFilesANewOperatorRecordInAClientAccountWithNoPlace`,
    `TestTheStampLetsTheOwnerRoleNameAClientAccountOnAnOperatorRecord`).
  - *Everything else as built.* A client's people's own rows (the owned tier with the
    cluster-owner second arm) keep the boundary and the hold for the owner too, at every
    role a client gives him (`TestAtEveryPlaceTheOwnerHoldsOnlyItsRoleOnAMembersPrivateRow`);
    a primary developer's or admin's read floor stays under the boundary
    (`TestAPrimaryDeveloperWithNoPlaceStillReadsNoClientStore`); a client's own people
    gain nothing (`TestAClientsOwnOwnerReachesNoOperatorRecord`); the cluster acting for
    itself and the operator credential are not judged and are unchanged
    (`TestTheClusterAndTheOperatorCredentialStillReachEveryOperatorRecord`).
  - *Who is the owner role.* The answer widens what a person reaches, so it is the
    person's STORED role, read as the boundary reads one, once per person per request
    (`primaryOwnerActs`), and never the role on the context: a person demoted from owner
    whose session still says owner gets nothing, in his own session and in a borrow of
    him alike (`TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing`). In his own
    signed-in session the stored role is read only when the session's role is the
    owner's too, so a person promoted to owner whose session still holds a lower role
    reads what that role reads until their next sign-in, as every other gate treats a
    promotion; the allowed set is fixed before that read, so a read that fails
    withholds the exemption and nothing else. Elsewhere (a borrow, an actor the server
    built, a token's claims, a forwarded hop) the stored role alone decides, which the
    judged test has read already. Read from rows on every request, so a demotion
    written on one replica is the answer on another at its next request
    (`TestTwoReplicasAgreeOnTheOwnerRolesOperatorRecords`). The answer is entered in the
    `boundary:` cache term, because a demoted owner keeps his id, his places and his
    session's role. One person is answered two ways meanwhile: somebody promoted to
    owner whose session still holds a lower role is exempt on a context that is not
    that session (a borrow, a forwarded hop of it) and not in the session itself, until
    a sign-in resolves them again. Both answers are about somebody whose row says owner.
  - *What it costs.* The owner's own session now reads his stored role once per
    request (the cache key asks on every plan of his); nobody else pays a read.
  - *Interim, and the planned follow-up.* This holds until account switching exists: a
    separate design session, "Account switching at sign-in and in Profile", is designing
    a per-session account choice. Once it exists, signing in to a client account holds
    the owner to that client's role on everything, operator records included, and this
    exemption is removed.
- **The unattended mark belongs to one borrow.** It records who the actor is when it is
  set and holds only while that person is still the actor, so the borrow comes first
  and the mark wraps it (`TestTheMarkHoldsOnlyForThePersonItWasSetFor`). A request
  resolves one account scope per mark (`TestAMarkAddedInsideARequestIsSeenByItsScope`).
  Each component borrows and marks in one unexported function, and the build check
  lists each function, its file, the functions its callers go through to get the same
  marked borrow, the number of call sites of each and why it marks
  (`unattended_callers_test.go`; `component/auth/unattended.go` says what the mark is).
  Work one person asked for for themselves is not marked, on purpose.
- **The account a mark names is the server's own word**: read off a row in the same
  call, signed into a link the server made, or read by the engine itself when only an
  id is in hand (`RecordedAccountOfRow`, one row; `TestRecordedAccountOfRowIsTheEnginesOwnRead`).
- **An open stream learns of a removal from rows**, read again at most every two
  seconds while events arrive, on every replica; the gate that hands rows to an
  authored automation keeps its answers for the same window. An epoch held in one
  node's memory was rejected, because a removal made on another replica would not
  reach it (`TestAStreamStopsDeliveringAClientsRowsWhenThePersonIsRemovedOnAnotherReplica`,
  `TestAStreamReadsMembershipAtMostOncePerWindow`, `TestBeingAddedOpensTheGateOnAnotherReplica`).
- **`MyAccess` says who is primary staff.** `primary_staff` is set for a person the
  boundary judges; `every_account` is the cluster acting for itself and never a person;
  `account_ids` is a primary person's allowed set (`TestMyAccessNamesAPrimaryPersonsAccounts`,
  `TestMyAccessReportsEveryAccountForTheClusterItself`).

**What it costs, not measured at production's size.** Production's database is short
of CPU, so measure statements and time per read for a judged caller, before and
after, on a database shaped like production's, before the release.

- A judged person's request reads where they are placed (their user row, every account
  row, their own memberships and the groups those name), cache hits included; off
  their own session it also reads their stored role. Measured on the test cast, for one
  read: 7 statements from the cache and 13 fresh for a borrowed primary developer
  reading every site, and 3 and 4 for a primary developer in their own session reading
  notes or agents, where a client's own member pays 1 and 2.
- A judged person's decision about a client account loads that account's state over
  one directory read per request: 12 statements naming an identity concept for one
  read of every site, whether they are in one client account or three
  (`TestAPrimaryPersonInThreeAccountsReadsNoMoreThanInOne`).
- A judged stream reads where its person is placed once per two-seconds window while
  events arrive: 3 or 4 statements. A client's own member's stream reads nothing new
  (`TestAStreamOfSomebodyTheBoundaryNeverJudgesIsNotTouched`).
- The trigger gate reads, per judged owner and window, their stored role, where they
  are placed, and an automation's account only when it is needed.
- A share, and every open or save of a shared file, reads both rows' accounts, then
  each recipient's stored role, and where a primary recipient is placed.
- Every write onto an existing row of a kind that records an account reads the stored
  row once more for the guard.
- Client approval holds the account authority lock, which every identity write waits
  on, for one identity load, the account rows and its writes.
- A row move holds the same lock for its whole length, up to 500 rows, and asks about
  the destination again on its own transaction, so it needs no second connection of
  the pool while writers wait on the lock.
  [`TestAMoveUnderTheAuthorityLockAsksOnItsOwnTransaction`]

**Rolling it out.** See [Rolling this out](../../public/operate/auth/access-model.md#rolling-this-out)
in the access model.

Found on the way, for the owner to decide:

- The whole-user row transfer (`transferRowOwnership`) reported an organization's
  rows as moved while the engine put the old owner back
  (`TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner` shows the write). The
  second half stops the claim: the transfer reads each row back and lists one it
  did not move, with its reason (`TestARowTheEngineKeptIsReportedAsNotMoved`). It
  still stops part way on an organization's row that has no account
  (`organization_required`), and before anything moves when the leaver owns an
  account (`account_owner_transfer_required`), both as before.

### Step 2, replacing a client account's owner, 2026-11-30

Built on the integration branch by Tasks C1 to C5, on Task D1's definition of the
primary owner, and not yet on main. The reference is the access model's
[Replacing the owner of a client account](../../public/operate/auth/access-model.md#replacing-the-owner-of-a-client-account),
[Account notices](../../public/operate/auth/access-model.md#account-notices) and
[An invitation into an account](../../public/operate/auth/access-model.md#an-invitation-into-an-account).

**Defaults built while the owner could not be asked**, numbered as the plan's open
questions. Each is his to overrule; each says what it costs if it is wrong.

- **1. A client's own owner cannot hand the account to primary staff, or to the
  primary owner.** Every change of a client account's owner needs a new owner who
  is not primary staff, whoever makes it, for the stand-in rule's reason and D10's
  "never the primary owner themselves". Cost: a client cannot hand its account
  back; it can name another of its people, or ask for the account to be archived.
  [`TestNobodyFromThePrimarySideBecomesAClientAccountsOwner`]
- **5. Every change of a client account's owner is announced, a client's own
  handover included.** A handover tells the new owner who from the primary side is
  in the account, because D12's notice is about the moment an account gets a new
  owner. Cost: one more email per handover.
  [`TestOnlyThePrimaryOwnerReplacesFromOutside`]
- **6. Only the primary owner withdraws a pending owner invitation**, so the
  client's managers cannot block a replacement D10 allows at any time. Cost: none
  found. [`TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitation`,
  `TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitationFromTheRoster`]
- **7. An owner invitation whose inviter is no longer the primary owner is
  refused at acceptance, with nothing written, and stays pending until it is
  withdrawn or expires**, because the change must be the primary owner's when it
  takes effect. Cost: the person must be invited again.
  [`TestALapsedOwnerInvitationIsRefusedWithNothingWritten`,
  `TestAnOwnerInvitationLapsesWhenItsInviterIsNoLongerThePrimaryOwner`]

**Decided by the builders**, each his to overrule.

- **Who the primary owner is, for steps 2 to 4** (`primaryOwnerOf`,
  `component/memql/unplaced_rows.go`): the one-time pass's rule. The person the
  primary account names, held to an active user whose stored role is owner and to
  an active primary account; when it names nobody, the one such user if exactly
  one exists. A primary account naming somebody who does not qualify names nobody,
  with no fallback. The stand-in of step 1 (`namedPrimaryOwner`) is unchanged and
  never falls back to the single owner-role user.
  [`TestBothWaysOfNamingThePrimaryOwnerAgree`,
  `TestThePrimaryOwnerIsWhomThePrimaryAccountNames`,
  `TestOnlyThePrimaryAccountNamesThePrimaryOwner`]
- **The rule is asked where the change is written.** `applyOwnerChange` asks
  `ownerChangeRefusal` itself, and refuses a change that does not describe the
  account as its transaction holds it (`account_owner_change_invalid`), because the
  store takes the account access writer at its word for an account's next owner.
  [`TestAnOwnerChangeIsCheckedWhereItIsWritten`]
- **A new owner whose role is scoped to another account is refused**: that role
  would keep them out of this account's rows.
  [`TestAMemberWhoseRoleBelongsToAnotherAccountCannotOwnThisOne`]
- **The new owner also gets a Developer membership** (origin `added`, added by
  whoever made the change), a place to fall back to when ownership moves on, and
  the account's row is appended once per change, with the owner moved and the
  revision advanced. [`TestThePrimaryOwnerReplacesAClientAccountsOwnerWithAMember`,
  `TestTheReplacementIsOneTransaction`]
- **The audit row is written by the account access writer**, inside the change's
  transaction (its closed list of concepts gained `v1:identity:auditEvent`), so the
  change and its record commit together. `createAuditEvent`'s guards do not run on
  that write, and the row carries only the fields the change composes.
  [`TestTheReplacementIsOneTransaction`]
- **The roster's flags follow the primary owner** on a client account: `canTransfer`
  is the account's owner or the primary owner, `canReplaceOwner` the primary owner,
  who is also the one person outside who `seesPeople`. A second person holding the
  owner role no longer gets them. A transfer to a primary person whose membership
  nobody in the account approved, which step 1 still allowed, is refused.
  [`TestTheRosterSaysWhoMayChangeTheOwner`,
  `TestAnOperatorWhoseMembershipDoesNotCountIsNotListedAsAMember`]
- **The preview refuses, rather than answers, somebody who may not change the
  owner**, so nobody the change refuses reads the names its emails carry.
  [`TestThePreviewRefusesWhatTheChangeRefuses`]
- **Notices.** Only the engine's own `accountNotices` automation sends them (the
  plan named `auth.MaintenanceActor`, which answers nothing for a name that is not
  on the maintenance list).
  [`TestOnlyTheEnginesAccountNoticesAutomationSendsNotices`] The one-time pass's
  notice stays in its own table, no other writer may write that kind, and it goes to
  the account's owner as the account names them when it is sent.
  [`TestANoticeIsWrittenOnlyWithTheTransactionThatAnnouncesIt`,
  `TestABoundaryNoticeGoesToTheAccountsCurrentOwner`] An engine claims only the kinds
  it has words for, so an older node during a roll does not hold a newer kind for
  half an hour. [`TestANoticeOfAKindThisEngineDoesNotKnowIsLeftForOneThatDoes`] A
  notice nobody can be told is settled unsent; one whose recipient could not be read
  is tried again half an hour later.
  [`TestANoticeNobodyCanReadIsSettledWithoutSending`] The words remove anything
  shaped like an address from names people typed and keep each to one line of at
  most 200 characters; email addresses are shown as they are.
  [`TestAnAccountNoticeEscapesWhatPeopleTyped`, `TestNoAccountNoticeCarriesALink`]
  The one-time pass's notice names its people with no role, because the pass records
  none. [no test]
- **Invitations.** The deployment files, stamps and withdraws an owner invitation's
  row for the primary owner, once the admission gate and `canReplaceOwner` were
  asked as him, because the client boundary would refuse him those rows under an
  account that removed him.
  [`TestOnlyTheDeploymentFilesAnOwnerInvitationUnderAnAccountThatRemovedItsInviter`,
  `TestAnOwnerInvitationIsFiledAndWithdrawnByTheDeployment`] Where the account rule
  sets the cluster role at viewer itself, the cluster's `MayAssignRole` is not asked
  again, as the client manager's Viewer invitation never asked it.
  [`TestThePrimaryOwnerInvitesANewOwnerFromOutsideTheAccount`] An account role that
  is none of the five is refused by name, an owner invitation joins the account's
  own group and no other, and withdrawing one reads the row first, refusing when the
  read fails. [`TestAnUnknownAccountRoleIsRefusedByName`,
  `TestAnOwnerInvitationIsAViewerInTheAccountsOwnGroup`,
  `TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitation`] The refusal codes the plan
  left open: a role, the groups or a mismatch are invalid arguments, a pending owner
  invitation and an existing person failed preconditions, a failed lookup or read
  internal.
- **Acceptance.** A lapsed owner invitation gives its invitee a Viewer place only when
  its inviter may still place people in the account (`issuerMayPlace`), and nothing
  otherwise: D10's authority was to replace the owner, not to add people.
  [`TestAnOwnerInvitationLapsesWhenItsInviterIsNoLongerThePrimaryOwner`] A refusal by
  the owner-change rule there rolls the transaction back, and the lapse is recorded
  in a fresh one, so no version records a place that never stood.
  [`TestAnOwnerInvitationNeverMakesPrimaryStaffTheOwner`] "Settled once" is read from
  rows: a membership version at or after the accepted stamp, or the lapse's audit row
  at an id derived from the invitation. [`TestAcceptingTwiceWritesNothing`] An
  unknown or unaccepted invitation, an account no longer active when the person is
  placed and an account that names no owner each answer an error and write nothing,
  so the node's log says why. [`TestAnInvitationNotAcceptedPlacesNobody`,
  `TestAnInvitationIntoAnAccountNoLongerActiveLapses`,
  `TestAnInvitationGivesAnAccountThatNamesNoOwnerNone`] A lapse's audit row carries
  outcome `success`, with the reason in its detail. The groups seam
  (`AcceptDeps.PlaceInGroups`) now takes the invitation's row, so the node's placer
  can leave the account's own group to the engine.
  [`TestTheGroupsPlacerLeavesTheAccountsOwnGroupToTheEngine`] An invitation whose
  cluster role is owner or admin, which includes every Admin invitation into the
  primary account, completes through the magic-link step-up: the link's row names
  the invitation by its id, and when the link completes the invitation is spent with
  the same questions, writes and placement as the page's accept (final fix wave;
  before, the step-up made a reader in no account and left the invitation pending).
  [`TestAStepUpLinkCompletesTheInvitationItWasIssuedUnder`,
  `TestALinkWhoseInvitationWasWithdrawnWritesNothing`,
  `TestTheVerifierSpendsInvitationsThroughTheAcceptSeams`] A lapsed invitation's
  page says it can no longer be accepted and whom to ask.
  [`TestALapsedInvitationSaysItCanNoLongerBeAccepted`]
- **MemQL OS.** "A member" offers nobody who is primary staff on a client account;
  an invitation previews nothing; the pending owner invitation is shown once, in
  Ownership, with Withdraw for the primary owner only. The primary account's owner
  hands it on with no preview, which the engine gives for no transfer of it, the
  consequence stated in the question (final fix wave).
  [`clients/os/test/accounts/ownerChange.test.tsx`]

**Limits.**

- D8 is not checked again when an invitation is accepted: an inviter lowered or
  removed since, or an owner replaced since, still places at the role named at
  issue, and an inviter from the client's own people deactivated since is not
  judged. [no test] A primary-staff inviter deactivated or deleted since is judged
  as a removed one and places nobody.
  [`TestADeactivatedPrimaryStaffInviterPlacesNobody`]
- Two owner invitations issued for one account at the same moment can both pass the
  one-pending check, which takes no lock; the second accepted replaces the owner
  the first made. [`TestASecondOwnerInvitationReplacesTheOwnerTheFirstMade`]
- A magic link issued under an invitation for an address that already has a user
  signs that person in as they are; the invitation stays pending.
  [`TestAnInvitationLinkForAnExistingPersonSignsThemInAsTheyAre`]
- An owner invitation for an archived account cannot be withdrawn, and expires.
  [no test]
- During a roll, a node of the previous release refuses to rewrite an invitation
  that carries `accountRole`. [by construction; no test runs two releases]
- Identity admin's refusals carry no code on the wire, so MemQL OS shows their
  sentence under a neutral one. [no test]

**What it costs, not measured at production's size.** Every acceptance makes two
more authority reads on the identity node, and only an invitation naming an account
role takes the account authority lock. The notice pass runs every minute on one bff
replica and claims up to 50 notices, each send bounded at 20 seconds.

### Step 3, rows with no account, 2026-11-30

Built on the integration branch by Tasks D1 to D3, and not yet on main. The reference
is the access model's [Rows with no account](../../public/operate/auth/access-model.md#rows-with-no-account)
and the audit's [section of the same name](../../public/operate/auth/per-row-authz-audit.md#rows-with-no-account-client-approval-step-3).

**Defaults built while the owner could not be asked.**

- **8. Step 3 is judged per row, not per kind.** A row is cut only when its newest
  version is older than the job's last finished pass of its kind, because judging per
  kind would hide every fresh row that has no account yet (the cluster's own writes,
  children of a parent not yet assigned) until the job's next pass. Cost: a leftover
  that somebody the rule admits edits is readable again under its kind's rule for
  about a minute, until the next pass judges it.
  [`TestARowTheJobHasNotJudgedReadsAsBefore`, `TestARowTheJobHasNotJudgedIsWrittenAsBefore`]
- **9. Kinds whose parent the row's id decides are left out** (Library artifacts,
  shares and share notices, outbox entries), because some of their rows follow rows
  the cluster provides for everybody, and the rule cannot tell which. Cost: their
  leftovers stay readable under their kind's own rule.
  [`TestTheRuleCoversEngineManagedKindsTheClusterDoesNotProvide`]

**Decided by the builders.**

- **Which kinds** (`unplacedRuleConcept`): engine-managed, not shared, not on the
  public tier, then walked up the `via` chain. A stated parent that is not shared makes
  a child covered; a walk that reaches an unregistered, undeclared or cluster-wide
  parent, or a cycle, stops uncovered. Only a kind's own public tier exempts it, so a
  child of a public parent is covered (no shipped kind is one).
  [`TestTheRuleCoversEngineManagedKindsTheClusterDoesNotProvide`,
  `TestTheRuleLeavesAKindWhoseChainReachesNoAccountKind`]
- **Who it does not bind** (`unplacedReaderExempt`): no actor, the cluster's synthetic
  actors, connectors, every id under `system:` and `cluster:`, the local development
  shim and the operator credential's owner, and the primary owner in any context, his
  borrowed work included. The anonymous actor is bound. [`TestWhoTheRuleBinds`]
- **The state is a copy on each node**, read again every five seconds on the account
  ownership runner's tick and once before the node reports ready, and a request
  decides on one snapshot of it, with this node's own recording flag. A missing
  progress table reads as "no kind judged"; any other failed read keeps the last copy.
  A copy that is older cuts fewer rows, never more.
  [`TestTheStateFollowsTheJobsProgress`, `TestTheStateIsReadOnAnotherReplicaAtItsNextRefresh`,
  `TestARequestDecidesOnOneState`, `TestATickRefreshesTheUnplacedRowState`]
- **The cut includes the job's one-minute late-commit slack**: a row stamped just
  before `verified_through` can commit after the pass read past it, and the job reads
  that minute again on its next pass. Cost: a true leftover is cut a minute later.
  [`TestARowTheJobHasNotJudgedReadsAsBefore`, `TestTheLoweredRuleHasTheStatedShape`,
  `TestTheRowHalfAnswersTheStatedVerdicts`]
- **An account of whitespace is no account in SQL as in Go**, so the scan, the row gate
  and the job agree about it. [`TestAnAccountOfWhitespaceIsNoAccountInSqlAsInGo`,
  `TestTheBlankRunesAreTheOnesTrimSpaceRemoves`]
- **Subscriptions do not apply the rule**: a live event is a version written after
  every finished pass began, which the rule would admit.
  [`TestALiveEventOfAnUnplacedRowIsAFreshVersion`]
- **A read pinned to the caller folds the rule away**, because its owner arm already
  admits every row such a read returns. [`TestTheRuleFoldsForAReadPinnedToTheCaller`,
  `TestAReadPinnedToTheCallerKeepsItsShape`]
- **The cache.** A bound reader's key carries a term on every plan while the rule is in
  force for any kind, not only on plans naming a covered kind, because raw reads and
  expansions reach kinds their plan does not name; exempt readers, and everybody while
  the rule is in force for no kind, keep their keys. The fold is not consulted when the
  key is built. When a node reads a snapshot in which a kind's cut moved, it evicts that
  kind from its own result cache, and a fill decided on a cut since replaced is not
  kept. [`TestTheCacheTermNamesWhatTheRuleCutsBy`, `TestTheBoundReadsKeyNamesItsKindsCut`,
  `TestTheCacheKeyMovesWithTheJobsProgress`, `TestAReadDecidedOnAnOlderStateIsNotCached`]
- **The write asks the read's row half of the stored row, before the merge**, with no
  escape for a person (internal origin and the cluster owner's tier escape lift
  nothing), and a create is not judged. A write in a request decides on the snapshot
  that request's reads took. [`TestALeftoverIsChangedOnlyByItsOwnerThePrimaryOwnerOrTheCluster`,
  `TestACreateIsNotJudged`, `TestTheWriteAndTheReadAgree`]
- **A transfer of a leaver's rows asks the rule before each write** and leaves a row it
  refuses where it is, listed as `unplaced_row`, rather than stopping at the first
  such row (Task D3 found the stop; it was fixed with the transfer's other reasons).
  [`TestALeftoverTheRuleRefusesIsLeftAndListed`,
  `TestUnplacedRowWriteRefusalIsWhatTheWriteReturns`]

**Limits.**

- A covered kind with no owner field (no tier, or a tier naming none) is read only by
  the primary owner and the cluster, its author included: attachments, `v1:data:*`,
  `v1:forge:*`, planner responsibilities, `v1:safety:*`, operator memories, send jobs,
  and every Shopify and commerce kind. Such leftovers are rare, and the server's
  readers checked act as the cluster. [`TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly`]
- A version is judged by itself, so a bound reader who is not the owner is refused an
  older version of a row the job placed (a read as of an earlier time, a run's step
  versions). [no test]
- With no request memo the rule admits. The Library's training readers build file
  rows without their version's time, so there a fresh file with no account is refused
  to a bound reader who is not its owner; those reads are of the owner's own files.
  [no test]
- A replica that has not refreshed accepts, for up to five seconds, a write another
  replica refuses. [`TestAnotherReplicaRefusesALeftoverWriteAfterItsRefresh`]
- A node held by `MEMQL_ACCOUNT_STAMPING_ACTIVATE=false` applies no rule, so a partial
  hold answers one leftover two ways. [by construction]
- `MayWriteRow` does not ask the rule; its one caller asks about sites. [no test]

**What it costs, not measured at production's size.** Every node reads the progress
table and the primary owner every five seconds; until the primary account names its
owner, that read covers every user row. Every pass of a covered kind, about once a
minute, evicts that kind's entries from every node's result cache, so expect lower hit
rates for those kinds. Every write onto an existing row pays a memo lookup and a
registry walk, and where the rule is in force one rendering of the stored row and one
evaluation.

### Step 4, required accounts, 2026-11-30

Built on the integration branch by Tasks E1 to E7 and three of Task FX1's fixes, and
not yet on main. The reference is the access model's
[People in no account](../../public/operate/auth/access-model.md#people-in-no-account)
and [An invitation into an account](../../public/operate/auth/access-model.md#an-invitation-into-an-account),
and user provisioning's [Registration modes](../../public/operate/auth/user-provisioning.md#registration-modes).

**Defaults built while the owner could not be asked.**

- **2. Arrivals on the cluster's own internal domains wait like anybody else**, because
  nothing lands in the primary account by itself (D13): the internal default role,
  `writer` unless an operator chose otherwise, is not primary staff. Cost: colleagues
  on those domains are placed by hand after they ask.
  [`TestAnArrivalIsPlacedByAPrimaryStaffRoleItsRolesAccountOrADomainJoin`]
- **3. Directory (OIDC) sign-ins that nothing places wait**: an access request, no user
  row, no session, because "anybody else waits" names no exception. Cost: a cluster in
  directory mode is not self-service for people the directory maps to no operator role.
  [`TestADirectorySignInWithNoAccountWaits`]
- **4. The owner may place a person with no account in a client account he does not
  own**, at Admin, Member or Viewer, and Developer only in an account he owns; that
  account's owner is emailed. D13 gives him the list and the client choice, and D8 gives
  Developer to an account's owner alone. Cost: he can put a person he controls in a
  client account; the audit row and the email are what protect the client.
  [`TestTheOwnerPlacesAPersonInAClientAccountAndItsOwnerIsTold`]
- **10. A person whose role names their account is placed there as a Viewer**, the role
  an invitation into a client's group gives and the least the account gives anybody.
  Their capabilities still come from their role. Cost: such a person reads as a Viewer
  in the account's roster until the account raises them.
  [`TestAPersonWhoseRoleNamesTheirAccountIsPlacedInIt`]
- **11. Rows a person writes while in no account do not move when they are placed.**
  They stay theirs, among the rows in no account, because moving them would take a full
  assignment pass of every kind. **The plan's cost line was too strong**: the job files
  such a row under the account its owner joined the next time it reads the row for its
  own reasons (a full pass of its kind, a new version of the row, or a pass within the
  minute it reads back for late commits). Until then the account does not see those
  rows unless somebody moves them.
  [`TestTheAssignmentKeepsTheRowsOfAPersonPlacedLaterWhereTheyAre`]
- **12. The `CallAccount` default is narrowed, not deleted.** It answers for the people
  the day-one list names only, and before the list is recorded, so once everybody
  listed is placed it answers for nobody; deleting the branch is a later push, after
  production's list is read empty. Cost: a dead branch until then.
  [`TestAListedPersonsCallStillActsInThePrimaryAccount`,
  `TestNobodyNewIsFiledUnderThePrimaryAccount`]

**Decided by the builders.**

- **Invitations (Task E1).** The account is read from the account's own group when it is
  not named, the first `acct-<id>` group in either spelling of its id; a custom group
  does not name one. A role left out is Viewer on a client account and, on the primary
  account, the role the cluster role means. C3's "one without the other" refusal is
  retired. Every group must be of no account or of the invitation's account.
  [`TestAnInvitationMustNameItsAccount`, `TestAnInvitationsGroupsBelongToItsAccount`]
  **A role the cluster authored, scoped to no account, means Viewer on the primary
  account**; without this no authored role could be given by invitation once every
  invitation names an account. A one-line revert in `primaryAccountRole`.
  [`TestAPrimaryAccountInvitationOfTheClustersOwnRoleIsAViewerThere`] On the primary
  account the admission gate and the cluster's rules about the role come before the
  roster, so a reader naming `self` is told it may not admit anybody, and an unknown or
  owner role gets the cluster's refusal. [`TestAPrimaryAccountInvitationAsksTheClustersRulesFirst`]
  The client manager's Viewer path is folded into the one rule, so the audit detail's
  `accountRole` is always the invitee's and `inviterAccountRole` the inviter's
  [`TestAnInvitationMustNameItsAccount`]. The operator credential and the local
  development shim can no longer issue invitations, because the roster answers only a
  signed-in person; their invitations could not be accepted before either, the enrolment
  token naming a user. [no test] No invitation has an empty cluster role any more, so
  the internal default role at acceptance is reached only by invitations issued before.
  MemQL OS re-sends an owner invitation by withdrawing the pending one first, and sends
  nothing when that is refused. [`clients/os/test/users/inviteAccount.test.tsx`]
- **Arrivals (Task E2, and FX1's items 3 and 4).** The arrival check's reads skip the
  identity node's result cache, because the domain join is switched on a bff and a cached
  "joins" could admit somebody the account stopped taking.
  [`TestJoinsOnArrivalSeesAnotherReplicasChange`] A user row that cannot be read refuses
  on the magic-link path, because it cannot be told from a new address.
  [`TestAFailedArrivalCheckIssuesNothing`] The sign-in page shows the request's receipt
  for a filed request (`component/identity/web/handlers.go` was not in the plan's
  files). [`TestALoginThatFilesAnAccessRequestShowsTheReceipt`] A directory arrival that
  waits lands on that receipt and writes no `oidc_sign_in_failed` row; with no
  magic-link issuer to file through it is refused outright.
  [`TestTheCallbackShowsAWaitingArrivalTheRequestReceivedPage`,
  `TestAFailedDirectoryArrivalCheckCreatesNobody`] **A role scoped to a client account is
  a third way in** (FX1): the arrival is placed in that account at the first sign-in,
  with the day-one pass's writes, where before it waited and nothing would ever place it.
  [`TestAnArrivalWhoseRoleNamesAClientAccountIsPlacedInIt`] **An address keeps one
  pending access request** (FX1): a repeat reuses it and writes no audit event and no
  notice; a decided request is never reused; the pending request keeps the name and
  context of the attempt that filed it (reuse, not refresh).
  [`TestAnAddressKeepsOnePendingAccessRequest`]
- **Approving an access request (Task E3)** names the account and the role; MemQL OS
  offers "Approve and invite" only once both are chosen, and lists the accounts of the
  account directory, telling the reviewer only after a choice that they can invite
  nobody into it. [`TestAnApprovalNamingNoAccountIsRefused`,
  `clients/os/test/users/accessRequests.test.tsx`]
- **The day-one list (Task E4).** A role names an account while that account's own group
  stands. [`TestAPersonWhoseRoleNamesAnAccountThatIsGoneIsListed`] The pass places nobody
  over a membership row in any status, in an account that is not active, or in the
  primary account. [`TestThePassPutsNobodyBackAndNobodyIntoThePrimaryAccount`] **A place
  it writes advances the account's access revision** (FX1, replacing E4's call to leave
  it), except in an account with no active owner, whose row is left alone so its owner
  is not changed on the side. [`TestAPlaceByRoleAdvancesTheAccountsRevision`,
  `TestAPlaceByRoleInAnAccountWithNoActiveOwnerLeavesItsRowAlone`] A missing list table
  reads as "not recorded". [`TestTheDayOneListIsReadPerPersonOnEveryReplicaAndHeldForTheRequest`]
  The list of people in no account refuses without the role catalog.
  [`TestThePassWaitsForTheRoleCatalog`] An account's owner with no membership row is in
  no account and is listed. [no test] The runner asks every 30 seconds, first 30 seconds
  after start, each ask bounded at 15 seconds, a minute after a failure, and stops
  asking once done. [`TestTheAccountRequiredRunnerAsksEveryThirtySecondsAndWaitsAMinuteAfterAFailure`]
  Its refusals are `required_accounts:` and `required_accounts_unavailable:`, so a
  failed list read never parses as the `account_required` refusal.
- **Who acts in no account (Task E5).** A role test's persona acts in no account once
  the list is recorded, because the list never names one; on main its rows went to the
  primary account. The list keeps everybody it named, so a listed person placed and
  removed acts in the primary account again, while a client's member an account removes
  after the day acts in no account. [`TestTheListedAreThePeopleInNoAccountOnTheDay`] A
  row that follows such a person's row is left alone, not waiting, so neither brings the
  daily full pass, and the export's judge counts neither.
  [`TestTheAssignmentLeavesAloneTheFollowersOfAnUnplacedOwnersRow`,
  `TestAccountRowsStillAssignableLeaveOutAPersonInNoAccount`] An owner the principal
  table does not resolve still goes to the primary account, as before.
  [`TestAListedPersonsOldRowsStillGoToThePrimaryAccount`] The list is read only after a
  membership read that succeeded and found nothing, and a read of it that fails is an
  error. [`TestAFailedListReadStatesNoAccount`] So is a read of an owner's role that
  fails, which used to file the owner's rows under the primary account as nobody's
  (final fix wave FW-B): the batch fails and writes nothing, and the job judges nothing
  on a node that has not loaded the role catalog, without which a viewer or user reads
  as nobody. [`TestAnOwnerWhoseRoleCannotBeReadFailsTheAssignmentBatch`,
  `TestTheAssignmentWaitsForTheRoleCatalog`]
- **Placing (Task E6).** An account that names no owner takes nobody, so the store never
  makes the primary owner its owner on the side.
  [`TestAPlacementInAnAccountThatNamesNoOwnerIsRefused`] A person whose role is scoped to
  another account is placed only in the primary account, which replaces the role.
  [`TestAPersonWhoseRoleBelongsToAnotherAccountIsPlacedOnlyInThePrimaryAccount`] A place
  that would not count writes nothing. [`TestAPlacementThatWouldPlaceNobodyWritesNothing`]
  The primary owner is read under the account authority lock.
  [`TestAPlacementReadsThePrimaryOwnerUnderTheLock`] The audit row is written by the
  account access writer in the transaction. [`TestAPlacementIsOneTransaction`] The role
  is matched exactly (`Member` is not `member`).
  [`TestThePlacementGivesNoOwnerAndNoRoleItDoesNotKnow`] A place in the primary account
  replaces the person's cluster role, an authored role included, as the members operation
  does. [`TestTheOwnerPlacesAPersonInThePrimaryAccount`]
- **People to place (Task E7).** Not a start page; the three acts stay where they stand
  while one asks, and a second press does not close the question; the role starts at
  the one the cluster role gives; Deactivate needs a reason; the client question names
  three cases (you own it, they own it, or told by email unless a primary person, which
  the shell cannot tell); the list is read again after every act, placed or refused, and
  every minute in view. E7 also made the account refusal table read a code inside the
  server's error frame, which step 1's table never did on a real cluster.
  [`clients/os/test/accounts/placement.test.tsx`]

**For the owner to decide, found while building.**

- A person who arrives after the list, writes rows in no account and is then deactivated
  is no longer in no account, so rule 6 files those rows under the primary account, as it
  does for every owner it cannot resolve; keeping them out would also change where the
  rows of former staff go. [no test]

**Limits.**

- The arrival check is made when the link is issued and the place written at the first
  sign-in: a domain join switched off, or an account archived, within the link's lifetime
  leaves that person in no account. [no test]
- In open mode a new address gets the receipt where an existing one gets the link page,
  as under waitlist and invite-only. [no test]
- Without the direct connection, or on a lock timeout, two simultaneous attempts may
  still file two access requests. [no test]
- A membership row at a person's place that names somebody else stops the day-one pass
  every time until it is repaired. [`TestARowAtAPersonsPlaceThatNamesSomebodyElseStopsThePass`]
- People to place still offers a client account to a person whose role belongs to
  another account; the engine refuses it in words. [no test]
- Pre-existing, for the record: an invitation token pasted on `/login` issues a plain
  link whose first sign-in ignores the invitation; `userByEmail` reads active users only,
  so the directory sign-in's refusal of a deactivated person's address never fires; a
  directory sign-in in waitlist mode is refused, not queued; a failed read of a user's
  role in the assignment counts as "no such person". [no test]

**What it costs, not measured at production's size.** The day-one pass and each
placement hold the account authority lock for one identity load and their writes, bounded
at 15 seconds. A person in no account costs their request one more read, of the list,
memoised for the request; a person in an account costs nothing new. Every sign-in of a new
address with no invitation makes the arrival check's fresh reads on the identity node.

### The shared account calendar, after the four

- **Ported from the held branch, adapted to the boundary as built.** An event is
  seen by everybody who currently has Calendar in its account and by nobody else,
  primary staff only where the account placed them; authorship gives no access,
  and its account and author never change (`component/memql/account_calendar.go`).
  Calendar is asked of the app for read and the verb of the data, so a role above
  Viewer writes; the cluster acting and the operator credential read every
  account's calendar, as they read every account's rows, and write none of it.

## The five questions put to the owner

Asked on 2026-11-28 with a recommendation each; he took all five ("Yes, all five").
They are D12 to D16 above. What each was chosen over:

1. **Hand-over (D12)** over everyone from the primary side leaving the account, which
   would stop a package fetching until the new owner connected source access of their
   own.
2. **Placing people by hand (D13)** over putting everyone with no account into the
   primary account, which would open its campaigns, mailing lists and sites to them,
   client contacts included.
3. **The shorter list of outside powers (D14)** over keeping member management,
   grants, export and row moves for primary staff who are not in the account.
4. **The primary owner always standing in (D15)** over the creator standing in, as
   today, and over only the primary owner creating client accounts.
5. **Leaving the operator screens alone (D16)** over making system records the
   primary owner's alone.

## What the second reader changed

Corrected in "How it works today": the cluster owner can already transfer any
account's ownership; whoever creates a client account is its owner; operators hold
their primary account role with no membership row; a stream keeps the scope it
resolved; and the row rules are not the only routes. Added from its questions: the
unattended-work failure condition and test, the role bound and the lifetime of an
approval, the routes outside the row rules, the narrowing of step 3 to a restriction,
arrivals with no invitation, and the five questions. One of its findings was wrong and
is not here: it took the newest release for 0.31.41, and production runs 0.32.4,
which has the account hierarchy.
