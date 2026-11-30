package app

// account_notices_wiring_test.go -- guards the wiring of the account notices
// (client approval design, step 2): what tells a client account's people that
// its owner changed, that somebody was placed in it, and which primary staff
// the client boundary pass placed there.
//
// WHY A SOURCE-LEVEL GUARD, as vendor_key_notices_wiring_test.go: nothing in
// the repo calls app.Build(), and standing up a real App needs a database. The
// behaviour is tested where it lives: the outbox in component/memql, the pass
// in integrations/accounts, the words in component/identity/emailsender, the
// schedule in component/automations. What only this package can lose is the
// CONNECTION between them. Delete the call and every one of those suites still
// passes while the pass finds no sender on any node, claims nothing, and no
// notice written with its change is ever sent.

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity/emailsender"
	"github.com/znasllc-io/memql/component/memql"
)

func TestTheAccountNoticeSenderIsInstalled(t *testing.T) {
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

	// integrationsCore runs on every node type, and the pass is placed on a
	// bff by its automation, not by a build tag here.
	const install = "a.wireAccountNotices()"
	installAt := strings.Index(core, install)
	if installAt < 0 {
		t.Fatal("integrationsCore no longer installs what sends the account notices. Without it the pass finds no sender, " +
			"claims nothing, and nobody is told that a client account's owner changed. Restore " + install + ".")
	}
	// The plug-in is built by materializePlugins: a sender installed before
	// that finds no accounts provider to install it on.
	materializeAt := strings.Index(core, "a.materializePlugins()")
	if materializeAt < 0 {
		t.Fatal("could not find a.materializePlugins() in integrationsCore; this guard needs updating")
	}
	if installAt < materializeAt {
		t.Error("the sender must be installed AFTER the plug-ins are materialized: before that there is no accounts provider to install it on")
	}

	method, err := os.ReadFile("account_notices.go")
	if err != nil {
		t.Fatalf("read account_notices.go: %v", err)
	}
	for _, want := range []string{
		"a.engine.IntegrationByName(accounts.IntegrationName).(*accounts.Provider)",
		"provider.SetSender(a.sendAccountNotice, a.renderAccountNotice)",
		".SendAccountNotice(ctx, accountNoticeMail(notice, brand))",
		"emailsender.AccountNoticeWords(accountNoticeMail(notice, a.accountNoticeBrand(ctx)))",
	} {
		if !strings.Contains(string(method), want) {
			t.Errorf("account_notices.go no longer contains %q", want)
		}
	}
}

// A node with no engine has nothing to resolve a mail sender off. It says so,
// and the pass that asked keeps the notice owed.
func TestAnAccountNoticeWithNoEngineIsNotReportedAsSent(t *testing.T) {
	a := &App{}
	notice := memql.AccountNotice{Kind: memql.AccountNoticeOwnerReplacedNew, Recipient: memql.NoticePerson{Email: "dana@acme.test"}}
	if err := a.sendAccountNotice(context.Background(), notice); err == nil {
		t.Fatal("a notice with no engine to send it through was reported as sent")
	}
	// The words need no engine: a preview on such a node still shows them.
	if subject, text := a.renderAccountNotice(context.Background(), notice); subject == "" || text == "" {
		t.Errorf("the words of a notice depend on the engine: %q / %q", subject, text)
	}
}

// The mail says what the claim found, field for field, under the cluster's
// name. The ids of the account and the people stay behind: the message has no
// use for them.
func TestAnAccountNoticeIsMailedAsItWasClaimed(t *testing.T) {
	when := time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC)
	got := accountNoticeMail(memql.AccountNotice{
		ID: "n1", AccountID: "acme", Kind: memql.AccountNoticeOwnerReplacedPrevious,
		Recipient: memql.NoticePerson{ID: "u1", Name: "Olive", Email: "olive@acme.test"},
		Facts: memql.AccountNoticeFacts{
			AccountName:     "Acme",
			By:              &memql.NoticePerson{ID: "u2", Name: "Pat", Email: "pat@znas.test", Role: "owner"},
			Previous:        &memql.NoticePerson{ID: "u1", Name: "Olive", Email: "olive@acme.test", Role: "owner"},
			New:             &memql.NoticePerson{ID: "u3", Name: "Nina", Email: "nina@acme.test", Role: "owner"},
			Person:          &memql.NoticePerson{ID: "u4", Name: "Paul", Email: "paul@acme.test", Role: "member"},
			KeptAsDeveloper: true,
			PrimaryPeople:   []memql.NoticePerson{{ID: "u2", Name: "Pat", Email: "pat@znas.test", Role: "developer"}},
			At:              when,
		},
	}, "Acme Hosting")
	want := emailsender.AccountNoticeMail{
		To: "olive@acme.test", Name: "Olive", Kind: memql.AccountNoticeOwnerReplacedPrevious,
		AccountName: "Acme", BrandName: "Acme Hosting",
		By:              &emailsender.NoticeLine{Name: "Pat", Email: "pat@znas.test", Role: "owner"},
		Previous:        &emailsender.NoticeLine{Name: "Olive", Email: "olive@acme.test", Role: "owner"},
		New:             &emailsender.NoticeLine{Name: "Nina", Email: "nina@acme.test", Role: "owner"},
		Person:          &emailsender.NoticeLine{Name: "Paul", Email: "paul@acme.test", Role: "member"},
		KeptAsDeveloper: true,
		PrimaryPeople:   []emailsender.NoticeLine{{Name: "Pat", Email: "pat@znas.test", Role: "developer"}},
		At:              when,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the mail = %+v, want %+v", got, want)
	}

	// A fact a kind does not carry stays absent, not an empty person.
	bare := accountNoticeMail(memql.AccountNotice{Kind: memql.AccountNoticeBoundary, Recipient: memql.NoticePerson{Email: "gina@globex.test"}}, "")
	if bare.By != nil || bare.Previous != nil || bare.New != nil || bare.Person != nil || bare.PrimaryPeople != nil {
		t.Errorf("absent facts became people: %+v", bare)
	}
}
