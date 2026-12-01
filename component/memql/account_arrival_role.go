package memql

// account_arrival_role.go -- A PERSON WHO ARRIVES WITH A ROLE THAT NAMES THEIR
// CLIENT ACCOUNT IS PLACED IN IT AT ARRIVAL (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 4: "A person whose role is scoped to one client is placed in that
// client's account, which their role already names"; Task FX1, E2's concern 4).
//
// Step 4 admits a new person who arrives with no invitation only when
// something places them (app/groups_placement.go, arrivalPlaced): a role that
// is primary staff by rule, or a domain join. A directory sign-in whose groups
// map to a role scoped to one client account was neither, so it waited in the
// access-request queue, and nothing would ever place it: the day-one pass
// (account_required.go) places the holders of such roles once, when this
// release first runs, and never again. This file is the arrival's half of that
// placement, with the pass's own rule and writes:
//
//   - AccountOfArrivalRole is the question the arrival check asks before any
//     user row exists: the client account a role places its holder in, by the
//     pass's rule (standingAccountOfRole: the account the role is scoped to,
//     while that account's own group stands; never the primary account; an
//     active account row). It reads the two rows that rule needs straight
//     from the database (authorityRow, never the result cache): the arrival
//     is checked on the identity node, and an account or group archived on a
//     bff a moment ago must already count there.
//   - PlaceArrivalByRole is the placement, made at the first sign-in once the
//     user row exists (the sign-in seams' OnUserProvisioned): placeByRole for
//     that one person, in one transaction under accountAuthorityLock, so the
//     place is the pass's (a Viewer membership the engine writes, origin
//     added, no role and no acting person) and the account's revision
//     advances as the pass advances it (advancePlacedAccountRevision). The
//     writes are announced after the commit, never before.
//
// The question is asked when a link is issued and the placement made when it
// is followed, as for a domain join (magiclink.Issuer.Issue says so): an
// account archived in between leaves that one person in no account, for the
// owner to place as step 4 places everybody else in none.
//
// Nobody else is touched. A role that names no account, or names the primary
// account, reads one row (the person's) and writes nothing, takes no lock, and
// a person with any membership row of the account's own group is not placed
// over it: a removal is the account's decision, as the pass leaves it.
//
// Regression tests: account_arrival_role_db_test.go; the arrival check and the
// first sign-in in app/groups_placement_test.go.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// AccountOfArrivalRole answers the bare id of the client account a person
// holding role would be placed in at arrival, "" for none (the file header).
// A read that fails is an error, never "": the arrival check refuses on it,
// rather than queue somebody the role places or admit somebody it does not.
func (e *MemQLEngine) AccountOfArrivalRole(ctx context.Context, role string) (string, error) {
	held := auth.Role(strings.TrimSpace(role))
	account := BareShortId(auth.RoleAccountScope(held))
	if account == "" || account == primaryAccountBareId() {
		return "", nil
	}
	if e == nil || e.database() == nil {
		return "", errors.New("required_accounts_unavailable: no database")
	}
	db := e.database()
	group, _, err := authorityRow(ctx, db, conceptIdentityGroup, "acct-"+account)
	if err != nil {
		return "", err
	}
	// The pass's own test of whether the role names a standing account, over
	// the one group it needs rather than every group of the directory.
	if standingAccountOfRole(map[string]map[string]any{"acct-" + account: accountRowPayload(group)}, held) != account {
		return "", nil
	}
	row, _, err := authorityRow(ctx, db, conceptAccount, account)
	if err != nil {
		return "", err
	}
	if stringFromAny(accountRowPayload(row)["status"]) != "active" {
		return "", nil
	}
	return account, nil
}

// PlaceArrivalByRole places userID, a person who has just arrived, in the
// client account their stored role names, by the day-one pass's rule and with
// its writes (the file header), and answers that account; "" when nothing was
// written.
func (e *MemQLEngine) PlaceArrivalByRole(ctx context.Context, userID string) (string, error) {
	userID = BareShortId(strings.TrimSpace(userID))
	if userID == "" {
		return "", nil
	}
	if e == nil || e.database() == nil {
		return "", errors.New("required_accounts_unavailable: no database")
	}
	db := e.database()
	// Most arrivals hold a role that names no account: one read of their row
	// answers them, before any lock is taken.
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userID)
	if err != nil {
		return "", err
	}
	if !found || BareShortId(auth.RoleAccountScope(auth.Role(stringFromAny(accountRowPayload(user)["role"])))) == "" {
		return "", nil
	}
	// The bound account access gives its own transactions.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var written []memorynodes.Node
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		// The directory, not the primary account's state: placeByRole reads
		// only the people, groups and memberships, and an arrival must not
		// wait on whether the primary account's row exists yet.
		dir, err := loadAccountDirectory(ctx, tx)
		if err != nil {
			return err
		}
		self := &accountAccessState{users: dir.users, groups: dir.groups, members: dir.members, invitations: dir.invitations, grants: dir.grants}
		out, _, err := e.placeByRole(ctx, tx, self, userID)
		written = out
		return err
	})
	if err != nil {
		return "", err
	}
	e.announceAccountAccessWrites(ctx, "", written)
	for _, node := range written {
		if node.Concept == conceptIdentityGroupMembership {
			return bareAccount(accountRowPayload(memorynodes.MemoryNode{Payload: node.Payload})["accountId"]), nil
		}
	}
	return "", nil
}
