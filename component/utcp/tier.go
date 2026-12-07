package utcp

// Capability-tier gate (UTCP epic #1529 §2-3, Phase 2 #1532) -- "Gate A". A
// coarse, per-deployment switch (MEMQL_UTCP_MODE) deciding which CLASSES of
// operation the server permits at all, orthogonal to the per-construct gate
// ("Gate B": a tool's own gates -- @requiresRank against the person, and a
// person over UTCP is never an agent for @requiresAgentRole, memql#5438 --
// and CanAuthor / CanRunInline for the authoring ops). A call is allowed only
// if the tier enables the op class AND the caller passes the construct gate.
// Both are enforced server-side.

import (
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

// Tier is the per-deployment capability tier set by MEMQL_UTCP_MODE.
type Tier int

const (
	TierSealed    Tier = iota // Tier 1: execute only embedded named constructs
	TierAuthoring             // Tier 2 (default): + define new constructs
	TierInline                // Tier 3: + ad-hoc inline DSL
)

// DefaultTier is the mode a deployment runs in when MEMQL_UTCP_MODE is unset.
const DefaultTier = TierAuthoring

// ParseTier maps MEMQL_UTCP_MODE to a Tier; unknown/empty -> DefaultTier.
func ParseTier(mode string) Tier {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "sealed":
		return TierSealed
	case "inline":
		return TierInline
	default: // "authoring", "", or anything unrecognized
		return DefaultTier
	}
}

func (t Tier) String() string {
	switch t {
	case TierSealed:
		return "sealed"
	case TierInline:
		return "inline"
	default:
		return "authoring"
	}
}

// opClass is the capability class an UTCP operation belongs to.
type opClass int

const (
	classExec   opClass = iota // Tier 1: reflected tools + run_query/mutation/automation
	classAuthor                // Tier 2: define
	classInline                // Tier 3: query (inline) + inline definitions
)

// tierAllows reports whether the tier enables an operation class (Gate A).
func tierAllows(t Tier, c opClass) bool {
	switch c {
	case classExec:
		return true // every tier
	case classAuthor:
		return t == TierAuthoring || t == TierInline
	case classInline:
		return t == TierInline
	}
	return false
}

// DefaultToolTimeout bounds execution of an authenticated HTTP tool call.
const DefaultToolTimeout = 30 * time.Second

// Config carries the UTCP-specific knobs the server enforces: the acting role
// (Gate B), the capability tier (Gate A), and the acting user (the session
// owner that authored constructs are scoped to, Phase 3 #1533).
type Config struct {
	ActingRole string
	ActingUser string
	Tier       Tier

	// ActingWorkScope is the Work destination the session acts in: a
	// deployable's, or "" for MemQL OS. Read once per request from the
	// verified sign-in, like the user and the role, and put on the actor this
	// endpoint builds (Server.withActorEnvelope).
	//
	// This endpoint builds its actor from who and with which role, and for as
	// long as it was not told where, a session for a deployable read and wrote
	// the person's MemQL OS Work through every tool here. component/auth keeps
	// the destination of an actor rebuilt for the signed-in person as well;
	// the endpoint states it anyway, so that what it does is written where it
	// does it and does not rest on a rule in another package.
	ActingWorkScope string

	// AppSessionId names the delegated app session this connection IS, or ""
	// for every other caller (epic memql#5096). Resolved once at session
	// creation from the bearer's own claims -- the class and the credential's
	// label -- so no handler re-derives it and none can be handed one by a
	// caller.
	AppSessionId string

	// ToolTimeout bounds a single tool invocation's engine execution. Zero -> the
	// server applies DefaultToolTimeout. Set from MEMQL_UTCP_TOOL_TIMEOUT.
	ToolTimeout time.Duration
}

// roleCanAuthor / roleCanRunInline bridge the acting-role string to the auth
// capability predicates (Gate B for the define / inline op classes). owner or
// developer only; admin/writer/reader cannot author or run inline.
func roleCanAuthor(role string) bool {
	return auth.CanAuthor(auth.UserContext{Role: auth.Role(role)})
}

func roleCanRunInline(role string) bool {
	return auth.CanRunInline(auth.UserContext{Role: auth.Role(role)})
}

// roleCanPromote reports whether the role may promote a session-authored
// construct into the durable/shared schema. Promotion is OWNER-ONLY (design §5:
// "promotion ... is a separate, higher-privileged action -- owner only"): a
// developer can author + run inline, but only an owner makes a construct
// permanent. This is the higher bar than CanAuthor on purpose.
func roleCanPromote(role string) bool {
	return strings.EqualFold(strings.TrimSpace(role), string(auth.RoleOwner))
}

// authoringGate is Gate A + Gate B for the `define` op (Tier 2): the deployment
// must enable the authoring class AND the role must pass CanAuthor. Returns the
// allow decision plus a typed denial message for the refused case.
func authoringGate(role string, tier Tier) (bool, string) {
	if !tierAllows(tier, classAuthor) {
		return false, "define is not permitted: deployment tier is " + tier.String() + " (set MEMQL_UTCP_MODE=authoring or inline)"
	}
	if !roleCanAuthor(role) {
		return false, "define requires the owner or developer role"
	}
	return true, ""
}

// stageGate is Gate A + Gate B for the `stage` op (epic memql#3928): the
// authoring class must be enabled AND the role must pass CanAuthor.
//
// THE MIDDLE PREDICATE this file did not have. It sits at authoringGate's bar,
// not promoteGate's, and the reason is what the tier is: staging registers
// nothing into the shared registry and broadcasts nothing to any peer, so its
// blast radius is a database row rather than a change to what the cluster runs.
// That is the blast radius `define` already has, made durable -- and a developer
// whose only durable option was `promote` would be pushed toward the act that
// changes what everyone runs.
//
// A third near-identical function rather than a parameterised one, matching the
// two beside it: each bakes in the op name it refuses under, and a refusal that
// named the wrong op would send its reader to the wrong permission.
func stageGate(role string, tier Tier) (bool, string) {
	if !tierAllows(tier, classAuthor) {
		return false, "stage is not permitted: deployment tier is " + tier.String() + " (set MEMQL_UTCP_MODE=authoring or inline)"
	}
	if !roleCanAuthor(role) {
		return false, "stage requires the owner or developer role"
	}
	return true, ""
}

// promoteGate is Gate A + Gate B for the `promote` op: the authoring class must
// be enabled (a sealed deployment promotes nothing) AND the role must be owner.
func promoteGate(role string, tier Tier) (bool, string) {
	if !tierAllows(tier, classAuthor) {
		return false, "promote is not permitted: deployment tier is " + tier.String() + " (set MEMQL_UTCP_MODE=authoring or inline)"
	}
	if !roleCanPromote(role) {
		return false, "promote requires the owner role (developers may author + run inline, but only an owner makes a construct durable)"
	}
	return true, ""
}
