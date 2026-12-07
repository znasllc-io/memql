package calls

import (
	"strings"
	"testing"
)

func TestDestinationSelectionPreservesHistoricalTesters(t *testing.T) {
	t.Setenv("MEMQL_CALLS_DESTINATIONS", `{"websiteSiteId":"old","sandboxSiteId":"old","productionSiteId":"fresh","sandboxHost":"sandbox.example.com","productionHost":"example.com","sandboxPasskeyRP":"example.com"}`)
	d, err := InstalledDestinations()
	if err != nil {
		t.Fatal(err)
	}
	if d.Runtime("old", true) != "old" || d.Runtime("old", false) != "fresh" || d.Runtime("fresh", false) != "" || d.Runtime("unrelated", true) != "" || d.Runtime("unrelated", false) != "unrelated" {
		t.Fatal("the two origins do not select separate runtime sites")
	}
	t.Setenv("MEMQL_CALLS_DESTINATIONS", strings.Replace(`{"websiteSiteId":"old","sandboxSiteId":"old","productionSiteId":"fresh","sandboxHost":"sandbox.example.com","productionHost":"example.com"}`, "fresh", "v1:platform:site:old", 1))
	if _, err := InstalledDestinations(); err == nil {
		t.Fatal("accepted a qualified id that aliases a different destination")
	}
	t.Setenv("MEMQL_CALLS_DESTINATIONS", `{"websiteSiteId":"old","sandboxSiteId":"old","productionSiteId":"old"}`)
	if _, err := InstalledDestinations(); err == nil {
		t.Fatal("accepted a shared wallet")
	}
}

func TestDestinationSelectionCanKeepProductionInPlace(t *testing.T) {
	t.Setenv("MEMQL_CALLS_DESTINATIONS", `{"websiteSiteId":"current","sandboxSiteId":"fresh-sandbox","productionSiteId":"current","sandboxHost":"test--calls.example.com","productionHost":"calls.example.com"}`)
	d, err := InstalledDestinations()
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Runtime("current", true); got != "fresh-sandbox" {
		t.Fatalf("sandbox runtime = %q", got)
	}
	if got := d.Runtime("current", false); got != "current" {
		t.Fatalf("production runtime = %q", got)
	}
	if got := d.Runtime("fresh-sandbox", false); got != "" {
		t.Fatalf("backing sandbox has a direct production entry: %q", got)
	}
}
