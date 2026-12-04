//go:build utcp

package app

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
)

func (a *App) registerMeliHistoryRoutes(mux *http.ServeMux) {
	for _, surface := range []string{"settings", "apps"} {
		mux.HandleFunc("POST /meli/"+surface+"/work", func(w http.ResponseWriter, r *http.Request) { a.meliSurfaceWork(w, r, surface) })
		mux.HandleFunc("PUT /meli/"+surface+"/work/{goalId}/rail", func(w http.ResponseWriter, r *http.Request) { a.meliSurfaceWork(w, r, surface) })
	}
	mux.HandleFunc("GET /meli/history", a.meliHistory)
	mux.HandleFunc("GET /meli/calendar", a.meliCalendar)
}
func (a *App) meliReader(w http.ResponseWriter, r *http.Request) (*auth.AccessContext, bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	claims, ok := verifier.VerifiedFromContext(r.Context())
	if !ok || claims == nil || claims.Source != verifier.SourceJWT || claims.UserId == "" || claims.SessionId == "" || (claims.Class != "" && claims.Class != verifier.ClassUser) {
		http.Error(w, "Sign in to use Meli", http.StatusForbidden)
		return nil, false
	}
	if a.engine == nil {
		a.meliUnavailable(w, r, "Meli service unavailable", nil)
		return nil, false
	}
	ac, ok := auth.AccessFromContext(r.Context())
	if !ok {
		ac = auth.FallbackFromClaims(claims.ClaimsMap)
	}
	if ac == nil || ac.UserId != claims.UserId {
		http.Error(w, "Unable to resolve Meli access", http.StatusForbidden)
		return nil, false
	}
	return ac, true
}
func (a *App) meliHistory(w http.ResponseWriter, r *http.Request) {
	ac, ok := a.meliReader(w, r)
	if !ok {
		return
	}
	params := r.URL.Query()
	if len(params["byHour"]) > 0 && params.Get("byHour") != "true" && params.Get("byHour") != "false" {
		http.Error(w, "Invalid history interval", http.StatusBadRequest)
		return
	}
	page, err := a.engine.QueryMeliHistory(auth.ContextWithAccess(r.Context(), ac), memql.MeliHistoryQuery{
		AccountScope: meliSurfaceScope(r), Zone: params.Get("tz"), Path: params.Get("path"), Cursor: params.Get("cursor"),
		ByHour: params.Get("byHour") == "true", View: params.Get("view"), Goal: params.Get("goal"),
	})
	a.writeMeliPage(w, r, page, err)
}
func (a *App) meliCalendar(w http.ResponseWriter, r *http.Request) {
	ac, ok := a.meliReader(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page, err := a.engine.ReadMeliCalendar(auth.ContextWithAccess(r.Context(), ac), q.Get("month"), q.Get("tz"), q.Get("accountId"), q.Get("cursor"), meliSurfaceScope(r))
	a.writeMeliPage(w, r, page, err)
}
func (a *App) writeMeliPage(w http.ResponseWriter, r *http.Request, page any, err error) {
	if errors.Is(err, memql.ErrCalendarPageChanged) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if errors.Is(err, memql.ErrMeliHistorySelection) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, memql.ErrMeliHistoryAccess) || errors.Is(err, memql.ErrOrganizationRowForbidden) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if err != nil {

		a.meliUnavailable(w, r, "Could not read the selected work", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}
