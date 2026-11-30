package emailsender

import (
	"context"
	"errors"
	"html"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/email"
)

// account_notice_test.go -- the emails a client account's people get when its
// owner changes, when somebody is placed in it, and when client approval
// placed primary staff in it (client approval design, step 2, D12).

var accountNoticeKinds = []string{
	memqlengine.AccountNoticeOwnerReplacedPrevious,
	memqlengine.AccountNoticeOwnerReplacedNew,
	memqlengine.AccountNoticeOwnerTransferredNew,
	memqlengine.AccountNoticeBoundary,
	memqlengine.AccountNoticePersonPlaced,
}

// accountNoticeFor is a notice of one kind with every field a kind may use.
func accountNoticeFor(kind string) AccountNoticeMail {
	return AccountNoticeMail{
		To:          "dana@acme.test",
		Name:        "Dana",
		Kind:        kind,
		AccountName: "Acme",
		BrandName:   "MemQL",
		By:          &NoticeLine{Name: "Pat Primary", Email: "pat@znas.test", Role: "owner"},
		Previous:    &NoticeLine{Name: "Olive Old", Email: "olive@acme.test", Role: "owner"},
		New:         &NoticeLine{Name: "Nina New", Email: "nina@acme.test", Role: "owner"},
		Person:      &NoticeLine{Name: "Paul Placed", Email: "paul@acme.test", Role: "member"},
		PrimaryPeople: []NoticeLine{
			{Name: "Dev One", Email: "dev1@znas.test", Role: "developer"},
			{Name: "Ada Admin", Email: "ada@znas.test", Role: "admin"},
		},
		At: time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC),
	}
}

// bothBodies is a notice's text body and its HTML body as a reader sees it.
func bothBodies(in AccountNoticeMail) map[string]string {
	_, text := AccountNoticeWords(in)
	return map[string]string{"text": text, "html": html.UnescapeString(buildAccountNoticeHTML(in))}
}

func requireSays(t *testing.T, in AccountNoticeMail, sentences ...string) {
	t.Helper()
	for name, body := range bothBodies(in) {
		for _, sentence := range sentences {
			if !strings.Contains(body, sentence) {
				t.Errorf("the %s body of %s does not say %q:\n%s", name, in.Kind, sentence, body)
			}
		}
	}
}

func requireDoesNotSay(t *testing.T, in AccountNoticeMail, sentences ...string) {
	t.Helper()
	for name, body := range bothBodies(in) {
		for _, sentence := range sentences {
			if strings.Contains(body, sentence) {
				t.Errorf("the %s body of %s says %q:\n%s", name, in.Kind, sentence, body)
			}
		}
	}
}

const (
	staffListed = "Dev One (dev1@znas.test), Developer"
	adminListed = "Ada Admin (ada@znas.test), Admin"
	mayRemove   = "As its owner you decide who stays. You can remove any of them: open Accounts in MemQL, choose Acme, then People."
	nobodyThere = "Nobody from MemQL's own staff is in Acme."
	staffIntro  = "These people from MemQL's own staff are in Acme:"
)

func TestEachAccountNoticeSaysWhatHappenedInWords(t *testing.T) {
	subjects := map[string]string{
		memqlengine.AccountNoticeOwnerReplacedPrevious: "You are no longer the owner of Acme on MemQL",
		memqlengine.AccountNoticeOwnerReplacedNew:      "You are now the owner of Acme on MemQL",
		memqlengine.AccountNoticeOwnerTransferredNew:   "You are now the owner of Acme on MemQL",
		memqlengine.AccountNoticeBoundary:              "People from MemQL's own staff are in Acme",
		memqlengine.AccountNoticePersonPlaced:          "Paul Placed was added to Acme on MemQL",
	}
	for _, kind := range accountNoticeKinds {
		subject, _ := AccountNoticeWords(accountNoticeFor(kind))
		if subject != subjects[kind] {
			t.Errorf("the subject of %s = %q, want %q", kind, subject, subjects[kind])
		}
	}

	// The previous owner: who did it, who owns it now, and where that leaves them.
	previous := accountNoticeFor(memqlengine.AccountNoticeOwnerReplacedPrevious)
	requireSays(t, previous, "Hello Dana,", "Pat Primary made Nina New the owner of Acme on 29 Nov 2026, 14:30 UTC.", "You are no longer in Acme.")
	requireDoesNotSay(t, previous, "You are a Developer of Acme now.")
	previous.KeptAsDeveloper = true
	requireSays(t, previous, "You are a Developer of Acme now. Its owner can change your role or remove you.")
	requireDoesNotSay(t, previous, "You are no longer in Acme.")

	// The new owner: who did it, who owned it, and every primary person in it.
	replaced := accountNoticeFor(memqlengine.AccountNoticeOwnerReplacedNew)
	requireSays(t, replaced, "Pat Primary made you the owner of Acme on 29 Nov 2026, 14:30 UTC. Olive Old owned it before.",
		staffIntro, staffListed, adminListed, mayRemove)
	requireDoesNotSay(t, replaced, nobodyThere, "You are a Developer of Acme now.")
	replaced.PrimaryPeople = nil
	requireSays(t, replaced, nobodyThere)
	requireDoesNotSay(t, replaced, staffIntro, "You can remove any of them")

	// A client's own owner handing the account on: the same list.
	handed := accountNoticeFor(memqlengine.AccountNoticeOwnerTransferredNew)
	requireSays(t, handed, "Pat Primary handed Acme to you on 29 Nov 2026, 14:30 UTC.", staffIntro, staffListed, adminListed, mayRemove)
	requireDoesNotSay(t, handed, "made you the owner")
	handed.PrimaryPeople = nil
	requireSays(t, handed, nobodyThere)
	requireDoesNotSay(t, handed, "You can remove any of them")

	// The one-time pass's notice to a client's owner.
	boundary := accountNoticeFor(memqlengine.AccountNoticeBoundary)
	requireSays(t, boundary, "When client approval was turned on, these people from MemQL's own staff were placed in Acme, or the places they already had there were kept:",
		staffListed, adminListed, mayRemove)
	// The pass records who, not at which role: a person is listed by name and address.
	boundary.PrimaryPeople = []NoticeLine{{Name: "Dev One", Email: "dev1@znas.test"}}
	requireSays(t, boundary, "Dev One (dev1@znas.test)")
	requireDoesNotSay(t, boundary, "Dev One (dev1@znas.test),")

	// Somebody placed in a client account, told to its owner.
	placed := accountNoticeFor(memqlengine.AccountNoticePersonPlaced)
	requireSays(t, placed, "Pat Primary added Paul Placed (paul@acme.test) to Acme as Member on 29 Nov 2026, 14:30 UTC. "+
		"You can change their role or remove them: open Accounts in MemQL, choose Acme, then People.")

	// The brand is the cluster's own name.
	branded := accountNoticeFor(memqlengine.AccountNoticeOwnerReplacedNew)
	branded.BrandName = "Znas"
	if subject, _ := AccountNoticeWords(branded); subject != "You are now the owner of Acme on Znas" {
		t.Errorf("a branded subject = %q", subject)
	}
	requireSays(t, branded, "These people from Znas's own staff are in Acme:", "open Accounts in Znas, choose Acme, then People.")
	branded.BrandName = ""
	if subject, _ := AccountNoticeWords(branded); subject != "You are now the owner of Acme on MemQL" {
		t.Errorf("with no brand the subject = %q, want MemQL's", subject)
	}
}

// A notice tells its reader what happened and where to go in words. It
// carries nothing a mail client turns into a link: a message about who owns an
// account that asks its reader to click is what a forged one looks like. That
// holds for what people typed too, a name or an account's name shaped like an
// address, because the cluster sends the message and a reader trusts it.
func TestNoAccountNoticeCarriesALink(t *testing.T) {
	for _, kind := range accountNoticeKinds {
		for _, hostile := range []bool{false, true} {
			in := accountNoticeFor(kind)
			in.KeptAsDeveloper = true
			if hostile {
				in.AccountName = "Acme www.acme-login.example"
				in.Name = "Dana https://evil.example/claim"
				in.By = &NoticeLine{Name: "Pat https://evil.example/claim", Email: "pat@znas.test", Role: "owner"}
				in.New = &NoticeLine{Name: "Nina evil.example/reset", Email: "nina@acme.test", Role: "owner"}
				in.Person = &NoticeLine{Name: "Paul ftp://files.example", Email: "paul@acme.test", Role: "member"}
				in.PrimaryPeople = []NoticeLine{{Name: "Dev http://x.example", Email: "dev1@znas.test", Role: "developer"}}
			}
			subject, text := AccountNoticeWords(in)
			body := buildAccountNoticeHTML(in)
			for name, words := range map[string]string{"subject": subject, "text": text, "html": body} {
				lower := strings.ToLower(words)
				for _, marker := range []string{"http", "://", "www."} {
					if strings.Contains(lower, marker) {
						t.Errorf("%s (hostile %v): the %s carries %q:\n%s", kind, hostile, name, marker, words)
					}
				}
			}
			if strings.Contains(strings.ToLower(body), "<a") {
				t.Errorf("%s (hostile %v): the HTML body carries an anchor:\n%s", kind, hostile, body)
			}
			if containsURL(text) || containsURL(body) {
				t.Errorf("%s (hostile %v): a body carries a URL", kind, hostile)
			}
		}
	}
}

// What people typed is text, not markup, and stays on its line.
func TestAnAccountNoticeEscapesWhatPeopleTyped(t *testing.T) {
	in := accountNoticeFor(memqlengine.AccountNoticePersonPlaced)
	in.Person = &NoticeLine{Name: "<b>Paul</b>", Email: "paul@acme.test", Role: "member"}
	in.By = &NoticeLine{Name: `Pat <a href="#">here</a>`, Email: "pat@znas.test", Role: "owner"}
	in.AccountName = "Acme\r\nBcc: everyone@example.test"
	body := buildAccountNoticeHTML(in)
	if strings.Contains(body, "<b>Paul</b>") || !strings.Contains(body, "&lt;b&gt;Paul&lt;/b&gt;") {
		t.Errorf("the HTML body carries a name as markup:\n%s", body)
	}
	if strings.Contains(body, "<a") {
		t.Errorf("a name became an anchor in the HTML body:\n%s", body)
	}
	subject, _ := AccountNoticeWords(in)
	if strings.ContainsAny(subject, "\r\n") {
		t.Errorf("an account's name broke the subject onto a second line: %q", subject)
	}
}

func TestSendAccountNoticeNeedsARecipientAndAKnownKind(t *testing.T) {
	localInstall(t)
	s := New(nil, nil, identity.Config{})
	in := accountNoticeFor(memqlengine.AccountNoticeOwnerReplacedNew)
	in.To = " "
	if err := s.SendAccountNotice(context.Background(), in); err == nil {
		t.Fatal("a notice with no recipient was reported as sent")
	}
	in = accountNoticeFor("owner-renamed")
	if err := s.SendAccountNotice(context.Background(), in); err == nil {
		t.Fatal("a notice of a kind with no words was reported as sent")
	}
}

// On an install that must deliver mail, a node with no sender says so, and
// the pass that asked keeps the notice owed.
func TestSendAccountNoticeRefusesWithNoSenderOnACloudInstall(t *testing.T) {
	cloudInstall(t)
	s := New(nil, nil, identity.Config{})
	if err := s.SendAccountNotice(context.Background(), accountNoticeFor(memqlengine.AccountNoticeBoundary)); !errors.Is(err, email.ErrLogOnlyRefused) {
		t.Fatalf("SendAccountNotice = %v, want ErrLogOnlyRefused", err)
	}
}

func TestSendAccountNoticeLogsWithNoSenderLocally(t *testing.T) {
	localInstall(t)
	s := New(nil, nil, identity.Config{})
	if err := s.SendAccountNotice(context.Background(), accountNoticeFor(memqlengine.AccountNoticeBoundary)); err != nil {
		t.Fatalf("SendAccountNotice = %v, want nil on a local install with no sender", err)
	}
}
