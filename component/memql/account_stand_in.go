package memql

// The primary owner stands in for a client account that primary staff below
// the owner create (client approval design, step 1). Before this, a developer
// or an admin who created a client account owned it, so the account's single
// Owner -- the person who admits primary staff to it -- was a member of the
// primary staff, and nothing the client did could keep them out. Now the
// account belongs to the person the primary account names as its owner, the
// creator holds a Developer place of origin "creator" in it, and an admin
// keeps reading and editing the account they created through that place.
//
// Three pieces, each where its evidence is:
//   - the store moves the owner on the CREATE, inside the authority lock, so
//     it cannot race the pass that names the primary owner;
//   - executeWrite places the creator once the row is stored;
//   - the row gate and its SQL arm admit an operator to the row of an account
//     they are in (accountInRowAdmits, AccountScopeExpression.InAccount).
//
// Regressions: account_stand_in_db_test.go.

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// namedPrimaryOwner is the person the primary account names as its owner
// (ownerUserId of the self row) when that person is an active user whose
// stored role is owner, else "".
//
// NOT "the one user whose role is owner": test databases hold many unrelated
// owner-role users, and several harnesses create client accounts as a
// developer and rely on owning them. A database whose self row names nobody
// is left exactly as it was. Reads through db so the store can ask inside its
// locked transaction.
//
// THE NAMED PERSON MUST HOLD THE OWNER ROLE. Whoever this answers is given
// every client account primary staff create. A self row that names somebody
// who holds another role names primary staff below the owner, or a client's
// person: the very people the stand-in keeps a client account from. The store
// refuses to write such a self row, and refuses to take the owner role from
// an owner outside an ownership transfer, so only rows written around the
// store (a direct insert, a restore) can say so. The role is asked here, where
// the answer is used, so that such a row stands nobody in.
func namedPrimaryOwner(ctx context.Context, db bun.IDB) (string, error) {
	self, found, err := authorityRow(ctx, db, conceptAccount, "self")
	if err != nil || !found {
		return "", err
	}
	owner := BareShortId(stringFromAny(accountRowPayload(self)["ownerUserId"]))
	if owner == "" {
		return "", nil
	}
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, owner)
	if err != nil || !found {
		return "", err
	}
	if p := accountRowPayload(user); !activeAuthorityUser(p) || stringFromAny(p["role"]) != string(auth.RoleOwner) {
		return "", nil
	}
	return owner, nil
}

// NamedPrimaryOwner is namedPrimaryOwner read through the engine's own database, for a
// caller outside this package that must reach the person the primary account names as
// its owner and nobody else (the calls capacity notices, which mail that one person and
// otherwise settle without sending). An empty id with a nil error means no such person.
func (e *MemQLEngine) NamedPrimaryOwner(ctx context.Context) (userID string, err error) {
	if e == nil || e.database() == nil {
		return "", ErrEngineNotInitialized
	}
	return namedPrimaryOwner(ctx, e.database())
}

// standInAccountOwner is the store's half, called from
// validateAccountAuthorityAppend for a v1:accounts:account append with no
// stored row. It answers the owner to store: the named primary owner when the
// written owner is primary staff below the owner, else the written owner.
//
// Only a create: an update never moves an owner (that is the ownership
// transfer's job, and the store already refuses an unauthorized move). Never
// self, whose owner is the cluster owner by its own rule. A written owner who
// is a client person, or the owner role, keeps the account: the rule is about
// primary staff owning a client, and nothing else changes.
func standInAccountOwner(ctx context.Context, db bun.IDB, accountID, written string) (string, error) {
	if BareShortId(accountID) == "self" || written == "" {
		return written, nil
	}
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, written)
	if err != nil || !found {
		return written, err
	}
	p := accountRowPayload(user)
	role := auth.Role(stringFromAny(p["role"]))
	if !activeAuthorityUser(p) || !auth.IsClusterOperator(role) || role == auth.RoleOwner {
		return written, nil
	}
	named, err := namedPrimaryOwner(ctx, db)
	if err != nil || named == "" {
		return written, err
	}
	return named, nil
}

// placeAccountCreator gives the creator a Developer membership of origin
// "creator" in the account's own group, through the account access writer
// (one transaction under accountAuthorityLock, accountAuthorityMutationKey on
// the context, so the store accepts the counted origin from nobody else).
//
// The engine writes it, so the membership's addedBy is empty. The group row
// may not exist yet (ensureAccountGroup writes it right after the account);
// the membership may precede it, and inAccount answers once the group exists.
// It writes neither the account row nor accessRevision: nobody's open screen
// changed.
//
// A person who already has a membership row there, in any status, is left
// alone. A second call therefore writes nothing, and a creator the account's
// owner later removed is not put back.
func (e *MemQLEngine) placeAccountCreator(ctx context.Context, accountID, creator string) error {
	accountID, creator = BareShortId(strings.TrimSpace(accountID)), BareShortId(strings.TrimSpace(creator))
	if e == nil || e.database() == nil || accountID == "" || accountID == "self" || creator == "" {
		return nil
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var written []memorynodes.Node
	err := e.database().RunInTx(bounded, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		s, err := loadAccountAccess(ctx, tx, accountID)
		if err != nil {
			return err
		}
		groupID := "acct-" + accountID
		if _, exists := s.members[groupID+"-"+creator]; exists || s.owner() == creator {
			return nil
		}
		ctx, w := e.newAccountAccessWriter(ctx, tx, s, "", accountAuthorityMutation{}, "placeAccountCreator")
		if err := w.writeMember(ctx, groupID, creator, auth.AccountDeveloper, false, nil, membershipOriginCreator); err != nil {
			return err
		}
		written = w.written
		return nil
	})
	if err != nil {
		return err
	}
	e.announceAccountAccessWrites(ctx, "", written)
	return nil
}

// placeCreatorAfterCreate is executeWrite's half, run once a client account's
// first version is stored. It places the writer when the store stood somebody
// in: the payload named the writer as owner and the stored row names someone
// else. It reads the stored row back rather than having the store report
// what it did, because the store's decision is the only one that counts.
//
// The writer is the write's own actor, judged by their STORED role (the
// evidence the store judged), not the role in the context. A synthetic or
// unranked actor (the cluster acting, borrowed authority) is no creator.
//
// A failure is logged with the account and the person and does not fail the
// create: the account exists and is owned, and its owner can add the person.
// Failing the create here would report an account that exists as not made.
func (e *MemQLEngine) placeCreatorAfterCreate(ctx context.Context, accountID string, written map[string]any) {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil || ac.Synthetic || ac.Unranked || strings.TrimSpace(ac.UserId) == "" || BareShortId(accountID) == "self" {
		return
	}
	actor := BareShortId(ac.UserId)
	if BareShortId(stringFromAny(written["ownerUserId"])) != actor {
		return
	}
	db := e.database()
	if db == nil {
		return
	}
	fail := func(err error) {
		if e.Component != nil && e.Logger != nil {
			e.Logger.Error("account creator was not placed in the account", slog.String("account", BareShortId(accountID)), slog.String("person", actor), slog.Any("error", err))
		}
	}
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, actor)
	if err != nil {
		fail(err)
		return
	}
	p := accountRowPayload(user)
	if !found || !activeAuthorityUser(p) || !auth.IsClusterOperator(auth.Role(stringFromAny(p["role"]))) {
		return
	}
	account, found, err := authorityRow(ctx, db, conceptAccount, accountID)
	if err != nil || !found {
		fail(err)
		return
	}
	owner := BareShortId(stringFromAny(accountRowPayload(account)["ownerUserId"]))
	if owner == "" || owner == actor {
		return
	}
	if err := e.placeAccountCreator(ctx, accountID, actor); err != nil {
		fail(err)
	}
}

// accountInRowEngine is the engine the row gate reaches through the request's
// account scope memo. Nil when no entry point installed one: the arm then
// admits nothing, the scope rule (nil is a refusal to widen).
func accountInRowEngine(ctx context.Context) *MemQLEngine {
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return nil
	}
	return memo.engine
}

// operatorClientAccounts is the caller's client accounts for the account-row
// arm: an organization operator's clientAccountRoles, nothing for anyone
// else. Non-operators are decided by the organization boundary and staff by
// accountsStaff; the arm exists only for the operators the declared tier
// binds, so asking for anyone else would only cost a read. A synthetic actor
// has no row of its own to be in.
func (e *MemQLEngine) operatorClientAccounts(ctx context.Context) map[string]auth.AccountRole {
	ac, _ := auth.AccessFromContext(ctx)
	if e == nil || ac == nil || ac.Synthetic || strings.TrimSpace(ac.UserId) == "" || !organizationOperator(ctx) {
		return map[string]auth.AccountRole{}
	}
	return e.clientAccountRoles(ctx, ac.UserId)
}

// accountInRowAdmits is the row gate's half of the account-row arm: an
// organization operator who is in a client account reads that account's row,
// and writes it at Developer or above (the role the account gave them). The
// SQL half is AccountScopeExpression.InAccount; both read
// operatorClientAccounts, so they agree on every row.
func accountInRowAdmits(ctx context.Context, id string, write bool) bool {
	e := accountInRowEngine(ctx)
	if e == nil {
		return false
	}
	role, in := e.operatorClientAccounts(ctx)[BareShortId(id)]
	if !in {
		return false
	}
	return !write || auth.AccountRoleRank(role) >= auth.AccountRoleRank(auth.AccountDeveloper)
}

// accountInRowComparison lowers the InAccount node: the row's id is one of the
// caller's client accounts, in both spellings, or a false constant when they
// are in none.
func (e *MemQLEngine) accountInRowComparison(ctx context.Context) ExpressionNode {
	set := map[string]struct{}{}
	for account := range e.operatorClientAccounts(ctx) {
		addAccountSpellings(set, account)
	}
	if len(set) == 0 {
		return &constantBoolExpression{value: false}
	}
	values := make([]string, 0, len(set))
	for account := range set {
		values = append(values, account)
	}
	sort.Strings(values)
	return &accountScopeMatch{field: "id", rowID: true, accounts: values}
}

// clientAccountRolesFingerprint is the result-cache term for a read carrying
// the account-row arm: a digest of the caller's sorted account=role pairs, as
// operatorClientAccounts answers them -- exactly what the arm lowers to. The
// lowered arm is one caller's answer, and a place given or removed changes it
// without changing who the caller is or writing the account concept (a
// membership write evicts nothing keyed on accounts), so the key has to move
// with it.
//
// Empty when the arm lowers to false: no actor, a caller who is not an
// organization operator (operatorClientAccounts reads nothing for them), or
// an operator in no client account. Such a caller pays no extra read and gets
// no term; their key is still their own through the actor term, and a key
// without the term never equals one with it.
func (e *MemQLEngine) clientAccountRolesFingerprint(ctx context.Context) string {
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil || strings.TrimSpace(ac.UserId) == "" {
		return ""
	}
	roles := e.operatorClientAccounts(ctx)
	if len(roles) == 0 {
		return ""
	}
	pairs := map[string]struct{}{}
	for account, role := range roles {
		pairs[account+"="+string(role)] = struct{}{}
	}
	return fingerprintAccountSet(ac.UserId, pairs)
}

// standInPayload re-marshals node.Payload with the stood-in owner, the way the
// unowned repair in validateAccountAuthorityAppend does.
func standInPayload(node *memorynodes.MemoryNode, next map[string]any, owner string) error {
	next["ownerUserId"] = conceptIdentityUser + ":" + owner
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	node.Payload = encoded
	return nil
}
