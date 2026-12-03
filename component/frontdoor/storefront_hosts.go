package frontdoor

import "strings"

// StorefrontTestingPrefix reserves a sibling under the same wildcard route
// and certificate as the production hostname. The sibling serves its site's sandbox candidate.
const StorefrontTestingPrefix = "test--"

// Domain bindings route to a site's serving bundle or its sandbox candidate.
// Bindings created before destinations have an empty value and serve the live bundle.
const (
	WebServing = "serving"
	WebSandbox = "sandbox"
)

func WebDestination(value string) string {
	if value == "" {
		return WebServing
	}
	return value
}

func WebSandboxKind(kind string) bool {
	return kind == "spa" || kind == "static" || kind == "shopify_storefront"
}

func StorefrontTestingHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	label, domain, ok := strings.Cut(host, ".")
	if !ok || label == "" || domain == "" || len(label)+len(StorefrontTestingPrefix) > 63 || strings.HasPrefix(label, StorefrontTestingPrefix) {
		return ""
	}
	return StorefrontTestingPrefix + host
}

// StorefrontProductionHost reverses only the reserved testing alias. The
// resolver must still require a web deployable on the exact canonical hostname;
// custom domains and account front doors cannot acquire aliases this way.
func StorefrontProductionHost(host string) (string, bool) {
	host = strings.ToLower(strings.TrimSpace(host))
	production, ok := strings.CutPrefix(host, StorefrontTestingPrefix)
	return production, ok && StorefrontTestingHost(production) == host
}
