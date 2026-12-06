package auth

import (
	"errors"
	"strings"
	"time"
)

// The ONE canonical actor envelope (#2623). Before this table existed,
// four runtime resolvers exposed four different property sets and the
// docs described a fifth; every consumer now derives from here:
//
//   - query filters   (component/memql executor.resolveActorPath)
//   - mutation values (component/memql mutation_templates)
//   - logic bodies    (component/automations logic_runner seed)
//   - context-specs   (component/memql spec_evaluator buildSpecCtx)
//
// The dslspec reserved-identifier table mirrors this list for the
// editor surfaces, pinned by a two-directional drift test.
//
// Decisions (#2623, recorded in the PR):
//   - actor.now is IMPLEMENTED everywhere (RFC3339Nano UTC at eval
//     start): the canonical actorEnvelope @actor shape projects it and
//     used to resolve nil -- a live bug; in shape bodies the bare
//     reserved `now` is not addressable, so the field has a genuine
//     role there.
//   - actor.config.<key> and the doc-only `partitions` are DROPPED:
//     no resolver ever implemented them, the corpus never used them,
//     and bare `config.X` / `partition` are the reserved identifiers
//     for those reads -- one way to say it.
//   - isOwner remains a LEGACY ALIAS of isClusterOwner, accepted
//     uniformly on every surface (it was accepted on two of four,
//     which is the worst of both worlds); the canonical name is
//     isClusterOwner and the alias is marked as such in the table.
//   - IsClusterOwner() is the single owner-bit source; the logic seed
//     previously inlined `Role == RoleOwner`, a drift seed.

// ActorField describes one canonical actor-envelope property.
type ActorField struct {
	Name    string
	Doc     string
	AliasOf string // non-empty for legacy aliases
}

// ActorEnvelopeFields is the canonical property table, in
// documentation order.
var ActorEnvelopeFields = []ActorField{
	{Name: "userId", Doc: "The acting user's id."},
	{Name: "role", Doc: "Cluster role: owner / admin / developer / writer / reader."},
	{Name: "workScope", Doc: "Authenticated product environment for Work; empty for the OS journal."},
	{Name: "identityId", Doc: "The credential row (token, magic-link, PAT)."},
	{Name: "isClusterOwner", Doc: "Bool short-circuit; bypasses the per-partition ACL."},
	{Name: "primaryEmail", Doc: "The acting user's primary email address."},
	{Name: "now", Doc: "RFC3339 timestamp at evaluation start (the shape-body spelling of the reserved `now`)."},
	{Name: "isOwner", Doc: "Legacy alias of isClusterOwner.", AliasOf: "isClusterOwner"},
}

// ActorEnvelopeCanonicalName resolves a field name through the alias
// table, returning ("", false) for names outside the envelope.
func ActorEnvelopeCanonicalName(name string) (string, bool) {
	for _, f := range ActorEnvelopeFields {
		if f.Name == name {
			if f.AliasOf != "" {
				return f.AliasOf, true
			}
			return f.Name, true
		}
	}
	return "", false
}

// ActorEnvelopeMap builds the seeded-map form of the envelope (logic
// bodies, context-specs): every canonical field plus the legacy alias
// key, so map-based and path-based surfaces expose the identical set.
// A nil AccessContext yields a DENYING envelope (owner bits false, empty
// identity), matching both the path resolver and AccessContext.
// IsClusterOwner() (memql#2801).
func ActorEnvelopeMap(ac *AccessContext) map[string]any {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if ac == nil {
		// Owner bits FALSE for an absent context (memql#2801) -- see the
		// isClusterOwner case in ActorEnvelopeValue. The two surfaces
		// must give the same answer or the gate depends on which one
		// evaluated it.
		return map[string]any{
			"userId": "", "role": "", "identityId": "", "primaryEmail": "", "workScope": "",
			"isClusterOwner": false, "isOwner": false, "now": now,
		}
	}
	owner := ac.IsClusterOwner()
	return map[string]any{
		"userId":         ac.UserId,
		"role":           string(ac.Role),
		"identityId":     ac.IdentityId,
		"workScope":      ac.WorkScope,
		"primaryEmail":   ac.PrimaryEmail,
		"isClusterOwner": owner,
		"isOwner":        owner,
		"now":            now,
	}
}

// ErrActorEnvelopeNoCaller is what ActorEnvelopeBind returns when a
// surface asks to bind `actor.userId` and the envelope names nobody.
//
// Sentinel rather than a formatted string so both binding surfaces can
// wrap it with their own wording (a filter says "this read", a stamp
// says "this write") while a test can still assert one identity with
// errors.Is.
var ErrActorEnvelopeNoCaller = errors.New("actor envelope carries no caller identity")

// ActorEnvelopeBind resolves one envelope path for a surface that will
// use the result AS A VALUE -- a filter term compiled into SQL, or a
// field written into a row.
//
// It differs from ActorEnvelopeValue in exactly one way, and the
// difference is the point (memql#3620): `actor.userId` against an
// envelope that names nobody is REFUSED rather than rendered as "".
//
// # Why the two functions are not one
//
// They answer different questions. ActorEnvelopeValue answers "what
// does the envelope say", and its empty string is the honest answer --
// the row gate (component/memql rowauthz_enforce.go) reads it precisely
// so it can see the emptiness and DENY. This answers "may this be bound
// as a value", where the empty string is not an answer at all: it is a
// legal, matching, writable value standing in for an absence.
//
// # Why refusing costs nothing
//
// Every legitimate caller has a user id. An authenticated stream
// resolves one through LoadFromClaims / FallbackFromClaims (whose
// UserId is the `sub` claim); the operator credential resolves to
// OperatorSubject; server-side Go acting for a person uses
// ContextWithUserActor, which refuses a blank id up front. A blank one
// here means the identity genuinely never arrived.
//
// # Why only userId
//
//   - role / isClusterOwner: an empty role and a false owner bit both
//     FAIL a gate rather than passing one, so the absence is already
//     safe. isClusterOwner was made to deny in memql#2801.
//   - identityId: LoadFromClaims does not populate it at all, so it is
//     empty for essentially every authenticated caller. Refusing it
//     would refuse the normal case.
//   - primaryEmail: legitimately blank for machine credentials and for
//     a user row carrying no email. "Blank" there is a fact about the
//     row, not the absence of a caller.
//
// known is false for a path outside the envelope, exactly as
// ActorEnvelopeValue's ok is -- the caller owns that wording, because
// each surface names its own construct in the message.
func ActorEnvelopeBind(ac *AccessContext, path string) (value any, known bool, err error) {
	v, ok := ActorEnvelopeValue(ac, path)
	if !ok {
		return nil, false, nil
	}
	canonical, _ := ActorEnvelopeCanonicalName(path)
	if canonical == "userId" {
		if s, _ := v.(string); strings.TrimSpace(s) == "" {
			return nil, true, ErrActorEnvelopeNoCaller
		}
	}
	return v, true, nil
}

// ActorEnvelopeValue resolves one envelope path against an
// AccessContext -- the shared implementation behind the query-filter
// and mutation-value resolvers. ok is false for paths outside the
// envelope; the caller owns the error wording.
//
// Callers that will USE the result as a value (a compiled filter term,
// a stamped field) want ActorEnvelopeBind instead: this function
// renders an absent caller as "", which is the right answer for a gate
// reading the emptiness and the wrong one for anything that compares or
// writes it.
func ActorEnvelopeValue(ac *AccessContext, path string) (any, bool) {
	canonical, ok := ActorEnvelopeCanonicalName(path)
	if !ok {
		return nil, false
	}
	switch canonical {
	case "userId":
		if ac == nil {
			return "", true
		}
		return ac.UserId, true
	case "role":
		if ac == nil {
			return "", true
		}
		return string(ac.Role), true
	case "workScope":
		if ac == nil {
			return "", true
		}
		return ac.WorkScope, true
	case "identityId":
		if ac == nil {
			return "", true
		}
		return ac.IdentityId, true
	case "primaryEmail":
		if ac == nil {
			return "", true
		}
		return ac.PrimaryEmail, true
	case "isClusterOwner":
		// Nil DENIES (memql#2801). `actor.isClusterOwner==true` is the
		// whole gate on the admin-tier constructs -- it compiles to a
		// bound `? = ?` fragment and nothing else bounds the query -- so
		// a permissive default returns every row instead of none.
		//
		// The old default called nil "dev mode", which it is not. With
		// MEMQL_IDENTITY_ENABLED=false the local-dev interceptor injects claims
		// (sub "local-dev", role "owner",
		// component/grpc/local_dev_stream_interceptor.go:41-49) and
		// ensureAccess converts them into an AccessContext two hops later
		// (component/grpc/server.go:1024-1036: LoadFromClaims, falling back
		// to FallbackFromClaims, which always allocates). So dev mode is
		// non-nil and still resolves to owner through the normal path.
		// Nil means the context genuinely never arrived.
		//
		// IsClusterOwner() is already nil-safe (`ac != nil && ac.Role ==
		// RoleOwner`), so this defers to the canonical helper rather
		// than keeping a second, contradictory answer.
		return ac.IsClusterOwner(), true
	case "now":
		return time.Now().UTC().Format(time.RFC3339Nano), true
	}
	return nil, false
}

// ActorEnvelopeValidNames renders the accepted-path list for error
// messages, canonical names first, aliases last.
func ActorEnvelopeValidNames() string {
	out := ""
	for _, f := range ActorEnvelopeFields {
		if f.AliasOf != "" {
			continue
		}
		if out != "" {
			out += ", "
		}
		out += f.Name
	}
	for _, f := range ActorEnvelopeFields {
		if f.AliasOf != "" {
			out += ", " + f.Name + " (alias of " + f.AliasOf + ")"
		}
	}
	return out
}
