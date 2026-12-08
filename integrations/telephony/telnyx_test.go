package telephony

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type recordedRequest struct {
	Method string
	Path   string
	Key    string
	Body   string
}

func recordedTelnyx(t *testing.T, handler http.HandlerFunc) (*TelnyxProvider, *[]recordedRequest) {
	t.Helper()
	requests := []recordedRequest{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, recordedRequest{Method: r.Method, Path: r.URL.RequestURI(), Key: r.Header.Get("Idempotency-Key"), Body: string(body)})
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	provider, err := NewTelnyxProvider(TelnyxConfig{APIKey: "test-key", BaseURL: server.URL + "/v2", ConnectionID: "connection-1", MessagingProfileID: "profile-1", HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return provider, &requests
}

func TestTelnyxNumberLifecycle(t *testing.T) {
	provider, requests := recordedTelnyx(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v2/available_phone_numbers":
			_, _ = io.WriteString(w, `{"data":[{"phone_number":"+15550100100","cost_information":{"monthly_cost":"1.00","upfront_cost":"0.50","currency":"USD"},"features":[{"name":"voice"},{"name":"sms"}],"region_information":[{"region_type":"country_code","region_name":"US"}]}]}`)
		case r.URL.Path == "/v2/number_orders" && r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"data":{"id":"order-1","status":"success","customer_reference":"order-operation-1","phone_numbers":[{"id":"number-1","phone_number":"+15550100100","phone_number_type":"local","country_iso_alpha2":"US","status":"success","requirements_status":"approved"}]}}`)
		case r.URL.Path == "/v2/number_orders" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"data":[{"id":"order-1","status":"success","customer_reference":"order-operation-1","phone_numbers":[{"id":"number-1","phone_number":"+15550100100"}]}]}`)
		case r.URL.Path == "/v2/phone_numbers/number-1" && r.Method == http.MethodPatch:
			_, _ = io.WriteString(w, `{"data":{"id":"number-1","phone_number":"+15550100100","status":"active"}}`)
		case r.URL.Path == "/v2/phone_numbers/number-1" && r.Method == http.MethodDelete:
			_, _ = io.WriteString(w, `{}`)
		default:
			http.Error(w, `{"errors":[{"code":"10004"}]}`, http.StatusNotFound)
		}
	})
	ctx := context.Background()
	found, err := provider.SearchNumbers(ctx, NumberQuery{CountryCode: "US", AreaCode: "555", Limit: 1})
	if err != nil || len(found) != 1 || found[0].MonthlyCostMicros != 1_000_000 || found[0].UpfrontCostMicros != 500_000 || found[0].ProviderID != "+15550100100" {
		t.Fatalf("search = %+v, %v", found, err)
	}
	order, err := provider.OrderNumber(ctx, found[0], "order-operation-1")
	if err != nil || order.ID != "order-1" || order.Number.ProviderID != "number-1" {
		t.Fatalf("order = %+v, %v", order, err)
	}
	if _, err := provider.NumberOrderByReference(ctx, "order-operation-1"); err != nil {
		t.Fatal(err)
	}
	configured, err := provider.ConfigureNumber(ctx, order.Number)
	if err != nil || configured.Status != "active" {
		t.Fatalf("configure = %+v, %v", configured, err)
	}
	if err := provider.ReleaseNumber(ctx, configured); err != nil {
		t.Fatal(err)
	}
	got := *requests
	if !strings.HasPrefix(got[0].Path, "/v2/available_phone_numbers?") || !strings.Contains(got[0].Path, "filter%5Bcountry_code%5D=US") || !strings.Contains(got[0].Path, "filter%5Blimit%5D=1") {
		t.Errorf("search path = %s", got[0].Path)
	}
	if got[1].Key != "" || !strings.Contains(got[1].Body, `"customer_reference":"order-operation-1"`) || !strings.Contains(got[1].Body, `"connection_id":"connection-1"`) {
		t.Errorf("order request = %+v", got[1])
	}
	if !strings.Contains(got[3].Body, `"messaging_profile_id":"profile-1"`) {
		t.Errorf("configuration request = %+v", got[3])
	}
}

func TestTelnyxMessageMappingAndReplayContract(t *testing.T) {
	provider, requests := recordedTelnyx(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"data":{"id":"message-1","direction":"outbound","type":"MMS","from":{"phone_number":"+15550100100"},"to":[{"phone_number":"+15550100200","status":"queued"}],"text":"hello","media":[{"url":"https://cdn.example.com/a.png"}],"parts":1,"cost":{"amount":"0.0200","currency":"USD"},"received_at":"2026-12-06T12:00:00Z"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"id":"message-1","direction":"outbound","type":"MMS","from":{"phone_number":"+15550100100"},"to":[{"phone_number":"+15550100200","status":"delivered"}],"text":"hello","parts":1,"cost":{"amount":"0.0200","currency":"USD"},"completed_at":"2026-12-06T12:01:00Z"}}`)
	})
	input := MessageInput{NumberID: "number-1", From: "+15550100100", To: "+15550100200", Text: "hello", MediaURLs: []string{"https://cdn.example.com/a.png"}, IdempotencyKey: "message-operation-1"}
	message, err := provider.SendMessage(context.Background(), input)
	if err != nil || message.ProviderID != "message-1" || !message.CostKnown || message.CostMicros != 20_000 || message.Kind != "MMS" || message.NumberID != "number-1" {
		t.Fatalf("message = %+v, %v", message, err)
	}
	read, err := provider.Message(context.Background(), message.ProviderID)
	if err != nil || read.Status != "delivered" || read.FinalizedAt.IsZero() {
		t.Fatalf("read = %+v, %v", read, err)
	}
	got := *requests
	if got[0].Key != input.IdempotencyKey || !strings.Contains(got[0].Body, `"media_urls":["https://cdn.example.com/a.png"]`) || !strings.Contains(got[0].Body, `"type":"MMS"`) {
		t.Errorf("message request = %+v", got[0])
	}
}

func TestTelnyxPortLifecycle(t *testing.T) {
	provider, requests := recordedTelnyx(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v2/portability_checks":
			_, _ = io.WriteString(w, `{"data":[{"phone_number":"+15550100200","portable":true,"fast_portable":true}]}`)
		case r.URL.Path == "/v2/porting_orders" && r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"data":[{"id":"port-1","customer_reference":"port-operation-1","status":{"value":"draft"},"phone_numbers":[{"phone_number":"+15550100200"}]}]}`)
		case r.URL.Path == "/v2/porting_orders/port-1" && r.Method == http.MethodPatch:
			_, _ = io.WriteString(w, `{"data":{"id":"port-1","status":{"value":"draft"},"requirements_met":true,"phone_numbers":[{"phone_number":"+15550100200"}]}}`)
		case r.URL.Path == "/v2/porting_orders/port-1/actions/confirm":
			_, _ = io.WriteString(w, `{"data":{"id":"port-1","status":{"value":"in-process"},"requirements_met":true,"messaging":{"messaging_port_status":"pending"},"phone_numbers":[{"phone_number":"+15550100200"}]}}`)
		case r.URL.Path == "/v2/porting_orders" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"data":[{"id":"port-1","customer_reference":"port-operation-1","status":{"value":"in-process"},"phone_numbers":[{"phone_number":"+15550100200"}]}]}`)
		default:
			http.Error(w, `{"errors":[{"code":"10004"}]}`, http.StatusNotFound)
		}
	})
	ctx := context.Background()
	portable, err := provider.CheckPortability(ctx, "+15550100200")
	if err != nil || !portable.Portable || !portable.FastPortable {
		t.Fatalf("portability = %+v, %v", portable, err)
	}
	order, err := provider.CreatePortOrder(ctx, PortInput{E164: "+15550100200", IdempotencyKey: "port-operation-1"})
	if err != nil || order.ProviderID != "port-1" || order.Status != "draft" {
		t.Fatalf("create = %+v, %v", order, err)
	}
	updated, err := provider.UpdatePortOrder(ctx, order.ProviderID, PortDetails{AccountHolder: "Example Person", AuthorizedPerson: "Example Person", AccountNumber: "account-1", PIN: "1234", StreetAddress: "1 Main St", Locality: "Town", CountryCode: "US", LOADocumentID: "loa-1"})
	if err != nil || !updated.RequirementsMet {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	submitted, err := provider.SubmitPortOrder(ctx, order.ProviderID)
	if err != nil || submitted.Status != "in-process" || submitted.MessagingStatus != "pending" {
		t.Fatalf("submit = %+v, %v", submitted, err)
	}
	if _, err := provider.PortOrderByReference(ctx, "port-operation-1"); err != nil {
		t.Fatal(err)
	}
	got := *requests
	if !strings.Contains(got[2].Body, `"pin_passcode":"1234"`) || !strings.Contains(got[2].Body, `"loa":"loa-1"`) || !strings.Contains(got[2].Body, `"messaging_profile_id":"profile-1"`) {
		t.Errorf("port update request = %+v", got[2])
	}
}

func TestTelnyxSideEffectOutcomes(t *testing.T) {
	provider, _ := recordedTelnyx(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			http.Error(w, `{"errors":[{"code":"10000"}]}`, http.StatusInternalServerError)
			return
		}
		http.Error(w, `{"errors":[{"code":"10000"}]}`, http.StatusInternalServerError)
	})
	n := Number{ProviderID: "+15550100100", E164: "+15550100100"}
	if _, err := provider.OrderNumber(context.Background(), n, "order-operation-1"); !IsUncertain(err) {
		t.Fatalf("write 500 = %v", err)
	}
	if _, err := provider.NumberOrder(context.Background(), "order-1"); IsUncertain(err) {
		t.Fatalf("read 500 = %v", err)
	}
	provider.http = &http.Client{Timeout: time.Millisecond, Transport: &http.Transport{}}
	if _, err := provider.OrderNumber(context.Background(), n, "order-operation-1"); !IsUncertain(err) {
		t.Fatalf("transport failure = %v", err)
	}
}

func TestTelnyxConfigAndErrorsDoNotExposeCredentials(t *testing.T) {
	if _, err := NewTelnyxProvider(TelnyxConfig{}); !errorsIs(err, ErrUnavailable) {
		t.Fatalf("empty config = %v", err)
	}
	provider, _ := recordedTelnyx(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"errors":[{"code":"10009","title":"bad key","detail":"secret response detail"}]}`, http.StatusUnauthorized)
	})
	_, err := provider.SearchNumbers(context.Background(), NumberQuery{})
	if err == nil || strings.Contains(err.Error(), "test-key") || strings.Contains(err.Error(), "secret response detail") {
		t.Fatalf("error exposed provider material: %v", err)
	}
}

func errorsIs(err, target error) bool {
	return err != nil && (err == target || strings.Contains(err.Error(), target.Error()))
}
