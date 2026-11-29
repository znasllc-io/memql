# Client approval (step 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Primary staff reach a client account's rows only when they are in that account, and nothing a client's site does by itself stops.

**Architecture:** Two pushes to `main`. Push A adds records and rules that change nobody's access: who approved a membership, the stand-in owner at creation, the hand-on of rows when a member is removed, the mark that identifies unattended work, and a background pass that places the primary people who built things into the accounts they built them in. Push B changes what primary staff reach: their account scope, one AND-ed predicate on account-recorded rows in four places, the role bound inside a client account, the administration powers and the routes outside the row rules. Code is lifted from the local branch `hold/client-approval-boundary` (its base is `0a937e5d6`; read a file with `git show hold/client-approval-boundary:<path>`, a change with `git diff 0a937e5d6 hold/client-approval-boundary -- <path>`) wherever its hook fits. Its predicate is replaced.

**Tech Stack:** Go 1.26, Postgres with TimescaleDB through `bun`, the MemQL DSL under `dsl/`, React and TypeScript under `clients/os`.

**Spec:** `docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md`. Read it first. This plan covers its Step 1 only.

## Global Constraints

- "Primary staff" is a PERSON whose STORED role is unscoped and at admin rank or above: `auth.IsClusterOperator(role)`. The cluster acting for itself (`AccessContext.Synthetic`) is never primary staff.
- "In a client account" is `(*accountAccessState).inAccount(userID) != ""` (Task A1). Nothing else decides it.
- One answer in four places: the SQL predicate, the row gate, subscriptions and the write guard.
- No configuration switch and no environment variable.
- Unattended work is identified by `auth.ContextWithUnattendedAccount` (Task A4) and by nothing else. A person's own session can never carry it.
- Rows whose recorded account is ABSENT are untouched by this whole step. Tests run with account recording off, so most fixture rows have none.
- Never `%q` in a DSL call string: use `langparser.QuoteString` with `%s` (`TestDSLCallStringsDoNotUseGoQuoting`).
- Concept fields and enum values are only added, never removed. After a concept change run `make concept-snapshot` and `make sdk-gen`, and commit what they write.
- An added embedded file (a migration, a `.memql` file) changes a pinned count in `embed_inventory_test.go`.
- A decision that crosses replicas is read from rows per request. It gets a test with two engines over one Postgres (`livenessEngines(t)` in `component/memql/liveness_storage_db_test.go:22` returns two).
- Database tests skip without a database. Run them as:
  `S=/private/tmp/claude-501/-Users-znas--claude-spares-spare-FLFZak/33fe3723-b2c2-479a-b388-3b707c5a2b2d/scratchpad; PATH="$S/bin:$PATH" psql -X -q -c "CREATE DATABASE <name>"; PATH="$S/bin:$PATH" PGDATABASE=<name> psql -X -q -c 'CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE; CREATE EXTENSION IF NOT EXISTS "uuid-ossp"; CREATE EXTENSION IF NOT EXISTS pgcrypto; CREATE EXTENSION IF NOT EXISTS vector;'` once, then
  `MEMQL_REQUIRE_DB=1 MEMQL_DATABASE_DSN='postgres://memql:memql_dev@127.0.0.1:55432/<name>?sslmode=disable' go test -count=1 -run '<pattern>' ./component/memql/`. Use a database name of your own (`claude_impl_<task>`), and drop it when the task is done.
- Do not run `go test ./scripts/make/` or `make test` from a tree older than `8816f9dcb`. Do not run `make dev`, `make up` or `make down`.
- Stage files by explicit path. End every commit message with `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`. No emojis anywhere. A comment says why a branch exists, not what the line does.
- Do not push. The session that owns this plan pushes after the whole matrix passes.

## Review Focus

1. **A primary person is removed while they own a client's package.** The package's next credential read and deployment write must run under the account's owner. Test in Task A3.
2. **A developer creates a client account on a cluster whose primary account names no owner.** The creator keeps the account, as today, and nothing is refused; the one-time pass moves it once the cluster has its owner. Tests in Tasks A2 and A5.
3. **Rows with no recorded account.** A primary person not in any client account reads them exactly as before step 1. Test in Task B2.
4. **The primary owner added to a client account as a Viewer.** They read its rows and cannot write one. Test in Task B4.
5. **A stream opened before a removal.** It stops delivering that client's rows on another replica within seconds. Test in Task B6.

---

# Push A: what adds

Facts every Push A task relies on (read on `main` at `8816f9dcb`):

- A membership row is written by an account-access action only through
  `changeAccountAccess` (`component/memql/account_access.go`), whose context carries
  `accountAuthorityMutationKey`. The store (`validateAccountAuthorityAppend`,
  `component/memql/account_authority_store.go`) refuses any other writer that is not
  internal origin, and refuses a writer WITHOUT that key that sets `organizationRole`
  or `allowedApps`. So a membership that carries a role is written inside package
  `memql`, in a transaction that holds `accountAuthorityLock`.
- `(*accountAccessState).role(userID)` already answers a client account's role from
  the membership row or the owner reference. `manager()` adds the standing staff
  arms; Push A leaves `manager()` alone.
- `staff()` is developer rank and above. "Primary staff" in this plan is wider:
  `auth.IsClusterOperator` of the person's STORED role (admin rank and above, unscoped).
- `hierarchyFixture(t)` (`component/memql/account_access_db_test.go`) leaves: cluster
  owner `primary-owner`; client people `client-owner`, `developer-a`, `developer-b`,
  `member`, `stranger` (cluster role `viewer`); accounts `client` and `other`;
  `client` owned by `client-owner` after a transfer, so `primary-owner` holds the
  previous owner's Developer membership in `acct-client`; `other` owned by
  `primary-owner`.

## Task A1: Record who approved a membership, and one answer to "is this person in this account"

**Files:**
- Modify: `dsl/identity/concepts.memql` (concept `groupMembership`, about line 793)
- Create: `component/memql/account_access_writer.go` (the two closures of `changeAccountAccess`, as a type)
- Modify: `component/memql/account_access.go`
- Create: `component/memql/client_accounts.go`
- Modify: `component/memql/account_authority_store.go` (the `conceptIdentityGroupMembership` case)
- Modify: `component/memql/rowauthz_account.go` (`accountScopeMemo`, one more memoised read)
- Regenerate: `component/conceptfields/concept-fields.snapshot.json`, the generated SDK concept files
- Test: `component/memql/client_accounts_db_test.go` (create)

**Interfaces produced (later tasks use these names exactly):**

```go
// account_access_writer.go
type accountAccessWriter struct {
	e       *MemQLEngine
	tx      bun.Tx
	s       *accountAccessState
	actor   string // bare user id recorded as the writer; "" for the engine
	written []memorynodes.Node
}

// Returns the context every append must use (it carries accountAuthorityMutationKey
// and the provenance) and the writer.
func (e *MemQLEngine) newAccountAccessWriter(ctx context.Context, tx bun.Tx, s *accountAccessState, actor string, change accountAuthorityMutation, via string) (context.Context, *accountAccessWriter)
func (w *accountAccessWriter) appendRow(ctx context.Context, concept, id string, payload map[string]any) error
func (w *accountAccessWriter) writeMember(ctx context.Context, groupID, userID string, next auth.AccountRole, remove bool, apps any, origin string) error
// After the transaction commits: cache invalidation, NotifyWrite and the graph
// events, exactly what accountAccessOperation does today for `written`.
func (e *MemQLEngine) announceAccountAccessWrites(ctx context.Context, actor string, written []memorynodes.Node)

// account_access.go
func (s *accountAccessState) operator(userID string) bool
func (s *accountAccessState) inAccount(userID string) auth.AccountRole

// client_accounts.go
const (
	membershipOriginTransfer = "transfer" // the previous owner's place after a transfer
	membershipOriginBoundary = "boundary" // placed by the one-time pass
	membershipOriginCreator  = "creator"  // the primary person who created the account
)
// One active membership row of an account's own group places a primary person in
// that account only when the account gave it.
func membershipPlaces(payload map[string]any, userID string, operator bool) bool
// Every CLIENT account one person is in, keyed by bare account id, with the role
// that account gave them. Never contains "self". Read from rows; memoised for the
// request when the account scope memo is installed, correct without it.
func (e *MemQLEngine) clientAccountRoles(ctx context.Context, userID string) map[string]auth.AccountRole
```

**The rule (design, "Being in a client account").**

- `membershipPlaces`: `true` for anyone who is not an operator. For an operator: the
  row's `origin` is one of the three constants above, or `BareShortId(clientApprovedBy)`
  is non-empty and is not the person themselves.
- `inAccount`: `""` for a person who is not an active user; `auth.AccountOwner` when
  they are `s.owner()`; on the primary account, `s.role(userID)`; on a client account,
  the role of their active membership in the account's own group (`s.member`) when
  `membershipPlaces` holds (`organizationRole` when valid and not Owner, else
  `auth.AccountViewer`), else `""`.
- `clientAccountRoles` answers the same for every client account at once, from: the
  person's stored role (`e.organizationUserRole`; not found means an empty answer),
  the newest membership rows naming them, the newest group rows (`status` active,
  `kind` account, id `acct-<accountId>`, `accountId` matching) and the newest account
  rows (`status` active; an account whose `ownerUserId` is the person answers Owner).
  It must agree with `inAccount` for every person and every client account; a test
  holds them together.

**An account's own managers can place primary staff (design D7, D8).** Today only the
cluster owner and standing staff place a person who is not yet in an account
(`placesNewMembers`), so a client's owner has no way to admit a primary person. Add
one arm: on a client account, the target is `s.operator(target)` and the actor's
`s.inAccount(actor)` is Admin or above. The role they may give is still decided by
`auth.MayManageAccountMember` (strictly below their own), and nobody places
themselves (`uid == actor` is already refused). The roster's `candidates` then offer
primary staff to such a manager, and nobody else new.

**What `writeMember` records.** `origin` is written as given. For the account's own
group of a client account (`groupID == "acct-"+accountID`, `accountID != "self"`):

- a removal deletes `clientApprovedBy`;
- origin `"added"` sets `clientApprovedBy` to the writer's actor when
  `actor != userID` and `auth.MayManageAccountMember(s.inAccount(actor), "", next)`
  holds (the actor is in the account, at Admin or above, strictly above the role
  given), and deletes it otherwise. `manager()` may let the call through on a
  standing role; only the role the account itself gave the actor makes an approval;
- any other origin deletes it.

Every existing call passes `"added"`, except the previous owner's row in the
`transfer` case, which passes `membershipOriginTransfer`.

**What the store holds, for every writer** (`validateAccountAuthorityAppend`, membership case):

1. A row whose `status` is not `active` never carries `clientApprovedBy`: the store
   removes the key from the payload it stores (re-marshal `node.Payload`, as the user
   case does for `revocationEpoch`).
2. A writer without `accountAuthorityMutationKey` may not change `clientApprovedBy`
   from the stored row's value (after rule 1), and may store one of the three counted
   origins only when the stored row is active with that same origin. Refusal text:
   `account_access_managed: use account membership management to change who approved a membership`.

Why: a removal by any path ends the approval, and a lifecycle writer (invitation,
domain join, role test, the group integration) can never create or revive one.

- [ ] **Step 1: Write the failing tests** in `component/memql/client_accounts_db_test.go`. `dev` and `dev2` are `seedPrincipal(..., auth.RoleDeveloper)`; `adm` is `auth.RoleAdmin`. "The owner" is `client-owner` calling as `auth.Role("viewer")`, as `TestAccountHierarchyTransactional` does.

```go
// loads the state inside a transaction the way the builtin does and answers inAccount
func inAccountOf(t *testing.T, e *MemQLEngine, account, user string) auth.AccountRole
// the stored newest membership row's payload, or nil
func membershipRow(t *testing.T, e *MemQLEngine, group, user string) map[string]any

func TestTheOwnerIsInTheirAccount(t *testing.T)                   // inAccount(client-owner) == AccountOwner
func TestAPrimaryPersonNobodyAddedIsNotInTheAccount(t *testing.T) // inAccount(dev) == ""
func TestAnAccountsOwnerPlacesAPrimaryPerson(t *testing.T)
//   the owner runs members{userIds:[dev], role:"developer"}: accepted. inAccount(dev) == AccountDeveloper,
//   stored clientApprovedBy == "client-owner", stored origin == "added".
func TestAnAccountsOwnerPlacesThePrimaryOwner(t *testing.T)
//   after the owner removed primary-owner (the previous owner), the owner adds primary-owner back as "developer": accepted and counted.
func TestAnAccountsDeveloperPlacesAPrimaryPersonOnlyBelowThemselves(t *testing.T)
//   developer-a (raised to developer by the owner) adds dev as "admin": accepted and counted (clientApprovedBy developer-a);
//   developer-a adds dev2 as "developer": refused "account_member_refused".
func TestAnAccountsManagerStillCannotPlaceAStranger(t *testing.T)
//   the owner adds "stranger" (cluster viewer, in no account): refused "add people through an account invitation first".
func TestTheRosterOffersPrimaryStaffToTheAccountsOwner(t *testing.T)
//   the owner's accountAccess answer has dev and adm among "candidates" and not "stranger".
func TestAMembershipGivenFromOutsideTheAccountDoesNotCount(t *testing.T)
//   the owner removes primary-owner from "client"; primary-owner (cluster owner, no longer in it) runs
//   members{userIds:[dev], role:"viewer"}: accepted as it is today; stored clientApprovedBy is absent; inAccount(dev) == "".
func TestAStandingRoleDoesNotApproveAboveTheRoleTheAccountGave(t *testing.T)
//   primary-owner is in "client" as a Developer (the previous owner). He runs members{userIds:[dev], role:"developer"}
//   (manager() lets the cluster owner): the row is written, clientApprovedBy is absent, inAccount(dev) == "".
//   He runs members{userIds:[dev2], role:"admin"}: clientApprovedBy == "primary-owner", inAccount(dev2) == AccountAdmin.
func TestThePreviousOwnerStaysInAfterATransfer(t *testing.T)
//   in the fixture: stored origin of acct-client-primary-owner is "transfer"; inAccount(primary-owner) == AccountDeveloper.
func TestRemovingAMemberEndsTheirApproval(t *testing.T)
//   the owner places dev, then removes dev: the stored row has no clientApprovedBy; inAccount(dev) == "".
func TestALifecycleWriterCannotApprove(t *testing.T)
//   newBunStore(e.database()).InsertMemoryNode under auth.ContextWithInternalOrigin of an active membership for dev
//   carrying clientApprovedBy "client-owner" is refused "account_access_managed"; the same row with origin "boundary"
//   and no clientApprovedBy is refused too; with origin "invitation" and neither, it is accepted and inAccount(dev) == "".
func TestALifecycleRemovalDropsTheApproval(t *testing.T)
//   an internal-origin store insert that sets dev's approved membership to "removed" (payload otherwise unchanged)
//   is accepted, and the stored row has no clientApprovedBy.
func TestAnOrdinaryMembersRoleIsUnchanged(t *testing.T)
//   for client-owner, developer-a, developer-b, member, stranger: inAccount == role, on "client" and on "other".
func TestTheResolverAgreesWithTheAccountState(t *testing.T)
//   after: the owner placed dev, primary-owner placed dev2 from the standing role (not counted), adm untouched.
//   For every seeded person p and each of "client", "other": clientAccountRoles(p)[account] == inAccountOf(account, p)
//   (a missing key equals ""), and no answer has the key "self".
func TestAPlaceGivenOnOneReplicaIsSeenByTheOther(t *testing.T)
//   the two engines of livenessEngines(t) share one database: place dev through A, B's clientAccountRoles(dev)
//   has it under a fresh context; remove dev through A, B's answer loses it.
```

- [ ] **Step 2: Run them; they fail to compile** (`inAccount` undefined).
- [ ] **Step 3: Add the field and the three origins** to `groupMembership`. The field's `@description` says: who gave this membership while themselves in the account at a role above it; engine-written, never supplied by a client; absent on a membership nobody in the account gave, and absent on a removed one. Extend the `origin` description with the three new values in one sentence each. Run `make concept-snapshot` and `make sdk-gen`.
- [ ] **Step 4: Move the two closures into `accountAccessWriter`** with no change of behaviour, and have `changeAccountAccess` and `accountAccessOperation` use it. Run `go test -count=1 -run 'AccountHierarchy' ./component/memql/` with a database: PASS before going on.
- [ ] **Step 5: Implement the rule** (`operator`, `inAccount`, `membershipPlaces`, `clientAccountRoles`, the placing arm, what `writeMember` records, the two store rules).
- [ ] **Step 6: Run** `go test -count=1 -run 'InTheirAccount|InTheAccount|Places|Roster|Membership|StandingRole|PreviousOwner|Approval|Approve|Resolver|Replica|OrdinaryMember|AccountHierarchy' ./component/memql/` and `go test -count=1 ./integrations/groups/ ./component/identity/roletest/`, each with a database. Expected: PASS.
- [ ] **Step 7: Run** `go build ./... && go vet ./component/memql/ && make concept-snapshot-check && make sdk-gen-check`. Expected: clean.
- [ ] **Step 8: Commit.**

## Task A2: The primary owner stands in for a client account a developer or admin creates

**Who "the primary owner" is, here and in Task A5.** The person the primary account
names: `ownerUserId` of the `self` account row, when that person is an active user.
NOT "the one user whose role is owner": test databases hold many unrelated owner-role
users, and the harnesses of `component/pipelinerun`, `component/packages`,
`component/emailrules`, `component/campaigns` and others create client accounts as a
developer and rely on that developer owning them. Their databases name no owner on
`self`, so they are untouched. Production's `self` is named by the pass of Task A5
before it does anything else.

**Files:**
- Create: `component/memql/account_stand_in.go`
- Modify: `component/memql/account_authority_store.go` (the `"v1:accounts:account"` case)
- Modify: `component/memql/executor_mutation.go` (after an account row is stored)
- Modify: `component/memql/rowauthz_account.go` (`AccountScopeExpression.InAccount`, its lowering), `component/memql/rowauthz_enforce.go` (`enforceRowAuthzOnPlan`, `rowAuthzAdmitsMode`), `component/memql/engine.go` (the plan signature, about :1450)
- Test: `component/memql/account_stand_in_db_test.go` (create)

**Interfaces:**
- Consumes: `clientAccountRoles`, `accountAccessWriter`, `announceAccountAccessWrites`, `membershipOriginCreator`, `authorityRow`.
- Produces:

```go
// The primary account's named owner when that person is an active user, else "".
// Reads through db so the store can ask inside its locked transaction.
func namedPrimaryOwner(ctx context.Context, db bun.IDB) (string, error)
// Gives the creator a Developer membership of origin "creator" in the account's own
// group. One transaction under accountAuthorityLock; a second call writes nothing,
// and a person who already has a membership row there (any status) is left alone.
func (e *MemQLEngine) placeAccountCreator(ctx context.Context, accountID, creator string) error
```

**Rules.**

- **In the store, under the authority lock** (so it cannot race the pass of Task A5): on the CREATE (no stored row) of an active account other than `self` whose `ownerUserId` names an active user whose stored role is `auth.IsClusterOperator` and is not `owner`, and `namedPrimaryOwner` answers somebody, the stored `ownerUserId` becomes `conceptIdentityUser + ":" + <that person>` (re-marshal `node.Payload`, as the unowned repair below it does). When `namedPrimaryOwner` answers nobody the row is stored as written. An update never moves the owner.
- **After the row is stored**, `executeWrite` reads the account's stored owner; when the write was a create, the actor is a person whose stored role is `auth.IsClusterOperator`, and the stored owner is somebody else, it calls `placeAccountCreator`. A failure there is logged with the account and the person and does not fail the create: the account exists and its owner can add the person. Say so in the comment.
- **The account's own row.** Today `accountsStaff` (developer and above) reads and writes every account row, and an admin only by the declared tier, which the stand-in takes away for the account they just created. So: an organization operator who is in a client account reads that account's row, and writes it when their role there is Developer or above. Row gate: in `rowAuthzAdmitsMode`, directly after the `accountsStaff` admission. SQL: `AccountScopeExpression{InAccount: true}` OR-ed beside the `RankExempt` arm in `enforceRowAuthzOnPlan`; it lowers to an `accountScopeMatch{field: "id", rowID: true, accounts: <both spellings of every account in clientAccountRoles>}`, or to a false constant when the caller is in none.
- **The plan cache.** The lowered arm is one caller's answer. Where the plan signature adds the account term (`treeHasAccountScope`), add a sorted digest of the caller's `clientAccountRoles`, so two callers never share a lowered plan and a person added to an account gets a new one. Look for a result cache key built the same way and give it the same term.

- [ ] **Step 1: Write the failing tests** (fixture: `hierarchyTestEngine`; `seedPrincipal` for `primary-owner` as owner, `dev` as developer, `adm` and `adm2` as admin; `seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")` names the primary owner).

```go
func TestADeveloperCreatesAClientAccountAndTheOwnerStandsIn(t *testing.T)
//   dev runs mutation createClientAccount; the stored ownerUserId is primary-owner.
func TestTheCreatorIsADeveloperOfTheAccount(t *testing.T)
//   after the create and seedGroup(acct-<id>): membership acct-<id>-dev is active, origin "creator",
//   organizationRole "developer"; clientAccountRoles(dev)[id] == AccountDeveloper.
func TestTheOwnerCreatingAClientAccountOwnsItAndGetsNoCreatorRow(t *testing.T)
func TestWithNoNamedPrimaryOwnerTheCreatorKeepsTheAccount(t *testing.T)
//   no "self" row names an owner: dev's create succeeds, the stored ownerUserId is dev, no creator row is written.
func TestAnAccountUpdateDoesNotMoveItsOwner(t *testing.T)
//   an account stored with ownerUserId dev (seedAccountOwnedBy) is renamed by dev: ownerUserId is still dev.
func TestAnAdminStillReadsAndEditsTheAccountTheyCreated(t *testing.T)
//   adm creates an account; `query clientAccountsAll(includeArchived: true)` as adm contains it; adm renames it.
func TestAnAdminDoesNotReadTheOwnersOtherAccounts(t *testing.T)
//   primary-owner creates account "private"; adm's list does not contain it (unchanged behaviour).
func TestAPageOfAccountsIsFullForAnAdminInSome(t *testing.T)
//   12 accounts created by primary-owner and 5 by adm, read by adm with a page size of 5: 5 rows, all adm's.
func TestTwoAdminsDoNotShareAnAccountsPlan(t *testing.T)
//   adm and adm2 each create one account; each lists only their own, in both orders, on one engine.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement** the stand-in, the creator's place, the account-row admission in both halves, and the cache key terms.
- [ ] **Step 4: Run** the new file and `go test -count=1 -run 'Account|RowAuthz|Organization|Rank' ./component/memql/` with a database. Expected: PASS.
- [ ] **Step 5: Commit.**

## Task A3: A removed member's shared things pass to the account's owner

**Files:**
- Create: `component/memql/account_row_pass.go`
- Modify: `component/memql/account_access.go` (`accountAccessOperation`, after its transaction commits)
- Test: `component/memql/account_row_pass_db_test.go` (create)

**Interfaces:**
- Consumes: `ownerHeld` (`owner_held_write_guard.go`), `organizationOwnedConcept`, `rowAuthzDeclFor`.
- Produces:

```go
// A kind whose rows an account's people share and whose owner is a named field:
// the owned tier, an owner field other than "id", and either account="accountId"
// or organizationOwnedConcept. Never an owner-held kind, an access code or its
// session, or an authority record (account, group, membership, invitation, user).
func organizationKind(concept string) bool
// Every newest row of an organization kind recorded under the account and owned by
// fromUserID gets toUserID as its owner. Internal origin, the cluster's own actor.
func (e *MemQLEngine) passAccountRows(ctx context.Context, accountID, fromUserID, toUserID string) (int, error)
```

A kind whose account field is a list (`account="accountIds"`: library artifacts, goals, compose rows) is a person's own row shared WITH accounts. It never passes.

**Amended while building (2026-11-29).** Three things the first attempt found:

- `executeWrite` restores the stored owner on every write to an existing organization-owned row that records an account. The hand-on is the one write allowed past it, through an unexported context mark that `executeWrite` honours only for an internal-origin write under a synthetic actor.
- Only the kinds people BUILD pass (`ownerPassKinds`: site, package, pipeline, channel, campaign, campaignSeries, journey, emailRule, newsletterBinding, senderIdentity, audience, template, emailLayout, brandKit, testSettings). Records of what happened stay with whoever made them (`ownerStaysKinds`: delivery, engagementEvent, consentEvent, journeyEnrollment, newsletterSignup, recipient, packageDeployment, pipeline run). `passesToAccountOwner(concept)` is the test later tasks use; `PassesToAccountOwner` is its export.
- The hand-on is recorded in table `account_owner_hand_on` inside the access transaction and retried until done: `func (e *MemQLEngine) RunPendingAccountHandOns(ctx context.Context) (done int, err error)`.

The full text is `task-A3-addendum.md` in the plan's workspace; the commit message of the task carries the same.

- [ ] **Step 1: Write the failing tests.**

```go
func TestOrganizationKindsAreTheSharedOwnedKinds(t *testing.T)
//   true: v1:platform:site, v1:platform:package, v1:campaigns:campaign, v1:pipelines:run.
//   false: v1:platform:sourceConnection, v1:platform:sourceCredential, v1:router:vendorKey,
//   v1:platform:siteAccessCode, v1:platform:siteAccessSession, v1:accounts:account,
//   v1:identity:group, v1:identity:groupMembership, v1:library:artifact, v1:work:goal.
func TestARemovedMembersSiteAndPackagePassToTheAccountOwner(t *testing.T)
//   in "client": developer-a owns a site and a package recorded under "client"; client-owner removes
//   developer-a (members, remove:true); both rows' ownerUserId is client-owner.
func TestTheRemovedMembersRowsElsewhereStay(t *testing.T)     // their site under "other" and their site with no accountId keep them
func TestTheRemovedMembersSourceConnectionStays(t *testing.T) // a v1:platform:sourceConnection of theirs under "client"
func TestAMemberWhoLeavesPassesTheirThingsToo(t *testing.T)   // operation "leave" on acct-client
func TestBothSpellingsOfTheIdsAreFound(t *testing.T)          // one row stores canonical accountId and ownerUserId, one bare
func TestRemovingFromThePrimaryAccountPassesNothing(t *testing.T)
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.** Select the newest version per row id for the concept and compare in Go, as `rowsOwnedBy` does in `integrations/identity/ownership_transfer.go:250`. Write each with `e.Execute` of `insert(<concept>, id=<id>, payload={<owner field>: <to>})` built with `langparser.QuoteString`, under `auth.ContextWithInternalOrigin` over the cluster's own actor (`auth.MaintenanceActor` or what the engine's sweeps use; read `component/auth` for the name).
- [ ] **Step 4: Call it** after the access transaction has committed: once for each person a `members` call removed from a client account's own group, and for a `leave` of it; `toUserID` is the account's owner. A failure is logged with the account and the person and does not undo the removal; the comment says why (the removal is the authority decision and must stand).
- [ ] **Step 5: Run** the new file and `-run AccountHierarchy`. Expected: PASS.
- [ ] **Step 6: Commit.**

## Task A4: Mark unattended work

**Files:**
- Create: `component/auth/unattended.go`, `component/auth/unattended_test.go`
- Create: `unattended_callers_test.go` at the repository root (package of the other root gates)
- Modify: `component/server/shopper_handler.go` (about :240), `component/server/access_handler.go` (about :873), `component/packages/credentials.go` (about :166), `component/pipelinerun/store_dsl.go` (about :195 and :212)

**Interfaces produced:**

```go
// Marks work the server does for a row of one account with nobody reading:
// a public form, an access-code call, a package's own fetch and deployment
// records, a pipeline's own writes. A blank account marks nothing.
func ContextWithUnattendedAccount(ctx context.Context, accountId string) context.Context
// The bare account id, and whether the context carries one.
func UnattendedAccountFromContext(ctx context.Context) (string, bool)
```

- [ ] **Step 1: Write the failing tests.**

```go
func TestAnUnattendedAccountIsCarriedBare(t *testing.T)   // "v1:accounts:account:acme" and "acme" both read back "acme", true
func TestABlankUnattendedAccountMarksNothing(t *testing.T)
func TestOnlyTheServersOwnEntryPointsMarkUnattendedWork(t *testing.T)
//   walks every non-test .go file tracked in the repository for a call to ContextWithUnattendedAccount and fails,
//   naming the file, when one is outside: component/auth/unattended.go, component/server/shopper_handler.go,
//   component/server/access_handler.go, component/packages/credentials.go, component/pipelinerun/store_dsl.go.
//   The failure text says a new caller is a new way around the client boundary and needs the owner's decision.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement the two functions** with an unexported context key, in the style of `component/auth/call_account.go`.
- [ ] **Step 4: Mark the entry points.** Shopper forms and access-code calls wrap with the site's account where they already call `ContextWithCallAccount`. `credentials.go` wraps its read context with the package's `accountId`. `store_dsl.go` wraps its owner read and owner write contexts with the run's recorded account where the store has it in hand; where it does not, leave that call unmarked and say so in a comment (a run with no recorded account is outside the boundary anyway).
- [ ] **Step 5: Run** `go test -count=1 ./component/auth/ ./component/server/ ./component/packages/ ./component/pipelinerun/ && go test -count=1 -run UnattendedWork .` Expected: PASS.
- [ ] **Step 6: Commit.**

## Task A5: The one-time pass

**Files:**
- Create: `component/database/memory-nodes/migrations/20261128100000_client_boundary.up.sql` and `.down.sql` (Task A3 added `20261128090000_account_hand_on` before it)
- Create: `component/memql/client_boundary_pass.go`, `component/memql/client_boundary_runner.go`
- Modify: `app/engine.go` (beside `NewAccountOwnershipRunner`, about :385), `embed_inventory_test.go`
- Test: `component/memql/client_boundary_pass_db_test.go`, `app/client_boundary_runner_wiring_test.go` (model on `app/account_ownership_runner_wiring_test.go`)

**Interfaces:**
- Consumes: `inAccount`, `passesToAccountOwner` and `RunPendingAccountHandOns` (Task A3, as amended), `accountAccessWriter` (an empty actor records `system:account-access`), `announceAccountAccessWrites`, `membershipOriginBoundary`, the account index readers of `component/memql/account_rows.go`.
- Produces:
  - table `client_boundary_state(id boolean primary key default true check (id), pass_completed_at timestamptz)` and table `client_boundary_notice(account_id text primary key, owner_user_id text not null, people jsonb not null, created_at timestamptz not null default now(), sent_at timestamptz)`.
  - `func (e *MemQLEngine) RunClientBoundaryPass(ctx context.Context) (done bool, err error)`: answers `true` and does nothing when `pass_completed_at` is set; otherwise one transaction that takes `pg_try_advisory_xact_lock` on a key of its own (answer `false, nil` when another node holds it) and then `accountAuthorityLock`.
  - `func NewClientBoundaryRunner(engine *MemQLEngine, provider func() *bun.DB, logger *slog.Logger) *ClientBoundaryRunner`: a component that ticks every 30 seconds for the life of the node. Each tick calls `RunPendingAccountHandOns` (Task A3), and calls the pass until it has answered done once on this node. A tick that fails waits a minute; a pass that is waiting for the cluster's owner is asked again every five minutes.

The pass:

0. Resolves the primary owner from the primary account's state (`loadAccountAccess` of `self`, then `owner()`: the named owner, or the one unambiguous active owner-role user). With nobody it answers `false, nil` and changes nothing: the cluster has no owner yet, and the runner asks again every five minutes. When `self` does not name that person yet, the pass writes the `self` row naming them, so `namedPrimaryOwner` (Task A2) answers from then on.

Then, for every active client account, in id order:

1. an owner whose stored role is `auth.IsClusterOperator` and not `owner` is replaced by the primary owner (the account row's `ownerUserId`, written through the writer) and given a Developer membership of origin `"boundary"` (design D15).
2. every person whose stored role is `auth.IsClusterOperator`, who owns a newest row of a kind that passes to the owner (`passesToAccountOwner`: the things people build, never a record kind) recorded under the account and for whom `inAccount` is `""`, is given a Developer membership of origin `"boundary"` (design D12). Rows are found through the account index readers of `account_rows.go`; the pass never walks a record kind.
3. when it placed anybody and the account's owner is not a cluster operator, one `client_boundary_notice` row names them (`people` is a JSON array of `{"id","name","email"}`). Step 2 of the design sends it.

Then it sets `pass_completed_at`, and after the commit announces what it wrote.

Test fixtures that need an account owned by a developer store it with `seedAccountOwnedBy` (a direct insert), because a create through the engine now gives it to the primary owner.

- [ ] **Step 1: Write the failing tests.**

```go
func TestThePassPlacesAPrimaryPersonWhoBuiltAClientsSite(t *testing.T)
//   dev (RoleDeveloper, in no account) owns a site recorded under "client"; after the pass inAccount(dev) == AccountDeveloper
//   with origin "boundary", and client_boundary_notice has one row for "client" naming dev with owner client-owner.
func TestThePassLeavesAPersonWhoBuiltNothing(t *testing.T)
func TestThePassLeavesAPersonTheAccountAlreadyAdded(t *testing.T)   // no second row version for them
func TestThePassMovesADeveloperOwnedAccountToTheOwner(t *testing.T)
//   account "built" stored with ownerUserId dev; after the pass its owner is primary-owner, dev is a Developer of it
//   (origin "boundary"), and there is no notice row for it.
func TestThePassRunsOnce(t *testing.T)                 // the second call answers done and writes no row version
func TestTwoNodesRunningThePassPlaceEachPersonOnce(t *testing.T)   // both engines of livenessEngines call it at once
func TestThePassSkipsThePrimaryAccount(t *testing.T)
func TestThePassWaitsForAClusterWithNoOwner(t *testing.T)
//   no owner-role user and no named owner on "self": the call answers false, nil, writes nothing, and
//   answers done once an owner is seeded and it is called again.
func TestThePassNamesThePrimaryAccountsOwner(t *testing.T)
//   "self" stored with no ownerUserId and exactly one active owner-role user: after the pass
//   namedPrimaryOwner answers that person.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Write the migration pair** in the style of `20261112100000_account_ownership.up.sql`; raise the pinned count of that directory in `embed_inventory_test.go` by two with a note naming the pair.
- [ ] **Step 4: Implement the pass and the runner.** A node that boots before the migration has run sees the table missing: answer `false` with the error and let the runner wait a minute, as `AccountOwnershipRunner` does.
- [ ] **Step 5: Register the runner** in `app/engine.go` after the account ownership runner, and write the wiring test.
- [ ] **Step 6: Run** the two test files, `go test -count=1 -run TestEmbeddedFileCountsAreStable .`, and `go build ./...`. Expected: PASS.
- [ ] **Step 7: Commit.**

---

## Task A6: Write down what Push A changed

**Files:**
- Modify: `docs/public/operate/auth/access-model.md` (the account hierarchy sections: who places people, ownership, removal)
- Modify: `CLAUDE.md` (the "Account hierarchy" paragraph of "Authorization model")
- Modify: `docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md` (status line; append the section "Decisions made while building" from the text the controller supplies)
- Modify: `dsl/accounts/builtins.memql` only if a builtin's `///` or `@description` text states a rule Push A changed

**What must be true afterwards.** A reader of `access-model.md` learns, in plain sentences and in the present tense: that a membership of a client account records who approved it and what makes an approval count; that an account's own managers can place primary staff below their own role, and nobody else new; that the primary account's named owner stands in as owner of a client account a primary developer or admin creates, with the creator in it as a Developer, and what happens on a cluster with no owner; that an admin reads and edits the account they created through their place in it; that a removed member's shared things pass to the account's owner and which kinds do not; that a one-time pass places the primary people who own shared things in a client account and records what the account's owner will be told; and that none of this yet changes what primary staff can read (the boundary is the next change). Each statement names the regression test that holds it. Nothing describes intended behaviour as built: check every sentence against the code and the tests on this branch.

- [ ] **Step 1:** Read the six task reports in the plan workspace and the code they name. List the statements above with the file and test that proves each.
- [ ] **Step 2:** Write the documentation. Follow `docs/DOCS_STANDARD.md` and the house rules (no emojis, relative links, front-matter untouched except `status` where the standard requires it).
- [ ] **Step 3:** Run `go test -count=1 -run 'Docs|Positioning|Claude|Glossary|Link' . ./docs/...` and whatever doc gates `docs/CLAUDE.md` names. Expected: PASS.
- [ ] **Step 4:** Commit.

---

# Push B: what takes away

Push B is planned in detail when Push A is on `main`, because its tasks lift named hunks from the held branch onto whatever `main` is then. Its tasks and what each must prove are fixed here.

## Task B1: The boundary's own file and the person's scope

Lift `component/memql/account_content.go` as `component/memql/client_boundary.go`, and `BadgeCredential` from the held `component/auth/access_context.go`. Keep the names its call sites use (`accountContentConcept`, `humanContentOperator`, `MayAccessAccountContent`, `scopedContentPredicate`, `contentRowAllowed`, `validateContentPlacement`, `approvedOperatorAccounts`). Replace their bodies' rule:

- `MayAccessAccountContent(ctx, account)`: the cluster acting, yes. Unattended work marked for this account, yes. A person who is primary staff: `self`, or `inAccount != ""`. Anybody else: their scope, as today.
- `approvedOperatorAccounts(ctx)`: `self` plus every client account the person is in. Accounts they own are found from the account rows, not only from memberships.
- `contentPredicate(ctx, concept, verb)` for a judged person: the row's `accountId` is absent, or is one of `approvedOperatorAccounts`; or the concept is a private kind (owned tier, no `account=`, not organization-owned) and the row's owner is the caller. For a concept whose `account=` names a field other than `accountId`, a row with no `accountId` is judged by that field instead. Nothing else: no author-only rule, no rule about the primary account.
- `resolveAccountScope`: lift the held version; a person who is primary staff gets `approvedOperatorAccounts`, the cluster acting keeps `everyAccount`, and unattended work marked for an account gets that account.

Proves: `TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn`, `TestTheClusterActingKeepsEveryAccount`, `TestUnattendedWorkReachesItsOwnAccountOnly`.

## Task B2: Reads

Lift the hunks of `rowauthz_enforce.go` (`enforceRowAuthzOnPlan`, `rowAuthzAdmitsMode`), `rowauthz_account.go` (`ContentConcept`, the `RowID` arm) and `organization_ownership.go` (`organizationDecision`, `organizationReadAllows`, `organizationAuthorizationFingerprint`).

Proves, for a primary person not in `client`:
- `TestTheClusterOwnerEscapeDoesNotOpenAClientsRows` (a `clusterOwner` concept), `TestRankDoesNotOpenAClientsRows` (`rankVisible`, `rankFloor`), `TestTheAccountGrantDoesNotOpenAClientsRows`;
- `TestRowsWithNoRecordedAccountReadAsBefore` (Review Focus 3);
- `TestPrimaryAccountRowsReadAsBefore`;
- `TestAPageOfAKindWithAClientsRowsComesBackFull` (limit 5 over 12 rows, 7 of them the client's: one page of 5);
- `TestAPrivateRowStaysItsAuthorsWhateverAccountItRecords`;
- `TestBeingAddedOpensTheClientsRowsOnAnotherReplica` (two engines).

## Task B3: Writes

Lift the hunks of `rowauthz_write_guard.go` (`guardRowAuthzWrite`), `executor_mutation.go` (`validateContentPlacement` after the stamp), `account_stamp.go` (`callerMayWriteAccount`) and `organization_ownership.go` (`validateOrganizationOwnership`).

Proves: `TestAPrimaryPersonCannotCreateARowInAClientAccountTheyAreNotIn`, `...CannotMoveARowIntoOne`, `...CannotEditAClientsRowThroughTheClusterOwnerEscape`, `TestAShopperFormStillWritesToAClientsSiteWhoseBuilderLeft`, `TestAPackageOfAClientStillDeploysWhenItsBuilderIsNotInTheAccount`.

## Task B4: The role inside a client account, and administering one from outside

`role()` answers `inAccount` for an operator on a client account. `manager()` loses its standing arms for client accounts. `accountHierarchyDecision` loses the operator exemption for client accounts (lift the held hunk). The read builtin `accountAccess` still answers the roster of any client account for the cluster owner, and `apps` stays with `assignsApps`. `transfer` stays as it is on `main` until step 2. Grants to a client's people and groups need the actor in that account (lift `account_access_grants.go`).

Proves: `TestThePrimaryOwnerAddedAsAViewerCannotWriteInThatAccount` (Review Focus 4), `TestAPrimaryDeveloperOutsideAnAccountCannotAddItsPeople`, `TestThePrimaryOwnerStillSeesAClientAccountsPeople`, `TestPrimaryStaffStillSetAClientAccountsApps`, `TestPrimaryStaffStillEditAndArchiveAClientAccount`, and the eight `TestAccountHierarchyStaff*` tests of `account_access_staff_db_test.go` rewritten to the new rule.

## Task B5: The routes outside the row rules

- `integrations/accounts`: every export and move handler that names an account needs `MayAccessAccountContent` for it and an `inAccount` role of developer or owner there (the primary account keeps today's capability alone).
- `component/identity/roletest/service.go`: `Start` refuses a role scoped to a client account the tester is not in.
- `component/identity/adminops`: `IssueEnrolmentLink`, `RotateRecoveryKey` and `ResetSignInPolicy` for a target who is in a client account and is not primary staff need the actor to manage that account.

Proves one refusal and one allowed case for each of the three.

## Task B6: Open streams

Lift the one-line widening of `AdmitSubscriptionRow` to boundary concepts.

Proves: `TestAStreamStopsDeliveringAClientsRowsWhenThePersonIsRemovedOnAnotherReplica` (Review Focus 5) and `TestAStreamStartsDeliveringThemWhenThePersonIsAdded`.

## Task B7: Everything the matrix finds

Run the whole matrix. Each failure is either a test that encoded the standing rule (rewrite it to add the person to the account, lifting the held branch's fixture helpers such as `dbtest.SeedClientAccount`) or a defect in B1 to B6 (fix it there with a test). Record each in the commit message.

## Task B8: Words and screens

`CLAUDE.md` (Authorization model: the standing staff rule at about :1379), `docs/public/operate/auth/access-model.md` (about :282, :816, :826, :880, :888, :915), `organization-ownership.md`, `per-row-authz-audit.md`, a dated note on `docs/superpowers/specs/2026-11-25-developer-access-design.md`. In MemQL OS, `clients/os/src/apps/accounts/AccountAccessEditor.tsx` names how each primary person came to be in the account (added by whom, kept at hand-over, placed when the boundary shipped) and shows the refusals of B4 in words. Read `.agents/skills/memql-ui-design/SKILL.md` first.

---

## The matrix before each push

From the worktree, with `S` as in Global Constraints:

- `"$S/engine-verify2.sh" "$PWD" "$S/engine-logs/<name>U" checks tags gotests tagtests gates routing os sdkts gitleaks modules`
- `"$S/db-run.sh" "$PWD" "$S/engine-logs/<name>D" <class> <alarm> <packages>` for the classes `memql`, `packages`, `campaigns` with `emailstats`, `calls`, `work`, `library`, `release`, `installation`, `shopify`, `datasync`, `wholesale`, `storestats` and `default`, in two streams.
- `agent` and `conformance` through `engine-verify2.sh`.

Every line of both `summary.txt` files says PASS, and no `*.tests.txt` has a line starting `fail`.
