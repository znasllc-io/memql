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
// This file is what the rule is made of, and its read half: where a read
// carries it, how it is cached, and what a node keeps when the job's progress
// moves (WHERE A READ IS CUT, below; Task D2 of the plan for steps 2 to 4).
// The write half asks the same row half of the stored row before a write
// changes it (unplacedWriteAllowed, unplaced_rows_write.go; Task D3). Four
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
//     (account_assignment.go, Passes), less the slack the job itself reads
//     again on its next pass for a row stamped before its transaction began
//     (unplacedCut). A row written after it may still be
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
// WHERE A READ IS CUT. Every bound read of a ruled kind carries the rule's node
// (AccountScopeExpression.UnplacedConcept), which enforceRowAuthzOnPlan ANDs
// onto the tier, or onto the root of a kind that declares none, beside the
// client boundary's node. It is symbolic, because the plan is built before
// anybody asks; the read's lowering turns it into this request's rule
// (scopedUnplacedPredicate), the constant true while the rule is not in force
// or the reader is exempt, and the constant true too for a read that requires
// the owner field to be the caller (unplacedImpliedByTheRead). The SQL filter
// compiles the lowered rule, so a page is cut before its window. A row the SQL
// did not cut is decided by the rule's row half (unplacedRowAllowed) in the
// row gate's three wrappers (rowauthz_enforce.go): the post-filter of every
// read and the gate of a raw one (filterRowAuthzSet), graph expansion, a
// top-level builtin's rows and AdmitSourceRow. Both halves read the request's one snapshot, and the
// SQL arm of "records an account" trims what Go trims (accountBlankRunes), so
// a read, a page of it and the gate answer one row alike.
//
// SUBSCRIPTIONS DO NOT APPLY THE RULE, on purpose: AdmitSubscriptionRow asks
// rowAuthzAdmits, not the wrappers. A live event carries a version written
// now, after every finished pass began, so the rule would admit it anyway;
// and the next read of that row admits it too, until the job's next pass
// judges it.
//
// THE CACHE. A cached result was decided on the snapshot of the request that
// filled it, and by whether the rule binds its reader. A reader the rule binds
// therefore gets a term on every plan's key while the rule is in force for any
// kind, naming the cut of each ruled kind of the plan's own tree
// (unplacedFingerprint): an exempt reader's answer is never served to a bound
// one, and a bound read's key moves with the job's progress. A raw read and an
// expansion reach kinds no node of their plan names, so when the node reads a
// snapshot in which a kind's cut moved, it evicts what it cached of that kind
// (evictUnplacedKindsThatMoved), and a request that decided on a cut the node
// has since replaced keeps nothing (unplacedStateStillCurrent).
//
// KNOWN LIMITS.
//
//   - A kind with no owner arm (one that declares no tier, or a tier with no
//     owner field) has leftovers that only the primary owner and the cluster
//     read, their author included: v1:common:attachment, v1:data:*,
//     v1:forge:*, v1:planner:responsibility, v1:safety:*,
//     v1:agents:operatorMemory, v1:campaigns:sendJob, and every v1:shopify:*
//     (the store included) and v1:commerce:* kind
//     (TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly). Such a leftover
//     is rare: the job assigns a root row of these kinds (rules 5 and 6)
//     unless it is in conflict or an owner left it out, so most are rows that
//     follow a parent nothing placed, such as a send job of a campaign with no
//     account or a mirror row of a store two accounts' sites bind. The
//     server's readers checked act as the cluster: the campaign drain reads
//     send jobs as its synthetic actor, the planner reads responsibilities as
//     system:planner, and a connector reads the mirror rows it fills.
//   - A version is judged by itself. The job writes an account into a row's
//     newest version only, so an older version of a row it placed records
//     none, and a reader the rule binds who reads history (a read as of an
//     earlier time, a run's step versions in integrations/work) is refused
//     such a version unless it is their own row.
//   - The rule needs the request's account memo, which every Execute installs
//     (and so every builtin handler runs under). A direct reader that asks
//     AdmitSourceRow on a context without it is answered "no state":
//     admitted.
//   - The v1:calendar:* kinds are ruled, although the client boundary leaves
//     them out, except the shared account calendar
//     (v1:calendar:accountCalendarEvent): it states its own account, so the
//     rule leaves it alone and its own read rule decides it
//     (account_calendar.go).
//
// Regression tests: unplaced_rows_test.go (no database), unplaced_rows_db_test.go
// (the state on one replica and on another, one state per request, the primary
// owner), unplaced_rows_reads_db_test.go (what a read returns, its pages, its
// cache and another replica), unplaced_rows_writes_db_test.go (what a write may
// change, and that it agrees with the read), and
// TestATickRefreshesTheUnplacedRowState (account_ownership_runner_test.go).

import (
	"context"
	"fmt"
	"sort"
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
//
// A new snapshot is stored BEFORE the kinds whose cut moved are evicted from
// this node's result cache (evictUnplacedKindsThatMoved): a request that
// takes its snapshot after the store decides on the new cuts, and one that
// took the old snapshot and fills after the eviction is refused by the
// cache's epoch or by unplacedStateStillCurrent.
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
			state = &unplacedRowState{verifiedThrough: map[string]time.Time{}}
		} else {
			return err
		}
	}
	previous := e.unplacedRows.Swap(state)
	e.evictUnplacedKindsThatMoved(previous, state)
	return nil
}

// evictUnplacedKindsThatMoved drops, from this node's result cache, what it
// holds of each ruled kind whose verified time differs between two of its
// snapshots, a kind that gained or lost one included.
//
// WHY. A cached result was decided on the snapshot of the request that
// filled it. The key names a kind's cut only for a ruled kind of a bound
// read's own tree (unplacedFingerprint); a raw read names no node to key, and
// an expansion reaches kinds its plan does not name, so without this they
// would be served from before the job's pass until their entries expired. The
// result cache indexes every entry by the kinds of its plan and of the rows it
// holds (dependencyConceptsForResult), so evicting a kind drops exactly the
// results that could hold a row of it the pass has judged, and the cache's
// epoch refuses the fill of a read already running. The kinds whose cut did
// not move keep their entries.
//
// LOCAL ONLY, never broadcast: every replica refreshes on its own tick and
// evicts its own cache when it does, which is exactly when its own answers
// change. A kind's time moves at most once a minute (assignmentPassInterval).
func (e *MemQLEngine) evictUnplacedKindsThatMoved(previous, next *unplacedRowState) {
	if e == nil || e.cache == nil {
		return
	}
	moved := map[string]struct{}{}
	compare := func(from, to *unplacedRowState) {
		if from == nil {
			return
		}
		for concept, verified := range from.verifiedThrough {
			var other time.Time
			if to != nil {
				other = to.verifiedThrough[concept]
			}
			if !verified.Equal(other) {
				moved[concept] = struct{}{}
			}
		}
	}
	compare(previous, next)
	compare(next, previous)
	for concept := range moved {
		if unplacedRuleConcept(concept) {
			e.cache.evictConcept(concept)
		}
	}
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
	return unplacedRuleAppliesIn(state, stamping, concept)
}

// unplacedRuleAppliesIn is unplacedRuleApplies over a given snapshot and
// account-recording flag, so that two snapshots can be compared kind by kind
// (unplacedStateStillCurrent) by the one definition of "in force".
func unplacedRuleAppliesIn(state *unplacedRowState, stamping bool, concept string) (time.Time, bool) {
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

// unplacedCut is the time before which the rule counts a row's newest version
// as judged: the kind's verified time less the job's own late-commit slack
// (assignmentLateCommitSlack, account_assignment.go).
//
// WHY THE SLACK. verified_through is a pass's start, or the start of the
// oldest transaction it saw open, and a writer stamps createdAt in Go before
// its row is inserted. A row stamped a little before verified_through can
// therefore commit after the pass read past it, and the job knows: its next
// pass walks back that slack to find such rows. Until that pass the row has
// not been judged, and counting it as judged would hide a row that may still
// be assigned from everybody but its owner for a pass (D1's concern 8). The
// cost is that a true leftover is cut one slack later. A writer that holds its
// timestamp for longer than the slack before it begins is the case the job
// accepts it misses ("WHAT THIS DOES NOT CATCH", account_assignment.go); such
// a row reads as a leftover until it is written again or a full pass reaches
// it.
func unplacedCut(verified time.Time) time.Time {
	return verified.Add(-assignmentLateCommitSlack)
}

// unplacedOwnerField is the field the rule's owner arm reads for concept: the
// owner field its tier names, unless that is the row's own id; "" for a kind
// with no owner arm (no tier, or a tier that names no owner field). The
// predicate's owner arm and the fold (unplacedImpliedByTheRead) both ask it,
// so the arm the fold relies on is the arm the predicate carries.
func unplacedOwnerField(concept string) string {
	decl := rowAuthzDeclFor(strings.TrimSpace(concept))
	if decl == nil {
		return ""
	}
	if owner := strings.TrimSpace(decl.Owner); owner != langparser.RowAuthzSelfOwnedField {
		return owner
	}
	return ""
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
// exempt, so nothing is cut and nothing is paid. Otherwise, with cut the
// kind's verified time less the job's late-commit slack (unplacedCut):
//
//	the row records an account, OR its newest version is not older than cut,
//	OR the row's owner field names the reader
//
// The first arm is the account grant's test of a tied row (everyAccount: the
// account field is a string that is not blank, or a list naming an account),
// which leaves rows that record an account to every other rule. The second is
// the job's progress (file header). The third keeps a person's own row theirs:
// it is present only for a kind whose tier names an owner field other than the
// row's id (unplacedOwnerField), matched in both spellings of the reader's id
// (contentOwnerMatch). A kind with no owner field has no owner arm, so its
// leftovers are the primary owner's and the cluster's alone.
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
			Value:    unplacedCut(verified).UTC().Format(time.RFC3339Nano),
		},
	}
	if owner := unplacedOwnerField(concept); owner != "" {
		ac, _ := auth.AccessFromContext(ctx)
		rule = &LogicalExpression{Op: LogicalOr, Left: rule, Right: contentOwnerMatch(owner, ac.UserId)}
	}
	return rule
}

// unplacedRowAllowed is the row gate's half of the rule: does the predicate
// admit this one row, judged by its createdAt (the version's own time,
// node.CreatedAt, the column the SQL half compares). True for a kind the rule
// does not cover and for an exempt reader.
//
// It reaches the engine through the request's account memo (contentEngine),
// as the client boundary's row half does, and evaluates the request's one
// lowered rule for the reader and kind (scopedUnplacedPredicate): the tree the
// read's SQL compiled, or, where the read folded it to true
// (unplacedImpliedByTheRead), the rule whose owner arm admits every row such a
// read returns. With no memo there is no state to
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
	rule := e.scopedUnplacedPredicate(ctx, node.Concept)
	if constant, ok := rule.(*constantBoolExpression); ok {
		return constant.value
	}
	ok, err := nodeMatchesExpression(node, rule, map[string]map[string]any{})
	return err == nil && ok
}

// unplacedPredicateKey is the request memo's key for one actor's lowered rule
// for one kind. The actor is the POINTER, as judgedActorKey's is: a nested call
// under borrowed authority shares the request's memo and puts an AccessContext
// of its own on the context, and each actor is lowered for itself. It carries
// no unattended mark, unlike the boundary's key, because no mark changes this
// rule: a leftover records no account for a mark to name.
type unplacedPredicateKey struct {
	actor   *auth.AccessContext
	concept string
}

type unplacedPredicateEntry struct {
	once sync.Once
	expr ExpressionNode
}

// scopedUnplacedPredicate is unplacedPredicate, lowered once per request for
// each actor and kind (unplacedPredicateKey), and computed each time without a
// memo. The SQL filter, the row gate of every row and the cache key of one
// read therefore read one tree, built from the request's one snapshot. The
// tree is shared by everything that asks in the request, so nothing may
// change it in place.
func (e *MemQLEngine) scopedUnplacedPredicate(ctx context.Context, concept string) ExpressionNode {
	ac, _ := auth.AccessFromContext(ctx)
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if ac == nil || memo == nil {
		return e.unplacedPredicate(ctx, concept)
	}
	entry := &unplacedPredicateEntry{}
	cached, _ := memo.access.LoadOrStore(unplacedPredicateKey{actor: ac, concept: strings.TrimSpace(concept)}, entry)
	entry = cached.(*unplacedPredicateEntry)
	entry.once.Do(func() { entry.expr = e.unplacedPredicate(ctx, concept) })
	return entry.expr
}

// unplacedImpliedByTheRead reports whether a read can return no row the rule
// would refuse its caller, so that the rule's node may lower to the constant
// true for this read alone. required is the read's mandatory payload terms
// (latestScanTerms over the whole read).
//
// It holds for a kind with an owner arm (unplacedOwnerField) whose read
// REQUIRES that field to equal the caller, in one of the two spellings the arm
// matches (ownerSpellings): every row such a read returns is the caller's own,
// and the rule admits a person's own row whatever its account and its age. The
// fold is exact over every row, not only the returned ones: a row the required
// term rejects is rejected by the read either way. The row gate still
// evaluates the whole rule, which admits each of these rows by the owner arm.
//
// WHY IT EXISTS, as boundaryImpliedByTheRead does (client_boundary.go): the
// owner arm repeats the read's own owner term, and neither the planner nor the
// engine's scan shapes can see it. The newest-first walk of an owner's rows is
// taken only when its term decides the whole filter (latestScanWalk,
// decidedByTerm), so with the node left in, a person's own feed of a ruled kind
// fell back from the walk to the lookup of their whole history. Folded, every
// owner-scoped read keeps the SQL it compiles to with the rule off
// (TestAReadPinnedToTheCallerKeepsItsShape). A kind with no owner arm is never
// folded: its leftovers are nobody's own.
func (e *MemQLEngine) unplacedImpliedByTheRead(ctx context.Context, concept string, required []payloadLookupTerm) bool {
	owner := unplacedOwnerField(concept)
	if owner == "" || len(required) == 0 {
		return false
	}
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil || strings.TrimSpace(ac.UserId) == "" {
		return false
	}
	spellings := ownerSpellings(ac.UserId)
	for _, term := range required {
		if term.field != owner || len(term.values) == 0 {
			continue
		}
		pinned := true
		for _, value := range term.values {
			if value != spellings[0] && value != spellings[1] {
				pinned = false
				break
			}
		}
		if pinned {
			return true
		}
	}
	return false
}

// unplacedFingerprint is the rule's term in the result cache key
// (planCacheSignature) for a read whose plan is expr: "" when the rule decides
// nothing for this reader, and otherwise "bound" followed by each ruled kind of
// the tree whose node does not lower to a constant for this reader, sorted,
// with the cut its SQL compares.
//
// "" for an exempt reader, and for everybody while the rule is in force for no
// kind on this node (account recording off, or no finished pass of a kind it
// covers), so every such key is the key it was before the rule.
//
// A READER THE RULE BINDS GETS THE TERM ON EVERY PLAN, one with no ruled kind
// included, for two answers the key would otherwise share. An exempt reader
// reads leftovers, and a plan that folds no caller into its key (a kind that
// declares no tier, a read that names no actor) would serve their answer to a
// bound reader, and back. And an expansion reaches kinds the plan's own nodes
// do not name, whose rows the row gate decides per reader. Two readers the
// rule binds share an entry wherever they did before: nothing about them is in
// the term, and on a kind with an owner arm, the one place the lowered rule
// names its reader, the actor is already in the key (RowAuthzInjected).
//
// The cut of each kind of the tree is in it so a bound read's key moves with
// the job's progress on this node. The fold (unplacedImpliedByTheRead) is not
// consulted, although the plan's text drops a kind the fold lowers to true:
// the key is built from the plan as parsed, whose owner term still names
// actor.userId (evaluateExpressionSet resolves it later, before the
// lowering), so the fold cannot be asked here about the tree it is asked about
// there, and a key that named fewer kinds than the read decided on could serve
// a stale cut. A read the fold lowers returns the same rows whatever the cut,
// so naming the kind costs it only a new key each time the kind's cut moves,
// at most once a minute (assignmentPassInterval). A kind the tree does not
// name is not in the term; the node evicts it when its cut moves instead
// (evictUnplacedKindsThatMoved).
func (e *MemQLEngine) unplacedFingerprint(ctx context.Context, expr ExpressionNode) string {
	state, stamping := e.unplacedRequest(ctx)
	if !stamping || state == nil || !unplacedRuleInForceForAnyKind(state) || e.unplacedReaderExempt(ctx) {
		return ""
	}
	concepts := map[string]struct{}{}
	collectUnplacedConcepts(expr, concepts)
	names := make([]string, 0, len(concepts))
	for concept := range concepts {
		names = append(names, concept)
	}
	sort.Strings(names)
	entries := []string{"bound"}
	for _, concept := range names {
		if _, constant := e.scopedUnplacedPredicate(ctx, concept).(*constantBoolExpression); constant {
			continue
		}
		verified, _ := e.unplacedRuleApplies(ctx, concept)
		entries = append(entries, concept+"="+unplacedCut(verified).UTC().Format(time.RFC3339Nano))
	}
	return strings.Join(entries, ";")
}

// unplacedRuleInForceForAnyKind reports whether a snapshot puts the rule in
// force for at least one kind it covers. It stops at the first: most kinds the
// job keeps progress for are ruled.
func unplacedRuleInForceForAnyKind(state *unplacedRowState) bool {
	if state == nil {
		return false
	}
	for concept, verified := range state.verifiedThrough {
		if !verified.IsZero() && unplacedRuleConcept(concept) {
			return true
		}
	}
	return false
}

// collectUnplacedConcepts adds to set the kind every rule node of a tree names,
// found by treeHasUnplacedRule's walk.
func collectUnplacedConcepts(expr ExpressionNode, set map[string]struct{}) {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		if concept := strings.TrimSpace(n.UnplacedConcept); concept != "" {
			set[concept] = struct{}{}
		}
	case *LogicalExpression:
		collectUnplacedConcepts(n.Left, set)
		collectUnplacedConcepts(n.Right, set)
	case *NotExpression:
		collectUnplacedConcepts(n.Target, set)
	}
}

// unplacedStateStillCurrent reports whether a result read on ctx may be kept in
// the result cache: false when the request decided the rule for a kind the
// result depends on (deps, the kinds that evict it) on a snapshot whose cut for
// that kind this node no longer holds.
//
// WHY. A request takes the rule's snapshot once, at its first use, and the node
// reads a newer one every five seconds. When it does, it evicts each kind whose
// cut moved (evictUnplacedKindsThatMoved), and the result cache's epoch refuses
// the fill of a read that was already running then. One fill passes both: a
// request that took the older snapshot before the refresh and began its read
// after the eviction. Its rows were decided on the older cut, and kept, they
// would be served to the requests after it under the same key wherever the key
// names no cut (a raw read, an expansion). Such a result is answered and not
// kept (TestAReadDecidedOnAnOlderStateIsNotCached). A request that never asked
// the rule decided nothing on it, and its current snapshot is the node's.
func (e *MemQLEngine) unplacedStateStillCurrent(ctx context.Context, deps []string) bool {
	if e == nil {
		return true
	}
	decided, decidedStamping := e.unplacedRequest(ctx)
	current, currentStamping := e.unplacedRows.Load(), e.AccountStampingEnabled()
	if decided == current && decidedStamping == currentStamping {
		return true
	}
	for _, concept := range deps {
		before, wasInForce := unplacedRuleAppliesIn(decided, decidedStamping, concept)
		now, isInForce := unplacedRuleAppliesIn(current, currentStamping, concept)
		if wasInForce != isInForce || !before.Equal(now) {
			return false
		}
	}
	return true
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
