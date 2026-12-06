package http

import (
	"errors"
	"log/slog"

	"github.com/znasllc-io/memql/component/identity"
)

// workDestinationRefused is called when a code exchange or a refresh could not
// be given a Work destination. It says which of two failures err is, and
// leaves the line an operator finds either by.
//
// TWO FAILURES, AND THE CALLER ANSWERS THEM DIFFERENTLY. identity.ErrWorkHost
// is a decision (true): this client may not have a session at that address,
// and asking again changes nothing, so the caller is told its grant is no
// good. Anything else is the site catalog not answering (false), which may
// pass, so the caller is told to try again. Answering a decision with "try
// again" keeps a client retrying a sign-in that can never succeed.
//
// THE LINE names the client and the address, never the code or the
// credential. A refusal here stops sign-in for everybody on a deployable at
// once (a callback registered before its site exists, a client whose `site`
// names nothing installed), and without the line that shows up as a status
// code with nothing saying which client or which address. The address is the
// request's Origin on a refresh, which the caller chose, so it is logged
// bounded.
// Tests: TestTheCodeExchangeMintsASessionForItsCallbacksDestination,
// TestARefreshIsRefusedByItsOriginBeforeTheCredentialIsRead.
func (s *Server) workDestinationRefused(event, clientID, address string, err error) bool {
	refused := errors.Is(err, identity.ErrWorkHost)
	if s.Logger != nil {
		reason := "catalog_unavailable"
		if refused {
			reason = "not_a_destination"
		}
		const longest = 256
		if len(address) > longest {
			address = address[:longest]
		}
		s.Logger.Warn(event,
			slog.String("reason", reason),
			slog.String("client_id", clientID),
			slog.String("address", address),
			slog.String("error", err.Error()))
	}
	return refused
}
