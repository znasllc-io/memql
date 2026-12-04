// Package kimi projects the installed Kimi Code managed model into a private
// inference session. Hooks, plugins, MCP servers and arbitrary provider settings
// from a developer's working environment are deliberately outside that session.
package kimi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const ProAlias = "kimi-code/k3.1-pro"
const managed = "managed:kimi-code"

type provider struct {
	Type    string `toml:"type"`
	BaseURL string `toml:"base_url"`
	OAuth   struct {
		Storage string `toml:"storage"`
		Key     string `toml:"key"`
		Host    string `toml:"oauth_host"`
	} `toml:"oauth"`
}

type model struct {
	Provider      string   `toml:"provider"`
	Model         string   `toml:"model"`
	Context       int      `toml:"max_context_size"`
	Capabilities  []string `toml:"capabilities"`
	Efforts       []string `toml:"support_efforts"`
	DefaultEffort string   `toml:"default_effort"`
}

type catalog struct {
	Default   string              `toml:"default_model"`
	Providers map[string]provider `toml:"providers"`
	Models    map[string]model    `toml:"models"`
	Thinking  map[string]any      `toml:"thinking,omitempty"`
}

type Config struct {
	source  string
	Alias   string
	Model   string
	catalog catalog
}

func Home(userHome string) string {
	if root := os.Getenv("KIMI_CODE_HOME"); filepath.IsAbs(root) {
		return root
	}
	return filepath.Join(userHome, ".kimi-code")
}

func Load(root, requested string) (*Config, error) {
	alias := requested
	if alias == "" {
		alias = ProAlias
	}
	if !strings.HasPrefix(alias, "kimi-code/") {
		alias = "kimi-code/" + alias
	}
	raw, err := os.ReadFile(filepath.Join(root, "config.toml"))
	if err != nil {
		return nil, errors.New("Kimi Code has no readable config.toml")
	}
	var local catalog
	// Parser diagnostics may quote a credential from malformed configuration.
	if err = toml.Unmarshal(raw, &local); err != nil {
		return nil, errors.New("Kimi Code config.toml could not be read")
	}
	m, ok := local.Models[alias]
	if !ok || m.Model == "" || m.Provider != managed || alias != "kimi-code/"+m.Model {
		return nil, fmt.Errorf("Kimi Code has no managed model matching %q", alias)
	}
	p := local.Providers[m.Provider]
	official := (p.BaseURL == "https://api.kimi.ai/coding/v1" && p.OAuth.Host == "https://auth.kimi.ai") || (p.BaseURL == "https://api.kimi.com/coding/v1" && p.OAuth.Host == "https://auth.kimi.com")
	key, hasPrefix := strings.CutPrefix(p.OAuth.Key, "oauth/")
	if !official || p.Type != "kimi" || p.OAuth.Storage != "file" || !hasPrefix || !filepath.IsLocal(key) || filepath.Base(key) != key || !strings.HasPrefix(key, "kimi-code") {
		return nil, errors.New("Kimi Code needs a managed Kimi OAuth sign-in")
	}
	return &Config{source: root, Alias: alias, Model: m.Model, catalog: catalog{Default: alias, Providers: map[string]provider{managed: p}, Models: map[string]model{alias: m}}}, nil
}

func (c *Config) CredentialPath() string {
	key := filepath.Base(c.catalog.Providers[managed].OAuth.Key)
	return filepath.Join(c.source, "credentials", key+".json")
}

// Prepare keeps Kimi's native token refresh and file locking on the owner's
// canonical files. Only credentials and refresh locks are shared. Sessions,
// settings, hooks, skills and transcripts live under the disposable root.
func (c *Config) Prepare(root, effort string) error {
	projection := c.catalog
	if effort != "" {
		if !slices.Contains(projection.Models[c.Alias].Efforts, effort) {
			return fmt.Errorf("installed Kimi model %s does not offer effort %q", c.Model, effort)
		}
		projection.Thinking = map[string]any{"enabled": true, "effort": effort}
	}
	raw, err := toml.Marshal(projection)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(root, "config.toml"), raw, 0600); err != nil {
		return err
	}
	for _, dir := range []string{"credentials", "oauth"} {
		if err = os.Symlink(filepath.Join(c.source, dir), filepath.Join(root, dir)); err != nil {
			return err
		}
	}
	return nil
}

// Env removes ambient model, OAuth host and header overrides so the projected
// account and requested model are the only choices visible to the child.
func Env(home, root, effort string) []string {
	var env []string
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(key, "KIMI_") {
			env = append(env, key+"=")
		}
	}
	env = append(env, "HOME="+home, "KIMI_CODE_HOME="+root, "KIMI_DISABLE_TELEMETRY=1")
	if effort != "" {
		env = append(env, "KIMI_MODEL_THINKING_EFFORT="+effort)
	}
	return env
}
