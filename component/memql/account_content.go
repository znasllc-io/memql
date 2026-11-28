package memql

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// Account administration is independent of an account's data. Its roster,
// invitation and role records keep their own guarded management paths.
func accountContentConcept(concept string) bool {
	switch concept {
	case conceptAccountsAccount, "v1:rbac:role":
		return false
	}
	decl := rowAuthzDeclFor(concept)
	return belongsToDeclFor(concept).AccountScoped() && (decl == nil || decl.Tier != langparser.RowAuthzPublic)
}

func contentEngine(ctx context.Context) *MemQLEngine {
	if memo, ok := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo); ok {
		return memo.engine
	}
	return nil
}

// A terminal badge changes the credential's effective role, while a client's
// consent is specific to the actual person. Cache that identity classification
// for this request; it is never used to grant a badge its holder's role.
func (e *MemQLEngine) contentIdentityRole(ctx context.Context, user string) (auth.Role, bool) {
	type identityKey string
	type identityRole struct {
		role  auth.Role
		found bool
	}
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	key := identityKey(BareShortId(user))
	if memo != nil {
		if cached, ok := memo.access.Load(key); ok {
			r := cached.(identityRole)
			return r.role, r.found
		}
	}
	role, found := e.organizationUserRole(ctx, user)
	if memo != nil {
		memo.access.Store(key, identityRole{role, found})
	}
	return role, found
}

// Borrowed authority remains the actual person's. Synthetic node/service
// actors retain their existing scoped paths and never supply human consent.
func (e *MemQLEngine) humanContentOperator(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	if !actorIsAPerson(ac) {
		return false
	}
	if ac.Unranked || ac.RoleStandIn || auth.BadgeCredential(ctx) {
		role, found := e.contentIdentityRole(ctx, ac.UserId)
		// A failed lookup cannot turn a borrowed or badge-bound owner into an ordinary
		// requester and disable the privacy boundary.
		return !found || auth.IsClusterOperator(role)
	}
	return auth.IsClusterOperator(ac.Role)
}

// MayAccessAccountContent answers the membership boundary only. Callers must
// also check the app, operation, and the resource's own sharing policy.
func (e *MemQLEngine) MayAccessAccountContent(ctx context.Context, account string) bool {
	account = BareShortId(strings.TrimSpace(account))
	ac, _ := auth.AccessFromContext(ctx)
	if account == "" || ac == nil {
		return false
	}
	if ac.Synthetic {
		return true
	}
	if auth.BadgeCredential(ctx) {
		if limit := auth.RoleAccountScope(ac.Role); limit != "" && BareShortId(limit) != account {
			return false
		}
	}
	if e.humanContentOperator(ctx) {
		if account == "self" {
			return true
		}
		state, err := e.accountAccessFor(ctx, account)
		return err == nil && state.clientApprovedStaffRole(ac.UserId) != ""
	}
	if e == nil {
		return false
	}
	scope := e.accountScopeFor(ctx)
	return scope != nil && scope.admits(account)
}

func contentApp(concept string) string {
	switch {
	case strings.HasPrefix(concept, "v1:library:"):
		return "app:files"
	case strings.HasPrefix(concept, "v1:calendar:"):
		return "app:calendar"
	case strings.HasPrefix(concept, "v1:pipelines:"):
		return "app:pipelines"
	default:
		return organizationApp(concept)
	}
}

func contentOwnerMatch(owner, user string) ExpressionNode {
	if owner == "" || user == "" {
		return &constantBoolExpression{value: false}
	}
	ids := []string{BareShortId(user), conceptIdentityUser + ":" + BareShortId(user)}
	return &accountScopeMatch{field: owner, accounts: ids, rowID: owner == langparser.RowAuthzSelfOwnedField}
}

func contentAccountMatch(field, account string) ExpressionNode {
	return &accountScopeMatch{field: field, accounts: []string{account, conceptAccountsAccount + ":" + account}}
}

// The SQL predicate and the in-process row gate use the same reduced expression.
// Old personal rows with no trustworthy account are readable by their author.
// An explicitly shared cluster row with no author retains its declared tier.
func (e *MemQLEngine) contentPredicate(ctx context.Context, concept, verb string) ExpressionNode {
	ac, _ := auth.AccessFromContext(ctx)
	if concept == accountCalendarConcept && actorIsAPerson(ac) {
		// Publishing to this calendar shares an event with everyone who has
		// current Calendar access. Authorship confers no residual access.
		if e == nil {
			return &constantBoolExpression{value: false}
		}
		var ids []string
		for _, account := range e.membershipsFor(ctx, ac.UserId).accountIds {
			account = BareShortId(account)
			if e.calendarPermits(ctx, account, verb) {
				ids = append(ids, account, conceptAccountsAccount+":"+account)
			}
		}
		sort.Strings(ids)
		return &accountScopeMatch{field: "accountId", accounts: ids}
	}
	if !e.humanContentOperator(ctx) {
		return &constantBoolExpression{value: true}
	}
	decl := rowAuthzDeclFor(concept)
	owner, sharing := "", ""
	if decl != nil {
		owner, sharing = decl.Owner, decl.Account
	}
	own := contentOwnerMatch(owner, ac.UserId)
	allowed := primaryContentPredicate(concept, decl, owner, sharing, own)
	untied := &accountScopeMatch{field: "accountId", allowUntied: true}
	if e == nil || e.database() == nil {
		return allowed
	}
	for _, account := range e.membershipsFor(ctx, ac.UserId).accountIds {
		account = BareShortId(account)
		if account == "self" || account == "" {
			continue
		}
		state, err := e.accountAccessFor(ctx, account)
		if err != nil {
			continue
		}
		role := state.clientApprovedStaffRole(ac.UserId)
		if role == "" || !e.OrganizationCapable(ctx, account, verb, auth.ResourceData) || !e.OrganizationCapable(ctx, account, auth.VerbRead, contentApp(concept)) {
			continue
		}
		var local ExpressionNode = own
		if sharing != "" {
			shared := contentAccountMatch(sharing, account)
			// The primary identity's cluster rank plays no part in a client's
			// developer/owner peer decision.
			if role == auth.AccountDeveloper && owner != "" {
				var peers []any
				for uid := range state.users {
					target := state.role(uid)
					if uid != BareShortId(ac.UserId) && (target == auth.AccountOwner || target == auth.AccountDeveloper) {
						peers = append(peers, uid, conceptIdentityUser+":"+uid)
					}
				}
				if len(peers) > 0 {
					sortAnyStrings(peers)
					barred := &ComparisonExpression{Field: FieldReference{Raw: "payload." + owner, Parts: []string{"payload", owner}}, Operator: OpIn, Value: peers}
					shared = &LogicalExpression{Op: LogicalAnd, Left: shared, Right: &NotExpression{Target: barred}}
				}
			}
			local = &LogicalExpression{Op: LogicalOr, Left: own, Right: shared}
		} else if decl == nil || decl.Tier == langparser.RowAuthzGranted || decl.Tier == langparser.RowAuthzClusterOwner {
			// A granted tier still runs its declared relationship predicate.
			local = &constantBoolExpression{value: true}
		}
		scope := contentAccountMatch("accountId", account)
		if sharing != "" && sharing != "accountId" {
			// Older rows can predate account stamping. Their explicit sharing
			// field is still authoritative in the absence of a conflicting owner.
			sharedLegacy := &LogicalExpression{Op: LogicalAnd, Left: untied, Right: contentAccountMatch(sharing, account)}
			scope = &LogicalExpression{Op: LogicalOr, Left: scope, Right: sharedLegacy}
		}
		scoped := &LogicalExpression{Op: LogicalAnd, Left: scope, Right: local}
		allowed = &LogicalExpression{Op: LogicalOr, Left: allowed, Right: scoped}
	}
	return allowed
}

// primaryContentPredicate is the same primary-account boundary for normal
// reads and a version in a whole-account snapshot.
func primaryContentPredicate(concept string, decl *langparser.RowAuthzDecl, owner, sharing string, own ExpressionNode) ExpressionNode {
	// A private file/note/calendar row may have been attributed to self
	// from a multi-account person's default. That stamp is not a grant.
	// A stated organization (e.g. a site) is an actual visibility boundary.
	binding := belongsToDeclFor(concept)
	var allowed ExpressionNode = &constantBoolExpression{value: false}
	if (binding.Stated && (owner == "" || sharing == "accountId")) || (decl != nil && decl.Tier == langparser.RowAuthzClusterOwner) {
		allowed = contentAccountMatch("accountId", "self")
	}
	if sharing != "" && sharing != "accountId" {
		allowed = &LogicalExpression{Op: LogicalAnd, Left: contentAccountMatch("accountId", "self"), Right: contentAccountMatch(sharing, "self")}
	}
	untied := &accountScopeMatch{field: "accountId", allowUntied: true}
	// Keep deliberately cluster-provided unowned rows, e.g. the primary OS site.
	if binding.Shared {
		var clusterProvided ExpressionNode = untied
		if owner != "" {
			clusterProvided = &LogicalExpression{Op: LogicalAnd, Left: untied, Right: &accountScopeMatch{field: owner, allowUntied: true}}
		}
		allowed = &LogicalExpression{Op: LogicalOr, Left: allowed, Right: clusterProvided}
	}
	if owner != "" {
		// Revoking membership removes even creator access to account-owned
		// resources. A personal row is still its author's personal row.
		var author ExpressionNode = own
		if organizationOwnedConcept(concept) || sharing != "" {
			author = &LogicalExpression{Op: LogicalAnd, Left: untied, Right: own}
		}
		allowed = &LogicalExpression{Op: LogicalOr, Left: allowed, Right: author}
	}
	return allowed
}

func (e *MemQLEngine) scopedContentPredicate(ctx context.Context, concept, verb string) ExpressionNode {
	ac, _ := auth.AccessFromContext(ctx)
	if ac != nil {
		if memo, ok := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo); ok {
			key := struct {
				Actor         *auth.AccessContext
				Verb, Concept string
			}{ac, verb, concept}
			if expr, ok := memo.access.Load(key); ok {
				return expr.(ExpressionNode)
			}
			predicate := e.contentPredicate(ctx, concept, verb)
			memo.access.Store(key, predicate)
			return predicate
		}
	}
	return e.contentPredicate(ctx, concept, verb)
}

func contentRowAllowed(ctx context.Context, concept, id string, payload []byte, verb string) bool {
	if !accountContentConcept(concept) {
		return true
	}
	expr := contentEngine(ctx).scopedContentPredicate(ctx, concept, verb)
	if constant, ok := expr.(*constantBoolExpression); ok {
		return constant.value
	}
	ok, err := nodeMatchesExpression(memorynodes.MemoryNode{ID: id, Payload: json.RawMessage(payload)}, expr, map[string]map[string]any{})
	return err == nil && ok
}

func (e *MemQLEngine) approvedOperatorAccounts(ctx context.Context) []string {
	ac, _ := auth.AccessFromContext(ctx)
	accounts := []string{"self"}
	for _, candidate := range e.membershipsFor(ctx, ac.UserId).accountIds {
		account := BareShortId(candidate)
		if account != "" && account != "self" && e.MayAccessAccountContent(ctx, account) {
			accounts = append(accounts, account)
		}
	}
	sort.Strings(accounts)
	return accounts
}

// A caller cannot use a raw insert or a named mutation to place a new item
// in a client account, or move a stored record there by changing attribution.
func (e *MemQLEngine) validateContentPlacement(ctx context.Context, concept string, row, prior map[string]any) error {
	if !accountContentConcept(concept) || !e.humanContentOperator(ctx) {
		return nil
	}
	account := bareAccount(row["accountId"])
	if account == "" || account == "self" {
		return nil
	}
	verb := auth.VerbUpdate
	if prior == nil {
		verb = auth.VerbCreate
	}
	if d := rowAuthzDeclFor(concept); d != nil && d.Tier == langparser.RowAuthzOwned && d.Account == "" && d.Owner != langparser.RowAuthzSelfOwnedField {
		ac, _ := auth.AccessFromContext(ctx)
		if !sameRowAuthzOwner(stringFromAny(row[d.Owner]), ac.UserId) {
			return ErrOrganizationRowForbidden
		}
		if prior != nil && bareAccount(prior["accountId"]) == account && sameRowAuthzOwner(stringFromAny(prior[d.Owner]), ac.UserId) {
			return nil
		}
	}
	if !e.OrganizationCapable(ctx, account, verb, auth.ResourceData) || !e.OrganizationCapable(ctx, account, auth.VerbRead, contentApp(concept)) {
		return ErrOrganizationRowForbidden
	}
	return nil
}
