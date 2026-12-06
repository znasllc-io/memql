package identity

import (
	"strings"
	"testing"
)

// A registered client may declare the one installed deployable it signs in
// to. The declaration is what tells sign-in that a product's own front
// address belongs to that deployable, and that this client is never handed a
// session for MemQL OS (work_scope.go).
func TestAClientDeclaresTheDeployableItSignsInTo(t *testing.T) {
	t.Setenv("MEMQL_IDENTITY_REGISTERED_CLIENTS",
		`[{"clientId":"shell","redirectURIs":["https://os.memql.example.test/auth/callback"]}]`)
	t.Setenv("MEMQL_IDENTITY_EXTRA_REGISTERED_CLIENTS",
		`[{"clientId":"studio","name":"Studio","site":"studio-app","redirectURIs":["https://studio.memql.example.test/auth/callback"]}]`)

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		t.Fatalf("LoadConfigFromEnv: %v", err)
	}
	if studio := cfg.FindClient("studio"); studio == nil || studio.Site != "studio-app" {
		t.Fatalf("studio = %+v, want the declared deployable", studio)
	}
	if shell := cfg.FindClient("shell"); shell == nil || shell.Site != "" {
		t.Fatalf("shell = %+v; a client that declares nothing is bound to nothing", shell)
	}
}

// A client present in both lists is one client. Its declaration must survive
// the merge whichever list carries it, because a declaration that was dropped
// makes the client an ordinary one, and an ordinary client's sign-in at a
// product's front address is refused with nothing naming the cause.
func TestAClientInBothListsKeepsItsDeployable(t *testing.T) {
	const base = `[{"clientId":"studio"%s,"redirectURIs":["https://studio.memql.example.test/auth/callback"]}]`
	const extra = `[{"clientId":"studio"%s,"redirectURIs":["http://localhost:5173/auth/callback"]}]`
	site := func(label string) string {
		if label == "" {
			return ""
		}
		return `,"site":"` + label + `"`
	}

	for _, test := range []struct {
		name, base, extra string
	}{
		{"declared in the first list", "studio-app", ""},
		{"declared in the extras", "", "studio-app"},
		{"declared the same in both", "studio-app", "studio-app"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("MEMQL_IDENTITY_REGISTERED_CLIENTS", strings.Replace(base, "%s", site(test.base), 1))
			t.Setenv("MEMQL_IDENTITY_EXTRA_REGISTERED_CLIENTS", strings.Replace(extra, "%s", site(test.extra), 1))
			cfg, err := LoadConfigFromEnv()
			if err != nil {
				t.Fatalf("LoadConfigFromEnv: %v", err)
			}
			studio := cfg.FindClient("studio")
			if studio == nil || studio.Site != "studio-app" || len(studio.RedirectURIs) != 2 {
				t.Fatalf("studio = %+v, want one client, both callbacks, bound to studio-app", studio)
			}
		})
	}

	// Two different deployables for one client is a configuration error.
	// Picking either would sign people in to the wrong one.
	t.Setenv("MEMQL_IDENTITY_REGISTERED_CLIENTS", strings.Replace(base, "%s", site("studio-app"), 1))
	t.Setenv("MEMQL_IDENTITY_EXTRA_REGISTERED_CLIENTS", strings.Replace(extra, "%s", site("other-app"), 1))
	_, err := LoadConfigFromEnv()
	if err == nil {
		t.Fatal("LoadConfigFromEnv() = nil error for one client bound to two deployables")
	}
	for _, named := range []string{"studio", "studio-app", "other-app"} {
		if !strings.Contains(err.Error(), named) {
			t.Fatalf("the refusal %q does not name %q", err, named)
		}
	}
}

// The declaration is the label of the deployable's own address,
// <label>.<domain>. Anything else is refused at load: a value that could
// never name a deployable would only surface as a sign-in that fails.
func TestAClientsDeployableIsOneAddressLabel(t *testing.T) {
	for _, label := range []string{
		"studio-app.memql.example.test", // a whole address, not its label
		"Studio-App",
		"studio app",
		"studio_app",
		"-studio",
		"studio-",
		"test--studio-app", // the sandbox's name is never the deployable
		strings.Repeat("a", 64),
	} {
		t.Run(label, func(t *testing.T) {
			t.Setenv("MEMQL_IDENTITY_REGISTERED_CLIENTS", "")
			t.Setenv("MEMQL_IDENTITY_EXTRA_REGISTERED_CLIENTS",
				`[{"clientId":"studio","site":"`+label+`","redirectURIs":["https://studio.memql.example.test/auth/callback"]}]`)
			_, err := LoadConfigFromEnv()
			if err == nil {
				t.Fatalf("site %q was accepted", label)
			}
			if !strings.Contains(err.Error(), "studio") || !strings.Contains(err.Error(), "site") {
				t.Fatalf("the refusal %q names neither the client nor the field", err)
			}
		})
	}

	for _, label := range []string{"studio-app", "a", "app2", strings.Repeat("a", 57)} {
		t.Setenv("MEMQL_IDENTITY_REGISTERED_CLIENTS", "")
		t.Setenv("MEMQL_IDENTITY_EXTRA_REGISTERED_CLIENTS",
			`[{"clientId":"studio","site":"`+label+`","redirectURIs":["https://studio.memql.example.test/auth/callback"]}]`)
		if _, err := LoadConfigFromEnv(); err != nil {
			t.Fatalf("site %q was refused: %v", label, err)
		}
	}
}
