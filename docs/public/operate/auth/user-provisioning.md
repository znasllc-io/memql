---
title: User Provisioning
audience: public
status: stable
area: operate
sinceVersion: 0.9.0
owner: znas
---

# User Provisioning

How users get into the cluster. The identity service
(`component/identity`) owns the registration surface end-to-end --
the web UI, the magic-link flow, the invitation flow, and the
underlying mutations on `v1:identity:user` / `v1:identity:identity`.

## Registration modes

Set via `MEMQL_IDENTITY_REGISTRATION_MODE`. Captured by the first-run
wizard if the env var is unset.

| Mode                 | Who can register                                                        |
|----------------------|-------------------------------------------------------------------------|
| `open`               | Anyone with any email. Default for new clusters.                        |
| `domain_restricted`  | Email must match `MEMQL_IDENTITY_REGISTRATION_DOMAINS`.                       |
| `invite_only`        | No self-registration. Users only enter via admin invitations.           |
| `waitlist`           | Users submit access requests; admins approve into invitations.          |
| `directory`          | **Directory membership is the invitation** (memql#4611). Nobody self-registers by email; a person who authenticates through the configured upstream provider is admitted when something places them in an account (below). See [oidc-federation.md](oidc-federation.md). |

**A new person gets in only when something places them in an account**
(client approval, step 4). A mode that admits a new address with no
invitation (`open`, `domain_restricted` for an allowed domain, `directory`)
creates their user row only when arriving places them in an account
(`arrivalPlaced`, `app/groups_placement.go`). There are three ways, and only
three (`TestAnArrivalIsPlacedByAPrimaryStaffRoleItsRolesAccountOrADomainJoin`):

- **their role is primary staff by rule** (unscoped, admin rank or above),
  which is membership of the primary account: a directory group mapped to such
  a role, or an internal default role set to one
  (`TestAnArrivalWhoseRoleIsPrimaryStaffSignsIn`);
- **their role is scoped to a client account** that is active and whose own
  group stands; their first sign-in places them there as a Viewer, as the
  day-one pass places such people already here
  (`TestAnArrivalWhoseRoleNamesAClientAccountIsPlacedInIt`,
  `TestAFirstSignInIsPlacedInTheAccountItsRoleNames`);
- **a domain join names an account** for their verified address; their first
  sign-in joins it (`TestAnArrivalOnAJoiningDomainSignsIn`).

**Anybody else waits.** The magic-link issuer files an access request, tells
the reviewers as the waitlist does, and mints no link and writes no user row;
the directory sign-in files the same request and writes no user row, no
upstream link and no session (`TestAnOpenModeArrivalWithNoAccountWaits`,
`TestADomainRestrictedArrivalWaitsToo`, `TestADirectorySignInWithNoAccountWaits`).
The request's `access_request_created` audit event carries the reason
`awaiting_placement`, which tells it from a waitlist request; the queue and its
review treat the two alike. The sign-in page shows the request's receipt
(`TestALoginThatFilesAnAccessRequestShowsTheReceipt`), `POST /auth/magic-link`
answers `{action: "access_request_created"}`, and a directory sign-in lands on
the same receipt, not signed in
(`TestTheCallbackShowsAWaitingArrivalTheRequestReceivedPage`). Approving the
request names the account and the role (below). Nobody lands in the primary
account by default: the cluster's own internal domains wait like any other
address unless their default role is primary staff, and directory sign-ins
that nothing places wait too; whether either should be self-service is the
owner's to decide. An invitation, the bootstrap owner and a returning person
are not asked (`TestAnExistingUserAndAnInvitationAreUnchanged`). A check that
cannot be made refuses and mints nothing, and so does a user row that cannot
be read (`TestAFailedArrivalCheckIssuesNothing`,
`TestAFailedDirectoryArrivalCheckCreatesNobody`). Its reads skip the identity
node's result cache, so a domain join switched on or off on another replica is
read as it now stands (`TestJoinsOnArrivalSeesAnotherReplicasChange`).

**An address keeps one pending access request.** An attempt while the address
already waits reuses its request: no new row, no audit event and no reviewer
notice, and the same receipt. The address is matched trimmed and in any letter
case, under an advisory lock that holds across replicas. A request that was
approved, rejected or expired is never reused: the next attempt files a new
one (`TestAnAddressKeepsOnePendingAccessRequest`,
`TestAnAttemptOnAnotherReplicaWaitsAndReusesTheRequestFiledMeanwhile`). The
pending request keeps the name and context of the attempt that filed it.

**Limits**, read from the code and not pinned by a test unless named. The
check is made when the link is issued and the place written at the first
sign-in, so a domain join switched off within the link's lifetime (ten
minutes by default), or an account archived in between, leaves that one
person in no account, for the cluster's owner to place. In `open` mode a new
address gets the receipt where an existing one gets the link page, so the two
can be told apart, as they already could under `waitlist` and `invite_only`.
A role scoped to the primary account names no account to place its holder in,
so such an arrival waits (`TestAnArrivalsRoleNamesTheClientAccountItPlacesThemIn`,
`TestAnArrivalWhoseRoleNamesNoClientAccountIsLeftAlone`). Without the direct
database connection, or when the address lock cannot be taken, two attempts at
the same moment may still file two requests. In `waitlist` mode a directory
sign-in is refused, not queued, as before.

**Approving an access request names an account and a role in it** (client
approval, Task E3). The review screen in MemQL OS asks for the account first
and offers "Approve and invite" only once its role is chosen. On a client account
it offers the roles the reviewer may give there (below their own; Owner only to the
primary owner) and, as the cluster role, Viewer or one of that account's own roles.
On the primary account it asks for one role of the cluster's own ladder and sends
no account role, which identity derives from the cluster role; it offers no
default the identity node would refuse there
(`clients/os/test/users/accessRequests.test.tsx`). `ReviewAccessRequestRequest` carries `account_id` and
`account_role`, which reach the same invitation an invite names them on, so every
rule of that invitation applies and a refusal leaves the request pending. Every
invitation names its account, so an approval that names none is refused
(`account_required`) and the request stays pending.

Mode is read by the identity web app (registration form) and by
the magic-link issuer (rejects new emails when the mode forbids
them).

## Magic-link flow (the primary path)

The flow is **device-bound** and **approve-on-click** (memql#4300, design
`docs/superpowers/specs/2026-08-22-magic-link-hardening-design.md`). One
sentence describes it:

> A session can only ever land on the device that asked for it.

If somebody else opens your link -- a colleague reading the same shared
mailbox, or a mail scanner -- they cannot sign in with it. What their click
does is *approve* the request, and the browser that asked finishes the
sign-in itself.

### The steps

1. The user enters their email at `/login` (or a client posts
   `/auth/magic-link`). Both paths run the anti-abuse middleware -- per-IP
   rate limit, optional Cloudflare Turnstile, disposable-email blocklist,
   MX-record validation, risk score. On rejection an audit event with
   `action=magic_link_blocked` and a `failureReason` is recorded and the
   caller gets a generic message.
2. The issuer mints the single-use token AND a 32-byte binding nonce. Only
   digests are stored: `tokenHash` and `bindingHash` on the
   `v1:identity:magicLinkRequest` row. The nonce goes to the requesting
   browser as `memql_ml` (`HttpOnly; Secure; SameSite=Lax; Path=/auth`,
   `Max-Age` = the link's TTL) and nowhere else.
3. The browser lands on `/check-email`, which renders the request id and
   starts polling `GET /auth/magic-link/status`. The id is not a credential
   -- the cookie is, and the status endpoint answers `404` to anybody who
   does not hold it.
4. The user opens the emailed link at `/auth/complete?ml=<token>`. **This
   renders a confirmation page and writes nothing.** A GET never changes
   state, which is what makes mail scanners and link prefetchers harmless.
5. The user presses **Continue**, posting `/auth/landing`:
   - **The browser holds the matching `memql_ml` cookie** (the same-device
     case -- a mail client opened a new tab of the same profile): the
     sign-in finishes right there.
   - **It does not** (the cross-device case): the request is stamped
     `approvedAt` with the approving device's IP and user agent, and the
     page says to go back to the device where the link was requested. The
     clicker is handed nothing: no cookie, no code, no session.
6. The waiting tab's poll sees `approved` and posts
   `/auth/magic-link/finish`. That consumes the request **exactly once**
   (compare-and-swap under a Postgres advisory lock) and mints what the
   row's OAuth context calls for: an auth code bound to the stored PKCE
   challenge when a client is named, otherwise a first-party browser
   session -- which now creates a `v1:identity:authSession` row with
   `source=oidc_cookie`, so it is listable and revocable like any other.
7. First-time addresses provision `v1:identity:user` +
   `v1:identity:identity` (`identityType="magic_link"`) at this point.
   Internal-domain users get `MEMQL_IDENTITY_INTERNAL_DEFAULT_ROLE`;
   external users get the default cluster-wide role, `reader`. There is no
   per-partition grant of any kind -- partitioning was retired in #56, and
   what bounds every user is the per-row check on each concept they read
   (see [access-model.md](access-model.md#what-the-role-actually-decides)).
   With no invitation, only an address that something places in an account
   was issued a link ([Registration modes](#registration-modes)), and the
   first sign-in writes that place: the client account their role names,
   then a domain join (`placeFirstSignIn`, `app/groups_placement.go`).
   A link issued under an invitation (the step-up of an owner or admin
   invitation below, the sign-in page's invitation form, or the API's
   `invitationId`) spends that invitation here instead, as the invitation
   page's accept does: the user row takes the invitation's role, the
   invitation is marked accepted, and the person is placed in its account
   and groups (`TestAStepUpLinkCompletesTheInvitationItWasIssuedUnder`). The
   link's row records the invitation's id, never its token. The invitation
   is read again first: one withdrawn, spent, expired or lapsed since the
   link was sent is refused with nothing written and the link left
   unconsumed (`TestALinkWhoseInvitationWasWithdrawnWritesNothing`,
   `TestALinkWhoseInvitationLapsedWritesNothing`). An address that already
   has a user signs in as it is, and the invitation stays pending
   (`TestAnInvitationLinkForAnExistingPersonSignsThemInAsTheyAre`).

### The cases that need spelling out

| Case | What happens |
|---|---|
| **Cross-device: request on the laptop, click on the phone** | Works as users expect. The phone approves; the laptop's `/check-email` tab notices within ~2 seconds and signs in. |
| **Somebody else on a shared mailbox clicks first** | They approve. *You* sign in, on your machine. The row records their IP under `approvedFromIP`, and the audit trail carries `magic_link_approved` naming it. |
| **The requesting tab was closed before the click** | The approval succeeds and nothing polls; the request expires at its TTL. The page says: request a new link from the device you want to use. |
| **A mail scanner or link prefetcher fetches the URL** | The page renders. Nothing changes. The link stays usable. |
| **The user requests a second link from the same browser** | The new cookie overwrites the old one, so the older link behaves as a no-cookie click -- approve only. Accepted and documented. |
| **JavaScript is off** | The poller does not run. The link still works; it has to be opened in the browser that asked for it, where the same-device branch finishes it directly. |
| **Two identity replicas** | No affinity is needed. The row is the state and the cookie's digest is on the row, so approve, poll and finish can each be served by a different pod. |
| **The env auto-bootstrap claim link** | Issued **unbound**, and completes for whoever opens it. It is emailed from a boot-time goroutine with no browser to bind to, so a binding would make it approvable from anywhere and completable nowhere — a cluster nobody can claim. Same trust this path always had: the address is the one the operator configured, on a cluster with no owner credential yet. Every other issue path answers a browser and is bound. |

### What still is not solved, and is not pretended to be

Device binding stops somebody riding *your* link. It does nothing about
somebody requesting *their own* link to a shared address they can also
read. Nothing does -- if you can read the mailbox, you can ask for a link.
The answers to that are the two controls in
[access-model.md](access-model.md#shared-mailboxes-and-passkey-only-sign-in):
the `sharedMailbox` flag makes the fact visible, and `passkey_only` makes
sign-in links stop working for the account.

## First-user-is-owner

The first user to register (regardless of mode) is bumped to
cluster `role=owner` so the cluster has a manageable admin from
the start. Subsequent registrations use the configured defaults.

## Invitations

`v1:identity:invitation` is an identity primitive used by one
flow:

- **User invitations** (memql#4270): an owner, admin **or developer** issues one
  over `IdentityAdminMsg.issue_user_invitation`, and the reply carries the link
  ONCE -- only the token's SHA-256 digest is persisted, the same convention
  every other credential row in this domain follows. The recipient opens
  `/invitation?code=<token>` (memql#4601): the page resolves the token
  server-side and shows what it says -- for an invitation that names a role in
  an account, which account and as what, as its email says it, rather than the
  cluster role it carries (`TestTheInvitationPageSaysWhichAccountAndAsWhat`) --
  and the accept spends it once --
  provisioning the user row with the role the issuer chose, marking the
  invitation accepted, and minting a 15-minute enrolment token that lands on
  `/enroll` in the same window. The enrolment token's `issuedBy` names the
  INVITER, because the field is a parent edge onto `v1:identity:user` and
  the inviter's authority is what the invitation carried; the invitation
  itself is recorded on the token's `invitationId` (memql#4880). There is no
  separate partition grant to stamp -- the role is the whole of it.

  **An owner or admin invitation proves the mailbox first** (memql#4601). Its
  cluster role can take the cluster, so Accept does not provision: it emails a
  magic link to the invited address, and the invitation is spent when that
  link completes in the browser that asked for it (step 7 of the
  [magic-link flow](#magic-link-flow-the-primary-path)), with the same
  questions, writes and placement as the page's accept and no enrolment token,
  because the link ends in a session. Every Admin invitation into the primary
  account takes this path (`TestAStepUpLinkCompletesTheInvitationItWasIssuedUnder`).

  **Every invitation names an account and a role in it** (client approval,
  steps 2 and 4; `IssueUserInvitationRequest.account_id` and `account_role`),
  because accepting one places its recipient in an account. Identity admin asks
  the account's roster, as the inviter, who they are in that account:

  - **The account.** Named, or read from the account's own group (`acct-<id>`)
    among the groups the invitation carries; an invitation that does neither is
    refused, `account_required`, before anything about an account is asked
    (`TestAnInvitationMustNameItsAccount`,
    `TestAClientsOwnerInvitesThroughTheAccountsOwnGroup`). Every group it carries
    must be of no account or of that account
    (`invitation_group_other_account`; `TestAnInvitationsGroupsBelongToItsAccount`).
  - **The role when none is named.** Viewer on a client account; on the primary
    account, the role the cluster role means, and Viewer for a role the cluster
    authored that is scoped to no account
    (`TestAPrimaryAccountInvitationOfTheClustersOwnRoleIsAViewerThere`). On the
    primary account the cluster's own rules about the role are asked before the
    account's (`TestAPrimaryAccountInvitationAsksTheClustersRulesFirst`).
  - **The rank rule.** The role is strictly below the inviter's own role in
    that account, so only an account's Owner invites a Developer
    (`TestAnInvitationCannotGiveARoleAtOrAboveTheInvitersOwn`). On a client
    account the invitee's cluster role is viewer, or a role scoped to that
    account; on the primary account the account role is the one the cluster
    role means.
  - **Owner, by the primary owner only**, for a client account, from inside it
    or out, and for somebody new: an address that belongs to nobody, the cluster
    role viewer, the account's own group and no other, one pending at a time.
    Only he withdraws it (`TestOnlyThePrimaryOwnerInvitesANewOwner`,
    `TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitation`).
  - **Acceptance places the person.** Before anything is written, the engine
    checks the account is still active and an Owner invitation's inviter is
    still the primary owner; if not, the accept is refused with nothing written,
    the invitation stays pending
    (`TestALapsedOwnerInvitationIsRefusedWithNothingWritten`), and its page says
    it can no longer be accepted and to ask whoever invited them
    (`TestALapsedInvitationSaysItCanNoLongerBeAccepted`). After the user
    row, it places the person in the account at the role
    (`TestAnAcceptedInvitationPlacesThePersonAtItsRole`), and an Owner
    invitation then makes them the owner, which is recorded and announced as
    any change of owner is (`TestAnAcceptedOwnerInvitationMakesThePersonTheOwner`).
    If that placement fails (the account authority lock or the database not
    answering in time), the invitation is spent all the same and nothing tries
    the placement again: the person is created in no account, and Accounts >
    People to place lists them for the cluster's owner to place at the role the
    invitation named
    (`TestAnInviteeWhosePlacementFailedIsListedForTheOwnerToPlace`). One whose
    invitation also carried another group of that account is in the account by
    that group and is not listed; a manager of the account who is the cluster's
    owner gives them their role from its People tab.

  The invite page in MemQL OS asks for the account before the role, and offers
  a client account's roles below the inviter's own there
  (`clients/os/test/users/invite.test.tsx`). An invitation is issued by a
  signed-in person only: the roster answers nobody else, so the operator
  credential and the local development shim cannot issue one (by
  construction; no test). The rules, the lapses and the limits are in
  [access-model.md](access-model.md#an-invitation-into-an-account).

  **Opening the link changes nothing; Continue binds it to one browser.** The
  page takes two presses, **Continue** and then **Accept**, and the order is
  the control. Opening `/invitation?code=<token>` renders the invitation and
  writes nothing -- no binding, no cookie -- because mail scanners, link
  previews and email apps' built-in browsers fetch links before people do.
  Continue posts `intent=continue` to `POST /invitation/accept`, which stamps
  a digest (`bindingHash`) on the row and hands this browser the nonce as
  `memql_inv` (`HttpOnly; Secure; SameSite=Lax; Path=/invitation`, `Max-Age` =
  the invitation's remaining life). The page then offers Accept, which
  completes only in a browser holding that cookie, so a forwarded email cannot
  be accepted anywhere else. The page used to bind on the first open instead.
  That gave the invitation to whatever fetched the link first, and it refused
  invitees even when nothing else had: the emailed link opens on identity's
  host, MemQL OS then posts the page's forms from its own host, and the
  host-only cookie the first open set never reached the Accept.

  | Case | What happens |
  |---|---|
  | **A mail scanner, link preview or prefetcher fetches the link** | The page renders. Nothing is written, and the invitation stays unbound. |
  | **The invitee presses Continue, then Accept** | Bound to that browser, accepted there, and on to `/enroll` in the same window. |
  | **The link is opened in another browser after Continue** (a forwarded email, a second device) | Refused: *Finish in the browser you continued with*. The page does not show whom the invitation is for. |
  | **A forwardee presses Continue first** | They hold the binding, as the first opener did before; the invitee is refused. Revoke the invitation and issue a fresh one. |
  | **The invitee pressed Continue in an email app's built-in browser, then opened the link elsewhere** | Refused in the second browser. Finish in the first one, or ask for a fresh invitation. |
  | **Accept is posted without Continue** | Refused (*Press Continue first*), and nothing is spent. The page never offers Accept first. |
  | **An invitation bound when its link was opened, before this change** | Keeps that binding; nothing migrates it. Expect its invitee to be refused: revoke it and issue a fresh one. |

  The audit trail separates the outcomes: `invitation_continued` names the
  browser that bound the invitation (source IP and user agent),
  `invitation_binding_taken` is a second browser refused at Continue, and
  `invitation_accept_denied` carries `not_continued` or `binding_mismatch`.

  **What the registration mode does to it.** The policy is applied in the
  gate (`component/identity/adminops`), never by the console:

  | Mode | Issuing an invitation |
  |---|---|
  | `invite_only` | The normal path. The link is the only way in. |
  | `waitlist` | This verb mints the `invitationId` `approveAccessRequest` needs, which is what turns the queue into an admission. |
  | `domain_restricted` | **Refused** unless the address matches the allowlist. A link the recipient cannot redeem is worse than a refusal -- they only find out after clicking. |
  | `directory` | The normal path for somebody the directory does NOT cover -- a contractor, an auditor. Staff need no invitation, which is the mode's whole point; an invitation is the escape hatch for everyone else, and it still works. |
  | `open` | Permitted, and the reply says the mode so a console can tell the operator this is a courtesy: the recipient could have registered unaided. |

  An inviter cannot grant a role above their own, compared on the cluster's
  one ladder (`auth.RoleRank`) -- **and cannot grant one whose people-authority
  exceeds their own**, which is a second, different question.

  The two are not the same because rank and authority disagree at one rung.
  developer ranks 300 and admin 200, so the rank cap alone would let a
  developer invite an address they control **as an admin** -- and an admin
  holds the `principal` verbs a developer does not. That is a two-move path to
  owner, since `SetUserRole` caps nothing. `auth.GrantsPrincipalAuthorityBeyond`
  refuses it. An admin still cannot mint a developer invitation, on rank.

  **Why developer is on this list** (memql#4917). Issuing an invitation is the
  `create` verb on the `admission` resource (`auth.CanAdmitPeople`), held by
  owner, admin and developer. It is deliberately NOT `create` on `principal`,
  the user-management authority behind `auth.AtLeastAdmin`, which gates ten
  other operations here including role changes, suspensions, token revocation
  and recovery-key rotation. A developer standing a cluster up alongside the
  owner can get colleagues in; they still cannot edit, re-role or suspend
  anybody who accepts. Enrolment links ride the same capability, for the same
  reason: both are a credential that admits a named person.

  **An enrolment link is bounded by WHO IT NAMES, not only by who mints it**
  (and this is stricter than it used to be). The link authorizes exactly one
  action, registering a passkey as the named user, and neither `/enroll` nor
  the WebAuthn ceremony compares ranks -- so whoever holds a link for an
  account can sign in as it. `IssueEnrolmentLink` therefore applies
  `auth.GovernPrincipal`: an owner-ranked target is reachable only by an
  owner, an owner reaches everyone, minting one for **yourself** is always
  allowed, and otherwise the caller must STRICTLY outrank the target. It is
  ANDed with `auth.GrantsPrincipalAuthorityBeyond`, because outranking is not
  the same as holding more authority -- a developer outranks an admin and holds
  fewer `principal` verbs, so rank alone would let them mint a link for an
  admin account and sign in as it.

  Before this, the target only had to exist. An admin could mint a link for
  the OWNER and take the account, and the admission capability would have
  extended that to developer. Two consequences to expect: an admin can no
  longer mint a link for another admin (peers do not outrank each other, which
  is what a role change on the same account already refuses), and nobody but
  an owner can mint one for an owner.

  `revoke_user_invitation` is the undo for a link sent to the wrong address.
  It is a SOFT cancel -- the row stays and its token hash stays taken, because
  revoking does not make the holder forget the token they were sent.

  **Redemption is validated** (memql#4282). The presented token is hashed and
  resolved to its row, which must be `kind="user"`, active, pending, unexpired,
  and issued **for the address registering**. Before that, the invitation was a
  presence check -- `strings.TrimSpace(x) != ""` -- so any non-empty string
  satisfied `invite_only` and bypassed `domain_restricted`. Each rejection is
  audited, and none of them fails the request: an unusable invitation means the
  caller has none, and the registration mode then decides on its own terms.

Tokens are stored as SHA-256 hashes (column: `tokenHash`); the
plaintext is shown only once at issuance.

## External users

External users (email did not match `MEMQL_IDENTITY_INTERNAL_DOMAINS`)
are flagged `internal=false` and take the default cluster-wide role,
`reader` (`Store.CreateUserOnFirstLogin` substitutes it when the
caller passes an empty role).

They get no separate workspace. The
`provisionPersonalPartitionOnFirstLogin` automation this section used
to describe was removed with partitioning in #56 and does not exist
in the tree; neither does the
`v1:identity:partitionAccess(role=owner)` grant it stamped. What
bounds an external user today is the per-row check on each concept
they read -- see
[access-model.md](access-model.md#what-the-role-actually-decides).

An external user with no invitation gets in only when something places
them in an account ([Registration modes](#registration-modes)); `reader`
is not primary staff, so a domain join or a role scoped to a client
account is what places them. A person who is in no account all the same
is the cluster owner's to place. One the day-one list names (in no
account when step 4 first ran) keeps acting in the primary account until
then; anybody else in no account acts in none, so nothing they write is
filed under the primary account
([People in no account](access-model.md#people-in-no-account)).

## Internal users

When `MEMQL_IDENTITY_INTERNAL_DOMAINS` matches the registering email's
domain, the user is flagged `internal=true` and assigned the
cluster-wide `MEMQL_IDENTITY_INTERNAL_DEFAULT_ROLE` (default `writer`).
This is captured at registration so policy decisions stay stable
even if the configuration drifts later.

Being internal places nobody in an account. With no invitation, an
internal address gets in only when something places it
([Registration modes](#registration-modes)): the default role, `writer`,
is not primary staff, so an internal address waits like any other unless
its role is primary staff (the default role set to one, or a directory
group mapped to one) or names a client account, or a domain join places it
(`TestAnArrivalIsPlacedByAPrimaryStaffRoleItsRolesAccountOrADomainJoin`).
Whether colleagues on the cluster's own domains should wait is the owner's
to decide.

## User-row creation

Users are created through one function inside the identity service,
`Store.CreateUserOnFirstLogin`: the magic-link verification path, the
directory sign-in, invitation acceptance, the bootstrap owner's
enrolment and a role test's persona all call it. When a fresh email
completes a magic-link flow, the verifier inserts the
`v1:identity:user` row and the matching `v1:identity:identity` row
(variant=magic_link) together. Those two rows are the whole of it --
there is no third grant row, and no automation runs afterwards to
materialise a workspace. A new address that nothing places in an
account gets no user row at all: it waits as an access request
([Registration modes](#registration-modes)).

There is **no** `session.opened` auto-provision automation. An
earlier `bootstrapIdentity` automation existed as a backstop for
legacy external subjects from the pre-identity-service era; it
was retired because every cluster now goes through the magic-
link flow and the automation kept creating phantom rows for
synthetic dev-mode subjects. If you encounter a stale row from
that automation in an existing deployment, hard-delete it
manually -- there is no migration path, since the row was never
something the modern identity model could bind real credentials
to.

## Account deletion

Users request deletion from `/me/settings` in the identity web app,
which reaches the `scheduleAccountDeletion` mutation
(`dsl/identity/mutations.memql`) -- there is no separate `/me/delete`
route. The mutation stamps `deletionScheduledAt` on the user row but
does not hard-delete; an `accountDeletionSweep` cron runs after
`MEMQL_IDENTITY_DELETION_COOLDOWN_DAYS` and performs the cascade:

- User row hard-deleted
- All `v1:identity:identity` / `v1:identity:authSession` rows for
  the user hard-deleted
- Audit / access-request / invitation references to the user are
  tombstoned (`<deleted:hash>`) rather than removed, preserving
  the audit trail

The user can call `cancelScheduledDeletion` any time
during the cooldown to abort the deletion.

## Related

- [access-model.md](access-model.md) -- enforcement layer + role
  spectrum.
- [identity-service.md](identity-service.md) -- env vars, key
  rotation, anti-abuse tuning.
