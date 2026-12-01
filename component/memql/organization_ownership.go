package memql

// Organization ownership is a product policy, distinct from the DSL's additive
// account-sharing annotation. Multi-account labels on goals/files/knowledge do
// not become ownership merely because they mention an account.
import (
	"context"
	"errors"
	"fmt"
	"github.com/uptrace/bun"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// organizationOwnedConcept lists the kinds whose rows are an organization's:
// their account is held to an active one the writer works in on every write
// (validateOrganizationOwnership), their stored owner is put back on every
// edit (organizationRestore), and reads and live events judge the row's
// account (the organization node, rowAuthzAdmitsMode's member arm,
// AdmitSubscriptionRow). The shared account calendar is one: an event belongs
// to the account it was published to, and its author never changes
// (account_calendar.go).
func organizationOwnedConcept(concept string) bool {
	switch concept {
	case accountCalendarConcept, "v1:campaigns:journey", "v1:campaigns:journeyEnrollment", "v1:campaigns:testSettings", "v1:campaigns:newsletterBinding", "v1:campaigns:newsletterSignup", "v1:campaigns:campaignSeries", "v1:campaigns:audience", "v1:campaigns:recipient", "v1:campaigns:template", "v1:campaigns:emailLayout", "v1:campaigns:brandKit", "v1:campaigns:senderIdentity", "v1:campaigns:campaign", "v1:campaigns:delivery", "v1:campaigns:engagementEvent", "v1:campaigns:consentEvent", "v1:campaigns:emailRule", "v1:platform:site", "v1:platform:package", "v1:platform:packageDeployment", "v1:identity:group", "v1:identity:groupMembership":

		return true
	}
	return false
}

func organizationOperator(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	return ac != nil && (ac.Unranked && ac.IsClusterOwner() || auth.IsClusterOperator(ac.Role))
}

// accountsStaff is who views and manages EVERY organization's account row:
// developer rank and up among cluster operators (owner's direction,
// 2026-11-10). Before it, v1:accounts:account's rankVisible tier bound every
// operator, so an owner-created account was invisible to a developer: the
// Accounts list skipped it, Deployables showed its id for a name, and every
// as-the-caller account read (the email preview among them) answered
// "organization is not active or accessible".
//
// IsClusterOperator is the scoped-role fence: a role scoped to one client's
// organization never qualifies, whatever rank its author gave it. Unranked
// actors (maintenance, seeds, borrowed authority) are excluded so the server's
// own readers keep the tier they had. Admins stay bound by the tier on purpose:
// the direction named developers and owners. Both enforcement halves read this
// one predicate -- the RankExempt arm in SQL and the row gate in
// rowAuthzAdmitsMode -- so they cannot disagree about a row.
// Regressions: TestADeveloperReadsAndEditsAnOwnersAccount (db),
// TestAnAccountsReadCarriesTheTierForOperatorsOnly,
// TestAScopedRoleIsNeverAccountsStaffWhateverItsRank.
func accountsStaff(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	floor := auth.RoleRank(auth.RoleDeveloper)
	return ac != nil && !ac.Unranked && auth.IsClusterOperator(ac.Role) && floor > 0 && auth.RoleRank(ac.Role) >= floor
}

// organizationDefaultAccountFor is the default account of an organization-owned
// create whose payload names none: the account the person signed in to when the
// context carries one (auth.SessionAccountFromContext), else
// organizationDefaultAccount's rules.
//
// WHY THE SESSION COMES FIRST (account switching, design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 2 and
// 5). A person in several accounts used to be refused organization_required
// because nothing said which one they meant. Their session now does, and the
// person chose it. Only the DEFAULT changes: the account picked here goes
// through exactly the membership, app, data-verb and active-account checks a
// named account does (validateOrganizationOwnership, below), so a stale or
// foreign binding is refused there, never trusted here. A session bound to no
// account (empty Account) says nothing and falls through, so a person in no
// account meets the rules they met before. The binding answers only for the
// person it was made for, so borrowed authority never inherits it.
// TestAnOrganizationCreateDefaultsToTheSessionsAccount,
// TestAnOrganizationCreateWithNoSessionStillAsksForOne.
func organizationDefaultAccountFor(ctx context.Context, operator bool, scope *accountScope) (string, error) {
	if session, bound := auth.SessionAccountFromContext(ctx); bound && session.Account != "" {
		return BareShortId(session.Account), nil
	}
	return organizationDefaultAccount(operator, scope)
}

// Operators default to the cluster's own organization. Other defaults resolve
// from current shared memberships; multiple memberships require a choice.
// Callers holding a context use organizationDefaultAccountFor, which asks the
// session's account first.
func organizationDefaultAccount(operator bool, scope *accountScope) (string, error) {
	if operator {
		return BareShortId(selfAccountId), nil
	}
	choices := map[string]bool{}
	if scope != nil {
		for id := range scope.accounts {
			choices[BareShortId(id)] = true
		}
	}
	if len(choices) == 1 {
		for id := range choices {
			return id, nil
		}
	}
	return "", fmt.Errorf("organization_required: select one of your authorized organizations")
}

// staged-data: MUST-NOT-GATE -- account existence is an authorization fact, including staged rows; hiding it can misattribute work.
func (e *MemQLEngine) validateOrganizationOwnership(ctx context.Context, concept string, payload map[string]any, existed bool) error {
	if concept == conceptAccountsAccount || concept == conceptIdentityGroup || concept == conceptIdentityGroupMembership {
		ac, _ := auth.AccessFromContext(ctx)
		if organizationOperator(ctx) || (ac != nil && ac.Synthetic && auth.OriginFromContext(ctx).IsInternal()) {
			return nil
		}
		return fmt.Errorf("organization_forbidden: organization and membership changes require their governed management actions")
	}
	if !organizationOwnedConcept(concept) {
		return nil
	}
	// Server writers copy attribution from their authoritative parent. Legacy
	// maintenance writes must remain possible before old rows are attributed.
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		return fmt.Errorf("organization_forbidden: this write has no authenticated actor")
	}
	if ac.Synthetic {
		return nil
	}
	account, _ := payload["accountId"].(string)
	account = strings.TrimSpace(account)
	scope := e.accountScopeFor(ctx)
	// A person the client boundary judges (client approval design, step 1;
	// Task B3), whose account scope is their allowed set.
	judged := e.humanContentOperator(ctx)
	if account == "" {
		if existed {
			return fmt.Errorf("organization_required: attribute this existing record before changing it")
		}
		// A JUDGED PERSON WHOSE CONTEXT IS NOT AN OPERATOR'S is offered no
		// default. Two shapes reach here, and main answered them apart:
		//   - their borrowed authority (Unranked, a writer stand-in): main read
		//     their stored operator role and scoped it to every account, which
		//     names none to choose from, so the write met organization_required
		//     there too;
		//   - a writer actor the server built for them (no Unranked flag and no
		//     sign-in mark): main scoped it to their memberships, so with
		//     exactly one the row was filed there. Here it is refused
		//     organization_required. No caller builds such an actor and
		//     creates an organization row without naming its account, so the
		//     refusal stays (final fix wave FW-B item 6, the controller's ruling
		//     on review R3 F5): a future caller must name the account.
		// Offering a default from the boundary's allowed set instead would file
		// the row under the primary account whenever the set held nothing else
		// and refuse it whenever it held a client account too: one person's
		// writes decided by where they happen to be placed. Work run in a
		// person's name says which account it is for. An operator's own session
		// keeps defaulting to the primary account, as on main
		// (TestABorrowedPrimaryPersonsOrganizationRowWithNoAccountIsRefusedAsOnMain,
		// TestAServerBuiltWriterOfAPrimaryPersonInOneAccountIsOfferedNoDefault).
		if judged && !organizationOperator(ctx) {
			scope = nil
		}
		var err error
		account, err = organizationDefaultAccountFor(ctx, organizationOperator(ctx), scope)
		if err != nil {
			return err
		}
	}
	// THE CLIENT BOUNDARY ON THE ORGANIZATION-OWNED KINDS. An organization
	// operator used to pass here on their role, which is how primary staff
	// filed sites, packages and campaigns in, and moved them into, client
	// accounts that had not added them. A judged person, operator or not, must
	// now be in the account (MayAccessAccountContent: their allowed set, with
	// the account their work is marked for). An operator the boundary does not
	// judge (the cluster acting, the operator credential) passes as before, and
	// anybody else is asked their account scope as before. The call's origin is
	// not asked, here as before: internal origin does not make the actor
	// somebody else (TestAPrimaryPersonCannotCreateARowInAClientAccountTheyAreNotIn,
	// TestAPrimaryPersonCannotMoveARowIntoOne).
	if (!organizationOperator(ctx) || judged) && !e.MayAccessAccountContent(ctx, account) {
		return fmt.Errorf("organization_forbidden: you are not a member of the selected organization")
	}
	if !organizationOperator(ctx) && !e.organizationAppAllows(ctx, account, organizationApp(concept)) {
		return fmt.Errorf("organization_forbidden: this app is not available to you in this organization")
	}
	verb := auth.VerbCreate
	if existed {
		verb = auth.VerbUpdate
	}
	readable := e.OrganizationCapable(ctx, account, auth.VerbRead, auth.ResourceData)
	if !readable || !e.OrganizationCapable(ctx, account, verb, auth.ResourceData) {
		// A VIEWER IS TOLD SO. Since Task B4 a judged person's data verbs in a
		// client account are the role the account gave them, and a Viewer's is
		// read alone, so this verb refuses a Viewer's NEW row before the
		// placement rule (validateContentPlacement, after the stamp) is
		// reached, while the same Viewer's edit of a stored row is refused by
		// the write guard with ErrClientAccountViewer. One person, one reason,
		// one sentence. Only the wording changes, and only when the account
		// lets the person read and their place there does not change its data
		// (contentRoleWrites, the write rules' own test): a refusal a denied
		// read makes, the primary account, and everybody the boundary does not
		// judge keep this sentence
		// (TestAViewerOfAClientAccountCannotChangeAnyOfItsRows).
		if readable && judged && !e.contentRoleWrites(ctx, account) {
			return ErrClientAccountViewer
		}
		return fmt.Errorf("organization_forbidden: this organization does not permit the requested data change")
	}
	// An authorized spelling must still name an active account. A dangling
	// membership or a forged id must not create unattached organization work.
	db := e.database()
	if db == nil {
		return fmt.Errorf("organization_unavailable: account registry cannot be read")
	}
	var rows []memorynodes.MemoryNode
	err := db.NewSelect().Model(&rows).Where("concept = ?", conceptAccountsAccount).
		Where("id IN (?)", bun.In([]string{account, BareShortId(account), conceptAccountsAccount + ":" + BareShortId(account)})).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(ctx)
	if err != nil {
		return fmt.Errorf("organization_unavailable: %w", err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("organization_not_found: select an existing organization")
	}
	row := accountRowPayload(rows[0])
	if row == nil || row["status"] == "archived" || row["status"] == "deleted" {
		return fmt.Errorf("organization_inactive: select an active organization")
	}
	payload["accountId"] = conceptAccountsAccount + ":" + BareShortId(account)
	return e.validateOrganizationReferences(ctx, concept, payload, account)
}

// Related organization-owned records must agree even for an operator who may
// read both. Otherwise a campaign for Acme could mail another client's list.
func organizationReferences(concept string) map[string]string {
	switch concept {
	case conceptAccountsAccount:
		return map[string]string{"defaultSenderIdentityId": "v1:campaigns:senderIdentity"}
	case "v1:campaigns:campaign", "v1:campaigns:emailRule":
		return map[string]string{"audienceId": "v1:campaigns:audience", "templateId": "v1:campaigns:template", "senderIdentityId": "v1:campaigns:senderIdentity"}
	case "v1:campaigns:testSettings":
		return map[string]string{"audienceId": "v1:campaigns:audience"}
	case "v1:campaigns:journeyEnrollment":
		return map[string]string{"journeyId": "v1:campaigns:journey", "recipientId": "v1:campaigns:recipient"}
	case "v1:campaigns:newsletterBinding":
		return map[string]string{"siteId": "v1:platform:site", "audienceId": "v1:campaigns:audience", "templateId": "v1:campaigns:template", "senderIdentityId": "v1:campaigns:senderIdentity"}
	case "v1:campaigns:newsletterSignup":
		return map[string]string{"newsletterId": "v1:campaigns:newsletterBinding", "recipientId": "v1:campaigns:recipient", "audienceId": "v1:campaigns:audience", "templateId": "v1:campaigns:template", "senderIdentityId": "v1:campaigns:senderIdentity"}
	case "v1:campaigns:campaignSeries":
		return map[string]string{"sourceCampaignId": "v1:campaigns:campaign"}
	case "v1:campaigns:recipient":
		return map[string]string{"audienceId": "v1:campaigns:audience"}
	case "v1:campaigns:delivery":
		return map[string]string{"campaignId": "v1:campaigns:campaign", "emailRuleId": "v1:campaigns:emailRule", "recipientId": "v1:campaigns:recipient", "templateId": "v1:campaigns:template", "senderIdentityId": "v1:campaigns:senderIdentity"}
	case "v1:campaigns:engagementEvent":
		return map[string]string{"campaignId": "v1:campaigns:campaign"}
	case "v1:campaigns:consentEvent":
		return map[string]string{"recipientId": "v1:campaigns:recipient"}
	case "v1:platform:packageDeployment":
		return map[string]string{"packageId": "v1:platform:package"}
	case "v1:identity:groupMembership":
		return map[string]string{"groupId": "v1:identity:group"}
	}
	return nil
}

// staged-data: MUST-NOT-GATE -- compare all stored references so staging cannot bypass organization equality.
func (e *MemQLEngine) validateOrganizationReferences(ctx context.Context, concept string, payload map[string]any, account string) error {
	for field, parentConcept := range organizationReferences(concept) {
		id, _ := payload[field].(string)
		if strings.TrimSpace(id) == "" {
			continue
		}
		if field == "recipientId" && laneLedgerRow(concept, payload) {
			continue
		}
		var rows []memorynodes.MemoryNode
		err := e.database().NewSelect().Model(&rows).Where("concept = ?", parentConcept).
			Where("id IN (?)", bun.In([]string{id, BareShortId(id), parentConcept + ":" + BareShortId(id)})).
			OrderExpr(`"createdAt" DESC`).Limit(1).Scan(ctx)
		if err != nil {
			return fmt.Errorf("organization_unavailable: %w", err)
		}
		if len(rows) == 0 {
			return fmt.Errorf("organization_reference: %s is unavailable", field)
		}
		parent := accountRowPayload(rows[0])
		parentAccount, _ := parent["accountId"].(string)
		if !organizationAccountsAgree(account, parentAccount) {
			return fmt.Errorf("organization_mismatch: %s must belong to the same organization", field)
		}
	}
	return nil
}

// laneLedgerRow says a delivery is about a person a row names -- a pack's row
// for the campaigns row lane, or a mirrored order -- who has no recipient row:
// its recipientId is an id minted for that one send, and the row says which row
// it is about in rowConcept and rowId. Only server code writes those two fields
// (recordCampaignDelivery is @serverOnly and the concept is @serverWritten), so
// this waives the recipient reference for the lane's own rows and for nothing
// else: the template, the sender, the rule and the organization are still held.
func laneLedgerRow(concept string, payload map[string]any) bool {
	if concept != "v1:campaigns:delivery" {
		return false
	}
	rowConcept, _ := payload["rowConcept"].(string)
	rowID, _ := payload["rowId"].(string)
	return strings.TrimSpace(rowConcept) != "" && strings.TrimSpace(rowID) != ""
}

func organizationAccountsAgree(account, parent string) bool {
	return strings.TrimSpace(account) != "" && strings.TrimSpace(parent) != "" && BareShortId(account) == BareShortId(parent)
}

func organizationApp(concept string) string {
	if concept == accountCalendarConcept {
		return calendarApp
	}
	if strings.HasPrefix(concept, "v1:campaigns:") {
		return "app:email"
	}
	if strings.HasPrefix(concept, "v1:platform:") {
		return "app:deployables"
	}
	return ""
}

// Group grants attached to another organization do not change this one's
// app decision. Untied groups and direct user grants remain global by design.
func (e *MemQLEngine) organizationAppAllows(ctx context.Context, account, resource string) bool {
	return e.organizationCapabilityAllows(ctx, account, auth.VerbRead, resource)
}

// OrganizationCapable resolves an action's current authority in its target
// organization, including borrowed worker identities and organization group
// grants. Callers must still resolve and authorize the resource itself. An
// empty account supports existing private rows and conveys no membership.
func (e *MemQLEngine) OrganizationCapable(ctx context.Context, account string, verb, resource string) bool {
	return e.organizationDecision(ctx, account, verb, resource).Held
}

// organizationDecision is OrganizationCapable with its provenance: the same
// rule, reporting which level answered and who at it. OrganizationCapable is
// this function's Held field and nothing else, so the action guards and the
// operator's read of somebody's access (ResolveOrganizationDecisionsFor)
// cannot disagree about one person in one organization.
func (e *MemQLEngine) organizationDecision(ctx context.Context, account string, verb, resource string) auth.Decision {
	// THE CLIENT BOUNDARY, FIRST (client approval design, step 1; Task B3). A
	// person it judges holds nothing in a client account outside their allowed
	// set, whatever their role or grants say, and the decision is BARRED rather
	// than unheld: no grant lifts it, the cluster-owner role does not, and
	// internal origin is not asked, because the person decided about is the
	// same whoever's code asks. Every caller of OrganizationCapable (the
	// action guards, campaigns, packages, statistics, the organization rules in
	// this file) gets the boundary from this one place, and a person's own
	// session and their borrowed work now give one answer about such an
	// account, where the two differed in provenance before. The primary account
	// and no account are answered as before
	// (TestAnOrganizationActionIsBarredOutsideTheAccount).
	if e.humanContentOperator(ctx) && strings.TrimSpace(account) != "" &&
		BareShortId(strings.TrimSpace(account)) != primaryAccountBareId() && !e.MayAccessAccountContent(ctx, account) {
		return auth.Decision{Verb: verb, Resource: resource, Source: auth.SourceRole, Barred: true}
	}
	if strings.TrimSpace(account) != "" && !organizationOperator(ctx) {
		scope := e.accountScopeFor(ctx)
		if scope == nil || !scope.admits(account) {
			return auth.Decision{Verb: verb, Resource: resource, Source: auth.SourceRole}
		}
	}
	return e.organizationCapabilityDecision(ctx, account, verb, resource)
}

func (e *MemQLEngine) organizationCapabilityAllows(ctx context.Context, account string, verb, resource string) bool {
	return e.organizationCapabilityDecision(ctx, account, verb, resource).Held
}

// organizationCapabilityDecision is organizationCapabilityAllows with its
// provenance, for organizationDecision's reason.
func (e *MemQLEngine) organizationCapabilityDecision(ctx context.Context, account string, verb, resource string) auth.Decision {
	if resource == "" {
		return auth.Decision{Verb: verb, Resource: resource, Held: true, Source: auth.SourceRole}
	}
	refused := auth.Decision{Verb: verb, Resource: resource, Source: auth.SourceRole}
	subject, ok := auth.SubjectFromContext(ctx)
	if !ok {
		return refused
	}
	if subject.Unranked {
		ac, _ := auth.AccessFromContext(ctx)
		if ac == nil || ac.Synthetic {
			return auth.DecideFor(ctx, subject, verb, resource)
		}
		role, found := e.organizationUserRole(ctx, subject.UserId)
		if !found {
			return refused
		}
		subject.Role = role
		subject.Unranked = false
	}
	if resource == auth.ResourceData && strings.TrimSpace(account) == "" && auth.RoleAccountScope(subject.Role) != "" {
		// An organization role lending its data verbs to data no
		// organization owns: a limit on the role, which no grant lifts.
		refused.SourceId = strings.ToLower(strings.TrimSpace(string(subject.Role)))
		refused.Barred = true
		return refused
	}
	if e != nil {
		// The decision is about THIS account, and the subject says so. Inside
		// its account a group binds every member, primary staff included: a
		// deny on a client's group is how the client keeps a person out of its
		// organization's data. So the resolver does not ask which groups bind
		// (auth.GroupBindingSource asks that only for the cluster, where a
		// client's group must not follow a primary person). Set together with
		// the narrowing below, never apart from it: a subject that names an
		// account carries that account's groups and the groups of no account
		// and nothing more, which is why every one of them may bind
		// (integrations/groups' requireOrganizationCapability does the same).
		// An empty account is the targetless decision and stays one about the
		// cluster.
		subject.Account = BareShortId(account)
		memberships := e.membershipsFor(ctx, subject.UserId)
		subject.GroupIds = nil
		for _, group := range memberships.groupIds {
			groupAccount := memberships.groupAccounts[BareShortId(group)]
			if groupAccount == "" || groupAccount == BareShortId(account) {
				subject.GroupIds = append(subject.GroupIds, group)
			}
		}
	}
	return e.accountHierarchyDecision(ctx, account, subject, auth.DecideFor(ctx, subject, verb, resource))
}

func organizationAppAllowsRow(ctx context.Context, account, resource string) bool {
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	var engine *MemQLEngine
	if memo != nil {
		engine = memo.engine
	}
	return engine.organizationReadAllows(ctx, account, resource)
}

// GlobalDataCapable is the targetless transport decision. Organization-bound
// groups and roles cannot lend their authority to unrelated personal data.
// Unknown roles retain the transport's existing reader fallback.
func (e *MemQLEngine) GlobalDataCapable(ctx context.Context, verb string) bool {
	ac, _ := auth.AccessFromContext(ctx)
	normalized := auth.AccessContext{Role: auth.RoleReader}
	if ac != nil {
		normalized = *ac
	}
	normalized.Role = auth.Role(strings.ToLower(strings.TrimSpace(string(normalized.Role))))
	if !auth.IsValidRole(normalized.Role) {
		normalized.Role = auth.RoleReader
	}
	return e.organizationCapabilityAllows(auth.ContextWithAccess(ctx, &normalized), "", verb, auth.ResourceData)
}

// organizationReadAllows is the read decision for one organization's rows:
// the global data decision for a row of no organization and for an
// organization operator, and the decision about that organization otherwise.
//
// A person the client boundary judges is answered per organization for a
// CLIENT account, operator role or not, because the SQL half
// (accountScopeComparisonBase) and the row gate (organizationAppAllowsRow)
// both ask this function about the accounts in that person's scope, and a
// client's rows are its data. The primary account keeps the global answer: it
// is the account primary staff work in, and its rows read as before. A
// borrowed person is no organization operator and takes the per-organization
// path, as before.
func (e *MemQLEngine) organizationReadAllows(ctx context.Context, account, app string) bool {
	if strings.TrimSpace(account) == "" || (organizationOperator(ctx) && (!e.humanContentOperator(ctx) || BareShortId(account) == primaryAccountBareId())) {
		return e.GlobalDataCapable(ctx, auth.VerbRead)
	}
	return e.organizationCapabilityAllows(ctx, account, auth.VerbRead, auth.ResourceData) && e.organizationAppAllows(ctx, account, app)
}

// Borrowed authority is a real person whose role was intentionally not copied
// onto a worker context. Re-read it at the receiver before resolving app grants;
// the synthetic writer rung is attribution, not their current permission.
//
// READ ONCE PER REQUEST, through the client boundary's memo of the same read
// (contentIdentityRole). Both are storedUserRole, and they answer its three
// misses alike: a failed read, no row and an inactive person (or a role the
// catalog does not know) are each "no role" here and each refused by every
// caller. So the two are one read, and a borrowed person the boundary judges
// is not read again for each organization decision of the request. A failed
// read is kept for the rest of the request, as the boundary keeps it, so one
// request never answers a person two ways (Task B2, review item M4).
// staged-data: MUST-NOT-GATE -- a current principal role is authorization state, not content visibility.
func (e *MemQLEngine) organizationUserRole(ctx context.Context, userID string) (auth.Role, bool) {
	role, found, err := e.contentIdentityRole(ctx, userID)
	if err != nil {
		return "", false
	}
	return role, found
}

// storedUserRole is organizationUserRole with its read failure told apart from
// "no such person": found is false for no row, an inactive or deleted person
// or a role the cluster does not know, and err is set only when the read
// itself failed. Desktop access needs the difference: a failed read must reach
// the client as "unknown", which lets the person in, never as "not an owner".
// Under accountAuthorityLock it reads on the lock holder's transaction
// (authorityReader, authority_tx.go says why).
// staged-data: MUST-NOT-GATE -- a current principal role is authorization state, not content visibility.
func (e *MemQLEngine) storedUserRole(ctx context.Context, userID string) (auth.Role, bool, error) {
	q := e.authorityReader(ctx)
	if q == nil {
		// No database to ask is a failed read, not "no such person": an owner
		// must not read as not-an-owner during boot or a disconnection.
		return "", false, errors.New("the principal table is not available")
	}
	var rows []memorynodes.MemoryNode
	err := q.NewSelect().Model(&rows).Where("concept = ?", conceptIdentityUser).
		Where("id IN (?)", bun.In([]string{userID, BareShortId(userID), conceptIdentityUser + ":" + BareShortId(userID)})).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(ctx)
	if err != nil {
		return "", false, err
	}
	if len(rows) != 1 {
		return "", false, nil
	}
	row := accountRowPayload(rows[0])
	if row == nil || row["active"] == false || row["status"] == "deleted" {
		return "", false, nil
	}
	role, _ := row["role"].(string)
	if !auth.IsValidRole(auth.Role(role)) {
		return "", false, nil
	}
	return auth.Role(role), true, nil
}

// ErrOrganizationRowForbidden is the refusal of a write to a row that exists in
// an organization the caller may not change. It is an exported value so that a
// caller can recognise it with errors.Is and say it in words of its own, which
// the text of an error is not a contract for. A create under an id that a row in
// another organization already holds meets it too: the write is judged as the
// update of the existing row it would be.
var ErrOrganizationRowForbidden = errors.New("organization_forbidden: you cannot change data in the existing organization")

// A record with dependent organization work cannot be retagged behind that
// work's back. Unchanged attribution skips the dependent-row scan. A caller
// authorized in both organizations can move an unused draft; moving history
// requires an explicit coordinated migration.
// staged-data: MUST-NOT-GATE -- a staged dependent still prevents an inconsistent ownership transfer.
func (e *MemQLEngine) validateOrganizationTransfer(ctx context.Context, concept, id string, prior, delta map[string]any) error {
	if !organizationOwnedConcept(concept) {
		return nil
	}
	ac, _ := auth.AccessFromContext(ctx)
	synthetic := ac != nil && ac.Synthetic
	old, _ := prior["accountId"].(string)
	// A move requires write authority in the source as well as the target.
	// Otherwise membership in both accounts plus a target-only grant could
	// take a row out of an organization the caller may only read.
	if !synthetic && !e.OrganizationCapable(ctx, old, auth.VerbUpdate, auth.ResourceData) {
		return ErrOrganizationRowForbidden
	}
	// A key that is PRESENT is a change whenever its normalized value differs
	// from the stored one, a null or a value that is not a string included: the
	// read-merge stores a delta key as given, so such a key clears the
	// organization as surely as an empty string does, and reading it as 'no
	// change' let a clear skip the check below.
	rawNext, hasKey := delta["accountId"]
	next, isString := rawNext.(string)
	if !hasKey || BareShortId(next) == BareShortId(old) {
		return nil
	}
	// A deployable's access codes copy its accountId when they are minted, and
	// the tier and the organization gate judge an act on a code from the copy.
	// So a site with live codes cannot change organization, and that holds for
	// the cluster acting on its own as for a person: the copy goes stale
	// whoever moves the site (design D15, site_access_guards.go).
	if concept == conceptPlatformSite {
		if err := e.refuseSiteMoveWithLiveAccessCodes(ctx, id, old); err != nil {
			return err
		}
	}
	if synthetic {
		return nil
	}
	// The dependent-record scan below reads a string organization only, as it
	// always has. A key that is not a string is left to the schema's type check
	// and to the ownership rule that stop it later, exactly as before the check
	// above learned to see it: widening the scan to it would change which
	// refusal a person sees for the other dependents, and is a decision of its
	// own.
	if !isString {
		return nil
	}
	if e.database() == nil {
		return fmt.Errorf("organization_unavailable: dependent records cannot be checked")
	}
	for _, childConcept := range []string{conceptAccountsAccount, "v1:campaigns:newsletterBinding", "v1:campaigns:newsletterSignup", "v1:campaigns:campaignSeries", "v1:campaigns:campaign", "v1:campaigns:emailRule", "v1:campaigns:recipient", "v1:campaigns:delivery", "v1:campaigns:engagementEvent", "v1:campaigns:consentEvent", "v1:platform:packageDeployment", "v1:identity:groupMembership"} {
		for field, parent := range organizationReferences(childConcept) {
			if parent != concept {
				continue
			}
			var rows []memorynodes.MemoryNode
			if err := e.database().NewSelect().Model(&rows).DistinctOn("id").Where("concept = ?", childConcept).OrderExpr(`id ASC, "createdAt" DESC`).Scan(ctx); err != nil {
				return fmt.Errorf("organization_unavailable: %w", err)
			}
			for _, row := range rows {
				payload := accountRowPayload(row)
				if BareShortId(stringFromAny(payload[field])) != BareShortId(id) {
					continue
				}
				childAccount := stringFromAny(payload["accountId"])
				if childConcept == conceptAccountsAccount {
					childAccount = row.ID
				}
				if BareShortId(childAccount) != BareShortId(next) {
					return fmt.Errorf("organization_transfer_refused: related records still belong to the existing organization")
				}
			}
		}
	}
	return nil
}

// Result caching must observe app grants as well as membership. Otherwise a
// denial on another replica can leave a previously cached campaign readable.
//
// A person the client boundary judges does not take the operator's constant:
// their organization rows are decided per account (organizationReadAllows),
// so their key carries a decision per account in their scope, and their
// account access facts (accountAccessFingerprint: the role each client account
// gave them, and each account's access revision). Being added to an account,
// removed from it or given another role there changes what they may read
// without changing who they are, and must not be answered from the entry
// cached before. Only for them: nobody else's key changes.
func (e *MemQLEngine) organizationAuthorizationFingerprint(ctx context.Context) string {
	judged := e.humanContentOperator(ctx)
	if organizationOperator(ctx) && !judged {
		return fmt.Sprintf("operator/read/%t", e.GlobalDataCapable(ctx, auth.VerbRead))
	}
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		return "anonymous"
	}
	scope := e.accountScopeFor(ctx)
	decisions := map[string]struct{}{fmt.Sprintf("global/read/%t", e.GlobalDataCapable(ctx, auth.VerbRead)): {}}
	if judged {
		decisions["access/"+e.accountAccessFingerprint(ctx)] = struct{}{}
	}
	// The apps of the organization-owned kinds, whose reads ask the app per
	// account (organizationReadAllows). Calendar is one: an unbound read of
	// the shared calendar keys on this fingerprint alone, so Calendar given
	// or taken away in an account must move it (account_calendar.go).
	resources := []string{auth.ResourceData, "app:email", "app:deployables", calendarApp}
	if scope != nil {
		if scope.everyAccount {
			for _, resource := range resources {
				decisions[fmt.Sprintf("every/%s/%t", resource, e.organizationAppAllows(ctx, "", resource))] = struct{}{}
			}
		}
		// The scope holds both spellings of each account (addAccountSpellings),
		// and both ask the same three decisions: each bare id is asked once.
		bareAccounts := map[string]struct{}{}
		for account := range scope.accounts {
			bareAccounts[BareShortId(account)] = struct{}{}
		}
		for bare := range bareAccounts {
			for _, resource := range resources {
				decisions[fmt.Sprintf("%s/%s/%t", bare, resource, e.organizationAppAllows(ctx, bare, resource))] = struct{}{}
			}
		}
	}
	return fingerprintAccountSet(ac.UserId, decisions)
}

// HasOrganizationBoundary reports product resources whose reads and writes
// enforce account membership in addition to their declared row authorization.
func HasOrganizationBoundary(concept string) bool {
	return concept == conceptAccountsAccount || organizationOwnedConcept(concept)
}
