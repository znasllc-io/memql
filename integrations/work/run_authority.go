package work

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// runOwnerActor restores a test session before the first owner-scoped read on
// a receiving replica. An event's owner id is only a hint: it cannot authorize
// a reserved persona. Only the exact run's server-stamped grant can do that.
// Ordinary owners retain the existing borrowed-authority path.
func (i *Integration) runOwnerActor(ctx context.Context, runID, owner string) (context.Context, error) {
	ac, signed := auth.AccessFromContext(ctx)
	scope := ""
	if signed {
		scope = ac.WorkScope
	}
	if resolver, ok := i.engine.(interface {
		WorkRunRecoveryScope(context.Context, string, string) (string, error)
	}); ok && (!signed || auth.IsMaintenancePrincipal(ac)) && owner != "" {
		var err error
		scope, err = resolver.WorkRunRecoveryScope(ctx, runID, owner)
		if err != nil {
			return nil, err
		}
	}
	if !auth.IsRoleTestUser(owner) {
		bound := ownerActor(ctx, owner)
		actor, ok := auth.AccessFromContext(bound)
		if !ok || actor.WorkScope == scope {
			return bound, nil
		}
		copy := *actor
		copy.WorkScope = scope
		// As given: the destination is the run's own, read from its stored
		// row, and "" is MemQL OS on purpose. ContextWithAccess would keep
		// whatever the borrowed owner was standing in instead.
		return auth.ContextWithAccessAsGiven(bound, &copy), nil
	}
	if err := auth.ValidateRoleTestContext(ctx); err != nil {
		return nil, err
	}
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil && !ac.Synthetic &&
		memql.BareShortId(ac.UserId) != memql.BareShortId(owner) {
		return nil, fmt.Errorf("work: cannot restore another person's test authority")
	}
	// This service context is used for one fixed, run-id-scoped read only.
	// It is never returned or passed to compilation, model calls or writes.
	service := auth.ContextWithForwardedAuthority(ctx, auth.ForwardedAuthority{})
	claims := map[string]any{"sub": "system:work:run-authority", "role": "system"}
	service = auth.ContextWithClaims(service, claims)
	service = auth.ContextWithToken(service, &auth.TokenInfo{Subject: "system:work:run-authority", Claims: claims})
	service = auth.ContextWithAccess(service, &auth.AccessContext{
		UserId: "system:work:run-authority", Role: auth.RoleOwner, Synthetic: true, Unranked: true, WorkScope: scope,
	})
	run, err := one(i.store().queryInternal(memql.ContextWithFreshRead(service),
		"query "+call("workRunById", map[string]any{"runId": runID})))
	if err != nil {
		return nil, err
	}
	if run == nil || memql.BareShortId(rowString(run, "ownerUserId")) != memql.BareShortId(owner) {
		return nil, fmt.Errorf("work: run does not belong to the requested test persona")
	}
	if err := auth.ValidateRoleTestContext(ctx); err != nil {
		return nil, err
	}
	grant := rowMap(run, "executionAuthority")
	if rowString(grant, "credentialClass") != auth.RoleTestClass {
		return nil, fmt.Errorf("work: a test persona requires a persisted role-test grant")
	}
	return auth.ContextWithPersistedOwner(memql.ContextWithFreshRead(ctx), rowString(run, "ownerUserId"),
		grant, i.ownerIdentityResolver())
}
