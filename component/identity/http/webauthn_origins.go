package http

import (
	"encoding/json"
	"net/http"
)

func (s *Server) passkeyUIOrigins() []string {
	return s.Cfg.PasskeyClientOrigins()
}

// WebAuthn Related Origin Requests preserve existing identity-host RP IDs
// while approvals run in an installed client. No caller-controlled origins are added.
func (s *Server) handleWebAuthnOrigins(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	origins := s.passkeyUIOrigins()
	if origins == nil {
		origins = []string{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"origins": origins})
}
