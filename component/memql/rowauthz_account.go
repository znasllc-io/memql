package memql

// The ACCOUNT GRANT of the owned tier (epic memql#5165, task memql#5169).
//
// `@rowAuthz(owner="<field>", account="accountId")` says: this row belongs to
// an account, and anyone whose group ties them to that account may reach it.
// It is the mechanism the whole groups program rests on, and it is deliberately
// the SAME SHAPE as the rank scope beside it (rowauthz_account.go is a sibling
// of rowauthz_rank.go, function for function) rather than a second
// authorization system:
//
//   - a symbolic node (AccountScopeExpression) is OR-ed onto the concept's
//     rendered predicate at plan time, when the actor is not yet known;
//   - the actor's scope is resolved ONCE PER REQUEST PER UNATTENDED MARK and
//     memoised on the context: one scope for the request's unmarked contexts,
//     and one for each mark a context carries for its actor
//     (accountScopeFromContext);
//   - the node lowers to SQL against that resolution at execution;
//   - the row gate evaluates the same three cases against one row's payload,
//     so subscriptions inherit the branch with no work of their own
//     (AdmitSubscriptionRow calls rowAuthzAdmits, which is where this lives).
//
// # Why the grant widens WRITES too
//
// The rank record's D3 made peer rows read-only. This argument widens writes
// (design D4): a member may write a tied row whatever the owner's rank, if
// their ROLE holds the verb. That is not a softening of D3 -- it is the point
// of the program. A client's people are on the cluster to work on the client's
// things, and a grant that admitted reads alone would let them see the
// campaign they may not edit. The VERB is decided upstream, by the data-plane
// capability gate and the mutation's own annotations; this gate answers "which
// rows", never "may this actor write at all".
//
// # Staff were a RULE, not rows (design D6), and for a person they are no more
//
// Every global cluster operator (admin rank and above) was a standing member of
// every account-kind group, and account-scoped roles never inherited it. Since
// client approval (docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1) a PERSON with such a role reaches their allowed set: the primary
// account, the client accounts that admitted them, read from rows on every
// request, and the account their work is marked for
// (resolveAccountScope's first branch, approvedOperatorAccounts in
// client_boundary.go; TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn).
// There is no switch: the rule is on wherever this code runs. It remains for
// whoever the client boundary does not judge: the cluster acting for itself,
// the operator credential and the server's own owner-role actors
// (TestTheClusterActingKeepsEveryAccount). Their scope resolves to
// `everyAccount`, which lowers to "the account field is present and non-empty"
// rather than to a list, so it costs no membership read and never goes stale.
// The operator credential keeping every account is deliberate and stated, not
// solved: it is how the cluster is operated
// (docs/public/operate/auth/operator-credential.md).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// The two concepts the resolution reads. Written out rather than derived for
// the reason conceptIdentityUser is: a constant a reader can grep for beats a
// construction they have to reassemble.
const (
	conceptIdentityGroup           = "v1:identity:group"
	conceptIdentityGroupMembership = "v1:identity:groupMembership"
	// conceptIdentityAccount is the concept an invitation's accountId
	// relationship binds, so its prefix is a third spelling of an account id
	// (addAccountSpellings).
	conceptIdentityAccount = "v1:identity:account"
)

// AccountScopeExpression is the symbolic account-grant node.
//
// It carries the FIELD and how to read it, never a resolved account. Whether
// that field holds one account id or a list of them is a property of the
// CONCEPT, and the lowering answers both with one jsonb expression, so there
// is nothing here to keep in step with the declaration. (RankScopeExpression carries `Strict` because the read
// and write rules genuinely differ; here they do not -- design D4 is that a
// member who may read a tied row may write it if their role holds the verb.)
type AccountScopeExpression struct {
	// ContentConcept makes the node the CLIENT BOUNDARY for one kind rather
	// than an account grant: it names the concept, and lowers to that kind's
	// boundary predicate for the caller (scopedContentPredicate,
	// client_boundary.go). Every other field is ignored. It is AND-ed onto a
	// read, where the grant below is OR-ed onto a tier, and it is its own
	// kind of node to the plan key: treeHasAccountScope answers false for it
	// and treeHasClientBoundary answers true, so a kind that carries only
	// this node does not pay for the account grant's cache terms.
	ContentConcept string
	// UnplacedConcept makes the node the RULE FOR ROWS WITH NO ACCOUNT for
	// one kind (client approval design, step 3; unplaced_rows.go): it names
	// the concept, and lowers to that kind's rule for the caller
	// (scopedUnplacedPredicate). Every other field is ignored. Like the
	// boundary node it is AND-ed onto a read, and it is its own kind of node
	// to the plan key: treeHasAccountScope answers false for it and
	// treeHasUnplacedRule answers true, so a read that carries it pays for
	// the rule's own cache term (unplacedFingerprint) and not for the account
	// grant's.
	UnplacedConcept string
	// CalendarConcept makes the node the SHARED CALENDAR'S READ RULE
	// (account_calendar.go): it names v1:calendar:accountCalendarEvent, and
	// lowers to calendarReadPredicate for the caller. Every other field is
	// ignored. Like the two nodes above it is AND-ed onto a read and is its
	// own kind of node to the plan key: treeHasAccountScope answers false for
	// it and treeHasCalendarRule answers true, so the read's key carries the
	// calendar's own term (calendarFingerprint). It binds every person, a
	// client's own member as much as primary staff, which is why it is not
	// the boundary's node: that one lowers to true for anybody the boundary
	// does not judge.
	CalendarConcept string
	// ClusterOwnerConcept makes the node the CLUSTER-OWNER ARM'S CONDITION
	// for one kind (client_boundary_cluster_owner.go): enforceRowAuthzOnPlan
	// ANDs it onto every cluster-owner leaf of the tier it injects, and it
	// lowers to clusterOwnerArmPredicate for the caller, the constant true for
	// anybody the boundary does not judge, and on an operator record for a
	// person who acts in the owner role by their stored role, and "the row
	// records no client account" for any other judged cluster owner. Every
	// other field is ignored. It is its own kind of node to the plan key, as
	// the three above are: treeHasAccountScope answers false for it and
	// treeHasClusterOwnerArm true, and it needs no cache term of its own (the
	// boundary's term, which names the owner role's stored answer, and the
	// actor's role already say how it lowers).
	ClusterOwnerConcept string
	// Field is the payload property naming the row's account, as declared
	// in `@rowAuthz(..., account="<field>")`.
	OwnerField   string
	Field        string
	Organization bool
	RowID        bool
	AllowUntied  bool
	Resource     string
	// RankExempt makes the node a fact about the CALLER rather than a row
	// term: it lowers to true for a caller the declared tier does not bind --
	// anyone who is not an organization operator (the boundary decides them)
	// and accounts staff, developer and up (admitted outright) -- and to false
	// for the rest, which today is an admin. The fields above are ignored.
	// v1:accounts:account ORs it onto its declared tier (enforceRowAuthzOnPlan).
	// It asks organizationOperator and accountsStaff, the predicates the row
	// gate branches on, so the SQL half and the gate cannot disagree.
	RankExempt bool
	// InAccount makes the node the caller's own client accounts, as a test of
	// the row's id: an organization operator reads the row of an account they
	// are in (client approval, account_stand_in.go). It lowers to a match on
	// the row id against both spellings of every account in the caller's
	// clientAccountRoles, or to false when they are in none or are not an
	// operator. The fields above are ignored. v1:accounts:account ORs it
	// beside RankExempt; the row gate's twin is accountInRowAdmits, and both
	// read operatorClientAccounts, so they cannot disagree.
	InAccount bool
}

func (*AccountScopeExpression) isExpressionNode() {}

// accountScopeMatch is the LOWERED form: the same question with this
// request's answer substituted in.
//
// Separate from the symbolic node above because the symbolic one lives in a
// CACHED plan shared by every caller, and a lowered one is true for exactly
// one of them. Collapsing the two would put one actor's account set into a
// plan another actor reuses -- the failure the rank scope's own two-node split
// exists to prevent.
type accountScopeMatch struct {
	field        string
	accounts     []string
	everyAccount bool
	rowID        bool
	allowUntied  bool
}

func (*accountScopeMatch) isExpressionNode() {}

// accountScope is one request's resolved answer.
type accountScope struct {
	// accounts holds every account id this actor's memberships reach, in
	// both spellings (canonical and bare) for the reason the rank scope
	// carries both: an account field may be an outgoing @relationship and
	// is then stored canonical, while every client speaks the bare id.
	accounts map[string]struct{}
	// everyAccount is the STAFF rule (D6), which since client approval only
	// the cluster acting for itself gets (the operator credential, the
	// server's own actors), never a person. When set, `accounts` is empty
	// and meaningless -- the actor reaches every TIED row, and no untied
	// one.
	everyAccount bool
	// fingerprint identifies this resolution for the plan cache. The actor
	// alone is not enough: adding somebody to a group changes what they
	// may see without changing who they are.
	fingerprint string
}

// admits tests one row's stored account value against the scope.
func (s *accountScope) admits(stored string) bool {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		// A row with no account is not a tied row, so the account branch
		// has nothing to say about it. The owner and cluster-owner
		// branches still decide it -- this is a DISJUNCT, and returning
		// false here withholds nothing that was otherwise admitted.
		return false
	}
	if s.everyAccount {
		return true
	}
	if _, ok := s.accounts[stored]; ok {
		return true
	}
	_, ok := s.accounts[BareShortId(stored)]
	return ok
}

// admitsAny tests a row's account value, which may be a single id or a list.
func (s *accountScope) admitsAny(value any) bool {
	switch v := value.(type) {
	case string:
		return s.admits(v)
	case []any:
		for _, item := range v {
			if str, ok := item.(string); ok && s.admits(str) {
				return true
			}
		}
		return false
	case []string:
		for _, item := range v {
			if s.admits(item) {
				return true
			}
		}
		return false
	default:
		// Any other shape is a field the load-time type check should have
		// refused (concept_parser.go's validateRowAuthzAccount). Denying
		// is the fail-closed answer and the one that matches the SQL: a
		// number or a nested object never matches a text containment test
		// either.
		return false
	}
}

// accountScopeMemo is the per-request holder, the rankScopeMemo pattern.
//
// IT ALSO CARRIES THE MEMBERSHIP READ (epic memql#5295, D9). The account scope
// and the grant resolver both start from "which groups is this person in",
// and a second membership query per request is exactly what the record
// refuses: "the grant resolver reads the same memo rather than issuing a
// second membership query, so a request costs one membership read whichever
// gates it passes". The memberships are keyed BY USER rather than held as one
// value because a nested call under borrowed or system authority shares the
// request's context, and a memo that remembered the outer caller's groups
// would hand them to the inner one.
type accountScopeMemo struct {
	access sync.Map
	once   sync.Once
	engine *MemQLEngine
	scope  *accountScope

	mu sync.Mutex
	// marked is the scope of a context whose work is marked unattended, one
	// per {person the mark is for, account} (accountScopeFromContext says why
	// a marked context does not take `scope`).
	marked  map[markedScopeKey]*markedScopeEntry
	members map[string]*membershipsEntry
	// clientRoles is clientAccountRoles' answer per user, keyed by user for
	// the reason members is: a nested call under borrowed authority shares
	// the request's context and must not inherit the outer caller's places.
	clientRoles map[string]*clientRolesEntry
	// primaryStaff is "does this person's own row say primary staff", per
	// user, for the question of which groups bind a subject whose role is a
	// stand-in (graphGrantSource.GroupsBinding). It keeps that role read at
	// one per person per request; a subject whose role is its own never
	// creates an entry.
	primaryStaff map[string]*primaryStaffEntry

	// recent is this memo's CHILD, made at recentAt for a holder that outlives
	// a request and replaced once it is older than subscriptionBoundaryMaxAge
	// (recentAccountScopeMemo, client approval Task B6). A stream's memo lives
	// as long as the stream, and every answer above would live as long on it:
	// a stream the client boundary may judge therefore answers each event from
	// the child instead (AdmitSubscriptionRow). Guarded by recentMu, apart
	// from mu, because the child is replaced while the entries of the memo
	// that holds it are still read.
	recentMu sync.Mutex
	recent   *accountScopeMemo
	recentAt time.Time
	// stream marks the memo SubscriptionRankContext installs, held for a
	// stream's life. The account directory and the per-account states built
	// over it are never kept on such a memo, only in its child (directoryHolder):
	// they are every user, group, membership, invitation and grant, the
	// largest and stalest thing a stream could hold (Task B1 review, finding
	// (a)).
	stream bool
}

type clientRolesEntry struct {
	once  sync.Once
	roles map[string]auth.AccountRole
}

// markedScopeKey names one marked scope: the bare id of the person the mark is
// for and the bare account it is for (auth.UnattendedMarkFromContext).
type markedScopeKey struct {
	actor, account string
}

type markedScopeEntry struct {
	once  sync.Once
	scope *accountScope
}

func (m *accountScopeMemo) markedScopeEntry(key markedScopeKey) *markedScopeEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.marked == nil {
		m.marked = map[markedScopeKey]*markedScopeEntry{}
	}
	entry, ok := m.marked[key]
	if !ok {
		entry = &markedScopeEntry{}
		m.marked[key] = entry
	}
	return entry
}

type primaryStaffEntry struct {
	once  sync.Once
	staff bool
	err   error
}

func (m *accountScopeMemo) primaryStaffEntry(userId string) *primaryStaffEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.primaryStaff == nil {
		m.primaryStaff = map[string]*primaryStaffEntry{}
	}
	entry, ok := m.primaryStaff[userId]
	if !ok {
		entry = &primaryStaffEntry{}
		m.primaryStaff[userId] = entry
	}
	return entry
}

func (m *accountScopeMemo) clientRolesEntry(userId string) *clientRolesEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clientRoles == nil {
		m.clientRoles = map[string]*clientRolesEntry{}
	}
	entry, ok := m.clientRoles[userId]
	if !ok {
		entry = &clientRolesEntry{}
		m.clientRoles[userId] = entry
	}
	return entry
}

// memberships is one actor's resolved membership facts: the ACTIVE groups an
// active membership places them in, and the accounts those groups are tied
// to. Both come from the same two reads, which is the point of resolving them
// together.
type memberships struct {
	groupIds      []string
	accountIds    []string
	groupAccounts map[string]string
}

type membershipsEntry struct {
	once sync.Once
	m    memberships
}

func (m *accountScopeMemo) membershipsEntry(userId string) *membershipsEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.members == nil {
		m.members = map[string]*membershipsEntry{}
	}
	entry, ok := m.members[userId]
	if !ok {
		entry = &membershipsEntry{}
		m.members[userId] = entry
	}
	return entry
}

// membershipsFor resolves one actor's memberships, once per request per user
// when the memo is installed, and correctly without it -- the rankScopeFor
// rule: the memo is a cost measure, never a correctness input.
func (e *MemQLEngine) membershipsFor(ctx context.Context, userId string) memberships {
	userId = strings.TrimSpace(userId)
	if userId == "" {
		return memberships{}
	}
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return e.resolveMemberships(ctx, userId)
	}
	entry := memo.membershipsEntry(userId)
	entry.once.Do(func() { entry.m = e.resolveMemberships(ctx, userId) })
	return entry.m
}

// resolveMemberships is the two reads: the actor's ACTIVE memberships, then
// the ACTIVE groups those name. An archived group places nobody (design
// section K) and grants nobody anything, so it is dropped from BOTH answers
// here rather than trusted from the membership row.
func (e *MemQLEngine) resolveMemberships(ctx context.Context, userId string) memberships {
	db := e.database()
	if db == nil {
		return memberships{}
	}
	memberOf := activeGroupIdsForUser(ctx, db, userId)
	if len(memberOf) == 0 {
		return memberships{}
	}
	groupIds, accountIds, groupAccounts := activeGroupsAndAccounts(ctx, db, memberOf)
	return memberships{groupIds: groupIds, accountIds: accountIds, groupAccounts: groupAccounts}
}

type accountScopeMemoKey struct{}

// contextWithAccountScopeMemo installs the per-request holder, carrying the
// engine so the package-level row gate can reach the SAME resolution rather
// than taking a second one independently.
func contextWithAccountScopeMemo(ctx context.Context, e *MemQLEngine) context.Context {
	if ctx == nil || e == nil {
		return ctx
	}
	if _, ok := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, accountScopeMemoKey{}, &accountScopeMemo{engine: e})
}

// accountScopeFromContext returns the request's resolved scope, or nil when no
// entry point installed one.
//
// NIL IS A REFUSAL TO WIDEN, NEVER A REFUSAL TO ANSWER -- the rank scope's own
// rule, and it holds here for the same reason: the account branch is a
// DISJUNCT, so a caller that cannot resolve a scope falls through to exactly
// the pre-grant behaviour. The failure direction is a row withheld, never a
// row disclosed.
//
// ONE SCOPE PER UNATTENDED MARK (client approval, Task B2). The memo holds one
// scope for the whole request, and a builtin's handler runs on the request's
// context and shares it. A mark added inside such a request (the server
// marking the borrow it acts under for one account's row) would otherwise
// meet a scope resolved before the mark existed: the client boundary's own
// predicate, which reads the mark, would admit the marked account's rows, and
// the tier's account arm and the organization arm, which read this scope,
// would not. So a context carrying a mark that holds for its actor resolves
// its own scope, memoised under {the person the mark is for, the account},
// and a context with no mark takes the request's scope exactly as before.
// Within one read the context does not change, so the SQL half and the row
// gate still answer from one resolution.
//
// A NESTED CALL UNDER ANOTHER ACTOR WITH NO MARK INHERITS THE REQUEST'S
// SCOPE, as it always has (organization_capabilities.go works round that
// with a fresh memo), and the request's scope is the FIRST actor's even when
// the first resolution was a marked one. Marked work often borrows a second
// person (a pack acting for a shopper's form borrows whoever it needs), and
// the mark holds only for the person it was set for, so that second borrow
// is unmarked. Before the marks were read, the request's one scope came from
// whichever context asked first, the marked one included, and the second
// person inherited it. Resolving the request's scope only at the first
// UNMARKED ask would answer that second person from their own memberships
// instead, a different answer for everybody the boundary does not judge. So
// the first marked ask also resolves the request's scope, from the same
// actor with its mark set aside (resolveUnmarkedAccountScope): what that
// actor reaches unmarked, which for anybody the boundary does not judge is
// what they reached before the boundary. A judged second person is still cut
// by their own boundary predicate, which is lowered from their own allowed
// set (contentPredicate), whatever scope they inherit.
// Regressions: TestAMarkAddedInsideARequestIsSeenByItsScope,
// TestANestedBorrowInsideMarkedWorkInheritsTheFirstPersonsScope.
func accountScopeFromContext(ctx context.Context) *accountScope {
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return nil
	}
	if account, actor, marked := auth.UnattendedMarkFromContext(ctx); marked {
		memo.once.Do(func() {
			if memo.engine != nil {
				memo.scope = memo.engine.resolveUnmarkedAccountScope(ctx)
			}
		})
		entry := memo.markedScopeEntry(markedScopeKey{actor: actor, account: account})
		entry.once.Do(func() {
			if memo.engine != nil {
				entry.scope = memo.engine.resolveAccountScope(ctx)
			}
		})
		return entry.scope
	}
	memo.once.Do(func() {
		if memo.engine != nil {
			memo.scope = memo.engine.resolveAccountScope(ctx)
		}
	})
	return memo.scope
}

// accountScopeFor resolves this request's scope, memoised.
func (e *MemQLEngine) accountScopeFor(ctx context.Context) *accountScope {
	if scope := accountScopeFromContext(ctx); scope != nil {
		return scope
	}
	return e.resolveAccountScope(ctx)
}

// resolveAccountScope reads the actor's account set (design C, "Resolution,
// per request").
//
// What it reads depends on who the actor is. No actor reads nothing. An actor
// the client boundary does not judge reads their stored role when the role on
// the context is a borrowed stand-in, and below staff their memberships and
// the groups those name. A person the boundary judges reads
// clientAccountRoles instead: their user row, every account row, their own
// memberships and the groups those name; off their own signed-in session they
// also read their stored role, the read that judged them. The request's memo
// holds each of those answers, so a second ask in the request reads nothing.
func (e *MemQLEngine) resolveAccountScope(ctx context.Context) *accountScope {
	return e.resolveAccountScopeMarked(ctx, true)
}

// resolveUnmarkedAccountScope is the scope the actor on ctx resolves as if
// ctx carried no unattended mark: the request's scope when its first
// resolution was a marked one (accountScopeFromContext says why). The mark is
// read only in the judged branch, so for anybody the boundary does not judge
// this is resolveAccountScope's answer.
func (e *MemQLEngine) resolveUnmarkedAccountScope(ctx context.Context) *accountScope {
	return e.resolveAccountScopeMarked(ctx, false)
}

// resolveAccountScopeMarked is resolveAccountScope, with the unattended mark
// counted or set aside.
func (e *MemQLEngine) resolveAccountScopeMarked(ctx context.Context, withMark bool) *accountScope {
	scope := &accountScope{accounts: map[string]struct{}{}}
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		// No caller: the owned tier's "no identity, no rows" rule has
		// already refused the read upstream. Admitting nothing here means a
		// path that somehow skipped that refusal still yields no rows.
		scope.fingerprint = "noactor"
		return scope
	}

	// A PERSON THE CLIENT BOUNDARY JUDGES (client approval design, step 1)
	// reaches exactly their allowed set: the primary account, the client
	// accounts that admitted them and the account their work is marked for
	// (approvedOperatorAccounts). This is where the standing membership of
	// every account ends for primary staff, the staff rule (D6) below
	// included, which is why it is asked before the role is. Everything the
	// account scope feeds (the tier's account arm in SQL and in the row gate,
	// the organization node, the organization decisions) then answers from
	// that set, the same set the boundary predicate is built from.
	// `everyAccount` stays what the cluster acting for itself, the operator
	// credential and the server's own owner-role actors get: none of them is
	// judged. Regressions: TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn,
	// TestTheClusterActingKeepsEveryAccount.
	if e.humanContentOperator(ctx) {
		accounts := e.approvedOperatorAccounts(ctx)
		if !withMark {
			allowed, _ := e.allowedSetFor(ctx)
			accounts = allowed.accounts
		}
		for _, account := range accounts {
			addAccountSpellings(scope.accounts, account)
		}
		scope.fingerprint = fingerprintAccountSet(ac.UserId, scope.accounts)
		return scope
	}

	role := ac.Role
	if ac.Unranked && !ac.Synthetic {
		var found bool
		role, found = e.organizationUserRole(ctx, ac.UserId)
		if !found {
			scope.fingerprint = "unresolved-borrowed"
			return scope
		}
	}
	if auth.IsClusterOperator(role) {
		// STAFF (D6). Note the `floor > 0` guard, which is rankFloorAdmits'
		// lesson in one line: rankOf answers 0 for a slug it does not know,
		// and every rank clears 0, so the natural spelling would make every
		// caller staff on a cluster whose role catalog had not seeded.
		scope.everyAccount = true
		scope.fingerprint = "everyAccount"
		return scope
	}

	for _, accountId := range e.membershipsFor(ctx, ac.UserId).accountIds {
		if roleScope := auth.RoleAccountScope(role); roleScope != "" && BareShortId(roleScope) != BareShortId(accountId) {
			continue
		}
		addAccountSpellings(scope.accounts, accountId)
	}
	scope.fingerprint = fingerprintAccountSet(ac.UserId, scope.accounts)
	return scope
}

// staged-data: MUST-NOT-GATE -- an AUTHORIZATION read, and gating it produces
// a false DENIAL rather than a false disclosure. A staged membership row hidden
// here does not leak anything; it removes a grant the operator believes they
// made, which presents as "I cannot see my client's work" and reads as a
// membership problem rather than a staging one. The read is not a disclosure
// surface -- it is what CREATES the grant.
//
// activeGroupIdsForUser collapses v1:identity:groupMembership to the newest
// version per id -- the `DISTINCT ON (id)` principalRoles performs, and for
// the same reason: MemQL rows are append-only, so removing somebody writes a
// NEW version rather than deleting the old one. Without the collapse a removed
// member's original `active` row is still there and still grants.
//
// A FAILED READ ANSWERS NO GROUPS, the tolerant answer every gate wants (a
// blinking database must not take everyone's access away mid request), and
// is noted on the context's auth.ReadFailures for a read about somebody that
// would rather refuse than answer as if they were in no group.
func activeGroupIdsForUser(ctx context.Context, db *bun.DB, userId string) []string {
	groups, err := activeGroupIdsForUserChecked(ctx, db, userId)
	if err != nil {
		auth.NoteReadFailure(ctx, err)
	}
	return groups
}

// staged-data: MUST-NOT-GATE -- membership is authorization evidence. Hiding
// a staged membership can hide its deny grant and incorrectly admit a role test.
func activeGroupIdsForUserChecked(ctx context.Context, db *bun.DB, userId string) ([]string, error) {
	var nodes []memorynodes.MemoryNode
	if err := db.NewSelect().
		Model(&nodes).
		DistinctOn("id").
		Where("concept = ?", conceptIdentityGroupMembership).
		OrderExpr(`id ASC, "createdAt" DESC`).
		Scan(ctx); err != nil {
		return nil, err
	}
	bareUser := BareShortId(userId)
	seen := map[string]struct{}{}
	out := make([]string, 0, 4)
	for i := range nodes {
		payload := accountRowPayload(nodes[i])
		if payload == nil {
			continue
		}
		if strings.TrimSpace(stringFromAny(payload["status"])) != "active" {
			continue
		}
		rowUser := strings.TrimSpace(stringFromAny(payload["userId"]))
		if rowUser == "" {
			continue
		}
		if rowUser != userId && BareShortId(rowUser) != bareUser {
			continue
		}
		groupId := strings.TrimSpace(stringFromAny(payload["groupId"]))
		if groupId == "" {
			continue
		}
		if _, dup := seen[groupId]; dup {
			continue
		}
		seen[groupId] = struct{}{}
		out = append(out, groupId)
	}
	return out, nil
}

// staged-data: MUST-NOT-GATE -- the second half of the same authorization
// read, and the same verdict for the same reason. Worse here, in fact: hiding a
// staged GROUP silently drops every membership pointing at it, so a whole
// client's people lose their access at once rather than one person losing
// theirs.
//
// activeGroupsAndAccounts reads the named groups and returns, of each ACTIVE
// one, its id and (when non-empty) its accountId.
//
// An archived group grants nothing (design section K): the membership row is
// history, and a group under an archived account was archived by the cascade.
// Both facts are read here rather than trusted from the membership, because a
// group's status changes without its memberships being rewritten.
//
// TWO ANSWERS FROM ONE READ. The account scope wants the accounts; the grant
// resolver wants the groups themselves (a custom group with no account can be
// a grant subject, D13, "it grants apps and still grants no rows"). Reading
// the groups once and answering both is what keeps a request at one
// membership read whichever gates it passes.
//
// A failed read answers nothing and is noted, activeGroupIdsForUser's rule.
func activeGroupsAndAccounts(ctx context.Context, db *bun.DB, groupIds []string) (activeGroupIds, accountIds []string, groupAccounts map[string]string) {
	wanted := make(map[string]struct{}, len(groupIds)*2)
	for _, g := range groupIds {
		wanted[g] = struct{}{}
		if bare := BareShortId(g); bare != "" {
			wanted[bare] = struct{}{}
		}
	}
	var nodes []memorynodes.MemoryNode
	if err := db.NewSelect().
		Model(&nodes).
		DistinctOn("id").
		Where("concept = ?", conceptIdentityGroup).
		OrderExpr(`id ASC, "createdAt" DESC`).
		Scan(ctx); err != nil {
		auth.NoteReadFailure(ctx, err)
		return nil, nil, nil
	}
	seenAccount := map[string]struct{}{}
	groupAccounts = map[string]string{}
	activeGroupIds = make([]string, 0, len(groupIds))
	accountIds = make([]string, 0, len(groupIds))
	for i := range nodes {
		id := strings.TrimSpace(nodes[i].ID)
		if id == "" {
			continue
		}
		if _, want := wanted[id]; !want {
			if _, wantBare := wanted[BareShortId(id)]; !wantBare {
				continue
			}
		}
		payload := accountRowPayload(nodes[i])
		if payload == nil {
			continue
		}
		if strings.TrimSpace(stringFromAny(payload["status"])) != "active" {
			continue
		}
		activeGroupIds = append(activeGroupIds, id)
		accountId := strings.TrimSpace(stringFromAny(payload["accountId"]))
		groupAccounts[BareShortId(id)] = BareShortId(accountId)
		if accountId == "" {
			// A group with no account grants nothing and exists to
			// organize (design D8). Not an error, and not a warning.
			continue
		}
		if _, dup := seenAccount[accountId]; dup {
			continue
		}
		seenAccount[accountId] = struct{}{}
		accountIds = append(accountIds, accountId)
	}
	return activeGroupIds, accountIds, groupAccounts
}

// accountRowPayload unmarshals a row's payload, answering nil on failure.
func accountRowPayload(node memorynodes.MemoryNode) map[string]any {
	if len(node.Payload) == 0 {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(node.Payload, &payload); err != nil {
		return nil
	}
	return payload
}

// addAccountSpellings records every spelling of one account id the engine
// stores, the addOwnerSpellings discipline: an account field may be an
// outgoing @relationship and is then stored canonical, while every client
// speaks bare.
//
// THREE SPELLINGS, NOT TWO. Canonical is canonical to the relationship's
// target, and one target is not v1:accounts:account: an invitation's accountId
// names `account`, which in the identity concepts' file binds
// v1:identity:account (the note on group.accountId there says why the DSL
// cannot qualify it), so every invitation recorded under an account stores
// v1:identity:account:<id>. The SQL arms compare the strings this set holds,
// while the row gate also compares bare ids (accountScope.admits), so with two
// spellings an invitation was cut in SQL and admitted by the gate: a judged
// reader's pending invitations lost every one recorded under an account
// (Task C3's finding; TestAnInvitationRecordedUnderAnAccountIsReadThroughBothHalves).
// No other account field is stored in that spelling (the invitation's is the
// one relationship on an account field that binds v1:identity:account), so for
// every other kind the third spelling is one more array element that matches
// nothing.
func addAccountSpellings(set map[string]struct{}, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	set[id] = struct{}{}
	if bare := BareShortId(id); bare != "" {
		set[bare] = struct{}{}
		set[conceptAccountsAccount+":"+bare] = struct{}{}
		set[conceptIdentityAccount+":"+bare] = struct{}{}
	}
}

// fingerprintAccountSet identifies one resolution for the plan cache.
//
// THE ACTOR IS IN IT as well as the set, because two actors can resolve the
// same account set through different groups, and a plan keyed on the set alone
// would be correct today and wrong the moment the resolution grows a term that
// is not the set.
// SHA-256 RATHER THAN A CHEAP HASH, and the reason is a security property
// rather than habit: this string IS part of the plan cache key, so two actors
// whose fingerprints collide share a cached plan -- one caller's resolved row
// set served to another. Collision resistance is exactly what is wanted, and
// the "use bcrypt" advice for password hashing does not apply to a cache key,
// which must be deterministic and fast by construction.
//
// The ACTOR IS FOLDED IN AS A LIST ENTRY rather than written as its own bare
// argument, which is the shape fingerprintOwnerSet already has. Two reasons,
// and only the first is about behaviour: the entry carries an "actor:" tag so
// it can never be confused with an account id that happened to equal a user
// id, which a positional write could not distinguish. The second is that a
// bare identifier written straight into a digest reads to a scanner as
// credential hashing, and this is not that.
func fingerprintAccountSet(userId string, set map[string]struct{}) string {
	keys := make([]string, 0, len(set)+1)
	keys = append(keys, "actor:"+strings.TrimSpace(userId))
	for k := range set {
		keys = append(keys, "account:"+k)
	}
	sort.Strings(keys)
	h := sha256.New()
	_, _ = h.Write([]byte(strings.Join(keys, "\x1f")))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// accountAdmitsRow is the row-gate half: does this actor's account scope reach
// the row whose payload is `payload`?
//
// Mirrors rankAdmitsRow, including its shape: a nil declaration or an absent
// argument is not an error, it is "this branch has nothing to say".
func accountAdmitsRow(ctx context.Context, decl *langparser.RowAuthzDecl, payload []byte) bool {
	if decl == nil || strings.TrimSpace(decl.Account) == "" {
		return false
	}
	scope := accountScopeFromContext(ctx)
	if scope == nil {
		return false
	}
	if len(payload) == 0 {
		return false
	}
	var row map[string]any
	if err := json.Unmarshal(payload, &row); err != nil {
		return false
	}
	value, present := row[strings.TrimSpace(decl.Account)]
	if !present {
		return false
	}
	if memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo); memo != nil && memo.engine != nil && decl.Owner != "" {
		peers, valid := memo.engine.developerPeerOwners(ctx)
		if !valid {
			return false
		}
		if _, denied := peers[BareShortId(stringFromAny(row[decl.Owner]))]; denied && !memo.engine.ownedAccountScope(ctx).admitsAny(value) {
			return false
		}
	}
	return scope.admitsAny(value)
}

// lowerAccountScope replaces every symbolic account node in a tree with this
// request's answer, returning a NEW tree.
//
// Never mutates in place: the tree it walks belongs to a cached plan shared
// with every other caller, and substituting one actor's accounts into it would
// hand them to the next.
//
// expr is a whole read's filter (both callers pass one), so its mandatory
// payload terms are the read's own: a client boundary node the read's own
// owner term already decides lowers to true (boundaryImpliedByTheRead), and so
// does the rule's node for rows with no account (unplacedImpliedByTheRead).
func (e *MemQLEngine) lowerAccountScope(ctx context.Context, expr ExpressionNode) ExpressionNode {
	var required []payloadLookupTerm
	if treeHasClientBoundary(expr) || treeHasUnplacedRule(expr) {
		_, required, _ = latestScanTerms(expr, e.specBody)
	}
	return e.lowerAccountScopeWith(ctx, expr, required)
}

func (e *MemQLEngine) lowerAccountScopeWith(ctx context.Context, expr ExpressionNode, required []payloadLookupTerm) ExpressionNode {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		if n.ContentConcept != "" && e.boundaryImpliedByTheRead(ctx, n.ContentConcept, required) {
			return &constantBoolExpression{value: true}
		}
		if n.UnplacedConcept != "" && e.unplacedImpliedByTheRead(ctx, n.UnplacedConcept, required) {
			return &constantBoolExpression{value: true}
		}
		return e.accountScopeComparison(ctx, n)
	case *LogicalExpression:
		left := e.lowerAccountScopeWith(ctx, n.Left, required)
		right := e.lowerAccountScopeWith(ctx, n.Right, required)
		if left == n.Left && right == n.Right {
			return n
		}
		return &LogicalExpression{Op: n.Op, Left: left, Right: right}
	case *NotExpression:
		// Walked for the reason lowerRankScope walks it: no account node is
		// injected under a negation today, and a missed one would reach the
		// SQL compiler symbolic. treeHasAccountScope answers for it too.
		target := e.lowerAccountScopeWith(ctx, n.Target, required)
		if target == n.Target {
			return n
		}
		return &NotExpression{Target: target}
	default:
		return expr
	}
}

// treeHasAccountScope reports whether a tree carries a symbolic account node,
// so the plan-key term and the lowering pass are paid for only by the reads
// that actually have one.
//
// A CLIENT BOUNDARY NODE IS NOT ONE (ContentConcept, treeHasClientBoundary).
// The two heavy terms of the cache key ride on this answer
// (accountAccessFingerprint and organizationAuthorizationFingerprint, each of
// which loads account states), and the boundary node is carried by every
// account-recorded kind, most of which carry no account grant at all. Counting
// it here would put those terms on every read of those kinds by everybody, a
// client's own members included, for a node that lowers to a constant for
// them. The rule's node for rows with no account is not one either
// (UnplacedConcept, treeHasUnplacedRule), for the same reason: it rides on
// every kind the rule covers and keys reads by its own term
// (unplacedFingerprint). Nor is the shared calendar's node (CalendarConcept,
// treeHasCalendarRule), which keys its reads by calendarFingerprint, nor the
// cluster-owner arm's condition (ClusterOwnerConcept, treeHasClusterOwnerArm),
// which rides on every kind with the arm and lowers to a constant for anybody
// the boundary does not judge.
func treeHasAccountScope(expr ExpressionNode) bool {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		return n.ContentConcept == "" && n.UnplacedConcept == "" && n.CalendarConcept == "" && n.ClusterOwnerConcept == ""
	case *LogicalExpression:
		return treeHasAccountScope(n.Left) || treeHasAccountScope(n.Right)
	case *NotExpression:
		return treeHasAccountScope(n.Target)
	default:
		return false
	}
}

// treeHasClientBoundary reports whether a tree carries a client boundary node
// (AccountScopeExpression.ContentConcept): one of the four kinds of node
// treeHasAccountScope leaves out, found by the same walk; the rule's node for
// rows with no account (treeHasUnplacedRule), the shared calendar's node
// (treeHasCalendarRule) and the cluster-owner arm's condition
// (treeHasClusterOwnerArm) are the others. So every symbolic account node is
// counted by exactly one of the five. A tree that carries one must be lowered
// before it reaches the SQL compiler, as a tree with an account node must.
func treeHasClientBoundary(expr ExpressionNode) bool {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		return n.ContentConcept != ""
	case *LogicalExpression:
		return treeHasClientBoundary(n.Left) || treeHasClientBoundary(n.Right)
	case *NotExpression:
		return treeHasClientBoundary(n.Target)
	default:
		return false
	}
}

// treeHasUnplacedRule reports whether a tree carries the rule's node for rows
// with no account (AccountScopeExpression.UnplacedConcept), by the walk of
// treeHasClientBoundary. A tree that carries one must be lowered before it
// reaches the SQL compiler, as every symbolic account node must.
func treeHasUnplacedRule(expr ExpressionNode) bool {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		return n.UnplacedConcept != ""
	case *LogicalExpression:
		return treeHasUnplacedRule(n.Left) || treeHasUnplacedRule(n.Right)
	case *NotExpression:
		return treeHasUnplacedRule(n.Target)
	default:
		return false
	}
}

// treeHasAccountInRow reports whether a tree carries the account-row arm
// (AccountScopeExpression.InAccount), so only reads of v1:accounts:account pay
// for the caller's client accounts in their cache key.
func treeHasAccountInRow(expr ExpressionNode) bool {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		return n.InAccount
	case *LogicalExpression:
		return treeHasAccountInRow(n.Left) || treeHasAccountInRow(n.Right)
	case *NotExpression:
		return treeHasAccountInRow(n.Target)
	default:
		return false
	}
}

// accountScopeComparison renders one request's answer.
//
// Three cases, exactly the record's table:
//
//	empty scope        -> false (matches nothing)
//	a set of accounts  -> the field contains any of them
//	every account      -> the field is present and non-empty
//
// A RankExempt node is not a row term and answers its caller constant
// before any of them.
//
// A client boundary node (ContentConcept) is none of the three: it lowers to
// the kind's boundary predicate for this caller, the same expression the row
// gate evaluates (contentRowAllowed), and the peer-privacy term below is not
// applied to it. Nor is the rule's node for rows with no account
// (UnplacedConcept): it lowers to the kind's rule for this caller, the
// expression the row gate's wrappers evaluate (unplacedRowAllowed). Nor is the
// shared calendar's node (CalendarConcept): it lowers to the calendar's read
// rule for this caller, the expression the row gate evaluates
// (calendarRowAllowed). Nor is the cluster-owner arm's condition
// (ClusterOwnerConcept): it lowers to clusterOwnerArmPredicate, the expression
// the row gate asks before the arm admits a row (clusterOwnerArmAdmitsRow).
func (e *MemQLEngine) accountScopeComparison(ctx context.Context, n *AccountScopeExpression) ExpressionNode {
	if n.ContentConcept != "" {
		return e.scopedContentPredicate(ctx, n.ContentConcept)
	}
	if n.UnplacedConcept != "" {
		return e.scopedUnplacedPredicate(ctx, n.UnplacedConcept)
	}
	if n.CalendarConcept != "" {
		return e.calendarReadPredicate(ctx)
	}
	if n.ClusterOwnerConcept != "" {
		return e.clusterOwnerArmPredicate(ctx, n.ClusterOwnerConcept)
	}
	return e.privateAccountPredicate(ctx, n.OwnerField, n.Field, e.accountScopeComparisonBase(ctx, n))
}

func (e *MemQLEngine) accountScopeComparisonBase(ctx context.Context, n *AccountScopeExpression) ExpressionNode {
	if n.RankExempt {
		return &constantBoolExpression{value: !organizationOperator(ctx) || accountsStaff(ctx)}
	}
	if n.InAccount {
		return e.accountInRowComparison(ctx)
	}
	field := strings.TrimSpace(n.Field)
	// An organization operator skips the member path and is answered by the
	// global data decision alone. A person the client boundary judges takes the
	// member path for the ORGANIZATION-OWNED kinds instead: a client's sites,
	// packages and campaigns are its data, so a page of them is cut in SQL to
	// the accounts in that person's scope, as the row gate cuts it
	// (rowAuthzAdmitsMode's organization-owned half), rather than after the
	// scan. ACCOUNT rows (RowID) keep the constant: they are administration,
	// and staff outside a client account still read and manage its row
	// (design D14). Nobody the boundary does not judge sees a change.
	if n.Organization && organizationOperator(ctx) && (n.RowID || !e.humanContentOperator(ctx)) {
		return &constantBoolExpression{value: e.GlobalDataCapable(ctx, auth.VerbRead)}
	}
	if field == "" {
		return &constantBoolExpression{value: false}
	}
	scope := e.accountScopeFor(ctx)
	if scope == nil {
		return &constantBoolExpression{value: false}
	}
	if scope.everyAccount {
		if n.Organization && !e.GlobalDataCapable(ctx, auth.VerbRead) {
			return &constantBoolExpression{value: false}
		}
		return &accountScopeMatch{field: field, everyAccount: true}
	}
	allowUntied := n.AllowUntied && (!n.Organization || e.GlobalDataCapable(ctx, auth.VerbRead))
	values := make([]string, 0, len(scope.accounts))
	for account := range scope.accounts {
		if n.Organization && !e.organizationReadAllows(ctx, account, n.Resource) {
			continue
		}
		values = append(values, account)
	}
	if len(values) == 0 && !allowUntied {
		// A member of nothing. Folding to a false constant rather than
		// emitting an empty containment list keeps the SQL compiler off a
		// degenerate array whose semantics vary by backend, and says the
		// same thing.
		return &constantBoolExpression{value: false}
	}
	// Sorted so the compiled parameter list -- and therefore the plan cache
	// signature and every test assertion over it -- is stable rather than
	// following Go's map iteration order.
	sort.Strings(values)
	return &accountScopeMatch{field: field, accounts: values, rowID: n.RowID, allowUntied: allowUntied}
}

// accountScopeMatchesNode is the post-filter evaluation of a lowered account
// node -- the in-process twin of the `jsonb_exists_any` arm in
// compileExpression.
//
// IT MUST AGREE WITH THE SQL, and the failure mode if it does not is quiet: a
// paginated read whose SQL admitted a row and whose post-filter dropped it
// looks exactly like exhaustion, so the page comes back short and correct-
// looking. The three cases are therefore stated the same way in both places --
// untied rows never match, staff match every tied row, and a set matches by
// containment across a scalar or a list.
func accountScopeMatchesNode(node memorynodes.MemoryNode, n *accountScopeMatch, cache map[string]map[string]any) bool {
	if n == nil || strings.TrimSpace(n.field) == "" {
		return false
	}
	if n.rowID {
		for _, account := range n.accounts {
			if BareShortId(node.ID) == BareShortId(account) {
				return true
			}
		}
		return false
	}
	payload, err := cachedPayloadMap(node, cache)
	if err != nil || payload == nil {
		return false
	}
	value, present := payload[strings.TrimSpace(n.field)]
	// The untied forms, stated as the SQL arm states them: an absent key,
	// JSON null, a blank string and the empty list. The list is here for a
	// kind whose account field holds several (account="accountIds"): a row
	// shared with nobody records no account, and without this case it would
	// be hidden from a reader the client boundary judges by a list that names
	// nothing. A blank string is whitespace of the runes strings.TrimSpace
	// removes, which the SQL arm trims (accountBlankRunes): it is no account
	// here as it is to recordedAccounts, the trigger gate, PersonMayReadRow
	// and the placement (review R1, finding F3).
	if n.allowUntied && (!present || value == nil || blankAccountString(value) || emptyAccountList(value)) {
		return true
	}
	if !present {
		return false
	}
	if n.everyAccount {
		return accountValueIsTied(value)
	}
	set := make(map[string]struct{}, len(n.accounts))
	for _, a := range n.accounts {
		set[a] = struct{}{}
	}
	scope := &accountScope{accounts: set}
	return scope.admitsAny(value)
}

// blankAccountString reports whether a row's account value is a string that
// names nothing once trimmed: the in-process twin of the allowUntied SQL arm,
// which trims a jsonb string of accountBlankRunes and finds nothing left. Only
// a string; a list is untied only when it is empty (emptyAccountList).
func blankAccountString(value any) bool {
	s, ok := value.(string)
	return ok && strings.TrimSpace(s) == ""
}

// emptyAccountList reports whether a row's account value is a list that names
// nothing: the in-process twin of `= '[]'::jsonb` in the allowUntied SQL arm.
// Only the empty list itself; a list of blanks is not `[]` in SQL either.
func emptyAccountList(value any) bool {
	switch list := value.(type) {
	case []any:
		return len(list) == 0
	case []string:
		return len(list) == 0
	default:
		return false
	}
}

// accountBlankRunes is every rune strings.TrimSpace removes, as one string:
// the White_Space runes unicode.IsSpace answers true for. They are what makes
// an account value BLANK to accountValueIsTied below, and to the assignment
// job (bareAccount), and the SQL twin of the tied test trims exactly these
// (executor_filter.go, the everyAccount arm). Before it did, the SQL called a
// whitespace-only account an account while Go called it none: the scan
// selected rows the post-filter then dropped, it widened its window to make up
// for them, and a page whose widest window held too few other rows came back
// short and read as exhausted (client approval step 3, D1's concern 7).
// TestTheBlankRunesAreTheOnesTrimSpaceRemoves holds this to TrimSpace,
// TestAnAccountOfWhitespaceIsNoAccountInSqlAsInGo holds the SQL to Go, and
// TestAPageOfAnUndeclaredKindWithLeftoversComesBackFull holds a page to it.
// The untied arm (allowUntied, the client boundary's predicate and the
// organization node) trims the same runes, in SQL and in
// accountScopeMatchesNode (blankAccountString), for the same reason
// (TestABlankAccountIsNoAccountToEveryPartOfTheBoundary).
var accountBlankRunes = func() string {
	var b strings.Builder
	for _, r := range unicode.White_Space.R16 {
		for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
			b.WriteRune(c)
		}
	}
	for _, r := range unicode.White_Space.R32 {
		for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
			b.WriteRune(c)
		}
	}
	return b.String()
}()

// accountValueIsTied reports whether a row's account field names any account
// at all -- the staff rule's "present and non-empty".
//
// An EMPTY string and an EMPTY list are untied, not tied-to-nothing. A row
// that names no client is the operator's own work, and handing it to whoever
// holds the staff rule because it reaches every client would widen the rule
// past what it says.
func accountValueIsTied(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		for _, item := range v {
			if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
				return true
			}
		}
		return false
	case []string:
		for _, item := range v {
			if strings.TrimSpace(item) != "" {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// WithAccountScopeMemo reuses this request's account resolution within a compound read.
func (e *MemQLEngine) WithAccountScopeMemo(ctx context.Context) context.Context {
	return contextWithAccountScopeMemo(ctx, e)
}
