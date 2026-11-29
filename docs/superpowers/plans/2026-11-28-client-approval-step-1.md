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

> **Read this first (2026-11-29).** Push A was built as written below and then changed
> by its whole-branch review. What is on the branch differs from this text in three
> ways, and the branch is right: (1) Task A3's hand-on is GONE. Nothing changes the
> owner of an organization row: the engine restores the stored owner on every write,
> and paid call keys, a package's source credential, a pipeline's machines and an email
> rule's arming all key on it. What remains of A3 is the classification of the kinds
> people build (`builtKind`, `builtKinds`, `recordKinds`, `accountBuiltRows` in
> `component/memql/account_built_kinds.go`). (2) Nothing starts the one-time pass
> (Task A5): there is no runner; Push B gives the cluster owner an action that previews
> and runs it. It makes existing memberships of primary staff count as they stand and
> places as Developer only a builder with no membership row. (3) Grants on a client
> account's groups bind a primary person only in decisions about THAT account; in every
> other decision they are left out. The full list is `pushA-fix-wave.md` in
> the plan's workspace, and the design record's "Decisions made while building" says
> why.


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
- Create: `component/database/memory-nodes/migrations/20261129050000_client_boundary.up.sql` and `.down.sql` (Task A3 added `20261129030000_account_hand_on` before it)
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

FINAL. This replaces the plan's "# Push B: what takes away" section as it stands.
Sixteen tasks. Review Focus 3, 4 and 5 of the plan name B2, B4 and B6, which are
unchanged in number.

It is written against Push A AS FIXED by `pushA-fix-wave.md` (in the plan's workspace):
nothing changes a row's owner, the hand-on is gone, the kinds people build are
`builtKind` in `component/memql/account_built_kinds.go`, and `RunClientBoundaryPass`
exists with nothing calling it. Where this text and that file disagree about Push A,
that file is right.

The code was read at `d68c95e15`, `2b02212f3` and `910577f93`. Line numbers in
`component/memql` are `d68c95e15`'s; those in other packages are `910577f93`'s. A
function's name is the address; a line number is a hint.

It carries the controller's rulings on the first draft, on the work the server does in
a row owner's name, on the audit of every place the server acts as a person
(`borrowed-authority-audit.md`), and on the whole-branch review of Push A (no ownership
change; the placement is an action the cluster owner runs).

Push B is one push. Between B2 and B15 the database classes other than `memql` are
expected red in the worktree; B15 turns them green and nothing is pushed before the
matrix passes.

## What every Push B task relies on

### Words

- **Judged person.** The actor on the context is a person, and their role is unscoped
  at admin rank or above. Decided by `(*MemQLEngine).humanContentOperator(ctx)`
  (Task B1) and by nothing else:
  1. `actorIsAPerson(ac)` is false (no actor, blank id, `Synthetic`, anonymous,
     connector): not judged.
  2. `auth.ActsForNoPerson(ctx, ac.UserId)` or `auth.ServerMadeClusterOwner(ctx, ac.UserId)`:
     not judged. The first is every id under `system:` and `cluster:`
     (`component/auth/person_id.go:31`), which covers the operator credential
     (`cluster:operator`) on a stream, at fan-out and after a mesh hop, and the
     server's own owner-role actors that carry no `Synthetic` flag
     (`system:edge-publish`, `system:sitePreview`, `system:customDomain`,
     `system:accountFrontDoor`, `system:identity-svc`, `system:rbac:grants`,
     `system:sitePreviewGuard`). The second is the local development shim
     (`component/auth/person_session.go:58`).
  3. `ac.Unranked || ac.RoleStandIn || auth.BadgeCredential(ctx)`: the role on the
     context is not the person's own, so the STORED role decides
     (`storedUserRole`, `organization_ownership.go:364`). A read that failed answers
     judged. No such person, an inactive person or an unknown role answers not judged.
  4. Otherwise `auth.IsClusterOperator(ac.Role)`: a person's own session carries the
     role read from their user row when the stream opened.
- **The allowed set** of a judged person: the primary account `self`, every client
  account in `clientAccountRoles(ctx, userID)`, and the account
  `auth.UnattendedAccountFromContext(ctx)` names when the context carries a mark that
  holds for its actor (Task B1).
  `approvedOperatorAccounts(ctx)` answers it as sorted bare ids. One exception: when
  step 3 judged the person because their role could not be read, the set is the
  unattended account alone. Nobody knows that they are primary staff, so `self` is not
  theirs either, which is what `main` answers them today (`unresolved-borrowed`).
- **Boundary kind.** `accountContentConcept(concept)`: the concept records an account
  (`belongsToDeclFor(concept).AccountScoped()`), is not `v1:accounts:account`, is not
  `v1:rbac:role`, is not under `v1:calendar:`, and does not declare the public tier.
  About 150 kinds. Counted in the `concepts.memql` files of `dsl/`, `packs/` and
  `deploy/fleet/dsl` on this branch (generated connector files not counted): 72 owned
  with no `account=`, 38 owned with `account="accountId"`, 5 owned with
  `account="accountIds"` (library artifact, work goal, three compose kinds), 18
  cluster-owner tier, 19 with no `@rowAuthz` at all.
- **Organization kind, built kind, record kind** (Push A,
  `component/memql/account_built_kinds.go`). An organization kind is
  `organizationKind(concept)`: the owned tier, a named owner field, and
  `account="accountId"` or `organizationOwnedConcept`; never an owner-held kind, an
  access code or its session, or an authority record. Twenty-three kinds on this branch.
  Fifteen of them are BUILT kinds, the things people build, `builtKind(concept)`: site,
  package, pipeline, channel, campaign, campaignSeries, journey, emailRule,
  newsletterBinding, senderIdentity, audience, template, emailLayout, brandKit,
  testSettings. The rest are RECORD kinds, the records of what happened: delivery,
  engagementEvent, consentEvent, journeyEnrollment, newsletterSignup, recipient,
  packageDeployment, pipeline run, and any organization kind a pack adds. The only use
  of the difference is the placement (Task B11), which places a primary person who
  owns something built. NOTHING changes the owner of either.
- **Own-row kind.** A kind on the owned tier whose owner is a named field other than
  `id` and that is NOT an organization kind: the private kinds, and the kinds shared by
  a list field (`account="accountIds"`). `ownRowField(concept)` (Task B1) answers the
  owner field and is the one test of it. No organization kind is an own-row kind, built
  or record, although its owner never changes. By the rule's letter
  `ownRowField` also answers for group, membership and access-code rows, whose owner
  field is empty or stamped at birth; nothing is gained or lost there.

### Rules the controller set

These are decided. A task that finds one of them inconvenient stops and reports.

- **Nothing changes owner.** On `main` an organization's rows never change owner: the
  engine puts the stored owner back on every write to an organization-owned row that
  records an account (`organizationRestore`, `executor_mutation.go`), and paid call
  keys, a package's source credential, a pipeline's machines and owner-keyed reads, an
  email rule's arming and package sync all rest on it. This work keeps that true. So a
  built row can name, as its owner, a primary person the account removed or one nobody
  has placed, and that is a normal state. Push B relies on NO statement of the form
  "nobody outside the account owns anything in it".
- **A person's own row is never hidden from them.** On an own-row kind, the row whose
  owner field names the caller passes the boundary whatever account it records, for
  reads and for edits in place. The same test (`ownRowField`) is used by the predicate
  and by the write rules. It does not let anybody FILE a new row under a client account
  they are not in. And it does not reach an organization kind, built or record: a
  primary person who is not in a client account reads, in their own session, neither
  the site they built there nor the deliveries and runs they once made, although those
  rows still name them.
- **The row's own work is marked; a person's wish is not.** Wherever the server acts
  for a row of an account under that row's owner's borrowed authority, the borrow is
  marked as unattended work for the row's account
  (`auth.ContextWithUnattendedAccount`), built kinds and record kinds alike, so nothing
  the server does for a client stops because of who a row names. A context so marked
  gives a judged person their allowed set PLUS that account, never that account alone.
  Work that exists because one person asked for it for themselves (a single send made
  by hand, their own automation, agent, goal or preview) is not marked and is judged as
  that person. Task B9 has the table and says where the line falls in each component.
- **One borrow per component, and a gate that counts.** A component marks in ONE
  unexported function that borrows and marks in one call, in one file, and that file is
  the component's entry on the gate's list (`unattended_callers_test.go`), with the
  function's name, the number of its call sites and the reason. A new caller trips the
  gate. Every mark is a decision made for the owner and reported to him: each task that
  adds one says so in one sentence of its commit message.
- **The mark belongs to one borrow.** It is set on a context that already carries the
  borrowed person, and it holds only while that person is the actor: a context whose
  actor has become somebody else answers as if it were not marked (Task B1). So the
  borrow comes first and the mark wraps it, and a borrow made inside marked work (a pack
  acting as another person inside a shopper's form) needs a mark of its own.
- **The account a mark names is the server's own word.** It is read off a row in the
  same call or carried inside a link this server signed, never taken from the request.
  Where the code holds only an id, the engine reads the account itself, one row
  (`RecordedAccountOfRow`, Task B7); Task B9 names the four places and what each costs.
- **An authored automation is not handed a client's row its owner may not read.** An
  event fires a judged owner's automation only for a row that passes the boundary for
  that owner, or that is recorded under the account the automation belongs to. A row
  with no account fires as today, and nobody the boundary does not judge is affected
  (Task B7).
- **A share does not cross the boundary.** A file recorded under a client account is not
  shared with a primary person who is not in that account: a direct share is refused
  before anything is written, and a group share leaves that member out (Task B10).
- **What only a row's owner can do stays the owner's.** Arming an email rule, a
  pipeline's owner-keyed lists, a package's source, a calls deployable's paid keys:
  none is widened here, although the owner may be outside the account. Each is a stated
  limit (Task B9) and a question for the owner (Task B16): how ownership of a built
  thing should move, kind by kind.
- **The boundary is on from the deploy, and the placement is an action.** There is no
  switch. Nothing starts the placement: the cluster owner previews it and runs it from
  Accounts, once (Task B11). Until then a primary person who was never admitted reads
  only the primary account and the client accounts they own.
- **A client group's grants bind a primary person only in decisions about that
  account** (Push A as fixed): in a decision about the cluster or another account they
  take no part, allow and deny alike; in a decision about the account itself they bind
  every member, primary staff included, as on `main` (a deny on a client's group keeps
  them out of that organization's data). Being placed in a client's group changes
  nothing about what a primary person may do anywhere else.
- **Inside a client account only the ROLE binds a primary person.** The account's app
  list and the person's app assignment do not: for an `app:` resource the answer is what
  their cluster role and grants give today, except that a Viewer holds no verb but
  `read`. `data` and `group` are decided by the role the account gave, as for a client's
  own member at that role. A primary person NOT in the account is barred from every
  decision about it. Whether a client's app distribution should also limit primary
  staff is the owner's to decide later; this step states it as a limit and pins it with
  a test (Task B4).
- **A transfer of a leaver's rows finishes.** `transferRowOwnership` skips a row the
  boundary would refuse the caller, lists it, says so in its audit entry, and moves the
  rest (Task B8). It never stops half way because of the boundary.
- **Internal origin does not lift the boundary for a judged person.** The stamp says
  trusted Go wrote; the actor is still that person.

### Facts about the code

- `organizationOperator(ctx)` (`organization_ownership.go:26`) reads the role ON THE
  CONTEXT. It is true for a person's own operator session, for the operator
  credential, and for every server actor that carries the owner role. It is false for
  borrowed authority, whose role is `writer`. It has fifteen call sites, listed below.
- `resolveAccountScope` (`rowauthz_account.go:343`) answers `everyAccount` for an
  operator role and reads the stored role for `Unranked && !Synthetic`.
- `enforceRowAuthzOnPlan` (`rowauthz_enforce.go:246`) returns before injecting anything
  when the concept declares no tier. `guardRowAuthzWrite`
  (`rowauthz_write_guard.go:194`) returns before judging anything for an undeclared
  concept, for internal origin and for the cluster owner. Nineteen boundary kinds
  declare no tier, so the boundary cannot ride on the tier's own early returns.
- A symbolic account node is lowered in one place for every read,
  `evaluateExpressionSetWithContext` (`executor.go:366`), and once more in
  `library_directory_rows.go:58`. The lowered node `accountScopeMatch` compiles to SQL
  in `executor_filter.go:230` and is evaluated in Go by `accountScopeMatchesNode`
  (`rowauthz_account.go:756`). The two are one question asked twice and must agree.
- There is ONE result cache and one key, `planCacheSignature` (`engine.go:1404`, used
  at `engine.go:1253`, after the account memo is installed at `engine.go:1167`). There
  is no cache of parsed plans. `canonicalExpression` renders a symbolic account node as
  the empty string, so a caller's answer reaches the key only through the fingerprint
  terms.
- A stream caches its access context and one `SubscriptionRankContext` for its life
  (`component/grpc/server.go:1323`). `AdmitSubscriptionRow`
  (`rowauthz_subscription.go:153`) swaps in a fresh account memo per event only for
  `HasOrganizationBoundary` kinds.
- A request's account memo holds ONE resolved scope (`accountScopeFromContext`,
  `rowauthz_account.go:317`, `memo.once`), `Execute` installs it at its top
  (`engine.go:796`), and a builtin's handler runs on that context: every engine call it
  makes shares the memo. So a nested call under another actor inherits the scope the
  request resolved first (`organization_capabilities.go:71` says so and works round it
  with a fresh memo), and a mark added inside a request would meet a scope resolved
  before it existed. Task B2 memoises the scope per mark; nothing else about it changes.
- `ResolveAccessGrant` (`my_access_grant.go:66`) reports `resolveAccountScope`'s answer
  on the wire as `every_account` (field 10, `component/grpc/memql.proto:2256`). MemQL OS
  reads `everyAccount` in ten places, six of them as "is primary staff".
- `clientAccountRoles` counts ACTIVE accounts only (`client_accounts.go`, the account
  loop). Nobody is in an archived client account.
- The unattended mark is carried today by two entry points only, a shopper's form and
  an access-code call (`component/server/shopper_handler.go:247`,
  `access_handler.go:879`), held to that list by
  `TestOnlyTheServersOwnEntryPointsMarkUnattendedWork` (`unattended_callers_test.go`).
  Both mark AFTER the site has been read as its owner, which the three surfaces in
  `app/` do with no mark (`transport_shopper_surface.go:73`, `transport_access_surface.go:120`,
  `transport_calls_surface.go:113`). An organization kind has no owner arm, so for a
  site whose owner is outside its account that first read comes back empty and the
  handler's mark is never reached (Task B9, row 22).
- Who is borrowed, by component (the full table is in Task B9). A pipeline's run names
  the pipeline's owner (`component/pipelinerun/open.go:347`, the one place a run's owner
  is set), and every write of a pipeline or a run borrows that person. A package's
  automatic deploy and a deployment's opening record borrow the PACKAGE's owner. A
  campaign's send job records the CAMPAIGN's owner, whoever pressed Send
  (`component/campaigns/capabilities.go:283`), and the drain borrows that person;
  journeys, series and a newsletter's welcome borrow the built row's owner; the routes
  reached from an email borrow the owner signed into the link or recorded on the job.
  An email rule's automation runs as the person who turned the rule on, who is its
  owner: only a rule's owner may arm it (`component/emailrules/activate.go:155`). The
  storefront, access-code and calls surfaces borrow the SITE's owner. With nothing
  changing owner, each of these people may be outside the account.
- `accountHierarchyDecision` returns the cluster role's answer for an operator before it
  loads anything (`account_access_policy.go:40`). For everybody else it loads the whole
  account state through `accountAccessFor`, and `loadAccountAccess`
  (`account_access.go:31`) reads every user, group, membership and invitation row and
  every grant, once per account. A client account with no `allowedApps` has an empty app
  list (`ceiling`, `account_access.go:294`), which binds a client's own people.
- With account recording off (every test), an `accountId` named in a write to an
  engine-managed kind is dropped (`account_stamp.go`, "BEFORE THE SWITCH"). A fixture
  that needs a row of such a kind under an account plants it with
  `seedAuthorityFixture`, which inserts directly.

### Fixtures every Push B test may use

Existing: `hierarchyFixture`, `hierarchyCall`, `hierarchyTestEngine`
(`account_access_db_test.go`); `accessChange`, `inAccountOf`, `membershipRow`,
`approvalFixture` (`client_accounts_db_test.go`); `rankActorCtx`, `seedPrincipal`,
`seedAuthorityFixture`, `seedAccountOwnedBy` (`rowauthz_rank_db_test.go`); `seedGroup`,
`seedMembership`, `seedSiteFor`, `sitesVisibleTo`, `groupSeedCtx`
(`rowauthz_account_db_test.go`); `livenessEngines` (`liveness_storage_db_test.go:22`,
answers `(eng, other *MemQLEngine, db, otherDB *bun.DB, ctx)`).

Added by Task B1, in `component/memql/client_boundary_db_test.go`:

```go
// An active membership of acct-<account> for user at role, approved by the account's
// stored owner (clientApprovedBy), written with seedAuthorityFixture. Needs no session.
func placeStaff(t *testing.T, e *MemQLEngine, account, user string, role auth.AccountRole)
// One row of concept, written with seedAuthorityFixture: ownerField names owner,
// accountId names account ("" writes no key), extra is merged last.
func seedRowIn(t *testing.T, e *MemQLEngine, concept, id, ownerField, owner, account string, extra map[string]any)
// The bare ids a bound or raw read returns to the caller.
func idsVisibleTo(t *testing.T, e *MemQLEngine, ctx context.Context, call string) map[string]bool
```

**The cast**, in every `component/memql` test of Push B unless the test says otherwise.
`hierarchyFixture(t)` leaves: the cluster owner `primary-owner`; a client's own people
`client-owner`, `developer-a`, `developer-b`, `member` and `stranger`, all with the
cluster role `viewer`; the client account `client`, owned by `client-owner` after a
transfer, so that `primary-owner` holds the previous owner's Developer membership of
`acct-client`; and the client account `other`, owned by `primary-owner`. Each test adds
what it names from these, and nothing else:

- `dev` and `dev2`: `seedPrincipal(RoleDeveloper)`, primary staff, in no account;
- `adm`: `seedPrincipal(RoleAdmin)`, primary staff, in no account;
- `own2`: a second owner-role person, in no account;
- `third` (and `fourth` where named): a client account owned by `client-owner`
  (`seedAccountOwnedBy`) that nobody from the primary side is in;
- `self`: the primary account's row, `seedAccountOwnedBy(..., "self", "Primary")`.

Tests in other packages build their own cast and say so in their task: a `dev` with a
`developer` user row in no account, and a client account made with
`dbtest.SeedClientAccount` (Task B1), whose owner is a `viewer` row. "Placed" always
means an active membership of the account's own group (`acct-<id>`) approved by its
owner.

## The fifteen call sites of `organizationOperator(ctx)`

What each answers for a judged person after Push B. "Unchanged" means the function
still answers true and the line is not edited.

| # | Site | After Push B, for a judged person | Why | Task |
|---|------|-----------------------------------|-----|------|
| 1 | `call_account.go:95` | Unchanged: the call acts in the primary account | A primary person's new rows default to `self` | - |
| 2 | `rowauthz_enforce.go:463` | Unchanged: a denied global data read still denies every organization row | It only ever takes away | - |
| 3 | `rowauthz_enforce.go:474` | Split. Account rows: unchanged, the operator skips the member arm. Organization-owned rows: a judged person takes the member arm (app allowed in that account, account in scope) | Account rows are administration (decision 6); a client's sites and campaigns are its data | B2 |
| 4 | `account_stamp.go:402` | Replaced by `MayAccessAccountContent`: `self` or an account they are in | No create in, no move into, a client account they are not in | B3 |
| 5 | `organization_action_capabilities.go:185` | Unchanged: the default organization is `self` | A default, not an admission | - |
| 6 | `organization_ownership.go:79` | Unchanged: an operator passes this gate for account, group and membership writes | The account row stays theirs to write; group and membership rows are refused at the store unless account access management wrote them, and are boundary kinds | - |
| 7 | `organization_ownership.go:104` | Unchanged: the default organization is `self` | As 5 | - |
| 8 | `organization_ownership.go:109` | Must be in the account (`MayAccessAccountContent`), else `organization_forbidden: you are not a member of the selected organization` | The write half of the boundary for organization-owned kinds | B3 |
| 9 | `organization_ownership.go:112` | Unchanged: the app check stays skipped for an operator's session. A borrowed primary person reaches the check as today, and the decision behind it no longer applies the app list to them (B4) | Only the role binds a primary person in a client account; they must still be in it (site 8) | - |
| 10 | `organization_ownership.go:258` | A client account they are not in answers not held and barred, before the capability is resolved | Every `OrganizationCapable` caller (campaigns, packages, statistics, action guards) gets the boundary from one place | B3 |
| 11 | `organization_ownership.go:340` | Only `""` and `self` take the global answer; a client account takes the per-account one | The SQL half and the row gate both ask this function | B2 |
| 12 | `organization_ownership.go:481` | Takes the per-account fingerprint path, not `operator/read/<bool>` | A person added or removed must not be served the old cached answer | B2 |
| 13 | `platform_site_binding_guard.go:182` | Unchanged: the default organization is `self` | As 5 | - |
| 14 | `rowauthz_account.go:677` | Unchanged | Account rows (the `RankExempt` arm) | - |
| 15 | `rowauthz_account.go:680` | Account rows (`RowID`): unchanged constant. Organization-owned kinds: no constant; the member path below lowers their scope | A page of a client's sites must be cut in SQL, not after it | B2 |

## The held branch, hunk by hunk

`git diff 0a937e5d6 hold/client-approval-boundary -- <path>` shows each. "Lifted" means
copied as it stands; "replaced" means the call site or the name is kept and the body is
this plan's; "left" means it does not come.

- `component/memql/account_content.go` becomes `component/memql/client_boundary.go`.
  Lifted: `contentEngine`, `contentOwnerMatch`, `contentAccountMatch`,
  `scopedContentPredicate` and `contentRowAllowed` (both lose their `verb` argument,
  because the predicate no longer depends on it). Replaced: `accountContentConcept`
  (gains the calendar exclusion), `contentIdentityRole` (keeps a failed read apart from
  "no such person"), `humanContentOperator`, `MayAccessAccountContent`,
  `approvedOperatorAccounts`, `contentPredicate`, `validateContentPlacement`. Left:
  `primaryContentPredicate`, `contentApp`, every calendar branch.
- `component/auth/access_context.go`, `identity_resolver.go`, `forward_authority.go`.
  Lifted: the unexported `badgeCredential` field, its three setters and
  `BadgeCredential(ctx)`. Left: the hunk in `ContextWithUserActor` that cancels a badge
  session borrowing another person.
- `rowauthz_account.go`. Lifted: the `ContentConcept` field and the two lines in
  `accountScopeComparison` that route it to `scopedContentPredicate`. Replaced: the
  `resolveAccountScope` hunk (decisions 1 and 3). Left: the `accountAdmitsRow` signature
  change (calendar), and the `RowID` arm in `accountScopeComparisonBase`, which narrows
  a judged person's read of ACCOUNT rows to accounts in their scope. Decision 6 keeps
  the account row readable and writable for staff outside, so it does not come
  (confirmed by the controller).
- `rowauthz_enforce.go`. Lifted: the AND in `enforceRowAuthzOnPlan` and the early
  `contentRowAllowed` in `rowAuthzAdmitsMode`. Left: the two signature changes
  (calendar) and the account-row denial before `accountsStaff`.
- `rowauthz_write_guard.go`. Lifted: the prior-row check at the top of
  `guardRowAuthzWrite`. Left: the account-row check above it.
- `rowauthz_subscription.go`. Replaced: the one-line widening becomes the timed memo of
  Task B6.
- `executor_mutation.go`. Lifted: the `validateContentPlacement` call after the stamp.
  Left: the calendar fence and `validateAccountCalendarEvent`.
- `account_stamp.go`. Lifted: `callerMayWriteAccount` becomes one call to
  `MayAccessAccountContent`.
- `organization_ownership.go`. Lifted: the early barred return in
  `organizationDecision`; the `organizationReadAllows` condition; the
  `organizationAuthorizationFingerprint` condition and its `accountAccessFingerprint`
  fact. Replaced: the two conditions in `validateOrganizationOwnership` (they test the
  judged person, not the kind). Left: the calendar entries, the `accountsStaff` comment
  rewrite, the `RoleStandIn` arm in `organizationCapabilityDecision`, the three added
  fingerprint resources.
- `account_access_policy.go`. Lifted: the typed memo key `accountAccessStateKey`; the
  role fact in `accountAccessFingerprint` (with `inAccount`). Replaced: the operator
  branch of `accountHierarchyDecision`. The held branch reset every role-sourced
  decision and applied the account's app list to primary staff; the controller ruled
  that only the role binds them, so only "not in the account is barred" and "a Viewer
  holds no verb but read" come (Task B4). Left: the badge ceiling block and the badge arm
  of `resolveDeveloperPeers`.
- `account_access.go`. Replaced: `role()`, `manager()`, `placesNewMembers`, the gate in
  `accountAccessOperation`, the reduced roster. Left: `clientApprovedStaffRole`,
  `legacyHandoff`, the transfer changes, `departingStaff`, the self-grant rules on
  `apps` and `groupApps`, the badge and role-test refusals, every `initialOwnerUserId`
  line, `CanRedeemInvitationGroups`.
- `account_authority_store.go`. Lifted: the `joinOnDomain` hunk (Task B4) and the
  invitation redeem hunk (Task B12), each narrowed to a judged actor or issuer. Left:
  the badge block, the appointment hunks, the widened `accountAuthorityConcept`.
- `account_access_grants.go`. Replaced by a check in the grant builtin (Task B13). The
  store hook does not come: it also refuses every grant write that is not internal
  origin, which nobody decided (the one item still open, at the end).
- `account_bulk_access.go`, `account_move.go`, `integrations/accounts/*`. Lifted: the
  `accountAccess` hook on `Integration`, `allowed`, `visibleExport`, the `permit`
  parameter of the move, and every `allowed(...)` call site. Replaced:
  `AccountBulkAccess` (decision 7). Left: `MayPlaceUnassignedRow`, `mayPlace`,
  `mayInspectConflict`, `PrimaryAccountVersionReadable`, `visiblePrimaryInventory`,
  `primaryArchiveReadable`, the rewritten page loop of `handleRows`, the notice
  recipients.
- `my_access_grant.go`. Lifted: the scope filter in `accessGrantGroups`, for a judged
  person only.
- `engine.go`. Replaced: `mayExpand` becomes the `boundary:` term of Task B2. Left: the
  `clientCreationContext` hunk.
- `authoring_rearm.go`. Lifted: `Synthetic` and `Unranked` on `rearmClusterOwnerContext`.
- `fleet_share_directory.go`. Lifted: the group filter (Task B13).
- `graph_bundle_builder.go`. Left, with a test in Task B2 that says whether it is needed.
- `component/edge/publish.go`, `platform_site_preview_guard.go`,
  `integrations/rbac/grants.go` (`systemReadContext`): the `Synthetic` flags are left.
  Those actors are not judged because their ids are under `system:`.
- `component/database/dbtest/client_account.go`. Lifted without `initialOwnerUserId`,
  a field no concept on `main` declares.
- Everything under `v1:calendar:`, `client_account_creation.go`,
  `client_account_directory.go`, `integrations/accounts/consent.go` beyond `allowed`
  and the refusal, `result_cache_policy.go`, `dsl/accounts/*`: left.

---

## Task B1: The boundary's own file

Adds every function the boundary is made of and calls none of them from the engine.
After this task nobody's access has changed and every existing test passes.

**Files:**
- Create: `component/memql/client_boundary.go`
- Create: `component/database/dbtest/client_account.go`
- Modify: `component/auth/access_context.go` (`badgeCredential`, `BadgeCredential`), `component/auth/identity_resolver.go` (`LoadFromClaims`, `FallbackFromClaims`), `component/auth/forward_authority.go` (`VerifyForwardedAuthority`)
- Modify: `component/auth/unattended.go` (`ContextWithUnattendedAccount`, `UnattendedAccountFromContext`, new `UnattendedMarkFromContext`, the doc comment)
- Modify: `component/memql/rowauthz_account.go` (`AccountScopeExpression.ContentConcept`, `accountScopeComparison`, `treeHasAccountScope`, new `treeHasClientBoundary`, `accountScopeMatchesNode`)
- Modify: `component/memql/executor_filter.go` (the `allowUntied` arm of `*accountScopeMatch`)
- Modify: `component/memql/client_accounts.go` (`resolveClientAccountRoles`)
- Modify: `component/memql/account_access_policy.go` (`accountAccessFor`: the memo key; new `accountDirectory`, `loadAccountDirectory`, `accountAccessFromDirectory`)
- Test: `component/memql/client_boundary_test.go`, `component/memql/client_boundary_db_test.go`, `component/memql/account_directory_db_test.go`, `component/auth/badge_credential_test.go` (create); `component/auth/unattended_test.go` (two tests added)

**Interfaces:**
- Consumes: `clientAccountRoles`, `membershipPlaces`, `organizationKind` (Task A3), `auth.UnattendedAccountFromContext`, `storedUserRole`, `actorIsAPerson`, `fingerprintAccountSet`, `addAccountSpellings`, `authorityRows`, `authorityRow`.
- Produces:

```go
// component/auth
func BadgeCredential(ctx context.Context) bool
// Unchanged in signature. It now answers false when the context's actor is no longer
// the person the mark was set for.
func UnattendedAccountFromContext(ctx context.Context) (string, bool)
// The account and the bare id of the person the mark was set for, under the same test.
// For a memo key that must tell two marked borrows apart.
func UnattendedMarkFromContext(ctx context.Context) (account, actor string, ok bool)

// component/memql/account_access_policy.go
// What loadAccountAccess reads that is the same for every account: the newest version
// of every user, group, membership and invitation row, and every grant.
type accountDirectory struct {
	users, groups, members, invitations map[string]memorynodes.MemoryNode
	grants                              []memorynodes.MemoryNode
}
func loadAccountDirectory(ctx context.Context, db bun.IDB) (*accountDirectory, error)
// One account's state over a shared directory: it reads the account row and nothing else.
func accountAccessFromDirectory(ctx context.Context, db bun.IDB, dir *accountDirectory, accountID string) (*accountAccessState, error)

// component/memql/client_boundary.go
func accountContentConcept(concept string) bool
// The owner field of an own-row kind, and whether the kind is one ("Words").
func ownRowField(concept string) (field string, ok bool)
func contentEngine(ctx context.Context) *MemQLEngine
// The stored role, memoised for the request. err is a read that failed; found is
// false for no row, an inactive person or a role the cluster does not know.
func (e *MemQLEngine) contentIdentityRole(ctx context.Context, userID string) (role auth.Role, found bool, err error)
// The judged test of "Words". Safe on a nil engine.
func (e *MemQLEngine) humanContentOperator(ctx context.Context) bool
// Sorted bare ids: "self", the client accounts the person is in, the unattended account.
func (e *MemQLEngine) approvedOperatorAccounts(ctx context.Context) []string
func (e *MemQLEngine) MayAccessAccountContent(ctx context.Context, account string) bool
func (e *MemQLEngine) contentPredicate(ctx context.Context, concept string) ExpressionNode
func (e *MemQLEngine) scopedContentPredicate(ctx context.Context, concept string) ExpressionNode
func contentRowAllowed(ctx context.Context, concept, id string, payload []byte) bool
// "" for a caller the boundary does not judge; else a digest of the actor, each
// allowed account and the role held in it.
func (e *MemQLEngine) clientBoundaryFingerprint(ctx context.Context) string
func treeHasClientBoundary(expr ExpressionNode) bool

// Exported, for integrations and component/identity.
func (e *MemQLEngine) InClientAccount(ctx context.Context, userID, accountID string) auth.AccountRole
func (e *MemQLEngine) ClientAccountsOf(ctx context.Context, userID string) map[string]auth.AccountRole
func (e *MemQLEngine) MayManageClientAccount(ctx context.Context, accountID string) bool
func (e *MemQLEngine) MayManageClientPerson(ctx context.Context, targetUserID string) (bool, error)

// component/database/dbtest
func SeedClientAccount(t testing.TB, db *sql.DB, accountID, name, ownerID string, apps ...string)
```

**Rules.**

- **The mark belongs to one borrow** (ruled). `ContextWithUnattendedAccount` stores,
  beside the bare account, the bare id of the actor the context carries at that moment
  (`AccessFromContext`; blank when it carries none). `UnattendedAccountFromContext`
  answers false when the context's current actor, compared bare (`v1:identity:user:`
  stripped), is not that id. The test is made where the mark is READ, so every way of
  changing the actor is covered (`ContextWithUserActor`, `ContextWithSystemActor`,
  `ContextWithAccess`, `automations.AuthorContext`, `ContextForPerson`) and none of them
  is edited; a second borrow of the SAME person keeps the mark. The two callers on
  `main` mark after they borrow (`shopper_handler.go:247`, `access_handler.go:879`), so
  nothing they do changes. The function's doc comment gains the rule in one line: mark
  the context that already carries the borrowed person. Without this, a mark set for a
  site's owner would also widen any other person a pack borrows inside that request.
- `humanContentOperator`: exactly the four steps of "Words". The answer is memoised in
  `accountScopeMemo.access` under a key of its own type that holds the
  `*auth.AccessContext` pointer, so a nested call under borrowed authority is judged for
  itself. Without a memo it is computed each time.
- `contentIdentityRole` calls `e.storedUserRole`. On a nil engine or no database it
  answers the error, which step 3 reads as judged.
- `approvedOperatorAccounts` asks `contentIdentityRole` again for an actor of step 3
  (the answer is memoised) and leaves out `self` and every client account when it
  answers an error.
- `MayAccessAccountContent(ctx, account)`: blank account or no actor, false. Judged:
  the account is in `approvedOperatorAccounts`. Not judged and
  `organizationOperator(ctx)`: true. Anybody else: `e.accountScopeFor(ctx).admits(account)`.
  The last two are `callerMayWriteAccount` as it is on `main`, so nobody the boundary
  does not judge gets a different answer.
- `contentPredicate(ctx, concept)`, the one expression the SQL filter and the row gate
  share. Not a boundary kind, or not judged: `&constantBoolExpression{value: true}`.
  Otherwise, with `A` the allowed set in both spellings of each id (`<bare>` and
  `v1:accounts:account:<bare>`, sorted):

  ```
  inA(f)      = &accountScopeMatch{field: f, accounts: A}
  noneOrA(f)  = &accountScopeMatch{field: f, accounts: A, allowUntied: true}
  none(f)     = &accountScopeMatch{field: f, allowUntied: true}            // no accounts
  own         = contentOwnerMatch(ownerField, userID)                      // own-row kinds only

  base        = noneOrA("accountId")
  account= names a field F other than "accountId":
              base = inA("accountId") OR ( none("accountId") AND noneOrA(F) )
  ownRowField(concept) answers a field:
              base = base OR own
  ```

  Nothing else is in it: no rule about a row with no account, none about the primary
  account, none about apps or verbs.
- `ownRowField(concept)`: the kind declares the owned tier, its owner field is not empty
  and is not `id`, and `organizationKind(concept)` is false. It answers the owner field.
  It is the one definition of "a person's own row" for the predicate here and for the
  write rules of Task B3.
- **No organization kind gets an owner arm, built or record.** The test is
  `organizationKind`, NOT `builtKind`. A site, a campaign, a delivery and a pipeline
  run are the account's rows whoever they name, and nothing changes that name: a
  primary person who is not in the account does not read the ones that name them, and
  does not write them, in their own session. The server's work for those rows goes on
  under a mark (Task B9), which is a different question.
- **Both spellings of an id are one person and one group** (from the review of Push A).
  A membership stored with a canonical `userId` or `groupId` and one stored bare must
  not make `inAccount` and `clientAccountRoles` disagree. Both compare ids bare on both
  sides, and where two rows of one person in one group differ only in the spelling of an
  id, the newer one is the place, as it is for one spelling. `resolveClientAccountRoles`
  and `(*accountAccessState).inAccount` go through one helper for this, so they cannot
  drift.
- `contentOwnerMatch(field, user)` is `&accountScopeMatch{field: field, accounts: [bare, "v1:identity:user:"+bare]}`.
  No account-recorded kind is self-owned today, and `ownRowField` answers none.
- **An empty list is no account.** `allowUntied` today admits an absent key, JSON null
  and `""`. It must also admit `[]`, or a goal shared with nobody would be hidden from a
  judged reader by its `accountIds`. Add `OR <expr> = '[]'::jsonb` to the SQL arm
  (`executor_filter.go`, the `node.allowUntied` branch) and the matching
  `len(list) == 0` case for `[]any` and `[]string` in `accountScopeMatchesNode`. The
  organization node passes `allowUntied` over the string field `accountId`, which is
  never a list, so its answers do not move.
- `scopedContentPredicate` memoises `contentPredicate` per request under
  `{actor pointer, concept, the unattended account}` (the account
  `auth.UnattendedAccountFromContext` answers, so a mark that no longer holds is no
  mark) and computes it without a memo. The mark is part of the key because a marked
  and an unmarked context can carry one `AccessContext` (the mark is a context key, not
  a field of it), and a nested call shares the request's memo. `contentRowAllowed`
  answers true for a kind that is not a boundary kind, the constant's value for a
  constant, and otherwise `nodeMatchesExpression` over the row; an error is false.
- `treeHasAccountScope` answers false for a node whose `ContentConcept` is set, and
  `treeHasClientBoundary` answers true for exactly those nodes (same walk, including
  `*NotExpression`). The split is what keeps the two heavy terms of the cache key
  (`accountAccessFingerprint`, `organizationAuthorizationFingerprint`) off every read of
  the kinds that carry no account node today, by everybody, client members included.
- `clientBoundaryFingerprint`: `""` when not judged. Otherwise
  `fingerprintAccountSet(userID, set)` over the entries `self`, `<account>=<role>` for
  each client account, and `unattended=<account>` when marked.
- `InClientAccount` and `ClientAccountsOf` are `clientAccountRoles` exported (the map is
  a copy; `self` and `""` answer `""`). `MayManageClientAccount(ctx, account)`: true
  when the caller is not judged or the account is `""` or `self`; else their role there
  is Admin or above. `MayManageClientPerson(ctx, target)`: true when the caller is not
  judged; true when the target's stored role is `auth.IsClusterOperator`; true when the
  target is in no client account; else the caller must be in EVERY client account the
  target is in, at Admin or above and strictly above the target's role there. A failed
  read answers `false` with the error.
- **`resolveClientAccountRoles` reads less** (A1's deferred review note). The
  membership read gains `Where("payload->>'userId' IN (?)", bun.In([]string{bare, "v1:identity:user:"+bare}))`.
  This is safe before the newest-version collapse because the store refuses a change of
  `userId` on an existing membership (`account_membership_immutable`,
  `account_authority_store.go`). The group read gains `Where("id IN (?)", ...)` over both
  spellings of the placed group ids. The account read stays whole: it is one row per
  account. Group ids and account ids are compared bare on both sides.
- `accountAccessFor` stores its entry under `accountAccessStateKey(account)`, a named
  string type, so an account id can never collide with another memo key.
- **The directory is read once per request.** Today `accountAccessFor` calls
  `loadAccountAccess` per account, and each call reads the same five concepts whole.
  A person in N accounts pays 5N whole-concept reads, and Task B2 makes primary staff
  such people. With a memo on the context, `accountAccessFor` now takes the request's
  one `accountDirectory` (loaded under a `sync.Once` held by the memo) and builds each
  account's state with `accountAccessFromDirectory`, which reads that account's row
  and refuses an account that is not active exactly as `loadAccountAccess` does. The
  states of one request share the directory's maps, so nothing on a read path may write
  to them. With no memo it calls `loadAccountAccess` as today. `loadAccountAccess`
  itself is NOT edited: the write path uses it inside its locked transaction, where the
  writer mutates the maps it loaded. On a stream the directory lives as long as the
  per-account entries do today (the stream memo, or its two-second child after B6).
- `dbtest.SeedClientAccount` writes, in one transaction and with a cleanup: the account
  row (`name`, `ownerUserId`, `status: "active"`, `domainStatus: "unverified"`,
  `allowedApps: apps`), its group `acct-<id>` (`kind: "account"`) and the owner's active
  membership (`origin: "added"`). It does not write the user row.

- [ ] **Step 1: Write the failing tests.**

```go
// component/auth/badge_credential_test.go
func TestABadgeCredentialIsMarkedByTheResolverAndTheForwardedAssertion(t *testing.T)
//   FallbackFromClaims with class "badge": BadgeCredential true on a context carrying it; class "user": false.
//   VerifyForwardedAuthority of a badge assertion: true. A hand-built AccessContext: false.

// component/auth/unattended_test.go (added; the three existing tests pass unedited)
func TestTheMarkHoldsOnlyForThePersonItWasSetFor(t *testing.T)
//   marked := ContextWithUnattendedAccount(ContextWithUserActor(ctx, "a"), "acme"): ("acme", true), and
//   UnattendedMarkFromContext answers ("acme", "a", true). ContextWithUserActor(marked, "a") and
//   ContextWithUserActor(marked, "v1:identity:user:a"): still true. ContextWithUserActor(marked, "b"),
//   ContextWithSystemActor(marked, "x") and ContextWithAccess(marked, &AccessContext{UserId: "b"}): false.
//   ContextWithUserActor(ContextWithUserActor(marked, "b"), "a"): true again, because the mark answers for
//   its own person and for nobody else.
func TestAMarkSetWithNoActorHoldsOnlyWhileThereIsNone(t *testing.T)
//   ContextWithUnattendedAccount(context.Background(), "acme"): true. After ContextWithUserActor(..., "a"): false.

// component/memql/client_boundary_test.go (no database)
func TestTheBoundaryKindsAreTheAccountRecordedKinds(t *testing.T)
//   after LoadUnifiedConcepts(nil). true: v1:platform:site, v1:library:file, v1:work:goal, v1:notes:note,
//   v1:commerce:quote, v1:identity:group, v1:identity:groupMembership, v1:agents:agent.
//   false: v1:accounts:account, v1:rbac:role, v1:rbac:grant, v1:identity:user, v1:cluster:node,
//   v1:skills:skill (public tier), v1:calendar:calendarEvent.
func TestTheOwnRowKindsAreTheOwnedKindsThatAreNotOrganizationKinds(t *testing.T)
//   ownRowField answers "ownerUserId" for v1:notes:note, v1:library:file, v1:work:run, v1:work:goal,
//   v1:library:artifact, v1:compose:recipe, v1:campaigns:singleSendReceipt; and nothing for the built kinds
//   v1:platform:site, v1:platform:package, v1:campaigns:campaign, v1:pipelines:pipeline, for the record kinds
//   v1:campaigns:delivery, v1:campaigns:recipient, v1:platform:packageDeployment, v1:pipelines:run (organization
//   kinds, built or record), for v1:commerce:quote (no owner tier) and v1:agents:agent (no tier). And for
//   every concept in the registry: ownRowField and organizationKind are never both true.
func TestWhoTheBoundaryJudges(t *testing.T)
//   table over contexts built by hand, engine nil unless said:
//   own session role owner / developer / admin -> judged; role writer, viewer, a role scoped to an account -> not;
//   auth.ContextWithSystemActor(ctx,"x") -> not; AccessContext{UserId:"system:edge-publish",Role:owner} -> not;
//   {UserId:"cluster:operator",Role:owner} -> not; {UserId:"local-dev",Role:owner} -> not;
//   anonymous and connector actors -> not; no actor -> not;
//   auth.ContextWithUserActor(ctx,"u") on a nil engine -> judged (the role cannot be read).
func TestTheLoweredBoundaryHasTheStatedShape(t *testing.T)
//   with a memo whose clientRoles entry for "u" is {"acme": developer} and an owner-role own session:
//   v1:commerce:quote lowers to one accountScopeMatch{field:"accountId", allowUntied:true} whose accounts are
//   exactly [acme, self, v1:accounts:account:acme, v1:accounts:account:self];
//   v1:notes:note lowers to OR(that, owner match on "ownerUserId" with [u, v1:identity:user:u]);
//   v1:work:goal lowers to OR(OR(inA(accountId), AND(none(accountId), noneOrA("accountIds"))), the owner match);
//   v1:campaigns:delivery and v1:pipelines:run (record kinds) lower to the quote's shape, with NO owner match,
//   and so does v1:platform:site (a built kind);
//   for a viewer every one of them lowers to const(true).
func TestTheBoundarySqlAndThePostFilterAgree(t *testing.T)
//   for each row payload in: no accountId; accountId null; ""; "acme"; "v1:accounts:account:acme"; "other";
//   accountIds [] with no accountId; accountIds ["other"] with no accountId; accountIds ["acme"]:
//   contentRowAllowed equals the verdict stated beside the row, for each of the three kinds above, once with the
//   row owned by somebody else and once owned by "u" (an own row of the note and of the goal always passes;
//   the quote has no owner arm). (The SQL half is held in the database test below.)
func TestAnUnattendedAccountJoinsTheAllowedSet(t *testing.T)
func TestAFailedRoleReadOpensNothing(t *testing.T)
//   auth.ContextWithUserActor(ctx,"u") on an engine with no database: approvedOperatorAccounts is empty, and
//   holds exactly the marked account under ContextWithUnattendedAccount; a row under "self" is not allowed.
func TestTheBoundaryFingerprintFollowsTheAccountsAndTheRoles(t *testing.T)
//   "" for a viewer; differs between {acme: viewer} and {acme: developer}; differs between two users with one set.

// component/memql/client_boundary_db_test.go (hierarchyFixture; dev = seedPrincipal(RoleDeveloper))
func TestTheBoundarySqlMatchesTheRowGate(t *testing.T)
//   seedRowIn nine v1:library:folder rows with the nine account shapes above; for primary-owner (in "client",
//   not in "other"): the ids selected by a query compiled from scopedContentPredicate
//   (e.tryCompileCombinedFilter, as library_directory_rows.go does) equal the ids contentRowAllowed admits.
func TestABorrowedPrimaryPersonIsJudgedByTheirStoredRole(t *testing.T)
//   auth.ContextWithUserActor(ctx, dev) on the engine: judged. The same for "member" (stored viewer): not judged.
//   A user id with no row: not judged.
func TestAPersonAddedIsInTheAllowedSetOnTheNextRequest(t *testing.T)
//   approvedOperatorAccounts(dev) == [self]; placeStaff(client, dev, developer); a fresh context answers [client self].
func TestManagingAClientsPerson(t *testing.T)
//   primary-owner (Developer of client) and "member" (viewer row): MayManageClientPerson true;
//   primary-owner and client-owner: false (not above the owner); dev (in nothing) and member: false;
//   client-owner as the caller (not judged): true; target dev (primary staff): true.
func TestTheResolverStillAgreesAfterItReadsLess(t *testing.T)
//   re-run of TestTheResolverAgreesWithTheAccountState's table, plus one membership stored with the canonical
//   userId and groupId and one stored bare: both are found.
func TestBothSpellingsOfAnIdAreOnePlace(t *testing.T)
//   for one person in acct-client: an approved Developer row stored bare, then a newer row for the same person
//   and group stored with canonical ids and status removed. inAccount and clientAccountRoles both answer ""
//   (the newer row decides). The other order (removed bare, then an approved canonical row): both answer
//   Developer. In neither case do the two functions disagree.
func TestSeedClientAccountPlacesItsOwner(t *testing.T)
//   dbtest.SeedClientAccount(t, db.DB, "acme-<suffix>", "Acme", dev, "app:deployables"): clientAccountRoles(dev)
//   has it as Owner, and an engine update of the account row (rename) succeeds, so no undeclared field was written.

// component/memql/account_directory_db_test.go (hierarchyFixture plus two more client accounts, "third" and "fourth")
func TestTheSharedDirectoryBuildsTheStateLoadAccountAccessBuilds(t *testing.T)
//   for each of "self", "client", "other": the state accountAccessFor answers (memo installed) and the state
//   loadAccountAccess answers agree on owner(), on role(), inAccount(), manager() and assignedApps() of every
//   seeded person, on ceiling(), and on roster() for the owner. An archived account is refused by both.
func TestAccountStatesOfOneRequestShareOneDirectoryRead(t *testing.T)
//   "member3" is a member of client, third and fourth; "member" of client only. Each reads `query sitesAll()`
//   once, with a bun.QueryHook on the engine's database (the pattern of latest_scan_plan_db_test.go:27)
//   counting statements whose text names v1:identity:user, v1:identity:group, v1:identity:groupMembership,
//   v1:identity:invitation or v1:rbac:grant. The two counts are equal. At d68c95e15 the first is larger.
func TestAReadPathNeverWritesTheSharedDirectory(t *testing.T)
//   after the two reads above, every map of the request's directory has the length and the row versions it was
//   loaded with (take the memo off the context the test built).
func TestWithoutAMemoAnAccountStateIsLoadedAsBefore(t *testing.T)
```

- [ ] **Step 2: Run them; they fail to compile.**
- [ ] **Step 3: Lift and write** as "The held branch, hunk by hunk" says for the files of this task.
- [ ] **Step 4: Run** `go test -count=1 ./component/auth/ ./component/database/dbtest/` and, with a database, `go test -count=1 -run 'Boundary|Judges|Judged|OwnRow|Unattended|RoleRead|Fingerprint|Managing|Resolver|Spellings|SeedClientAccount|AllowedSet|Directory|AccountState|InTheirAccount|Places|Approv|AccountGrant|AccountScope|AccountHierarchy|RowAuthz|Organization' ./component/memql/`. Expected: PASS, including every test that existed before.
- [ ] **Step 5: Run** `go build github.com/znasllc-io/memql/... && go vet ./component/memql/ ./component/auth/`. Expected: clean.
- [ ] **Step 6: Commit.**

## Task B2: Reads

The switch for reads: a judged person's scope, one AND-ed predicate in SQL and in the
row gate, and the cache key.

**Files:**
- Modify: `component/memql/rowauthz_account.go` (`resolveAccountScope`, `accountScopeComparisonBase`, `accountScopeMemo` and `accountScopeFromContext`: one scope per unattended account)
- Modify: `component/memql/rowauthz_enforce.go` (`enforceRowAuthzOnPlan`, `rowAuthzAdmitsMode`)
- Modify: `component/memql/organization_ownership.go` (`organizationReadAllows`, `organizationAuthorizationFingerprint`)
- Modify: `component/memql/account_access_policy.go` (`accountAccessFingerprint`)
- Modify: `component/memql/executor.go` (`evaluateExpressionSetWithContext`, :366), `component/memql/engine.go` (`planCacheSignature`), `component/memql/conformance_probe.go` (:109)
- Modify: `component/memql/authoring_rearm.go` (`rearmClusterOwnerContext`)
- Test: `component/memql/client_boundary_reads_db_test.go` (create); rewrite the tests listed below

**Interfaces:** consumes Task B1. Produces no new name.

**Rules.**

- `resolveAccountScope`. After the no-actor return and before anything else: when
  `e.humanContentOperator(ctx)`, the scope is `addAccountSpellings` of every id in
  `approvedOperatorAccounts(ctx)`, `everyAccount` false, fingerprint
  `fingerprintAccountSet(ac.UserId, scope.accounts)`. The rest of the function is not
  edited, so `everyAccount` is still what the cluster acting, the operator credential
  and the server's own owner-role actors get.
- **The request's scope is memoised per unattended account.** The memo holds ONE
  resolved scope for a whole request (`accountScopeFromContext`, `memo.once`), and a
  builtin's handler shares the memo of the request that called it. A mark added inside
  such a request (an email rule's firing, Task B9) would otherwise meet a scope resolved
  before the mark existed: the boundary's own predicate would admit the marked account
  and the tier's account arm would not. So a context that carries a mark that holds
  (`auth.UnattendedMarkFromContext`) resolves and memoises its scope under the key
  `{the person the mark is for, the account}` (a small map beside `memo.scope`, under
  `memo.mu`), and a context that carries none takes `memo.scope` exactly as today. Within one read the context does not change, so the SQL half and
  the row gate still answer from one resolution. Nothing else about the memo changes: a
  nested call under ANOTHER actor still inherits the request's scope, as on `main`.
- `enforceRowAuthzOnPlan`. `content := accountContentConcept(conceptName)`; return early
  only when `decl == nil && !content`. For a boundary kind with a predicate (a declared
  tier): the predicate becomes `predicate AND &AccountScopeExpression{ContentConcept: conceptName}`,
  before the organization node is AND-ed on, and the rest runs as today. For a boundary
  kind with NO predicate (an undeclared kind): `plan.Root = plan.Root AND <the node>` and
  return, leaving `RowAuthzInjected` false. That flag folds the caller into the cache
  key, and these kinds (agents, attachments, knowledge chunks, site health) are read by
  everybody; the `boundary:` term below is what keeps a judged caller apart.
- `rowAuthzAdmitsMode`. Directly after the anonymous branch:
  `if !contentRowAllowed(ctx, conceptName, id, payload) { return rowAuthzDeny }`, for
  reads and writes alike. Then site 3: the block `if !organizationOperator(ctx) { ... }`
  becomes two. The account-row half keeps the condition. The organization-owned half
  runs when `!organizationOperator(ctx) || contentEngine(ctx).humanContentOperator(ctx)`.
- `accountScopeComparisonBase`, site 15: the operator constant is returned when
  `n.Organization && organizationOperator(ctx) && (n.RowID || !e.humanContentOperator(ctx))`.
- `organizationReadAllows`, site 11:
  `strings.TrimSpace(account) == "" || (organizationOperator(ctx) && (!e.humanContentOperator(ctx) || BareShortId(account) == "self"))`
  takes the global answer. A borrowed person is not an `organizationOperator` and keeps
  today's path.
- `organizationAuthorizationFingerprint`, site 12: the early `operator/read/<bool>`
  return needs `!e.humanContentOperator(ctx)`, and the set gains
  `e.accountAccessFingerprint(ctx)`.
- `accountAccessFingerprint` gains one fact per client account the caller is in,
  `in:<account>:<role>`, from `clientAccountRoles`. An owner who holds no membership row
  is in no list `membershipsFor` returns, and this is where their account enters the key.
- The lowering gate in `evaluateExpressionSetWithContext` and the refusal in
  `conformance_probe.go` read `treeHasAccountScope(x) || treeHasClientBoundary(x)`.
- `planCacheSignature`: last, and for every plan, bound or not:
  `if fp := e.clientBoundaryFingerprint(ctx); fp != "" { signature = "boundary:" + fp + "\x1f" + signature }`.
  Unconditional for a judged caller because an expansion from a kind with no boundary
  can reach a client's rows, and the row gate drops them per caller. A caller the
  boundary does not judge gets no term, so every key they have today is byte-identical.
- `rearmClusterOwnerContext` (`authoring_rearm.go:288`) gains `Synthetic: true, Unranked: true`.
  Its id is `_system:authored-rearm`, the one owner-role server actor outside the
  `system:` and `cluster:` prefixes; judged, it would stop re-arming every client's
  authored automations at boot.
- A raw query string has no bound concept. The boundary reaches it through the row gate
  only, as every tier does (`rowauthz_enforce.go`, mechanism 2). That is today's rule for
  unbound reads and is not changed.

**Existing tests in `component/memql` this task breaks and rewrites.**

- `rowauthz_account_db_test.go` `TestAccountGrantAdmitsStaffToEveryTiedRow`: a developer
  in no group reads the sites of two accounts. Rewritten as
  `TestAPrimaryPersonReadsTheTiedRowsOfTheAccountsTheyAreIn`.
- Tests that assert the exact tree `enforceRowAuthzOnPlan` builds for a boundary kind
  see one more conjunct: look in `rowauthz_enforce_gate_test.go`,
  `rowauthz_composite_test.go` (`TestCompositePredicateIsClonedAndStamped`),
  `rowauthz_enforce_rowgate_test.go`, `rowauthz_account_test.go`
  (`TestAnAccountsReadCarriesTheTierForOperatorsOnly` is about account rows and must
  pass unedited).
- Database tests in which a developer or the cluster owner reads a row that names a
  client account they neither own nor were placed in. The held branch had to edit these
  files, which is where to look first: `organization_ownership_db_test.go`,
  `store_read_floor_db_test.go`, `site_hostname_policy_db_test.go`,
  `accounts_include_archived_db_test.go`, `account_follow_db_test.go`,
  `library_file_4340_db_test.go`, `rowauthz_rank_db_test.go`. Each is fixed by placing
  the person (`placeStaff`) or by making them the fixture account's owner, never by
  weakening an assertion. A test that still fails after that is a defect in this task.

- [ ] **Step 1: Write the failing tests** (`hierarchyFixture` unless said; `dev` is
  `seedPrincipal(RoleDeveloper)`, in no account; `primary-owner` is the cluster owner,
  a Developer of `client` and the owner of `other`; `seedAccountOwnedBy(..., "self", "Primary")`).

```go
func TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn(t *testing.T)
//   resolveAccountScope: dev -> exactly the three spellings of self, everyAccount false;
//   primary-owner -> self, client, other; after placeStaff(client, dev, viewer) -> self, client.
func TestTheClusterActingKeepsEveryAccount(t *testing.T)
//   auth.ContextWithSystemActor, the operator credential's context (FallbackFromClaims of its claims) and
//   AccessContext{UserId:"system:edge-publish", Role: owner}: everyAccount true.
func TestUnattendedWorkReachesItsOwnAccount(t *testing.T)
//   auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, dev), "client"): the scope admits client and
//   self and not other; without the mark it admits self only.
func TestAMarkAddedInsideARequestIsSeenByItsScope(t *testing.T)
//   one context with the request memo installed (contextWithAccountScopeMemo) for auth.ContextWithUserActor(ctx,
//   dev): accountScopeFor answers self only, and is now memoised. On the SAME context wrapped with
//   ContextWithUnattendedAccount(..., "client"), accountScopeFor admits client; a site of "client" owned by
//   client-owner is read through `query sitesAll()` executed on that wrapped context (a nested Execute, the
//   shape a builtin's handler makes); the unwrapped context still reads none. Marked for "other" it admits
//   other and not client. Two marked borrows of two people for one account, on one request memo, each get
//   their own resolution (dev's admits self and client; "member"'s is what it is unmarked).
func TestTheClusterOwnerEscapeDoesNotOpenAClientsRows(t *testing.T)
//   v1:commerce:quote rows (cluster-owner tier) under "client" and "third" (an account primary-owner is not in,
//   seedAccountOwnedBy client-owner): primary-owner reads the first and not the second, through a raw
//   `concept=="v1:commerce:quote"` read and through rowAuthzAdmits.
func TestRankDoesNotOpenAClientsRows(t *testing.T)
//   v1:pipelines:run rows (rankFloor developer) under "client": `query pipelineRunsBrowseAll()` as dev returns
//   none of them; v1:identity:group rows (rankVisible) of "client" are not returned to dev either.
func TestTheAccountGrantDoesNotOpenAClientsRows(t *testing.T)
//   a site under "client" (seedSiteFor): `query sitesAll()` as dev does not return it; as primary-owner it does.
func TestRowsWithNoRecordedAccountReadAsBefore(t *testing.T)          // Review Focus 3
//   three rows with no accountId, each owned by member: a site, a v1:library:folder, a v1:pipelines:run.
//   What dev, adm and primary-owner each read is asserted row by row, through a bound query and through
//   rowAuthzAdmits, and is what `main` answers. Expected: the site and the folder to primary-owner only
//   (the cluster-owner arm), the run to dev and primary-owner (the read floor), none of them to adm.
//   Establish the expectations by running the same reads at 8816f9dcb before writing the assertions.
func TestPrimaryAccountRowsReadAsBefore(t *testing.T)
//   the same three kinds under "self": dev reads the site and the run, primary-owner reads all three.
func TestAPageOfAKindWithAClientsRowsComesBackFull(t *testing.T)
//   12 runs under "self" and 15 under "client", interleaved by queuedAt. `query pipelineRunsBrowseAll()` as dev
//   (the query pages by 10): 10 rows, a cursor; the page after it: 2 rows, no cursor; none is the client's.
func TestAPersonsOwnRowStaysTheirsWhateverAccountItRecords(t *testing.T)
//   a v1:notes:note and a v1:work:goal (accountIds ["third"], accountId "third"), both owned by dev and recorded
//   under "third", an account dev is not in: dev reads both, through a bound query that pages and through
//   rowAuthzAdmits. own2 (owner role, in nothing) reads neither. A site dev owns under "third" is NOT read by
//   dev: a site is an organization kind, so it has no owner arm.
func TestARecordAPersonMadeInAClientAccountIsNotTheirOwnRow(t *testing.T)
//   a v1:campaigns:delivery and a v1:pipelines:run, both planted (seedRowIn) under "third" with ownerUserId
//   dev, and a v1:notes:note of dev's under "third" too; dev is in nothing. dev reads the note and neither
//   record: through the bound queries a person uses (read their names in dsl/campaigns and dsl/pipelines),
//   through `query pipelineRunsBrowseAll()`, through a raw read and through rowAuthzAdmits. The same three
//   answers under auth.ContextWithUserActor(ctx, dev), which is how the server reads in a row owner's
//   name (Task B9); and under auth.ContextWithUnattendedAccount(that context, "third") both records are
//   read. After placeStaff(third, dev, viewer) dev reads all three.
func TestAnUndeclaredKindIsCutForAJudgedReaderOnly(t *testing.T)
//   v1:agents:agent declares no tier. Two agents planted under "third" and under "self": `query allAgents()` as
//   dev returns the second only; as "member" and as "stranger" it returns what it returns on main. member's and
//   stranger's reads share one cache entry (metrics.ResultCacheQueryReadValue("allAgents", true) rises on the
//   second), and dev's read is never answered from it.
func TestBeingAddedOpensTheClientsRowsOnAnotherReplica(t *testing.T)
//   livenessEngines: dev reads no site of "client" on B; the owner places dev through A; dev's next read on B
//   returns it; the owner removes dev through A; dev's next read on B does not. No wait, no restart.
func TestAnExpansionNamesNoRowOfAClientThePersonIsNotIn(t *testing.T)
//   a site under "self" whose expansion (depth 1) reaches a row under "client": the bundle dev gets holds
//   neither the node, nor an edge, nor a root id naming it. If only the edge or root assertion fails, lift
//   the held hunk of graph_bundle_builder.go (toBundle) and say so in the commit.
func TestAuthoredAutomationsOfAClientAreStillRearmed(t *testing.T)
//   an active v1:authoring:bundle under "client": the read rearmClusterOwnerContext makes returns it.
func TestAnArchivedClientAccountsRowsAreReadByNobodyFromThePrimarySide(t *testing.T)
//   "third" archived (its row stored with status "archived"): a folder under it is read by neither dev nor
//   primary-owner nor own2; the cluster acting still reads it. Stated so the documents can say it.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement the rules.**
- [ ] **Step 4: Rewrite the tests named above.**
- [ ] **Step 5: Run**, with a database, `go test -count=1 -run 'Scope|EveryAccount|Unattended|ClientsRows|RecordedAccount|PrimaryAccountRows|ComesBackFull|OwnRow|Undeclared|AnotherReplica|Expansion|Rearmed|Archived|RowAuthz|AccountGrant|Rank|Organization|Composite|Pipeline|Site|Library|Store|Account' ./component/memql/`. Expected: PASS.
- [ ] **Step 6: Commit.** The message lists every existing test it rewrote and why.

## Task B3: Writes

**Files:**
- Modify: `component/memql/client_boundary.go` (add `validateContentPlacement`, `contentWriteAllowed`)
- Modify: `component/memql/rowauthz_write_guard.go` (`guardRowAuthzWrite`)
- Modify: `component/memql/executor_mutation.go` (after `e.stampAccount(...)`, :1324)
- Modify: `component/memql/account_stamp.go` (`callerMayWriteAccount`)
- Modify: `component/memql/organization_ownership.go` (`validateOrganizationOwnership`, `organizationDecision`)
- Test: `component/memql/client_boundary_writes_db_test.go` (create)

**Interfaces:**
- Consumes: Task B1.
- Produces:

```go
// The write guard's half: may this caller change the stored row?
func (e *MemQLEngine) contentWriteAllowed(ctx context.Context, concept, id string, prior map[string]any) error
// The same answer, exported for a caller that must know before it writes (Task B8).
func (e *MemQLEngine) ClientBoundaryWriteRefusal(ctx context.Context, concept, id string, stored map[string]any) error
// After the stamp: may this caller store the row under the account it now records?
func (e *MemQLEngine) validateContentPlacement(ctx context.Context, concept string, row, prior map[string]any) error
var ErrClientAccountNotJoined = errors.New("organization_forbidden: this client account has not added you, so you cannot put data in it")
var ErrClientAccountViewer    = errors.New("organization_forbidden: you are a Viewer of this client account, and a Viewer does not change its data")
```

**Rules.** All four apply to a judged person on a boundary kind and to nobody else.
"Recorded accounts" of a row: `bareAccount(row["accountId"])` when not empty; else, for
a kind whose `account=` names another field, every non-empty value of that field; else
none. "Their own row": `ownRowField(concept)` names a field and that field of the row
names the caller.

1. **An existing row.** `guardRowAuthzWrite` calls `contentWriteAllowed` first, before
   the undeclared return and before the escapes, when `existed`. It refuses with
   `ErrOrganizationRowForbidden` when `contentRowAllowed` over the stored row is false.
   Internal origin and the cluster owner's escape do not lift this: the stamp says
   trusted Go wrote, and the actor is still that person. `ClientBoundaryWriteRefusal`
   is this function exported.
2. **A Viewer does not write.** When the stored row records a client account and is not
   their own row, the caller's role there (`clientAccountRoles`) must be Member or
   above, else `ErrClientAccountViewer`. It holds for every boundary kind.
   Organization-owned kinds are refused a second time by `validateOrganizationOwnership`'s
   data verb once Task B4 lands; this rule is what covers the other kinds, where the
   cluster owner's escape would otherwise let a Viewer through, and what makes this
   task's Viewer test pass before B4.
3. **Placement.** After the stamp, `validateContentPlacement` looks at the row about to
   be stored. No recorded account: nil. The same recorded accounts as the stored row
   (an edit in place): nil. Otherwise every recorded account must be in the allowed
   set, else `ErrClientAccountNotJoined`; and for each client account among them the
   caller's role must be Member or above, else `ErrClientAccountViewer`. There is no
   owner arm here: a person's own NEW row may not be filed under a client account they
   are not in, which a child of somebody else's row would otherwise do through `via`.
4. **The account a write names.** `callerMayWriteAccount` is
   `return e.MayAccessAccountContent(ctx, account)`.

**The marked account is exempt from the role test of rules 2 and 3.** For the account
the context is marked unattended for, nobody is writing: the server acts for a row of
that account, and the person whose authority it borrows may hold no role there at all.
Being in the allowed set (which the mark gives) is the whole test.

For the organization-owned kinds, in `validateOrganizationOwnership`:
- site 8 becomes `if (!organizationOperator(ctx) || e.humanContentOperator(ctx)) && !e.MayAccessAccountContent(ctx, account)`,
  same refusal text as today;
- site 9 is not edited. The app check stays skipped for an operator's session, and for a
  borrowed primary person the decision behind it stops applying the app list in Task B4.

In `organizationDecision`, site 10, first:
`if e.humanContentOperator(ctx) && strings.TrimSpace(account) != "" && BareShortId(account) != "self" && !e.MayAccessAccountContent(ctx, account) { return auth.Decision{Verb: verb, Resource: resource, Source: auth.SourceRole, Barred: true} }`.

Rows with no recorded account are not touched by any of this.

- [ ] **Step 1: Write the failing tests** (`hierarchyFixture`; `dev` in nothing;
  `seedAccountOwnedBy(..., "self", "Primary")`; a site and a `v1:library:folder` under
  `client` owned by `member`).

```go
func TestAPrimaryPersonCannotCreateARowInAClientAccountTheyAreNotIn(t *testing.T)
//   dev: a raw insert of a site with accountId "client" -> "organization_forbidden"; the same create through a
//   named mutation that takes an accountId (createPackage is one; read its arguments in dsl/platform) -> refused;
//   both succeed for primary-owner.
func TestAPrimaryPersonCannotMoveARowIntoOne(t *testing.T)
//   dev owns a site under "self"; updating its accountId to "client" is refused and the stored row is unchanged.
//   With e.SetAccountStampingEnabled(true) (restored in a cleanup): dev creates, through its mutation, a child
//   of a kind that follows its parent (`@belongsTo(account, via=...)`, for example a library document comment on
//   an artifact) whose parent is under "client" -> ErrClientAccountNotJoined, and nothing is stored.
func TestAPrimaryPersonCannotEditAClientsRowThroughTheClusterOwnerEscape(t *testing.T)
//   own2 (a second seeded owner-role user, in nothing): update of member's folder -> ErrOrganizationRowForbidden,
//   also under auth.ContextWithInternalOrigin; primary-owner (Developer of client): accepted.
func TestAViewerOfAClientAccountCannotChangeAnyOfItsRows(t *testing.T)
//   after the owner removed primary-owner and added him back as "viewer": he reads the folder and the site;
//   updating either is refused (ErrClientAccountViewer for the folder, "organization_forbidden" for the site);
//   creating a site under "client" is refused.
func TestAPersonEditsTheirOwnRowWhereverItIsRecorded(t *testing.T)
//   a v1:notes:note and a v1:work:goal owned by dev under "third" (dev is in nothing): dev updates the title of
//   each; the stored accountId is still third. With e.SetAccountStampingEnabled(true): dev retagging the goal
//   to "client" (accountIds ["client"]) is refused "organization_forbidden" (rule 4, the stamp's own check):
//   an edit in place is theirs, filing it elsewhere is not. A v1:pipelines:run and a v1:campaigns:delivery that
//   name dev as owner under "third" are NOT theirs to edit (record kinds are organization kinds): an update of
//   each is refused, under dev's own session and under auth.ContextWithUserActor(ctx, dev) with internal origin.
func TestRowsWithNoRecordedAccountAreWrittenAsBefore(t *testing.T)
//   own2 updates member's folder that has no accountId (the cluster owner's escape, as on main);
//   dev creates a site with no accountId and it is filed as on main.
func TestTheClusterActingStillWritesAClientsRows(t *testing.T)
//   groupSeedCtx(), auth.ContextWithSystemActor and AccessContext{UserId:"system:edge-publish",Role:owner}
//   each update a site under "third" (an account nobody from the primary side is in).
func TestAShopperFormStillWritesToAClientsSiteWhoseBuilderLeft(t *testing.T)
//   site under "third" stored with ownerUserId dev (seedSiteFor), dev in nothing. Under the context
//   component/server builds (shopperContext, shopper_handler.go: ContextWithUnattendedAccount(
//   ContextWithVisitorBorrow(ContextWithCallAccount(ContextWithUserActor(ctx, dev), "third")), "third")):
//   the site is read by id, and an organization-owned row with no references (a v1:campaigns:audience) is
//   created under "third". The same two calls without the unattended mark are refused.
func TestABuiltRowsOwnerOutsideTheAccountIsRefusedInTheirOwnName(t *testing.T)
//   a v1:platform:package under "third" that names dev (dev is in nothing): nothing changes owner, so this is
//   a normal state. Under auth.ContextWithUserActor(ctx, dev), with and without internal origin: the package is
//   not read, an update of it is refused, and a v1:platform:packageDeployment for it is refused. Under
//   auth.ContextWithUnattendedAccount(that context, "third") all three pass. This is what Task B9's marks
//   stand on; the package's own deploy is tested there.
func TestAnOrganizationActionIsBarredOutsideTheAccount(t *testing.T)
//   e.OrganizationCapable(devCtx, "client", read, "data") is false and the decision is Barred;
//   for "self" it is what it is on main; for primary-owner in "client" it is true.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run**, with a database, `go test -count=1 -run 'CannotCreate|CannotMove|CannotEdit|Viewer|OwnRow|WrittenAsBefore|ClusterActing|ShopperForm|BuiltRow|Barred|Organization|RowAuthz|WriteGuard|AccountStamp|Stamp|Package|Site' ./component/memql/`. Expected: PASS. Fix the fixtures of any existing write test the same way Task B2 fixed reads, and list them in the commit.
- [ ] **Step 5: Commit.**

## Task B4: The role inside a client account, and administering one from outside

**Files:**
- Modify: `component/memql/account_access.go` (`role`, new `rowRole`, `manager`, `placesNewMembers`, `accountAccessOperation`, `roster`, the `members` case of `changeAccountAccess`)
- Modify: `component/memql/account_access_policy.go` (`accountHierarchyDecision`)
- Modify: `component/memql/account_authority_store.go` (the `"v1:accounts:account"` case)
- Modify: `component/campaigns/azure_feedback.go` (`ApplyAzureDelivery`, the bounce record at :93), `component/auth/unattended.go` (the doc comment of `ContextWithUnattendedAccount`), `unattended_callers_test.go` (the `allowed` map)
- Rewrite: `component/memql/account_access_staff_db_test.go`; five tests in `component/memql/client_accounts_db_test.go`
- Test: `component/memql/client_boundary_role_db_test.go` (create), `component/campaigns/azure_feedback_db_test.go` (one test added)

**Interfaces:** consumes `inAccount`, `operator`, `membershipPlaces`,
`auth.ContextWithUnattendedAccount`. Produces the roster fields below; the builtins'
names and arguments do not change.

**Rules.**

- `role(userID)`: on a client account, `return s.inAccount(userID)`. On the primary
  account, unchanged. The body it has today stays under the name `rowRole`.
- `manager(userID)`: `if primary account && s.clusterOwner(userID) { return auth.AccountOwner }; return s.role(userID)`.
  Both standing arms for client accounts are gone.
- `placesNewMembers(actor, target)`: on the primary account, `s.clusterOwner(actor)`.
  On a client account the actor's `inAccount` role must be Admin or above; then true
  when `s.operator(target)` (Task A1's arm), or when the actor is the cluster owner or
  `s.staff(actor)` (they still bring in a person from outside the cluster's staff, as
  today, but only from inside the account).
- The `members` case: `staffPeer` applies on the primary account only. Inside a client
  account `auth.MayManageAccountMember(role, current, memberNext)` is the whole rule.
- The `transfer` case is not edited, with one substitution so that it accepts exactly
  whom it accepts on `main`: its target test reads `s.rowRole(target) == ""`.
- The gate of `accountAccessOperation`, in place of the single rank test:

  ```go
  role := s.manager(actor)
  op := stringFromAny(args["operation"])
  leaving := write && op == "leave"
  manages := auth.AccountRoleRank(role) >= auth.AccountRoleRank(auth.AccountAdmin)
  switch {
  case leaving, manages:
  case accountID == "self":
      return errors.New("account_access_refused: this account requires an owner, developer or admin")
  case !write && (s.clusterOwner(actor) || s.assignsApps(actor)):   // seeing its people; reading its app list
  case write && op == "apps" && s.assignsApps(actor):               // decision 6
  case write && op == "transfer" && s.clusterOwner(actor):          // as on main, until step 2
  default:
      return errors.New("account_access_refused: this client account has not added you; its owner or one of its managers can")
  }
  ```
- The roster. Added keys: `inAccount` (bool, `role != ""`), `canManageMembers`
  (`manages`), `seesPeople` (`manages || s.clusterOwner(actor)`), `canTransfer`
  (`actor == s.owner() || s.clusterOwner(actor)`). When `seesPeople` is false, `people`,
  `candidates`, `groups` and `invitations` are empty arrays (never absent: the screen's
  parser requires `people` to be an array). Each person who is `s.operator(uid)` also
  carries `primaryStaff: true`, `placedBy` (`"owner"` for the account's owner, else the
  stored membership's `"transfer"`, `"creator"` or `"boundary"` origin, else `"added"`)
  and, for `"added"`, `placedByName` (the display name of `clientApprovedBy`).
  `actorRole` is `role`, so it is `""` for somebody outside.
- `accountHierarchyDecision`, for a subject whose role is `auth.IsClusterOperator` on a
  client account. Only the ROLE the account gave binds them; its app list and their app
  assignment do not (the controller's ruling, "Rules the controller set"). The function
  becomes:

  ```go
  if account == "" || BareShortId(account) == "self" {
      return d
  }
  operator := auth.IsClusterOperator(subject.Role)
  if operator {
      if marked, ok := auth.UnattendedAccountFromContext(ctx); ok && marked == BareShortId(account) {
          return d   // the server acting for this account's row: exactly as on main, nothing loaded
      }
  }
  s, err := e.accountAccessFor(ctx, account)      // as today, with its refusal
  ...
  role := s.role(subject.UserId)
  denied := !d.Held && (d.Source == auth.SourceGroup || d.Source == auth.SourceUser)
  if operator {
      if role == "" {                              // not in the account
          d.Held, d.Barred = false, true
          return d
      }
      if strings.HasPrefix(d.Resource, "app:") {   // what the cluster role and grants give today
          if role == auth.AccountViewer && d.Verb != auth.VerbRead {
              d.Held = false
          }
          return d
      }
      // data and group fall through to the role switch below, as for a client's own member
  }
  ... the app branch and the role switch, unchanged ...
  ```
  For an operator in the account the existing tail then answers `data` (read for
  everybody, the other verbs for every role but Viewer) and `group` (Admin and above),
  and leaves an explicit deny or a barred decision as it is. No role-sourced decision is
  reset, no ceiling and no assignment is consulted for them.
- **The bounce record is unattended work.** In `ApplyAzureDelivery` the context that
  writes `recordProviderBounce` (`azure_feedback.go:93` to :105) is wrapped with
  `auth.ContextWithUnattendedAccount(owner, report.AccountID)`. It acts as the
  delivery's owner at the owner role so that a person who has lost sending rights still
  gets the record; after this task that context would be judged, and refused when the
  person is a Viewer of the account or no longer in it. `report.AccountID` was checked
  against the delivery's own account a few lines above (:62). Add the file to `allowed`
  in `unattended_callers_test.go` with the comment "the record of a provider bounce",
  and rewrite the "WHO MARKS" paragraph of `ContextWithUnattendedAccount`'s comment to
  name three entry points. The mark wraps the context that already carries the borrowed
  person, as every mark must (Task B1). Task B9 moves this mark behind the component's
  one borrow and rewrites the gate; until then the file is listed by itself.
  The commit message says that the gate's own text asks for the owner's decision, that
  the controller made it for him, and that it is to be reported to him.
- **Opening a door by domain is adding people.** In `validateAccountAuthorityAppend`,
  account case, for a stored client account: when the write leaves `joinOnDomain` true
  and either it was false or `domain` changed, and the actor on the context is a person
  whose row in the loaded state is `operator`, their `inAccount` role must be Admin or
  above, else `account_domain_join_refused: a manager of this client account must turn on joining by domain`.
  Editing name, contact and domain with `joinOnDomain` off stays open to staff outside.
- Kept and not edited: creating a client account, `updateClientAccount`,
  `archiveClientAccount`, `assignsApps`.
- From the review of Push A, closed by the rules above and each with a test below. The
  roster does not list as a member a primary person whose membership does not count:
  `people` is built from `role(uid) != ""`, which on a client account is `inAccount`,
  and such a person is offered as a candidate instead. An edit of a member's
  `allowedApps` from outside the account ends, because `members` is refused at the gate
  for anybody outside. `placedBy` tells the three origins Push A added apart
  (`"transfer"`, `"creator"`, `"boundary"`); the screen of Task B16 words each, where
  today it shows all three as "added".
- A client group's grants bind a primary person only in decisions about that account
  (Push A as fixed). `d`, the decision this function starts from for an account, is
  already made with that account's groups and the groups of no account, all binding:
  "what their cluster role and grants give" means their role, their own grants, that
  account's group grants, and the grants of groups that belong to no account.

**Existing tests this task rewrites** (`account_access_staff_db_test.go`, read whole):

| Test today | What it asserts today | After |
|---|---|---|
| `TestAccountHierarchyStaffDeveloperManagesEveryClientAccount` | A developer nobody placed reads the roster as `actorRole: "developer"` and manages members; an admin is refused | `TestAPrimaryDeveloperManagesAClientAccountOnlyOnceAdded`: outside, the read is the reduced answer and `members` is refused; placed as Developer by the owner, the same operations pass |
| `TestAccountHierarchyStaffRuleStaysOffThePrimaryAccount` | The primary account's placing stays the cluster owner's | Unchanged; must pass unedited |
| `TestAccountHierarchyStaffDoesNotPlacePeerStaff` | A staff developer outside is offered strangers and not peers | `TestAPrimaryDeveloperInTheAccountPlacesStaffBelowThemselves`: outside, no candidates at all; inside as Developer, offered both, and gives a peer Admin but not Developer |
| `TestAccountHierarchyStaffCannotManageAnAlreadyPlacedPeer` | A staff developer cannot edit a peer's membership; the cluster owner can from anywhere | `TestInsideAClientAccountThePrimaryRankAddsNothing`: the role each holds in the account decides both |
| `TestAccountHierarchyStaffRequiresActiveUnscopedRank` | Inactive, deleted, scoped and unranked people are refused | Unchanged; must pass unedited |
| `TestAccountHierarchyStaffManagesGroupsWithinTheAccount` | A staff developer outside manages groups | Same assertions after `placeStaff(client, "staff-dev", developer)`; one more: outside, `createGroup` is refused |
| `TestAccountHierarchyStaffDeveloperAssignsClientApps` | A staff developer outside sets the app list | `TestPrimaryStaffStillSetAClientAccountsApps`: unchanged, plus the read has no people |
| `TestAccountHierarchyStaffDeveloperOnboardsAClient` | A developer onboards a client they were never placed in | `TestAPrimaryDeveloperOnboardsTheClientTheyCreated`: the developer creates the account (Task A2: owner stands in, creator is its Developer), then the same five steps |

In `client_accounts_db_test.go`: `TestAMembershipGivenFromOutsideTheAccountDoesNotCount`,
`TestAStandingRoleDoesNotApproveAboveTheRoleTheAccountGave`,
`TestAnOutsideEditKeepsWhatTheAccountApproved`, `TestAnOutsideEditCannotWidenAnApproval`
and `TestAnOutsideEditKeepsThePreviousOwnersPlace` each perform a write from outside the
account that this task refuses at the gate. Each becomes: the write is refused
`account_access_refused` or `account_member_refused`, and the stored row is unchanged.
`writeMember`'s `keeps` branch stays: the `apps` operation by staff outside does not
reach `writeMember`, and a lower-ranked manager inside still can.

- [ ] **Step 1: Write the failing tests** (`hierarchyFixture`; `dev`, `dev2` developers and `adm` an admin, in nothing).

```go
func TestThePrimaryOwnerAddedAsAViewerCannotWriteInThatAccount(t *testing.T)   // Review Focus 4
//   the owner removes primary-owner and adds him back as "viewer". e.OrganizationCapable(ctx, "client", ...):
//   read data true; create and update data false; read app:deployables true (his cluster role holds it,
//   whatever the account's list says); execute app:deployables/publish false (a Viewer holds no verb but read);
//   update group false. accountAccess answers actorRole "viewer", canManageMembers false, and (he is the
//   cluster owner) seesPeople true; `members` is refused. For dev2 placed as "viewer": the read itself is
//   refused. Updating a site and a folder of "client" is refused for both (Task B3's tests, re-run here).
func TestAPrimaryDeveloperOutsideAnAccountCannotAddItsPeople(t *testing.T)
//   dev: members, groupMembers, createGroup, archiveGroup, groupApps, revokeInvitation -> "account_access_refused".
func TestThePrimaryOwnerStillSeesAClientAccountsPeople(t *testing.T)
//   own2 (owner role, in nothing) on "client": the read answers people (with client-owner), seesPeople true,
//   inAccount false, actorRole "", candidates []; `members` is refused; `transfer` to "member" is accepted.
func TestPrimaryStaffStillSetAClientAccountsApps(t *testing.T)
//   dev outside: read has assignsApps true and people []; `apps` accepted. adm outside: read and `apps` refused.
func TestPrimaryStaffStillEditAndArchiveAClientAccount(t *testing.T)
//   dev outside: `mutation updateClientAccount(accountId: "client", name: "Renamed")` and the archive mutation
//   succeed; `clientAccountsAll` still lists "client" for dev.
func TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds(t *testing.T)
//   "bare" is a client account stored with NO allowedApps key; placeStaff(bare, dev, developer). For every pair
//   in {read app:deployables, read app:email, read app:pipelines, execute app:deployables/publish}:
//   e.OrganizationCapable(devCtx, "bare", verb, resource) equals the same call for "self", and
//   read, create and update "data" are true. A client's own Developer of "bare" (cluster role viewer) is
//   refused the same apps: the list still binds the client's people. dev reads a site of "bare" and creates one.
//   This test is the pin for the limit the documents state (Task B16).
func TestAPrimaryPersonOutsideIsBarredFromEveryDecisionOfThatAccount(t *testing.T)
//   dev, in nothing: for "client", every pair above and read/create/update data and update group answer not
//   held and Barred, through OrganizationCapable and through organizationReadAllows; a personal grant that
//   allows dev `read app:deployables` does not lift it. For "self" each answer is what it is at d68c95e15.
func TestUnattendedWorkKeepsTheAnswerItHasToday(t *testing.T)
//   borrowed dev marked unattended for "third": OrganizationCapable(read and create, "data") and
//   (read, "app:email") true, and no account state was loaded for it (the directory statement count is zero).
func TestAPrimaryPersonInThreeAccountsReadsNoMoreThanInOne(t *testing.T)
//   dev3 placed in client, third and fourth as Developer; dev1 placed in client only. Each reads one page of
//   `query sitesAll()`. With the bun.QueryHook of Task B1's directory test, the number of statements that name
//   v1:identity:user, v1:identity:group, v1:identity:groupMembership, v1:identity:invitation or v1:rbac:grant
//   is the same for both.
func TestTheRosterSaysHowEachPrimaryPersonCameIn(t *testing.T)
//   primary-owner: primaryStaff true, placedBy "transfer"; dev placed by the owner: "added", placedByName
//   the owner's display name; the account's owner when primary staff: "owner"; a client's person: no such keys.
func TestAnOperatorWhoseMembershipDoesNotCountIsNotListedAsAMember(t *testing.T)
//   dev with a membership row nobody in the account gave (seedMembership): absent from people; offered as a
//   candidate to the owner.
func TestAnOutsidersEditOfAMembersAppsIsRefused(t *testing.T)
//   dev outside: `members` with only allowedApps changed for "member" -> "account_access_refused", and the
//   stored membership is unchanged. The owner's same edit is stored.
func TestJoiningByDomainNeedsAManagerOfTheAccount(t *testing.T)
//   "client" stored with domainStatus "verified": dev's updateClientAccount(joinOnDomain: true) ->
//   "account_domain_join_refused"; the owner's succeeds; dev renaming the account with joinOnDomain already on
//   succeeds; dev changing `domain` with it on is refused.
func TestARoleInOneClientAccountIsNoRoleInAnother(t *testing.T)
//   primary-owner is Developer of "client" and nothing in "third": refused there by gate and by decision.

// component/campaigns/azure_feedback_db_test.go (the file's own harness)
func TestAProviderBounceIsRecordedWhenTheSenderLostTheirPlace(t *testing.T)
//   a delivery in a client account whose ownerUserId is (a) a client's person since made a Viewer of it,
//   (b) a primary developer since removed from it, (c) a person since deactivated. ApplyAzureDelivery with a
//   hard-bounce report for each: no error, and the consent event of recordProviderBounce is stored with that
//   owner. Without the mark all three are refused once this task's role rule is in; say so in the test's comment.

// repository root
//   TestOnlyTheServersOwnEntryPointsMarkUnattendedWork passes with three callers on its list.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement the rules.**
- [ ] **Step 4: Rewrite** the staff file and the five approval tests as the table says.
- [ ] **Step 5: Run**, with a database, `go test -count=1 -run 'AccountHierarchy|Primary|Viewer|Roster|Approv|Outside|Places|JoiningByDomain|Unattended|Barred|InTheAccount|ThreeAccounts|Account' ./component/memql/`, `go test -count=1 -run 'Azure|Feedback|Bounce' ./component/campaigns/`, `go test -count=1 ./integrations/groups/ ./component/auth/` and `go test -count=1 -run UnattendedWork .`. Expected: PASS.
- [ ] **Step 6: Commit.** Two commits: the role and the gate; then the bounce record with its gate entry, whose message carries the three statements above.

## Task B5: Export and row moves

**Files:**
- Modify: `component/memql/client_boundary.go` (add `AccountBulkAccess`)
- Modify: `component/memql/account_move.go` (`MoveAccountRows`, new `moveAccountRows`, `judgeMoveRoot`)
- Modify: `integrations/accounts/plugin.go`, `inventory.go` (`Integration`, `handleInventory`, `accountTotals`), `export_builtins.go` (`handleReadiness`, `handlePrepare`, `handleStart`, `handleList`, `handleStatus`, `handleCancel`, `handleRemove`, `ResolveExportForDownload`, `OpenExport`, `notStartable`), `move_builtins.go` (`handleRows`, `handleRowsMove`, `handleMoves`)
- Create: `integrations/accounts/boundary.go` (`errAccountAccess`, `allowed`, `visibleExport`)
- Test: `integrations/accounts/boundary_db_test.go` (create), `component/memql/account_move_boundary_db_test.go` (create)

**Interfaces:**

```go
// component/memql: may the caller list, move, place or export this account's rows in bulk?
func (e *MemQLEngine) AccountBulkAccess(ctx context.Context, account string) bool
// integrations/accounts
var errAccountAccess = errors.New("account_access_refused: this needs you in that account as its owner or a developer")
func (i *Integration) allowed(ctx context.Context, account string) bool
func (s *Exports) visibleExport(ctx context.Context, id string) (Export, bool, error)
```

**Rules.**

- `AccountBulkAccess`: `""` false; `self` true (the part decided, as today); the
  cluster acting for itself (`Synthetic`) true; any other account: the caller is a
  person and `clientAccountRoles(ctx, userID)[account]` is Owner or Developer. It is the
  same for every person, judged or not: these tools read every kind of an account with
  no per-row admission. Before wiring, read `export_runner.go` and `export_run.go` and
  confirm the run itself calls none of the gated handlers; if one does, it does so as
  the cluster.
- `allowed` is false when the engine hook is nil, so an integration built without the
  engine refuses a client account.
- Every handler that is handed an account id asks `allowed` right after it has parsed
  the id and before it reads anything, and answers `errAccountAccess`. Every handler
  that is handed an export id resolves it through `visibleExport`, which answers "not
  there" for an export of an account the caller may not bulk-access, so a refusal and a
  missing export read the same. `accountTotals` leaves such accounts out.
  `handleMoves` lists a move only when both its accounts are `""`, `self` or allowed
  (the held SQL clause without its `moved_by` half).
- The move. `MoveAccountRows` refuses with `ErrOrganizationRowForbidden` when the
  destination is not `AccountBulkAccess`. Inside the transaction it takes
  `accountAuthorityLock`, swaps in a fresh account memo, asks the destination again,
  and `judgeMoveRoot` refuses a root as `moveRefusedNotFound` when its current account
  is a client account the caller may not bulk-access. A root with no account is judged
  as today.
- Not changed: rows in no account (`handleRows` with an empty `accountId`,
  `handleUnplaced`, `handleConflictLeaveOut`), the primary account's rows, what an
  export contains, who is told.

- [ ] **Step 1: Write the failing tests.** Fixture: the package's own database harness
  (read `accounts_db_test.go` and `move_db_test.go` for it); accounts made with
  `dbtest.SeedClientAccount`; `owner` an owner-role person in nothing, `dev` a developer
  placed in `acme` as Developer, `viewerStaff` an owner-role person placed as Viewer.

```go
func TestABulkToolRefusesAClientAccountTheCallerIsNotIn(t *testing.T)
//   owner: accountInventory, accountExportReadiness, accountExportPrepare, accountExportList, accountRows and
//   accountMoves, each with accountId "acme" -> errAccountAccess, and nothing was read (a query counter or the
//   absence of the audit row the handler writes).
func TestAnOwnerOrDeveloperOfTheAccountUsesThem(t *testing.T)        // dev: each of the six answers
func TestAViewerOrAdminOfTheAccountDoesNot(t *testing.T)             // viewerStaff, and a client's own admin
func TestThePrimaryAccountKeepsTodaysRule(t *testing.T)              // owner on "self": as before
func TestAnExportOfAnotherAccountReadsAsMissing(t *testing.T)
//   an export of "acme" prepared by dev: accountExportStatus, Cancel, Remove and ResolveExportForDownload as
//   owner answer what an unknown id answers.
func TestTheAccountListLeavesOutWhatTheCallerCannotOpen(t *testing.T)   // accountTotals as owner: self only
func TestRowsMoveOnlyBetweenAccountsTheCallerIsIn(t *testing.T)
//   with recording on: dev moves a row from "self" to "acme": moved. owner moves it back out of "acme":
//   refused not_found. owner moves a "self" row into "acme": errAccountAccess. A preview is refused the same.
func TestRowsInNoAccountAreListedAndPlacedAsBefore(t *testing.T)
//   owner lists rows with accountId "" and places one in "self".
func TestAMoveSeesARemovalMadeWhileItWaited(t *testing.T)
//   accountMoveBeforeWrite removes dev from "acme" on a second connection: the move is refused whole.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.** Wire the hook in `plugin.go` where the engine is the concrete one.
- [ ] **Step 4: Fix the package's own tests.** The held branch edited `accounts_db_test.go`, `export_db_test.go`, `export_run_db_test.go`, `export_object_db_test.go`, `export_record_db_test.go`, `export_record_faults_db_test.go`, `internal_origin_db_test.go` and `move_db_test.go`. In each, the person who exports or moves a client account becomes its owner (`dbtest.SeedClientAccount`).
- [ ] **Step 5: Run**, with a database, `go test -count=1 ./integrations/accounts/ ./component/accountexport/` and `go test -count=1 -run 'Move|AccountRow' ./component/memql/`. Expected: PASS.
- [ ] **Step 6: Commit.**

## Task B6: Open streams

**The mechanism.** A stream of a judged person re-reads who they are in at most every
two seconds, and only while events arrive. Nothing else about a stream changes.

- Per event for every boundary kind (what the held branch did) costs a judged stream
  three small reads on every graph event of some 150 kinds, steps and observations of
  running work among them, and makes every client member's stream re-read memberships
  on kinds where it never did. Rejected.
- An epoch one node bumps from events is memory one node holds, and two engines over
  one Postgres share no bus. Rejected by the plan's own rule.
- So: rows, read through the same functions, cached on the stream for
  `subscriptionBoundaryMaxAge = 2 * time.Second`.

**Files:**
- Modify: `component/memql/rowauthz_account.go` (`accountScopeMemo`: `recentMu`, `recent`, `recentAt`)
- Modify: `component/memql/rowauthz_subscription.go` (`AdmitSubscriptionRow`, the note on `SubscriptionRankContext`)
- Modify: `component/memql/client_boundary.go` (add `boundaryMayJudge`, `recentAccountScopeMemo`)
- Test: `component/memql/client_boundary_stream_db_test.go` (create)

**Interfaces:**

```go
const subscriptionBoundaryMaxAge = 2 * time.Second
// From the access context alone, with no read: could this actor be a judged person?
// True for a person whose role is an operator role, or whose role is not their own
// (Unranked, RoleStandIn, or a badge: auth.BadgeCredential over a context carrying ac);
// false for everybody the boundary never judges, by steps 1 and 2 of "Words".
func boundaryMayJudge(ac *auth.AccessContext) bool
// The stream memo's child, replaced when it is older than subscriptionBoundaryMaxAge.
func recentAccountScopeMemo(memo *accountScopeMemo, now time.Time) *accountScopeMemo
```

**Rules.**

- In `AdmitSubscriptionRow`, after the existing organization-boundary branch (which is
  not edited: those kinds keep their per-event memo for everybody):
  `else if accountContentConcept(conceptName) && boundaryMayJudge(access)` and the
  context carries a memo with an engine, the context gets
  `recentAccountScopeMemo(memo, time.Now())` in its place. Every memoised answer the
  boundary uses (the judged test, `clientAccountRoles`, the scope, the lowered
  predicate) lives in that child, so all of them are at most two seconds old.
- A stream of somebody `boundaryMayJudge` answers false for keeps its one memo for the
  stream's life, exactly as today.
- For the organization-boundary kinds a judged stream now reads who the person is in on
  every event, where an operator's stream read nothing account-specific before. That is
  what a client member's stream already pays for those kinds, and it is left alone here
  so that their revocation stays immediate. If the matrix or a measurement shows it
  matters, those kinds move to the timed memo for judged streams only.
- The rank memo and the grant memo of the stream are not replaced.
- `component/grpc` is not edited: `streamSession.rankScopeContext()` still hands the
  same context for the stream's life, and the child memo hangs off it.

- [ ] **Step 1: Write the failing tests.** `A, B := livenessEngines(t)`; the hierarchy
  seeded through A; `stream := B.SubscriptionRankContext(context.Background())`;
  `access` is primary-owner's (`&auth.AccessContext{UserId: "primary-owner", Role: auth.RoleOwner}`);
  `folder` is the payload of a `v1:library:folder` under `client` owned by `member`;
  `site` a site under `client`.

```go
func TestAStreamStopsDeliveringAClientsRowsWhenThePersonIsRemovedOnAnotherReplica(t *testing.T)   // Review Focus 5
//   AdmitSubscriptionRow(stream, access, folder) == SubscriptionAdmit. The owner removes primary-owner through A.
//   Polling every 100ms, the same call answers SubscriptionDeny within 5 seconds, and keeps answering it.
//   The site (an organization-boundary kind) is denied on the very next call.
func TestAStreamStartsDeliveringThemWhenThePersonIsAdded(t *testing.T)
//   dev (developer, in nothing) on a v1:pipelines:run under "client": Deny; the owner places dev through A;
//   Admit within 5 seconds.
func TestAStreamReadsMembershipAtMostOncePerWindow(t *testing.T)
//   200 calls in a row for the folder: the number of statements against the membership concept (a bun query
//   hook on B's database) is 1, not 200.
func TestAStreamOfSomebodyTheBoundaryNeverJudgesIsNotTouched(t *testing.T)
//   access of "member" (viewer): after 200 calls for a v1:library:folder the stream memo has made no child
//   (its `recent` is nil), and the number of membership statements is what it is at d68c95e15 for the same calls.
func TestRowsWithNoAccountKeepArrivingOnAStream(t *testing.T)      // a folder with no accountId, owner and dev
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run**, with a database, `go test -count=1 -run 'Stream|Subscription' ./component/memql/` and `go test -count=1 -run 'Subscri|FanOut' ./component/grpc/`. Expected: PASS.
- [ ] **Step 5: Commit.**

## Task B7: An authored automation and the rows that fire it

An authored automation runs as its author, and an event hands it the triggering row's
fields before the author's authority is asked anything
(`component/automations/authored_scheduler.go`, `subscribeEvent`, about :352:
`bindEventArgs`, then the `@filter`, then `fireOnEvent`). For a judged author that is a
way round the boundary: the body's own reads of a client's rows are refused, and the
row is already in its arguments. This task closes that for the people the boundary
judges and for nobody else.

**Files:**
- Modify: `component/memql/client_boundary.go` (add `RecordedAccountOfRow`, `AuthoredTriggerAllowed`, `SetAuthoredAccountResolver`, `authoredAutomationAccount`)
- Modify: `component/automations/authored_scheduler.go` (`AuthoredSchedulerOptions.TriggerGate`, `AuthoredScheduler`, `subscribeEvent`)
- Modify: `app/engine_authored.go` (the options at :90)
- Test: `component/memql/client_boundary_trigger_db_test.go` (create), `component/automations/authored_trigger_gate_test.go` (create), `test/clustere2e/authored_trigger_boundary_db_test.go` (create, modelled on `email_rule_firing_db_test.go`)

**Interfaces:**
- Consumes: Task B1 (`humanContentOperator`, `contentRowAllowed`, `accountContentConcept`), Task B3 ("recorded accounts" of a row), Task B6 (`recentAccountScopeMemo`, the two-second window).
- Produces:

```go
// component/memql/client_boundary.go
// The account a row records, read by the engine itself and never as the caller: the
// server's own word, for work it is about to do in a person's name when it holds only
// the row's id. found is false for no such row or a kind that records no account;
// account is "" for a row that records none.
func (e *MemQLEngine) RecordedAccountOfRow(ctx context.Context, concept, id string) (account string, found bool, err error)
// May an authored automation be handed this row? owner is the person it runs as and
// bundleID the bundle it was armed from. A read that failed answers false.
func (e *MemQLEngine) AuthoredTriggerAllowed(ctx context.Context, owner, bundleID, concept, rowID string, payload map[string]any) bool
// An integration's word for the account an automation it generated belongs to.
type AuthoredAccountResolver func(ctx context.Context, owner, bundleID string) (account string, ok bool)
// Registers one under name, replacing an earlier one of that name (the shape of
// SetAuthoredPauseListener, authoring_breaker_pause.go:99).
func (e *MemQLEngine) SetAuthoredAccountResolver(name string, resolver AuthoredAccountResolver)

// component/automations
// TriggerGate, when set, is asked before an event's fields are bound into an authored
// automation's arguments. False means the event is not this automation's to see. nil =
// ungated, which is every existing test and tool.
//   AuthoredSchedulerOptions.TriggerGate func(ownerUserId, bundleId string, event *events.Event) bool
```

**Rules.**

- **`AuthoredTriggerAllowed`**, in this order:
  1. The concept is not a boundary kind, or the row records no account ("recorded
     accounts", Task B3: `accountId`, else every value of the field `account=` names):
     true, and nothing is read. A row with no account fires as today.
  2. The owner is asked through a memo the engine keeps per owner, renewed at most every
     two seconds: a parent `*accountScopeMemo` per owner id in a `sync.Map` on the
     engine, and `recentAccountScopeMemo(parent, time.Now())` as the memo of the context
     `auth.ContextWithUserActor(ctx, owner)`. That context is judged by the owner's
     STORED role, as `automations.AuthorContext` is. `humanContentOperator` false: true.
     Nobody the boundary does not judge is affected, and they cost one role read per
     window.
  3. `contentRowAllowed(thatContext, concept, rowID, <the payload as JSON bytes>)` true:
     true (it takes the stored bytes; marshal the event's payload once). This is the
     owner's own allowed set and their own-row arm, with nothing added.
  4. One of the row's recorded accounts is the account the automation belongs to: true.
  5. Otherwise false.
- **The account an automation belongs to** (`authoredAutomationAccount`): the first
  registered resolver that answers `ok`, asked in name order; else the account the
  bundle's own row records (`RecordedAccountOfRow(ctx, "v1:authoring:bundle", bundleID)`).
  It is memoised per bundle in the same two-second child memo, so no event pays for it
  twice in a window. A bundle a primary person authored from their own session records
  `self` or nothing (a person's own call acts in the primary account,
  `call_account.go:95`), so it adds nothing to their allowed set: their automation
  receives the rows of `self` and of the client accounts they are in. A bundle recorded
  under a client account keeps receiving that account's rows whoever authored it. The
  resolver is for an automation an integration GENERATED for a row of an account: an
  email rule's bundle is recorded where its author's call was, not where the rule is,
  and Task B9 registers the rule's own account for it.
- **`RecordedAccountOfRow` is the engine's own read, and deliberately not an `Execute`.**
  It reads the newest version of `<concept>:<bare id>` with the package's own row
  reader in a read-only transaction (`AccountRowHeads`, `account_rows.go:836`, the
  reader the placement uses; read that file for how an id is spelled), under no actor,
  touching neither a request's memo nor the result cache. It answers for a boundary
  kind only (`accountContentConcept`), and nothing of the row but its bare `accountId`
  leaves it. It adds no direct `"MemoryNodes"` read site. Why not an `Execute` as a
  system actor: a builtin's handler shares the account memo of the request that called
  it, that memo holds ONE resolved scope (`accountScopeFromContext`,
  `rowauthz_account.go:317`; `organization_capabilities.go:71` says so of the same
  memo), and a system actor resolving it first would answer the caller's later reads
  with every account.
- **The scheduler.** In `subscribeEvent`'s handler the gate is asked directly after the
  `event.IsRemote()` return and BEFORE `bindEventArgs`, so the row's fields are never
  bound for an automation that may not have them. A refusal returns silently, with one
  Debug line (owner, automation, topic): a Warn per event would drown the log. The
  breaker is not told: nothing ran.
- **The wiring** (`app/engine_authored.go`): `TriggerGate` takes the concept from the
  topic (`events.ConceptFromGraphNodeTopic`; a topic that names none passes), the row's
  id and payload from the event (read `component/events/event.go` for the id's field),
  and asks `engine.AuthoredTriggerAllowed` under a context of the node's own.
- **Not gated, on purpose.** A scheduled firing has no row. A before-write automation
  applies only to its author's own writes (`before_write_authored.go:25`), which the
  write rules of Task B3 already judge.
- **What this does not add.** Row admission by tier. An author the boundary does not
  judge (a client's own member) still receives the fields of rows their tier would not
  let them read, another client's among them, exactly as on `main`. Adding admission by
  tier would change every author's automations and is the owner's decision; Task B16
  puts it to him.
- **A failed read answers false**, and is logged at Warn at most once per owner per
  window. The event is dropped for that automation; nothing retries an event.

- [ ] **Step 1: Write the failing tests.**

```go
// component/memql/client_boundary_trigger_db_test.go (hierarchyFixture; dev = seedPrincipal(RoleDeveloper), in
// nothing; "third" is an account nobody from the primary side is in; site rows are payloads, not stored)
func TestTheEngineReadsTheAccountARowRecords(t *testing.T)
//   a stored site under "client": ("client", true, nil), whichever spelling of the account and of the id is
//   stored or asked. A site with no accountId: ("", true, nil). No such row, and a kind that records no
//   account (v1:cluster:node): ("", false, nil). Called on a context whose request memo has resolved nothing,
//   it leaves the memo unresolved (take the memo off the context the test built and require its scope nil).
func TestAnOutsideAuthorsAutomationIsNotHandedAClientsRow(t *testing.T)
//   AuthoredTriggerAllowed(ctx, dev, "b1", "v1:platform:site", id, payload): false for a site under "third",
//   true for one under "self", true for one with no accountId. For primary-owner (in "client"): true for a
//   site under "client", false under "third".
func TestAnAutomationOfAClientAccountKeepsReceivingItsRows(t *testing.T)
//   a v1:authoring:bundle row "b2" owned by dev and recorded under "third" (seedRowIn): the gate for
//   (dev, "b2") admits a site under "third" and still refuses one under "other".
func TestAResolverNamesTheAccountOfAGeneratedAutomation(t *testing.T)
//   e.SetAuthoredAccountResolver("t", func(_ context.Context, owner, bundle string) (string, bool) { ... })
//   answering ("third", true) for "b3" only: (dev, "b3") admits "third"; (dev, "b1") does not; a second
//   registration under "t" replaces the first.
func TestAClientsOwnMembersAutomationIsUntouched(t *testing.T)
//   owner "member" (a viewer row): true for a site under "third", "other" and "self". What main does.
func TestAnOwnRowFiresItsOwnersAutomation(t *testing.T)
//   a v1:notes:note payload under "third" naming dev as owner: true for dev, false for own2.
func TestTheTriggerGateReadsAtMostOncePerWindowPerOwner(t *testing.T)
//   200 calls for (dev, "b2") and a site under "third", with a bun.QueryHook counting statements that name
//   v1:identity:user, v1:identity:groupMembership or v1:authoring:bundle: each is read once, not 200 times.
//   200 calls for a site with no accountId read nothing at all.
func TestBeingAddedOpensTheGateOnAnotherReplica(t *testing.T)
//   livenessEngines: the gate on B refuses (dev, "b1") a site under "client"; the owner places dev through
//   A; polling every 100ms, the gate on B admits within 5 seconds; removed through A, it refuses again.

// component/automations/authored_trigger_gate_test.go (no database; the package's scheduler fixture)
func TestAnEventTheGateRefusesBindsNothingAndRunsNothing(t *testing.T)
//   a scheduler with TriggerGate returning false and a Run that records calls: an event matching the trigger
//   runs nothing, and the gate was called with the construct's owner and bundle id and the event. With the
//   gate returning true it runs once. With a nil gate it runs once (every existing test).
func TestARemoteEventNeverReachesTheGate(t *testing.T)
func TestAScheduledFiringIsNotGated(t *testing.T)

// test/clustere2e/authored_trigger_boundary_db_test.go (two nodes over one Postgres, as email_rule_firing)
func TestAnEventFiresAnOutsideAuthorsAutomationOnlyForRowsTheyMayRead(t *testing.T)
//   dev (developer, in nothing) arms an automation on node.created of a kind the fixture can create as a
//   client's member and as a primary person (the kind email_rule_firing uses for its trigger). A row created
//   under the client account on node A and one under "self" on node B: the automation ran once, for the
//   second, on node B, and its run was claimed once across the two nodes (the runner's claim, as that file
//   asserts it). With the bundle's stored row recorded under the client account it runs for both, once each.
//   The same automation armed by a client's own member runs for the row under that client's account.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 ./component/automations/`, and with a database `go test -count=1 -run 'AccountARowRecords|Automation|TriggerGate|AnotherReplica|Resolver|OwnRowFires|Boundary' ./component/memql/` and `go test -count=1 -run 'Authored|EmailRule' ./test/clustere2e/`. Expected: PASS, every existing authored-scheduler test unedited (a nil gate is today's behaviour).
- [ ] **Step 5: Commit.**

## Task B8: A leaver's rows, when some are in an account the owner is not in

`transferRowOwnership` (`integrations/identity/ownership_transfer.go:72`) is a
cluster-owner action that gives every row one person owns to another. It writes each
row with internal origin under the caller (`reassignRow`, :317), and its loop returns
on the first row that fails (:125). After Task B3 a row recorded under a client account
the cluster owner is not in is refused, so a whole-user transfer would stop half way,
with the rows before it moved and no audit entry.

**Files:**
- Modify: `integrations/identity/ownership_transfer.go` (`handleTransferRowOwnership`, `rowsOwnedBy`, `auditTransfer`, `transferResult`)
- Test: `integrations/identity/ownership_transfer_boundary_db_test.go` (create), `integrations/identity/ownership_transfer_test.go` (one test added)

**Interfaces:**
- Consumes: `(*MemQLEngine).ClientBoundaryWriteRefusal` (Task B3), through a local
  interface asserted on `i.engine`. An engine that does not implement it skips nothing,
  which is today's behaviour.
- Produces: the result payload gains `skipped`, a list of `{concept, rowId, reason}`,
  beside `moved` and `rows`, which keep their meaning.

**Rules.**

- `rowsOwnedBy` already decodes the newest version of each row it returns. It now
  returns that payload with the id.
- Before `reassignRow`, the handler asks `ClientBoundaryWriteRefusal(ctx, concept, rowId, payload)`.
  A refusal does not fail the call: the row is appended to `skipped` with the reason
  `client_account` and the loop goes on. Nothing is written for it.
- Any OTHER failure of `reassignRow` still fails the call as today. The boundary's
  refusal is the only one that is skipped, and it is asked before the write, so a
  failure after it is never mistaken for one.
- The audit entry is written once, after the loop, as today. Its detail gains
  `skippedCount` and `skipped` (the same list) and `skippedReason`:
  "recorded under a client account the person who ran the transfer is not in". Its
  outcome stays `success`: what could be moved was.
- The reply's sentence, where the builtin's caller shows one, names both counts.
- The operator credential is not judged, so it skips nothing.
- **A row the engine did not move is not reported as moved** (a defect that predates
  this plan, confirmed by Task A3:
  `TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner`, `component/memql`).
  `executeWrite` puts the stored owner back on every write to an existing
  `organizationOwnedConcept` row that records an account (`organizationRestore`,
  `executor_mutation.go` about :1047, applied about :1306; no writer is allowed past it,
  `TestNobodyChangesTheOwnerOfAnOrganizationRow`). `reassignRow` writes through that path, so today the
  transfer counts a site, a package or a campaign of an account as moved while its
  stored owner is unchanged, and its audit entry lists it. That is NOT fixed here, and it
  is not a defect to fix: nothing changes the owner of an organization's row, and how
  ownership of a built thing should move is the owner's decision (Task B16 puts it to
  him). The handler only stops claiming a move that did not happen. After
  `reassignRow` returns nil for a row whose stored payload records an account, the
  handler reads the row's newest version again and compares its owner field, bare, with
  the heir. A row that still names the leaver is left out of `moved` and `rows` and
  appended to `skipped` with the reason `owner_kept`. The audit detail gains
  `keptCount`, and its `skippedReason` sentence names both reasons when both occurred.
- **Known and left as it is.** The same report shows a second failure that predates
  this plan: an organization-owned row with NO account refuses the transfer's write
  (`organization_required: attribute this existing record before changing it`), and
  because any failure other than the boundary's still fails the call, a leaver who owns
  such a row stops the transfer where it stands. Rows with no account are outside this
  step. The fixtures below avoid it; Task B16 lists it for the owner.

- [ ] **Step 0: Read what Task A3 found** (`task-A3-report.md` in the plan's workspace,
  "What the whole-user transfer does today"), and its test, which shows how to
  reproduce the write: `integrations/identity` has no database harness of its own.
- [ ] **Step 1: Write the failing tests.** `integrations/identity` has no database
  harness today (Task A3 could not boot an engine there). Build one for this file the
  way `integrations/accounts/accounts_db_test.go` builds its engine over a test
  database, and construct the integration over it; if the integration cannot be built
  over a real engine from a test in its own package, say so and stop: do not move the
  tests to a package that cannot call `handleTransferRowOwnership`. `leaver` owns a note
  and a `v1:library:folder` under `self` (two kinds the engine's owner restore does not
  touch), and a site and a note under `acme`; `owner` is the cluster owner, in nothing;
  `heir` is an active person.

```go
func TestATransferMovesWhatItMayAndListsWhatItSkipped(t *testing.T)
//   owner runs transferRowOwnership(leaver -> heir): no error. The two rows under "self" name heir. The two
//   under "acme" still name leaver (the note too: it is leaver's own row, not the caller's). The answer has
//   moved 2, rows naming those two, and skipped naming the two under "acme" with reason "client_account".
func TestTheAuditEntrySaysWhatWasLeftAndWhy(t *testing.T)
//   one v1:identity:auditEvent with action row_ownership_transferred, outcome success, detail rowCount 2,
//   skippedCount 2 and the reason sentence.
func TestAnOwnerInTheAccountMovesItsRowsToo(t *testing.T)
//   owner2 is "acme"'s owner (dbtest.SeedClientAccount): the same transfer skips none for the boundary. The
//   note under "acme" names heir. The site under "acme" still names leaver and is listed as kept (next test).
func TestARowTheEngineKeptIsReportedAsNotMoved(t *testing.T)
//   the same transfer by owner2, with one more site of leaver's under "self": both sites still name leaver in
//   the store (a row under "self" records an account too), so the answer does not count them in moved, does
//   not list them in rows, lists them in skipped with reason "owner_kept", and the audit detail has
//   keptCount 2. A row is counted by what the store holds after the write, never by what was attempted.
func TestAFailureThatIsNotTheBoundaryStillFails(t *testing.T)
//   an engine stub whose reassign fails with another error: the call returns that error, as today.
func TestTheOperatorCredentialSkipsNothing(t *testing.T)
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run**, with a database, `go test -count=1 ./integrations/identity/`. Expected: PASS, the twelve existing tests of `ownership_transfer_test.go` unedited.
- [ ] **Step 5: Commit.**

## Task B9: Work the server does in a row owner's name

Nothing changes a row's owner (Push A as fixed; `TestNobodyChangesTheOwnerOfAnOrganizationRow`).
So a site, a package, a pipeline, a campaign or a rule can name, as its owner, a primary
person the account has removed, or one nobody has placed yet. That is a normal state.
The server keeps working for such a row in its owner's name
(`auth.ContextWithUserActor`, `automations.AuthorContext`), and after Tasks B2 and B3
that borrowed person is judged by their stored role and refused the account's rows.

**The rule.** Wherever the server acts for a row of an account under that row's owner's
borrowed authority, the borrow is marked as unattended work for the row's account:
built kinds and record kinds alike. The person, in their own session, reads none of it
(`TestARecordAPersonMadeInAClientAccountIsNotTheirOwnRow`, Task B2). What is NOT marked
is a person's own wish: work that exists because one person asked for it for
themselves, which is judged as that person.

**Every site.** Read at `910577f93`. Rows 1 to 21 are the five components this plan
walked; rows 22 to 34 are what matters in the audit of every other place the server
acts as a person (`borrowed-authority-audit.md` in the plan's workspace, about 150
sites), read again for this rule: a site the audit passed because the borrowed person
was "the current owner of a built row" is now marked. The sites not listed stop
nothing: the row borrowed for is the borrowed person's own row (work
goals, runs and steps, Library files, notes, authoring bundles, send receipts: the
own-row arm of Task B1), or belongs to the cluster. "Stops" is what happens after Task
B3, without a mark, when the borrowed person is primary staff and not in the row's
account.

| # | Site | Who is borrowed | Stops? | Decision and the account's source |
|---|------|-----------------|--------|-----------------------------------|
| 1 | `pipelinerun/store_dsl.go` `UpdateRun`, twelve callers (`driver.go:2436`, `:2463`; `lease.go:310`, `:495`; `cancel.go:123`, `:165`; `checkrun.go:337`; `open.go:475`; `maintenance.go:113`; `selection_facts.go:234`, `:286`; `independent_review.go:153`) | The run's owner, who is its pipeline's owner (`open.go:347` copies it, the one place a run's owner is set) | Yes: the run cannot be concluded, recovered or cancelled, and stays open for good | MARK. The run's `AccountID`, on the run the caller holds or the one the store's fence reads |
| 2 | `pipelinerun/open.go:400`, `:437` (`CreateRun`) | The pipeline's owner | Yes: the new run row is refused, so the pipeline opens no run | MARK. `run.AccountID`, copied from the pipeline row |
| 3 | `UpdatePipeline` by the server: `poll.go:310`, `timings.go:75`, `connect.go:172`, `:194`, `:386`, `channels.go:228` | The pipeline's owner | Yes: heads and timings are not saved | MARK. The pipeline row's `AccountID` |
| 4 | The driver's other borrows: `notify.go:301` (a channel by name), `:366` and `secrets.go:50` (secrets), `notify.go:636` (file names), `report.go:39`, `repository_change.go:290`, `maintenance.go:86`, `repository_cleanup.go:21`, `run_detail.go:48` | The pipeline's or the run's owner | The channel read does (no notification is sent). The others read the cluster's rows or the owner's own | MARK all of them, through the one borrow. `dr.p.AccountID` or the run's |
| 5 | The retention passes: `artifact_retention_schedule.go:167` (run read at `:184`); `artifact_retention_legacy.go:212` (run read at `:305`), `:74`; `artifact_retention.go:94` | The work run's owner, who is the run's owner | Yes: the run is read as its owner, comes back empty, and its files are never retired | MARK. The run's account is not in hand: the engine reads it (`RecordedAccountOfRow(ctx, "v1:pipelines:run", runID)`), one row per visit of the sweep |
| 6 | `pipelinerun/qualification.go:414` | The package's owner | Yes: the package is read as its owner and comes back empty | MARK. The qualification's pipeline row, `p.AccountID` |
| 7 | `CreatePipeline` (`connect.go:177`, `qualification.go:390`), `CreateChannel`, the channel reads of `channels.go:95`, `:138`, `:204` | The CALLER, for a row they file in their own name | It should: a person outside the account must not connect a pipeline or make a channel in it | A PERSON'S WISH. Not marked |
| 8 | `packages/autodeploy.go:219` (`startAutoRun`) | The package's owner | Yes: the live-run check, the opening and the deploy are refused, so automatic deploys stop | MARK. `pkg["accountId"]`, on the package row the feed read |
| 9 | `packages/store.go:306` (`openDeployment`) | The package's owner | Yes: a deploy started by somebody in the account cannot open its record | MARK. The account on the deployment seed (add it to the seed from the package row the starting caller resolved, if it is not there) |
| 10 | `packages/credentials.go:171`, `source_connections.go:114` | The package's owner | No: a source credential and a connection belong to the cluster and never change owner | Unmarked. A package keeps fetching under its owner's credential |
| 11 | `packages/sweep.go:179`, `emailstats/rollup.go:454` | Nobody: the maintenance actor | No | - |
| 12 | `campaigns/worker.go:630` (the drain), `schedule.go:100`, `worker.go:1246` (`failJob`) | The campaign's owner. The job records `campaign.OwnerUserID` (`capabilities.go:283`), whoever pressed Send | Yes: the client's own people could not send a campaign whose owner is outside ("campaign is not readable as its recorded owner; refusing to send", `worker.go:640`) | MARK. `job.CampaignAccountID` |
| 13 | `campaigns/series.go:299`, `journey.go:168`, `:307`, `journey_retry.go:174`, `email_link_store.go:75` | The series' campaign's owner, the journey's owner | Yes: the series and the journey stop advancing | MARK. `campaign.AccountID`, `j.AccountID` |
| 14 | `campaigns/newsletter.go:742` (the welcome) | The signup's owner, who is the site's owner | Yes: the binding and the site read as empty and the welcome is settled `blocked` | MARK. The signup row's `accountId` |
| 15 | `campaigns/tracking.go:226` (`TrackingHandler.record`) | The owner recorded on the send job | Yes: opens and clicks stop being counted | MARK. The account read off the same job row (`CampaignOwnerAndAccountForSend`) |
| 16 | `campaigns/unsubscribe.go:179`, `:221` (`unsubscribeMailbox`, also from `email_links.go:284`), `email_links.go:121` | The owner signed into the link | The recipient's row is not found: the page says the link is not valid, or the opt-out is recorded for the mailbox and not on the recipient | MARK. The account signed into the link. A legacy `u2` link carries none: LIMIT |
| 17 | `campaigns/azure_feedback.go:93` | The delivery's owner | Yes | Marked in Task B4; it moves behind the component's one borrow here |
| 18 | `campaigns/feedback_ingest.go:269` | The owner recorded on the send job | Not today (the consent event it files names no account) | MARK all the same, with the account the same job read answers |
| 19 | `campaigns/deferred_send.go:36` | The deferred delivery's owner | Yes | MARK when the delivery names the built thing it came from (an `emailRuleId`): the row's account is on the scanned row. A PERSON'S WISH when it names none: a send one person made by hand, retried as that person, not marked |
| 20 | `campaigns/send_row.go:745` | The delivery's owner | No: their own send receipt (`v1:campaigns:singleSendReceipt`, an own-row kind) | Marked through the one borrow like the rest; nothing changes |
| 21 | `emailrules/fire.go:139` (`Fire`, under `AuthorContext`), `breaker_pause.go:67` | The rule's owner, who turned it on (only its owner may arm it) | Yes: every firing answers `emailrules: rule "<id>" is gone; retire its construct` and the rule goes on saying active | MARK. The automation holds only the rule's id: the engine reads the rule's account, one row per firing |
| 22 | `app/transport_shopper_surface.go:73`, `transport_access_surface.go:120`, `transport_calls_surface.go:113` | The site's owner, as the edge stamped it | Yes, before anything else: the site's own row is not readable as its owner, so every shopper form, access code and call on that deployable answers as if there were no site | MARK. Only the site's id is in hand: the plain read is tried first; when it is empty the engine reads the site's account (one row) and the site is read again under the mark |
| 23 | `component/server/shopper_handler.go:247`, `access_handler.go:879` | The site's owner | - | Marked on `main` (Task A4) |
| 24 | `integrations/siteaccess/store.go:196` (`asOwner`) | The site's owner | Yes: a code's session and its calls are refused | MARK. The site the caller of `asOwner` holds |
| 25 | `integrations/calls/store.go:148` and every `writeAs`, `readAs`, `rowsAs`, `bookingsAs`, `policyContext` caller; `media_signal_store.go:131` | The site's owner (a room names the same person) | Yes: every NEW calls row is refused (a key, a room, a booking, a session, the media state), so no call starts. Reads and edits of the owner's own rows pass | MARK in the store's one borrow. The site's account, from the site the calls surface holds; on the media routes, which hold only the room, the engine reads it once per room |
| 26 | `integrations/shopify/compliance.go:1481` | The store's owner | No: what it files is the owner's own, in their own account | - |
| 27 | `packs/wholesalepack/entitlement.go:640` (`asMerchant`, callers `entitlement.go:359`, `links.go:160`, `email.go:1077`, `acceptance.go:111`), `email.go:499` (`asStoreMerchant`), `documents.go:137`, `buyers.go:130` | The application's owner, or the site's | Yes: an approval tags the buyer at Shopify and then records no entitlement; no terms link is minted; the client's staff see a refusal that names somebody else | MARK. `app["accountId"]`, or the `accountId` of the site row in hand |
| 28 | `packs/reviewspack/erase.go:162`, `due.go:172`, `request.go:501` | The request's owner, or the site's | Yes: a request is not issued; an erasure returns before both redactions and the reviewer's data stays | MARK. `request["accountId"]`, `site["accountId"]` |
| 29 | `packs/wholesalepack/backfill.go:236` (`backfillRun.tie`) | The application's owner, in a tool a person runs | Yes: the application is reported as not tied | LIMIT |
| 30 | Journal writes of a work run: `component/workjournal/journal.go` (nine sites), `component/automations/journal.go:416`, `integrations/work/store.go:96`, `integrations/workbench/workspace_store.go:254`, `integrations/agent/worker/app_session_delegate.go:420`, `:539`, `app/procedure_*` | The work run's or the goal's owner | Only when the GOAL records a client account, which happens when the call that opened it stated one. Then every new step, model call, observation and workspace is refused | A PERSON'S WISH. LIMIT, stated |
| 31 | `component/automations/authored_scheduler.go:471` (`runUnderAuthor`), `before_write_authored.go:33` | The author of the bundle | Yes: a person's own authored automation reads nothing of a client account they are not in, and its writes there are refused. An email rule is row 21 | A PERSON'S WISH. Refused on purpose |
| 32 | `integrations/sitepreview/order.go:106` | The preview grant's owner, the person running the exercise | Yes: the "order arrived" observation is refused | A PERSON'S WISH. Refused on purpose |
| 33 | Tool work: `app/procedure_dispatch.go:469`, `procedure_machine_dispatch.go:298`, `procedure_app_fallback.go:119`, `procedure_workbench_dispatch.go:159`, `integrations/agents/integration.go:670`, `integrations/agent/streaming.go:1599`, `integrations/agent/worker/integration.go:790` | The goal's or the run's owner, or the agent's | Yes: it stops at the rows of a client account that person is not in | A PERSON'S WISH. Refused on purpose |
| 34 | `integrations/library/share.go:320`, `:388` | Each recipient of a share | Half way | Task B10 |

A row added later (the matrix of Task B15 may find one) takes the next number and the
same answers, and is decided by the rule: the row's own work is marked through its
component's one borrow; a person's wish is not, and gets its test and its line in Task
B16.

**Where the line falls, component by component.**

- **Pipelines.** Everything the opener, the driver, the poll, the lease sweep, the
  notifier and retention do for a pipeline or a run is the row's own work. So is a write
  in the row owner's name that a person asked for (a re-run, a cancel, attaching a
  channel): that person was judged first, by their own read of the row in their own
  session. A person's wish is a row they file in their own name: connecting a pipeline,
  making a channel.
- **Packages.** The feed's automatic deploy and a deployment's opening record are the
  package's own work. A manual deploy runs in the session of the person who asked, and
  is judged as them; only the opening record is written in the owner's name.
- **Email.** A campaign's job, a series, a journey, a rule's firing and its mail, a
  newsletter's welcome, the links in mail already sent and a provider's feedback are the
  row's own work. A person's wish is a single send made by hand: its delivery names the
  person who sent it, and its retry after a rate limit is theirs. A campaign's job is
  NOT a person's wish, although a person pressed Send: the job names the campaign's
  owner, not who pressed, and the press was judged then. So a send the outside owner
  queued or scheduled before the account removed them cannot be told apart from one the
  client's own people queued, and goes out.
- **Storefronts, access codes, calls, wholesale, reviews.** A member of the public or
  the store's own staff is on the other end; all of it is the row's own work. The
  wholesale backfill is a tool one person runs.
- **Work, agents, procedures, authored automations, the site preview.** A person's own.

**Files:**
- Modify: `component/pipelinerun/store_dsl.go` (new `ownerContext`, `ownerWrite`, `ownerRead`, `fenceRunWrite`, `UpdateRun`, `CreateRun`, `UpdatePipeline`, new `runWriteContext`), and every borrow in `cancel.go`, `lease.go`, `notify.go`, `secrets.go`, `report.go`, `repository_change.go`, `repository_cleanup.go`, `maintenance.go`, `qualification.go`, `artifact_retention.go`, `artifact_retention_schedule.go`, `artifact_retention_legacy.go`
- Modify: `component/packages/store.go` (new `ownerContext`, `openDeployment`, `deploymentSeed`), `component/packages/autodeploy.go` (`startAutoRun`)
- Modify: `component/campaigns/worker.go` (`ownerActorContext` gains the account), `unsubscribe.go` (its twin at :267 and both borrows), and every caller: `schedule.go`, `series.go`, `journey.go`, `journey_retry.go`, `email_link_store.go`, `email_links.go`, `newsletter.go`, `tracking.go`, `feedback_ingest.go`, `deferred_send.go`, `send_row.go`, `azure_feedback.go`
- Modify: `component/emailrules/fire.go` (`Firer`, `Fire`, new `ruleContext`, the file header's note on the actor), `breaker_pause.go` (`recordBreakerPause`), `integration.go` (`firer`, `Bind`)
- Create: `app/transport_site_owner.go` (`readSiteAsOwner`); modify `app/transport_shopper_surface.go`, `transport_access_surface.go`, `transport_calls_surface.go`
- Modify: `integrations/siteaccess/store.go` (`asOwner` and its callers), `integrations/calls/store.go` (the one borrow behind `writeAs`, `readAs`, `rowsAs`, `bookingsAs`, `policyContext`), `integrations/calls/media_signal_store.go` (`saveMediaSignals`)
- Modify: `packs/wholesalepack/entitlement.go` (new `merchantContext`, `asMerchant`), `email.go` (`asStoreMerchant`), `documents.go`, `buyers.go`; `packs/reviewspack/request.go` (new `merchantContext`), `erase.go`, `due.go`
- Modify: `component/auth/unattended.go` (the doc comment of `ContextWithUnattendedAccount`), `unattended_callers_test.go` (rewritten)
- Test: `client_boundary_db_test.go` (create) in `component/pipelinerun`, `component/packages`, `component/campaigns`, `component/emailrules`, `integrations/calls`, `integrations/siteaccess`, `packs/wholesalepack`, `packs/reviewspack`; `app/transport_site_owner_db_test.go` (create); `component/memql/client_boundary_writes_db_test.go` (one test added)

**Interfaces:**
- Consumes: Task B1 (who is judged; the mark belongs to one borrow), Task B2 (a
  request's scope is memoised per mark), Task B3 (the write rules, with the marked
  account exempt from the role test), Task B4 (a decision about an account the context
  is marked for is the one `main` gives), Task B7 (`RecordedAccountOfRow`,
  `SetAuthoredAccountResolver`, `AuthoredTriggerAllowed`), `dbtest.SeedClientAccount`.
- Produces: nothing exported from the engine. One unexported borrow per component,
  below.

**Rules.**

- **One borrow per component, in one file, and it is the only place the component
  marks.** Each component named in the table gets one small unexported function that
  makes the borrow and the mark in one call, in that order (the mark holds only for the
  person the context carried when it was set, Task B1):

  | Component | File | The function |
  |---|---|---|
  | `component/pipelinerun` | `store_dsl.go` | `ownerContext(ctx, owner, account string) context.Context` |
  | `component/packages` | `store.go` | `ownerContext(ctx, owner, account string) context.Context` |
  | `component/campaigns` | `worker.go` | `ownerActorContext(ctx, ownerUserID, account string) context.Context` (the existing function, with the account added; the twin in `unsubscribe.go:267` delegates) |
  | `component/emailrules` | `fire.go` | `ruleContext(ctx context.Context, account string) context.Context` (the context already carries the author) |
  | `app` | `transport_site_owner.go` | `readSiteAsOwner` (below) |
  | `integrations/siteaccess` | `store.go` | `asOwner(ctx, owner, account string) (context.Context, bool)` |
  | `integrations/calls` | `store.go` | `ownerContext(ctx, owner, account string) context.Context` |
  | `packs/wholesalepack` | `entitlement.go` | `merchantContext(ctx, owner, account string) context.Context` |
  | `packs/reviewspack` | `request.go` | `merchantContext(ctx, owner, account string) context.Context` |

  Each is `auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, owner), account)`,
  keeping whatever the component does today for a blank owner. A blank account marks
  nothing, which is how a caller says "this borrow is a person's wish": it passes `""`,
  and the function's comment lists which callers do and why. The function's doc comment
  is the component's record: every caller, the row it acts for, and where its account
  comes from.
- **The gate keeps a flat list, and counts.** `unattended_callers_test.go` is rewritten
  on `go/parser` (a call hidden behind a `//` earlier on its line, a URL in a string for
  one, is no longer missed; the old line filter is the defect the review found). Its
  list is one entry per file that calls `auth.ContextWithUnattendedAccount`:
  `{file, helper, calls, why}`. It fails when a file not on the list calls the mark,
  and when the number of call sites of `helper(` in that file's directory, outside
  tests, is not `calls`. So a component has ONE listed file, and a new caller of its
  borrow still trips the gate: whoever adds it decides whether it is the row's own work,
  writes the reason in the borrow's comment and raises the count in the same commit.
  The test's comment says what it does not see: the function taken as a value and not
  called. The entries after this task: the definition; `component/server/shopper_handler.go`
  and `access_handler.go` (no helper: one direct call each, as on `main`); the nine
  files of the table above. `component/campaigns/azure_feedback.go`, listed by Task B4,
  leaves the list: its mark moves behind `ownerActorContext`. The implementer fills in
  each `calls` with the number the code ends with and lists the callers in the commit.
  The doc comment of `ContextWithUnattendedAccount` says who marks (by component, each
  with its reason) and who does not, on purpose (the rows of the table marked "a
  person's wish", and the wholesale backfill). The commit message says, in one
  sentence, that the gate's own text asks for the owner's decision on every new caller,
  that the controller made these for him, and that they are reported to him.
- **The account is the server's own word.** It is read off a row in the same call or
  carried inside a link this server signed, never taken from the request. Where the
  code holds only an id, the engine reads the account itself (`RecordedAccountOfRow`,
  Task B7): for an email rule's firing (one row per firing), for a retention visit (one
  row per visit), for the first media-signalling row of a room (one row per room), and
  for a site whose plain read came back empty (below).
- **Pipelines.** `ownerWrite` and `ownerRead` take the row's account and borrow through
  `ownerContext`; `CreateRun`, `UpdateRun`, `UpdatePipeline` and the channel read of
  the notifier pass it. For `UpdateRun` the account reaches the borrow on a context key
  private to the package: `fenceRunWrite` puts the run's `AccountID` there when it reads
  the run itself, and the three callers that fence with a run they hold
  (`cancel.go:164`, `lease.go:309`, `lease.go:352`) call the new
  `runWriteContext(ctx, r Run)`, which is the fence they set today plus that key. No
  signature of `Store` changes that a caller outside the package sees for `UpdateRun`,
  so the two test stores (`fakes_test.go:675`, `driver_recovery_test.go:23`) are not
  edited for it. The driver's direct borrows (row 4) call `ownerContext` with the
  pipeline's account. A retention visit reads the work run as its owner (the owner's
  own row), then asks the engine for the run's account before it reads the run. The
  rows a person files in their own name (row 7) pass `""`. The comment on `ownerWrite`
  ("NOT MARKED AS UNATTENDED WORK") is rewritten for all of this.
- **Packages.** `startAutoRun` borrows through `ownerContext` with the package row's
  account, and everything it then does (the live-run check, the opening, the deploy,
  the heartbeats) inherits the mark, because the actor does not change. `openDeployment`
  borrows through it with the account on the seed. `credentials.go` and
  `source_connections.go` are not touched.
- **Email.** `ownerActorContext` takes the account. Each caller passes the account of
  the row it acts for (the table says which), and `deferred_send.go` passes `""` for a
  delivery that names no built thing it came from. The bounce record of Task B4 passes
  `report.AccountID` through the same function.
- **An email rule** (ruled). Three things keep it running:
  - **The event still reaches it.** `Bind` registers, through a one-method interface
    asserted on the engine as it already asserts `pauseListenerEngine`,
    `SetAuthoredAccountResolver(IntegrationName, ...)`: for a bundle of a rule
    (`RuleOfBundle`, read as the bundle's owner, whose own row it is) it answers the
    account the rule's row records, and `ok` false for any other bundle.
  - **The firing is marked.** `Firer` gains
    `WithRuleAccount(func(ctx context.Context, ruleID string) (string, error))`, wired
    in `firer()` to `RecordedAccountOfRow(ctx, "v1:campaigns:emailRule", ruleID)`.
    `Fire` begins with `ctx = ruleContext(ctx, account)`; a blank account, no reader, or
    a read that failed (logged at Warn) marks nothing and the firing goes on as its
    author, exactly as today.
  - **The breaker's record is marked.** `recordBreakerPause` reads the bundle as its
    owner as today, and once it has the rule's id wraps `ownerCtx` the same way.
  An engine that does not implement the two methods (the package's unit-test engines)
  registers nothing and marks nothing. `fire.go`'s header says the firing runs under
  `AuthorContext` and is NOT the system actor. That stays true: the package still never
  acts as the cluster. Add to it what the engine reads for it and why.
- **The three public surfaces.** Each reads the site as the owner the edge stamped, and
  holds nothing but the site's id and that owner. `readSiteAsOwner` runs the read each
  surface makes today, on the plain borrowed context first: for a site whose owner is in
  its account, or is somebody the boundary does not judge, nothing changes and nothing
  more is read. When it comes back empty, the site may still be that person's: the
  engine reads the site's account, the borrow is marked with it, and the read is made
  again. Then the row's owner must equal the stamped owner, bare, or the answer is "no
  site": under a mark the account's own arm could admit somebody who is not its owner,
  and the stamp is a pointer, not a credential. The calls and access surfaces already
  make that comparison; the shopper surface gains it. Cost: two more reads (one row by
  id, and the site again) for a site whose owner is outside its account and for a site
  that does not exist or a stamp that names the wrong person, which the edge's rate
  limits bound; none otherwise.
- **Access codes and calls.** `asOwner` takes the account of the site its caller holds.
  The calls store makes every borrow through `ownerContext`; the site's account reaches
  it the way the site's owner does (the site the calls surface hands the service;
  `server.CallsSite` carries it), and no signature that takes an owner is left without
  the account beside it. On the media routes, which authenticate a media token and hold
  only the room row (`SiteID`, `OwnerUserID`, no account), `saveMediaSignals` asks the
  engine for the site's account on the FIRST save of a room's journal only
  (`j.Version.IsZero()`, the one write that files a new row), through a one-method
  interface on the engine the store holds; a store whose engine does not implement it,
  a site with no account and a read that failed (logged) mark nothing. This was ruled
  "repoint when the site's current owner is in hand, else mark": it is not in hand
  there, and a room's owner IS the site's owner now that nothing changes owner.
- **Wholesale and reviews.** `asMerchant` and `asStoreMerchant` borrow through
  `merchantContext` with the application's or the site's `accountId`; so do
  `documents.go:137` and `buyers.go:130`, with the site in hand. The acceptance path is
  reached through a shopper's form, whose own mark was set for the SITE's owner; since
  the mark belongs to one borrow it does not cover another person, and the pack's own
  mark is what does. In reviews `erase.go:162`, `due.go:172` and `request.go:501` borrow
  through `merchantContext` with the request's or the site's `accountId`. The order of
  the two redactions in `eraseReviewer` is NOT changed in this work.
- **What a mark does not do.** It changes nobody's ownership, and it does not make the
  owner a reader: the same person in their own session reads none of it.
- **A mark added inside a request.** A builtin's handler shares the account memo of the
  request that called it. The reads that follow a mark added there see the marked
  account because Task B2 memoises the request's scope per mark.
  `TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount` is the test that fails if that is
  missing, so it must fire through the builtin (a call the engine executes), not only
  through `Fire` called directly.

**A person's wish** (no code; Task B16 writes each down).

- A single send made by hand, retried after a rate limit, is not sent once the person
  who made it is no longer in the account (row 19). Two tests state it.
- A person's own authored automation, other than an email rule (row 31): it reads
  nothing of a client account its author is not in, its writes there are refused, and
  its breaker pauses it. Task B7 already keeps that account's rows out of its
  arguments.
- The site preview's order observation (row 32), and agent, procedure and app-session
  tool work (row 33).
- Work a primary person started while acting in a client account stops after they leave
  it (row 30). A goal records a client account only when the call that opened it STATED
  one: an automation fired by a client's row, or a forwarded stated account. Edits of
  its run pass (the run is its owner's own row); every new step, model call,
  observation and workspace is refused by placement. One test pins it.

**Limits** (no code; stated, tested where a test is cheap, written down in Task B16).

- **What only a row's owner can do stays the owner's**, and the owner may be outside the
  account. Nothing here widens it. Found by searching for a comparison of the row's
  owner with the caller that the account's grant does not cover:
  - turning an email rule on, or off and on again (`emailrules/activate.go:155`: "cannot
    arm a rule owned by ..."). Arming is also open only to a cluster role that may author
    (`activate.go:143`), so a client's own member never arms one;
  - a pipeline's owner-keyed lists (`pipelinesForOwner`, `pipelineChannelsForOwner`,
    `pipelineDirectory`, `dsl/pipelines/queries.memql`), and its fleet steps, which run
    on its owner's machines;
  - connecting or changing a package's source: the credential and the connection are
    its owner's and never change owner (`packagesForSourceRegistration`,
    `dsl/platform/queries.memql`);
  - a calls deployable's paid keys, which are keyed on the site's owner
    (`docs/public/operate/calls.md`).
  The account's people edit such a row through the account and cannot do these. A step
  of this task repeats the search and adds what it finds to this list.
- **A rule keeps running in its owner's name.** The mark keeps it sending after its
  owner leaves the account. Nobody else can turn it off and on.
- **A campaign send the outside owner queued themselves still goes out** (above).
- **The wholesale backfill** (row 29) reports an application whose owner is outside its
  account as not tied. It already reports what it leaves.
- **A legacy `u2` unsubscribe link** signed by a person who is not in the recipient's
  account does not record the opt-out (row 16): it carries neither its account nor the
  address digest and resolves both from the recipient, read as its signer.

**Seen on the way, not changed, put to the owner in Task B16.** If the request's
rewrite in `eraseReviewer` fails for any reason, the function returns before both
redactions (`erase.go:166` to `:181`) and the reviewer's data stays in the database.
That predates this plan.

- [ ] **Step 1: Write the failing tests.** Each package's own database harness
  (`dbEngine` in `component/pipelinerun/store_db_test.go`; the harness of
  `component/campaigns/email_pages_org_db_test.go`; of
  `component/emailrules/firing_gate_db_test.go`; of the existing `_db_test.go` files in
  `component/packages`, `integrations/calls`, `integrations/siteaccess` and the two
  packs). In each: `dev` is a user row with role `developer`, in no account; `acme` is
  `dbtest.SeedClientAccount(t, db, "acme-<suffix>", "Acme", clientOwner, "app:email", "app:pipelines", "app:deployables")`
  with `clientOwner` a `viewer` row; rows that name `dev` under `acme` are planted
  directly, the way each harness plants rows. That is the state this task is about: a
  built row of `acme` whose owner is a primary person `acme` does not count. Every test
  of a marked path has two halves: the work is done; and the same call with the account
  passed as `""`, which is the mark removed by hand, is refused.

```go
// component/pipelinerun/client_boundary_db_test.go
func TestAPipelineOpensAndFinishesARunWhenItsOwnerIsNotInTheAccount(t *testing.T)
//   a pipeline and a channel under acme that name dev. Open for one commit: a run is stored under acme, naming
//   dev (open.go:347). The driver's guarded write, a lease recovery, a cancel asked by a person cancel.go
//   admits (read cancel.go:46 for who that is) and Store.UpdateRun(..., RunPatch{Status, Conclusion,
//   FinishedAt}) all succeed and the stored run is completed. The poll's UpdatePipeline stores the head. The
//   notifier's channel read (notify.go:301) finds the channel. The same writes through engine.Execute under
//   auth.ContextWithInternalOrigin(auth.ContextWithUserActor(ctx, dev)) are refused.
func TestTheFilesOfARunAreRetiredWhenItsOwnerIsNotInTheAccount(t *testing.T)
//   with artifact_retention_db_test.go's fixture, the finished run under acme naming dev: the pass retires
//   the file, and the engine read one run row for it (a bun.QueryHook on statements naming v1:pipelines:run
//   made outside Execute: 1). With the engine's reader absent the pass answers "artifact maintenance run
//   differs from its producing work".
func TestConnectingAPipelineIsJudgedAsThePersonWhoConnects(t *testing.T)     // a person's wish
//   CreatePipeline and CreateChannel for dev under acme are refused "organization_forbidden"; under "self"
//   they are stored. After dev is placed in acme they are stored under acme.
func TestARunWithNoAccountIsWrittenAsBefore(t *testing.T)
func TestThePipelinesBorrowIsOneFunction(t *testing.T)
//   no database: no file of the package but store_dsl.go names both ContextWithRowVersionFence and RunConcept
//   on one line, and none but store_dsl.go calls auth.ContextWithUnattendedAccount or auth.ContextWithUserActor.
func TestOnlyItsOwnerSeesAPipelineInTheOwnerKeyedLists(t *testing.T)        // states a limit
//   that pipeline, read by clientOwner: pipelinesForOwner and pipelineDirectory do not name it (they did not
//   on main either); the read through the account (the query the Pipelines app uses for one pipeline) does.

// component/packages/client_boundary_db_test.go
func TestAPackageOfAClientStillDeploysWhenItsBuilderIsNotInTheAccount(t *testing.T)
//   a v1:platform:package under acme, autoDeploy on, naming dev, who was placed in acme and whose membership is
//   then stored removed. The stored package still names dev: nothing changes owner. startAutoRun for a new
//   version opens a deployment under acme naming dev and the deploy writes its records (stub the fetch and
//   the publish as the package's deploy tests do). A manual deploy by clientOwner opens its record too
//   (openDeployment borrows dev). With the account passed as "" both are refused. dev, in their own session,
//   reads neither the package nor the deployment.
func TestSomebodyElseInTheAccountCannotConnectThePackagesSource(t *testing.T)   // states a limit
//   packagesForSourceRegistration as clientOwner does not name the package; as dev's own session it is not
//   readable either (dev is outside). The package keeps fetching under dev's credential (credentials.go).

// component/campaigns/client_boundary_db_test.go
func TestAClientSendsACampaignWhoseOwnerIsNotInTheAccount(t *testing.T)
//   a campaign, its template and audience under acme naming dev; a drainable send job for it, as startSend
//   writes one (CampaignOwnerUserID dev, CampaignAccountID acme). One drain pass sends: delivery rows under
//   acme. With the account passed as "" the job fails with "campaign is not readable as its recorded owner;
//   refusing to send".
func TestAJourneyASeriesAndAWelcomeKeepRunningWhenTheirOwnerIsNotInTheAccount(t *testing.T)
//   one subtest each, on the fixtures of journey_db_test.go, series_db_test.go and newsletter_db_test.go, with
//   the built row naming dev under acme: the journey advances an enrollment, the series opens its next
//   campaign, the welcome is sent and not settled "blocked".
func TestAnOpenIsCountedWhenItsSenderIsNotInTheAccount(t *testing.T)
//   a send job under acme recording dev; a tracking token for it. The handler's record stores one
//   v1:campaigns:engagementEvent under acme naming dev.
func TestAnUnsubscribeUpdatesTheRecipientWhenItsSenderIsNotInTheAccount(t *testing.T)
//   a recipient under acme and a bound token (account and digest) signed with dev as owner: after the POST the
//   organization suppression exists, the recipient reads unsubscribed, and one consent event is stored.
func TestARecipientsPageOpensWhenItsSenderIsNotInTheAccount(t *testing.T)
//   the preferences page of that recipient answers 200 with the account's name, and a saved choice is stored.
func TestALegacyLinkOfASenderOutsideIsNotMarked(t *testing.T)                // states a limit
//   a u2 token (no account, no digest) with dev as owner for the same recipient: nothing is marked, the
//   recipient stays subscribed, and the test records what the page answers.
func TestASingleSendMadeByHandIsNotRetriedOnceItsSenderIsOutside(t *testing.T)   // a person's wish
//   a pending delivery under acme that names dev and no emailRuleId: retryDeferredSends does not send it.
func TestARulesDeferredMailIsStillSentWhenItsOwnerIsNotInTheAccount(t *testing.T)
//   the same pending delivery naming an emailRuleId of acme: one pass sends it and the delivery reads sent,
//   still naming dev.

// component/emailrules/client_boundary_db_test.go
func TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount(t *testing.T)
//   a rule under acme that names dev, turned on by dev while dev was in acme (plant the membership, activate,
//   then store the membership removed). The rule's row still names dev. The fire builtin, executed by the
//   engine under automations.AuthorContext(ctx, dev) (the call the generated automation makes; read
//   generate.go for its text), fires and sends: one delivery under acme, naming dev, and the rule's fired
//   count rises. The same firing through a Firer built WITHOUT WithRuleAccount answers the error "is gone;
//   retire its construct" and sends nothing.
func TestARulesAutomationStillReceivesItsAccountsRows(t *testing.T)
//   after Bind on the real engine: engine.AuthoredTriggerAllowed(ctx, dev, <that rule's bundle id>,
//   "v1:campaigns:recipient", id, <a recipient payload under acme>) is true, and false for a recipient under
//   another client account. For a bundle that is not a rule's the resolver answers ok false.
func TestARuleOfNoAccountMarksNothing(t *testing.T)
func TestABreakerPauseIsRecordedWhenTheAuthorIsNotInTheAccount(t *testing.T)
//   the bundle of that rule reads paused: recordBreakerPause marks the rule paused with the breaker's
//   sentence. Bound to an engine that does not implement the account reader, it records nothing, as today.
func TestSomebodyElseInTheAccountCannotArmARuleWhoseOwnerIsOutside(t *testing.T)   // states a limit
//   a developer placed in acme activates that rule: "cannot arm a rule owned by". clientOwner: "owner or
//   developer only". Both are what main answers.

// app/transport_site_owner_db_test.go (the harness of the package's existing surface tests)
func TestTheSurfacesStillFindASiteWhoseOwnerIsNotInTheAccount(t *testing.T)
//   a site under acme that names dev. ShopperSite, SiteAsOwner (access) and the calls surface's reader, each
//   given (site, dev): the site. Given (site, somebody else), a primary person and a client's member in turn:
//   nil, although the marked read admits a primary person through the account. For a site of clientOwner's
//   the plain read answers and the engine's row read is not made (a bun.QueryHook: zero).
func TestAShopperFormAnAccessCodeAndACallWorkOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T)
//   end to end through component/server's three handlers on that site: a declared shopper form writes its
//   row; an access code minted by clientOwner unlocks a session and a gated call runs; a call is started with
//   a key. Each wrote its rows under acme, naming dev.

// integrations/siteaccess and integrations/calls
func TestAnAccessSessionIsWrittenOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T)
func TestACallIsStartedOnASiteWhoseOwnerIsNotInTheAccount(t *testing.T)
//   a key, a room and a booking are stored under acme, naming dev; with the account passed as "" the first
//   new row is refused.
func TestACallSetsUpMediaWhenTheSitesOwnerIsNotInTheAccount(t *testing.T)
//   the first saveMediaSignals of a room stores the state row; a second save reads no site row (a
//   bun.QueryHook on statements naming v1:platform:site made outside Execute: 1, then still 1).

// packs/wholesalepack and packs/reviewspack
func TestAnApplicationIsApprovedWhenItsMerchantIsNotInTheAccount(t *testing.T)
//   an application under acme that names dev. applyEntitlement: the adapter was called once and one
//   v1:wholesale:entitlement is stored under acme, naming dev. mintLink mints a link. An application with no
//   accountId is written as on main.
func TestAnAcceptanceThroughAShopperFormRestsOnThePacksOwnMark(t *testing.T)
//   the site is owned by clientOwner and the application names dev. Under the context a shopper's form builds
//   for the site (clientOwner borrowed, marked for acme), the buyer's acceptance is recorded, naming dev.
//   auth.UnattendedAccountFromContext on the context asMerchant returns is true because of merchantContext;
//   with the account passed as "" it is false, although the outer context is marked.
func TestAReviewIsRequestedAndAReviewerErasedWhenTheOwnerIsNotInTheAccount(t *testing.T)
//   the site names dev: a due order issues a request under acme (due.go). clientOwner erases a reviewer: the
//   request reads erasedAt set and both redactions ran.

// component/memql/client_boundary_writes_db_test.go (added)
func TestWorkStartedInAClientAccountStopsAfterItsOwnerLeaves(t *testing.T)      // a person's wish
//   a v1:work:goal under "third" owned by dev and a v1:work:run of it, both planted. Under
//   auth.ContextWithUserActor(ctx, dev): updating the run's status is accepted (it is dev's own row). With
//   e.SetAccountStampingEnabled(true) (restored in a cleanup), creating a v1:work:step of that run through
//   its mutation is refused ErrClientAccountNotJoined. After placeStaff(third, dev, member) it is stored.

// repository root: unattended_callers_test.go, rewritten
func TestOnlyTheServersOwnEntryPointsMarkUnattendedWork(t *testing.T)
//   the list and the counts of "The gate keeps a flat list, and counts". Its own negative controls: a file
//   that calls the mark and is not listed; a listed file whose helper has one call more than its entry; a
//   call that sits after a "//" inside a string on the same line (the case the old filter missed).
```

- [ ] **Step 2: Run them.** The tests of the marked paths fail. The ones marked as stating a limit or a person's wish pass as soon as Tasks B2 and B3 are in: run them to see what they pin.
- [ ] **Step 3: Implement**, one component at a time, each with its borrow, its callers and its gate entry. After each, run that component's tests.
- [ ] **Step 4: Repeat the search behind the limits.** `grep -rn 'row.ownerUserId == actor.userId' dsl/ packs/ deploy/fleet/dsl` over queries and mutations bound to a built kind, and in Go a comparison of a row's owner with the caller that is followed by a refusal. Anything not already in the list under "Limits" is added there and in Task B16. Nothing is widened.
- [ ] **Step 5: Rewrite the fixtures this breaks.** Read by name only, not run. `TestEmailPagesShowAnOrganizationTheAutomationOwnerDidNotCreate` and `TestAnAutomationEmailNamesAnOrganizationItsOwnerDidNotCreate` (`email_pages_org_db_test.go`) have a developer whose automation mails for an organization that person did not create; `TestRuleDeliveryPersistsOrganizationAndOwnerWithoutFalseCampaign`, `TestSingleSendDeliveriesAreKeyedByTheirRequestInTheDatabase` (`delivery_organization_db_test.go`) and `TestAStorefrontSignupBorrowsTheOwnerTheEdgeStamps` (`newsletter_shopper_owner_db_test.go`) have an owner-role person who creates the client account they then send for (Task A2 keeps the creator as its owner when the primary account names nobody). Run all five. One that fails on a path this task marks should pass again with no edit. One that fails because a PERSON acts in an account they are not in is fixed by placing them (a planted active membership of the account's own group, approved by its owner), every assertion kept, and listed in the commit. A test that still fails after that is a defect to report, not a fixture to bend.
- [ ] **Step 6: Run**, with a database, `go test -count=1 -run 'NotInTheAccount|Outside|OneFunction|NoAccount|OwnerKeyed|Connecting|Lease|Cancel|Fence|Retention|RunDetail' ./component/pipelinerun/`, `go test -count=1 -run 'NotInTheAccount|Outside|Deploy|Source' ./component/packages/`, `go test -count=1 -run 'NotInTheAccount|Outside|Legacy|Tracking|Unsubscribe|EmailLink|EmailPage|Deferred|Drain|Journey|Series|Newsletter|Feedback|Delivery' ./component/campaigns/`, `go test -count=1 ./component/emailrules/ ./integrations/siteaccess/`, `go test -count=1 -run 'NotInTheAccount|Surfaces|Shopper|Access|Calls' ./app/ ./component/server/`, `go test -count=1 -run 'NotInTheAccount|MediaSignal' ./integrations/calls/`, `go test -count=1 -run 'NotInTheAccount|ShopperForm|Application|Entitlement|Acceptance|Link|Review|Erase' ./packs/wholesalepack/ ./packs/reviewspack/`, `go test -count=1 -run 'WorkStarted|Boundary' ./component/memql/`, and from the root `go test -count=1 -run 'Unattended' .`. Expected: PASS.
- [ ] **Step 7: Commit**, one commit per component. Each message carries the sentence about the gate.

## Task B10: Sharing a client's file

A share is written in two parts: the share row, then one notice per recipient, each
written as that recipient so that it is theirs (`integrations/library/share.go`, `share`,
the notice loop at :320). After Task B3 a notice for a primary person who is not in the
file's account is refused, half way through the loop, with a sentence about a person
who is not the sharer. Ruled: a share does not cross the boundary in this step, and no
path writes half a share.

**Files:**
- Modify: `component/memql/client_boundary.go` (add `PersonMayReadRow`)
- Modify: `integrations/library/share.go` (`share`)
- Modify: `component/server/artifact_handler.go` (the shared-file fallback, about :2160, the function that reads `librarySharedWithMe`)
- Modify: `component/auth/unattended.go` (the doc comment), `unattended_callers_test.go` (the `allowed` map)
- Test: `integrations/library/share_boundary_db_test.go` (create, on the harness of `share_db_test.go`), `component/memql/client_boundary_db_test.go` (one test added)

**Interfaces:**
- Consumes: Task B1 (`humanContentOperator`, `contentRowAllowed`), Task B3 (placement and its exemption for the marked account).
- Produces:

```go
// component/memql/client_boundary.go
// Would the boundary let this person read this row if they asked? True for a person it
// does not judge, for a row that is not of a boundary kind, and for a row that records
// no account. Asked about somebody who is NOT the caller, so it resolves under a memo of
// its own and inherits nothing from the request. A read that failed answers false with
// the error.
func (e *MemQLEngine) PersonMayReadRow(ctx context.Context, userID, concept, id string, payload map[string]any) (bool, error)
```

**Rules.** "The file's row" is the `v1:library:file` row `share` already holds, and the
artifact row beside it; a recipient must pass for both.

1. **A file that records no client account is shared as today.** No account, or only
   `self`: nothing is asked and nothing changes. So is every share between people the
   boundary does not judge, whatever accounts they are in.
2. **A direct share is refused before anything is written.** When
   `PersonMayReadRow(recipient, ...)` is false, `share` returns, before the file's gate
   is taken and before `putLibraryShare`:
   `<recipient's name> has not been added to the client account this file belongs to. Its owner or one of its managers adds them first; then share the file again.`
3. **A group share leaves that member out.** `reached` is filtered to the members who
   pass, before anything is written. The share row's `memberUserIds` is the filtered
   list, which is what opening a shared file reads (`shareReaches`,
   `artifact_handler.go:2258`), so a member left out has no access and no notice, and
   nothing fails. When nobody is left:
   `nobody in that group has been added to the client account this file belongs to, so there is nobody to share it with`.
   A renewal already ends the notices of people who are no longer on the list (the loop
   after the notices), so a member who has left the account since the last share loses
   theirs.
4. **No partial writes.** Every question is asked before the first write, and a read
   that failed refuses the whole call with nothing written. After that the notice loop
   must not be refusable by the boundary, and one case still was: a primary person who
   IS in the account as a Viewer may read the file, and a notice written in their name
   is a new row filed under that account by a Viewer (Task B3, rule 3). So the context
   each notice is written under, which already carries the recipient, is wrapped with
   the file's recorded account: `auth.ContextWithUnattendedAccount(<the borrowed context>, account)`.
   It is the server's bookkeeping in the recipient's name, for a file they have just
   been found able to read; the account is on the row in hand. `integrations/library/share.go`
   joins the gate's list as an entry with no helper and one direct call ("a recipient's
   notice of a share they may read"), and the commit message carries the sentence about
   the gate.
5. **Opening a shared file asks again.** The fallback that serves a file through a share
   reads the share and the artifact as the sharer. Before it answers, it asks
   `PersonMayReadRow(caller, ...)` over the rows it read, through a one-method interface
   on the engine it holds; false is treated as a share that does not reach the caller.
   So a recipient who is removed from the account after the share stops opening the
   file. Their notice still lists it until the share ends: the notice is their own row.
6. `PersonMayReadRow`: not a boundary kind, or no recorded account: true, no read. Else
   a context `auth.ContextWithUserActor(ctx, userID)` under a fresh account memo;
   `humanContentOperator` false: true; else `contentRowAllowed` over the row (it takes
   the stored bytes; marshal the payload once). The person's own-row arm applies as it
   would if they asked.

- [ ] **Step 1: Write the failing tests.** `dev` and `adm` are primary people (developer,
  admin) in no account; `acme` is a client account owned by `clientOwner`, with members
  `m1` and `m2` (client's own people); group `g` holds `m1`, `m2` and `dev`. `f` is a
  file of `m1`'s recorded under `acme` (plant its row and its artifact row with the
  account; recording is off in tests).

```go
// integrations/library/share_boundary_db_test.go
func TestADirectShareOfAClientsFileWithSomebodyOutsideIsRefusedBeforeAnythingIsWritten(t *testing.T)
//   m1 shares f with dev: the error is the sentence of rule 2 with dev's display name; no v1:library:share and
//   no v1:library:shareNotice row exists for f afterwards. After dev is placed in acme the same call succeeds.
func TestAGroupShareLeavesOutTheMemberWhoIsNotInTheAccount(t *testing.T)
//   m1 shares f with g: no error. The share's memberUserIds is [m2]. m2 has a notice and opens the file through
//   the artifact route; dev has no notice and the route answers dev what it answers for no share at all.
func TestAGroupShareWithNobodyInTheAccountIsRefusedWithNothingWritten(t *testing.T)
//   a group of dev and adm only: the sentence of rule 3, and no share row.
func TestAFailedReadRefusesTheShareWithNothingWritten(t *testing.T)
//   the engine's answer for one member made to fail (a stub of the one-method interface share uses): the call
//   returns that error and no share or notice row exists.
func TestASharedFileStopsOpeningWhenItsRecipientLeavesTheAccount(t *testing.T)
//   dev placed in acme, f shared with dev directly, dev opens it. dev's membership stored removed: the route
//   answers as for no share. Placed again: it opens.
func TestAViewerOfTheAccountReceivesTheShare(t *testing.T)
//   dev placed in acme as viewer, with e.SetAccountStampingEnabled(true) for the notice's account to be
//   recorded: the share succeeds and dev's notice is stored. With the mark of rule 4 removed by hand the
//   notice write is refused, which is what the mark is for.
func TestAFileOfNoClientAccountIsSharedAsBefore(t *testing.T)
//   a file of m1's with no accountId, and one under "self" owned by adm: shared with dev directly and through
//   g, every member is reached, as on main. A share between m1 and a member of ANOTHER client account is
//   written as on main: the boundary judges neither of them.

// component/memql/client_boundary_db_test.go (added)
func TestWouldTheBoundaryLetThisPersonReadThisRow(t *testing.T)
//   hierarchyFixture. PersonMayReadRow for a site payload under "third": false for dev, true for "member",
//   true for primary-owner under "client". A note under "third" that names dev: true for dev (their own row).
//   A payload with no accountId: true and no statement is issued. Asked on a context whose request memo was
//   resolved for somebody else, the answer is the person's own, and that memo is unchanged.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run**, with a database, `go test -count=1 -run 'Share|Shared' ./integrations/library/ ./component/server/`, `go test -count=1 -run 'WouldTheBoundary|Boundary' ./component/memql/`, and from the root `go test -count=1 -run 'Unattended' .`. Expected: PASS, the existing tests of `share_db_test.go` unedited.
- [ ] **Step 5: Commit.**

## Task B11: The placement, previewed and run by the cluster owner

The boundary is on from the deploy: there is no switch. With the marks of Task B9
nothing the server does for a client stops. What a deploy does take away is personal:
a primary person reads only the client accounts they own or were admitted to. Push A
built the pass that turns the places primary people already have into places that
count (`RunClientBoundaryPass`, `component/memql/client_boundary_pass.go`), and nothing
calls it. It changes account owners and memberships, so it is not a side effect of a
release: the cluster owner reads what it will do, and runs it.

**Files:**
- Modify: `component/memql/client_boundary_pass.go` (the decision split from the writing; `PreviewClientBoundaryPass`; `RunClientBoundaryPass` answers what it wrote; two added rules)
- Create: `integrations/accounts/approval.go` (`handleClientApprovalPreview`, `handleClientApprovalRun`); modify `integrations/accounts/plugin.go` (the two capabilities)
- Modify: `dsl/accounts/builtins.memql` (`clientApprovalPreview`, `clientApprovalRun`), `dsl/rbac/seeds.memql` (the part `app:accounts/approval`, on the owner role only), then `make sdk-gen`
- Create: `clients/os/src/apps/accounts/ClientApproval.tsx`; modify the Accounts app's section list and `clients/os/README.md`
- Test: `component/memql/client_boundary_pass_db_test.go` (tests added, existing ones updated for the new result), `integrations/accounts/approval_db_test.go` (create), `clients/os/test/accounts/clientApproval.test.tsx` (create)

**Interfaces:**
- Consumes: Push A as fixed: `RunClientBoundaryPass`, `namedPrimaryOwner`, `builtKind`,
  `accountBuiltRows`, `accountAccessWriter` (`appendRow`), `announceAccountAccessWrites`,
  `membershipOriginBoundary`, tables `client_boundary_state` and `client_boundary_notice`.
  `auth.RequirePersonSession`.
- Produces:

```go
// component/memql/client_boundary_pass.go
type ClientBoundaryPerson struct{ ID, Name, Email string }
type ClientBoundaryPlace struct {
	Person ClientBoundaryPerson
	Role   auth.AccountRole
}
type ClientBoundaryAccountPlan struct {
	AccountID, Name string
	OwnerFrom, OwnerTo *ClientBoundaryPerson // both nil when the owner stays
	Counted            []ClientBoundaryPlace // places that exist today and start to count, at the role they hold
	Placed             []ClientBoundaryPerson // placed as Developer
	Told               *ClientBoundaryPerson  // the account's owner, when a notice is written for them
}
type ClientBoundaryPlan struct {
	Done        bool      // the run was made earlier
	CompletedAt time.Time // when, if Done
	Blocked     string    // one sentence when the pass cannot run (the primary account names no owner); else ""
	Accounts    []ClientBoundaryAccountPlan // only accounts where something changes, in id order
	InNoAccount []ClientBoundaryPerson      // primary people who are in no client account afterwards
}
// Read-only: one read-only transaction, no lock, no write. What a run made now would do.
func (e *MemQLEngine) PreviewClientBoundaryPass(ctx context.Context) (ClientBoundaryPlan, error)
// Unchanged in name. It now answers the plan it wrote as its first result.
func (e *MemQLEngine) RunClientBoundaryPass(ctx context.Context) (ClientBoundaryPlan, bool, error)
```

Builtins `clientApprovalPreview {}` and `clientApprovalRun { confirm string! }`, executors
`integration.accounts.clientApprovalPreview` and `integration.accounts.clientApprovalRun`.

**Rules.**

- **One decision, two callers.** The pass's decision becomes one function over what was
  read (the account states, the primary owner, the built rows found through the account
  index), with no write in it. The preview calls it on a read-only transaction. The run
  calls the same function inside its writing transaction, after its try-lock and the
  account authority lock and after reading the state row and the account states again,
  and writes exactly what that call answered. So a run does what the preview showed
  unless rows changed in between, and its answer is what it wrote, which the panel
  shows.
- **The pass's rules**, as Push A fixed them, for every ACTIVE client account in id
  order. The primary owner is the person the primary account names, who must be an
  active user whose stored role is `owner`; when there is none the plan is `Blocked`
  with a sentence that says so, and a run writes nothing.
  1. A client account owned by primary staff below the owner moves to the primary
     owner; the previous owner keeps their place or gets a Developer membership of
     origin `boundary`.
  2. Added here (design D1): an active client account whose row names NO owner is given
     to the primary owner.
  3. Every ACTIVE membership a primary person already has in the account's own group
     that does not count today is made to count as it stands: the same row appended
     with origin `boundary`, its role and every other field kept. The previous owner of
     a transfer made before this release is such a place and counts
     (`TestThePassKeepsThePreviousOwnerOfATransferMadeBeforeIt`).
  4. A primary person with NO membership row in the account's own group who owns a
     newest row of a built kind recorded under the account is placed as Developer.
  5. A primary person whose row there is `removed` is left out, and nothing else is
     done about them.
  6. A notice row is written for an account whose owner is an active person who is not
     primary staff, naming everybody steps 3 and 4 touched. Step 2 of the design sends
     it; nothing here does.
  `InNoAccount` is every active primary person who, after all of that, is in no client
  account: the people a deploy leaves with the primary account only.
- **Once per installation.** `client_boundary_state.pass_completed_at` is set in the
  run's transaction. A run after that writes nothing and answers `Done` with the time.
  A preview after that answers `Done`, the time, and `InNoAccount` as it stands now.
- **Who may.** The part `app:accounts/approval` is seeded for the owner role only
  (`read`, which shows the panel, and `execute`), and both builtins declare
  `@requiresCapability("execute", "app:accounts/approval")`. Each handler then requires
  two more things itself: `auth.RequirePersonSession(ctx)`, so neither runs inside a
  run, from an app session or under a badge; and that the caller's STORED role is
  `owner`, so a role somebody authored that was given the part does not carry it.
  `clientApprovalRun` takes `confirm`, which must be the word `run`: a call made by
  accident does nothing.
- **Nothing starts it.** No runner, no automation, no boot step. A test holds that
  `RunClientBoundaryPass` has exactly one caller outside tests.
- **The panel** (read `.agents/skills/memql-ui-design/SKILL.md` and `clients/os/DESIGN.md`
  first). A section of Accounts named "Client approval", `requires: "app:accounts/approval"`.
  Until the run was made it says so in one sentence, then shows the preview as plain
  lists, one block per account where something changes: the owner change if any ("Acme
  moves from <name> to you"), who starts to count and at which role, who is placed as
  Developer, and who will be told; then the primary people who will be in no client
  account; then one button, "Run client approval", whose confirmation restates the
  counts. When nothing would change it says that and still offers the button, because
  the run is what records that the installation was looked at. After the run it shows
  what was done, from the run's answer, and from then on the date. A plan that is
  `Blocked` shows its sentence and no button.

- [ ] **Step 1: Write the failing tests.**

```go
// component/memql/client_boundary_pass_db_test.go (the file's own fixtures; update the existing tests for
// the new first result of RunClientBoundaryPass and change nothing else in them)
func TestThePreviewWritesNothingAndTheRunDoesWhatItShowed(t *testing.T)
//   accounts in each state: owned by a primary developer; with an active Viewer place of a primary person
//   that does not count; with a primary person who built a site there and has no row; with a primary person
//   whose row is removed; owned by a client's own person. Preview: the plan names each change, and no row, no
//   state row and no notice row was written (compare the newest version time of every authority row before
//   and after). Run: the stored rows are exactly the plan, the answer equals the preview, and
//   pass_completed_at is set.
func TestThePassGivesAnOwnerlessClientAccountToThePrimaryOwner(t *testing.T)
func TestThePreviewNamesThePrimaryPeopleWhoEndUpInNoClientAccount(t *testing.T)
//   a primary admin with no place and no built row anywhere: in InNoAccount before and after the run.
func TestARunAfterTheRunWritesNothing(t *testing.T)
//   the second call answers Done and the first run's time; no row has a newer version; the preview answers Done.
func TestTwoReplicasRunItOnce(t *testing.T)
//   livenessEngines: both engines call RunClientBoundaryPass at the same moment. One answers the plan; the
//   other answers Done or that another node is running it; every membership the plan names has exactly one
//   new version.
func TestWithNoNamedOwnerThePlanIsBlockedAndARunWritesNothing(t *testing.T)
func TestTheRunSeesAChangeMadeAfterThePreview(t *testing.T)
//   after the preview, the owner of one account places the builder themselves: the run's answer no longer
//   places that person, and the stored row is the account's own approval, not origin boundary.
func TestNothingStartsThePass(t *testing.T)
//   no database: outside tests, RunClientBoundaryPass is called from integrations/accounts/approval.go only
//   (go/parser over `git ls-files`, the repository's convention for such a gate).

// integrations/accounts/approval_db_test.go (the package's harness)
func TestOnlyTheClusterOwnerPreviewsAndRunsClientApproval(t *testing.T)
//   a developer and an admin: both builtins refused "capability_not_held". A person whose stored role is a
//   custom role that was given execute app:accounts/approval: refused by the handler. The owner under a badge,
//   in an app session and inside a run (the three contexts auth.RequirePersonSession refuses; build them as
//   its own tests do): refused. The owner's own session: the preview answers, and clientApprovalRun with
//   confirm "run" answers the plan; with any other confirm it is refused and nothing is written.
func TestTheBuiltinsAnswerThePlanAsThePanelReadsIt(t *testing.T)
//   the JSON of both answers has done, completedAt, blocked, accounts[] (accountId, name, ownerFrom, ownerTo,
//   counted[], placed[], told) and inNoAccount[], each person as {id, name, email}.
```

```ts
// clients/os/test/accounts/clientApproval.test.tsx
// before the run: the sentence, one block per account of the preview, the list of people in no client
//   account, and the button; pressing it asks for confirmation with the counts, then calls clientApprovalRun.
// after the run: what was done, and no button. A blocked plan: its sentence and no button.
// a session that does not hold read app:accounts/approval does not see the section.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.** The engine first, then the builtins and the seeds (`make sdk-gen` after the DSL change; a new seeded part is a row in `dsl/rbac/seeds.memql` beside `app:accounts/inventory`), then the panel.
- [ ] **Step 4: Run**, with a database, `go test -count=1 -run 'Pass|Preview|Replicas|NothingStarts|RunAfter|NamedOwner' ./component/memql/`, `go test -count=1 -run 'ClientApproval|Plan' ./integrations/accounts/`, `make sdk-gen-check`, `go test -count=1 -run 'OsRegistry|Seed' . ./component/auth/ ./test/dslconformance/`, and `(cd clients/os && npm run typecheck && npx vitest run test/accounts)`. Expected: PASS.
- [ ] **Step 5: Commit.**

## Task B12: Role tests, sign-in credentials and invitations

**Files:**
- Modify: `component/identity/roletest/service.go` (`testingGate`, `allows`)
- Modify: `component/identity/adminops/enrolment.go` (`IssueEnrolmentLink`), `recoverykey.go` (`RotateRecoveryKey`), `adminops.go` (`ResetSignInPolicy`, new `refuseClientPerson`), `invitation_groups.go` (`validateInvitationGroups`)
- Modify: `component/memql/account_authority_store.go` (the membership case)
- Test: `component/identity/roletest/boundary_db_test.go`, `component/identity/adminops/client_person_guard_test.go`, `component/memql/client_boundary_invitation_db_test.go` (create)

**Interfaces:** consumes `InClientAccount`, `MayManageClientAccount`,
`MayManageClientPerson` through a local interface asserted on the engine each package
already holds (`s.Store.Engine`, `s.Engine`), the pattern of
`component/packages/production.go:613`. An engine that does not implement it answers as
a refusal for a client account: nothing is opened by a missing hook.

**Rules.**

- **Role tests.** For a role scoped to a client account (`organizationGroupID(role)`
  answers an account other than `self`), `allows` answers false unless
  `InClientAccount(ctx, operator.ID, accountID) != ""`. The test sits before the
  `g.owner` shortcut, so it binds the cluster owner too. `validateRow` (:812) already
  asks `mayTest`, which asks `allows`, so a tester removed from the account ends the
  persona's session at its next verification, not thirty minutes later.
  `testableRoles` goes through `allows` and so stops offering the role. The refusal is
  the existing `ErrDenied`.
- **Credentials.** `refuseClientPerson(ctx, action, act, user, detail) (Result, bool)`
  runs in `IssueEnrolmentLink`, `RotateRecoveryKey` and `ResetSignInPolicy` after the
  target is read and the existing rank checks pass. When `MayManageClientPerson` is
  false it answers `CodePermissionDenied`, audit outcome blocked, reason
  `client_account_not_managed`, sentence "identity admin: that person belongs to a
  client account, and only that account's managers can do this for them". A failed
  read is `CodeFailedPrecondition`, reason `client_account_unreadable`, and nothing is
  minted. A target who is primary staff, or in no client account, is not affected.
- **Invitations at issue.** In `validateInvitationGroups`, for each group whose
  `accountId` is a client account: `MayManageClientAccount(ctx, account)` must be true,
  else reason `client_invitation_refused`, `CodePermissionDenied`, "identity admin: only
  a manager of that client account can invite into its groups". `IssueUserInvitation`
  maps the reason to the code where it maps `invitee_rank_not_below_inviter`.
- **Invitations at redemption.** An invitation issued before this shipped can be
  redeemed after it. In `validateAccountAuthorityAppend`, membership case, for a writer
  without the mutation key storing an active row whose `origin` is `"invitation"` in a
  group of a client account: when the issuer (`addedBy`) is an `operator` in the loaded
  state and their `inAccount` role is below Admin, refuse
  `account_invitation_refused: the person who sent this invitation is not a manager of this account`.
  An issuer who is not primary staff is judged as today.
- The operator credential is outside all of this. Task B16 says so in the documents.

- [ ] **Step 1: Write the failing tests.**

```go
// roletest (the package's database harness; an owner tester; a role scoped to account "acme")
func TestATesterOutsideAClientAccountCannotTestItsRole(t *testing.T)   // Start -> ErrDenied; List does not offer it; no membership row was written
func TestATesterInTheAccountCan(t *testing.T)                          // the tester is the account's owner
func TestRemovingTheTesterEndsTheTest(t *testing.T)                    // VerifyRoleTest -> ErrInvalid after the tester's membership is removed
func TestAGlobalRoleIsTestedAsBefore(t *testing.T)

// adminops (the fake engine of gate_test.go, extended with the three answers)
func TestMintingForAClientsPersonNeedsTheirAccountsManager(t *testing.T)
//   table over IssueEnrolmentLink, RotateRecoveryKey, ResetSignInPolicy: refused with
//   "client_account_not_managed" when MayManageClientPerson is false; allowed when true; one audit event each.
func TestAnUnreadableAccountMintsNothing(t *testing.T)
func TestAnInvitationIntoAClientsGroupNeedsItsManager(t *testing.T)    // refused "client_invitation_refused"; a group with no account, and acct-self, as before

// component/memql (hierarchyFixture; lifecycleMembership from client_accounts_db_test.go)
func TestAnOldInvitationFromOutsideTheAccountPlacesNobody(t *testing.T)
//   an active membership of "stranger" in acct-client with origin "invitation" and addedBy dev (in nothing):
//   refused "account_invitation_refused". With addedBy primary-owner (a Developer of client, which ranks above
//   Admin): accepted. With addedBy client-owner (not primary staff): accepted, as today.
func TestTheOwnerRemovingAnIssuerEndsTheirPendingInvitations(t *testing.T)
//   the owner removes primary-owner; the same row with addedBy primary-owner is now refused.
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Fix the packages' own tests.** In `roletest/service_db_test.go` nine tests start a test of an organization role as an owner who is in no account (`TestAnOrganizationRoleTestIsAMemberOfThatOrganizationOnly`, `TestEndingAnOrganizationRoleTestRemovesItsMembership`, `TestEndAuditsTheOrganizationTheTestRanIn`, `TestADeveloperCannotTestAnOrganizationRoleWhoseGroupGivesWhatTheyLack`, `TestARefusedStartAuditsTheOrganizationItWasFor`, `TestAnExpiredOrganizationRoleTestKeepsItsMembershipOnlyUntilTheNextStartOrEnd`, `TestAnEndWhoseMembershipStaysHasStillEndedTheTest`, `TestTheConceptSaysWhenARoleTestMembershipGoes`, `TestTheOfferedRolesAreExactlyTheOnesStartAccepts`). Their harness makes the tester the organization's owner. In `adminops`, `scoped_role_membership_test.go` and `account_invitation_test.go` get the same treatment where they invite into a client's group.
- [ ] **Step 5: Run**, with a database, `go test -count=1 ./component/identity/roletest/ ./component/identity/adminops/ ./component/identity/invitation/` and `go test -count=1 -run 'Invitation|Membership|Approv' ./component/memql/`. Expected: PASS.
- [ ] **Step 6: Commit.**

## Task B13: Grants, and the rosters outside account access

**Files:**
- Modify: `integrations/rbac/grants.go` (`checkGrantAuthority`, new `refuseClientGrant`, `groupAccess`, `personAccess`)
- Modify: `integrations/groups/people.go` (`handleGroupPeople`)
- Modify: `component/memql/fleet_share_directory.go` (`shareDirectoryFor`, the `conceptIdentityGroup` case at :188)
- Test: `integrations/rbac/client_grants_db_test.go`, `integrations/groups/people_boundary_db_test.go`, `component/memql/fleet_share_directory_boundary_db_test.go` (create)

**Rules.** Each is one question, "is the caller a manager of that client account", and
the cluster owner's one kept power, seeing its people.

- **Grants.** `grantSet` and `grantRevoke` go through `checkGrantAuthority`. Add, after
  its existing checks: a group subject tied to a client account needs
  `MayManageClientAccount(ctx, account)`; a user subject needs
  `MayManageClientPerson(ctx, subject)`. Refusal code `grant_client_not_managed`,
  sentence "only a manager of that client account changes what its people and groups
  may open". A group with no account, a group of `self` and a primary person are judged
  as today.
- **Whom a grant binds is not this task's.** A grant on a client account's group binds
  a primary person in that group only in decisions about that account (Push A as
  fixed: `component/auth/grant_resolver.go`), and the writer's rank check
  (`integrations/rbac/grants.go`) is exactly `main`'s, so a grant on a client's group
  that would bind a primary person above the writer is refused as on `main`. This task
  adds who may WRITE and READ a client's grants and leaves both of those rules exactly
  as they are: the manager test above is asked in addition to the rank check, never in
  its place. Whether an account's own manager may write a grant over a primary person
  of higher rank inside their account is a question for the owner, listed in Task B16.
- **Reading somebody's access** (`effectiveAccessForSubject`): `groupAccess` for a
  client account's group, and `personAccess` for a person `MayManageClientPerson`
  refuses, answer `access_caller_not_permitted` unless the caller is a manager of the
  account or the cluster owner (`access.Role == owner`), who may see a client's people.
- **`groupPeople`.** For a group tied to a client account the handler first reads the
  roster through `native.ManageAccount(ctx, g.AccountID, nil)` and refuses with
  `CodeCapabilityMissing` unless it answers `seesPeople: true` (Task B4). The engine
  adapter is always present in production; without it the handler refuses a client
  account.
- **The share directory.** A group of a client account is listed, counted and named
  only when `e.MayAccessAccountContent(ctx, account)`. The person list is not changed.
- Group create, update, archive and member changes already go through
  `ManageAccount` (`integrations/groups/capabilities.go:142`, `:193`, `:236`, `:286`,
  `:352`), so Task B4 bound them. A test here holds that.

- [ ] **Step 1: Write the failing tests.**

```go
// integrations/rbac
func TestAGrantToAClientsGroupNeedsItsManager(t *testing.T)     // owner outside: grantSet and grantRevoke -> "grant_client_not_managed"; the account's owner: accepted
func TestAGrantToAClientsPersonNeedsTheirManager(t *testing.T)
func TestAGrantOnAClientsGroupStillDoesNotBindThePrimaryPeopleInIt(t *testing.T)
//   after this task's change: the manager of acme writes `deny read app:deployables` on acme's own group,
//   although a primary developer placed in acme is in it. It bars a client's own member of the group and
//   not that developer; an `allow` there gives a primary admin in the group nothing their role lacks.
func TestGrantsToPrimaryPeopleAndUntiedGroupsAreAsBefore(t *testing.T)
func TestReadingAClientsAccessNeedsAManagerOrTheClusterOwner(t *testing.T)   // developer outside refused; cluster owner outside answered

// integrations/groups
func TestGroupPeopleOfAClientAccount(t *testing.T)              // developer outside refused; cluster owner outside answered; a manager inside answered
func TestGroupDoorsFollowTheAccountsOwnRule(t *testing.T)       // groupCreate, groupMemberAdd, groupArchive by a developer outside -> "account_access_refused"

// component/memql
func TestTheShareDirectoryNamesNoGroupOfAClientTheCallerIsNotIn(t *testing.T)
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Fix the packages' own tests.** `integrations/rbac/developer_onboards_client_db_test.go` asserts that a developer who was never placed grants a client's group its apps; it becomes the developer who created the account. `integrations/rbac/grants_test.go` and `integrations/groups/setup_db_test.go` were edited by the held branch for the same reason.
- [ ] **Step 5: Run**, with a database, `go test -count=1 ./integrations/rbac/ ./integrations/groups/` and `go test -count=1 -run 'ShareDirectory|Fleet' ./component/memql/`. Expected: PASS.
- [ ] **Step 6: Commit.**

## Task B14: What MyAccess says, and the shell's staff checks

After Task B2 a primary person's `MyAccess` reply is `every_account: false` with
`account_ids: ["self", ...]`, and `resolveOrganizationDecisions` starts answering per
organization for them. The shell reads `everyAccount` as "is primary staff" in six
places and falls back to global parts when it has no organization answers. This task
makes the wire say both facts and the shell read the right one.

**Files:**
- Modify: `component/grpc/memql.proto` (`MyAccessResult`), regenerate `component/grpc/gen/memql.pb.go` with `make proto-gen`
- Modify: `component/memql/my_access_grant.go` (`AccessGrant`, `ResolveAccessGrant`, `accessGrantGroups`), `component/grpc/my_access_handler.go` (`applyAccessGrant`)
- Modify: `sdk/ts/src/client/wire.ts`, `sdk/ts/src/client/types.ts`
- Modify: `clients/os/src/modules/profile/access.ts`, `useResolvedAccess.ts`; `src/system/roles.ts` (`holdsForOrganization`); `src/apps/users/UsersApp.tsx` (:60, :88), `src/apps/users/GroupPage.tsx` (:96), `src/apps/identity/IdentityApp.tsx` (:27), `src/apps/deployables/pipelines/feeds.ts` (:42), `src/apps/accounts/organization.ts`, `src/apps/accounts/clientScope.ts`
- Modify: `clients/os/test/{accounts,deployables,users,email}/harness.tsx`
- Test: `component/grpc/my_access_grant_test.go`, `clients/os/test/accounts/clientScope.test.tsx`, `organization.test.tsx`, a new `clients/os/test/system/holdsForOrganization.test.ts`

**Rules.**

- Wire: `bool primary_staff = 14;` with a comment that says what it is: the caller is a
  person whose role is unscoped at admin rank or above; such a person reaches the
  primary account and the client accounts in `account_ids`. The comments on
  `account_ids` and `every_account` are rewritten: `every_account` is the cluster
  acting for itself and the operator credential, never a person.
- `AccessGrant.PrimaryStaff = e.humanContentOperator(ctx)`. For a judged person
  `accessGrantGroups` lists a group tied to an account only when the scope admits it.
- The shell: one helper in `modules/profile/access.ts`,
  `isClusterStaff(access) = access?.primaryStaff === true || access?.everyAccount === true`,
  replaces `everyAccount === true` in `UsersApp.tsx`, `GroupPage.tsx`, `IdentityApp.tsx`,
  `feeds.ts` and `organization.ts`. `clientScope.ts` keeps "All clients" and the whole
  account list for `everyAccount` only; a primary person falls to the member path, which
  already builds its options from `accountIds`.
- `holdsForOrganization("", verb, resource)` answers `holds(verb, resource)`: a row with
  no organization keeps the global contract, which is what the engine applies to it
  (`organization_action_capabilities.go:213`). Without this, every control on an
  untied deployable disappears for staff the moment they have organization answers.
- This changes a wire contract the shell depends on. The commit body says so, and that
  the Cockpit only prints the scope (`cockpit/internal/access/render.go:230`).

- [ ] **Step 1: Write the failing tests.**

```go
// component/grpc/my_access_grant_test.go
func TestMyAccessNamesAPrimaryPersonsAccounts(t *testing.T)
//   rewrite of the "operator from user row" case of TestMyAccessResolvesGrantFromSessionActor:
//   primary_staff true, every_account false, account_ids ["self"].
func TestMyAccessReportsEveryAccountForTheClusterItself(t *testing.T)     // a Synthetic owner on the session
func TestApplyAccessGrantCarriesThePrimaryStaffFlag(t *testing.T)         // beside TestApplyAccessGrantCarriesTheStaffFlag
```

```ts
// clients/os
// clientScope.test.tsx: a primary developer with accountIds ["self","acct-a"] is offered "All my clients" and
//   those two, never an account they are not in; everyAccount still offers every active organization.
// organization.test.tsx: defaultOrganization for { primaryStaff: true, accountIds: ["self","acct-a"] } is "self".
// holdsForOrganization.test.ts: with organization entries installed, "" answers the global set.
// users, identity and pipelines: one test each that a primaryStaff session with everyAccount false still gets
//   the staff surface (the directory, access requests, the every-owner runs feed).
```

- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement**, then `make proto-gen`.
- [ ] **Step 4: Run** `make proto-gen-check`, `go test -count=1 -run 'MyAccess|AccessGrant' ./component/grpc/`, `(cd sdk/ts && npm test)`, `(cd clients/os && npm run typecheck && npx vitest run test/accounts test/users test/identity test/deployables test/system)`. Expected: PASS.
- [ ] **Step 5: Commit.**

## Task B15: Everything the matrix finds

Run the whole matrix of "The matrix before each push". Almost every failure is one of
two things, and the commit message says which, test by test.

1. **A test that encoded the standing rule**: an operator who is in no account reads or
   writes a row that names a client account. Fix the FIXTURE, never the assertion: make
   the acting person that account's owner with `dbtest.SeedClientAccount(t, db, account, name, owner, apps...)`,
   naming the apps the test uses, or place them. The files the held branch edited are
   the map; it changed fixtures in:
   `component/campaigns` (17 files: `audience_lifecycle`, `campaign_edit_clear`, `delivery_organization`, `email_pages_org`, `layout`, `names`, `newsletter`, `newsletter_shopper_owner`, `recipient_digest`, `sender_identity`, `series`, `series_pause_canonical`, `series_save_status`, `single_send`, `suppression`, `template`, `test_audience`, all `_db_test.go`),
   `component/emailrules` (`bundle_owner_ids`, `fired_count`), `component/emailstats` (`rollup`, `statistics_authorization`, `statistics`, `statistics_scale`),
   `component/packages` (`account_tie`, `candidate_publish`, `confirmation`, `deployment_opening`, `grant`, `site_organization`, `source_connections`, `source_registration`),
   `component/pipelinerun` (`carry`, `driver`, `driver_retry`, `independent_review`, `notify`, `push_lane`, `qualification_builtin`, `qualification`, `release_reuse`, `run_detail`, `selection_facts`, `store`),
   `integrations/calls/operator_db_test.go`, `integrations/email` (`acs_operations`, `azure_feedback`, `azure_provision_steps`, `azure_senders`, `azure_setup`, `installation`, `installation_gate`), `integrations/sitepreview/readiness_guard_parity_db_test.go`,
   `test/clustere2e` (`email_rule_arming`, `email_rule_firing`), `test/conformance` (`scenario_account_access_test.go`, `scenarios_db_test.go`, `2026/scenarios/campaigns-engine/scenario.json`), `test/pipelinehop` (`delivery_consumers`, `harness_test.go`),
   `app/pipeline_review_owner_db_test.go`, `app/repository_authority_db_test.go`.
   The held branch's rule was wider than this one, so some of these will pass unedited.
   Do not copy its edits; read each failure.
2. **A defect in B1 to B14**: fix it in the code of the task it belongs to, with a test
   that fails without the fix.

A third thing may show up and is neither: work that borrows a person
(`auth.ContextWithUserActor`, `automations.AuthorContext`) on a path that neither this
plan nor the audit decided (Task B9's table is the list), stopped because the
borrowed person is primary staff outside the row's account. Do not bend the fixture.
Add its row to Task B9's table (who is borrowed, what stops). When it is plainly the
row's own work in a component that already has its borrow, route it through that
borrow and raise the gate's count, with the reason in the borrow's comment. When it is
a new component, or it is not plain whose wish the work is, report it to the
controller: a new file on the gate's list is a decision for the owner.

Also in this task, because only the matrix shows them: the storefront packs
(`packs/reviewspack`, `packs/wholesalepack`) call `auth.IsClusterOperator(ac.Role)` in
twelve places to give operators the hosting side of a store. They read through the
engine under the caller, so the boundary already applies. Their database tests say
whether a primary person now has to be in the store's account to host it; if so that is
the rule working, and the fixture places them.

- [ ] **Step 1:** Run the matrix. Save both `summary.txt` files.
- [ ] **Step 2:** For each failing package, fix as above and re-run that package's class on a fresh database.
- [ ] **Step 3:** Run the whole matrix again. Every line says PASS.
- [ ] **Step 4: Commit**, one commit per package group, each message listing its tests and which of the two kinds each was.

## Task B16: Words and screens

**Files:**
- Modify: `CLAUDE.md` ("Authorization model": the `account="<field>"` paragraph at :1379 and the "Account hierarchy" paragraph at :1461)
- Modify: `docs/public/operate/auth/access-model.md` (:282, :816 to :827, :882, :888, :916 and the account hierarchy sections), `organization-ownership.md` (:29, :131, :163 to :168), `per-row-authz-audit.md` (:59, :158 and a new section for the boundary), `operator-credential.md`, `role-testing.md`, `docs/public/operate/account-export.md`, `docs/public/operate/campaign-sending.md` (a send of a person who left; email rules; the links in an email already sent), `docs/public/operate/pipelines.md`, `packages.md`, `deployables.md` and `calls.md` (who a run, a deployment and a site name; what the server keeps doing in that name; what only the owner can do), `docs/public/operate/library.md` (sharing a client's file), `docs/internal/ops/harness-decisions.md` (the driver's write of a run under a mark, inserted beside a related section and not at the end; CLAUDE.md, "Harness changes")
- Modify: `docs/superpowers/specs/2026-11-25-developer-access-design.md` (a dated note at the top), `docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md` (status; "Decisions made while building")
- Modify: `component/memql/rowauthz_account.go` (the file header's "Staff are a RULE" section), `component/grpc/memql.proto` comments if Task B14 left any stale
- Modify: `clients/os/src/apps/accounts/AccountAccessEditor.tsx`, `useAccountAccess.ts`, `clients/os/README.md` (the Accounts section)
- Test: `clients/os/test/accounts/people.test.tsx`

**What must be true afterwards.** Each statement is checked against the code and names
the test that holds it. Nothing describes intended behaviour as built.

- The standing staff rule is gone from every document: primary staff reach the primary
  account and the client accounts that added them; the cluster acting for itself and
  the operator credential reach every account, and the operator credential is as
  powerful as the database password.
- Who is judged, in the four steps of "Words".
- The predicate, in one sentence; that a row with no account is untouched; that a
  person's own row is never hidden from them, with the kinds that covers; and that an
  organization's row, built or record, is the account's whoever it names, so a person
  who is not in the account does not read it in their own session.
- Nothing changes owner, and why (the rule in "Rules the controller set", in the
  document's own words, with `TestNobodyChangesTheOwnerOfAnOrganizationRow`).
- The unattended mark: that it belongs to one borrow, that each component marks in one
  function, and what does not mark on purpose. `component/auth/unattended.go`'s own
  comment and each component's borrow are the reference; the documents point at them
  and do not keep a second list of call sites.
- **What a deploy does now, in this order.** The boundary is on: there is no switch.
  Nothing the server does for a client stops: every place it acts for a client's row in
  its owner's name is marked. Primary people see only the client accounts they own or
  were admitted to; a primary person nobody admitted has the primary account only,
  whatever they built elsewhere. The cluster owner opens Accounts, reads the preview
  under "Client approval", and runs it: from then on the places primary people already
  had count, and whoever built something in a client account is in it as a Developer.
- **Rolling this out.** Roll forward. This release adds one wire field
  (`primary_staff` on `MyAccess`); Push A added one field and three enum values to
  membership rows. During a roll a node of the previous release can refuse to rewrite a
  membership row a new node wrote, so a member edit can fail on a node not yet upgraded,
  and a rollback leaves such rows unwritable for the older release. A shell of the
  previous release reads `every_account: false` for staff and offers them no client
  until it is reloaded.
- **The limit, stated as one.** Inside a client account only the role the account gave
  binds a primary person. The account's app list, their app assignment and the grants
  of the account's groups do not: a placed primary Developer opens every app their
  cluster role holds, even in an account whose list is empty. The paragraph names its
  pin, `TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds`.
- The kept and the ended powers of decision 6, the three routes of decision 7, the
  redemption rule for old invitations, joining by domain.
- An open stream follows a removal within two seconds per replica, and so does the gate
  that decides which rows fire an authored automation.
- `MyAccess`: `primary_staff`, and what `every_account` now means.

**The section the owner reads.** In the design record
(`docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md`),
under the heading "What stops, what keeps running, and what was decided for you". Plain
sentences, one per line of a list, each naming its test in brackets. No table wider
than three columns. `docs/public/operate/auth/access-model.md` repeats the lists
without the questions. They are taken from Tasks B7 to B11 and are complete: a line is
added here whenever one of those tasks gains a row.

1. **Nothing changes owner.** A site, a package, a pipeline, a campaign or a rule keeps
   the owner it has, also when that person is removed from the account. The list of
   what rests on a row's owner (paid call keys, a package's source credential, a
   pipeline's machines, an email rule's arming, package sync), in one sentence each,
   and that a removed person reads none of it in their own session.
2. **Keeps running**, although the person it is done in the name of is not in the
   account. Each of these is a mark, and each was decided for him:
   - a shopper's form, an access code and a call on a client's deployable, from the
     first read of the site on;
   - a pipeline: its runs open, finish, can be cancelled and recovered, its heads and
     timings are saved, its notifications are sent, its old files are retired;
   - a package: its automatic deploys, and the record a manual deploy opens;
   - email: a campaign's send, a series, a journey, a newsletter's welcome, a rule's
     firing with its breaker's record and the mail a rate limit held back, the record of
     a provider bounce, the count of opens and clicks, an unsubscribe link and a
     recipient's pages in mail already sent;
   - an automation recorded under a client account keeps receiving that account's rows;
   - a wholesale application is still approved, linked, mailed and accepted;
   - a review is still requested, and a reviewer's data can still be erased;
   - a share's notice is written for a recipient who may read the file.
3. **Refused, on purpose**: what one person asked for, for themselves, once they are not
   in the account.
   - A single send made by hand is not retried.
   - Their own authored automation is not handed a client's rows, reads none of them and
     its writes there are refused.
   - The site preview's order observation.
   - An agent, a procedure replay or an app session acting for them.
   - Work they started while acting in a client account stops.
   - A direct share of a client's file with a primary person who is not in that
     account. A group share leaves that member out.
   - A transfer of a leaver's rows skips the rows in a client account the person who
     runs it is not in, and says which. It also says which organization rows the engine
     kept: none of them moves.
4. **Limits**, known and not solved.
   - What only a row's owner can do stays the owner's, and the owner may be outside the
     account: turning an email rule on or off and on; a pipeline's owner-keyed lists and
     the machines its steps run on; connecting or changing a package's source; a calls
     deployable's paid keys. The account's people edit such a row through the account
     and cannot do these. One line per kind, each with its test.
   - A rule therefore keeps running in its owner's name, and nobody else can turn it
     off and on.
   - A campaign send that the owner queued or scheduled before the account removed them
     still goes out: the job names the campaign's owner, not who pressed Send.
   - The wholesale backfill reports an application whose owner is outside as not tied.
   - An unsubscribe link from before links carried their account, signed by a person
     outside, does not record the opt-out.
   - A primary person who is not in an account still reads and edits their OWN rows
     recorded there: notes, Library files, shares they made. Intended.
   - Nobody is in an archived client account, so it is exported before it is archived.
   - A mesh hop carries neither the mark nor the fact that a role was borrowed, so
     forwarded work is judged as on `main`; a context built by hand for a person at a
     lower role is judged by that role.
5. **For him to decide.** Each with what was done meanwhile.
   - How should ownership of a built thing move, kind by kind? Meanwhile: it does not.
     D12's last clause (a removed person's things pass to the account's owner) is not
     built.
   - Does a client's app list bind primary staff who are in the account? Meanwhile: no,
     only the role binds.
   - May an explicit share cross the boundary, as the account's consent for that one
     file? Meanwhile: no.
   - Should an authored automation be handed only rows its author's tier admits, for
     everybody? Meanwhile: only the boundary is asked, and only of the people it judges;
     a client's own member still receives fields of rows they could not read, as on
     `main`.
   - The whole-user transfer reported organization rows as moved when the engine had
     kept their owner (`TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner`). Task
     B8 stops the claim. It also stops where it stands at an organization-owned row with
     no account, as on `main`.
   - Every place that marks work as unattended, where he approved two: the list by
     component, with the reason for each, is the gate's (`unattended_callers_test.go`).
   - An account's own managers see the name and email of primary staff as people they
     can add (Push A).
   - Seen on the way and not changed: erasing a reviewer returns before redacting when
     the request's own write fails.

**The screen** (read `.agents/skills/memql-ui-design/SKILL.md` and `clients/os/DESIGN.md` first).

- `AccountAccess` gains `inAccount`, `seesPeople`, `canManageMembers`, `canTransfer`;
  `AccountPerson` gains `primaryStaff?`, `placedBy?`, `placedByName?`.
- Each primary person's row says how they came to be in the account, from `placedBy`:
  "Added by <name>" (`added`), "Stayed when ownership was handed over" (`transfer`),
  "Created this account" (`creator`), "Counted or placed when client approval was run"
  (`boundary`), or "Owner". Today the screen shows the three origins Push A added as
  "added"; a test holds each wording.
- The panel that previews and runs the placement is Task B11's, not this task's.
- Somebody outside who can only set apps sees the apps control and one sentence: "This
  account has not added you. You can set which apps it may use; its owner or a manager
  adds people." The cluster owner outside sees the people, read-only, and the transfer
  control (shown on `canTransfer`, not on `actorRole === "owner"`).
- A refusal is shown in words. Map the three codes to sentences in one place:
  `account_access_refused`, `account_member_refused`, `account_domain_join_refused`.
  The raw detail stays available under it, as today.

- [ ] **Step 1:** List every statement above with the file and the test that proves it.
- [ ] **Step 2:** Write the documents. Follow `docs/DOCS_STANDARD.md`.
- [ ] **Step 3:** Write the failing screen tests in `people.test.tsx` (one per sentence above, and one that the transfer control shows for the cluster owner outside), then the screen.
- [ ] **Step 4: Run** `go test -count=1 -run 'Docs|Positioning|Claude|Glossary|Link' . ./docs/...` and `(cd clients/os && npm run typecheck && npx vitest run test/accounts)`. Expected: PASS.
- [ ] **Step 5: Commit.**

---

## Existing tests that encode the standing rule

Read, not run. "Breaks at" is the task after which the test fails; the same task
rewrites it unless another is named.

| File | Test | What it asserts today | Breaks at |
|---|---|---|---|
| `component/memql/account_access_staff_db_test.go` | `TestAccountHierarchyStaffDeveloperManagesEveryClientAccount` | A developer nobody placed manages a client account as its Developer | B4 |
| same | `TestAccountHierarchyStaffDoesNotPlacePeerStaff` | From outside, staff are offered strangers and not peers | B4 |
| same | `TestAccountHierarchyStaffCannotManageAnAlreadyPlacedPeer` | The cluster owner edits any membership from anywhere | B4 |
| same | `TestAccountHierarchyStaffManagesGroupsWithinTheAccount` | A developer outside creates groups and assigns their apps | B4 |
| same | `TestAccountHierarchyStaffDeveloperOnboardsAClient` | A developer onboards a client they were never placed in | B4 |
| same | `TestAccountHierarchyStaffDeveloperAssignsClientApps` | Kept power; only its read changes shape | B4 (stays green if it does not read `people`) |
| same | `...StaffRuleStaysOffThePrimaryAccount`, `...StaffRequiresActiveUnscopedRank` | Primary account; inactive and scoped people | Do not break |
| `component/memql/client_accounts_db_test.go` | `TestAMembershipGivenFromOutsideTheAccountDoesNotCount`, `TestAStandingRoleDoesNotApproveAboveTheRoleTheAccountGave`, `TestAnOutsideEditKeepsWhatTheAccountApproved`, `TestAnOutsideEditCannotWidenAnApproval`, `TestAnOutsideEditKeepsThePreviousOwnersPlace` | A write from outside the account is accepted and approves nothing | B4 |
| `component/memql/rowauthz_account_db_test.go` | `TestAccountGrantAdmitsStaffToEveryTiedRow` | A developer in no group reads every tied site | B2 |
| `component/memql/rowauthz_account_test.go` | `TestAccountGrantStaffReadEveryTiedRowAndNoUntiedOne`, `TestAccountScopeLowersToTheThreeCases` | An `everyAccount` scope, injected by hand, admits and lowers | Do not break: they test the scope value, which the cluster acting still gets |
| same | `TestAnAccountsReadCarriesTheTierForOperatorsOnly`, `TestAScopedRoleIsNeverAccountsStaffWhateverItsRank` | Account rows | Do not break |
| `component/memql/organization_data_plane_test.go` | `TestOrganizationReadDataDenialAppliesToAccountRowsAndOperators` | A denied data read shuts an operator's account rows | Does not break (sites 2 and 15's `RowID` half are unchanged) |
| `component/memql/pipeline_run_developer_view_db_test.go` | `TestDevelopersReadEveryPipelineRunAndWriteNone` | A developer reads a run tied to no account | Does not break |
| `component/grpc/my_access_grant_test.go` | `TestMyAccessResolvesGrantFromSessionActor` ("operator from user row"), `TestApplyAccessGrantCarriesTheStaffFlag` | An owner's reply is `every_account` with no ids | B2; rewritten in B14 |
| `component/identity/roletest/service_db_test.go` | the nine organization-role tests named in Task B12 | An owner in no account tests a client's role | B12 |
| `integrations/rbac/developer_onboards_client_db_test.go` | the onboarding test | A developer nobody placed grants a client's group its apps | B4; rewritten in B13 |
| `integrations/accounts/*_db_test.go` | export and move tests | The cluster owner exports and moves any client account | B5 |
| `integrations/identity` | any database test that transfers a leaver's rows in a client account as a cluster owner who is in none | Every row moves | B3; B8 makes the skip the stated answer |
| `clients/os/test/accounts/clientScope.test.tsx`, `organization.test.tsx`, four `harness.tsx` | staff sessions built with `everyAccount: true` | Staff choose among all clients | B14 |
| `unattended_callers_test.go` (repository root) | `TestOnlyTheServersOwnEntryPointsMarkUnattendedWork` | Two entry points call the mark, and the file that defines it | Fails when a caller is added. B4 adds one file to its list; B9 rewrites the test (one entry per component, with the borrow's name and the number of its call sites); B10 adds one entry |
| `component/campaigns/email_pages_org_db_test.go` | `TestEmailPagesShowAnOrganizationTheAutomationOwnerDidNotCreate`, `TestAnAutomationEmailNamesAnOrganizationItsOwnerDidNotCreate` | A developer's automation mails for an organization that person is not in | B3; rewritten in B9 |
| `component/campaigns/delivery_organization_db_test.go`, `newsletter_shopper_owner_db_test.go` | three tests named in Task B9, Step 4 | An owner-role person sends for a client account they created | B3 only if the creator does not end up in the account; B9 |
| `component/pipelinerun` | any test that asserts the context of a run write (`grep -n ContextWithRowVersionFence component/pipelinerun/*_test.go`) | The fence is set where the caller holds the run | Does not break (the fence is unchanged, the mark is added beside it); checked in B9 |
| `component/auth/unattended_test.go` | `TestAnUnattendedAccountIsCarriedBare`, `TestABlankUnattendedAccountMarksNothing`, `TestTheCallAccountIsNotAnUnattendedMark` | A mark set and read on one context | Do not break (the actor does not change between the mark and its read); checked in B1 |
| `component/automations/authored_*_test.go` (`authored_scheduler_test.go`, `authored_origin_firing_test.go`, `authored_owner_gate_test.go`, `authored_breaker_test.go`) | every test that fires an authored automation on an event | The event's fields are bound and the automation runs | Do not break: they build the scheduler with no `TriggerGate`, which is ungated; checked in B7 |
| `test/clustere2e/email_rule_firing_db_test.go`, `email_rule_arming_db_test.go` | the firing and arming tests | A rule's author fires for rows of the rule's account | B2 or B3 if the author is primary staff outside that account; green again at B9 (the resolver and the mark), rewritten there only if still red |
| `component/memql/client_boundary_pass_db_test.go` | every test that calls `RunClientBoundaryPass` | It answers `(done, err)` | B11 changes the result (the plan it wrote comes first); the tests are updated for that and nothing else |
| `app/*surface*_test.go`, `component/server/shopper_handler*_test.go`, `access_handler*_test.go`, the calls handlers' tests | a site read as the owner the edge stamped, in a fixture where that owner is an owner-role or developer person and the site records a client account they are not in | The site is found | B2 (the site's own row has no owner arm); green again at B9 with no edit |
| `integrations/library/share_db_test.go` | the share tests | Anybody offered by the directory can be shared with | B3 only where the recipient is primary staff outside the file's client account; B10 |
| `packs/wholesalepack`, `packs/reviewspack`, `integrations/calls`, `integrations/siteaccess`, `component/packages`, `component/pipelinerun`, `component/campaigns` | database tests whose built or record rows name a person who is primary staff outside the row's account (the usual fixture: an owner-role user who owns a client's site, package or campaign and was never placed) | The server's work in that person's name is done | B2 or B3; green again at B9 with no edit where the path is the row's own work; B15 fixes a fixture only where a PERSON acts outside their accounts |
| the files listed in Task B15 | fixture rows that name a client account, read or written by an operator who is in none | found by the matrix | B2 or B3; rewritten in B15 |

Not found by reading and left to B15: every other package's tests. A grep for test
files that create a client account finds about 180; with recording off, only the ones
whose fixture rows NAME an account (organization-owned kinds, pipelines, the packs) can
change.

## Risks and what would prove them wrong

1. **Server work that stops because of who a row names.** With nothing changing owner,
   a built row whose owner is outside its account is a normal state, and every place the
   server borrows that owner had to be found and marked: about 150 sites, read at
   several commits while other sessions were editing the tree, of which Task B9 marks
   the ones that act for a client's row. Before this ruling most of them were "the
   current owner, who is in the account"; now each is load-bearing. The first read of a
   site on a storefront, an access code or a call is the sharpest: unmarked, a client's
   whole deployable answers "no site". Caught by the tests of B9, component by
   component, each with its "mark removed by hand" half, and by
   `TestAShopperFormAnAccessCodeAndACallWorkOnASiteWhoseOwnerIsNotInTheAccount`. Not
   caught: a path nobody listed and no test reaches. Before release, on production's
   data: list every built row under a client account whose owner is primary staff and
   not in it (there will be some: that is what the placement is for), and exercise one
   of each kind on a copy.
2. **The marks are wide.** A dozen files now mark, through one borrow per component
   with dozens of call sites behind them, where the owner approved two. Each call is a
   way for a primary person's borrowed name to reach a client account that has not
   admitted them, bounded by the handler around it and by the account it read off a
   row. Three mechanisms carry all of it: the mark holds for one borrow only (B1), a
   request's scope is memoised per mark (B2), and the engine's own read of an account
   (B7). A caller that marks before it borrows gets no mark, silently. Caught by the
   gate, which counts every call site of every component's borrow, by
   `TestTheMarkHoldsOnlyForThePersonItWasSetFor` (B1),
   `TestAMarkAddedInsideARequestIsSeenByItsScope` (B2), and
   `TestARuleKeepsFiringWhenItsAuthorIsNotInTheAccount` (B9), which must fire through
   the builtin. A reviewer should read those and the gate before anything else in Tasks
   B7 to B10.
3. **What only an owner can do, with the owner outside.** A client's rule keeps sending
   and nobody in the account can turn it off and on; a pipeline is in nobody's
   owner-keyed list; a package's source cannot be changed; a calls deployable's keys are
   its owner's. None of that is new, and all of it now lasts, because the person is not
   coming back by a hand-on. A campaign send the outside owner queued still goes out.
   These are stated limits with a test each (B9) and the first question on the owner's
   list (B16): how ownership of a built thing should move, kind by kind.
4. **Between the deploy and the owner's click, primary people work in fewer accounts
   than they did the day before.** The boundary is on from the deploy and the placement
   waits for the cluster owner. Until he runs it, a developer who built a client's site
   cannot open it. The run happens once, can move a client account to the primary owner,
   and writes memberships under the account authority lock. Caught by
   `TestThePreviewWritesNothingAndTheRunDoesWhatItShowed`, `TestTwoReplicasRunItOnce` and
   `TestTheRunSeesAChangeMadeAfterThePreview` (B11). Not caught by any test: that he
   knows to do it. The deploy's own notes must say so first (Task B16).
5. **Every staff request now reads who they are in.** One user row, the account rows,
   the person's own membership rows and their groups, on every request, cache hits
   included; and for a person in at least one client account, one read of the five
   directory concepts on a request that decides anything in such an account. Before,
   an operator's request read none of it, and production's database is already short of
   CPU. Task B1 keeps the directory to one read per request whatever the number of
   accounts, pinned by `TestAccountStatesOfOneRequestShareOneDirectoryRead` (B1) and
   `TestAPrimaryPersonInThreeAccountsReadsNoMoreThanInOne` (B4), and
   `TestAStreamReadsMembershipAtMostOncePerWindow` (B6) pins the stream. None of those
   says what it costs under production's load: measure statements and time per read for
   a judged caller, before and after, on a database shaped like production's.
6. **The shell shows staff the wrong things.** A primary person's `MyAccess` reply
   changes shape and they start receiving per-organization answers, which flips ten
   reads of `everyAccount` and every `holdsForOrganization` call for them. Caught by the
   B14 tests; the untied-row case by `holdsForOrganization.test.ts`. What they do not
   catch is a surface nobody listed: walk the Users, Identity, Deployables, Pipelines,
   Email and Accounts apps as a primary developer in one client account before the push.
7. **The SQL predicate and the row gate disagree, and a page comes back short.** Both
   read one lowered expression, so they can only disagree where SQL and Go read a jsonb
   value differently. Caught by `TestTheBoundarySqlMatchesTheRowGate` (B1, nine account
   shapes) and `TestAPageOfAKindWithAClientsRowsComesBackFull` (B2).
8. **A cached answer outlives a removal, on this replica or another.** Caught by
   `TestBeingAddedOpensTheClientsRowsOnAnotherReplica` (B2), which adds and removes with
   no wait, and `TestAnUndeclaredKindIsCutForAJudgedReaderOnly` (B2) for the kinds whose
   key carries no actor.
9. **The server's own actors are judged and something stops.** They are told apart by
   id prefix and by `Synthetic`. Caught by `TestWhoTheBoundaryJudges` (B1),
   `TestTheClusterActingStillWritesAClientsRows` (B3) and
   `TestAuthoredAutomationsOfAClientAreStillRearmed` (B2). A new owner-role actor whose
   id is under neither prefix would be judged; a gate that walks every hand-built
   `AccessContext` with an operator role would close that, and is not in this plan.
   Every such actor found by reading today is under `system:` or `cluster:`, except the
   one Task B2 flags.
10. **A person seen at a lower role than their own is not judged.** A context built by
   hand as `{UserId: person, Role: writer}` with neither `Unranked` nor `RoleStandIn`
   (the authoring writers, `app/mcp_automation_runner.go:281`, restored work under a
   lower ceiling) takes the member path, where a membership that does not place them
   still counts. It opens nothing they do not have on `main`, and it loses nothing
   either: `resolveAccountScope` reads the role ON THE CONTEXT unless the actor is
   `Unranked`, so such a context is on the member path today as well (the audit asked;
   this is the answer). A test that plants such a
   membership for a developer and reads through `AuthorContext` (judged, has
   `RoleStandIn`) and through the hand-built form shows the difference.
11. **A leaver's skipped rows stay with the leaver, and a transfer may already be
    claiming moves that did not happen.** Task B8 makes the transfer finish and say what
    it left. The engine puts the old owner back on an account's shared rows (confirmed
    on `main`), so B8 also stops counting those as moved, and moves none. A leaver's
    built rows therefore go on naming somebody who is gone. What the server does in a
    deactivated person's name is what it does on `main`: the boundary does not judge
    them, so no mark changes it.
    `TestATransferMovesWhatItMayAndListsWhatItSkipped` and
    `TestARowTheEngineKeptIsReportedAsNotMoved` (B8) pin the answers; the screen that runs
    a transfer must show the list, which is not in this plan.
12. **A nested call under another actor inherits the outer caller's account scope.**
    The request's scope is resolved once per unattended account, for the first actor
    that asks (`accountScopeFromContext`, `rowauthz_account.go:317`), and a call made
    under borrowed authority inside that request reuses it. Today an operator's outer
    scope is every account, so a nested read is admitted by the account arm whoever it
    borrows; after Task B2 the outer scope is that person's accounts, and a nested
    borrowed read that relied on the account arm returns less. Nothing opens: the
    boundary's own predicate is per actor (Task B1). It is also why the engine's read of
    a row's account is not an `Execute` (Task B7): a system actor resolving the shared
    scope first would hand every account to the reads that follow. Not found by reading
    where else it bites; the matrix of B15 is what shows it.
13. **Nobody is in an archived client account.** `clientAccountRoles` counts active
    accounts, so once a client account is archived its rows are read by no primary
    person, its owner included, and it cannot be exported. Today staff still read them.
    `TestAnArchivedClientAccountsRowsAreReadByNobodyFromThePrimarySide` (B2) states it;
    the documents of B16 must say "export before archiving".

## Questions for the controller

None blocks. Everything ruled is folded in. Five things the controller should know
about how the last rulings were carried out; each can be struck without touching the
rest.

1. **A campaign's queued send is the row's own work, not a person's wish.** The ruling
   keeps a send "that a person asked for" refused when that person is outside. The job
   does not record who asked: `startSend` writes `CampaignOwnerUserID: campaign.OwnerUserID`
   (`capabilities.go:283`). With nothing changing owner, refusing the drain when that
   owner is outside would stop the client's own people sending their own campaign, so
   the drain is marked. What stays a person's wish is a single send made by hand, whose
   delivery names the sender. The cost: a send the outside owner queued before the
   account removed them cannot be told apart, and goes out. Telling them apart needs
   the job to record who pressed Send, which is a new field and is not planned.
2. **The gate.** One unexported borrow per component, one listed file per component,
   and the gate pins the number of call sites of each borrow, so a new caller inside a
   component still trips it. Rewritten on `go/parser`, which also closes the comment
   filter the review found. `shopper_handler.go`, `access_handler.go` and
   `library/share.go` keep one direct call each.
3. **The three public surfaces read the site before any mark.** That is where a
   deployable whose owner is outside would have failed first. They try the plain read,
   and only when it is empty ask the engine for the site's account, mark, read again,
   and require the row's owner to equal the stamped owner (under a mark the account's
   arm could admit somebody who is not the owner). No extra read for a site whose owner
   is in its account.
4. **`RunClientBoundaryPass` gains a first result** (the plan it wrote), so Push A's
   tests of it are updated for the signature. The preview and the run share one
   decision function; the run recomputes under the locks, so its answer can differ from
   a preview read earlier, and the panel shows the answer.
5. **An email rule can only be armed by a cluster role that may author** (`activate.go:143`),
   so a client's own member never arms one. The earlier note that such a member's rule
   stops when they leave was wrong and is gone; what is true is the limit in Task B9:
   nobody but the rule's owner can turn it off and on.

---

## The matrix before each push

From the worktree, with `S` as in Global Constraints:

- `"$S/engine-verify2.sh" "$PWD" "$S/engine-logs/<name>U" checks tags gotests tagtests gates routing os sdkts gitleaks modules`
- `"$S/db-run.sh" "$PWD" "$S/engine-logs/<name>D" <class> <alarm> <packages>` for the classes `memql`, `packages`, `campaigns` with `emailstats`, `calls`, `work`, `library`, `release`, `installation`, `shopify`, `datasync`, `wholesale`, `storestats` and `default`, in two streams.
- `agent` and `conformance` through `engine-verify2.sh`.

Every line of both `summary.txt` files says PASS, and no `*.tests.txt` has a line starting `fail`.
