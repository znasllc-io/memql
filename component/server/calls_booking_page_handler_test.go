package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/calls"
)

type bookingPageHandlerFake struct {
	*callsFakeService
	tokens []string
	sites  []calls.SiteRef
}

func (s *bookingPageHandlerFake) BookingPage(_ context.Context, site calls.SiteRef, token string, _ calls.BookingPageRequest) (calls.BookingPageResult, error) {
	s.tokens = append(s.tokens, token)
	s.sites = append(s.sites, site)
	return calls.BookingPageResult{}, nil
}

func TestBookingPageTransportSeparatesHostSessionAndPublicOperations(t *testing.T) {
	rig := newCallsRig(t)
	s := &bookingPageHandlerFake{callsFakeService: rig.svc}
	h := NewCallsHandler(s, nil, rig.clock.now)
	for _, tc := range []struct {
		body          string
		cookie, stamp bool
		status        int
		host          bool
	}{
		{`{"action":"settings"}`, false, true, 401, false},
		{`{"action":"calendar_status","accountId":"key"}`, false, true, 401, false},
		{`{"action":"calendar_status","accountId":"key"}`, true, true, 200, true},
		{`{"action":"publish"}`, false, true, 401, false},
		{`{"action":"settings"}`, true, true, 200, true},
		{`{"action":"publish"}`, true, true, 200, true},
		{`{"action":"page"}`, false, true, 200, false},
		{`{"action":"slots"}`, true, true, 200, false},
		{`{"action":"book"}`, true, true, 200, false},
		{`{"action":"manage"}`, true, true, 200, false},
		{`{"action":"move"}`, true, true, 200, false},
		{`{"action":"cancel"}`, true, true, 200, false},
		{`{"action":"book","hostToken":"unused"}`, true, true, 400, false},
		{`{"action":"start"}`, true, true, 400, false},
		{`{"action":"page"}`, true, false, 404, false},
	} {
		n := len(s.tokens)
		req := httptest.NewRequest(http.MethodPost, "/calls/schedule", strings.NewReader(`{"bookingPage":`+tc.body+`}`))
		req.Header.Set("Content-Type", "application/json; profile=booking-page")
		if tc.stamp {
			for k, v := range rig.stamp {
				req.Header.Set(k, v)
			}
		}
		if tc.cookie {
			req.AddCookie(&http.Cookie{Name: CallsCookieName, Value: rig.secrets.hostSession})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, tc.status, rec.Code, tc.body)
		if tc.status != 200 {
			require.Len(t, s.tokens, n)
			continue
		}
		require.Len(t, s.tokens, n+1)
		require.NotEmpty(t, s.sites[n].OwnerUserID)
		require.NotEmpty(t, s.sites[n].SiteID)
		if tc.host {
			require.Equal(t, rig.secrets.hostSession, s.tokens[n])
		} else {
			require.Empty(t, s.tokens[n])
		}
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	}
}
