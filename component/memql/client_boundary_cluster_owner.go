package memql

// THE CLUSTER-OWNER ARM AND ESCAPE INSIDE A CLIENT ACCOUNT (client approval
// design, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1, "How much and how long": "Inside a client account a primary person
// has exactly the role they were given there. Their primary rank adds nothing:
// one added as a Viewer views."; the controller's ruling on review R2's first
// finding, final fix wave FW-A item 1).
//
// The client boundary (client_boundary.go) only takes away: it refuses the rows
// of accounts a judged person is not in. Once a row's account was in their
// allowed set, every route of the row's own tier applied again, and for an
// owner-role person that included the two routes that name no account at all:
// the tier's cluster-owner read arm (`actor.isClusterOwner==true`, the whole of
// `@rowAuthz(clusterOwner)` and the second arm of `@rowAuthz(owner=...,
// clusterOwner)`), and the write guard's cluster-owner escape
// (rowAuthzWriteEscapeFor). So the primary owner a client placed as a Viewer
// read every member's private folders, files, beliefs and runs, the account's
// quotes and its store's mirrored data, and placed as a Member changed them,
// where the account's own Owner can do neither: those kinds have no account
// arm.
//
// THE RULE. For a person the boundary judges (humanContentOperator), on a row
// recorded under a client account, neither route applies. They read and change
// what the tier's other arms give them, which is what a client's own member at
// the role the account gave reads and changes. On the primary account's rows
// and on rows that record no account both routes apply as before. Nobody the
// boundary does not judge sees a change: the cluster acting for itself, the
// operator credential (which stays the break-glass, as powerful as the
// database's password), the server's own owner-role actors, and internal
// origin, whose escape this rule leaves alone because it is trusted Go writing,
// not a rank. The owner role's operator records are the one exception, below.
//
// WHICH KINDS (clusterOwnerArmConcept): every kind whose rows record an account
// and whose tier carries the arm or the escape. That is the boundary's kinds
// and the v1:calendar: kinds, which the boundary leaves to rules of their own.
// A person's own agenda, booking hours and bookings are on the owner-only tier,
// which has no read arm, but the escape reached them: an owner-role person in
// no client account rewrote a client member's agenda by id (review R2,
// finding 3).
//
// THE OWNER ROLE KEEPS THE OPERATOR RECORDS (the owner's decision "Option A",
// 2026-12-01, relayed by the coordinator; the design record's decisions of the
// second half). An OPERATOR RECORD is a kind of the PURE cluster-owner tier,
// @rowAuthz(clusterOwner) with or without a read floor, whose rows record an
// account (operatorRecordConcept): a Shopify store and the kinds mirrored from
// it, the commerce records, a campaign's send job and suppressions, a custom
// domain, an account's front door, the outbox. Those rows name no person, and
// the tier gives them to the cluster owner. For a person who acts in the owner
// role by their STORED role (primaryOwnerActs), they are exempt from the
// boundary's read half (contentPredicate), its write half
// (contentWriteAllowed, the Viewer's rule included), its placement
// (validateContentPlacement, and the stamp's check of an account a write
// names, callerMayWriteAccount) and from this file's rule
// (clusterOwnerArmPredicate, so clusterOwnerArmAdmitsRow and
// clusterOwnerEscapeHeld too): inside and outside client accounts, whether or
// not a client placed him, at whatever role it gave him. The tier then
// decides, as on the primary account's rows. In his words: "I thought those
// belong to system, and I thought that the primary owner has access to all his
// records and all system records. I mean the primary owner, not a normal owner
// of an account."
//
// NOTHING ELSE MOVES. The owned tier with the cluster-owner second arm (a
// client's people's own folders, files, notes, goals and runs) keeps the
// boundary and this rule for the owner too; the read floor of primary
// developers and admins stays under the boundary; a client's own people,
// whatever their role in the account, gain nothing. He said of a client's
// roles: "even if I'm a primary owner or developer, if I'm given a role in
// that client, I can only access and act as that role for that client."
//
// WHY THE STORED ROLE: the exemption widens what a person reaches, and the role
// on the context outlives a demotion, so it is read as the boundary reads a
// stored role, once per person per request (primaryOwnerActs says where and
// why). A demoted owner whose session still says owner gets nothing.
//
// INTERIM. It holds until account switching exists (a per-session account
// choice, designed in its own session). Then signing in to a client account
// holds the owner to that client's role on everything, operator records
// included, and this exception is removed.
//
// WHAT "RECORDED UNDER A CLIENT ACCOUNT" MEANS (recordedAccountMatch, asked with
// the primary account alone). The row's accountId names an account other than
// the primary one; or, on a kind whose account= names a list, its accountId
// records nothing and the list names accounts, none of them the primary one. A
// blank accountId records nothing. A row whose list names the primary account
// among others is the primary account's here, as it is to the write rules
// (contentWriteAllowed asks the accounts that admit a row, and the primary
// account always passes); on the five kinds whose rows can name a list, the
// tier's account arm admits such a row to the same people anyway.
//
// ONE ANSWER, WHEREVER A ROW IS DECIDED. The SQL half: enforceRowAuthzOnPlan
// ANDs a symbolic node (AccountScopeExpression.ClusterOwnerConcept) onto every
// cluster-owner leaf of the tier it injects (holdClusterOwnerArm), and the
// read's lowering replaces it with clusterOwnerArmPredicate, so a page is cut
// before its window. The row gate: rowAuthzAdmitsMode lets the arm admit a row
// only when the same lowered expression admits it (clusterOwnerArmAdmitsRow),
// which also decides unbound reads, graph expansion, a builtin's rows and live
// events (AdmitSubscriptionRow). The write guard: guardRowAuthzWrite takes no
// cluster-owner escape for a stored row the arm does not admit
// (clusterOwnerEscapeHeld), and the tier then decides through the row gate.
//
// THE RESULT CACHE KEY. The lowered node turns on three facts about the
// caller: whether the boundary judges them, which the `boundary:` term of
// planCacheSignature states by being there; the role on the context, which the
// `actor:` term carries on every read of a kind with a tier; and, on an
// operator record, whether they act in the owner role by their stored role,
// which the `boundary:` term names (clientBoundaryFingerprint) because neither
// of the others moves when an owner is demoted and his session still says
// owner. The row's account is the row's, not the caller's
// (TestTheClusterOwnerArmsKeyMovesWithTheJudgedAnswer,
// TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing).
//
// NOT HERE, AND STATED (the design record's limits). The read floor names a
// rank, not the cluster owner, and is not withdrawn: inside a client account
// primary staff at developer rank and above still read its store rows and its
// pipeline runs from the developer floor, a peer Developer's runs included
// (TestAReadFloorStillReachesInsideAClientAccount pins the store; the owner
// role reads the store as an operator record whatever the floor). The
// developer-peer privacy of the account arm does not bind the owner role
// (resolveDeveloperPeers), so the primary owner placed as a Developer reads a
// peer Developer's rows the arm shares. And a create is not a write onto a
// stored row: the raw insert's owner stamp (rowauthz_insert_stamp.go) still
// takes the escape, so a judged owner whom a client account made a Member or
// more can still file there a row naming another person as its owner, which
// they then neither read nor change; and the cluster-owner tier's create
// admission (create_rank_floor.go) reads the role on the context, so a demoted
// owner whose session still says owner, placed at Member or more, can still
// file an operator record there that he then neither reads nor changes.
// Whether any of these should follow is the owner's to decide.
//
// Regression tests: client_boundary_cluster_owner_db_test.go and, for the
// operator records, client_boundary_operator_records_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// ErrClientAccountRoleBinds refuses a judged person's write onto a row recorded
// under a client account that only the cluster-owner escape would have let
// through: inside the account they hold the role it gave them, and the tier
// does not make the row theirs to change at that role.
var ErrClientAccountRoleBinds = errors.New("organization_forbidden: inside a client account you hold only the role it gave you, and it does not let you change this row")

// clusterOwnerArmConcept reports whether the rule reaches concept: its rows
// record an account (a boundary kind, or a v1:calendar: kind the boundary
// leaves to rules of its own) and its tier is declared and not public, so it
// carries the write escape and possibly the read arm. The account row and
// v1:rbac:role are neither, as for the boundary.
func clusterOwnerArmConcept(concept string) bool {
	concept = strings.TrimSpace(concept)
	if !accountContentConcept(concept) && !(strings.HasPrefix(concept, "v1:calendar:") && belongsToDeclFor(concept).AccountScoped()) {
		return false
	}
	decl := rowAuthzDeclFor(concept)
	return decl != nil && decl.Tier != langparser.RowAuthzPublic
}

// holdClusterOwnerArm returns predicate, a tier's injected term for concept,
// with every cluster-owner leaf ANDed with the rule's node, so the arm admits a
// row only when the node, lowered for the caller, admits it too. The nodes on
// the path to a leaf are copied, never changed in place: the term is a fresh
// clone (rowAuthzPredicateExpr), and keeping it untouched keeps this function
// safe for any other caller.
//
// A negation is not descended into. No tier renders one, and the AND under a
// `!` would widen the term instead of narrowing it.
func holdClusterOwnerArm(predicate ExpressionNode, concept string) ExpressionNode {
	switch n := predicate.(type) {
	case *LogicalExpression:
		left, right := holdClusterOwnerArm(n.Left, concept), holdClusterOwnerArm(n.Right, concept)
		if left == n.Left && right == n.Right {
			return n
		}
		copied := *n
		copied.Left, copied.Right = left, right
		return &copied
	case *NotExpression:
		return n
	}
	if isClusterOwnerLeaf(predicate) {
		return &LogicalExpression{Op: LogicalAnd, Left: predicate, Right: &AccountScopeExpression{ClusterOwnerConcept: concept}}
	}
	return predicate
}

// treeHasClusterOwnerArm reports whether a tree carries the rule's node
// (AccountScopeExpression.ClusterOwnerConcept), by the walk of
// treeHasClientBoundary. A tree that carries one must be lowered before it
// reaches the SQL compiler, as every symbolic account node must.
func treeHasClusterOwnerArm(expr ExpressionNode) bool {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		return n.ClusterOwnerConcept != ""
	case *LogicalExpression:
		return treeHasClusterOwnerArm(n.Left) || treeHasClusterOwnerArm(n.Right)
	case *NotExpression:
		return treeHasClusterOwnerArm(n.Target)
	default:
		return false
	}
}

// clusterOwnerArmPredicate is the rule's node for concept, lowered for the
// caller: the constant true for a caller who holds no owner role on the
// context, whose arm is false whatever this answers, for a caller the
// boundary does not judge, and on an operator record for a caller who acts in
// the owner role by their stored role (ownerKeepsOperatorRecord, Option A);
// otherwise "the row records no client account". It reads nothing the
// boundary has not read for the request, and nothing at all for a caller who
// is not a cluster owner, but the owner role's stored role on an operator
// record (primaryOwnerActs). Safe on a nil engine.
func (e *MemQLEngine) clusterOwnerArmPredicate(ctx context.Context, concept string) ExpressionNode {
	if !rowAuthzIsClusterOwner(ctx) || !e.humanContentOperator(ctx) || e.ownerKeepsOperatorRecord(ctx, concept) {
		return &constantBoolExpression{value: true}
	}
	return recordedAccountMatch(concept, primaryAccountSpellings())
}

// operatorRecordConcept reports whether concept is an OPERATOR RECORD: a kind
// of the PURE cluster-owner tier (@rowAuthz(clusterOwner), with or without a
// read floor) whose rows record an account, so the boundary or the hold
// reaches it (clusterOwnerArmConcept). A Shopify store and every kind mirrored
// from it, the commerce records, a campaign's send job and suppressions, a
// custom domain, an account's front door, the outbox: rows that name no
// person, which the tier gives to the cluster owner. The owned tier with the
// cluster-owner second arm is not one, whatever it records: its rows are a
// client's people's own. Nor is a kind that declares no tier.
func operatorRecordConcept(concept string) bool {
	concept = strings.TrimSpace(concept)
	decl := rowAuthzDeclFor(concept)
	return decl != nil && decl.Tier == langparser.RowAuthzClusterOwner && clusterOwnerArmConcept(concept)
}

// ownerKeepsOperatorRecord is the owner's decision "Option A" for one kind and
// one caller: the kind is an operator record and the caller acts in the owner
// role by their stored role (primaryOwnerActs). When it holds, the boundary's
// read half (contentPredicate), its write half (contentWriteAllowed), its
// placement (validateContentPlacement, and the stamp's check of an account a
// write names, callerMayWriteAccount) and the hold of the tier's cluster-owner
// arm and escape (clusterOwnerArmPredicate) answer as for a row of the primary
// account, and the tier decides. The kind is asked first, so no other kind
// costs a read. Safe on a nil engine.
func (e *MemQLEngine) ownerKeepsOperatorRecord(ctx context.Context, concept string) bool {
	return operatorRecordConcept(concept) && e.primaryOwnerActs(ctx)
}

// primaryOwnerActs reports whether the actor on ctx acts in the OWNER ROLE BY
// THEIR STORED ROLE: a person the boundary judges (humanContentOperator) whose
// user row says owner, read as the boundary reads a stored role
// (contentIdentityRole, once per person per request). Memoised for the request
// per actor at its first ask (judgedActorEntry), as the judged answer and the
// allowed set are, so a read's predicates, its row gate and its cache key
// carry one answer; computed each time without a memo.
//
// THE STORED ROLE, BECAUSE THE ANSWER WIDENS WHAT A PERSON REACHES. The role
// on the context outlives a demotion (a session, a token), and an owner
// demoted while his session still says owner must reach no client's operator
// record (TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing). A read that
// fails, no such person, an inactive one and any other role answer false.
//
//   - In the person's own signed-in session the stored role is asked only
//     when the session's role is the owner's too. A session holding a lower
//     role is not acting in the owner role, and a promotion reaches it at the
//     next sign-in or RotateAuth, as it reaches every other gate
//     (boundaryMayJudge says the same of a promotion to primary staff). The
//     judged test read nothing in this session, and the allowed set must not
//     come to depend on a read it did not need: the set is fixed first
//     (allowedSetFor), so a read that fails here withholds the exemption and
//     nothing else. An actor asked before a failure keeps its set anyway
//     (judgedActorKey); this makes the order of the asks not matter.
//   - Anywhere else (a borrow of him, an actor the server built, a token's
//     claims, a forwarded hop, a badge), the stored role alone decides, which
//     the judged test has read already: the same answer however the context
//     was built, on this node or behind a mesh hop. The tier still reads the
//     role on the context, so a borrow (whose role is a writer's) gains only
//     what the boundary took from it: the server's work in his name on these
//     kinds, under internal origin, is not stopped by the account a row
//     records.
//
// The cluster acting for itself and the operator credential are never judged
// and never asked (step 2 of humanContentOperator). A role test's persona is a
// reserved user of its own, never the owner. Safe on a nil engine.
func (e *MemQLEngine) primaryOwnerActs(ctx context.Context) bool {
	if !e.humanContentOperator(ctx) {
		return false
	}
	ac, _ := auth.AccessFromContext(ctx)
	entry := judgedActorEntryFor(ctx, ac)
	if entry == nil {
		return e.resolvePrimaryOwnerActs(ctx, ac)
	}
	entry.ownerOnce.Do(func() { entry.owner = e.resolvePrimaryOwnerActs(ctx, ac) })
	return entry.owner
}

// resolvePrimaryOwnerActs is primaryOwnerActs for a judged actor, worked out.
func (e *MemQLEngine) resolvePrimaryOwnerActs(ctx context.Context, ac *auth.AccessContext) bool {
	if !roleIsNotTheActorsOwn(ctx, ac) {
		if !ac.IsClusterOwner() {
			return false
		}
		// Asked for its side effect: the actor's allowed set is fixed now,
		// before the read below, so a failure of that read cannot narrow it
		// (resolveAllowedSet honours a failed stored-role read of the request).
		e.allowedSetFor(ctx)
	}
	role, found, err := e.contentIdentityRole(ctx, ac.UserId)
	return err == nil && found && role == auth.RoleOwner
}

// clusterOwnerArmAdmitsRow is the row gate's half of the rule: may the
// cluster-owner arm admit this one row for the caller. True for a kind the rule
// does not reach. A row the expression cannot be evaluated over (an unreadable
// payload) answers false: the arm widens, so it is withheld from a row nobody
// can read the account of. Safe on a nil engine.
func (e *MemQLEngine) clusterOwnerArmAdmitsRow(ctx context.Context, concept, id string, payload []byte) bool {
	if !clusterOwnerArmConcept(concept) {
		return true
	}
	expr := e.clusterOwnerArmPredicate(ctx, concept)
	if constant, ok := expr.(*constantBoolExpression); ok {
		return constant.value
	}
	ok, err := nodeMatchesExpression(memorynodes.MemoryNode{ID: id, Payload: json.RawMessage(payload)}, expr, map[string]map[string]any{})
	return err == nil && ok
}

// clusterOwnerEscapeHeld reports whether the write guard must not take its
// cluster-owner escape for a write onto this stored row: the rule reaches the
// kind, the caller holds the owner role on the context, and the arm would not
// admit the row for them (they are judged and the row is recorded under a
// client account). Internal origin is not asked: the guard keeps that escape.
// A stored row that cannot be encoded is held, so the guard refuses it as it
// refuses any row it cannot read an owner off. Safe on a nil engine.
func (e *MemQLEngine) clusterOwnerEscapeHeld(ctx context.Context, concept, id string, stored map[string]any) bool {
	if !clusterOwnerArmConcept(concept) || !rowAuthzIsClusterOwner(ctx) {
		return false
	}
	payload, err := json.Marshal(stored)
	if err != nil {
		return true
	}
	return !e.clusterOwnerArmAdmitsRow(ctx, concept, id, payload)
}

// clusterOwnerHeldRefusal is the guard's refusal of a write the escape would
// have let through, wrapping ErrClientAccountRoleBinds so a caller recognises
// it with errors.Is. Like rowAuthzWriteRefusal it does not echo the row's
// owner.
func clusterOwnerHeldRefusal(concept, id string) error {
	return fmt.Errorf("%w (row-authz: %s row %q is recorded under a client account, where the cluster-owner escape does not apply, and its tier does not make it yours to change)", ErrClientAccountRoleBinds, concept, id)
}

// primaryAccountSpellings is every spelling of the primary account's id the
// engine stores (addAccountSpellings), sorted so the compiled parameter list is
// stable.
func primaryAccountSpellings() []string {
	set := map[string]struct{}{}
	addAccountSpellings(set, primaryAccountBareId())
	out := make([]string, 0, len(set))
	for spelling := range set {
		out = append(out, spelling)
	}
	sort.Strings(out)
	return out
}

// recordedAccountMatch is "the row records no account, or records one of
// allowed": the account half of the boundary's predicate (contentPredicate),
// one shape for both of its askers. allowed is every spelling of every account
// it names. For a kind whose account= names another field (a list of the
// accounts a row is shared with), the recorded account decides first and the
// list is read only for a row that records none:
//
//	accountId in allowed, OR (accountId records nothing AND the list names nothing or an account in allowed)
//
// Otherwise the accountId alone: absent, null, blank, or in allowed.
func recordedAccountMatch(concept string, allowed []string) ExpressionNode {
	inAllowed := func(field string) ExpressionNode {
		return &accountScopeMatch{field: field, accounts: allowed}
	}
	noneOrAllowed := func(field string) ExpressionNode {
		return &accountScopeMatch{field: field, accounts: allowed, allowUntied: true}
	}
	// An empty list rather than a nil one: the SQL arm binds the list as an
	// array, and an empty array matches nothing where a NULL one makes the
	// whole test NULL.
	none := func(field string) ExpressionNode {
		return &accountScopeMatch{field: field, accounts: []string{}, allowUntied: true}
	}
	if decl := rowAuthzDeclFor(concept); decl != nil {
		if shared := strings.TrimSpace(decl.Account); shared != "" && shared != accountField {
			return &LogicalExpression{Op: LogicalOr, Left: inAllowed(accountField), Right: &LogicalExpression{
				Op: LogicalAnd, Left: none(accountField), Right: noneOrAllowed(shared),
			}}
		}
	}
	return noneOrAllowed(accountField)
}
