//go:build utcp

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

func TestMeliHistoryRequiresAnInteractiveVerifiedUser(t *testing.T) {
	a := &App{}
	mux := http.NewServeMux()
	a.registerMeliHistoryRoutes(mux)
	for _, tc := range []struct {
		actor  *verifier.VerifiedClaims
		status int
	}{
		{nil, http.StatusForbidden},
		{&verifier.VerifiedClaims{Source: verifier.SourceJWT, UserId: "reader"}, http.StatusForbidden},
		{&verifier.VerifiedClaims{Source: verifier.SourceJWT, Class: "appSession", UserId: "reader", SessionId: "delegated"}, http.StatusForbidden},
		{&verifier.VerifiedClaims{Source: verifier.SourceJWT, Class: verifier.ClassUser, UserId: "reader", SessionId: "current"}, http.StatusServiceUnavailable},
	} {
		for _, route := range []struct{ method, path string }{
			{"GET", "/meli/history"}, {"GET", "/meli/calendar"}, {"POST", "/meli/settings/work"}, {"POST", "/meli/apps/work"},
			{"PUT", "/meli/settings/work/goal/rail"}, {"PUT", "/meli/apps/work/goal/rail"},
		} {
			r := httptest.NewRequest(route.method, route.path, nil)
			if tc.actor != nil {
				r = r.WithContext(verifier.AttachToContext(context.Background(), tc.actor))
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code)
			require.Contains(t, w.Header().Get("Cache-Control"), "no-store")
		}
	}
}
