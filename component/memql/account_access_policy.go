package memql

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// accountAccessStateKey is the request memo's key for one account's loaded
// state. A named type, because the memo's other entries are keyed by plain
// strings ("owned-accounts", "peers:<user>:<role>") and an account id is a
// string a person chose: under a plain string key an account with such an id
// would be handed another entry's value.
type accountAccessStateKey string

type accountAccessEntry struct {
	once  sync.Once
	state *accountAccessState
	err   error
}

// accountDirectory is what loadAccountAccess reads that is the same for every
// account: the newest version of every user, group, membership and invitation
// row, keyed by bare id as accountAccessState keys them, and every grant.
//
// ONE PER REQUEST, SHARED BY EVERY ACCOUNT STATE OF THAT REQUEST. A state is
// the account's own row plus these five concepts, and loading it per account
// read the five whole for each account a person is in: 5N whole-concept reads
// on every read by somebody in N accounts. The client boundary makes primary
// staff such people (they are in the client accounts that admitted them),
// so the directory is read once and each state adds only its account row.
//
// NOTHING ON A READ PATH MAY WRITE TO THESE MAPS: every state of the request
// holds the same ones. The write path does write to the maps it loaded (the
// account access writer keeps its state current as it appends), which is why
// it still loads a state of its own with loadAccountAccess inside its locked
// transaction and never takes a directory.
// TestAReadPathNeverWritesTheSharedDirectory holds the read paths to this.
type accountDirectory struct {
	users, groups, members, invitations map[string]memorynodes.MemoryNode
	grants                              []memorynodes.MemoryNode
}

// loadAccountDirectory reads the directory: the five reads loadAccountAccess
// makes after the account row, in its order, keyed its way. A row whose id
// was stored in both spellings is one entry, the one that sorts last, exactly
// as loadAccountAccess keeps it, so a state built from a directory and one
// loaded whole cannot differ about a row.
func loadAccountDirectory(ctx context.Context, db bun.IDB) (*accountDirectory, error) {
	dir := &accountDirectory{}
	for _, entry := range []struct {
		concept string
		into    *map[string]memorynodes.MemoryNode
	}{
		{conceptIdentityUser, &dir.users}, {conceptIdentityGroup, &dir.groups}, {conceptIdentityGroupMembership, &dir.members}, {"v1:identity:invitation", &dir.invitations},
	} {
		rows, err := authorityRows(ctx, db, entry.concept)
		if err != nil {
			return nil, err
		}
		*entry.into = authorityRowsByBareID(rows)
	}
	grants, err := authorityRows(ctx, db, "v1:rbac:grant")
	if err != nil {
		return nil, err
	}
	dir.grants = grants
	return dir, nil
}

// accountAccessFromDirectory is one account's state over a shared directory:
// it reads the account row and nothing else, and refuses an account that is
// missing or not active with loadAccountAccess's own answer.
func accountAccessFromDirectory(ctx context.Context, db bun.IDB, dir *accountDirectory, accountID string) (*accountAccessState, error) {
	if dir == nil {
		return nil, errors.New("account authority is unavailable")
	}
	account, found, err := authorityRow(ctx, db, conceptAccount, accountID)
	if err != nil {
		return nil, err
	}
	if !found || stringFromAny(accountRowPayload(account)["status"]) != "active" {
		return nil, errAccountUnavailable
	}
	return &accountAccessState{account: account, users: dir.users, groups: dir.groups, members: dir.members, invitations: dir.invitations, grants: dir.grants}, nil
}

type accountDirectoryKey struct{}

type accountDirectoryEntry struct {
	once sync.Once
	dir  *accountDirectory
	err  error
}

// directory is the request's one accountDirectory, loaded on first use and
// held by the memo for as long as the per-account states are: a request, or
// one window of a stream (directoryHolder). A failed load is the request's
// answer too, as a failed state load is.
func (m *accountScopeMemo) directory(ctx context.Context, db bun.IDB) (*accountDirectory, error) {
	entry := &accountDirectoryEntry{}
	cached, _ := m.access.LoadOrStore(accountDirectoryKey{}, entry)
	entry = cached.(*accountDirectoryEntry)
	entry.once.Do(func() { entry.dir, entry.err = loadAccountDirectory(ctx, db) })
	return entry.dir, entry.err
}

// directoryHolder is the memo that keeps the directory and the per-account
// states built over it for a context whose memo is m: m itself, except a
// stream's own memo (stream), which keeps them only in its timed child
// (recentAccountScopeMemo). On a stream the boundary may judge, every event
// already answers from that child (AdmitSubscriptionRow), and this changes
// nothing; it is what keeps the directory off the memo of a stream the
// boundary never judges, which a client's Developer member reaches through
// the developer-peer rule (developerPeerOwners). Asked again after a window,
// the directory is read again, so a membership changed on another replica is
// seen within one. Regression: TestAStreamsAccountDirectoryIsReadAgainWithinTheWindow.
func (m *accountScopeMemo) directoryHolder() *accountScopeMemo {
	if m == nil || !m.stream {
		return m
	}
	return recentAccountScopeMemo(m, time.Now())
}

// accountAccessFor is one account's access state for this request.
//
// With the request memo installed, the state is built over the request's
// shared directory and kept for the request, so a second question about the
// account costs nothing and a question about another account costs one row.
// Without a memo it is loaded whole each time, as before: the memo is a cost
// measure, never a correctness input.
func (e *MemQLEngine) accountAccessFor(ctx context.Context, account string) (*accountAccessState, error) {
	account = BareShortId(account)
	entry := &accountAccessEntry{}
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	memo = memo.directoryHolder()
	if memo != nil {
		cached, _ := memo.access.LoadOrStore(accountAccessStateKey(account), entry)
		entry = cached.(*accountAccessEntry)
	}
	entry.once.Do(func() {
		if e == nil || e.database() == nil {
			entry.err = errors.New("account authority is unavailable")
			return
		}
		if memo == nil {
			entry.state, entry.err = loadAccountAccess(ctx, e.database(), account)
			return
		}
		dir, err := memo.directory(ctx, e.database())
		if err != nil {
			entry.err = err
			return
		}
		entry.state, entry.err = accountAccessFromDirectory(ctx, e.database(), dir, account)
	})
	return entry.state, entry.err
}

// accountHierarchyDecision narrows a decision about one client account to what
// that account gave the subject. Per-account roles can supply organization
// authority, never cluster authority. Explicit user/group denials remain
// denials. d is the decision made with that account's groups and the groups of
// no account (organizationCapabilityDecision), all of which bind.
//
// A client's own person is bound by everything the account decides: the role
// it gave them, its app list (the ceiling) and their app assignment.
//
// PRIMARY STAFF (a subject whose role is an operator's) ARE BOUND BY THE ROLE
// ALONE (client approval design, step 1, "How much and how long",
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md). Before client
// approval this returned their cluster role's answer for every client account
// without reading it. Now, for a person the client boundary judges:
//   - not in the account (inAccount ""): barred from every decision about it,
//     whatever their role or a grant of their own allows
//     (TestAPrimaryPersonOutsideIsBarredFromEveryDecisionOfThatAccount);
//   - in it: an app decision is d, what their cluster role and grants give,
//     except that a Viewer holds no verb but read. The account's app list and
//     their assignment do not bind them: binding the list would stop primary
//     work in every client account whose list is absent or short, and whether
//     a client's list should limit primary staff is the owner's to decide (the
//     controller's ruling; TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds
//     pins it). Data and group fall through to the role switch below, as for a
//     client's own member at that role.
//
// Two kinds of operator subject keep the old answer, with nothing read:
//   - one the boundary does not judge (humanContentOperator): the operator
//     credential, the server's own owner-role actors and the local development
//     shim, which are no person and are in no account. The subject is the
//     actor on ctx (organizationCapabilityDecision builds it from ctx), so the
//     judged test is asked of the same person;
//   - work marked unattended for THIS account: the server acting for a row of
//     the account in its owner's name, an owner who may hold no role there
//     at all (TestUnattendedWorkKeepsTheAnswerItHasToday). A mark for another
//     account changes nothing here.
//
// THE COST for a judged operator is the account's state, built over the
// request's one account directory (accountAccessFor): one account row per
// account asked about, the directory once per request however many accounts
// (TestAPrimaryPersonInThreeAccountsReadsNoMoreThanInOne). A state that cannot
// be loaded bars, as it does for a client's own person.
func (e *MemQLEngine) accountHierarchyDecision(ctx context.Context, account string, subject auth.Subject, d auth.Decision) auth.Decision {
	if account == "" || BareShortId(account) == "self" {
		return d
	}
	operator := auth.IsClusterOperator(subject.Role)
	if operator {
		if !e.humanContentOperator(ctx) {
			return d
		}
		if marked, ok := auth.UnattendedAccountFromContext(ctx); ok && marked == BareShortId(account) {
			return d
		}
	}
	s, err := e.accountAccessFor(ctx, account)
	if err != nil {
		d.Held = false
		d.Barred = true
		return d
	}
	role := s.role(subject.UserId)

	denied := !d.Held && (d.Source == auth.SourceGroup || d.Source == auth.SourceUser)
	if operator {
		if role == "" {
			d.Held, d.Barred = false, true
			return d
		}
		if strings.HasPrefix(d.Resource, "app:") {
			if role == auth.AccountViewer && d.Verb != auth.VerbRead {
				d.Held = false
			}
			return d
		}
	}
	if strings.HasPrefix(d.Resource, "app:") {
		if _, err := normalizeAccessApps([]string{d.Resource}); err != nil {
			d.Held, d.Barred = false, true
			return d
		}
		management := auth.AccountRoleRank(role) >= auth.AccountRoleRank(auth.AccountAdmin) && (d.Resource == "app:users" || d.Resource == "app:accounts") && d.Verb == auth.VerbRead
		if management {
			d.Held = !denied
			return d
		}
		if !accessAppMatches(s.ceiling(), d.Resource) {
			d.Held = false
			return d
		}
		if apps, explicit := s.assignedApps(subject.UserId); explicit {
			d.Held = !denied && !d.Barred && accessAppMatches(apps, d.Resource) && (d.Verb == auth.VerbRead || role != auth.AccountViewer)
		}
		return d
	}
	if role == "" || denied || d.Barred {
		return d
	}
	switch d.Resource {
	case auth.ResourceData:
		d.Held = d.Verb == auth.VerbRead || role != auth.AccountViewer
	case "group":
		d.Held = auth.AccountRoleRank(role) >= auth.AccountRoleRank(auth.AccountAdmin)
	}
	return d
}

// Only implicit rank/account admission consults this set. An explicit sharing
// predicate remains independent. Resolve once per request, so the SQL predicate
// and subscription row gate agree and pagination cannot leak a short page.
func (e *MemQLEngine) developerPeerOwners(ctx context.Context) (map[string]struct{}, bool) {
	peers := map[string]struct{}{}
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil || ac.Synthetic || ac.UserId == "" {
		return peers, true
	}
	if ac.Unranked {
		role, found := e.organizationUserRole(ctx, ac.UserId)
		if !found {
			return peers, false
		}
		resolved := *ac
		resolved.Role, resolved.Unranked = role, false
		ac = &resolved
	}
	if memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo); memo != nil {
		key := "peers:" + ac.UserId + ":" + string(ac.Role)
		entry := &developerPeersEntry{}
		cached, _ := memo.access.LoadOrStore(key, entry)
		entry = cached.(*developerPeersEntry)
		entry.once.Do(func() { entry.peers, entry.valid = e.resolveDeveloperPeers(ctx, ac) })
		return entry.peers, entry.valid
	}
	return e.resolveDeveloperPeers(ctx, ac)
}

type developerPeersEntry struct {
	once  sync.Once
	peers map[string]struct{}
	valid bool
}

func (e *MemQLEngine) resolveDeveloperPeers(ctx context.Context, ac *auth.AccessContext) (map[string]struct{}, bool) {
	peers := map[string]struct{}{}
	if ac.Role == auth.RoleDeveloper {
		for uid, role := range e.principalRoles(ctx) {
			if role == "developer" && !sameRowAuthzOwner(uid, ac.UserId) {
				addOwnerSpellings(peers, uid)
			}
		}
	}
	if ac.Role == auth.RoleOwner || e == nil || e.database() == nil {
		return peers, true
	}
	memberships, err := authorityRows(ctx, e.database(), conceptIdentityGroupMembership)
	if err != nil {
		return peers, false
	}
	accounts := map[string]bool{}
	for _, row := range memberships {
		p := accountRowPayload(row)
		group := BareShortId(stringFromAny(p["groupId"]))
		if p["status"] == "active" && p["organizationRole"] == "developer" && sameRowAuthzOwner(stringFromAny(p["userId"]), ac.UserId) && strings.HasPrefix(group, "acct-") {
			accounts[strings.TrimPrefix(group, "acct-")] = true
		}
	}
	for account := range accounts {
		s, err := e.accountAccessFor(ctx, account)
		if err != nil {
			return peers, false
		}
		if s.role(ac.UserId) != auth.AccountDeveloper {
			continue
		}
		for uid := range s.users {
			if s.role(uid) == auth.AccountDeveloper && !sameRowAuthzOwner(uid, ac.UserId) {
				addOwnerSpellings(peers, uid)
			}
		}
	}
	return peers, true
}

// A person can own one account while developing in another. Peer privacy
// withdraws implicit developer access, but must not withdraw that person's
// explicit responsibility for the account they own.
func (e *MemQLEngine) ownedAccountScope(ctx context.Context) *accountScope {
	entry := &accountScopeMemo{}
	if memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo); memo != nil {
		cached, _ := memo.access.LoadOrStore("owned-accounts", entry)
		entry = cached.(*accountScopeMemo)
	}
	entry.once.Do(func() {
		entry.scope = &accountScope{accounts: map[string]struct{}{}}
		ac, _ := auth.AccessFromContext(ctx)
		if ac == nil || e == nil || e.database() == nil {
			return
		}
		rows, err := authorityRows(ctx, e.database(), conceptAccount)
		if err != nil {
			auth.NoteReadFailure(ctx, err)
			return
		}
		for _, row := range rows {
			p := accountRowPayload(row)
			if p["status"] == "active" && sameRowAuthzOwner(stringFromAny(p["ownerUserId"]), ac.UserId) {
				addAccountSpellings(entry.scope.accounts, row.ID)
			}
		}
	})
	return entry.scope
}

func (e *MemQLEngine) privateAccountPredicate(ctx context.Context, owner, accountField string, base ExpressionNode) ExpressionNode {
	if owner == "" {
		return base
	}
	peers, valid := e.developerPeerOwners(ctx)
	if !valid {
		return &constantBoolExpression{value: false}
	}
	if len(peers) == 0 {
		return base
	}
	values := []any{}
	for uid := range peers {
		values = append(values, uid)
	}
	sortAnyStrings(values)
	denied := &ComparisonExpression{Field: FieldReference{Raw: "payload." + owner, Parts: []string{"payload", owner}}, Operator: OpIn, Value: values}
	var visible ExpressionNode = &NotExpression{Target: denied}
	if accountField != "" {
		accounts := []string{}
		for account := range e.ownedAccountScope(ctx).accounts {
			accounts = append(accounts, account)
		}
		if len(accounts) > 0 {
			sort.Strings(accounts)
			visible = &LogicalExpression{Op: LogicalOr, Left: visible, Right: &accountScopeMatch{field: accountField, accounts: accounts}}
		}
	}
	return &LogicalExpression{Op: LogicalAnd, Left: base, Right: visible}
}

// Access edits affect membership, role and app decisions without changing the
// account-id set. Include the access revision and peer set in cached plans.
func (e *MemQLEngine) accountAccessFingerprint(ctx context.Context) string {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil {
		return "anonymous"
	}
	if ac.Synthetic {
		return "system"
	}
	facts := map[string]struct{}{}
	peers, valid := e.developerPeerOwners(ctx)
	if !valid {
		return "unresolved"
	}
	for peer := range peers {
		facts["peer:"+peer] = struct{}{}
	}
	if len(peers) > 0 {
		for account := range e.ownedAccountScope(ctx).accounts {
			facts["owns:"+account] = struct{}{}
		}
	}
	for _, account := range e.membershipsFor(ctx, ac.UserId).accountIds {
		state, err := e.accountAccessFor(ctx, account)
		if err != nil {
			facts["unresolved:"+account] = struct{}{}
			continue
		}
		facts[account+":"+stringFromAny(accountRowPayload(state.account)["accessRevision"])] = struct{}{}
	}
	// A PERSON THE CLIENT BOUNDARY JUDGES reads a client account's rows by the
	// place it gave them, so the place and its role are facts of the key: one
	// per client account they are in (clientAccountRoles). An account's owner
	// who holds no membership row is in no list membershipsFor returns, and
	// this is where their account enters the key. Asked only for a judged
	// person: everybody else's access still rests on their memberships alone,
	// so their key stays what it was and costs no read it did not cost before.
	if e.humanContentOperator(ctx) {
		for account, role := range e.clientAccountRoles(ctx, ac.UserId) {
			facts["in:"+account+":"+string(role)] = struct{}{}
		}
	}
	return fingerprintAccountSet(ac.UserId, facts)
}
