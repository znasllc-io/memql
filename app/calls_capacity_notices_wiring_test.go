package app

// calls_capacity_notices_wiring_test.go -- guards the wiring of the owner's capacity notices
// (plan task E11), as vendor_key_notices_wiring_test.go does for API key notices: nothing calls
// app.Build() in a test, and what only this package can lose is the CONNECTION. Delete the call
// and every suite in integrations/calls still passes while the notice pass finds no notifier on
// any node and the owner is never told.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/integrations/calls"
)

func TestCapacityNotifierIsInstalled(t *testing.T) {
	src, err := os.ReadFile("integrations.go")
	if err != nil {
		t.Fatalf("read integrations.go: %v", err)
	}
	body := string(src)
	start := strings.Index(body, "func (a *App) integrationsCore() {")
	if start < 0 {
		t.Fatal("could not find integrationsCore in integrations.go; this guard needs updating")
	}
	core := body[start:]
	if end := strings.Index(core, "\n}\n"); end >= 0 {
		core = core[:end]
	}
	const install = "a.wireCapacityNotices()"
	installAt := strings.Index(core, install)
	if installAt < 0 {
		t.Fatal("integrationsCore no longer installs what mails the capacity notices. Without it the notice pass finds no notifier and the owner is never told. Restore " + install + ".")
	}
	materializeAt := strings.Index(core, "a.materializePlugins()")
	if materializeAt < 0 {
		t.Fatal("could not find a.materializePlugins() in integrationsCore; this guard needs updating")
	}
	if installAt < materializeAt {
		t.Error("the notifier must be installed AFTER the plug-ins are materialized: before that there is no calls integration to install it on")
	}
	method, err := os.ReadFile("calls_capacity_notices.go")
	if err != nil {
		t.Fatalf("read calls_capacity_notices.go: %v", err)
	}
	for _, want := range []string{
		`a.engine.IntegrationByName("calls").(*calls.Integration)`,
		"integration.SetCapacityNotifier(a.sendCapacityNotice)",
		"a.engine.NamedPrimaryOwner(ctx)",
		".SendCapacityNotice(ctx, user.PrimaryEmail, n.Subject, n.Body)",
	} {
		if !strings.Contains(string(method), want) {
			t.Errorf("calls_capacity_notices.go no longer contains %q", want)
		}
	}
}

// A node with no engine has nothing to resolve the owner or a sender off: it says so, and the
// notice stays owed (it is not the "settled" answer, which would silence it).
func TestACapacityNoticeWithNoEngineIsNotSettled(t *testing.T) {
	a := &App{}
	err := a.sendCapacityNotice(context.Background(), calls.CapacityNotice{Kind: "hot:seats", Subject: "s", Body: "b"})
	if err == nil || errors.Is(err, calls.ErrNoCapacityNoticeRecipient) {
		t.Fatalf("a notice with no engine answered %v, want an error that leaves it owed", err)
	}
}
