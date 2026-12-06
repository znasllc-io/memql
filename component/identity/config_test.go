package identity

import (
	"strings"
	"testing"
)

func TestIsLocalHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		// Loopback literals.
		{"localhost", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"0.0.0.0", true},
		{"localhost:8081", true},
		{"127.0.0.1:8081", true},
		// .localhost TLD (RFC 6761).
		{"foo.localhost", true},
		{"identity.localhost", true},
		// Dev wildcard convention: *.local.<domain>.
		{"identity.local.example.com", true},
		{"app.local.example.com", true},
		{"bff.local.acme.test", true},
		// Production-shaped hostnames must NOT be treated as local --
		// they pair with a real cert and require the encryption key.
		{"identity.acme.com", false},
		{"identity.staging.acme.com", false},
		{"local.io", false},                      // local-only-as-TLD-label, not dev shape
		{"localdev.example.com", false},          // "local" must be a full label, not a substring
		{"identity.localdev.example.com", false}, // ditto
	}
	for _, tc := range cases {
		got := isLocalHost(tc.host)
		if got != tc.want {
			t.Errorf("isLocalHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestPlanFrameOriginRequiresAnExactHTTPSOrigin(t *testing.T) {
	for _, invalid := range []string{"*", "http://canvas.example.com", "https://*.example.com", "https://canvas.example.com/path"} {
		if err := (Config{PlanFrameOrigin: invalid}).Validate(); err == nil {
			t.Errorf("accepted invalid plan approval origin %q", invalid)
		}
	}
}

func TestAdditionalPlanFrameOriginsAreExactAndPurposeScoped(t *testing.T) {
	t.Setenv("MEMQL_IDENTITY_PLAN_FRAME_ORIGIN", "https://canvas.example.com")
	t.Setenv("MEMQL_IDENTITY_PLAN_FRAME_ORIGINS", "https://sandbox.example.com, https://test.example.com:8443,https://canvas.example.com")
	c, err := LoadConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.PlanFrameParents(), ","); got != "https://canvas.example.com,https://sandbox.example.com,https://test.example.com:8443" {
		t.Fatalf("unexpected parent origins: %s", got)
	}
	c.BaseURL = "https://identity.example.com"
	if got := strings.Join(c.PasskeyClientOrigins(), ","); strings.Contains(got, "sandbox") || strings.Contains(got, ":8443") {
		t.Fatalf("additional parents became general passkey clients: %s", got)
	}
	for _, origin := range []string{"https://*.example.com", "https://example.com/", "http://example.com", "https://example.com?q=1", "https://user@example.com", "https://example.com#frame"} {
		if err := (Config{PlanFrameOrigins: []string{origin}}).Validate(); err == nil {
			t.Errorf("additional parent accepted: %s", origin)
		}
	}
}
