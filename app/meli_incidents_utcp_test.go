//go:build utcp

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

func TestMeliIncidentReceipt(t *testing.T) {
	var logs bytes.Buffer
	h := newMeliIncidentHandler(slog.New(slog.NewJSONHandler(&logs, nil)))
	send := func(user, raw string) (int, string) {
		r := httptest.NewRequest("POST", "/meli/incidents", strings.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		if user != "" {
			r = r.WithContext(verifier.AttachToContext(context.Background(), &verifier.VerifiedClaims{UserId: user, Class: verifier.ClassUser, Source: verifier.SourceJWT, SessionId: "session"}))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var result map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &result)
		return w.Code, result["error_id"]
	}
	body := func(n int) string {
		return fmt.Sprintf(`{"kind":"connection","area":"workspace","at":%q,"delivery":"00000000-0000-4000-8000-%012x"}`, time.Now().UTC().Format(time.RFC3339), n)
	}
	status, _ := send("", body(1))
	require.Equal(t, http.StatusForbidden, status)
	status, _ = send("alice", strings.Replace(body(1), "connection", "arbitrary diagnostic", 1))
	require.Equal(t, http.StatusBadRequest, status)
	status, ref := send("alice", body(1))
	require.Equal(t, http.StatusOK, status)
	require.Regexp(t, "^ERR-[0-9a-f]{6}$", ref)
	_, again := send("alice", body(1))
	require.Equal(t, ref, again)
	require.Equal(t, 1, strings.Count(logs.String(), ref))
	require.Contains(t, logs.String(), `"actor":"alice"`)
	_, other := send("bob", body(1))
	require.NotEqual(t, ref, other)
	for i := 2; i <= 12; i++ {
		status, _ = send("alice", body(i))
		require.Equal(t, http.StatusOK, status)
	}
	status, _ = send("alice", body(13))
	require.Equal(t, http.StatusTooManyRequests, status)
}
