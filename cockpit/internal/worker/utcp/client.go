// Package utcp discovers the MemQL session's tool manual and invokes its HTTP tools.
package utcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxBody = 4 << 20

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	endpoint    string
}

type Client struct {
	http       http.Client
	tools      map[string]Tool
	mu         sync.RWMutex
	credential string
}

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)

// Discover binds executable addresses to the authenticated manual's origin.
func Discover(ctx context.Context, transport *http.Client, endpoint, credential string) (*Client, error) {
	base, err := url.Parse(endpoint)
	if err != nil || base.Host == "" || base.User != nil || base.Fragment != "" || base.RawQuery != "" || !strings.HasSuffix(base.Path, "/utcp") || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, errors.New("invalid UTCP manual endpoint")
	}
	if strings.TrimSpace(credential) == "" {
		return nil, errors.New("missing UTCP session credential")
	}
	if transport == nil {
		transport = http.DefaultClient
	}
	client := &Client{http: *transport, tools: make(map[string]Tool), credential: credential}
	client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, err := client.request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	var manual struct {
		Version       string `json:"utcp_version"`
		ManualVersion string `json:"manual_version"`
		Tools         []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Inputs      struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"inputs"`
			Template struct {
				Type      string `json:"call_template_type"`
				Method    string `json:"http_method"`
				URL       string `json:"url"`
				BodyField string `json:"body_field"`
			} `json:"tool_call_template"`
		} `json:"tools"`
	}
	if json.Unmarshal(raw, &manual) != nil || manual.Version != "1.1.0" || manual.ManualVersion == "" {
		return nil, errors.New("invalid UTCP 1.1.0 manual")
	}
	for _, t := range manual.Tools {
		address, err := base.Parse(t.Template.URL)
		schema := t.Inputs.Properties["request"]
		var object struct {
			Type string `json:"type"`
		}
		if err != nil || !toolName.MatchString(t.Name) || address.Scheme != base.Scheme || address.Host != base.Host || address.User != nil || address.RawQuery != "" || address.Fragment != "" || address.EscapedPath() != base.EscapedPath()+"/tools/"+t.Name || t.Template.Type != "http" || t.Template.Method != "POST" || t.Template.BodyField != "request" || json.Unmarshal(schema, &object) != nil || object.Type != "object" {
			return nil, fmt.Errorf("invalid UTCP HTTP tool %q", t.Name)
		}
		if _, ok := client.tools[t.Name]; ok {
			return nil, fmt.Errorf("duplicate UTCP tool %q", t.Name)
		}
		client.tools[t.Name] = Tool{t.Name, t.Description, schema, address.String()}
	}
	for _, name := range []string{"next_task", "submit"} {
		if _, ok := client.tools[name]; !ok {
			return nil, fmt.Errorf("UTCP session manual is missing %s", name)
		}
	}
	return client, nil
}

func (c *Client) Tools() []Tool {
	out := make([]Tool, 0, len(c.tools))
	for _, t := range c.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (c *Client) Renew(credential string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.credential = credential
}

func (c *Client) Call(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	t, ok := c.tools[name]
	if !ok {
		return nil, fmt.Errorf("UTCP tool %q is not in the current session manual", name)
	}
	body := bytes.TrimSpace(args)
	if len(body) == 0 || len(body) > maxBody || body[0] != '{' || !json.Valid(body) {
		return nil, errors.New("UTCP tool arguments must be a JSON object")
	}
	return c.request(ctx, http.MethodPost, t.endpoint, body)
}

func (c *Client) request(ctx context.Context, method, address string, args []byte) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(args))
	if err != nil {
		return nil, err
	}
	c.mu.RLock()
	req.Header.Set("Authorization", "Bearer "+c.credential)
	c.mu.RUnlock()
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("UTCP transport: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("UTCP %s returned HTTP %d", method, resp.StatusCode)
	}
	// A screenshot can carry both its receipt and the same image as a media block.
	limit := int64(maxBody)
	if method == http.MethodPost {
		limit = 16 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit || !json.Valid(raw) {
		return nil, errors.New("invalid or oversized UTCP JSON response")
	}
	return raw, nil
}
