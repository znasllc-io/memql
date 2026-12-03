//go:build utcp

package app

import (
	"encoding/json"
	"net/http"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

func (a *App) meliApps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	ctx := r.Context()
	claims, ok := verifier.VerifiedFromContext(ctx)
	if !ok || claims.Source != verifier.SourceJWT || (claims.Class != "" && claims.Class != verifier.ClassUser) || claims.UserId == "" || claims.SessionId == "" {
		http.Error(w, "Sign in to discover your apps", http.StatusForbidden)
		return
	}
	actor := auth.FallbackFromClaims(claims.ClaimsMap)
	if actor.UserId != claims.UserId {
		http.Error(w, "Could not resolve your session", http.StatusForbidden)
		return
	}
	if a.engine == nil {
		http.Error(w, "App catalog unavailable", http.StatusServiceUnavailable)
		return
	}
	catalog, err := a.engine.AccessibleApps(auth.ContextWithAccess(ctx, actor))
	if err != nil {
		http.Error(w, "Could not resolve app access", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(catalog)
}
