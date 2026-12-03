//go:build utcp

package app

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
)

func (a *App) meliSuggestions(w http.ResponseWriter, r *http.Request) {
	ac, ok := a.meliReader(w, r)
	if !ok {
		return
	}
	claims, _ := verifier.VerifiedFromContext(r.Context())
	partitions := claims.Partitions
	if partitions == nil {
		partitions = map[string]string{}
	}
	wire, _ := json.Marshal(partitions)
	scope := contourDigest(wire)
	ctx := auth.ContextWithAccess(r.Context(), ac)
	var err error
	switch r.Method {
	case http.MethodGet:
		var out memql.MeliSuggestionPage
		out, err = a.engine.ReadMeliSuggestions(ctx, scope)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
			return
		}
	case http.MethodPatch:
		typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if typ != "application/json" {
			http.Error(w, "Send application/json", http.StatusUnsupportedMediaType)
			return
		}
		var data struct {
			Enabled *bool `json:"enabled"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&data) != nil || decoder.Decode(new(any)) != io.EOF || data.Enabled == nil {
			http.Error(w, "Set enabled to true or false", http.StatusBadRequest)
			return
		}
		err = a.engine.SetMeliSuggestionsEnabled(ctx, scope, *data.Enabled)
	case http.MethodPost:
		id := r.PathValue("id")
		raw, e := hex.DecodeString(id)
		if len(raw) != 32 || e != nil {
			http.Error(w, "Unknown suggestion", http.StatusNotFound)
			return
		}
		act := r.PathValue("action")
		disposition := map[string]string{"dismiss": "dismissed", "used": "used"}[act]
		if disposition == "" {
			http.NotFound(w, r)
			return
		}
		err = a.engine.ResolveMeliSuggestion(ctx, scope, id, disposition)
	}
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, memql.ErrMeliSuggestionAccess):
		http.Error(w, "Suggestions require Ask access", http.StatusForbidden)
	case errors.Is(err, memql.ErrMeliSuggestionUnknown):
		http.Error(w, "Unknown suggestion", http.StatusNotFound)
	default:
		a.Logger.Warn("Could not access work suggestions", "error", err)
		http.Error(w, "Could not access work suggestions", http.StatusServiceUnavailable)
	}
}
