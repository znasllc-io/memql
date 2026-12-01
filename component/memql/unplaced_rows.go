package memql

// ROWS WITH NO ACCOUNT (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 3; the owner's decisions D5 and D16).
//
// A row of an account kind that no account holds is a system row, and "the
// owner is the only one that should have access to those" (D5). D16 narrows
// that to the leftover rows of account kinds: the operator screens for the
// cluster's own records keep their role rules. So, on top of the kind's own
// rule, a leftover is admitted only for the person the row names as its owner,
// for the primary owner and for the cluster acting for itself. The rule only
// ever takes access away: it gives nobody a row they could not reach before.
//
// This file is what the rule is made of, and it wires nothing into a read or a
// write: nobody's access changes until a read lowers the rule's node and a
// write asks the row half (Tasks D2 and D3 of the plan for steps 2 to 4). Four
// questions, each with one answer that every caller shares:
//
//   - WHICH KINDS (unplacedRuleConcept). Engine-managed kinds whose rows the
//     cluster does not provide for everybody. A stated kind's absent account
//     keeps the meaning its own rules give it, and a cluster-wide kind has no
//     account at all, so neither is touched.
//   - WHEN, AND WHICH OF THEIR ROWS (unplacedRuleApplies). A kind's rule is in
//     force once this node records accounts and the assignment job has
//     finished a pass of the kind. Even then a row is cut only when its newest
//     version is older than the job's last look, verified_through: the point
//     before which every row's newest version was judged
//     (account_assignment.go, Passes). A row written after it may still be
//     assigned (the cluster's own write, a parent with no account yet), and
//     hiding it would take a fresh row from everybody but its owner until the
//     job's next pass. A row the job has judged and left with no account is
//     the "leftover" of D16: one waiting on a parent, one whose parent is a
//     stated row with no account or is in conflict, one in conflict itself or
//     left out by an owner, one whose owner is a person in no account whom
//     the day-one list does not answer for. The job assigns every other row
//     of these kinds, to the primary account when nothing else decides
//     (account_assignment_rules.go, rules 3, 5 and 6).
//   - WHO IT DOES NOT BIND (unplacedReaderExempt). The cluster acting for
//     itself, and the primary owner in any context.
//   - THE ONE PREDICATE (unplacedPredicate). One expression per kind and
//     reader, compiled to SQL for the scan and evaluated in Go by the row gate
//     (unplacedRowAllowed), so a page is never cut after it was fetched and the
//     two halves cannot disagree.
//
// THE STATE IS A COPY ON THE NODE. The predicate needs each kind's
// verified_through and the primary owner, and reading them from the database
// on every request would add a read to every read of every ruled kind. So each
// node keeps a copy (MemQLEngine.unplacedRows), which AccountOwnershipRunner
// reads again every five seconds, on the tick that already reads the
// account-stamping switch, and once before the node reports ready. The progress
// rows move forward only: a finished pass sets verified_through to the earlier
// of its start and the start of the oldest transaction it saw open, and a
// transaction that was open before the previous pass started was seen by that
// pass too. A copy that is older therefore cuts FEWER rows, never more, so a
// replica that has not read the newest progress yet answers as the cluster did
// before the pass. The lookup table's copy (lookupTable, lookup_table_runner.go)
// is the precedent. That is the one reason a copy may be kept beyond a
// request, and the one thing in the rule that is: a stream that keeps the
// snapshot it first read (unplacedRequest) leans on it too.
//
// ONE SNAPSHOT PER REQUEST. A request takes the copy once, at its first use,
// on its account memo (unplacedStateFor), together with this node's own
// account-recording flag. The SQL half and the row gate of one read are asked
// at different moments; with a snapshot each, a refresh between the two would
// let the SQL admit a row the gate then refuses, and the page would come back
// short and look finished.
//
// THE PRIMARY OWNER has one definition, here (primaryOwnerOf, primaryOwnerFrom),
// which the rule, the replacement of a client account's owner and the
// placement of people all ask. It is the client boundary pass's rule
// (client_boundary_pass.go): the person the primary account names, who must be
// an active user holding the owner role; when it names nobody, the one active
// user holding the owner role, if exactly one does.
//
// Regression tests: unplaced_rows_test.go (no database), unplaced_rows_db_test.go
// (the state on one replica and on another, one state per request, the primary
// owner), and TestATickRefreshesTheUnplacedRowState
// (account_ownership_runner_test.go).

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// unplacedRowState is one reading of what the rule decides on. A snapshot is
// never changed once stored: a refresh stores a new one, so a request that
// holds the old one keeps a consistent answer.
type unplacedRowState struct {
	verifiedThrough map[string]time.Time // concept -> account_assignment_progress.verified_through, finished kinds only
	primaryOwner    string               // bare; "" when nobody
}

// refreshUnplacedRowState reads the job's progress and the primary owner from
// db and stores them as this node's new snapshot.
//
// A missing table (42P01) stores an empty snapshot and answers nil: a node of
// this release can run before the migration that creates the job's tables, and
// then no kind has been judged, so the rule is in force for none. Any other
// failure keeps the previous snapshot and is answered, because a snapshot half
// read (the progress without the primary owner) would bind the primary owner
// as if he were anybody else. No database to ask (a node still connecting)
// keeps the snapshot too, and is no failure.
func (e *MemQLEngine) refreshUnplacedRowState(ctx context.Context, db bun.IDB) error {
	if e == nil || db == nil {
		return nil
	}
	if handle, ok := db.(*bun.DB); ok && handle == nil {
		return nil
	}
	state, err := readUnplacedRowState(ctx, db)
	if err != nil {
		if sqlState(err) == "42P01" {
			e.unplacedRows.Store(&unplacedRowState{verifiedThrough: map[string]time.Time{}})
			return nil
		}
		return err
	}
	e.unplacedRows.Store(state)
	return nil
}

// readUnplacedRowState is the two reads of a refresh: the job's progress, which
// is maintenance state and never a graph row, and the primary owner.
func readUnplacedRowState(ctx context.Context, db bun.IDB) (*unplacedRowState, error) {
	rows, err := db.QueryContext(ctx, `SELECT concept, verified_through FROM account_assignment_progress WHERE verified_through IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("rows with no account: reading the assignment's progress: %w", err)
	}
	defer rows.Close()
	verified := map[string]time.Time{}
	for rows.Next() {
		var concept string
		var at time.Time
		if err := rows.Scan(&concept, &at); err != nil {
			return nil, fmt.Errorf("rows with no account: reading the assignment's progress: %w", err)
		}
		verified[strings.TrimSpace(concept)] = at.UTC()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows with no account: reading the assignment's progress: %w", err)
	}
	owner, err := primaryOwnerOf(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("rows with no account: reading the primary owner: %w", err)
	}
	return &unplacedRowState{verifiedThrough: verified, primaryOwner: owner}, nil
}

// unplacedStateKey is the request memo's key for the request's one snapshot,
// a type of its own so it cannot collide with another entry of memo.access.
type unplacedStateKey struct{}

// unplacedStateEntry is the request's one snapshot: the node's copy of the
// state and its account-recording flag, both as they stood at the request's
// first use. The flag is in it for the reason the state is: it only ever turns
// on, and a request that began without it must not start applying the rule
// half way through, between its SQL half and its row gate.
type unplacedStateEntry struct {
	once     sync.Once
	state    *unplacedRowState
	stamping bool
}

// unplacedRequest is the request's one snapshot (unplacedStateEntry), taken at
// its first use on the request's account memo; with no memo, the node's copy
// and flag as they are now. Safe on a nil engine, which has neither.
//
// The memo is a request's, except the subscription gate's, which a stream keeps
// for its life (SubscriptionRankContext). A stream therefore decides on the
// state it first read. That copy only grows older, and an older copy cuts fewer
// rows, never more (file header).
func (e *MemQLEngine) unplacedRequest(ctx context.Context) (*unplacedRowState, bool) {
	if e == nil {
		return nil, false
	}
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return e.unplacedRows.Load(), e.AccountStampingEnabled()
	}
	entry := &unplacedStateEntry{}
	cached, _ := memo.access.LoadOrStore(unplacedStateKey{}, entry)
	entry = cached.(*unplacedStateEntry)
	entry.once.Do(func() { entry.state, entry.stamping = e.unplacedRows.Load(), e.AccountStampingEnabled() })
	return entry.state, entry.stamping
}

// unplacedStateFor is the request's one snapshot of the state (unplacedRequest),
// or the node's current copy with no memo. Nil when the node has read nothing.
func (e *MemQLEngine) unplacedStateFor(ctx context.Context) *unplacedRowState {
	state, _ := e.unplacedRequest(ctx)
	return state
}

// unplacedRuleConcept reports whether concept is a kind whose leftovers the
// rule decides: engine-managed and not shared, not on the public tier, and not
// following a parent the cluster may provide for everybody.
//
// Each exclusion keeps a row the cluster provides, or a row whose absent
// account means something else, from being taken away:
//
//   - a SHARED kind holds the cluster's own rows beside account rows (a seeded
//     skill, a cluster-provided agent), and the job keeps those rows without
//     an account on purpose;
//   - a STATED kind's writers name its account, and an absent one keeps the
//     meaning the kind's own rules give it (a role with no account is a
//     cluster-wide role); a CLUSTER-WIDE kind has no account to be missing;
//   - a PUBLIC kind's rows are everybody's by declaration.
//
// A kind that follows a parent (`via`) is walked up its chain, because its
// rows take the parent's account and are cluster-provided when the parent's
// are:
//
//   - no `via`: a root, ruled;
//   - a `via` whose parent concept is "" (accountParentConcept): the id decides
//     the parent row by row (a Library artifact's source, an outbox entry's
//     row), so the rule cannot tell a cluster-provided parent apart and the
//     kind is not ruled;
//   - a shared parent: its rows with no account are the cluster's, and so are
//     their children's (a knowledge domain's chunks, the OS site's health and
//     traffic, a call's room); not ruled;
//   - an engine-managed parent: whatever decides the parent decides the
//     child, so the walk goes on up;
//   - a stated parent that is not shared: the parent's absent account keeps
//     its own meaning, and the child is a leftover like any other (the job
//     leaves it waiting or alone, account_assignment_rules.go rule 3); ruled.
//
// A parent the registry does not hold or that places no rows in accounts
// (undeclared, or cluster-wide) stops the walk unruled: the load refuses an
// unknown `parent=` and a cluster-wide one, and accepts an undeclared parent,
// whose rows count as cluster-wide until it declares (belongsToProblems), so
// its children are no more the rule's than it is. The load also refuses a
// cycle; the walk stops at one unruled all the same, rather than loop on a
// registry nobody loaded through Init.
func unplacedRuleConcept(concept string) bool {
	c, err := memorynodes.Get(strings.TrimSpace(concept))
	if err != nil || c == nil {
		return false
	}
	decl := c.BelongsTo
	if !decl.EngineManaged() || decl.Shared {
		return false
	}
	if tier := rowAuthzDeclFor(c.Name); tier != nil && tier.Tier == langparser.RowAuthzPublic {
		return false
	}
	walked := map[string]bool{}
	for current := c; ; {
		if walked[current.Name] {
			return false
		}
		walked[current.Name] = true
		if strings.TrimSpace(current.BelongsTo.Via) == "" {
			return true
		}
		parentName := accountParentConcept(current)
		if parentName == "" {
			return false
		}
		parent, err := memorynodes.Get(parentName)
		if err != nil || parent == nil || !parent.BelongsTo.AccountScoped() || parent.BelongsTo.Shared {
			return false
		}
		if !parent.BelongsTo.EngineManaged() {
			return true
		}
		current = parent
	}
}

// unplacedRuleApplies answers the kind's verified time and whether the rule is
// in force for it now: this node records accounts, the job has finished a pass
// of the kind, and the kind is one the rule covers. All three come from the
// request's one snapshot (unplacedRequest).
//
// Account recording is asked here, of this node, and not only through the
// job's progress, which is the cluster's: the design applies the rule where
// recording is on, and a node held by MEMQL_ACCOUNT_STAMPING_ACTIVATE=false
// records nothing, as the previous release did. It reads the same progress as
// its siblings and applies no rule, so a hold keeps that node on the previous
// release's behaviour in this too. A hold is meant for every replica or for
// none ("The hold", account_ownership_runner.go); a cluster that holds some
// replicas and not others answers one leftover row two ways until it is
// released.
func (e *MemQLEngine) unplacedRuleApplies(ctx context.Context, concept string) (time.Time, bool) {
	state, stamping := e.unplacedRequest(ctx)
	if !stamping || state == nil {
		return time.Time{}, false
	}
	concept = strings.TrimSpace(concept)
	verified, finished := state.verifiedThrough[concept]
	if !finished || verified.IsZero() || !unplacedRuleConcept(concept) {
		return time.Time{}, false
	}
	return verified, true
}

// unplacedReaderExempt reports whether the rule does not bind the actor on ctx:
// the cluster acting for itself, or the primary owner.
//
// The cluster acting for itself is:
//
//   - no actor at all, or an actor with no id;
//   - the cluster's own synthetic actors (a sweep, the seed materializer, an
//     automation's own actor);
//   - a connector, by either half of its actor (its name or its role), which
//     fills mirror kinds such as a Shopify store and must keep reaching the
//     rows it owns;
//   - every id under `system:` and `cluster:`, which is the operator
//     credential wherever a context carries it and the server's own owner-role
//     actors (auth.ActsForNoPerson);
//   - the local development shim and the operator credential's own owner
//     (auth.ServerMadeClusterOwner).
//
// THE PRIMARY OWNER IS EXEMPT IN ANY CONTEXT, his own session, a bare actor or
// borrowed work in his name alike: the rule says "the primary owner", and work
// borrowed in his name is his. Who he is comes from the request's snapshot, so
// a primary account that names somebody else takes effect at the node's next
// refresh.
//
// THE ANONYMOUS ACTOR IS BOUND, and is asked first because its id is one
// auth.ActsForNoPerson answers for. It reads public kinds only, which the rule
// does not cover, so binding it changes nothing today; it is bound so that
// nothing a visitor can reach is ever widened by this rule's exemptions.
// Either half of it binds, as either half of a connector exempts.
//
// Everybody else is bound, in every session: another owner-role person,
// primary staff, a client's people, and borrowed authority in anybody else's
// name.
func (e *MemQLEngine) unplacedReaderExempt(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		return true
	}
	if ac.IsAnonymous || ac.Role == auth.RoleAnonymous {
		return false
	}
	// Synthetic is also auth.ActsForNoPerson's own answer, below. It is asked
	// by name, as the client boundary asks its four flags
	// (roleIsNotTheActorsOwn), so that this answer does not depend on how that
	// function is written.
	if ac.Synthetic || strings.TrimSpace(ac.ConnectorName) != "" || ac.Role == auth.RoleConnector {
		return true
	}
	if auth.ActsForNoPerson(ctx, ac.UserId) || auth.ServerMadeClusterOwner(ctx, ac.UserId) {
		return true
	}
	state := e.unplacedStateFor(ctx)
	return state != nil && state.primaryOwner != "" && BareShortId(ac.UserId) == state.primaryOwner
}

// unplacedPredicate is the rule for one kind and one reader: the ONE expression
// the SQL filter and the row gate are to share.
//
// The constant true when the rule is not in force for the kind or the reader is
// exempt, so nothing is cut and nothing is paid. Otherwise, with vt the kind's
// verified time:
//
//	the row records an account, OR its newest version is not older than vt,
//	OR the row's owner field names the reader
//
// The first arm is the account grant's test of a tied row (everyAccount: the
// account field is a non-empty string or a non-empty list), which leaves rows
// that record an account to every other rule. The second is the job's progress
// (file header). The third keeps a person's own row theirs: it is present only
// for a kind whose tier names an owner field other than the row's id, matched
// in both spellings of the reader's id (contentOwnerMatch). A kind with no
// owner field has no owner arm, so its leftovers are the primary owner's and
// the cluster's alone.
//
// NOTHING ELSE IS IN IT: no rule about the primary account, the reader's role,
// apps or verbs. Those are other gates', and a term here that restated one
// would take away what this step leaves alone.
func (e *MemQLEngine) unplacedPredicate(ctx context.Context, concept string) ExpressionNode {
	verified, inForce := e.unplacedRuleApplies(ctx, concept)
	if !inForce || e.unplacedReaderExempt(ctx) {
		return &constantBoolExpression{value: true}
	}
	var rule ExpressionNode = &LogicalExpression{
		Op:   LogicalOr,
		Left: &accountScopeMatch{field: accountField, everyAccount: true},
		Right: &ComparisonExpression{
			Field:    FieldReference{Raw: "createdAt", Parts: []string{"createdAt"}},
			Operator: OpGe,
			Value:    verified.UTC().Format(time.RFC3339Nano),
		},
	}
	if decl := rowAuthzDeclFor(strings.TrimSpace(concept)); decl != nil {
		if owner := strings.TrimSpace(decl.Owner); owner != "" && owner != langparser.RowAuthzSelfOwnedField {
			ac, _ := auth.AccessFromContext(ctx)
			rule = &LogicalExpression{Op: LogicalOr, Left: rule, Right: contentOwnerMatch(owner, ac.UserId)}
		}
	}
	return rule
}

// unplacedRowAllowed is the row gate's half of the rule: does the predicate
// admit this one row, judged by its createdAt (the version's own time,
// node.CreatedAt, the column the SQL half compares). True for a kind the rule
// does not cover and for an exempt reader.
//
// It reaches the engine through the request's account memo (contentEngine),
// as the client boundary's row half does. With no memo there is no state to
// decide on, and the answer is the rule's "no state": admitted. A node whose
// CreatedAt is zero counts as judged, because the time comparison is false for
// it: a ruled row with no account and no known age is refused, which fails
// closed. A predicate that cannot be evaluated over the row answers false: the
// row is one the reader cannot be shown to be allowed.
func unplacedRowAllowed(ctx context.Context, node memorynodes.MemoryNode) bool {
	e := contentEngine(ctx)
	if e == nil {
		return true
	}
	rule := e.unplacedPredicate(ctx, node.Concept)
	if constant, ok := rule.(*constantBoolExpression); ok {
		return constant.value
	}
	ok, err := nodeMatchesExpression(node, rule, map[string]map[string]any{})
	return err == nil && ok
}

// primaryOwnerOf is THE PRIMARY OWNER, read from db: the person the primary
// account names, when that person is an active user whose stored role is
// owner; when it names nobody, the one active user whose stored role is owner,
// if exactly one does; otherwise "". The answer is bare.
//
// It is the client boundary pass's rule (clientBoundaryPassInTx: the primary
// account's owner(), held to clusterOwner), and primaryOwnerFrom answers the
// same from rows already loaded: this function loads exactly the rows that one
// reads and asks it, so the two cannot disagree. A primary account that NAMES
// somebody who does not qualify (inactive, deleted, another role, no user row)
// names nobody who stands; it does not fall back to the one owner-role user,
// because the pass does not, and a primary owner the pass would refuse to act
// for must not be one here either. A missing or inactive primary account row
// names nobody, as the pass waits on it; the engine refuses to archive it
// (validateSelfAccountNotArchived), so only a row written around the engine
// says so.
//
// The stand-in's namedPrimaryOwner (account_stand_in.go) is a narrower rule
// and is kept as it is: it answers only the person the primary account names,
// never the one owner-role user, so that a database whose primary account
// names nobody is left as it was (several test harnesses create client
// accounts as a developer and rely on owning them).
//
// One read of the primary account, then one read of the named person, or of
// every user row when the account names nobody. Both are the authority reads
// (authorityRow, authorityRows), which see every row, staged or not. Reads
// through db, so a caller may ask inside its locked transaction.
func primaryOwnerOf(ctx context.Context, db bun.IDB) (string, error) {
	self, found, err := authorityRow(ctx, db, conceptAccount, primaryAccountBareId())
	if err != nil || !found {
		return "", err
	}
	users := map[string]memorynodes.MemoryNode{}
	if named := BareShortId(stringFromAny(accountRowPayload(self)["ownerUserId"])); named != "" {
		user, found, err := authorityRow(ctx, db, conceptIdentityUser, named)
		if err != nil {
			return "", err
		}
		if found {
			users[named] = user
		}
	} else {
		rows, err := authorityRows(ctx, db, conceptIdentityUser)
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			users[BareShortId(row.ID)] = row
		}
	}
	return primaryOwnerFrom(self, users), nil
}

// primaryOwnerFrom is primaryOwnerOf from rows already loaded: self, the
// primary account's newest row, and users, keyed by bare id as
// loadAccountAccess keys them. It answers the client boundary pass's rule
// exactly: the account's owner() (the named person, or the one active
// owner-role user when it names nobody), held to clusterOwner (an active user
// holding the owner role). A row that is not the primary account's, or an
// account that is not active, names nobody: the pass loads the primary account
// only, and only while it is active (loadAccountAccess).
func primaryOwnerFrom(self memorynodes.MemoryNode, users map[string]memorynodes.MemoryNode) string {
	if BareShortId(self.ID) != primaryAccountBareId() || stringFromAny(accountRowPayload(self)["status"]) != "active" {
		return ""
	}
	state := &accountAccessState{account: self, users: users}
	owner := state.owner()
	if owner == "" || !state.clusterOwner(owner) {
		return ""
	}
	return owner
}
