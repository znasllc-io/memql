package calls

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
)

// A Calls environment owns a real platform site identity, used by sessions,
// account keys, the wallet, operations, scheduled work and tester access codes.
// The website can retain its existing identity as the sandbox on cutover. A
// separate, draft runtime site then owns fresh production accounts. The edge
// borrows the website's owner and the BFF independently checks the runtime row.
type Destinations struct {
	Website          string `json:"websiteSiteId"`
	Sandbox          string `json:"sandboxSiteId"`
	Production       string `json:"productionSiteId"`
	SandboxHost      string `json:"sandboxHost"`
	ProductionHost   string `json:"productionHost"`
	SandboxPasskeyRP string `json:"sandboxPasskeyRP"`
}

var destinationSiteID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func InstalledDestinations() (Destinations, error) {
	raw := strings.TrimSpace(os.Getenv("MEMQL_CALLS_DESTINATIONS"))
	if raw == "" {
		return Destinations{}, nil
	}
	var d Destinations
	if err := json.Unmarshal([]byte(raw), &d); err != nil || !destinationSiteID.MatchString(d.Website) || !destinationSiteID.MatchString(d.Sandbox) || !destinationSiteID.MatchString(d.Production) || d.Sandbox == d.Production {
		return Destinations{}, errors.New("invalid Calls destination identities")
	}
	for _, host := range []string{d.SandboxHost, d.ProductionHost} {
		if host == "" || !validDestinationHost(host) {
			return Destinations{}, errors.New("invalid Calls destination host")
		}
	}
	if d.SandboxHost == d.ProductionHost {
		return Destinations{}, errors.New("Calls destinations must have separate origins")
	}
	if d.SandboxPasskeyRP != "" && d.SandboxPasskeyRP != d.SandboxHost && (d.SandboxPasskeyRP != d.ProductionHost || !strings.HasSuffix(d.SandboxHost, "."+d.ProductionHost)) {
		return Destinations{}, errors.New("invalid historical sandbox passkey domain")
	}
	return d, nil
}

func validDestinationHost(host string) bool {
	if len(host) > 253 || strings.Count(host, ".") < 1 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// A runtime used behind another website has no standalone public Calls entry.
// An unconfigured sandbox must never borrow its production sessions or wallet.
func (d Destinations) Runtime(website string, sandbox bool) string {
	if d.Website != "" && d.Website == website {
		if sandbox {
			return d.Sandbox
		}
		return d.Production
	}
	if sandbox || website == d.Sandbox || website == d.Production {
		return ""
	}
	return website
}
