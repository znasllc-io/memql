//go:build utcp

package app

import (
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/server"
)

// meliUnavailable preserves the original server-side cause under the same
// reference displayed by the workspace.
func (a *App) meliUnavailable(w http.ResponseWriter, r *http.Request, message string, err error) {
	logger := a.Logger
	if logger == nil {
		logger = slog.Default()
	}
	server.WriteSafeError(w, r, logger, http.StatusServiceUnavailable, "meli_unavailable", message, err)
}

var meliDeliveryKey = regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$")

// Only these categories cross the wire. A browser can report its observation
// after an outage without sending prompts, credentials or diagnostic strings.
type meliIncident struct {
	Delivery string    `json:"delivery"`
	Kind     string    `json:"kind"`
	Area     string    `json:"area"`
	At       time.Time `json:"at"`
}

func (i meliIncident) valid(now time.Time) bool {
	if !meliDeliveryKey.MatchString(i.Delivery) || i.At.Before(now.AddDate(0, 0, -30)) || i.At.After(now.Add(5*time.Minute)) {
		return false
	}
	if i.Kind != "connection" && i.Kind != "request" {
		return false
	}
	switch i.Area {
	case "hive", "work", "calendar", "apps", "notifications", "workspace":
		return true
	}
	return false
}

type meliIncidentReceipt struct {
	id string
	at time.Time
}

type meliIncidentHandler struct {
	mu sync.Mutex
	// Each user can create twelve reports per hour on this replica. Replays in
	// the same account scope return their original reference without a new log.
	users     map[string]map[string]meliIncidentReceipt
	nextSweep time.Time
	logger    *slog.Logger
}

func newMeliIncidentHandler(logger *slog.Logger) *meliIncidentHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &meliIncidentHandler{users: make(map[string]map[string]meliIncidentReceipt), logger: logger}
}

func (h *meliIncidentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	claims, ok := verifier.VerifiedFromContext(r.Context())
	if !ok || claims == nil || claims.Source != verifier.SourceJWT || claims.UserId == "" || claims.SessionId == "" || (claims.Class != "" && claims.Class != verifier.ClassUser) {
		http.Error(w, "Sign in to report a workspace incident", http.StatusForbidden)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		http.Error(w, "Send application/json", http.StatusUnsupportedMediaType)
		return
	}
	now := time.Now().UTC()
	var input meliIncident
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || !input.valid(now) {
		http.Error(w, "Invalid incident", http.StatusBadRequest)
		return
	}
	partitions, _ := json.Marshal(claims.Partitions)
	scope := contourDigest(partitions)
	key := scope + "/" + input.Delivery
	h.mu.Lock()
	if !now.Before(h.nextSweep) {
		for user, receipts := range h.users {
			for key, receipt := range receipts {
				if now.Sub(receipt.at) >= time.Hour {
					delete(receipts, key)
				}
			}
			if len(receipts) == 0 {
				delete(h.users, user)
			}
		}
		h.nextSweep = now.Add(time.Minute)
	}
	receipts := h.users[claims.UserId]
	receipt, seen := receipts[key]
	if !seen {
		if len(receipts) >= 12 || (receipts == nil && len(h.users) >= 4096) {
			h.mu.Unlock()
			w.Header().Set("Retry-After", "3600")
			http.Error(w, "Try again later", http.StatusTooManyRequests)
			return
		}
		if receipts == nil {
			receipts = make(map[string]meliIncidentReceipt)
			h.users[claims.UserId] = receipts
		}
		receipt = meliIncidentReceipt{id: server.NewErrorID(), at: now}
		receipts[key] = receipt
	}
	h.mu.Unlock()
	if !seen {
		h.logger.WarnContext(r.Context(), "Meli workspace incident", "errorId", receipt.id, "actor", claims.UserId, "scope", scope, "kind", input.Kind, "area", input.Area, "observedAt", input.At)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"error_id": receipt.id})
}
