package server

import (
	"context"
	"net/http"

	"github.com/znasllc-io/memql/component/calls"
)

type CallsBookingPageService interface {
	BookingPage(context.Context, calls.SiteRef, string, calls.BookingPageRequest) (calls.BookingPageResult, error)
}

func (h *callsHandler) serveBookingPage(w http.ResponseWriter, r *http.Request, c callsCall) {
	svc, ok := h.svc.(CallsBookingPageService)
	if !ok {
		h.refuse(w, c, errCallsNotHere, calls.JoinResult{})
		return
	}
	var envelope struct {
		BookingPage *calls.BookingPageRequest `json:"bookingPage"`
	}
	if !h.decode(w, r, c, &envelope) {
		return
	}
	if envelope.BookingPage == nil {
		h.refuse(w, c, calls.ErrInvalid, calls.JoinResult{})
		return
	}
	req := *envelope.BookingPage
	var token string
	switch req.Action {
	case "settings", "publish", "calendar_status", "calendar_window":
		if !h.requireSession(w, c) {
			return
		}
		token = c.cookie.token
	case "page", "slots", "book", "manage", "move", "cancel", "retry_confirmation":
		// The public operation only receives the page or management capability
		// in its typed body, even when this browser has an unrelated host session.
		c.cookie = callsCookie{}
	default:
		h.refuse(w, c, calls.ErrInvalid, calls.JoinResult{})
		return
	}
	if !h.resolveSite(w, r, &c) {
		return
	}
	result, err := svc.BookingPage(r.Context(), c.site, token, req)
	if err != nil {
		h.refuse(w, c, err, calls.JoinResult{})
		return
	}
	h.write(w, http.StatusOK, result)
}
