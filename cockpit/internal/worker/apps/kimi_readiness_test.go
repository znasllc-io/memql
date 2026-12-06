package apps

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/cockpit/internal/worker/harness"
)

func TestKimiNativePlanReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, data, state, reset string
	}{
		{"available", `{"kind":"ok","quota":{"usages":{"limit5h":{"usedRatio":0},"limit7d":{"usedRatio":0.2}}}}`, harness.ReadinessReady, ""},
		{"exhausted", `{"kind":"ok","quota":{"usages":{"limit5h":{"usedRatio":1,"resetAt":"2026-12-04T03:00:00Z"},"limit7d":{"usedRatio":1,"resetAt":"2026-12-07T03:00:00Z"}},"extraUsage":{"balanceCents":1000}}}`, harness.ReadinessOutOfUsage, "2026-12-07T03:00:00Z"},
		{"signedOut", `{"kind":"error","status":401,"message":"not authorized"}`, harness.ReadinessSignedOut, ""},
		{"expired", `{"kind":"error","message":"No token for \"kimi-code\". Run /login to authenticate."}`, harness.ReadinessSignedOut, ""},
		{"serverError", `{"kind":"error","status":500}`, harness.ReadinessUnknown, ""},
		{"missingWindows", `{"kind":"ok","quota":{"usages":{}}}`, harness.ReadinessUnknown, ""},
		{"missingRatio", `{"kind":"ok","quota":{"usages":{"monthCode":{}}}}`, harness.ReadinessUnknown, ""},
		{"badRatio", `{"kind":"ok","quota":{"usages":{"monthCode":{"usedRatio":-1}}}}`, harness.ReadinessUnknown, ""},
		{"unrecognizedWindow", `{"kind":"ok","quota":{"usages":{"something":{"usedRatio":0}}}}`, harness.ReadinessUnknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := kimiPlanUsage(strings.NewReader(`{"code":0,"data":` + tc.data + `}`))
			if got.State != tc.state || got.Spent {
				t.Fatalf("readiness = %+v, want %s without spending", got, tc.state)
			}
			if tc.reset != "" && got.ResetsAt.Format(time.RFC3339) != tc.reset {
				t.Fatalf("reset = %v, want %s", got.ResetsAt, tc.reset)
			}
		})
	}
}

func TestKimiUsageOnlyCallsItsLoopbackServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/oauth/usage" || r.Header.Get("Authorization") != "Bearer ephemeral" {
			t.Errorf("unexpected usage request: %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"code":0,"data":{"kind":"ok","quota":{"usages":{"monthCode":{"usedRatio":0.4}}}}}`)
	}))
	defer server.Close()
	if got := kimiLocalUsage(context.Background(), server.URL, "ephemeral"); got.State != harness.ReadinessReady {
		t.Fatal(got)
	}
	for _, origin := range []string{"https://example.com", "http://127.0.0.1.example:123", server.URL + "/unexpected", "http://attacker@127.0.0.1:1"} {
		if got := kimiLocalUsage(context.Background(), origin, "ephemeral"); got.State != harness.ReadinessUnknown {
			t.Fatalf("invalid origin accepted: %q", origin)
		}
	}
	redirect := httptest.NewServer(http.RedirectHandler(server.URL+"/api/v1/oauth/usage", http.StatusTemporaryRedirect))
	defer redirect.Close()
	if got := kimiLocalUsage(context.Background(), redirect.URL, "ephemeral"); got.State != harness.ReadinessUnknown {
		t.Fatalf("followed redirect: %+v", got)
	}
}
