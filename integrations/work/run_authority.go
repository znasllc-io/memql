package work

import (
	"context"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// ownerActorWhereTheRunIs is the run owner's borrowed actor in the destination
// the stored run is kept in, for the cluster's own work on that one run.
//
// WHY. Work is kept apart by destination (MemQL OS, and each installed
// deployable), and a run is read and written only from its own. The engine's
// completion triggers and the kill switch start from an event, on a context
// with no destination, which is MemQL OS; borrowing the owner there reads
// nothing of a run kept in a deployable. So the caller asks the engine where
// the run is kept (MemQLEngine.WorkRowDestination) and acts there.
//
// WHO IT RESOLVES FOR: the cluster acting for itself -- no actor on the
// context, or a synthetic one. A PERSON IS LEFT WHERE THEY ARE: the
// destination a person acts in was decided at sign-in, and the lookup would
// refuse them anyway.
//
// A lookup that fails is returned, never read as "": the empty destination is
// MemQL OS, and a caller handed it for a run it could not place would read the
// owner's MemQL OS work next. An engine with no lookup (a test's fake) gets
// the plain borrow, as before.
//
// runOwnerActor below is the dispatcher's older sibling. It also restores a
// test persona, and it resolves for a detached worker and the maintenance
// principal only; this one is for an engine automation's handler.
//
// Regression tests: work_destination_trigger_test.go.
func (i *Integration) ownerActorWhereTheRunIs(ctx context.Context, runID, owner string) (context.Context, error) {
	bound := ownerActor(ctx, owner)
	if !clusterActs(ctx) {
		return bound, nil
	}
	resolver, ok := i.engine.(interface {
		WorkRowDestination(ctx context.Context, concept, id, owner string) (string, error)
	})
	if !ok || strings.TrimSpace(owner) == "" {
		return bound, nil
	}
	destination, err := resolver.WorkRowDestination(ctx, runConcept, runID, owner)
	if err != nil {
		return nil, err
	}
	return inWorkDestination(bound, destination), nil
}

// clusterActs says the call is the cluster acting for itself and not a person:
// the context carries no actor (a detached worker, a trigger), or a synthetic
// one (an automation's actor, the maintenance principal). Borrowed authority is
// a person's, and is not.
func clusterActs(ctx context.Context) bool {
	ac, signed := auth.AccessFromContext(ctx)
	return !signed || ac == nil || ac.Synthetic
}

// inWorkDestination is ctx's actor acting in a destination the caller has
// READ from a stored row, "" (MemQL OS) included.
func inWorkDestination(ctx context.Context, destination string) context.Context {
	actor, ok := auth.AccessFromContext(ctx)
	if !ok || actor == nil || actor.WorkScope == destination {
		return ctx
	}
	there := *actor
	there.WorkScope = destination
	// As given: the destination is the row's own, and "" is MemQL OS on
	// purpose. ContextWithAccess would keep whatever this actor was standing
	// in instead.
	return auth.ContextWithAccessAsGiven(ctx, &there)
}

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
