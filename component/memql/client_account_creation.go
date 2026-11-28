package memql

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

type clientOwnerAppointmentKey struct{}
type primaryAccountSeedKey struct{}

// This request-local appointment is attached only by the named mutation;
// arbitrary graph writes cannot manufacture it. createdBy remains the real
// initiating principal on all three rows.
type clientOwnerAppointment struct {
	engine                *MemQLEngine
	actor, account, owner string
	written               []memorynodes.Node
}

// Only an exact bare id or its own concept-qualified spelling represents a
// principal or account here. Generic BareShortId also accepts other namespaces
// and nested identifiers, which would make owner comparisons ambiguous.
func appointmentID(value any, concept string) string {
	raw := strings.TrimSpace(stringFromAny(value))
	bare := strings.TrimPrefix(raw, concept+":")
	if strings.TrimSpace(bare) != bare || strings.Contains(bare, ":") {
		return ""
	}
	return bare
}

func eligibleInitialClientOwner(user memorynodes.MemoryNode) bool {
	p := accountRowPayload(user)
	return activeAuthorityUser(p) && !boolFromAny(p["sharedMailbox"]) && !auth.IsRoleTestUser(user.ID) &&
		p["role"] != "owner"
}

func (e *MemQLEngine) clientCreationContext(ctx context.Context, args map[string]any) (context.Context, *clientOwnerAppointment, error) {
	account := appointmentID(args["accountId"], conceptAccount)
	ac, _ := auth.AccessFromContext(ctx)
	if account == "self" && ac != nil && ac.Synthetic && ac.IsClusterOwner() && stringFromAny(args["initialOwnerUserId"]) == "" {
		return context.WithValue(ctx, primaryAccountSeedKey{}, true), nil, nil
	}
	if account == "" || account == "self" {
		return ctx, nil, errors.New("account_creation_reserved: choose a new client account id")
	}
	if ac == nil || !ac.IsClusterOwner() || ac.Synthetic || ac.Unranked || auth.IsRoleTestContext(ctx) || auth.BadgeCredential(ctx) {
		return ctx, nil, errors.New("account_creation_refused: only the primary owner can create a client")
	}
	actor := appointmentID(ac.UserId, conceptIdentityUser)
	owner := appointmentID(args["initialOwnerUserId"], conceptIdentityUser)
	if actor == "" || owner == "" || owner == actor {
		return ctx, nil, errors.New("account_initial_owner_required: choose another active person to own the client")
	}
	a := &clientOwnerAppointment{engine: e, account: account, actor: actor, owner: owner}
	return context.WithValue(ctx, clientOwnerAppointmentKey{}, a), a, nil
}

func isPrimaryAccountSeed(ctx context.Context, id string) bool {
	seed, _ := ctx.Value(primaryAccountSeedKey{}).(bool)
	return seed && appointmentID(id, conceptAccount) == "self"
}

// insert runs inside insertAuthorityNode's transaction, holding the same lock
// as ownership transfers and identity deactivation. Existing accounts can only
// change owner through transfer. The seed automation's group ensure finds the
// committed rows and never needs to infer a client owner from its creator.
func (a *clientOwnerAppointment) insert(ctx context.Context, store *bunStore, account *memorynodes.MemoryNode) error {
	if appointmentID(account.ID, conceptAccount) != a.account {
		return errors.New("account_creation_refused: the appointment belongs to another account")
	}
	primary, found, err := authorityRow(ctx, store.db, conceptAccount, "self")
	if err != nil {
		return err
	}
	p := accountRowPayload(primary)
	if !found || p["status"] != "active" || !sameRowAuthzOwner(stringFromAny(p["ownerUserId"]), a.actor) {
		return errors.New("account_creation_refused: only the primary owner can create a client")
	}
	actor, found, err := authorityRow(ctx, store.db, conceptIdentityUser, a.actor)
	if err != nil {
		return err
	}
	p = accountRowPayload(actor)
	if !found || !activeAuthorityUser(p) || p["role"] != "owner" {
		return errors.New("account_creation_refused: only the primary owner can create a client")
	}
	target, found, err := authorityRow(ctx, store.db, conceptIdentityUser, a.owner)
	if err != nil {
		return err
	}
	if !found || !eligibleInitialClientOwner(target) {
		return errors.New("account_initial_owner_required: choose an active client person")
	}
	group := "acct-" + a.account
	member := group + "-" + a.owner
	for _, row := range []struct{ concept, id string }{{conceptAccount, a.account}, {conceptIdentityGroup, group}, {conceptIdentityGroupMembership, member}} {
		if _, found, err := authorityRow(ctx, store.db, row.concept, row.id); err != nil {
			return err
		} else if found {
			return errors.New("account_already_exists: choose a new client account id")
		}
	}
	p = accountRowPayload(*account)
	p["ownerUserId"] = conceptIdentityUser + ":" + a.owner
	p["initialOwnerUserId"] = p["ownerUserId"]
	account.Payload, err = json.Marshal(p)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, accountAuthorityMutationKey{}, accountAuthorityMutation{})
	if err := validateAccountAuthorityAppend(ctx, store.db, account); err != nil {
		return err
	}
	if err := store.insertMemoryNodeRow(ctx, account); err != nil {
		return err
	}
	name := stringFromAny(p["name"])
	accountRef := conceptAccount + ":" + a.account
	for _, row := range []struct {
		concept, id string
		payload     map[string]any
	}{
		{conceptIdentityGroup, group, map[string]any{"ownerUserId": "", "name": name, "description": "Everyone who works on " + name + ".", "kind": "account", "status": "active", "accountId": accountRef}},
		{conceptIdentityGroupMembership, member, map[string]any{"ownerUserId": "", "groupId": conceptIdentityGroup + ":" + group, "userId": conceptIdentityUser + ":" + a.owner, "accountId": accountRef, "origin": "added", "status": "active", "addedBy": a.actor}},
	} {
		meta, err := a.engine.concepts.Get(row.concept)
		if err != nil {
			return err
		}
		params := memorynodes.CreateParams{Actor: a.actor, ID: row.id, Payload: row.payload}
		if a.engine.metadataCollector != nil {
			params.Metadata = a.engine.metadataCollector.Collect(ctx)
		}
		node, err := meta.Create(ctx, store, params)
		if err != nil {
			return err
		}
		a.written = append(a.written, node)
	}
	return nil
}
