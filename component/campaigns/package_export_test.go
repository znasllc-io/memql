package campaigns

import (
	"context"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// package_export_test.go -- what the email export decides without a database:
// the slug a template's name makes, and the arguments it refuses before it
// reads anything. Every rule against stored rows (the files and pictures, the
// sync stamp, the slugs a package already holds, an unreadable picture, the
// answer's limit, and the round trip through the seed) runs on the DB lane, in
// package_export_db_test.go.

// TestExportSlugFromName: a template with no file of its own is named for its
// name, as a package names its files: lowercase letters, digits and single
// dashes, at most 80, and "email" when nothing of the name is left.
func TestExportSlugFromName(t *testing.T) {
	for name, want := range map[string]string{
		"Welcome":                      "welcome",
		"  Welcome back!  ":            "welcome-back",
		"Order #1042 -- shipped":       "order-1042-shipped",
		"Ünïcode café":                 "n-code-caf",
		"!!!":                          "email",
		"":                             "email",
		"a" + strings.Repeat("-b", 60): "a" + strings.Repeat("-b", 39),
	} {
		got := slugFromName(name)
		if got != want {
			t.Errorf("slugFromName(%q) = %q, want %q", name, got, want)
		}
		if len(got) > 80 || !packageTemplatePathPattern.MatchString("templates/"+got+".email.json") {
			t.Errorf("slugFromName(%q) = %q, which is not a package file's slug", name, got)
		}
	}
}

// TestExportRefusesItsArgumentsBeforeReading: an export with no organization,
// no package, a package name no package could have, or a template list that is
// not one is refused with its sentence, before the engine is asked anything.
func TestExportRefusesItsArgumentsBeforeReading(t *testing.T) {
	engine := &originEngine{}
	w := newTestWorker(t, engine, &recordingSender{})
	w.templateGate, w.brandGate = (&layoutGateLog{}).acquire, (&layoutGateLog{}).acquire
	person := auth.ContextWithUserActor(context.Background(), testOwner)
	for name, c := range map[string]struct {
		ctx  context.Context
		args map[string]any
		want error
	}{
		"nobody signed in":              {context.Background(), map[string]any{"accountId": "acme", "package": "acme-site"}, errExportOrganization},
		"no organization":               {person, map[string]any{"package": "acme-site"}, errExportOrganization},
		"no package":                    {person, map[string]any{"accountId": "acme"}, errSeedPackage},
		"a package on two lines":        {person, map[string]any{"accountId": "acme", "package": "acme\nsite"}, errSeedPackage},
		"templates not a list":          {person, map[string]any{"accountId": "acme", "package": "acme-site", "templateIds": "t1"}, errExportTemplates},
		"a template id that is not one": {person, map[string]any{"accountId": "acme", "package": "acme-site", "templateIds": []any{"t 1"}}, errExportTemplates},
	} {
		_, err := w.handleExportEmail(c.ctx, c.args, 0)
		if err != c.want {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
	}
	if n := len(engine.calls); n != 0 {
		t.Fatalf("a refused export asked the engine %d times", n)
	}
}
