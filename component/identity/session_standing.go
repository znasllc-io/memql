package identity

import (
	"context"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// session_standing.go -- the two reads behind "does this credential still
// stand" (component/identity/verifier/standing.go holds the decision).
//
// # Why they are keyed by id
//
// A person's access token names its session in `sid` and its person in `sub`.
// Both are row ids, and both stay the same for the life of the session: a
// refresh mints a new token and copies the two ids into it. Anything keyed on
// the token itself does not survive a refresh, which is how session
// revocation came to hold for a session's first token only: the row records
// that one token's hash, the check looked the row up by the bearer's hash,
// and every refreshed token found nothing and was let through.
//
// A read by id is also the cheapest read the engine has (it is answered
// through memql_latest_node and plans no chunk of the hypertable), which
// matters because every verified request makes both.
//
// # Why they read the database, on whichever node is asking
//
// A session is revoked, or a person's role changed, through ONE node. The
// request that must be refused may arrive at any other. Nothing carries that
// change between nodes: the row is the only shared state, so each node reads
// it. Both reads ask for a fresh answer, so this node's result cache can
// neither serve nor fill one; identity concepts are off the default cache
// already (component/memql/result_cache_policy.go), and saying it here means
// the property does not depend on that list.
//
// *Store satisfies verifier.StandingSource with these two methods. The match
// is structural: this package cannot import the verifier (the verifier
// imports pat, which imports this package).

// LookupAuthSessionById returns the session row with this id, revoked or not,
// or nil when there is none. The id is a token's `sid`; the bare and the
// canonical spelling both resolve, which matters because a session's first
// token carries the bare id and every refreshed one carries the id as the row
// reads back.
//
// A caller here wants the row's state (revokedAt, who it belongs to). To
// match a refresh token, use the hash lookups: those are keyed on what the
// caller holds, and this one is keyed on what the token says.
func (s *Store) LookupAuthSessionById(ctx context.Context, sessionId string) (*AuthSessionRow, error) {
	sessionId = strings.TrimSpace(sessionId)
	if sessionId == "" {
		return nil, nil
	}
	query := fmt.Sprintf(`query authSessionByIdSystem(sessionId: %s)`, dslJSONString(sessionId))
	// INTERNAL ORIGIN, STAMPED HERE. The read is @serverOnly: it runs before
	// the request has an actor, and the engine refuses it to anything that is
	// not server-initiated. The stamp is written at this call, for this one
	// read, rather than left to executeAndExtractInternal in store.go: the
	// gate that asks whether a @serverOnly caller can actually reach its
	// construct reads the stamp per FILE
	// (test/dslconformance/server_only_callers_stamp_test.go), so a caller
	// leaning on a neighbour's stamp is one nobody can see has it.
	nodes, err := s.executeAndExtract(auth.ContextWithInternalOrigin(memqlengine.ContextWithFreshRead(ctx)), query)
	if err != nil {
		return nil, fmt.Errorf("identity.store: lookup auth session by id: %w", err)
	}
	if len(nodes) == 0 || nodes[0] == nil {
		return nil, nil
	}
	return authSessionRowFromNode(nodes[0]), nil
}

// SessionRevocation reports the session a token's `sid` names: whether a row
// has that id, and whether it has been revoked.
//
// found is false for an empty id and for an id no row has. The caller decides
// what an unknown session means; this only reports it.
func (s *Store) SessionRevocation(ctx context.Context, sessionId string) (found, revoked bool, reason string, err error) {
	row, err := s.LookupAuthSessionById(ctx, sessionId)
	if err != nil {
		return false, false, "", err
	}
	if row == nil {
		return false, false, "", nil
	}
	return true, !row.RevokedAt.IsZero(), row.RevokedReason, nil
}

// PersonStanding reports whether the person a token's `sub` names is active,
// and the current value of their revocation counter.
//
// active is false when the lookup finds nobody. userByIdSystem returns active
// people only, so that covers a person who was suspended or removed as well as
// an id that never existed. The counter is 0 for a person whose role has never
// changed, which is also what their tokens carry.
//
// It replaces CurrentUserRevocationEpoch as the read the verifier makes. That
// one answered 0 for a person it could not find, "so the comparison passes":
// a deactivated person's token then passed the check and the stream fell back
// to the role written in the token.
func (s *Store) PersonStanding(ctx context.Context, userId string) (active bool, epoch int64, err error) {
	user, err := s.LookupUserById(memqlengine.ContextWithFreshRead(ctx), userId)
	if err != nil {
		return false, 0, err
	}
	if user == nil || !user.Active {
		return false, 0, nil
	}
	return true, user.RevocationEpoch, nil
}

// authSessionRowFromNode projects a session node onto AuthSessionRow. Shared
// by every session lookup so they all read the same fields the same way.
func authSessionRowFromNode(node *memqlv1.MemoryNode) *AuthSessionRow {
	if node == nil {
		return nil
	}
	g := newFieldGetter(node)
	return &AuthSessionRow{
		ID:                       firstNonEmpty(g.str("id"), node.GetId()),
		UserId:                   g.str("userId"),
		IdentityId:               g.str("identityId"),
		Subject:                  g.str("subject"),
		TokenHash:                g.str("tokenHash"),
		Source:                   g.str("source"),
		ClientLabel:              g.str("clientLabel"),
		ExpiresAt:                g.time("expiresAt"),
		LastActivityAt:           g.time("lastActivityAt"),
		LastRefreshedAt:          g.time("lastRefreshedAt"),
		FirstAuthAt:              g.time("firstAuthenticatedAt"),
		RefreshTokenHash:         g.str("refreshTokenHash"),
		PreviousRefreshTokenHash: g.str("previousRefreshTokenHash"),
		PreviousRotatedAt:        g.time("previousRotatedAt"),
		RevokedAt:                g.time("revokedAt"),
		RevokedReason:            g.str("revokedReason"),
		CreatedAt:                g.time("createdAt"),
	}
}
