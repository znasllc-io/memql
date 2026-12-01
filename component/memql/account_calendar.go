package memql

// THE SHARED ACCOUNT CALENDAR (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// "Decisions made while building"). Built first on the held branch
// hold/client-approval-boundary and ported here, adapted to the client boundary
// as it is built (client_boundary.go).
//
// A client account has one shared calendar: the rows of
// v1:calendar:accountCalendarEvent that record it. An event published there is
// seen by everybody who currently has Calendar access in that account, and by
// no other person. Authorship confers no residual access: the person who
// published an event and then lost their place, or Calendar, in the account
// reads nothing of it. The primary account has no shared calendar; a person's
// own agenda is v1:calendar:calendarEvent, which this file does not touch.
//
// THE RULE IS calendarPermits, asked per account and verb, and it is the one
// answer every half below shares: the read predicate, the row gate, the cache
// key, the write validation, the choices the OS offers and the trigger gate of
// authored automations.
//
// WHO IT BINDS (calendarRuleBinds): every person who acts for a person, a
// client's own member as much as primary staff. It is not the client boundary,
// which judges primary staff alone; it is the calendar's own sharing rule,
// ANDed with the tier as the boundary's predicate is. The cluster acting for
// itself, the operator credential, the server's own system: actors and the
// local development shim are not bound by it: they read the calendar as the
// tier and the organization rules let them read any account's rows, as they
// read every other kind, and they write none of it (validateAccountCalendarEvent:
// an event's author is the person who published it in the account).
//
// WHY IT IS NOT A CLIENT BOUNDARY KIND. accountContentConcept leaves everything
// under v1:calendar: out of the boundary, and this kind stays out. The
// boundary's predicate answers the constant true for everybody it does not
// judge, and its cache term and stream memos are built for primary staff only,
// so a rule that binds a client's own member could not ride on it without
// changing what the boundary means for everybody. So the calendar has a node of
// its own (AccountScopeExpression.CalendarConcept), lowered by the same walk
// (accountScopeComparison) and carried beside the boundary's in the same
// places, and the boundary's membership test is one of the rule's own
// conditions (MayAccessAccountContent), so a primary person reaches a client's
// calendar only in an account that placed them.
//
// WHERE A READ IS CUT. Every bound read of the kind carries the node
// (enforceRowAuthzOnPlan), which lowers to "the row's accountId is one of the
// accounts where calendarPermits(read) holds" for a person the rule binds, and
// to the constant true for anyone else (calendarReadPredicate). The SQL filter
// compiles it, so a page is cut before its window; the row gate evaluates the
// same expression (calendarRowAllowed, asked in rowAuthzAdmitsMode), so an
// unbound read, graph expansion, a builtin's rows and a stream's live events
// are cut the same way. A live event of the kind is judged on a memo of its
// own (AdmitSubscriptionRow gives every organization-owned kind a fresh memo
// per event), so Calendar taken away on another replica stops reaching an open
// stream at its next event.
//
// THE CACHE. A read's key carries a digest of the accounts the reader may read
// (calendarFingerprint, planCacheSignature), from the same memoised list the
// predicate was lowered from (calendarReadAccounts): a bound read's because it
// carries the node, and an unbound read's because the row gate applies the rule
// to every event it returns. So a place or Calendar given or taken away moves
// both keys without anything to invalidate. The organization fingerprint, which
// asks app:calendar of every account in the reader's scope, does not stand in
// for the term: it does not move when a person already in an account's scope
// is given a place there (TestAnUnboundReadOfTheSharedCalendarMissesOnceAPlaceIsGiven).
//
// THE ACCOUNT ARM SHARES WITH THE WHOLE ACCOUNT. The tier's account arm
// withholds a developer peer's rows (privateAccountPredicate, accountAdmitsRow).
// Publishing to the account's calendar is an explicit share with its Calendar
// users, so that privacy is taken off this kind's arm, in SQL and in the row
// gate alike (calendarSharedAccountArm, calendarAccountArmDecl).
//
// WRITES. An event's account and author are fixed when it is published, for
// every writer, a raw insert onto an existing id included; creating needs
// create, an edit update, and setting deleted needs delete, each in the event's
// account; source is always native (validateAccountCalendarEvent, asked by
// executeWrite on the final row). The kind is organization-owned
// (organizationOwnedConcept), so validateOrganizationOwnership also holds the
// account to an active one the writer is in, and organizationRestore puts the
// stored author back on every edit, which is what keeps an edit naming another
// author from moving the event. A transfer of a leaver's rows leaves the kind
// where it is (integrations/identity, stampedAtBirth).
//
// Steps 3 and 4 of the design do not touch the kind: it is `stated`, so the
// assignment job and the rule for rows with no account leave it alone
// (unplacedRuleConcept), and it is a record of what a person published, not a
// built kind the one-time pass places people for (recordKinds).
//
// Regression tests: account_calendar_db_test.go, and
// clients/os/test/calendar/app.test.tsx for the OS.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// accountCalendarConcept is the shared calendar's one kind.
const accountCalendarConcept = "v1:calendar:accountCalendarEvent"

// calendarApp is the app resource that opens Calendar in an account.
const calendarApp = "app:calendar"

// calendarRuleBinds reports whether the shared calendar's rule binds the actor
// on ctx: a person who acts for a person. Steps 1 and 2 of the client
// boundary's judged test (humanContentOperator), with no role asked: no actor,
// a blank id, the cluster acting (Synthetic), the anonymous actor and a
// connector are no person (actorIsAPerson); an id under system: or cluster:,
// the operator credential's among them, acts for no person
// (auth.ActsForNoPerson); and the local development shim and the operator
// credential's stamped owner are owners the server made
// (auth.ServerMadeClusterOwner). None of them holds a place in an account, so
// the rule would give them nothing, and the design keeps the cluster's own
// actors and the operator credential outside the rules that bind people: they
// read the calendar as the tier gives them every account's rows.
func calendarRuleBinds(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	if !actorIsAPerson(ac) {
		return false
	}
	return !auth.ActsForNoPerson(ctx, ac.UserId) && !auth.ServerMadeClusterOwner(ctx, ac.UserId)
}

// calendarPermits is THE RULE: may the person on ctx use verb on the shared
// calendar of account. All of these must hold:
//
//   - the rule binds the actor (calendarRuleBinds);
//   - the account is a client account: the primary account has no shared
//     calendar;
//   - the person holds a role in the account (accountAccessState.role, which
//     on a client account is inAccount: its owner, or a membership of its own
//     group that places them);
//   - the client boundary admits them to the account (MayAccessAccountContent:
//     a primary person's allowed set, anybody else's account scope);
//   - Calendar is open to them there (read app:calendar) and the account's
//     data allows the read; and for any other verb, the data allows that verb.
//
// THE APP IS ASKED FOR READ, THE VERB OF THE DATA. The held branch asked
// app:calendar for the verb itself. Here an app resource is opened by read and
// no role holds create, update or delete on one, and inside a client account
// the ROLE alone binds primary staff (accountHierarchyDecision, Task B4): their
// app answer is their cluster role's. Asked for the write verb, the rule would
// let no primary person placed in a client account write its calendar, and a
// client's member whose apps the account never listed one by one only read it,
// while each of them writes the account's sites and campaigns. So, as for every
// organization-owned kind (validateOrganizationOwnership), the app says whether
// Calendar is theirs in that account and the data verb, which the role the
// account gave them decides, says what they may do with it: a Viewer reads and
// changes nothing.
func (e *MemQLEngine) calendarPermits(ctx context.Context, account, verb string) bool {
	if e == nil || !calendarRuleBinds(ctx) {
		return false
	}
	bare, err := BareAccountID(account)
	if err != nil || bare == primaryAccountBareId() {
		return false
	}
	ac, _ := auth.AccessFromContext(ctx)
	state, err := e.accountAccessFor(ctx, bare)
	if err != nil || state.role(ac.UserId) == "" {
		return false
	}
	if !e.MayAccessAccountContent(ctx, bare) {
		return false
	}
	if !e.OrganizationCapable(ctx, bare, auth.VerbRead, calendarApp) || !e.OrganizationCapable(ctx, bare, auth.VerbRead, auth.ResourceData) {
		return false
	}
	return verb == auth.VerbRead || e.OrganizationCapable(ctx, bare, verb, auth.ResourceData)
}

// calendarAccounts is every client account where calendarPermits(verb) holds
// for the person on ctx, as sorted bare ids.
//
// The candidates are the client accounts the person is in (clientAccountRoles:
// an account's owner reference and the memberships that place them, active
// accounts only), which is exactly where the rule's role condition can hold.
// An archived account places nobody and so offers no calendar.
func (e *MemQLEngine) calendarAccounts(ctx context.Context, verb string) []string {
	if e == nil || !calendarRuleBinds(ctx) {
		return nil
	}
	ac, _ := auth.AccessFromContext(ctx)
	candidates := make([]string, 0, 4)
	for account := range e.clientAccountRoles(ctx, ac.UserId) {
		candidates = append(candidates, account)
	}
	sort.Strings(candidates)
	out := make([]string, 0, len(candidates))
	for _, account := range candidates {
		if e.calendarPermits(ctx, account, verb) {
			out = append(out, account)
		}
	}
	return out
}

// calendarReadKey is one actor's list of readable calendars on the request
// memo, under one unattended mark: the mark can widen a primary person's
// allowed set (MayAccessAccountContent) and a marked and an unmarked context
// can carry one AccessContext. A type of its own, so it collides with no other
// entry of memo.access.
type calendarReadKey struct {
	actor      *auth.AccessContext
	unattended string
}

type calendarReadEntry struct {
	once     sync.Once
	accounts []string
}

// calendarReadAccounts is calendarAccounts(read), memoised for the request per
// actor and mark, and computed each time without a memo. It is the ONE list the
// read predicate is lowered from, the cache key names and the occurrences
// builtin checks a selected calendar against, so a request reads, keys and
// pages one answer even when a read it depends on would answer differently the
// next time.
func (e *MemQLEngine) calendarReadAccounts(ctx context.Context) []string {
	ac, _ := auth.AccessFromContext(ctx)
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if e == nil || ac == nil || memo == nil {
		return e.calendarAccounts(ctx, auth.VerbRead)
	}
	unattended, _ := auth.UnattendedAccountFromContext(ctx)
	entry := &calendarReadEntry{}
	cached, _ := memo.access.LoadOrStore(calendarReadKey{actor: ac, unattended: unattended}, entry)
	entry = cached.(*calendarReadEntry)
	entry.once.Do(func() { entry.accounts = e.calendarAccounts(ctx, auth.VerbRead) })
	return entry.accounts
}

// calendarReadPredicate is the shared calendar's read rule for the caller: the
// one expression the SQL filter compiles and the row gate evaluates.
//
// The constant true for an actor the rule does not bind, so nothing is cut and
// nothing is read for them. Otherwise "the row's accountId names one of the
// accounts calendarReadAccounts lists", in both spellings of each id (the
// account is stored canonical by validateOrganizationOwnership, and a direct
// insert may store it bare), or the constant false when they may read none:
// an empty list is no array for the SQL compiler to bind. A row that records no
// account matches nothing, because the rule shares an event only through the
// account it records.
//
// Safe on a nil engine: a person is then given nothing.
func (e *MemQLEngine) calendarReadPredicate(ctx context.Context) ExpressionNode {
	if !calendarRuleBinds(ctx) {
		return &constantBoolExpression{value: true}
	}
	accounts := e.calendarReadAccounts(ctx)
	if len(accounts) == 0 {
		return &constantBoolExpression{value: false}
	}
	set := map[string]struct{}{}
	for _, account := range accounts {
		addAccountSpellings(set, account)
	}
	// Sorted so the compiled parameter list, and every assertion over it, is
	// stable rather than following map order.
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return &accountScopeMatch{field: accountField, accounts: ids}
}

// calendarRowAllowed is the row gate's half of the shared calendar's read rule:
// does the predicate admit this one row. True for every other kind. A predicate
// that cannot be evaluated over the row (an unreadable payload) answers false.
func calendarRowAllowed(ctx context.Context, concept, id string, payload []byte) bool {
	if strings.TrimSpace(concept) != accountCalendarConcept {
		return true
	}
	expr := contentEngine(ctx).calendarReadPredicate(ctx)
	if constant, ok := expr.(*constantBoolExpression); ok {
		return constant.value
	}
	ok, err := nodeMatchesExpression(memorynodes.MemoryNode{ID: id, Payload: json.RawMessage(payload)}, expr, map[string]map[string]any{})
	return err == nil && ok
}

// calendarFingerprint identifies the read rule's answer for the result cache:
// "" for an actor the rule does not bind, whose keys therefore stay what they
// were, and otherwise a digest of the person and every account whose calendar
// they may read. Being given Calendar in an account, losing it, or being given
// or losing the place itself changes what they may read without changing who
// they are or writing the kind, so the next read must miss, bound or unbound:
// planCacheSignature puts the term on both.
func (e *MemQLEngine) calendarFingerprint(ctx context.Context) string {
	if !calendarRuleBinds(ctx) {
		return ""
	}
	ac, _ := auth.AccessFromContext(ctx)
	entries := map[string]struct{}{}
	for _, account := range e.calendarReadAccounts(ctx) {
		entries["calendar="+account] = struct{}{}
	}
	return fingerprintAccountSet(BareShortId(ac.UserId), entries)
}

// treeHasCalendarRule reports whether a tree carries the shared calendar's node
// (AccountScopeExpression.CalendarConcept), by the walk of
// treeHasClientBoundary. A tree that carries one must be lowered before it
// reaches the SQL compiler, as every symbolic account node must, and its read's
// cache key carries calendarFingerprint.
func treeHasCalendarRule(expr ExpressionNode) bool {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		return n.CalendarConcept != ""
	case *LogicalExpression:
		return treeHasCalendarRule(n.Left) || treeHasCalendarRule(n.Right)
	case *NotExpression:
		return treeHasCalendarRule(n.Target)
	default:
		return false
	}
}

// calendarSharedAccountArm is the SQL half of taking the developer-peer
// privacy off the shared calendar's account arm: expr, the kind's tier
// predicate, with every account grant node's OwnerField cleared, so
// privateAccountPredicate leaves the arm as it is. A new tree: the nodes it
// replaces are copied, never changed in place.
func calendarSharedAccountArm(expr ExpressionNode) ExpressionNode {
	switch n := expr.(type) {
	case *AccountScopeExpression:
		if n.OwnerField == "" {
			return n
		}
		shared := *n
		shared.OwnerField = ""
		return &shared
	case *LogicalExpression:
		left, right := calendarSharedAccountArm(n.Left), calendarSharedAccountArm(n.Right)
		if left == n.Left && right == n.Right {
			return n
		}
		copied := *n
		copied.Left, copied.Right = left, right
		return &copied
	case *NotExpression:
		target := calendarSharedAccountArm(n.Target)
		if target == n.Target {
			return n
		}
		return &NotExpression{Target: target}
	default:
		return expr
	}
}

// calendarAccountArmDecl is the row gate's half of the same: the declaration
// accountAdmitsRow is handed for concept. For the shared calendar it is a copy
// with no owner field, so the account arm admits a peer's event as the SQL arm
// does; every other kind gets its declaration as it is.
func calendarAccountArmDecl(concept string, decl *langparser.RowAuthzDecl) *langparser.RowAuthzDecl {
	if decl == nil || strings.TrimSpace(concept) != accountCalendarConcept {
		return decl
	}
	shared := *decl
	shared.Owner = ""
	return &shared
}

// validateAccountCalendarEvent holds every write of the kind to the rule, on the
// final row: after the read-merge, the organization rules, the before-write
// hooks and the account stamp, so it judges what will be stored. prior is the
// stored row, nil on a create.
//
//   - Only a person the rule binds writes the shared calendar: an event's
//     author is the person who published it in the account, which the cluster
//     acting, the operator credential and the server's own actors are not.
//   - The event names a client account and its source is native.
//   - An edit keeps the stored account and the stored author. Neither changes
//     for any writer, a raw insert onto an existing id included: the
//     organization rules put the stored author back on an edit first
//     (organizationRestore), and an account that differs is refused here.
//   - A new event's author is the person creating it.
//   - The verb is create for a new event, update for an edit, and delete when
//     the event is stored deleted, each asked in the event's account
//     (calendarPermits).
//
// Internal origin lifts none of it: it says trusted Go is writing, and the
// actor is still the person.
func (e *MemQLEngine) validateAccountCalendarEvent(ctx context.Context, prior, payload map[string]any) error {
	if !calendarRuleBinds(ctx) {
		return ErrOrganizationRowForbidden
	}
	ac, _ := auth.AccessFromContext(ctx)
	account, err := BareAccountID(stringArg(payload, accountField))
	if err != nil || account == primaryAccountBareId() || payload["source"] != "native" {
		return ErrOrganizationRowForbidden
	}
	verb := auth.VerbCreate
	if prior != nil {
		verb = auth.VerbUpdate
		if bareAccount(prior[accountField]) != account || !sameRowAuthzOwner(stringArg(prior, "ownerUserId"), stringArg(payload, "ownerUserId")) {
			return ErrOrganizationRowForbidden
		}
	} else if !sameRowAuthzOwner(stringArg(payload, "ownerUserId"), ac.UserId) {
		return ErrOrganizationRowForbidden
	}
	if deleted, _ := payload["deleted"].(bool); deleted {
		verb = auth.VerbDelete
	}
	if !e.calendarPermits(ctx, account, verb) {
		return ErrOrganizationRowForbidden
	}
	return nil
}

// calendarAccountChoices is the calendarAccountChoices builtin: the active
// client accounts whose shared calendar the signed-in person may open, sorted
// by name (then id), each with whether they may add, edit and remove events
// there. The OS offers exactly these beside Personal calendar.
//
// The list is calendarReadAccounts, the one the person's reads are cut by, so
// the OS never offers a calendar whose events the read would then refuse. An
// actor the rule does not bind may open no shared calendar and is answered an
// empty list; a call with no actor at all is refused.
func (e *MemQLEngine) calendarAccountChoices(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil || strings.TrimSpace(ac.UserId) == "" {
		return nil, errors.New("calendar requires sign-in")
	}
	type choice struct{ id, name string }
	var choices []choice
	for _, id := range e.calendarReadAccounts(ctx) {
		state, err := e.accountAccessFor(ctx, id)
		if err != nil {
			return nil, err
		}
		p := accountRowPayload(state.account)
		if p["status"] != "active" {
			continue
		}
		choices = append(choices, choice{id: id, name: stringArg(p, "name")})
	}
	sort.Slice(choices, func(i, j int) bool {
		a, b := strings.ToLower(choices[i].name), strings.ToLower(choices[j].name)
		if a == b {
			return choices[i].id < choices[j].id
		}
		return a < b
	})
	rows := make([]memorynodes.MemoryNode, 0, len(choices))
	for _, c := range choices {
		account := accountCanonicalPrefix + c.id
		row, err := singleVirtualRow("memql:calendarAccountChoice", account, map[string]any{
			"accountId": account, "name": c.name,
			"canWrite":  e.calendarPermits(ctx, account, auth.VerbCreate),
			"canUpdate": e.calendarPermits(ctx, account, auth.VerbUpdate),
			"canDelete": e.calendarPermits(ctx, account, auth.VerbDelete),
		})
		if err != nil {
			return nil, err
		}
		rows = append(rows, row[0])
	}
	return rows, nil
}

// calendarTriggerAllowed is the trigger gate of authored automations for the
// shared calendar (AuthoredTriggerAllowed asks it for this kind and nothing
// else): an automation runs as its author, and an event hands it the row's
// fields before that author's authority is asked anything, so an event of the
// kind is handed only to an automation whose author may read it.
//
// The author is borrowed (auth.ContextWithUserActor), as the run will be, and
// judged by the read rule on a memo of its own: the scheduler's context holds
// nobody's answers. An author the rule does not bind (the cluster's own actors)
// is handed the row as before. An automation with no owner runs as nobody and
// passes, as AuthoredTriggerAllowed lets it. A context that refused the borrow
// and kept its own actor (a role test's keeps the tester) cannot judge the
// author and answers false.
//
// Unlike the boundary's gate it keeps no per-owner window: the kind is written
// rarely, by people, so its events are few, and each is judged from rows read
// for it. A read that failed answers false, and the event is dropped for that
// automation; nothing retries an event, so it is said at Warn.
func (e *MemQLEngine) calendarTriggerAllowed(ctx context.Context, owner, rowID string, payload map[string]any) bool {
	if strings.TrimSpace(owner) == "" {
		return true
	}
	borrowed := auth.ContextWithUserActor(ctx, owner)
	if !calendarRuleBinds(borrowed) {
		return true
	}
	actor, _ := auth.AccessFromContext(borrowed)
	if e == nil || BareShortId(actor.UserId) != BareShortId(owner) {
		return false
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	judged, failures := auth.ContextWithReadFailures(context.WithValue(borrowed, accountScopeMemoKey{}, &accountScopeMemo{engine: e}))
	if calendarRowAllowed(judged, accountCalendarConcept, rowID, raw) {
		return true
	}
	if err := failures.Err(); err != nil && e.Component != nil && e.Logger != nil {
		e.Logger.Warn("authored automation not handed a shared calendar event: a read the calendar's rule needs failed, so the event is dropped for this automation and nothing retries it",
			"component", ComponentName, "owner", BareShortId(owner), "concept", accountCalendarConcept, "error", err)
	}
	return false
}
