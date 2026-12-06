package identity

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// shellhome.go -- memql#4144, repointed at MemQL OS by epic memql#4984.
//
// #3324 retired the server-rendered /admin/* console and the post-setup and
// authenticated-/login happy paths still sent the browser there (410). The
// live console was then the portal site on the cluster domain; memql#4984
// retired the portal in turn, and the console is now the MemQL OS shell at
// os.<clusterDomain>.
//
// This file was portal.go and the function was PortalHomeURL. Renaming both
// rather than leaving the old names pointing at a new host is the pre-release
// no-shims rule: a helper called PortalHomeURL that returns an os.<d> URL is a
// name that lies to the next reader, and the compiler is the only thing that
// can find every caller.

// ShellHomeURL is where a first-party sign-in should land when there is no
// relying-party callback and no post-login cookie.
//
// clusterDomain wins (the /setup wizard value). Otherwise identity. is
// rewritten to os. on the identity BaseURL host. Empty means the caller cannot
// name the shell origin and must not fall back to /admin/.
func ShellHomeURL(clusterDomain, identityBaseURL string) string {
	if d := strings.TrimSpace(clusterDomain); d != "" {
		d = strings.TrimPrefix(d, ".")
		return "https://os." + d + "/"
	}
	raw := strings.TrimSpace(identityBaseURL)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Host
	const prefix = "identity."
	if !strings.HasPrefix(host, prefix) {
		return ""
	}
	u.Host = "os." + strings.TrimPrefix(host, prefix)
	u.Path = "/"
	u.RawQuery = ""
	u.Fragment = ""
	if u.Scheme == "" {
		u.Scheme = "https"
	}
	return u.String()
}

// ClusterDomainFor names the cluster's apex domain, by ShellHomeURL's two
// rules in ShellHomeURL's order: the /setup wizard's value wins, otherwise the
// identity BaseURL's host with its `identity.` label removed. Empty means it
// cannot be named, and a caller composing URLs from it must not guess.
//
// A function rather than a second copy of those rules, because the two have to
// agree: a page that named the shell at one domain and an app's homepage at
// another would be describing two clusters.
func ClusterDomainFor(clusterDomain, identityBaseURL string) string {
	if d := strings.Trim(strings.TrimSpace(clusterDomain), "."); d != "" {
		return d
	}
	u, err := url.Parse(strings.TrimSpace(identityBaseURL))
	if err != nil || u.Host == "" {
		return ""
	}
	const prefix = "identity."
	host := u.Hostname()
	if !strings.HasPrefix(host, prefix) {
		return ""
	}
	return strings.TrimPrefix(host, prefix)
}

// DefaultPostLoginLanding is the happy-path dest after setup or a bare /login
// revisit. Never /admin/. /me is the same-origin fallback when the shell origin
// cannot be named.
func DefaultPostLoginLanding(clusterDomain, identityBaseURL string) string {
	if u := ShellHomeURL(clusterDomain, identityBaseURL); u != "" {
		return u
	}
	return "/me"
}

// ShellOrigin is the origin of MemQL OS on this installation, or "" when the
// identity base URL does not say where that is.
//
// MemQL OS is a passkey client like any other in PasskeyClientOrigins, and it
// is ALSO the page that renders identity's own screens, the sign-in screen for
// every client among them (web.nativeUI sends a browser there). That second
// fact is what the two callers of this ask about, and no other passkey client
// has it: a sign-in asserted there may name any client
// (webauthn.Ceremony.IssuersOwnPage), and identity's passkey window answers it
// (web.passkeyWindowOpeners).
func (c Config) ShellOrigin() string {
	return strings.TrimSuffix(ShellHomeURL("", c.BaseURL), "/")
}

// PasskeyClientOrigins lists the installed browser clients that can request a
// passkey for the identity RP. Neither an OAuth registration nor a request
// header can add an origin to this list.
//
// BEING ON THIS LIST IS PERMISSION TO PROMPT ON ONE'S OWN PAGE, and nothing
// more. It does not make a page one of identity's: see ShellOrigin for the one
// client that is.
func (c Config) PasskeyClientOrigins() []string {
	osOrigin := c.ShellOrigin()
	if osOrigin == "" {
		return nil
	}
	if c.PlanFrameOrigin != "" && c.PlanFrameOrigin != osOrigin {
		return []string{osOrigin, c.PlanFrameOrigin}
	}
	return []string{osOrigin}
}

// PlanFrameParents contains only the installed parents of the identity-hosted
// plan button. Additional frame parents do not become general passkey clients.
func (c Config) PlanFrameParents() []string {
	var parents []string
	if c.PlanFrameOrigin != "" {
		parents = append(parents, c.PlanFrameOrigin)
	}
	for _, origin := range c.PlanFrameOrigins {
		if !slices.Contains(parents, origin) {
			parents = append(parents, origin)
		}
	}
	return parents
}

// ValidatePlanFrameOrigin enforces an exact, browser-serializable HTTPS origin.
func ValidatePlanFrameOrigin(origin string) error {
	canonical, err := ValidateCORSOrigin(origin)
	if err != nil || canonical != origin || !strings.HasPrefix(origin, "https://") {
		return fmt.Errorf("plan frame origin %q must be a canonical HTTPS origin", origin)
	}
	return nil
}
