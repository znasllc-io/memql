package telephony

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultTelnyxBaseURL = "https://api.telnyx.com/v2"

type CallBackend interface {
	StartCall(context.Context, CallInput) (Call, error)
	EndCall(context.Context, Call) error
	Call(context.Context, Call) (Call, error)
}

type TelnyxConfig struct {
	APIKey             string
	BaseURL            string
	ConnectionID       string
	MessagingProfileID string
	HTTPClient         *http.Client
	Calls              CallBackend
}

type TelnyxProvider struct {
	apiKey             string
	baseURL            string
	connectionID       string
	messagingProfileID string
	http               *http.Client
	calls              CallBackend
}

func NewTelnyxProvider(cfg TelnyxConfig) (*TelnyxProvider, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("%w: Telnyx API key is required", ErrUnavailable)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultTelnyxBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: Telnyx base URL must be an HTTPS URL without credentials or query", ErrInvalid)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &TelnyxProvider{apiKey: cfg.APIKey, baseURL: base, connectionID: cfg.ConnectionID, messagingProfileID: cfg.MessagingProfileID, http: client, calls: cfg.Calls}, nil
}

func (p *TelnyxProvider) do(ctx context.Context, operation, method, path, idempotencyKey string, input, output any, sideEffect bool) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("%w: encode %s", ErrInvalid, operation)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("%w: build %s", ErrInvalid, operation)
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		if !ValidOperationID(idempotencyKey) {
			return fmt.Errorf("%w: invalid idempotency key", ErrInvalid)
		}
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		if sideEffect {
			return Uncertain(fmt.Errorf("%s transport: %w", operation, err))
		}
		return fmt.Errorf("%w: %s transport: %v", ErrUnavailable, operation, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		if sideEffect {
			return Uncertain(fmt.Errorf("%s response: %w", operation, err))
		}
		return fmt.Errorf("%w: read %s response", ErrUnavailable, operation)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Errors []struct {
				Code string `json:"code"`
				Meta struct {
					Retryable bool `json:"retryable"`
				} `json:"meta"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(data, &envelope)
		code := ""
		retryable := resp.StatusCode == 429 || resp.StatusCode >= 500
		if len(envelope.Errors) > 0 {
			code = envelope.Errors[0].Code
			retryable = retryable || envelope.Errors[0].Meta.Retryable
		}
		providerErr := &ProviderError{Operation: operation, Status: resp.StatusCode, Code: code, Retryable: retryable}
		if sideEffect && resp.StatusCode >= 500 {
			return Uncertain(providerErr)
		}
		return providerErr
	}
	if output != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, output); err != nil {
			if sideEffect {
				return Uncertain(fmt.Errorf("%s returned invalid JSON: %w", operation, err))
			}
			return fmt.Errorf("%w: decode %s response", ErrUnavailable, operation)
		}
	}
	return nil
}

func (p *TelnyxProvider) StartCall(ctx context.Context, in CallInput) (Call, error) {
	if p.calls == nil {
		return Call{}, ErrUnavailable
	}
	return p.calls.StartCall(ctx, in)
}
func (p *TelnyxProvider) EndCall(ctx context.Context, call Call) error {
	if p.calls == nil {
		return ErrUnavailable
	}
	return p.calls.EndCall(ctx, call)
}
func (p *TelnyxProvider) Call(ctx context.Context, call Call) (Call, error) {
	if p.calls == nil {
		return Call{}, ErrUnavailable
	}
	return p.calls.Call(ctx, call)
}
