package memql

// Row-authz ENFORCEMENT on the READ path (memql#3172, Phase 3 of the
// #2803 ruling).
//
// Phase 1 (#2920) made each concept DECLARE who may see its rows.
// Phase 2 (#2921) computed the predicate that declaration WOULD inject
// and threw it away. This file ANDs it in.
//
// SCOPE IS THE READ PATH. The write side is its own file:
// rowauthz_write_guard.go landed the update/delete owner match
// (memql#3174), which resolves the target row in executeWrite and
// refuses when its declared owner is not the actor. It shares this
// file's rowAuthzAdmits, so "who owns this row" has one answer in both
// directions. Still open on the write side: the raw `insert(`
// short-circuit that reaches the store without passing the mutation
// template can forge the owner field on a CREATE (memql#3059 / #3175),
// and the boot seeder writes past executeWrite entirely (#3176).
//
// Two mechanisms, and they answer different questions.
//
//  1. FILTER INJECTION, resolved from the construct's DECLARED BINDING
//     (plan.BoundConcept). The tier's predicate is ANDed into the plan
//     root before the read runs, so the narrowing pushes down into SQL.
//     This is the mechanism for every named construct.
//
//  2. ROW ADMISSION, resolved from THE ROW'S OWN concept. Every row on
//     its way out of the engine is checked against the tier its own
//     concept declares. This is the mechanism for reads that have no
//     declared binding to resolve from -- a raw client-supplied query
//     string (`handleExecuteQuery` passes one straight through) -- and
//     the ONLY mechanism available to two paths with no filter to AND
//     anything into: graph expansion, which reaches rows through
//     relationship definitions, and a TOP-LEVEL BUILTIN CALL, whose
//     rows come out of a Go handler rather than a query (memql#3982).
//
// Neither mechanism reads the filter to decide whether to engage. That
// is the whole of memql#3172 finding 1: the refused implementation
// asked `extractConceptFromExpression`, which answers "" for anything
// that is not a top-level `concept==<id>` equality, so naming a row by
// id, a top-level `||`, or a negated concept each turned enforcement
// off -- from a raw query string AND from authored DSL, since an
// authored `filter a || b` lowers to a top-level OR.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// rowAuthzPredicateCache memoises the parsed form of a rendered
// predicate. The parse is pure and the rendered set is tiny (one entry
// per declared tier), so this keeps enforcement off the per-query parse
// budget without introducing a second spelling of the predicate.
var rowAuthzPredicateCache sync.Map // string -> ExpressionNode

// rowAuthzPredicateExpr builds the expression a tier ANDs into a read.
//
// It parses the string InjectedPredicate renders rather than hand-
// building the AST, so the term the engine enforces is literally the
// term shadow mode reports and the term an author would have typed.
// Two spellings of one predicate is how a renderer and a matcher drift
// into disagreeing about the very thing they both exist to describe --
// the memql#3029 near-miss this file refuses to repeat.
//
// Returns (nil, nil) for the `public` tier, which injects nothing by
// declaration. Every other unusable declaration is an ERROR rather than
// a silent skip: a tier that cannot be turned into a predicate is a
// broken authorization statement, and the read must refuse rather than
// proceed unenforced.
func rowAuthzPredicateExpr(decl *langparser.RowAuthzDecl) (ExpressionNode, error) {
	if decl == nil {
		return nil, nil
	}
	switch decl.Tier {
	case langparser.RowAuthzPublic:
		return nil, nil

	case langparser.RowAuthzGranted:
		spec := strings.TrimSpace(decl.Spec)
		if spec == "" {
			return nil, fmt.Errorf("row-authz: the granted tier names no spec, so there is no predicate to enforce")
		}
		// Built rather than parsed: a bare identifier does not parse as a
		// filter, and the engine's evaluator already expands a
		// SpecReferenceExpression through the spec registry.
		return &SpecReferenceExpression{Name: spec}, nil

	case langparser.RowAuthzOwned:
		if strings.TrimSpace(decl.Owner) == "" {
			return nil, fmt.Errorf("row-authz: the owned tier names no owner field, so there is no predicate to enforce")
		}
	case langparser.RowAuthzClusterOwner:
	default:
		return nil, fmt.Errorf("row-authz: unknown tier %q", decl.Tier)
	}

	rendered := InjectedPredicate(decl)
	if strings.TrimSpace(rendered) == "" {
		return nil, fmt.Errorf("row-authz: tier %q rendered no predicate", decl.Tier)
	}
	var base ExpressionNode
	if cached, ok := rowAuthzPredicateCache.Load(rendered); ok {
		base = cloneRowAuthzPredicate(cached.(ExpressionNode))
	} else {
		parsed, err := parseViaLangparser(rendered, false)
		if err != nil {
			return nil, fmt.Errorf("row-authz: predicate %q does not parse: %w", rendered, err)
		}
		if parsed.Root == nil {
			return nil, fmt.Errorf("row-authz: predicate %q parsed to nothing", rendered)
		}
		rowAuthzPredicateCache.Store(rendered, parsed.Root)
		base = cloneRowAuthzPredicate(parsed.Root)
	}
	return orReadFloor(orAccountScope(orRankScope(base, decl), decl), decl), nil
}

// orRankScope ORs the rank branch onto a rendered tier predicate
// (epic memql#4832, D2).
//
// IT IS OR-ED, NOT SUBSTITUTED, and both halves stay load-bearing: the
// owner comparison is what keeps "your own rows" true for a caller the
// user table cannot rank -- a principal whose row is missing, or a role
// slug the ladder does not know -- and the rank branch is what adds
// everybody below them. Replacing the owner term with the rank term would
// make a user's access to their OWN data depend on a second lookup
// succeeding.
//
// The node is SYMBOLIC and is resolved per request at execution. It is
// NOT rendered through InjectedPredicate: that function returns a string
// an author could have typed, and there is no author spelling for "every
// principal at or below my rank" -- inventing one would put a resolved
// list of user ids into a cached plan, and into shadow mode's reports.
func orRankScope(base ExpressionNode, decl *langparser.RowAuthzDecl) ExpressionNode {
	if decl == nil || !decl.RankVisible {
		return base
	}
	rank := &RankScopeExpression{
		OwnerField:   strings.TrimSpace(decl.Owner),
		UnownedFloor: strings.TrimSpace(decl.Unowned),
	}
	if base == nil {
		return rank
	}
	return &LogicalExpression{Op: LogicalOr, Left: base, Right: rank}
}

// orAccountScope ORs the account branch onto a rendered tier predicate
// (epic memql#5165, D3).
//
// The same shape as orRankScope above and for the same reasons: OR-ed rather
// than substituted, so the owner comparison keeps "your own rows" true for a
// caller whose memberships cannot be resolved; and SYMBOLIC rather than
// rendered through InjectedPredicate, because there is no author spelling for
// "every account my groups tie me to" and inventing one would bake one
// caller's account list into a plan every other caller reuses.
//
// It composes with the rank branch rather than replacing it. A concept may
// declare both, and the two answer different questions -- "whose rows may I
// see by rank" and "whose rows may I see by client" -- so a row admitted by
// either is admitted.
func orAccountScope(base ExpressionNode, decl *langparser.RowAuthzDecl) ExpressionNode {
	if decl == nil || strings.TrimSpace(decl.Account) == "" {
		return base
	}
	account := &AccountScopeExpression{Field: strings.TrimSpace(decl.Account), OwnerField: strings.TrimSpace(decl.Owner)}
	if base == nil {
		return account
	}
	return &LogicalExpression{Op: LogicalOr, Left: base, Right: account}
}

// cloneRowAuthzPredicate copies the cached node so a caller that mutates
// the injected term in place -- rewriteFilterFieldRefs does exactly that,
// turning the bare `ownerUserId` into `payload.ownerUserId` -- cannot
// corrupt the cache entry every later query is handed.
//
// It RECURSES, and that is not a tidy-up. Until the composite tier
// (memql#4312) every rendered predicate was a single comparison, so a
// one-level copy was a complete copy and the shape of the function said
// so. The composite renders a disjunction; a one-level copy of it copies
// the LogicalExpression and shares both branches, so the first query to
// rewrite `requestedBy` -> `payload.requestedBy` would rewrite it inside
// the cache -- and the second query over the concept would get a term
// reading `payload.payload.requestedBy`. Silent, and it narrows to
// nothing rather than failing.
func cloneRowAuthzPredicate(expr ExpressionNode) ExpressionNode {
	switch n := expr.(type) {
	case *ComparisonExpression:
		copied := *n
		return &copied
	case *LogicalExpression:
		copied := *n
		copied.Left = cloneRowAuthzPredicate(n.Left)
		copied.Right = cloneRowAuthzPredicate(n.Right)
		return &copied
	case *NotExpression:
		// No tier renders a negation today. If one ever does, a one-level
		// copy would share the operand with the cache -- the composite
		// tier's lesson above, one node over -- so the copy recurses.
		return &NotExpression{Target: cloneRowAuthzPredicate(n.Target)}
	default:
		// A SpecReferenceExpression (the granted tier) carries a name and
		// nothing mutable; anything else is a node this renderer does not
		// produce. Returning it as-is preserves today's behaviour for both.
		return expr
	}
}

// stampRowAuthzConcept marks every comparison in an injected term with the
// concept whose declaration produced it.
//
// One stamp per comparison, because the composite tier's term has TWO --
// the owner equality and the admin gate -- and the canonicalize-RHS pass
// runs over whichever it finds. See ComparisonExpression.RowAuthzConcept
// for why an unstamped injected term matches nothing at all.
func stampRowAuthzConcept(expr ExpressionNode, conceptName string) {
	switch n := expr.(type) {
	case *ComparisonExpression:
		n.RowAuthzConcept = conceptName
	case *LogicalExpression:
		stampRowAuthzConcept(n.Left, conceptName)
		stampRowAuthzConcept(n.Right, conceptName)
	case *NotExpression:
		stampRowAuthzConcept(n.Target, conceptName)
	}
}

// enforceRowAuthzOnPlan ANDs the plan's declared tier into its root.
//
// Resolution is from plan.BoundConcept. A plan with no bound concept --
// a raw query string, an inline expression -- is left alone HERE and
// enforced per-row instead (rowAuthzAdmits); there is no filter-text
// fallback, deliberately.
//
// Precedence: the predicate is ANDed at the ROOT, so an author's
// `a || b` becomes `((a) || (b)) && (authz)` rather than binding to the
// last disjunct.
func enforceRowAuthzOnPlan(plan *QueryPlan) error {
	if plan == nil || plan.Root == nil {
		return nil
	}
	conceptName := strings.TrimSpace(plan.BoundConcept)
	if conceptName == "" {
		return nil
	}
	decl := rowAuthzDeclFor(conceptName)
	// THE CLIENT BOUNDARY (client approval design, step 1; client_boundary.go)
	// is one more AND on every bound read of a kind that records an account,
	// whatever the kind declares. The node is symbolic, like the account and
	// rank nodes, because this function has no caller to ask: it lowers per
	// request to the caller's boundary predicate, the constant true for
	// anybody the boundary does not judge, so the SQL half and the row gate
	// (contentRowAllowed, first in rowAuthzAdmitsMode) evaluate one expression
	// and a page is cut before the scan window, never after it
	// (TestAPageOfAKindWithAClientsRowsComesBackFull).
	//
	// A KIND THAT DECLARES NO TIER is cut too, and that is why the boundary is
	// asked before the early return below: nineteen boundary kinds declare
	// nothing (agents, attachments, knowledge chunks, site health). For them
	// the node is ANDed onto the root and nothing else is injected, so
	// RowAuthzInjected stays false. That flag folds the caller into the cache
	// key, and these kinds are read by everybody: turning it on would split
	// every shared entry by caller for a node that lowers to true for almost
	// all of them. A judged caller is kept apart by the `boundary:` term of
	// planCacheSignature instead (TestAnUndeclaredKindIsCutForAJudgedReaderOnly).
	//
	// THE RULE FOR ROWS WITH NO ACCOUNT (client approval design, step 3;
	// unplaced_rows.go) is one more AND beside the boundary's, on every bound
	// read of a kind the rule covers, for the same reasons. The node is
	// symbolic because this runs at parse time with nobody to ask whether the
	// rule is in force: the read's lowering asks (scopedUnplacedPredicate) and
	// answers the constant true until it is, so nothing changes for anybody
	// while account recording is off or the job has finished no pass of the
	// kind. And a page is cut before its window only when the SQL carries the
	// rule (TestAPageOfAKindWithLeftoverRowsComesBackFull). A kind that
	// declares no tier gets it on the root with RowAuthzInjected left off, as
	// the boundary node does: such a kind has no owner arm, so every reader
	// the rule binds lowers it alike and its shared entries stay shared, a
	// reader the rule exempts being kept apart by the `unplaced:` term of
	// planCacheSignature instead.
	content := accountContentConcept(conceptName)
	unplaced := unplacedRuleConcept(conceptName)
	if decl == nil {
		if content {
			plan.Root = &LogicalExpression{Op: LogicalAnd, Left: plan.Root, Right: &AccountScopeExpression{ContentConcept: conceptName}}
		}
		if unplaced {
			plan.Root = &LogicalExpression{Op: LogicalAnd, Left: plan.Root, Right: &AccountScopeExpression{UnplacedConcept: conceptName}}
		}
		return nil
	}
	predicate, err := rowAuthzPredicateExpr(decl)
	if err != nil {
		return fmt.Errorf("query over %s: %w", conceptName, err)
	}
	if predicate == nil {
		// The public tier, and only the public tier. It is never a boundary
		// kind: its rows are everybody's by declaration.
		return nil
	}
	if clusterOwnerArmConcept(conceptName) {
		// THE CLUSTER-OWNER ARM INSIDE A CLIENT ACCOUNT
		// (client_boundary_cluster_owner.go). Every cluster-owner leaf of the
		// tier is ANDed with a symbolic node that lowers, per request, to the
		// constant true for anybody the boundary does not judge and to "the
		// row records no client account" for a judged cluster owner: inside a
		// client account they read what the tier's other arms give them, which
		// is what a client's own member at the role the account gave reads.
		// On an operator record (the pure cluster-owner tier) it lowers to
		// true as well for a person who acts in the owner role by their stored
		// role (ownerKeepsOperatorRecord; the owner's decision "Option A").
		// Symbolic for the boundary node's reason, and inside the tier rather
		// than beside it because it narrows one arm, not the whole read. The
		// row gate's twin is clusterOwnerArmAdmitsRow, in rowAuthzAdmitsMode.
		predicate = holdClusterOwnerArm(predicate, conceptName)
	}
	if content {
		// ANDed onto the tier and before the organization node below, so the
		// boundary takes away from whatever the tier and the organization
		// grant, and from nothing else.
		predicate = &LogicalExpression{Op: LogicalAnd, Left: predicate, Right: &AccountScopeExpression{ContentConcept: conceptName}}
	}
	if unplaced {
		// Beside the boundary node and before the organization node, so the
		// rule too takes away from whatever the tier and the organization
		// grant, and from nothing else. A public kind returned above: the
		// rule never covers one.
		predicate = &LogicalExpression{Op: LogicalAnd, Left: predicate, Right: &AccountScopeExpression{UnplacedConcept: conceptName}}
	}
	if conceptName == accountCalendarConcept {
		// THE SHARED CALENDAR'S READ RULE (account_calendar.go), one more AND
		// beside the boundary's, for every person: an event is read only in
		// an account whose calendar the reader may open, whatever the tier's
		// owner and cluster-owner arms say, so authorship and rank open
		// nothing. Symbolic for the boundary's reason, and lowered to the
		// constant true for the cluster's own actors and the operator
		// credential. The tier's account arm loses the developer-peer
		// privacy first: publishing to the account's calendar shares the
		// event with its Calendar users, a peer Developer among them
		// (calendarSharedAccountArm; the row gate's twin is
		// calendarAccountArmDecl).
		predicate = &LogicalExpression{Op: LogicalAnd, Left: calendarSharedAccountArm(predicate), Right: &AccountScopeExpression{CalendarConcept: conceptName}}
	}
	// Stamp the concept ON the injected node so the canonicalize-RHS pass
	// resolves it from the DECLARATION too (memql#3172). Without this the
	// pass falls back to extractConceptFromExpression, which answers ""
	// for every spelling this task exists to cover, and the owner field
	// is an @relationship -- so the term would compare the bare
	// `actor.userId` against a canonical stored `v1:identity:user:<id>`
	// and match nothing at all.
	if organizationOwnedConcept(conceptName) {
		predicate = &LogicalExpression{Op: LogicalAnd, Left: predicate, Right: &AccountScopeExpression{Field: "accountId", Organization: true, AllowUntied: true, Resource: organizationApp(conceptName)}}
	} else if conceptName == conceptAccountsAccount {
		// THE DECLARED TIER STAYS IN THE PREDICATE, FOR THE OPERATORS IT BINDS.
		// The row gate decides an account three ways (rowAuthzAdmitsMode): a
		// member's by the organization boundary alone, accounts staff
		// (developer and owner, accountsStaff) outright, and any other
		// organization operator (an admin) by this tier -- owner, rank,
		// unowned floor, cluster owner. The account node answers the first and
		// lowers to a constant for an operator, so when it REPLACED the tier
		// (87138fb3f0) no operator's rank term reached SQL. The gate then
		// dropped higher-ranked rows after the scan window was cut, a short
		// page read as exhaustion, and an admin lost every account past the
		// first page whose window held one, their own included. The RankExempt
		// arm is true for every caller the gate does not hold to the tier, so
		// the tier binds exactly the callers the gate applies it to.
		// Regressions: TestAPageFullOfHigherRankedRowsDoesNotReadAsExhaustion
		// and TestADeveloperReadsAndEditsAnOwnersAccount (db), and
		// TestAnAccountsReadCarriesTheTierForOperatorsOnly.
		//
		// The InAccount arm is the client approval addition: an operator the
		// tier binds (an admin) also reads the row of an account they are in.
		// The primary owner now stands in as owner of an account an admin
		// creates, which takes it out of the admin's tier; without this arm
		// they would lose the account they just made. Its row-gate twin is
		// accountInRowAdmits, directly after the accountsStaff admission.
		// Regressions: TestAnAdminStillReadsAndEditsTheAccountTheyCreated and
		// TestAPageOfAccountsIsFullForAnAdminInSome (db).
		predicate = &LogicalExpression{
			Op:   LogicalAnd,
			Left: &AccountScopeExpression{Field: "id", Organization: true, RowID: true},
			Right: &LogicalExpression{
				Op: LogicalOr,
				Left: &LogicalExpression{
					Op:    LogicalOr,
					Left:  predicate,
					Right: &AccountScopeExpression{RankExempt: true},
				},
				Right: &AccountScopeExpression{InAccount: true},
			},
		}
	}
	stampRowAuthzConcept(predicate, conceptName)
	plan.Root = &LogicalExpression{Op: LogicalAnd, Left: plan.Root, Right: predicate}
	plan.RowAuthzInjected = true
	plan.RowAuthzConcept = conceptName
	return nil
}

// refuseRowAuthzWithoutActor refuses a read whose injected term compares
// against a caller identity that is not there.
//
// memql#3172 finding 4. An `ownerUserId == <empty string>` term is a
// legal predicate that MATCHES: any row stored with an empty owner comes
// back, and an unauthenticated caller is handed rows on what is supposed
// to be an ownership gate. The
// self-owned spelling (`owner="id"`) fails closed for free, since no row
// carries an empty id -- so the two forms of one tier disagreed about
// what happens to an anonymous caller. They agree now, by refusing.
//
// The refusal is an ERROR rather than an empty result on purpose: an
// empty result is indistinguishable from "you own nothing", which is
// the answer a caller who never authenticated should not be given.
func refuseRowAuthzWithoutActor(ctx context.Context, plan *QueryPlan) error {
	if plan == nil || !plan.RowAuthzInjected {
		return nil
	}
	decl := rowAuthzDeclFor(plan.RowAuthzConcept)
	if decl == nil || decl.Tier != langparser.RowAuthzOwned {
		return nil
	}
	if strings.TrimSpace(rowAuthzActorUserId(ctx)) != "" {
		return nil
	}
	return fmt.Errorf(
		"row-authz: %s declares the owned tier (%s) and this read carries no caller identity, "+
			"so the injected term would compare against the empty string and return rows owned "+
			"by nobody. Refused (memql#3172). Authenticate the call, or read the concept from a "+
			"context carrying an AccessContext",
		plan.RowAuthzConcept, InjectedPredicate(decl))
}

// rowAuthzActorUserId reads the caller's user id off the request
// context through the canonical envelope, so this file cannot drift
// from the four other surfaces that resolve `actor.userId`.
func rowAuthzActorUserId(ctx context.Context) string {
	ac, _ := auth.AccessFromContext(ctx)
	v, ok := auth.ActorEnvelopeValue(ac, "userId")
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// rowAuthzIsClusterOwner reads the caller's cluster-owner bit through
// the same envelope. A missing AccessContext DENIES (memql#2801).
func rowAuthzIsClusterOwner(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	v, ok := auth.ActorEnvelopeValue(ac, "isClusterOwner")
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

// rowAuthzAdmission is what the row gate concluded about one row.
type rowAuthzAdmission int

const (
	// rowAuthzAdmit -- the row's concept declares nothing, declares
	// public, or declares a tier this caller satisfies.
	rowAuthzAdmit rowAuthzAdmission = iota
	// rowAuthzDeny -- the row's concept declares a tier this caller
	// does not satisfy.
	rowAuthzDeny
	// rowAuthzUndecided -- the tier cannot be decided against a single
	// row in isolation. Today that is the `granted` tier alone, whose
	// predicate is a relationship spec: deciding it needs the join the
	// filter performs, and a row on its own does not carry the answer.
	rowAuthzUndecided
)

// rowAuthzAdmits decides whether one row may be returned to the caller,
// from THE ROW'S OWN concept declaration.
//
// This is the half of enforcement that cannot be steered by how the
// filter was spelled, because it never looks at the filter. It is what
// covers a raw query string (which has no declared binding to resolve a
// tier from) and graph expansion (which has no filter at all).
func rowAuthzAdmits(ctx context.Context, conceptName string, id string, payload []byte) rowAuthzAdmission {
	return rowAuthzAdmitsMode(ctx, conceptName, id, payload, false)
}

// rowAuthzAdmitsWrite is the WRITE-side admission. It differs from the
// read side in exactly one place -- the rank comparison is STRICT (D3)
// where the read is inclusive (D2) -- and shares everything else,
// including the owner comparison, so "who owns this row" keeps one answer
// in both directions.
//
// THE SPLIT IS THE POINT. Before the rank rules the write guard could
// delegate to rowAuthzAdmits outright, because "may read" and "may write"
// had the same answer: the owner, and nobody else. D2 breaks that -- it
// admits PEERS to reads and D3 refuses them writes -- so a write path
// that kept delegating to the read admission would hand every peer write
// authority the moment a concept declared rankVisible. It is a one-word
// difference and it is the difference between the two decisions.
func rowAuthzAdmitsWrite(ctx context.Context, conceptName string, id string, payload []byte) rowAuthzAdmission {
	return rowAuthzAdmitsMode(ctx, conceptName, id, payload, true)
}

func rowAuthzAdmitsMode(ctx context.Context, conceptName string, id string, payload []byte, write bool) rowAuthzAdmission {
	if !workScopeAdmitsRow(ctx, conceptName, payload) {
		return rowAuthzDeny
	}
	// CONNECTOR ACTOR (epic memql#4378, D4). Answered FIRST and never
	// falls through, in both directions.
	//
	// A connector is admitted to the concepts whose @origin or
	// @mirroredTo names it, regardless of tier -- that is how a mirror's
	// own filler reaches rows a clusterOwner tier would refuse it. And a
	// connector reaching a concept that does NOT name it is DENIED here
	// rather than left to the tier below, which is the half that makes
	// this a targeted rule instead of a bypass: falling through would
	// hand a connector whatever the tier grants a stranger, and for the
	// tree's ~88 undeclared concepts that is everything.
	if admitted, isConnector := connectorAdmission(ctx, conceptName); isConnector {
		if admitted {
			return rowAuthzAdmit
		}
		return rowAuthzDeny
	}

	// ANONYMOUS ACTOR (epic memql#4541, D4). Answered SECOND and, like the
	// connector above, never falls through in either direction.
	//
	// The reason it must not fall through is the `decl == nil` branch
	// immediately below: an undeclared concept admits unconditionally, which
	// is right for the callers that branch was written for and catastrophic
	// for a stranger. Undeclared is UNMEASURED, not public. See
	// rowauthz_anonymous.go.
	//
	// Order against the connector branch does not matter -- no actor is both
	// -- but connector stays first because it is the older rule and moving
	// it would look like a decision.
	if admitted, isAnonymous := anonymousAdmission(ctx, conceptName); isAnonymous {
		if admitted {
			return rowAuthzAdmit
		}
		return rowAuthzDeny
	}

	// THE CLIENT BOUNDARY (client approval design, step 1). Answered before
	// every tier and every admission below, reads and writes alike, because it
	// is not a tier and only ever takes away: a row recorded under a client
	// account a judged person is not in is refused whatever the tier, the
	// cluster-owner escape, the rank floor or the account grant would say. A
	// kind that declares no tier is covered too, which is why it cannot wait
	// for the `decl == nil` branch. It evaluates the predicate the read's SQL
	// carries (enforceRowAuthzOnPlan), so a row the filter selected is never
	// dropped here, and it is what decides the reads that carry no filter: an
	// unbound query, graph expansion, a builtin's rows, a subscription. For
	// anybody the boundary does not judge it is the constant true, and so it
	// is on an operator record for a person who acts in the owner role by
	// their stored role (the owner's decision "Option A";
	// ownerKeepsOperatorRecord in client_boundary_cluster_owner.go).
	if !contentRowAllowed(ctx, conceptName, id, payload) {
		return rowAuthzDeny
	}
	// THE SHARED CALENDAR'S READ RULE (account_calendar.go), beside the
	// boundary and for the same reasons: it only takes away, it binds every
	// person whatever the tier's owner and cluster-owner arms would say, and
	// it is what decides the reads that carry no filter, a live event among
	// them. It evaluates the predicate a bound read's SQL carries
	// (enforceRowAuthzOnPlan). Asked for writes too: a row a person may not
	// read is not one they change, and the verb is the write validation's
	// (validateAccountCalendarEvent). True for every other kind.
	if !calendarRowAllowed(ctx, conceptName, id, payload) {
		return rowAuthzDeny
	}

	// NO CLIENT READS THESE ROWS, WHATEVER THE TIER SAYS (design D14). Answered
	// before the tier because it is not a tier: the concepts on this list are
	// reached by clients only through builtins that pass the part and the
	// organization gate, and a read that does not go through one passes
	// neither. Reads only -- the write side is @serverWritten. Every read shape
	// arrives here, since this function is the per-row admission of queries,
	// graph expansion, asOf and subscriptions; internal origin and the cluster
	// acting (a synthetic actor), neither of which a request can be, are how the
	// server's own readers pass. Borrowed authority is not an exit. See
	// clientUnreadableConcepts for the reasons.
	if !write && clientReadRefused(ctx, conceptName) {
		return rowAuthzDeny
	}
	if organizationOperator(ctx) && HasOrganizationBoundary(conceptName) && !organizationAppAllowsRow(ctx, "", "") {
		return rowAuthzDeny
	}
	// ACCOUNTS STAFF view and manage every organization's account (owner's
	// direction, 2026-11-10), reads and writes alike. Below the line above on
	// purpose, so a denied data read still wins; the construct floors
	// (@requiresRank on the account mutations) still decide who may call.
	// The SQL half is the RankExempt arm in enforceRowAuthzOnPlan.
	if conceptName == conceptAccountsAccount && accountsStaff(ctx) {
		return rowAuthzAdmit
	}
	// AN OPERATOR IN A CLIENT ACCOUNT reads that account's row, and writes it
	// at Developer or above by the role the account gave them (client
	// approval, account_stand_in.go): the admin who created an account the
	// primary owner now owns keeps it. The SQL half is the InAccount arm in
	// enforceRowAuthzOnPlan. Any other caller falls through unchanged.
	if conceptName == conceptAccountsAccount && organizationOperator(ctx) && accountInRowAdmits(ctx, id, write) {
		return rowAuthzAdmit
	}
	if !organizationOperator(ctx) && conceptName == conceptAccountsAccount {
		if write {
			return rowAuthzDeny
		}
		scope := accountScopeFromContext(ctx)
		if scope != nil && scope.admits(id) && organizationAppAllowsRow(ctx, id, "") {
			return rowAuthzAdmit
		}
		return rowAuthzDeny
	}
	// THE MEMBER ARM OF THE ORGANIZATION-OWNED KINDS: the app allowed in the
	// row's account and the account in the caller's scope. An organization
	// operator skipped it, which is how primary staff reached every client's
	// sites and campaigns. A person the client boundary judges takes it,
	// operator or not: a client's organization rows are its data, and their
	// scope is their allowed set (resolveAccountScope), so this is the row
	// gate's half of the member path the organization node takes in SQL for
	// them (accountScopeComparisonBase). Account rows, just above, keep the
	// operator's skip: they are administration (design D14). Nobody the
	// boundary does not judge sees a change.
	if organizationOwnedConcept(conceptName) && (!organizationOperator(ctx) || contentEngine(ctx).humanContentOperator(ctx)) {
		row := map[string]any{}
		if json.Unmarshal(payload, &row) != nil {
			return rowAuthzDeny
		}
		account, _ := row["accountId"].(string)
		if !organizationAppAllowsRow(ctx, account, organizationApp(conceptName)) {
			return rowAuthzDeny
		}
		if strings.TrimSpace(account) != "" {
			scope := accountScopeFromContext(ctx)
			if scope == nil || !scope.admits(account) {
				return rowAuthzDeny
			}
		}
	}
	decl := rowAuthzDeclFor(conceptName)
	if decl == nil {
		// UNDECLARED. Not "safe" and not "unchanged" -- unmeasured, in the
		// undeclared gate's own words. Admitting unconditionally is fine
		// for a concept whose rows carry nothing personal; it is how
		// memql#3350's generic-browse hole over v1:identity:user's eight
		// @pii fields existed. One narrowing, on the unbound read path
		// only: rowauthz_pii_unbound.go.
		if rowAuthzPIIUnboundDenies(ctx, conceptName, id) {
			return rowAuthzDeny
		}
		return rowAuthzAdmit
	}
	switch decl.Tier {
	case langparser.RowAuthzPublic:
		return rowAuthzAdmit

	case langparser.RowAuthzClusterOwner:
		// The tier is the cluster-owner arm alone, and inside a client account
		// it does not admit a judged person (clusterOwnerArmAdmitsRow, the
		// expression the read's SQL carries): a client's own member at any
		// role reads none of these rows either. Except a person who acts in the
		// owner role by their stored role: these kinds are operator records,
		// which stay with the owner role in every account (the owner's
		// decision "Option A"), and the arm admits him on them as on the
		// primary account's rows.
		if rowAuthzIsClusterOwner(ctx) && contentEngine(ctx).clusterOwnerArmAdmitsRow(ctx, conceptName, id, payload) {
			return rowAuthzAdmit
		}
		// The READ FLOOR (memql#5216), OR-ed on exactly as the injected
		// predicate ORs it: a concept may say its rows are administrative to
		// WRITE and readable from a rank down. Absent a floor this is the
		// pre-existing deny, unchanged.
		//
		// Reads only. rowAuthzAdmitsWrite reaches this same switch, so the
		// guard against a floor becoming a write permission is one rung up --
		// see rowAuthzWriteEscapeFor's caller, which never consults this arm
		// for a write.
		if !write && readFloorAdmitsRow(ctx, decl) {
			return rowAuthzAdmit
		}
		return rowAuthzDeny

	case langparser.RowAuthzGranted:
		return rowAuthzUndecided

	case langparser.RowAuthzOwned:
		caller := strings.TrimSpace(rowAuthzActorUserId(ctx))
		if caller == "" {
			// Finding 4 again, on the row side: no identity, no rows.
			//
			// CHECKED BEFORE the composite bypass below, deliberately. A
			// caller with no access context resolves isClusterOwner as
			// false (memql#2801), so the order does not change the answer
			// today -- but "no identity, no rows" is the stronger of the
			// two statements and reading it first is what keeps it true if
			// the envelope ever learns to answer differently.
			return rowAuthzDeny
		}
		// The COMPOSITE tier (memql#4312), `owner="<field>", clusterOwner`:
		// the owner, OR a cluster owner. Checked before the owner
		// comparison because the admin branch does not read the owner field
		// at all -- a row that cannot say who owns it is still an
		// administrable row.
		// NOT ON A RANK-STRICT WRITE. rowAuthzWriteEscapeFor withdraws the
		// blanket cluster-owner escape for such a concept (D3), and this
		// branch would hand it straight back one layer down -- before the
		// owner comparison, before rankAdmitsRow, and for a declaration the
		// parser accepts and the formatter renders
		// (`owner="f", rankVisible, rankStrict, clusterOwner`).
		//
		// "Peer rows are read-only, owner-to-owner included" would then be
		// decorative for every concept declaring both, and latently so: no
		// concept declares rankStrict today, so the first one to adopt it
		// would silently not get the guarantee it asked for.
		//
		// READS are unaffected. A cluster owner reading across users is what
		// the composite exists for; only the WRITE defers to the rank rule.
		//
		// NOR INSIDE A CLIENT ACCOUNT, for a person the client boundary judges
		// (clusterOwnerArmAdmitsRow, client_boundary_cluster_owner.go): on a row
		// recorded under a client account the arm does not admit them, reads
		// and writes alike, and the owner, rank and account branches below
		// decide, as they decide for a client's own member at the role the
		// account gave. It is the expression the read's SQL carries in place
		// of the arm, so the two halves cannot disagree about a row; the write
		// guard holds its cluster-owner escape for the same rows.
		if decl.ClusterOwnerBypass && rowAuthzIsClusterOwner(ctx) &&
			!(write && decl.RankStrict && !rowAuthzActorIsUnranked(ctx)) &&
			contentEngine(ctx).clusterOwnerArmAdmitsRow(ctx, conceptName, id, payload) {
			return rowAuthzAdmit
		}
		if strings.TrimSpace(decl.Owner) == langparser.RowAuthzSelfOwnedField {
			// SELF-OWNED (memql#3029): the row IS the owner, so the
			// comparison is against the row's own identity.
			if sameRowAuthzOwner(id, caller) {
				return rowAuthzAdmit
			}
			return rowAuthzDeny
		}
		owner, ok := rowAuthzOwnerValue(payload, decl.Owner)
		if sameRowAuthzOwner(owner, caller) {
			return rowAuthzAdmit
		}
		// THE READ FLOOR on the owned tier (design record 2026-11-24), the
		// row-gate twin of the term orReadFloor ORs into SQL. Reads only: a
		// write never consults it, so the owner, the cluster-owner escape and
		// the account arm stay the only ways to change a row.
		if !write && readFloorAdmitsRow(ctx, decl) {
			return rowAuthzAdmit
		}
		// THE RANK BRANCH (epic memql#4832, D2), checked after the owner
		// comparison and never before it: "your own row" must not depend
		// on this caller being resolvable in the principal table.
		//
		// It is the row-gate twin of the term lowerRankScope pushes into
		// SQL, reading the same per-request resolution, so a row the
		// filter admitted is not then dropped here (or the reverse) --
		// which for a paginated read would be indistinguishable from
		// exhaustion.
		if rankAdmitsRow(ctx, decl, owner, ok, write) {
			return rowAuthzAdmit
		}
		// THE ACCOUNT BRANCH (epic memql#5165, D3), checked last and, like
		// the rank branch, never before the owner comparison.
		//
		// It reads the ROW's account field rather than its owner, so it is
		// the one branch here that can admit a row owned by somebody the
		// caller has never heard of -- which is the point: a client's people
		// reach the client's work.
		//
		// The SAME call for reads and writes (D4). The rank branch takes
		// `write` because its two rules genuinely differ; this one does not,
		// because a member who may read a tied row may write it when their
		// role holds the verb -- and the verb is decided upstream, never
		// here.
		// The shared calendar's arm shares with the whole account, a peer
		// Developer's events included (calendarAccountArmDecl).
		if accountAdmitsRow(ctx, calendarAccountArmDecl(conceptName, decl), payload) {
			return rowAuthzAdmit
		}
		if !ok {
			// The declared owner field is absent from the row. Deny: a row
			// that cannot say who owns it is not a row this caller can be
			// shown to own.
			return rowAuthzDeny
		}
		return rowAuthzDeny

	default:
		// An unknown tier is a broken declaration, not a permission.
		return rowAuthzDeny
	}
}

// sameRowAuthzOwner reports whether two id spellings name the same
// owner. THE single answer to "is this row this caller's", shared by
// every in-Go row-authz comparison: the read path's row gate, the
// traversal gate, and -- through rowAuthzAdmits -- #3174's write guard.
//
// WHY IT CANNOT BE `==` (memql#3172, caught by the DB lane). An owner
// field is an outgoing `@relationship`, so executeWrite's
// canonicalizeRelationshipFields rewrites it to canonical
// `{concept}:{shortId}` form before the row is stored: a note created by
// caller `u1` stores `ownerUserId: "v1:identity:user:u1"`. The caller
// identity on the other side of the comparison is the BARE `u1`, which
// is what the actor envelope carries and what
// docs/public/concepts/identifiers.md says every client speaks. A raw
// `==` between those two is false for every row, so the gate denied the
// owner their own rows -- 13 concepts reading back empty for everyone.
// Local suites missed it because they seeded both sides with the same
// spelling; only a real insert applies the canonicalize step.
//
// The normalization is BareShortId, the repo's one outbound id
// primitive (#2441): it strips a canonical prefix and is a no-op on a
// value that has none, so a bare/bare, canonical/canonical, or mixed
// pair all collapse onto the same answer. Applied once per side, never
// to its own output (BareShortId is deliberately not idempotent,
// memql#2981).
//
// It does not use canonicalizeRelationshipFieldValue -- the engine-side
// canonicalizer the FILTER path uses -- because that needs the engine's
// concept registry and a target concept, and these callers are handed a
// row rather than a query. Comparing bare tails needs neither and gives
// the same answer: the SQL path canonicalizes the RHS so the column and
// the value match in the database; the Go path strips both to the id
// underneath. Stated here so the split is a decision rather than a
// coincidence.
func sameRowAuthzOwner(stored, caller string) bool {
	stored = strings.TrimSpace(stored)
	caller = strings.TrimSpace(caller)
	if stored == "" || caller == "" {
		// An empty owner never matches, and a caller with no identity is
		// refused upstream (finding 4). Neither is an ownership claim.
		return false
	}
	if stored == caller {
		return true
	}
	return BareShortId(stored) == BareShortId(caller)
}

// rowAuthzOwnerValue pulls the declared owner field off a stored
// payload. Only a TOP-LEVEL property counts, matching the analyzer's
// topLevelPayloadField: a nested key that happens to share the name is
// a different field.
func rowAuthzOwnerValue(payload []byte, ownerField string) (string, bool) {
	if len(payload) == 0 {
		return "", false
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return "", false
	}
	raw, ok := decoded[strings.TrimSpace(ownerField)]
	if !ok {
		return "", false
	}
	s, isString := raw.(string)
	if !isString {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// THE RULE FOR ROWS WITH NO ACCOUNT (client approval design, step 3;
// unplaced_rows.go) is asked in the three wrappers below, after the tier, and
// not in rowAuthzAdmitsMode beside the client boundary. They are where a row
// the SQL did not cut is decided: the post-filter of every read and the whole
// gate of a raw one (filterRowAuthzSet), graph expansion, a top-level
// builtin's rows and AdmitSourceRow, which integrations ask of rows they read
// directly. And they hold the whole node, while rowAuthzAdmitsMode is handed
// a concept, an id and a payload: the rule judges a row by the time of its
// version (node.CreatedAt), the column the read's SQL compares. Two callers
// of rowAuthzAdmitsMode must not apply it. The subscription gate's events are
// versions written now, after every finished pass began, which the rule would
// admit anyway (unplaced_rows.go, SUBSCRIPTIONS). And the write guard returns
// before its tier for internal origin and the cluster owner, escapes that must
// not lift this rule for a person: a write's half of the rule is asked of the
// stored row on its own, apart from the guard (unplacedWriteAllowed,
// unplaced_rows_write.go). unplacedRowAllowed evaluates the request's one
// lowered rule for the reader and kind, the tree the read's SQL compiled
// unless the read folded it to true (unplacedImpliedByTheRead), so the two
// halves cannot disagree about a row.

// admitRowAuthzNode applies the row gate to a fetched row on a FILTERED
// read.
//
// `granted` is admitted here and denied on the traversal path, and the
// asymmetry is the point: on this path a filter ran, and for a bound
// construct that filter now carries the tier's spec as a top-level
// conjunct, so the join has already been performed. On the traversal
// path nothing ran, so there is nothing to defer to.
func admitRowAuthzNode(ctx context.Context, node memorynodes.MemoryNode) bool {
	return rowAuthzAdmits(ctx, node.Concept, node.ID, node.Payload) != rowAuthzDeny && unplacedRowAllowed(ctx, node)
}

// admitRowAuthzTraversal applies the row gate to a row reached by graph
// expansion, where there is no filter to have narrowed anything.
// Undecidable fails closed here for that reason.
func admitRowAuthzTraversal(ctx context.Context, node memorynodes.MemoryNode) bool {
	return rowAuthzAdmits(ctx, node.Concept, node.ID, node.Payload) == rowAuthzAdmit && unplacedRowAllowed(ctx, node)
}

// admitRowAuthzBuiltinResult applies the row gate to a row handed back by
// a TOP-LEVEL builtin call (memql#3982).
//
// THE SEAM. A Logic whose whole body is `return <builtin>({...})` resolves
// to a bare *BuiltinFunctionExpression at plan.Root, and executeWith
// dispatches that straight to evaluateBuiltinFunctionExpression and returns.
// That short-circuit stepped around BOTH mechanisms this file implements:
//
//   - FILTER INJECTION never engaged, and arguably could not have.
//     enforceRowAuthzOnPlan resolves the tier from plan.BoundConcept, and a
//     builtin call binds no concept -- there is nothing for the predicate to
//     bind to, and no filter to AND it into.
//   - ROW ADMISSION never engaged either, and that is the actual defect.
//     filterRowAuthzSet is applied inside evaluateExpressionSet, which this
//     branch returns BEFORE reaching. The NESTED spelling of the same call
//     (executor.go's `case *BuiltinFunctionExpression`, reached through
//     evaluateExpressionSetWithContext) is covered, because its rows come
//     back up through evaluateExpressionSet's gate. So one builtin call was
//     gated and the identical call one syntactic level up was not.
//
// Rows produced this way are not always synthetic. Most builtins return a
// result envelope under a made-up concept (`memql:validate`,
// `integration:email:send`), which declares no tier and is unaffected. But
// an integration capability is a builtin too, and several of them run SQL
// against the node store and hand back the rows they read, carrying the
// row's REAL concept and REAL payload -- `integration.embedding.findSimilar`
// scans the concept out of the query, `integration.harnessRecall.recall`
// takes it from caller args. Those are graph rows of a declared concept
// reaching a caller having passed no per-row authorization at all.
//
// UNDECIDABLE FAILS CLOSED, matching admitRowAuthzTraversal rather than
// admitRowAuthzNode, and the reason is the same one that splits those two.
// admitRowAuthzNode admits the `granted` tier because on the filtered path
// a filter ran and, for a bound construct, that filter now carries the
// tier's spec as a top-level conjunct -- the join has already happened.
// Here nothing ran: no filter, no injection, no join. There is nothing to
// defer to, so a tier whose predicate is a relationship spec cannot be
// satisfied on the strength of a row in isolation and must not be.
//
// A ROW WITH AN EMPTY CONCEPT IS ADMITTED, and that is a decision rather
// than an oversight. rowAuthzDeclFor("") answers nil, so such a row lands
// in rowAuthzAdmits' UNDECLARED branch -- which this file already argues at
// length is "not safe and not unchanged -- unmeasured", and admits. Denying
// it HERE would give the same row two different answers depending on which
// seam it left through, with nothing to say which is right; the traversal
// gate, whose semantics this one copies, admits it too. It also costs
// nothing against the hole being closed: a row with no concept is by
// definition not a row of a concept that declared a tier. If concept-less
// rows should be denied, that is a change to rowAuthzAdmits' undeclared
// branch and applies to every seam at once -- not a local override here.
func admitRowAuthzBuiltinResult(ctx context.Context, node memorynodes.MemoryNode) bool {
	return rowAuthzAdmits(ctx, node.Concept, node.ID, node.Payload) == rowAuthzAdmit && unplacedRowAllowed(ctx, node)
}

// filterRowAuthzBuiltinNodes drops every row of a top-level builtin's
// result the caller may not see.
//
// It filters the SLICE, before nodesToMap, rather than the map afterwards.
// The two are equivalent today -- nodesToMap only dedups by id and drops
// blank ids -- but gating the handler's OWN output means the gate cannot be
// routed around by a later change to how that output is keyed. Returns the
// slice unchanged when nothing was denied, so the common case (no declared
// concept in the result, which is every synthetic result envelope)
// allocates nothing.
func filterRowAuthzBuiltinNodes(ctx context.Context, nodes []memorynodes.MemoryNode) []memorynodes.MemoryNode {
	if len(nodes) == 0 {
		return nodes
	}
	denied := 0
	for _, node := range nodes {
		if !admitRowAuthzBuiltinResult(ctx, node) {
			denied++
		}
	}
	if denied == 0 {
		return nodes
	}
	admitted := make([]memorynodes.MemoryNode, 0, len(nodes)-denied)
	for _, node := range nodes {
		if admitRowAuthzBuiltinResult(ctx, node) {
			admitted = append(admitted, node)
		}
	}
	return admitted
}

// filterRowAuthzSet drops every row of the fetched set the caller may
// not see. Returns the set unchanged when nothing was denied, so the
// common case (no declared concept in the result) allocates nothing.
func filterRowAuthzSet(ctx context.Context, set map[string]memorynodes.MemoryNode) map[string]memorynodes.MemoryNode {
	if len(set) == 0 {
		return set
	}
	var denied []string
	for key, node := range set {
		if !admitRowAuthzNode(ctx, node) {
			denied = append(denied, key)
		}
	}
	if len(denied) == 0 {
		return set
	}
	for _, key := range denied {
		delete(set, key)
	}
	return set
}
