package server

// session_account_http.go -- THE SESSION'S ACCOUNT, BOUND ON THE BFF'S HTTP
// ROUTES THAT ACT FOR A PERSON (account switching, Task 1.5; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 2, 6
// and 12; the stream's half is component/grpc session_account_stream.go).
//
// The Library's file routes and the account export download run under the
// person's own sign-in, so the rows they write take the account that sign-in
// session acts in. The binding is by the token's `sid`, read through
// MemQLEngine.BoundSessionAccount: a request here is one of dozens a page
// makes, so the answer comes from the node's two-second memo and not from a
// rebuild of the person's account list on every request.
//
// WHICH REQUESTS. auth.PersonSessionForAccountBinding decides: the request
// must carry a signed-in person's own credential (a user token, no badge, no
// personal access token, no machine class, no app session, nothing borrowed)
// and a `sid`. A deployable session is admitted here because binding its
// account is not administration; accountSwitch and other person-only acts
// still use RequirePersonSession. Any other request binds nothing and is judged
// as before. The account is bound for that person only
// (auth.ContextWithSessionAccount records whom).
//
// THE DOOR. The edge stamps frontdoor.DoorAccountHeader; anything that reaches
// the bff's ordinary API host directly can write it, so it counts only when it
// matches DoorAccountForHost(r.Host). A direct api.<reservedName> request needs
// no stamp: its host alone resolves the live door row.
//
// A FAILED READ BINDS NOTHING for that request and logs a warning with the
// subject. The next request reads again (nothing is cached on failure), so
// there is no state to freeze.
//
// Regression tests: session_account_http_test.go.

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/frontdoor"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// HTTPSessionAccounts is the engine's half of the HTTP binding. The engine
// implements it; the interface lets a test answer without a database.
type HTTPSessionAccounts interface {
	BoundSessionAccount(ctx context.Context, sessionID, userID, door string) (auth.SessionAccount, error)
	DoorAccountForHost(ctx context.Context, host string) string
}

// bindSessionAccount returns r carrying the session's account when r is a
// person's own signed-in request. It never fails a request.
func bindSessionAccount(r *http.Request, src HTTPSessionAccounts, logger *slog.Logger) *http.Request {
	if src == nil {
		return r
	}
	ctx := r.Context()
	userID, err := auth.PersonSessionForAccountBinding(ctx)
	if err != nil {
		return r
	}
	claims, _ := auth.ClaimsFromContext(ctx)
	sid, _ := claims["sid"].(string)
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return r
	}
	fromHost := src.DoorAccountForHost(ctx, r.Host)
	door := fromHost
	if values := r.Header.Values(frontdoor.DoorAccountHeader); len(values) > 0 {
		// A stamp is only evidence about THIS request when it agrees with the
		// request's own host. Multiple or contradictory stamps bind no door.
		door = ""
		if len(values) == 1 && memqlengine.BareShortId(strings.TrimSpace(values[0])) != "" && memqlengine.BareShortId(strings.TrimSpace(values[0])) == fromHost {
			door = fromHost
		}
	}
	got, err := src.BoundSessionAccount(ctx, sid, userID, door)
	if err != nil {
		if logger != nil {
			logger.Warn("session account: the read failed; this request carries no account",
				"error", err, "subject", userID)
		}
		return r
	}
	return r.WithContext(auth.ContextWithSessionAccount(ctx, userID, got))
}
