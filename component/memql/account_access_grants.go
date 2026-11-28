package memql

import (
	"context"
	"errors"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
)

// The grant, role and capability writers retain their caller while invoking
// the server-only row writer. Check client delegation on the same connection
// and lock as revocation, covering raw writes and a concurrent transfer.
func validateAccountGrantAppend(ctx context.Context, db bun.IDB, concept string, before, next map[string]any) error {
	ac, _ := auth.AccessFromContext(ctx)
	if !auth.OriginFromContext(ctx).IsInternal() {
		return errors.New("account_grant_managed: use the role and grant management actions")
	}
	if ac == nil || ac.Synthetic {
		return nil
	}
	actor := BareShortId(ac.UserId)
	accounts := map[string]bool{}
	for _, p := range []map[string]any{before, next} {
		if p == nil {
			continue
		}
		switch concept {
		case conceptRbacGrant:
			subject := BareShortId(stringFromAny(p["subjectId"]))
			if p["subjectKind"] == auth.SubjectKindUser && subject == actor {
				return errors.New("grant_self: another person must assign your access")
			}
			if p["subjectKind"] == auth.SubjectKindGroup {
				g, found, err := authorityRow(ctx, db, conceptIdentityGroup, subject)
				if err != nil {
					return err
				}
				if !found {
					return errors.New("grant_unknown_subject: group unavailable")
				}
				accounts[BareShortId(stringFromAny(accountRowPayload(g)["accountId"]))] = true
				m, _, err := authorityRow(ctx, db, conceptIdentityGroupMembership, subject+"-"+actor)
				if err != nil {
					return err
				}
				if accountRowPayload(m)["status"] == "active" {
					return errors.New("grant_self: another manager must grant apps to a group you belong to")
				}
			}
		case "v1:rbac:role":
			accounts[BareShortId(stringFromAny(p["accountId"]))] = true
		case "v1:rbac:capability":
			slug := stringFromAny(p["roleSlug"])
			role, _, err := authorityRow(ctx, db, "v1:rbac:role", slug)
			if err != nil {
				return err
			}
			accounts[BareShortId(stringFromAny(accountRowPayload(role)["accountId"]))] = true
			accounts[BareShortId(auth.RoleAccountScope(auth.Role(slug)))] = true
		}
	}
	for account := range accounts {
		if account == "" || account == "self" {
			continue
		}
		state, err := loadAccountAccess(ctx, db, account)
		if err != nil {
			return err
		}
		if auth.AccountRoleRank(state.role(actor)) < auth.AccountRoleRank(auth.AccountAdmin) {
			return errors.New("client_grant_refused: a manager of this client must authorize the grant")
		}
	}
	return nil
}
