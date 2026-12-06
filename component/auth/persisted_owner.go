package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrPersistedWorkAuthorityExpired: a run's recorded badge or role-test grant
// has passed its expiry, so no replica can restore its owner any more. For a
// role-test persona that is permanent -- nothing may act as one without its
// live session -- which is how a sweep tells a stranded run from a failure
// worth retrying (integrations/work/authority_notes.go).
var ErrPersistedWorkAuthorityExpired = errors.New("auth: persisted work authority expired")

type executionAuthorityKey struct{}
type executionAuthorityStamp struct {
	authority ForwardedAuthority
	err       error
}

// ContextWithExecutionAuthority carries the stream's current, post-rotation
// credential stamp to durable intake. A refusal is preserved for that intake;
// ordinary reads do not acquire an unrelated forwarding requirement.
func ContextWithExecutionAuthority(ctx context.Context, authority ForwardedAuthority, err error) context.Context {
	return context.WithValue(ctx, executionAuthorityKey{}, executionAuthorityStamp{authority, err})
}

// CaptureExecutionAuthority records only a ceiling, never a bearer credential.
// This value is stamped by intake, outside the user-controlled goal input.
func CaptureExecutionAuthority(ctx context.Context) (map[string]any, error) {
	access, ok := AccessFromContext(ctx)
	if !ok || access == nil || access.Synthetic || access.Unranked || !IsValidRole(access.Role) {
		return nil, fmt.Errorf("work requires a resolved user authority")
	}
	class, expiry := ForwardedClassUser, time.Time{}
	forwarded, present := ForwardedAuthorityFromContext(ctx)
	if stamp, ok := ctx.Value(executionAuthorityKey{}).(executionAuthorityStamp); ok {
		if stamp.err != nil {
			return nil, fmt.Errorf("work credential authority is unavailable: %w", stamp.err)
		}
		forwarded, present = stamp.authority, true
	}
	if present {
		verified, err := VerifyForwardedAuthority(forwarded, time.Now())
		if err != nil || verified.UserId != access.UserId || verified.Role != access.Role || verified.WorkScope != access.WorkScope {
			return nil, fmt.Errorf("work caller authority does not match its forwarding assertion")
		}
		class, expiry = forwarded.CredentialClass, forwarded.ExpiresAt
	}
	if class != ForwardedClassUser && class != ForwardedClassBadge && class != ForwardedClassPat && class != RoleTestClass {
		return nil, fmt.Errorf("work requires a user, personal token, badge or role-test authority")
	}
	result := map[string]any{"roleCeiling": string(access.Role), "credentialClass": class}
	if access.WorkScope != "" {
		result["workScope"] = access.WorkScope
	}
	if class == RoleTestClass {
		result["roleTestSessionId"] = forwarded.RoleTestSessionID
	}
	if !expiry.IsZero() {
		result["expiresAt"] = expiry.UTC().Format(time.RFC3339Nano)
	}
	return result, nil
}

// ContextWithPersistedOwner restores an authorized journal's owner on a new
// replica. A recorded ceiling can only narrow the CURRENT stored role. Neither
// a maintenance parent nor a model-supplied input lends authority. Restricted
// badge grants keep their expiry and ceiling across the durable hop.
func ContextWithPersistedOwner(ctx context.Context, ownerUserId string, grant map[string]any, resolver *IdentityResolver) (context.Context, error) {
	owner := strings.TrimSpace(ownerUserId)
	if owner == "" {
		return nil, fmt.Errorf("auth: a persisted owner is required to assert forwarded authority")
	}
	// Work without a captured interactive grant (including background
	// responsibilities) has only a writer-scoped assertion. It must never
	// acquire owner authority just because its owner holds that role.
	access := &AccessContext{UserId: owner, Role: RoleWriter}
	parent, _ := AccessFromContext(ctx)
	// The same person in either spelling of their id: a sign-in says the
	// canonical one, a stored row may say the bare one. Compared as strings
	// the two were different people, the destination check below was
	// skipped, and a deployable's session was handed a context for work
	// recorded in MemQL OS
	// (TestARestoredOwnerIsHeldToTheCallersDestinationInEitherSpelling).
	if parent != nil && bareUserId(parent.UserId) == bareUserId(owner) && !parent.Synthetic {
		access.WorkScope = parent.WorkScope
		if len(grant) != 0 {
			scope, _ := grant["workScope"].(string)
			if scope != parent.WorkScope {
				return nil, fmt.Errorf("auth: persisted work destination differs from caller")
			}
		}
	}
	class, ceiling, expires := ForwardedClassUser, Role(""), time.Time{}
	if len(grant) != 0 {
		storedCeiling, _ := grant["roleCeiling"].(string)
		class, _ = grant["credentialClass"].(string)
		if !IsValidRole(Role(storedCeiling)) || (class != ForwardedClassUser && class != ForwardedClassBadge && class != ForwardedClassPat && class != RoleTestClass) {
			return nil, fmt.Errorf("auth: invalid persisted work authority")
		}
		if class == ForwardedClassBadge || class == RoleTestClass {
			value, _ := grant["expiresAt"].(string)
			var err error
			expires, err = time.Parse(time.RFC3339Nano, value)
			if err != nil || !time.Now().Before(expires) {
				return nil, ErrPersistedWorkAuthorityExpired
			}
			if class == ForwardedClassBadge {
				ceiling = Role(storedCeiling)
			}
		}
		var err error
		access, err = resolver.LoadFromClaims(ctx, map[string]any{"sub": owner})
		if err != nil {
			return nil, fmt.Errorf("auth: cannot resolve work owner: %w", err)
		}
		if !IsValidRole(access.Role) {
			return nil, fmt.Errorf("auth: work owner has no valid role")
		}
		access.Role = RoleAtMost(access.Role, Role(storedCeiling))
		access.WorkScope, _ = grant["workScope"].(string)
		if class == RoleTestClass {
			access.RoleTestSessionID, _ = grant["roleTestSessionId"].(string)
		}
	}
	now := time.Now()
	authority, err := ForwardedAuthorityForUser(access, class, ceiling, expires, now)
	if err != nil {
		return nil, err
	}
	verified, err := VerifyForwardedAuthority(authority, now)
	if err != nil {
		return nil, err
	}
	// Without a grant the writer role above is a STAND-IN, never the owner's
	// resolved rung, and the actor says so (AccessContext.RoleStandIn): a
	// tool's @requiresRank asks how senior the person is, and "writer" would
	// answer that wrongly in both directions (memql#5438). With a grant the
	// role IS a resolution -- the owner's current role under the recorded
	// ceiling -- and stands as it is.
	verified.RoleStandIn = len(grant) == 0
	bound := BindForwardedContext(ctx, authority.Principal().Claims, verified, authority)
	if err := ValidateRoleTestContext(bound); err != nil {
		return nil, err
	}
	// Every context this function hands back carries the mark, whatever grant
	// it was restored from: the assertion alone cannot tell it from a person's
	// own forwarded session.
	return context.WithValue(bound, restoredWorkKey{}, true), nil
}

// QueryRunnerFunc adapts an engine's shaped result without introducing a
// dependency from auth back onto the engine.
type QueryRunnerFunc func(context.Context, string) (any, error)

func (f QueryRunnerFunc) ExecuteShaped(ctx context.Context, query string) (any, error) {
	return f(ctx, query)
}

// restoredWorkKey marks a context ContextWithPersistedOwner rebuilt: work carried
// on later for a person, under an assertion that looks like their own. Local to
// this node and never sent; the assertion and what is signed are unchanged.
type restoredWorkKey struct{}

// restoredWork reports whether ctx was rebuilt from a persisted owner, so a gate
// that needs the person themselves (RequirePersonSession) can refuse it.
func restoredWork(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(restoredWorkKey{}).(bool)
	return marked
}
