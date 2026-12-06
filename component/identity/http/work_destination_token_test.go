package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"google.golang.org/protobuf/types/known/structpb"
)

// exchangeEngine holds one unspent authorization code and the person it was
// issued to, and records every write the exchange makes.
type exchangeEngine struct {
	client, redirectURI string
	// selfRegistered: the client is in no operator's list. It registered
	// itself, with the callback it presents, and the store is what knows it.
	selfRegistered bool
	writes         []string
}

func (e *exchangeEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	one := func(id string, fields map[string]*structpb.Value) (*memqlengine.ExecuteResult, error) {
		node := &memqlv1.MemoryNode{Id: id, Payload: &structpb.Struct{Fields: fields}}
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: []*memqlv1.MemoryNode{node}}}, nil
	}
	switch {
	case strings.Contains(q, "oAuthClientByClientId(") && e.selfRegistered:
		return one(e.client, map[string]*structpb.Value{
			"clientId":         structpb.NewStringValue(e.client),
			"redirectURIsJSON": structpb.NewStringValue(`["` + e.redirectURI + `"]`),
		})
	case strings.Contains(q, "authCodeByCodeHash("):
		return one("v1:identity:authCode:code1", map[string]*structpb.Value{
			"id":                  structpb.NewStringValue("v1:identity:authCode:code1"),
			"codeHash":            structpb.NewStringValue(hashCode(ssoAuthCodePlain)),
			"clientId":            structpb.NewStringValue(e.client),
			"redirectURI":         structpb.NewStringValue(e.redirectURI),
			"userId":              structpb.NewStringValue("v1:identity:user:owner1"),
			"expiresAt":           structpb.NewStringValue(time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)),
			"codeChallenge":       structpb.NewStringValue(ssoChallenge),
			"codeChallengeMethod": structpb.NewStringValue("S256"),
		})
	case strings.Contains(q, "userByIdSystem(") || strings.Contains(q, "userById("):
		return one("v1:identity:user:owner1", map[string]*structpb.Value{
			"id":           structpb.NewStringValue("v1:identity:user:owner1"),
			"primaryEmail": structpb.NewStringValue("owner@example.com"),
			"role":         structpb.NewStringValue("owner"),
		})
	case strings.HasPrefix(q, "mutation "):
		e.writes = append(e.writes, q)
	}
	return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}, nil
}

func (e *exchangeEngine) wrote(construct string) bool {
	for _, q := range e.writes {
		if strings.HasPrefix(q, "mutation "+construct+"(") {
			return true
		}
	}
	return false
}

// The code exchange is where a session gets its Work destination: the
// callback the code was issued for decides it, and the token and the refresh
// credential both carry it from then on.
//
// Three answers, and each is a different thing to the person and to whoever
// operates the installation:
//   - a destination: the session is minted for it (and only while deployable
//     Work is switched on, for anything but MemQL OS);
//   - a refusal: this client may not have a session at that address. Asking
//     again changes nothing, so the client is told the grant is no good;
//   - the catalog not answering: the person is told to try again.
//
// Nothing is spent and nothing is written unless a session is minted, and the
// two failures leave a line naming the client and the address. Without the
// line, sign-in failing for everybody on a deployable shows up as a status
// code and nothing else.
func TestTheCodeExchangeMintsASessionForItsCallbacksDestination(t *testing.T) {
	callback := func(host string) string { return "https://" + host + "/auth/callback" }
	shell := identity.RegisteredClient{ClientId: "shell", RedirectURIs: []string{callback("os." + destinationDomain)}}
	studio := identity.RegisteredClient{ClientId: "studio", Site: "studio-app", RedirectURIs: []string{callback("studio." + destinationDomain)}}
	office := identity.RegisteredClient{ClientId: "office", RedirectURIs: []string{callback("office." + destinationDomain), callback("unclaimed." + destinationDomain)}}
	gone := identity.RegisteredClient{ClientId: "gone", Site: "gone-app", RedirectURIs: []string{callback("gone." + destinationDomain)}}
	// A client that registered itself. Registration asks for no sign-in, and
	// the configuration below does not list it.
	unlisted := identity.RegisteredClient{ClientId: "registered-itself"}

	for _, test := range []struct {
		name          string
		client        identity.RegisteredClient
		callback      string
		sites         identity.WorkSiteCatalog
		enabled       bool
		status        int
		code, message string
		scope         string
	}{
		{"a client's own deployable through its front address", studio, studio.RedirectURIs[0], destinations{}, true,
			http.StatusOK, "", "", "site:installed-studio:production"},
		{"a deployable the catalog names", office, office.RedirectURIs[0], destinations{}, true,
			http.StatusOK, "", "", "site:installed-office:production"},
		{"MemQL OS, with deployable Work switched off", shell, shell.RedirectURIs[0], destinations{}, false,
			http.StatusOK, "", "", ""},
		{"MemQL OS, on a node with no catalog", shell, shell.RedirectURIs[0], nil, false,
			http.StatusOK, "", "", ""},
		{"a deployable, with deployable Work switched off", studio, studio.RedirectURIs[0], destinations{}, false,
			http.StatusServiceUnavailable, "temporarily_unavailable", identity.ErrDeployableWorkDisabled.Error(), ""},
		{"a client whose deployable is not installed", gone, gone.RedirectURIs[0], destinations{}, true,
			http.StatusBadRequest, "invalid_grant", "This address is not a Work destination this sign-in may use.", ""},
		{"an address under the installation's domain that is nobody's", office, office.RedirectURIs[1], destinations{}, true,
			http.StatusBadRequest, "invalid_grant", "This address is not a Work destination this sign-in may use.", ""},
		{"a catalog that cannot be read", studio, studio.RedirectURIs[0], destinations{failure: errors.New("database unavailable")}, true,
			http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the deployable for this sign-in.", ""},
		{"a node with no catalog", office, office.RedirectURIs[0], nil, true,
			http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the deployable for this sign-in.", ""},
		// A CLIENT NOBODY LISTED HAS NO SESSION AT A DEPLOYABLE'S ADDRESS, with
		// deployable Work on or off. It used to be handed a MemQL OS session
		// there, whatever the address was (review finding I4). Everywhere
		// else it signs in to MemQL OS as it always did.
		{"a client nobody listed, at a deployable's address", unlisted, office.RedirectURIs[0], destinations{}, true,
			http.StatusBadRequest, "invalid_grant", "This address is not a Work destination this sign-in may use.", ""},
		{"a client nobody listed, at a deployable's address, with deployable Work switched off", unlisted, office.RedirectURIs[0], destinations{}, false,
			http.StatusBadRequest, "invalid_grant", "This address is not a Work destination this sign-in may use.", ""},
		{"a client nobody listed, at an address outside the installation", unlisted, callback("connector.example"), destinations{}, false,
			http.StatusOK, "", "", ""},
		{"a client nobody listed, on the person's own machine, on a node with no catalog", unlisted, "http://127.0.0.1:53211/callback", nil, false,
			http.StatusOK, "", "", ""},
		{"a client nobody listed, at an address outside the installation, on a node with no catalog", unlisted, callback("connector.example"), nil, false,
			http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the deployable for this sign-in.", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			engine := &exchangeEngine{client: test.client.ClientId, redirectURI: test.callback, selfRegistered: test.client.ClientId == unlisted.ClientId}
			server := newSSOTokenServer(t, ssoChallenge)
			server.Cfg.BaseURL = "https://identity." + destinationDomain
			server.Cfg.RegisteredClients = []identity.RegisteredClient{shell, studio, office, gone}
			server.Cfg.DeployableWorkEnabled = test.enabled
			server.Store = &identity.Store{Engine: engine}
			server.WorkSites = test.sites
			server.Logger = slog.New(slog.NewJSONHandler(&logs, nil))

			response := postToken(t, server, url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {ssoAuthCodePlain},
				"client_id":     {test.client.ClientId},
				"redirect_uri":  {test.callback},
				"code_verifier": {ssoVerifier},
			})

			body := response.Body.String()
			if response.Code != test.status {
				t.Fatalf("answered %d %s", response.Code, body)
			}
			if test.status != http.StatusOK {
				if !strings.Contains(body, `"`+test.code+`"`) || !strings.Contains(body, test.message) {
					t.Fatalf("answered %s; want %s: %s", body, test.code, test.message)
				}
				if len(engine.writes) != 0 {
					t.Fatalf("a refused exchange wrote %v; the code must stay unspent and no session may exist", engine.writes)
				}
				if test.message == identity.ErrDeployableWorkDisabled.Error() {
					return // the switch is the operator's own setting, not a fault to find
				}
				host := strings.TrimSuffix(strings.TrimPrefix(test.callback, "https://"), "/auth/callback")
				line := logs.String()
				if !strings.Contains(line, "token_work_destination_refused") || !strings.Contains(line, `"`+test.client.ClientId+`"`) || !strings.Contains(line, host) {
					t.Fatalf("no line names the refusal, the client and the address; logged: %q", line)
				}
				if strings.Contains(line, ssoAuthCodePlain) || strings.Contains(line, ssoVerifier) {
					t.Fatalf("the code or its verifier was logged: %q", line)
				}
				return
			}

			var minted struct {
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &minted); err != nil {
				t.Fatalf("decoding %s: %v", body, err)
			}
			if destination := tokenDestination(t, server.Issuer, minted.AccessToken); destination != test.scope {
				t.Fatalf("the token is for %q, want %q", destination, test.scope)
			}
			// The refresh credential carries the same destination, which is
			// what a later refresh is held to.
			if _, scope, _ := strings.Cut(minted.RefreshToken, "."); scope != test.scope {
				t.Fatalf("the refresh credential is for %q, want %q", scope, test.scope)
			}
			if !engine.wrote("consumeAuthCode") || !engine.wrote("createAuthSession") {
				t.Fatalf("the exchange wrote %v; want the code spent and a session row", engine.writes)
			}
		})
	}
}
