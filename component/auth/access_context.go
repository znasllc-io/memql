package auth

import (
	"context"
	"strings"
)

// AccessContext is the resolved authorization state for a single gRPC
// stream. It is built once when the middleware sees the first request
// on a connection (after the identity-issued JWT has been validated)
// and attached to every subsequent ctx on that stream.
//
//	UserId         v1:identity:user.id
//	PrimaryEmail   denormalized from the user record
//	DisplayName    denormalized from the user record, alongside the email
//	Role           cluster-wide role (owner / admin / developer / writer / reader)
//	IdentityId     which v1:identity:identity the caller authenticated with
//
// Per-row authorization (see docs/public/operate/auth/per-row-authz-audit.md) is the
// only gate post-#56; the partition-ACL dimension that previously
// lived here was retired in phase 4.
//
// DISPLAYNAME IS NOT AN AUTHORIZATION INPUT and nothing may branch on it.
// It rides here because it comes off the same user row PrimaryEmail does,
// on a read that has already happened -- fetching it separately would be a
// second query for a field the first one returned (memql#4317). It is not
// projected by the actor envelope (`actor.*` in the DSL) for that reason:
// a name is presentation, and adding it to the envelope would invite a
// filter to key on one.
type AccessContext struct {
	// WorkScope identifies the signed-in deployable and its sandbox or production destination.
	WorkScope string
	// badgeCredential marks an actor resolved from a verified shared-terminal
	// badge, direct or forwarded. Its Role already carries the terminal's
	// ceiling, so the role says what the session may do and not who the person
	// is: a gate that asks about the PERSON (the client boundary's "is this
	// primary staff") reads the stored role instead, and counts this Role as
	// well only when it is an operator's and no stand-in (neither Unranked nor
	// RoleStandIn), so a ceiling at operator rank is never an escape from the
	// boundary for somebody whose row no longer says so. It is a field of the
	// actor so that it survives a stream's credential rotation and the
	// subscription checks that keep only the AccessContext. Unexported: only
	// this package's resolvers and its forwarded-assertion verifier set it.
	// Read through BadgeCredential.
	badgeCredential bool
	// signIn is the mark IdentityResolver.LoadFromClaims leaves on the actor
	// it built for a person's sign-in: whom it resolved, and the role it read
	// off their user row, before a badge's ceiling clamped Role. It is how
	// RoleIsOwnSession knows that the Role on this actor is the person's own.
	// RequirePersonSession proves only that the call carries a sign-in naming
	// the actor's id, and server code builds actors for the request's own
	// caller over that sign-in: the durable authoring writes put
	// `&AccessContext{UserId: owner, Role: RoleWriter}` on the caller's stream
	// context.
	//
	// Only LoadFromClaims sets it, and it is unexported, so an actor built
	// any other way carries none and is never taken for a person's own
	// session. That covers a struct literal anywhere outside this package, so
	// a constructor written that way later is covered without a change.
	// FallbackFromClaims does not set it, because its role is the token's
	// claim. VerifyForwardedAuthority does not either: an assertion is built
	// from the origin node's actor, and a writer the server built there
	// travels as an ordinary user. A value copy keeps the mark, which is why
	// RoleIsOwnSession also requires it to name the actor's own UserId and
	// Role: a copy whose UserId or Role was changed stops matching.
	//
	// It grants nothing. RoleIsFromSignIn is its only reader, for
	// RoleIsOwnSession and for a caller that holds the actor alone; nothing
	// outside this package can set it, and CarryOwnSession carries the actor,
	// never a mark of its own making.
	signIn            signInMark
	RoleTestSessionID string

	UserId       string
	PrimaryEmail string
	DisplayName  string
	Role         Role
	IdentityId   string

	// ConnectorName is set ONLY on a connector actor (D4,
	// connector_actor.go): the name a mirror's @origin or an origin's
	// @mirroredTo has to match for row admission to let this writer
	// through. Empty on every actor built from a request, and there is
	// no request shape that sets it -- ConnectorActor is the only
	// constructor.
	//
	// It is a Go field and NOT part of the DSL actor envelope. The
	// envelope's field set is closed (actor.userId / role / identityId /
	// isClusterOwner / primaryEmail / now) and is an authoring surface;
	// widening it would let a filter or a spec branch on which
	// connector is writing, which is a rule that belongs in one place
	// -- the concept's own declaration -- rather than restated per
	// construct.
	ConnectorName string

	// IsAnonymous is set ONLY on the anonymous actor (D4,
	// anonymous_actor.go): the caller with no identity that a
	// public-reads-enabled bridge admits, and that row admission lets
	// through to @rowAuthz(public) concepts and to nothing else.
	//
	// It is a distinct FLAG rather than a role comparison because both
	// halves have to agree for the actor to count as anonymous -- a
	// malformed one must deny, and a single field cannot express that.
	// AnonymousActor is the only constructor, and no request shape sets it:
	// a missing or malformed credential is REFUSED, never degraded into
	// this.
	//
	// Like ConnectorName it is a Go field and NOT part of the DSL actor
	// envelope. The envelope's field set is closed and is an authoring
	// surface; a filter that branched on "is the caller anonymous" would be
	// restating, per construct, the rule the concept's own @rowAuthz(public)
	// declaration already makes once.
	IsAnonymous bool

	// Unranked marks an actor the RANK RULES DO NOT GOVERN (epic
	// memql#4832, D4). Rank-visible reads and rank-strict writes are
	// statements about PRINCIPALS -- people holding a rung on the role
	// ladder -- and the cluster's own characterised identities hold no
	// rung: MaintenanceActor, the seed materializer, an automation's
	// system actor, and borrowed authority via ContextWithUserActor.
	//
	// WITHOUT THIS, EVERY RETENTION SWEEP AND BOOT SEED BECOMES A
	// PEER-WRITE AND STOPS -- and a sweep that retires nothing looks
	// exactly like a sweep with nothing to retire, which is why D4 is
	// stated in the design rather than left to be discovered.
	//
	// IT IS AN EXPLICIT FLAG BECAUSE THERE IS NOTHING ELSE HONEST TO READ.
	// The maintenance actor and the seed materializer both carry
	// RoleOwner, so a role check cannot tell them from a real operator;
	// their synthetic `system:` UserId prefix CAN, and this tree forbids
	// that in as many words -- "the prefix exists so a log line is
	// legible; it is not a protocol, and inferring an authorization
	// decision from a string shape is how a value somebody can influence
	// becomes a permission" (anonymous_actor.go). So the constructors say
	// it, once, where the actor is built.
	//
	// It does NOT grant anything. It is read only where the rank rules
	// would otherwise apply, and every other gate -- the owned tier, the
	// cluster-owner escape, internal origin -- answers exactly as before.
	//
	// Like ConnectorName and IsAnonymous it is a Go field and NOT part of
	// the DSL actor envelope, for the same reason: the envelope is a
	// closed authoring surface, and a filter branching on "is the caller a
	// system identity" would restate per construct a rule the engine makes
	// once.
	Unranked bool

	// Synthetic marks an actor that is THE CLUSTER ACTING RATHER THAN A
	// PERSON, and it is a narrower statement than Unranked above.
	//
	// THE TWO ARE NOT THE SAME PROPERTY, and conflating them is a mistake
	// this field exists because of. Unranked says "the rank rules do not
	// govern this actor". Synthetic says "this actor can never be a row's
	// OWNER". All three of MaintenanceActor, the seed materializer and an
	// automation's system actor are both. BORROWED AUTHORITY
	// (ContextWithUserActor) is only the first: its synthetic RoleWriter must
	// not be read as a rung, but its UserId is a real person's, and rows it
	// creates are genuinely theirs.
	//
	// The failure that separated them: undoNonPrincipalOwnerStamp keyed on
	// Unranked and blanked `ownerUserId` on every row written through
	// borrowed authority -- the worker's delegation policy, an app session --
	// leaving them owned by nobody. Three db-gated tests caught it; no unit
	// test could, because the stamp only happens on a real write.
	//
	// Set by the three synthetic constructors and by nothing a request can
	// reach, exactly like ConnectorName and IsAnonymous above.
	Synthetic bool

	// RoleStandIn marks an actor whose Role is a STAND-IN rather than the
	// person's own rung: borrowed authority (ContextWithUserActor), which
	// asserts writer for whoever it borrows, and work restored without a
	// captured interactive grant (ContextWithPersistedOwner), which asserts
	// writer for its owner whatever they hold.
	//
	// The role keeps its job -- it bounds what the work may do to rows -- but
	// it says nothing about how senior the person is. So a gate that asks
	// THAT question reads the person instead: a tool's @requiresRank
	// (component/memql/tool_gate.go, memql#5438), which judged an agent acting
	// for a READER as a writer and one acting for an ADMIN as a writer too.
	//
	// It grants nothing, and every other gate reads Role exactly as before.
	// It is PROCESS-LOCAL: ForwardedAuthority has no such field, so a node
	// that re-binds this actor from a mesh hop sees an ordinary writer. No
	// tool loop runs on the far side of one -- a work step runs its agent turn
	// on the node that restored the owner (integrations/agents/agent_turn.go)
	// -- and a hop that ever carried one would need the field on the wire.
	RoleStandIn bool

	// minted is the mark only this package's automation constructors set:
	// which of the engine's own automations this actor was minted for, and as
	// what (MaintenanceActor, AutomationActor). It is unexported, so an actor
	// a caller builds field by field, or decodes from the wire, carries none --
	// and a decision made on it is made on the constructor that granted it,
	// never on the text of the UserId, which anybody can spell.
	minted mintedAutomation
}

// signInMark is AccessContext.signIn: the subject a sign-in resolved and the
// role read off their user row for it. Both are compared with the actor that
// carries the mark (RoleIsOwnSession).
type signInMark struct {
	subject string
	role    Role
}

// mintedAutomation is AccessContext.minted.
type mintedAutomation struct {
	kind       mintedKind
	automation string
}

type mintedKind uint8

const (
	mintedNone mintedKind = iota
	// mintedMaintenance: the maintenance principal of a listed engine
	// automation (MaintenanceActor).
	mintedMaintenance
	// mintedEngineAutomation: the ordinary actor of an automation of the
	// engine's own tree (AutomationActor).
	mintedEngineAutomation
)

// AccessContextKey is the context key for AccessContext values.
const AccessContextKey contextKey = "accessContext"

// AccessFromContext extracts the AccessContext attached by the auth
// middleware. Returns nil/false if no context has been set -- callers
// should fail closed in that case.
func AccessFromContext(ctx context.Context) (*AccessContext, bool) {
	if ctx == nil {
		return nil, false
	}
	ac, ok := ctx.Value(AccessContextKey).(*AccessContext)
	return ac, ok && ac != nil
}

// ContextWithAccess returns a new context carrying the given
// AccessContext.
//
// IT ADDS ONE THING TO THE ACTOR IT IS HANDED: the Work destination, when the
// actor names none and is built for a person who already acts in one on this
// context (keptWorkScope).
//
// A session for a deployable reads and writes that deployable's Work and no
// other, and the destination rides on the actor. Server code replaces the
// actor constantly, and it builds the replacement from the two things it
// knows, who and with which role: the tools endpoint from the token's subject,
// the durable authoring writes as `&AccessContext{UserId: owner, Role:
// RoleWriter}` on the caller's stream. Each of those is an actor with no
// destination, and no destination is MemQL OS. So a person's deployable
// session read and wrote their MemQL OS work through every such place, and a
// place written tomorrow would have done it again. This is where all of them
// pass, so this is where the destination is kept.
//
// WHAT IT DOES NOT DO, each for a reason:
//
//   - It never changes the struct it was handed. A caller may share one actor
//     between requests; the kept destination goes on a copy.
//   - It gives nothing to a different principal. The cluster acting for
//     itself, or another person borrowed for a piece of work, is built by code
//     that knows which destination it wants (ContextWithUserActor carries the
//     caller's; journalContext copies it by hand).
//   - It leaves an actor that names a destination alone.
//   - It does not apply in MemQL OS: there is no destination to keep, and the
//     actor is installed as the very struct it was given.
//
// Code that HAS decided where to act, the empty destination included, says so
// with ContextWithAccessAsGiven.
//
// Regression tests: work_destination_actor_test.go here, and
// component/utcp/work_destination_test.go for the endpoint that showed it.
func ContextWithAccess(ctx context.Context, ac *AccessContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ac == nil {
		return ctx
	}
	if scope := keptWorkScope(ctx, ac); scope != "" {
		kept := *ac
		kept.WorkScope = scope
		ac = &kept
	}
	return context.WithValue(ctx, AccessContextKey, ac)
}

// ContextWithAccessAsGiven installs an actor whose Work destination the caller
// has DECIDED, the empty one included, and keeps nothing from the context.
//
// It is for code that has read where the work belongs: a run the cluster is
// recovering acts where its stored row says, a sweep visits each journal in
// the destination it was written in, a pipeline's investigation runs once per
// destination its rules name. There, "no destination" means MemQL OS on
// purpose, and ContextWithAccess would replace it with whatever the same
// person was acting in a moment before.
//
// Everything else uses ContextWithAccess. Reaching for this to get an actor
// "as I built it" on a request's context is how a deployable session ends up
// reading MemQL OS work.
func ContextWithAccessAsGiven(ctx context.Context, ac *AccessContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ac == nil {
		return ctx
	}
	return context.WithValue(ctx, AccessContextKey, ac)
}

// keptWorkScope is the destination ContextWithAccess adds to an actor that
// names none, or "" when it adds nothing.
//
// The actor already on the context decides first, when it is the same
// person's: that is the destination this call acts in, including one that
// ContextWithAccessAsGiven installed on purpose. With no actor of theirs on
// the context, the sign-in the request carries decides, when it is theirs:
// an endpoint's middleware leaves the verified claims and nothing else, and
// the claims of a deployable session say which deployable. Claims that server
// code wrote for a borrowed person carry no destination, so a borrow is never
// read as a sign-in here.
//
// The two spellings of one person's id compare equal. An actor with no id is
// nobody, and is given nothing.
func keptWorkScope(ctx context.Context, ac *AccessContext) string {
	if ac.WorkScope != "" {
		return ""
	}
	person := bareUserId(ac.UserId)
	if person == "" {
		return ""
	}
	if standing, ok := AccessFromContext(ctx); ok && bareUserId(standing.UserId) == person {
		return standing.WorkScope
	}
	claims, ok := ClaimsFromContext(ctx)
	if !ok || bareUserId(stringClaim(claims, "sub")) != person {
		return ""
	}
	return ClaimedWorkScope(claims)
}

// ContextWithUserActor stamps a synthetic user actor for work a server-side
// handler performs ON BEHALF OF a specific user -- an agent promoting a
// deliverable to its owner's library, a workbench writing back a file, a
// document edit attributed to the document's owner rather than to whoever
// triggered it.
//
// It sets all THREE surfaces, and that is the whole point of the helper
// (memql#2989):
//
//   - claims + TokenInfo, which is what `createdBy` and the mutation-actor
//     presence check read (component/memql/executor.go -> auth.ActorFromContext);
//   - the AccessContext, which is what `actor.userId` reads in a DSL
//     `stamp { }` / filter / spec (component/memql/mutation_templates.go's
//     resolveActorReference -> auth.AccessFromContext).
//
// Setting only the first two is the trap this helper exists to close. Five
// packages each carried a byte-identical copy that did exactly that, so a
// mutation stamping `ownerUserId: actor.userId` under one of them silently
// resolved to the INBOUND caller -- or to "" on a detached context, because
// ActorEnvelopeValue returns ("", true) for a nil AccessContext rather than an
// error. component/server/server.go records the same trap for
// contextWithSystemActor.
//
// Role is RoleWriter, matching the other synthetic-actor helpers in the tree
// (component/memql/authoring_session.go, authoring_promote_durable.go): these
// contexts exist to WRITE on the user's behalf and nothing more.
//
// A blank userId returns ctx UNCHANGED, so a caller that cannot resolve an
// owner must refuse before calling rather than relying on this to fail --
// otherwise the work is attributed to whoever the inbound caller happened to
// be. Every call site guards for this.
func ContextWithUserActor(ctx context.Context, userId string) context.Context {
	if strings.TrimSpace(userId) == "" {
		return ctx
	}
	// A test persona has only its live session's authority. Borrowing its own
	// identity must retain the real role, grants, expiry and revocation handle;
	// borrowing anybody else must not erase the bounded credential.
	if IsRoleTestContext(ctx) {
		if ac, ok := AccessFromContext(ctx); ok && strings.TrimPrefix(ac.UserId, "v1:identity:user:") == strings.TrimPrefix(userId, "v1:identity:user:") {
			return ctx
		}
		return context.WithValue(ctx, roleTestActorMismatchKey{}, true)
	}
	claims := map[string]any{
		"sub":   userId,
		"email": userId,
		"role":  "user",
	}
	// The borrowed actor works in the destination of the call it is made in:
	// the actor on the context says which, and where a handler has only a
	// verified sign-in (the tools endpoint's routes, before any actor is
	// built) the sign-in does. Read before the claims are replaced below; the
	// synthetic ones carry no destination, on purpose (keptWorkScope).
	parent, _ := AccessFromContext(ctx)
	scope := ""
	if parent != nil {
		scope = parent.WorkScope
	} else if signedIn, ok := ClaimsFromContext(ctx); ok {
		scope = ClaimedWorkScope(signedIn)
	}
	ctx = ContextWithClaims(ctx, claims)
	ctx = ContextWithToken(ctx, BuildTokenInfo(claims))
	// Unranked: this is BORROWED authority (D4). The context exists so
	// server-side Go can act on one user's behalf, and the rank rules must
	// not read the synthetic RoleWriter above as "this principal sits at
	// rank 100" -- the campaigns drain worker borrows a campaign owner who
	// may be an admin, and a rank comparison against the borrowed role
	// would refuse them their own rows.
	// Unranked but NOT Synthetic. The synthetic RoleWriter above must not be
	// read as a rung -- the campaigns worker borrows a campaign owner who may
	// be an admin -- but the UserId is a real person's, and a row created here
	// is genuinely theirs. See AccessContext.Synthetic for the failure that
	// separated the two.
	// RoleStandIn: RoleWriter bounds what the borrowed work may write; it is
	// not this person's rung, so a gate that asks how senior they are reads
	// them instead (AccessContext.RoleStandIn).
	return ContextWithAccess(ctx, &AccessContext{UserId: userId, WorkScope: scope, Role: RoleWriter, Unranked: true, RoleStandIn: true})
}

// IsClusterOwner returns true when the caller is a cluster-wide owner.
func (ac *AccessContext) IsClusterOwner() bool {
	return ac != nil && ac.Role == RoleOwner
}

// BadgeCredential reports whether the acting principal authenticated with a
// shared-terminal badge. The two resolvers (LoadFromClaims, FallbackFromClaims)
// and the forwarded-assertion verifier (VerifyForwardedAuthority) set the mark
// with the role they clamp, so it is true on the node the stream opened on and
// on a node behind a mesh hop alike.
//
// It is false for an actor built any other way, borrowed authority included:
// ContextWithUserActor mints a new actor, and whoever it borrows is judged by
// the flags that actor carries.
func BadgeCredential(ctx context.Context) bool {
	ac, ok := AccessFromContext(ctx)
	return ok && ac != nil && ac.badgeCredential
}
