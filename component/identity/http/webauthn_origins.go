package http

import (
	"encoding/json"
	"net/http"

	"github.com/znasllc-io/memql/component/identity"
)

func (s *Server) passkeyUIOrigins() []string {
	return identity.PasskeyClientOrigins(s.Cfg.BaseURL)
}

// WebAuthn Related Origin Requests preserve existing identity-host RP IDs
// while approvals run in OS or Meli. No caller-controlled origins are added.
func (s *Server) handleWebAuthnOrigins(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	origins := s.passkeyUIOrigins()
	if origins == nil {
		origins = []string{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"origins": origins})
}
