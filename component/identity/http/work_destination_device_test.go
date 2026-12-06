package http

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
)

// The device grant proves no callback: a person approves a code on another
// screen and the device is handed a session. Nothing in it says which
// address the session is for, so it can only ever be a MemQL OS session, and
// a client that signs in to a deployable must not get one this way.
//
// A refused poll spends nothing: the approval stays as it is and no session
// row is written.
func TestTheDeviceGrantIsNotForAClientOfADeployable(t *testing.T) {
	callback := func(host string) string { return "https://" + host + "/auth/callback" }

	for _, test := range []struct {
		name          string
		client        identity.RegisteredClient
		sites         identity.WorkSiteCatalog
		status        int
		code, message string
		logged        string
	}{
		{"a native client", identity.RegisteredClient{RedirectURIs: []string{"http://127.0.0.1/callback"}}, destinations{},
			http.StatusOK, "", "", ""},
		{"a client that declares its deployable", identity.RegisteredClient{Site: "studio-app"}, destinations{},
			http.StatusBadRequest, "unauthorized_client", "Sign in from the deployable using its registered callback.", ""},
		{"a client with a callback at a deployable", identity.RegisteredClient{RedirectURIs: []string{callback("office." + destinationDomain)}}, destinations{},
			http.StatusBadRequest, "unauthorized_client", "Sign in from the deployable using its registered callback.", ""},
		// Nobody answers at its callback, so it is no native client either:
		// a decision, answered as one. "Try again" would keep the device
		// polling for a session it can never be given.
		{"a client with a callback nobody answers at", identity.RegisteredClient{RedirectURIs: []string{callback("unclaimed." + destinationDomain)}}, destinations{},
			http.StatusBadRequest, "unauthorized_client", "Sign in from the deployable using its registered callback.", "not_a_destination"},
		{"a catalog that cannot be read", identity.RegisteredClient{RedirectURIs: []string{callback("office." + destinationDomain)}}, destinations{failure: errors.New("database unavailable")},
			http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the deployable for this sign-in.", "catalog_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			server, engine := newDeviceTestServer(t)
			test.client.ClientId = deviceTestClientId
			server.Cfg.BaseURL = "https://identity." + destinationDomain
			server.Cfg.RegisteredClients = []identity.RegisteredClient{test.client}
			server.WorkSites = test.sites
			server.Logger = slog.New(slog.NewJSONHandler(&logs, nil))

			issued := requestDeviceCode(t, server, "")
			approveViaStore(t, server, issued.UserCode)
			response := pollToken(t, server, issued.DeviceCode, "")

			if response.Code != test.status {
				t.Fatalf("answered %d %s", response.Code, response.Body.String())
			}
			if test.status == http.StatusOK {
				if engine.sessions != 1 || engine.redeems != 1 {
					t.Fatalf("a native client's grant wrote %d session(s) and %d redeem(s)", engine.sessions, engine.redeems)
				}
				return
			}
			refusal := deviceErrorBody(t, response)
			if refusal.Error != test.code || refusal.ErrorDescription != test.message {
				t.Fatalf("answered %q: %q", refusal.Error, refusal.ErrorDescription)
			}
			if engine.sessions != 0 || engine.redeems != 0 {
				t.Fatalf("a refused grant wrote %d session(s) and %d redeem(s)", engine.sessions, engine.redeems)
			}
			line := logs.String()
			if test.logged == "" {
				if strings.Contains(line, "device_work_destination_refused") {
					t.Fatalf("a client that is simply not a device client was logged as a fault: %q", line)
				}
				return
			}
			if !strings.Contains(line, "device_work_destination_refused") || !strings.Contains(line, test.logged) || !strings.Contains(line, deviceTestClientId) {
				t.Fatalf("no line names the failure (%s) and the client; logged: %q", test.logged, line)
			}
		})
	}
}
