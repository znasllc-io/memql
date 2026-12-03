package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type (
	Role string

	UserContext struct {
		ID     string
		Email  string
		Role   Role
		Groups []string
	}
)

const (
	RoleOwner Role = "owner"
	RoleAdmin Role = "admin"
	// RoleDeveloper is engineering power, not admin power (UTCP epic #1529,
	// Phase 2 #1532): it can author constructs + run inline DSL + write data,
	// but CANNOT manage users/identities (that stays admin/owner). owner is a
	// superset of developer; admin gains neither authoring nor inline.
	//
	// ONE EXCEPTION, AND IT IS ADMISSION RATHER THAN MANAGEMENT (memql#4917):
	// developer holds create-on-admission (CanAdmitPeople), so it may issue
	// and revoke user invitations and enrolment links, and read the user list.
	// It holds no create, update or delete on `principal`, so it still cannot
	// edit, re-role, suspend or remove an account -- including one it invited.
	RoleDeveloper Role = "developer"
	RoleWriter    Role = "writer"
	RoleReader    Role = "reader"
)

// ValidRoles returns all valid role values.
func ValidRoles() []Role {
	return []Role{RoleOwner, RoleAdmin, RoleDeveloper, RoleWriter, RoleReader}
}

// RoleLevel returns the numeric privilege level for a role.
// Lower values indicate higher privilege: owner=0, admin=1, writer=2, reader=3.
//
// E1.5 (memql#2073): this legacy level is DERIVED from the DSL-aligned rank
// model (rbac_model.go: roleRank, where HIGHER == more privileged) so there is
// one source of truth. The mapping preserves the historical levels exactly:
// owner=0, admin/developer=1 (the privileged tier -- different power axes,
// same delegation-capping level), writer=2, reader=3.
//
// IT IS A FOUR-VALUE SCALE AND EVERY CUSTOM ROLE COLLAPSES INTO ITS BOTTOM RUNG
// (epic memql#5166). That is why RoleAtMost, the delegation resolver and the
// createDelegation guard stopped reading it: two custom rungs 100 apart tied at
// 3, so a ceiling could not narrow and a ceiling that outranked its delegator
// looked least-privileged. Compare auth.RoleRank instead, which resolves a
// custom rung through the catalog. What is left here reads the scale for a
// COARSE tier question -- "is this caller above the admin band" -- where the
// collapse is the answer rather than a loss.
func RoleLevel(r Role) int {
	switch roleRank(r) {
	case rankOwner:
		return 0
	case rankAdmin, rankDeveloper:
		return 1
	case rankUser:
		return 2
	default:
		// reader (viewer tier) + unknown roles: least privileged.
		return 3
	}
}

// RoleAtMost returns the more restrictive of two roles. Used to cap an agent's
// effective role to the delegation ceiling.
//
// COMPARES RANKS THROUGH THE CATALOG (epic memql#5166, section C), because
// RoleLevel is a four-value scale and every custom role collapses into its
// bottom rung -- so two custom rungs 100 apart tied, and the identity won
// whichever way round the ceiling was written. A ceiling that cannot narrow is
// not a ceiling.
//
// AND IT NEVER WIDENS PEOPLE-AUTHORITY, which is the clause the bare rank
// comparison needs and does not have. developer ranks 300 above admin's 200, so
// by rank alone admin is "more restrictive" and a developer-delegated agent
// with an admin ceiling would be capped AT admin -- gaining create, update and
// delete on `principal`, which its delegator does not hold. Capping is supposed
// to take authority away; on that one pair the arithmetic hands it over.
//
// The old RoleLevel comparison got that pair right by accident: admin and
// developer tie at level 1, and a tie returned the identity. Preserving the
// answer deliberately is what this clause is for.
func RoleAtMost(identity, ceiling Role) Role {
	if roleRank(ceiling) >= roleRank(identity) {
		return identity
	}
	if GrantsPrincipalAuthorityBeyond(identity, ceiling) {
		return identity
	}
	return ceiling
}

// ScopeAllows checks if a set of delegation scopes permits a given operation.
// An empty scope set means all operations are allowed.
// Scopes support glob-style matching with * wildcards:
//
//	"query:*"              matches any query operation
//	"mutation:cognition.*" matches any cognition mutation
//	"*"                    matches everything
func ScopeAllows(scopes []string, operation string) bool {
	if len(scopes) == 0 {
		return true
	}

	for _, scope := range scopes {
		if scopeMatches(scope, operation) {
			return true
		}
	}
	return false
}

// scopeMatches checks if a single scope pattern matches an operation.
func scopeMatches(pattern, operation string) bool {
	if pattern == "*" {
		return true
	}

	if !strings.Contains(pattern, "*") {
		return pattern == operation
	}

	// Handle trailing wildcard: "query:*" matches "query:activeAgents"
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(operation, prefix)
	}

	return false
}

// EffectiveRole returns the role an agent effectively operates under,
// considering the delegation ceiling and the delegating identity's role.
func EffectiveRole(dc *DelegationContext) Role {
	if dc == nil {
		return RoleReader
	}

	identityRole := Role(dc.DelegatingIdentity.Role)
	if !isValidRole(identityRole) {
		identityRole = RoleReader
	}

	return RoleAtMost(identityRole, dc.RoleCeiling)
}

// IsDelegationExpired returns true if the delegation has a non-zero expiry
// that is in the past.
func IsDelegationExpired(dc *DelegationContext) bool {
	if dc == nil {
		return true
	}
	if dc.ExpiresAt.IsZero() {
		return false // Persistent delegation
	}
	return time.Now().After(dc.ExpiresAt)
}

// UserFromContext extracts the authenticated user from the request context.
func UserFromContext(ctx context.Context) (UserContext, bool) {
	claims, ok := ClaimsFromContext(ctx)
	if !ok {
		return UserContext{}, false
	}

	id := stringClaimRBAC(claims, "sub")
	if id == "" {
		// Fall back to email when subject is missing. Authorizer always provides
		// an email claim for authenticated users and it remains stable per user.
		id = stringClaimRBAC(claims, "email")
	}
	if id == "" {
		return UserContext{}, false
	}

	role := resolveRoleFromClaims(claims)
	groups := extractGroupsFromClaims(claims)

	user := UserContext{
		ID:     id,
		Email:  stringClaimRBAC(claims, "email"),
		Role:   Role(role),
		Groups: groups,
	}

	// When delegation context is present, cap the effective role to the
	// delegation ceiling so delegated agents cannot exceed their grant.
	if dc, ok := DelegationFromContext(ctx); ok && !IsDelegationExpired(dc) {
		user.Role = EffectiveRole(dc)
	}

	return user, true
}

// IsOwner returns true if the user has the owner role.
func IsOwner(u UserContext) bool {
	return u.Role == RoleOwner
}

// IsAdmin returns true if the user has the admin role.
func IsAdmin(u UserContext) bool {
	return u.Role == RoleAdmin
}

// IsWriter returns true if the user has the writer role.
func IsWriter(u UserContext) bool {
	return u.Role == RoleWriter
}

// IsReader returns true if the user has the reader role.
func IsReader(u UserContext) bool {
	return u.Role == RoleReader
}

// IsPrivilegedUser returns true when the user holds user-management
// authority. This is used to determine access to privileged features like the
// System assistant. E1.5 (memql#2073): "privileged" == the create-on-principal
// capability: owner, admin and, from 2026-11-25, developer (design record
// 2026-11-25, developer access).
func IsPrivilegedUser(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "principal")
}

// AtLeastAdmin is the user-management gate == the create-on-principal
// capability: owner, developer and admin. Developer joined on 2026-11-25
// (design record, developer access); who a caller may act ON is the rank
// tree's question (GovernPrincipal), not this gate's.
func AtLeastAdmin(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "principal")
}

// CanAdmitPeople reports whether the caller may hand somebody a credential
// that admits them to this cluster: a user invitation or an enrolment link.
// == the create-on-admission capability (owner, admin, developer).
//
// WHY THIS IS NOT AtLeastAdmin. It was, and that was the whole of the bug: a
// developer helping an owner stand a cluster up could not invite anybody,
// because the single owner/admin gate on the identity-admin surface covers
// fourteen operations at once. Widening THAT gate would have handed developers
// role changes, suspensions, token revocation and recovery-key rotation along
// with the invite they actually needed.
//
// WHY IT IS NOT AtLeastDeveloper EITHER, which admits exactly the same three
// roles today and would have been one word. That predicate is the
// execute-on-deployment grant -- "may cut and ship a version". Reusing it here
// would make one capability answer two unrelated policy questions, so a
// cluster that later wants a role which deploys but does not invite (or the
// reverse) could not say so, and whichever gate moved first would silently
// move the other. Two questions, two capabilities.
//
// REVOKING RIDES THE SAME GRANT rather than a separate delete-on-admission.
// An issuer who cannot take back a link sent to the wrong address is worse
// than one who can, and no policy anybody has asked for distinguishes them.
func CanAdmitPeople(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "admission")
}

// AtLeastDeveloper returns true if the user has owner, admin, or developer
// role. This is the deploy-action gate for cutting versions + deploying
// (memql#1876): engineering power (developer) plus the two admin tiers can
// ship, while writer/reader stay read-only. Rollback is owner-only
// (component/deploycontrol authorizeOwner). E1.5: the gate == the
// execute-on-deployment capability (owner/developer/admin).
func AtLeastDeveloper(u UserContext) bool {
	return roleHasCapability(u.Role, "execute", "deployment")
}

// CanWrite returns true if the user has owner, admin, developer, or writer
// role. Readers cannot write. E1.5: == the create-on-data capability (the
// read/write data plane); reader (viewer tier) lacks it.
func CanWrite(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "data")
}

// CanAuthor reports whether the user may author DSL constructs (the UTCP
// `define` op, Tier 2). Engineering power: owner or developer only -- admin
// does NOT gain authoring (#1529 §4). E1.5: == the create-on-construct
// capability.
func CanAuthor(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "construct")
}

// CanRunInline reports whether the user may run ad-hoc inline DSL (the UTCP
// `query` op + inline definitions, Tier 3). owner or developer only. E1.5: ==
// the execute-on-construct capability.
func CanRunInline(u UserContext) bool {
	return roleHasCapability(u.Role, "execute", "construct")
}

// CanRead returns true if the user has any valid role. All five slugs can
// read. E1.5: == the read-on-data capability, which every valid role holds.
func CanRead(u UserContext) bool {
	return roleHasCapability(u.Role, "read", "data")
}

// CanCreateAgent returns true if the user can create agents (owner,
// developer or admin). E1.5: == the create-on-agent capability.
func CanCreateAgent(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "agent")
}

// CanManageGroup returns true if the user can manage groups (owner,
// developer or admin). E1.5: == the create-on-group capability.
func CanManageGroup(u UserContext) bool {
	return roleHasCapability(u.Role, "create", "group")
}

// CanViewUser returns true if the caller can view the target user.
// Owner sees everyone. Admin and developer see everyone except owners.
// Writers and readers see only themselves (user management is not their
// concern).
//
// E1.5 (memql#2073): expressed via the model -- a caller may view a target if
// they're the same user, OR they hold read-on-principal AND can reach the
// target's rank. read-on-principal is held by owner/developer/admin in the DSL
// model; the prior behavior restricted *viewing other users* to owner/admin
// (developer was never wired into CanViewUser callers for cross-user reads),
// so the management-authority gate (create-on-principal == owner/admin) is the
// faithful reproduction here. The owner-target carve-out (admin can't see
// other owners) falls out of the rank rule: admin (200) cannot out-rank an
// owner (400). A conformance test pins the full truth table.
func CanViewUser(caller, target UserContext) bool {
	if caller.ID != "" && caller.ID == target.ID {
		return true
	}
	if !roleHasCapability(caller.Role, "read", "principal") || !roleHasCapability(caller.Role, "create", "principal") {
		// Only user-managers (they hold read AND create on the principal
		// resource: owner, developer, admin) may view OTHER users.
		// writer/reader: self only.
		return false
	}
	// owner sees everyone; admin sees everyone except other owners.
	return caller.Role == RoleOwner || target.Role != RoleOwner
}

// CanManageUser returns true if the caller can manage the target user.
// Owners manage everyone (except they cannot manage other owners, preventing
// mutual-demotion lockout). Admins manage writers and readers. Writers and
// readers have no management authority beyond themselves.
//
// E1.5 (memql#2073): expressed via the model. The caller must hold
// update-on-principal (user-management authority == owner/admin); then the
// relational rule is "self OR out-rank the target", with the owner-can't-
// manage-other-owner lockout carve-out preserved explicitly (it differs from
// the E1.3 GovernPrincipal owner-manages-owner rule precisely because this
// legacy helper prevents mutual owner demotion; #2074 reconciles enforcement).
// A conformance test pins the full truth table against the prior implementation.
func CanManageUser(caller, target UserContext) bool {
	// Owner mutual-demotion lockout: an owner cannot manage ANOTHER owner.
	if caller.Role == RoleOwner && target.Role == RoleOwner && caller.ID != target.ID {
		return false
	}

	if caller.ID != "" && caller.ID == target.ID {
		return true
	}

	if !roleHasCapability(caller.Role, "update", "principal") {
		return false // not a user-manager (writer/reader): self only.
	}
	// owner manages everyone (modulo the owner-owner lockout handled above);
	// developer and admin manage a VALID target they strictly out-rank.
	// The IsValidRole guard preserves the prior behavior where admin manages
	// only the writer/reader slugs -- an unknown/invalid target slug is not
	// manageable (it isn't a real principal in the role model).
	if caller.Role == RoleOwner {
		return true
	}
	return IsValidRole(target.Role) && roleRank(caller.Role) > roleRank(target.Role)
}

// CanDeleteUser returns true if the caller can delete the target user.
func CanDeleteUser(caller, target UserContext) bool {
	if !CanManageUser(caller, target) {
		return false
	}

	if caller.Role == RoleOwner && caller.ID == target.ID {
		return false
	}

	return true
}

// Unauthorized writes an HTTP 401 Unauthorized response.
func Unauthorized(w http.ResponseWriter) {
	if w == nil {
		return
	}
	http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
}

// Forbidden writes an HTTP 403 Forbidden response.
func Forbidden(w http.ResponseWriter) {
	if w == nil {
		return
	}
	http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
}

func stringClaimRBAC(claims map[string]any, key string) string {
	if claims == nil {
		return ""
	}

	value, ok := claims[key]
	if !ok {
		return ""
	}

	return strings.TrimSpace(fmt.Sprint(value))
}

func normalizeRole(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// migrateRole maps legacy role values to the current role system
// (owner / admin / developer / writer / reader).
//
// Mapping rationale:
//   - developer: now a FIRST-CLASS role (#1532) -- no longer migrated to
//     admin; it passes through unchanged.
//   - manager: retired middle-band role, map to writer (keeps write access
//     but drops the ill-defined user-management authority).
//   - user: retired default role, map to reader (view-only).
//   - advocate / member / guest: early experimental labels, all mapped to
//     the most restrictive role (reader).
func migrateRole(role string) string {
	switch role {
	case "manager":
		return "writer"
	case "user":
		return "reader"
	case "advocate", "member", "guest":
		return "reader"
	default:
		return role
	}
}

// IsValidRole reports whether a slug names a role this cluster can assign: an
// ACTIVE catalog slug, or one of its aliases (epic memql#5166, D3).
//
// It used to be a five-value switch, and that switch was the reason a custom
// role could be created, could rank, and could not be assigned to anybody: the
// two seams that write a role (SetUserRole and invitation issue) both validate
// through here, so a slug the catalog carried and this function did not was
// refused at the point of use.
//
// A DSL enum cannot name a row, which is why this is Go rather than an enum on
// v1:identity:user.role. The compiled five answer when NO catalog is installed
// -- a first boot, a node whose database is unreachable -- so sign-in and the
// identity gates keep working on a cluster whose catalog has not seeded yet.
func IsValidRole(role Role) bool {
	if assignable, answered := catalogAssignable(string(role)); answered {
		return assignable
	}
	switch Role(normalizeSlug(string(role))) {
	case RoleOwner, RoleAdmin, RoleDeveloper, RoleWriter, RoleReader:
		return true
	default:
		return false
	}
}

// isValidRole is an unexported alias kept for backward compatibility within this package.
func isValidRole(role Role) bool {
	return IsValidRole(role)
}

func resolveRoleFromClaims(claims map[string]any) Role {
	if claims == nil {
		return RoleReader
	}

	candidate := normalizeRole(stringClaimRBAC(claims, "role"))
	if candidate == "" {
		candidate = extractRoleFromRolesClaim(claims)
	}

	// Migrate legacy role values
	candidate = migrateRole(candidate)

	role := Role(candidate)
	if !isValidRole(role) {
		return RoleReader
	}
	return role
}

func extractRoleFromRolesClaim(claims map[string]any) string {
	raw, ok := claims["roles"]
	if !ok || raw == nil {
		return ""
	}

	switch typed := raw.(type) {
	case []string:
		for _, entry := range typed {
			if normalized := normalizeRole(entry); normalized != "" {
				return normalized
			}
		}
	case []any:
		for _, entry := range typed {
			if str, ok := entry.(string); ok {
				if normalized := normalizeRole(str); normalized != "" {
					return normalized
				}
			}
		}
	case string:
		for _, entry := range strings.Fields(typed) {
			if normalized := normalizeRole(entry); normalized != "" {
				return normalized
			}
		}
	}

	return ""
}

// extractGroupsFromClaims reads the groups claim from JWT claims.
func extractGroupsFromClaims(claims map[string]any) []string {
	if claims == nil {
		return nil
	}

	raw, ok := claims["groups"]
	if !ok || raw == nil {
		return nil
	}

	switch typed := raw.(type) {
	case []string:
		return typed
	case []any:
		result := make([]string, 0, len(typed))
		for _, entry := range typed {
			if str, ok := entry.(string); ok {
				result = append(result, str)
			}
		}
		return result
	}

	return nil
}
