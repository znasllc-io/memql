package memql

import (
	"context"
	"strings"

	"google.golang.org/grpc/codes"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/memql"
)

// handleMyAccess returns the caller's own identity record: userId,
// email, cluster-wide role. Used by the Cockpit Settings tab's
// "My Access" section.
//
// The PartitionGrants field on the wire is kept as an empty list for
// proto compatibility until the partition wire dimension is dropped
// in #56 phase 8.
func (s *streamSession) handleMyAccess(envelope *memqlv1.MemqlClientMessage, msg *memqlv1.MyAccessMsg) error {
	requestId := ""
	if msg != nil {
		requestId = msg.GetRequestId()
	}

	ctx := s.stream.Context()
	ac := s.ensureAccess(ctx)
	if ac == nil {
		return s.sendQueryError(requestId, envelope.GetMessageId(), codes.Unauthenticated, "access context not available")
	}

	slug := strings.ToLower(strings.TrimSpace(string(ac.Role)))
	result := &memqlv1.MyAccessResult{
		RequestId:    requestId,
		UserId:       memql.BareShortId(ac.UserId),
		PrimaryEmail: ac.PrimaryEmail,
		// From the user row the resolver already read (memql#4317) -- the
		// same read that produced PrimaryEmail, so the name costs no extra
		// query. Empty when no row resolved; a client falls back to the
		// email it is holding anyway.
		DisplayName: ac.DisplayName,
		// The session the stream runs on NOW (currentSessionId), bare. The
		// same value the revoke handlers compare against, so the row a client
		// marks "this device" is the row "sign out here" ends. Reading the
		// claim off the stream context gave the stream-open session, which
		// in-stream rotation never updates.
		SessionId: memql.BareShortId(s.currentSessionId()),
		// The role as a SLUG (epic memql#5166, D12). It was the UserRole enum,
		// which could name only the roles this repo shipped -- a cluster's own
		// role reported USER_ROLE_UNSPECIFIED, the value an unauthenticated
		// caller gets, so a shell could not tell "you hold a custom role" from
		// "you hold none".
		Role: slug,
	}
	// THE NAME AND THE RANK COME FROM THE CATALOG, and their absence is a real
	// answer rather than a failure. A slug the catalog does not carry -- a role
	// deactivated under its holder, a node whose rows have not loaded -- leaves
	// role_name empty and rank 0, and the client renders the slug it already
	// holds. Inventing a title for a role the cluster does not recognise is the
	// one thing this must not do: it would tell somebody they hold a role the
	// engine will refuse them everything for.
	if cat := auth.InstalledCapabilityCatalog(); cat != nil {
		if rank, ok := cat.Rank(slug); ok {
			result.Rank = int32(rank)
			result.RoleName = cat.Name(slug)
		}
	}
	// The caller's GRANT (epic memql#5165, section H): which client groups
	// they are in, and therefore whose rows they may reach.
	//
	// Resolved from the SAME function the row gate uses, so what this reply
	// says a caller may see and what a read actually returns cannot
	// disagree. Best-effort inside the engine -- a failure answers an empty
	// grant rather than failing a reply the session does not depend on.
	// ensureAccess resolves the stream actor; the engine reads it from context.
	ctx = auth.ContextWithAccess(ctx, ac)
	applyAccessGrant(result, s.service.engine.ResolveAccessGrant(ctx))

	// The account this connection's session acts in and how it was set
	// (account switching, Task 1.4). Read off the context, where the stream
	// binds it; a connection with none bound answers empty for both.
	if session, ok := auth.SessionAccountFromContext(ctx); ok {
		result.SessionAccountId = memql.BareShortId(session.Account)
		result.SessionAccountSetBy = session.SetBy
	}

	return s.sendServerMessage(envelope.GetMessageId(), &memqlv1.MemqlServerMessage{
		Payload: &memqlv1.MemqlServerMessage_MyAccessResult{
			MyAccessResult: result,
		},
	})
}

// sessionIdFromClaims reads the `sid` claim off the VERIFIED token
// (memql#4306).
//
// Verified is the operative word: these claims were attached by the identity
// verifier after checking the signature, so this is the server reporting what
// it already believes rather than trusting anything the client said. That is
// the whole reason the field exists -- the portal refuses to decode JWTs by
// standing rule, and a client that parsed its own bearer to find the session
// id would be making decisions from claims nobody promised it.
//
// Empty for a credential that carries no session -- a PAT, an operator key, a
// service-account token. Not an error: those bearers have no session row to
// name, and a client marking "this device" simply marks nothing.
func sessionIdFromClaims(ctx context.Context) string {
	claims, ok := auth.ClaimsFromContext(ctx)
	if !ok {
		return ""
	}
	sid, _ := claims["sid"].(string)
	return strings.TrimSpace(sid)
}

// applyAccessGrant copies the engine's answer onto the wire message, using
// bare IDs just like query rows so clients can compare identity and ownership.
//
// A SEPARATE FUNCTION so the mapping is testable without a stream: the
// interesting parts are the two flags. Every account is the cluster acting for
// itself, where account_ids is EMPTY and empty means "all" rather than "none",
// and a mapping that silently dropped the flag would be indistinguishable from
// a caller who belongs to nothing. Primary staff is a person who reaches the
// accounts named, and a mapping that dropped it would show a client's member
// where the cluster's staff is signed in (client approval design, step 1).
func applyAccessGrant(result *memqlv1.MyAccessResult, grant memql.AccessGrant) {
	if result == nil {
		return
	}
	result.EveryAccount = grant.EveryAccount
	result.PrimaryStaff = grant.PrimaryStaff
	result.AccountIds = make([]string, len(grant.AccountIDs))
	for i, accountID := range grant.AccountIDs {
		result.AccountIds[i] = memql.BareShortId(accountID)
	}
	result.Groups = make([]*memqlv1.MyAccessGroup, 0, len(grant.Groups))
	for _, g := range grant.Groups {
		result.Groups = append(result.Groups, &memqlv1.MyAccessGroup{
			Id:          memql.BareShortId(g.ID),
			Name:        g.Name,
			Kind:        g.Kind,
			AccountId:   memql.BareShortId(g.AccountID),
			AccountName: g.AccountName,
		})
	}
}
