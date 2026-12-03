package memql

import (
	"slices"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

func TestMeliAppCatalogRequiresDataAndAppInSameOrganization(t *testing.T) {
	global := []auth.Decision{
		{Verb: auth.VerbRead, Resource: "app:ask", Held: true},
		{Verb: auth.VerbRead, Resource: "app:pipelines", Held: true},
	}
	organizations := []OrganizationCapability{
		{AccountID: "a", Verb: auth.VerbRead, Resource: "app:pipelines", Effect: auth.GrantAllow},
		{AccountID: "b", Verb: auth.VerbRead, Resource: "data", Effect: auth.GrantAllow},
	}
	hidden := appCatalogFor(global, organizations)
	if !slices.Equal(hidden.Readable, []string{"app:ask"}) || slices.ContainsFunc(hidden.Apps, func(a AppSummary) bool { return a.ID == "pipelines" }) {
		t.Fatalf("combined permissions from different organizations: %+v", hidden)
	}
	organizations[1].AccountID = "a"
	visible := appCatalogFor(global, organizations)
	if !slices.Contains(visible.Readable, "app:pipelines") || !slices.Contains(visible.Apps, AppSummary{ID: "pipelines", Name: "Pipelines"}) || hidden.AccessKey == visible.AccessKey {
		t.Fatalf("authorized app or access change lost: %+v", visible)
	}
}
