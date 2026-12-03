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
	mux.HandleFunc("GET /meli/history", a.meliHistory)
}
func (a *App) meliHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	claims, ok := verifier.VerifiedFromContext(r.Context())
	if !ok || claims == nil || claims.Source != verifier.SourceJWT || claims.UserId == "" || claims.SessionId == "" || (claims.Class != "" && claims.Class != verifier.ClassUser) {
		http.Error(w, "Sign in to read work history", http.StatusForbidden)
		return
	}
	if a.engine == nil {
		http.Error(w, "History service unavailable", http.StatusServiceUnavailable)
		return
	}
	ac, ok := auth.AccessFromContext(r.Context())
	if !ok {
		ac = auth.FallbackFromClaims(claims.ClaimsMap)
	}
	if ac == nil || ac.UserId != claims.UserId {
		http.Error(w, "Unable to resolve history access", http.StatusForbidden)
		return
	}
	params := r.URL.Query()
	if len(params["byHour"]) > 0 && params.Get("byHour") != "true" && params.Get("byHour") != "false" {
		http.Error(w, "Invalid history interval", http.StatusBadRequest)
		return
	}
	page, err := a.engine.ReadMeliHistory(auth.ContextWithAccess(r.Context(), ac), params.Get("tz"), params.Get("path"), params.Get("byHour") == "true", params.Get("cursor"))
	if errors.Is(err, memql.ErrMeliHistorySelection) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, memql.ErrMeliHistoryAccess) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		a.Logger.Warn("History read failed", "error", err)
		http.Error(w, "Could not read work history", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}
