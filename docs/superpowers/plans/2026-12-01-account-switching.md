# Account switching Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A person who belongs to several accounts chooses which account a sign-in session acts in, at sign-in and from Profile, and the engine holds that session to the role the account gave them, on every read and write.

**Architecture:** Four pushes to `main`, what adds before what takes away. Push 1 records each session's account in a table keyed by the token's session id and answers the list and the switch, narrowing nothing. Push 2 is MemQL OS: the sign-in list, the account's name in the dock, the shell's list of accounts (Profile > Accounts) and the reload. Push 3 adds what the narrowing needs: one row per person per account, Pipelines as an organization app, the goal's account for work done later, the forwarded field and the build check. Push 4 narrows: the session's account becomes the scope and the boundary's allowed set for everybody acting in an account, an operator's cluster role counts as `user` inside a client account, the cluster tools are barred there, and the filing pickers go.

**Tech Stack:** Go 1.26, Postgres with TimescaleDB through `bun`, the MemQL DSL under `dsl/`, React and TypeScript under `clients/os`, the TypeScript SDK under `sdk/ts`.

**Spec:** `docs/superpowers/specs/2026-12-01-account-switching-design.md`, approved by the owner on 2026-12-01. Read it first, then the two records it builds on: `2026-11-12-accounts-program-design.md` (P24 to P36) and `2026-11-28-client-approval-and-required-accounts-design.md` (the boundary this narrows).

## Before starting

- [ ] Client approval push B is on `main`: its design record's status line says so and `component/memql/client_boundary.go` is on `main`.
- [ ] Client approval has recorded and built the Option A interim rule (the primary owner keeps every client's cluster-owner-tier records as himself). Find where it is built; Task 4.5 conditions it.
- [ ] Each push starts from the `main` that holds the push before it. The owner pushes, or tells the session to.

## Global Constraints

- "The session's account" is read only through `auth.SessionAccountFromContext` (Task 1.2). It holds only while the context's actor is the person it was bound for, as `auth.UnattendedAccountFromContext` does. Nothing else answers it.
- "In an account" is client approval's answer and nothing else: a membership that counts (`clientAccountRoles`, `inAccount`), being the account's owner, or primary staff in the primary account by rule (`auth.IsClusterOperator` of the stored role).
- One answer in four places: the SQL predicate, the row gate, subscriptions and the write guard.
- No configuration switch and no environment variable.
- No new HTTP route. The list and the switch are builtins on the stream (Endpoint Protocol Policy, `CLAUDE.md`).
- Tokens, refresh and the identity service do not change, except the engine code identity already calls (invitation acceptance).
- Concept fields and enum values are only added. After a concept change run `make concept-snapshot` and `make sdk-gen` and commit what they write.
- A new migration is named after the newest one on `main` when the task starts, and changes the pinned count in `embed_inventory_test.go`.
- A decision that crosses replicas gets a test with two engines over one Postgres (`livenessEngines(t)`, `component/memql/liveness_storage_db_test.go`), or a cluster test under `test/clustere2e/` when it needs the gRPC stream.
- Database tests skip without a database. Run them against the local test container (`memql-testdb`, `127.0.0.1:55432`, `?sslmode=disable`; port 5432 is the k3d load balancer and accepts then drops) with `MEMQL_REQUIRE_DB=1` and a database of the task's own, created with the TimescaleDB, `uuid-ossp`, `pgcrypto` and `vector` extensions and dropped when the task is done. Database trees run with `-p=1`.
- Verify with `make test`, never `go test ./...` (it misses the engine). Before a push, also the go-checks lanes (`sdk-gen-check`, gitleaks, module integrity, the tag lanes) and the MemQL OS suite.
- A wire change the shell depends on (a new `MyAccessResult` field, a new builtin) is called out in the commit body for the frontend team.
- Stage files by explicit path. End every commit message with the attribution line the session's instructions give. No emojis. A comment says why a branch exists, not what the line does.
- Do not push. The session that owns this plan pushes after the whole matrix passes, when the owner says so.

## Review Focus

1. **A switch through one replica, a stream open on another.** The stream closes within two seconds, and a new stream acts in the new account. Tasks 1.6, 1.7.
2. **A person's own row in an account they have left.** Still theirs to read and edit from whatever account they act in, after Push 4. Task 4.2.
3. **The primary owner.** Acting in a client account he reaches no system record and no cluster tool; acting in the primary account he reaches every client's cluster-owner-tier records. Tasks 4.3 to 4.5.
4. **Server work for a client's site** (a shopper form, an access code, a deploy, a send) keeps running after Push 4. Task 4.10's matrix and client approval's unattended tests.
5. **Administering a client account from the primary account** (D14) works act by act after Push 4. Task 4.6.
6. **A session whose account's rules deny it Profile** can still switch. Tasks 2.3, 2.4.
7. **A page of a kind holding several accounts' rows** comes back full for a session in one of them. Task 4.2.
8. **A rolling deploy.** A node of the previous release ignores the new table and answers as before; a forward from such a node carries no session account and is judged as today. Tasks 1.1, 3.4, 4.7.

---

# Push 1: the engine records the session's account

Narrows nothing. A person in two accounts still reads both after this push.

## Task 1.1: The two tables

**Files:**
- Create: `component/database/memory-nodes/migrations/<next>_session_account.up.sql` and `.down.sql`
- Modify: `component/database/memory-nodes/embed_inventory_test.go` (the pinned count)
- Test: `component/database/memory-nodes/session_account_migration_test.go` (create)

- [ ] `session_account`: `session_id text PRIMARY KEY` (the bare id of the `v1:identity:authSession` row, the token's `sid`), `user_id text NOT NULL`, `account_id text NOT NULL DEFAULT ''` (bare id; empty is no account), `set_by text NOT NULL CHECK (set_by IN ('default','chosen','door'))`, `set_at timestamptz NOT NULL`, `node_id text NOT NULL DEFAULT ''`. Index on `(user_id)`.
- [ ] `account_last_used`: `user_id text PRIMARY KEY`, `account_id text NOT NULL`, `set_at timestamptz NOT NULL`.
- [ ] Plain tables, not concepts, for the record's section 1 reason (an identity node of the previous release refuses to rewrite a session row carrying an undeclared field). Say so in the migration's comment.
- [ ] Migration test: up and down round-trip over temporary copies, as `role_test_session_account_migration_test.go` does.

**Done when:** the migration test passes against a real Postgres and the inventory count matches.

## Task 1.2: The context key

**Files:**
- Create: `component/auth/session_account.go`
- Test: `component/auth/session_account_test.go`

```go
// SessionAccount is the one account a context acts in: the account a person's
// sign-in session chose, or the account of the work done in their name.
type SessionAccount struct {
	Account string // bare id; "" is no account
	SetBy   string // "default", "chosen", "door", "work" or "forwarded"
}

func ContextWithSessionAccount(ctx context.Context, actorUserID string, a SessionAccount) context.Context
// SessionAccountFromContext answers only while the context's actor is the person
// it was bound for, so a borrow of somebody else's authority never inherits it.
func SessionAccountFromContext(ctx context.Context) (SessionAccount, bool)
```

- [ ] Mirror `auth.ContextWithUnattendedAccount` (`component/auth/unattended.go`): a context key, not an `AccessContext` field, because about a hundred call sites rebuild that struct beneath one call (`call_account.go`'s header says why).
- [ ] Tests: answers for the bound person; answers nothing once the actor is another person; the innermost binding wins; an empty account is "no account", distinct from "not bound".

## Task 1.3: Reading, defaulting and switching

**Files:**
- Create: `component/memql/session_account.go`, `component/memql/front_door_account.go`
- Test: `component/memql/session_account_db_test.go`

```go
type PersonAccount struct {
	AccountID string // bare
	Name      string
	Primary   bool   // the `self` account
	Role      string // the role the account gives the person: Owner, Developer, Admin, Member, Viewer, or the cluster role in the primary account
}

func (e *MemQLEngine) PersonAccounts(ctx context.Context, userID string) ([]PersonAccount, error)
// SessionAccountFor reads the session's row, or writes the default (record, section 2).
// door is the bare account of the live front door the request came through, or "".
func (e *MemQLEngine) SessionAccountFor(ctx context.Context, sessionID, userID, door string) (auth.SessionAccount, error)
func (e *MemQLEngine) SwitchSessionAccount(ctx context.Context, sessionID, userID, account string) error
func (e *MemQLEngine) frontDoorAccountFor(ctx context.Context, host string) string
```

- [ ] `PersonAccounts`: the primary account when the person is primary staff or a member of `acct-self`; every client account `clientAccountRoles` places them in (primary staff) or their memberships name (anybody else), plus accounts they own; active accounts only; the primary account first, then by name. Read fresh (`memql.ContextWithFreshRead`), never from the result cache.
- [ ] `SessionAccountFor`: the record's section 2 rules in order (door when the person is in it, written as `door`; last account while they are in it and it is active; the only account; `CallAccount`; none), insert-if-absent so two replicas racing on a first request write one row.
- [ ] `SwitchSessionAccount`: refuses an account the person is not in or that is archived (`account_switch_refused`); writes the session row as `chosen` and the person's last account in one transaction.
- [ ] `frontDoorAccountFor`: strips the request host to a reserved name and looks it up against a live `v1:platform:accountFrontDoor` row, read as the deployment and cached for a minute, never trusting the host alone (the rule `component/identity/frontdoor.go` follows). A miss answers "".
- [ ] Tests (real engines): `TestASessionStartsInThePersonsLastAccount`, `TestALastAccountThePersonLeftIsNotUsed`, `TestAnArchivedLastAccountIsNotUsed`, `TestASessionStartsInTheOnlyAccount`, `TestPrimaryStaffWithNoLastAccountStartInThePrimaryAccount`, `TestASessionThroughAFrontDoorStartsInItsAccountAsChosen`, `TestAFrontDoorAccountThePersonIsNotInIsNotUsed`, `TestTwoReplicasStartingOneSessionWriteOneRow`, `TestPersonAccountsListsTheRoleInEachAccount`, `TestPersonAccountsLeavesOutAPlaceThatDoesNotCount` (a primary person's self-given membership).

## Task 1.4: The list and the switch on the stream

**Files:**
- Modify: `dsl/accounts/builtins.memql` (beside `accountAccess`), its Go handlers in `component/memql`
- Modify: `component/grpc/memql.proto` (`MyAccessResult`: `session_account_id`, `session_account_set_by`), `component/grpc/my_access_handler.go`, `component/grpc/my_access_grant.go`
- Modify: `dsl/identity/concepts.memql` (`authActivity.action` gains `account_chosen` and `account_switched`; fields `fromAccountId`, `toAccountId`)
- Regenerate: the proto code, `make sdk-gen`, `make concept-snapshot`
- Test: `component/memql/session_account_switch_db_test.go`, `component/grpc/my_access_session_account_test.go`

- [ ] `myAccounts {}`: the caller's `PersonAccounts` and how their session's account was set. Refused outside a person's own session.
- [ ] `accountSwitch { accountId }`: `auth.RequirePersonSession`, then `SwitchSessionAccount` for the caller's own session id; writes one `authActivity` row (`account_chosen` when the row was `default`, else `account_switched`) with both accounts; a refusal writes an `auditEvent` (`account_switch_refused`); publishes the announcement of Task 1.6.
- [ ] `MyAccess` reports the session's account and `set_by`; absent for a context with no session.
- [ ] Tests: `TestASwitchNeedsThePersonsOwnSession` (an app session, a badge, a forwarded context and the operator credential are refused), `TestASwitchToAnAccountThePersonIsNotInIsRefusedAndAudited`, `TestASwitchWritesTheSessionTheLastAccountAndOneActivityRow`, `TestTheFirstChoiceIsRecordedAsChosen`, `TestMyAccessNamesTheSessionsAccountAndHowItWasSet`.

## Task 1.5: Binding the account where a session is served

**Files:**
- Modify: `component/grpc/server.go` (`ensureAccess`, `handleRotateAuth`, the per-request context at `auth.ContextWithAccess`)
- Modify: `component/server/http_access.go` (the bff's HTTP actor from claims), `component/mcp/http.go` (OAuth sessions)
- Test: `component/grpc/session_account_stream_test.go`, `component/server/session_account_http_test.go`

- [ ] At stream open, after `LoadFromClaims` sets the sign-in mark and when the claims carry `sid`: `SessionAccountFor(sid, userID, frontDoorAccountFor(<the request's :authority>))`; keep it on the stream beside `access`; bind it into every request context the stream builds. Read it again at an in-stream token rotation.
- [ ] The bff's HTTP routes that act for a person (the Library's file routes, the account export download) and the MCP node's OAuth sessions bind it the same way, by `sid`.
- [ ] A failed read of the row binds "no account" (`Account: ""`, `SetBy: "default"`) for that request and logs it; Push 4 makes that fail closed.
- [ ] Tests: a stream's requests carry the account; a rotation re-reads it; an HTTP route carries it; a token without `sid` binds nothing.

## Task 1.6: A switch announces itself, and streams close

**Files:**
- Modify: `component/memql/session_account.go` (publish), `component/grpc/server.go` (a registry of open streams by session id; close on the announcement), the routing rule registration (`node.RegisterRoutingRule`)
- Test: `test/clustere2e/session_account_switch_test.go` or a two-engine test in `component/grpc`

- [ ] A switch publishes `session.account.changed` naming the session, broadcast to every node that serves streams by a routing rule (a pub/sub with no rule dies silently across nodes, `CLAUDE.md`).
- [ ] The stream server keeps open streams by session id and closes a session's streams on the announcement with the reason `account_switched`.
- [ ] A busy stream re-reads its row at most every two seconds while events arrive or requests come in, and closes on a change; an idle stream reads nothing.
- [ ] Test: `TestASwitchThroughOneReplicaClosesTheSessionsStreamOnAnother` (within two seconds); `TestABusyStreamCatchesAMissedAnnouncement`.

## Task 1.7: New rows follow the session

**Files:**
- Modify: `component/memql/call_account.go` (a rule after "what an entry point stated"), `component/memql/organization_ownership.go` (`organizationDefaultAccount`), `component/memql/account_invitation_accept.go`
- Test: `component/memql/session_account_stamp_db_test.go`

- [ ] `CallAccount`: after an entry point's statement, the session's account when the context carries a non-empty one for this actor; an empty one falls through to today's rules (the day-one list among them). Update the file header's ordered list.
- [ ] `organizationDefaultAccount`: a session's account is the default, so a person in several accounts is no longer refused `organization_required` from a session. A payload naming another account is still checked as today (Push 4 narrows it).
- [ ] Invitation acceptance writes the invited account as the person's last account.
- [ ] Tests: `TestANewRowRecordsTheSessionsAccount`, `TestAnOrganizationCreateDefaultsToTheSessionsAccount`, `TestAcceptingAnInvitationMakesItsAccountTheLastAccount`, `TestPushOneNarrowsNothing` (a person in two accounts reads both).

## Task 1.8: Documents and the matrix

- [ ] `docs/public/operate/auth/access-model.md`: a section "The account a session acts in" (recorded, defaulted, switched, announced; nothing narrowed yet), and `MyAccess`.
- [ ] The design record's status line.
- [ ] The whole matrix, then hand the push to the owner.

---

# Push 2: MemQL OS shows the list, the dock name and the accounts

Interface work: load `.agents/skills/memql-ui-design/SKILL.md` first and follow `clients/os/DESIGN.md`.

## Task 2.1: What the shell reads

**Files:**
- Modify: `clients/os/src/modules/profile/access.ts` (`ProfileAccess.sessionAccountId`, `sessionAccountSetBy`), `clients/os/src/modules/profile/useResolvedAccess.ts`, `sdk/ts` (the two builtins)
- Create: `clients/os/src/chrome/accounts/useMyAccounts.ts`, `clients/os/src/chrome/accounts/switchAccount.ts`
- Test: `clients/os/test/accounts-switching/reads.test.ts`

- [ ] Feature detection: an engine that reports no session account gets no list and no switch.
- [ ] `useMyAccounts()` reads `myAccounts` once per connection and after a refused switch.

## Task 2.2: The sign-in list

**Files:**
- Modify: `clients/os/src/chrome/CoreGate.tsx` (or the step between `AuthProvider` and the desktop that the code shows is the right seat)
- Create: `clients/os/src/chrome/accounts/AccountList.tsx`, `clients/os/src/chrome/accounts/ChooseAccount.tsx`
- Test: `clients/os/test/accounts-switching/signIn.test.tsx`

- [ ] When `sessionAccountSetBy === "default"` and the person has two or more accounts: `EntryLayout` with "Choose an account", `RecordList`/`RecordRow` rows (name; role as a quiet fact; "Primary account" on `self`; the kit's state word on the default), the default selected, Continue as the one act. Enter continues. Continue calls `accountSwitch` and only then lets the desktop load.
- [ ] A front door session (`set_by === "door"`) skips it. A person on a front door who is not in its account sees one sentence and Sign out.
- [ ] Tests: shown only with two or more accounts and a default; Continue and Enter; a one-account person never sees it; a refused choice reads the list again.

## Task 2.3: The shell's list of accounts, the dock name and the phone title

**Files:**
- Modify: `clients/os/src/chrome/Dock.tsx` (status group: the account's name left of `ProfileButton`), `clients/os/src/chrome/PhoneShell.tsx` (home title)
- Create: `clients/os/src/chrome/accounts/AccountsPanel.tsx` (the list as a shell surface)
- Test: `clients/os/test/accounts-switching/dock.test.tsx`

- [ ] The name shows only for a person in two or more accounts. Pressing it opens Profile at Accounts when Profile is open to them, and the shell's own list otherwise, so a session denied Profile can still switch.
- [ ] On a phone the home title reads the account's name where it says "MemQL OS"; inside an app it reads the app's name.

## Task 2.4: Profile > Accounts and the switch

**Files:**
- Modify: `clients/os/src/apps/registry.tsx` (Profile's sections: Accounts after Profile, shown only for two or more accounts), `clients/os/src/apps/profile/ProfileApp.tsx`
- Test: `clients/os/test/accounts-switching/switch.test.tsx`

- [ ] Pressing another account switches. With windows other than Profile open, `InPlaceAsk` asks first ("Switch to <account>? Your open windows close."); with none, it switches at once.
- [ ] After `accountSwitch` answers, the shell posts on a `BroadcastChannel` for the session and reloads the page, which draws the loading screen and builds a fresh connection, live collections, capabilities and `MyAccess` (a reload also clears module state such as `system/roles.ts`, which sign-out does not).
- [ ] Another tab that hears the broadcast reloads. A stream closed with `account_switched` or `account_left` reloads.
- [ ] Tests: the in-place question with windows open and not without; the reload; the other tab; a refused switch.

## Task 2.5: Local state per account

**Files:**
- Modify: `clients/os/src/system/store.ts` (`memql-os-desktop-v1`), every `memql-os-*` app-settings key that holds an account's content (find them), `clients/os/src/apps/accounts/clientScope.ts`
- Test: `clients/os/test/accounts-switching/storage.test.ts`

- [ ] Key the desktop cache, the apps' stored views and the stored client scope by person and account; read an old unkeyed value once into the session's account. Theme and Ask preferences (`askSettings.ts`) stay keyed by person.

## Task 2.6: Filing defaults, fixtures, documents

- [ ] `clients/os/src/apps/accounts/organization.ts`: the session's account is the default organization.
- [ ] A QA fixture scene (`clients/os/qa/accounts-switching.html` and `.tsx`): the sign-in list, the dock name, Profile > Accounts, the in-place question, the front door refusal; desktop and phone, light and dark, reduced motion. Record the screenshots review.
- [ ] `clients/os/README.md`: replace the "account switching depends on the unimplemented piece" paragraph.
- [ ] The OS suite, production and test typechecks, the production build, then the matrix.

---

# Push 3: what the narrowing needs

## Task 3.1: One row per person per account, and the theme's own place

**Files:**
- Modify: `dsl/os/mutations.memql` (the desktop's id), the language's actor shape if `actor.accountId` is added (`docs/public/language/memql.md`, the actor-shape gate), the writers of `operatorMemory`, `consolidationCursor` and the per-person seeded agents (find them; `operatorMemory` may have none)
- Create: a per-person appearance row for the theme pack (`@belongsTo(cluster)`, owned by the person), and its OS read and write
- Test: `component/memql/per_account_rows_db_test.go`, `clients/os/test/accounts-switching/appearance.test.tsx`

- [ ] The desktop's id derives from the person and the session's account. The DSL needs the account: add `actor.accountId` (the session's account, empty for none) to the actor envelope, add-only, documented in `memql.md`, or route the save through a builtin; choose and say why.
- [ ] Each one-per-person row is found and made per account; an existing row stays the row of the account it was stamped with.
- [ ] The theme pack moves to the per-person row; the OS copies an existing desktop's theme there once.

## Task 3.2: Pipelines as an organization app (S3)

**Files:**
- Modify: `component/memql/organization_ownership.go` (`organizationApp`: `v1:pipelines:` to `app:pipelines`), `component/memql/account_access_policy.go` (`accountHierarchyDecision`: `app:pipelines` in a client account needs Developer or above), `component/memql/account_access.go` (the app list accepts `app:pipelines`), `component/server/artifact_handler.go` and the `pipelineRunView` construct (a run's files to a non-owner: "Developer or above in the run's account" when the session acts in a client account, the cluster rank otherwise), `clients/os/src/apps/accounts/AccountAccessEditor.tsx` (offers Pipelines)
- Create: a one-time pass that gives `app:pipelines` to every client account that has a pipeline, written by the account access writer under the account authority lock, recorded in a table of its own, idempotent
- Test: `component/memql/pipelines_in_client_account_db_test.go`

- [ ] Pipeline, run and channel rows keep their account arm. Acts stay the pipeline owner's.
- [ ] Tests: an account Developer opens Pipelines and a run's files when the list holds it; an Admin, a Member and a Viewer do not; the pass gives it once, to accounts with a pipeline only, and a second run writes nothing.

## Task 3.3: Work in a goal's account

**Files:**
- Modify: `component/auth/persisted_owner.go` (`ContextWithPersistedOwner` callers: `component/work/run_authority.go`, `compile.go`), `integrations/work/dispatch.go` (`OpenDirectGoal`), `component/mcp/delegated_tools.go` (app sessions), `app/procedure_dispatch.go` (replays), `component/memql/authored_scheduler.go` (`AuthorContext`), `component/automations/executor.go` and `resume.go`
- Test: `component/memql/work_account_db_test.go`

- [ ] Each binds `auth.ContextWithSessionAccount` with `SetBy: "work"`: a run, its restored owner, its agents, app sessions and replays the goal's account; an automation a row triggered that row's account; an authored automation its own.
- [ ] Tests: `TestAGoalStartedInOneAccountKeepsItAfterASwitch`, `TestAnAppSessionActsInItsRunsAccount`, `TestAReplayActsInItsGoalsAccount`.

## Task 3.4: The forwarded field

**Files:**
- Modify: `component/auth/forward_authority.go` (`SessionAccount`, `SessionAccountSet`), `component/node/node.proto` (two fields after `account_id = 16`), `component/node/forwarded_authority.go`, `component/auth/forward.go` (`VerifyForwardedAuthority`, `BindForwardedContext`, `ForwardedAuthorityFromContext`), `auth.ForwardedAuthorityForUser` callers that mint for work (`persisted_owner.go`, `pipelinesteps/fleet.go`, `deployer_fleet.go`, `mcp/delegated_tools.go`)
- Test: `component/grpc/ai_forward_session_account_test.go`, `integrations/agent/worker/forward_hop_test.go`

- [ ] "No account" is sent explicitly (`SessionAccountSet` true, empty account), so an absent field means only "a node that does not know". The receiver binds it with `SetBy: "forwarded"`. Do not bump `ForwardedAuthorityVersion`: each release would refuse the other's forwards.
- [ ] Tests: a forwarded AI call and a worker forward carry it; a forward with no field binds nothing.

## Task 3.5: The build check of section 6, rule 4

**Files:**
- Create: `component/memql/session_account_callers_test.go` (or beside `unattended_callers_test.go`)

- [ ] List every place that builds a person's actor context with neither a session account nor a work account (borrowed authority that states none, the badge path, an HTTP route whose token carries no session), each with its reason. A new one fails the check until it states an account or joins the list.

## Task 3.6: Documents and the matrix

- [ ] `access-model.md` (work's account, the forwarded field), `memql.md` if `actor.accountId` is added, the pipelines and deployables runbooks (Pipelines in a client account), the release note line for the Pipelines pass.
- [ ] The whole matrix.

---

# Push 4: the narrowing

## Task 4.1: The scope

**Files:**
- Modify: `component/memql/rowauthz_account.go` (`resolveAccountScopeMarked`: a first branch for a context that carries a session account for its actor)
- Test: `component/memql/session_account_scope_db_test.go`

- [ ] The scope is the session's account alone (an empty account is an empty scope), with a fingerprint naming it, so the result cache's `account:` term moves with it. Add a cache term for plans with no account node (`planCacheSignature`, `engine.go`).
- [ ] A context with the sign-in mark and `sid` but no bound account fails closed: an empty scope.

## Task 4.2: The predicate, in four places

**Files:**
- Modify: `component/memql/client_boundary.go` (who is judged: anybody whose context carries a session account; the allowed set: that account), the lowered predicate and its row half, `component/memql/rowauthz_subscription.go` and `component/grpc/server.go` (the stream's `rankCtx` carries the narrowed scope), the write guard
- Test: `component/memql/session_account_boundary_db_test.go`

- [ ] On every kind that records an account, a row passes when it records the session's account; or records none and its kind's rule admits it; or names the person as its owner and records an account they are **not** in. The person's account set is lowered as a list, so the SQL and the row gate answer from one expression.
- [ ] Account administration kinds (`group`, `groupMembership`, `invitation`, `accessRequest`) are left out of this predicate and keep client approval's rules.
- [ ] Writes: the stored row and the row about to be stored are both asked; an edit of the person's own row in an account they are not in passes.
- [ ] Tests: `TestASessionReadsOnlyItsAccountsRows`, `TestAPageOfSeveralAccountsRowsComesBackFull`, `TestAStreamInOneAccountReceivesNothingOfAnother`, `TestAPersonsOwnRowInAnAccountTheyLeftStaysTheirs`, `TestAPersonsOwnRowInAnotherAccountTheyAreInWaitsThere`, `TestTheSqlAndTheRowGateAgree`, `TestAWriteToAnotherAccountsRowIsRefused`, `TestAClusterProvidedRowIsReadInEveryAccountAndChangedOnlyFromThePrimary`.

## Task 4.3: The role inside a client account

**Files:**
- Create: `component/memql/session_role.go` (`effectiveRoleInAccount(stored auth.Role, account string) auth.Role`: an operator's role counts as `user` in a client account; any other role as itself)
- Modify: where the stream sets `AccessContext.Role` from the stored role (`ensureAccess`), the stand-in re-read (`organizationUserRole`), the boundary's stored-role reads, `MyAccess` (it reports the role that counts)
- Test: `component/memql/session_role_db_test.go`

- [ ] The cluster-owner tier, the write escape, operator rank, read floors and `@requiresRank` floors then follow from the role that counts. Model access does not: `clusterAccountOpenTo` keeps reading the stored role.
- [ ] Tests: `TestThePrimaryOwnerPlacedAsAViewerOnlyReads`, `TestAPlacedPrimaryDeveloperReachesWhatTheAccountsDeveloperReaches`, `TestNoReadFloorReachesInsideAClientAccount` (closes client approval's limit), `TestAnAccountRoleRaisesNobodyAboveTheirClusterRole`, `TestWhoPaysForAModelCallDoesNotChangeWithTheAccount`.

## Task 4.4: The cluster tools

**Files:**
- Modify: `component/auth/rbac_assignment.go` (`ScopedRoleMayUse` gains whether the context acts in a client account, and bars there what it bars for a scoped role plus `app:accounts`, `app:identity` and `app:fleet`), its callers in `auth.CapableFor`, `integrations/rbac/grants.go` (`effectiveCapabilitiesForActor`)
- Test: `component/auth/scoped_role_session_test.go`, `integrations/rbac/session_account_capabilities_test.go`

- [ ] A grant cannot add a cluster tool in a client account. Profile, the list of accounts, Sign out and API keys stay outside any account's app list.
- [ ] Tests: the primary owner in a client account holds no cluster tool, a grant included; API keys stay reachable; Profile denied by an account still leaves the switch.

## Task 4.5: System records and Option A

- [ ] In a client account the role cap already removes the cluster-owner tier; the log builtins' admin floor refuses, so the apps' Logs sections hide. Test both.
- [ ] Condition client approval's Option A rule on "no session account, or the primary account". Tests: `TestThePrimaryOwnerInThePrimaryAccountReadsAClientsStoreMirror`, `TestThePrimaryOwnerInAClientAccountReadsNoSystemRecord`.

## Task 4.6: Administration from the primary account

- [ ] Database tests, acting in the primary account on a client account: rename, contact and domain, archive, app list, replace the owner, see its people, people to place, client approval's pass, export and row moves (D14, P13, P14). Each passes after the narrowing.

## Task 4.7: Forwarded authority applied

- [ ] The receiving node's bound session account narrows as Tasks 4.1 to 4.4 do; a forward with no field is judged as today. Test with the forwarded AI call and a worker forward.

## Task 4.8: A lost place

- [ ] The two-second re-read also asks whether the person is still in the session's account; when not, the stream closes with `account_left` and the next request finds none. Test across two engines: `TestARemovalOnOneReplicaEndsTheSessionsReachOnAnother`.

## Task 4.9: MemQL OS follows

- [ ] Classify every `AccountPicker` use by the record's rule: a picker that chooses where a new record is filed goes (sites, campaigns, templates, repository sources, a sending domain); a picker that chooses which account an administrative act is about stays (an invitation, an access request's approval, a scoped role, a group). Remove "All my clients" (`clientScope.ts`, `ScopeControl.tsx`).
- [ ] OS tests and the fixture scene updated.

## Task 4.10: Documents, cost and the matrix

- [ ] `CLAUDE.md` (Authorization model: the session's account), `access-model.md`, `organization-ownership.md`, `per-row-authz-audit.md`, the OS README, and a cross-reference in client approval's record where its open question on the app list and its read-floor limit are now answered.
- [ ] Measure on a local database shaped like production's, before and after: statements and time per read for a person in one account and in three, and a busy stream's re-reads. Production is not read without the owner's word.
- [ ] Release notes: what people notice (one account at a time; the list at sign-in; the dock name; client accounts' Pipelines), and what a deploy does to sessions already signed in (each shows the list once).
- [ ] The whole matrix, every database class on a fresh database.
