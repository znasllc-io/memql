package emailsender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"strings"
	"time"

	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/email"
)

// account_notice.go -- the emails a client account's people get when its
// owner is replaced or handed on, when somebody is placed in it, and when the
// client boundary pass placed primary staff in it (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2 and D12).
//
// Who is owed one, and that it goes once, is decided by the outbox and its
// pass (component/memql/account_notices.go, integrations/accounts/notices.go);
// this file is only the words, written once for the text body and the HTML
// body, and the one path identity mail is sent through.
//
// # What each one is for
//
// The owner of a client account decides who from the primary side stays in
// it (D12), so a new owner is told who those people are and how to remove any
// of them, and a previous owner is told who took the account and where that
// leaves them. Ownership changing silently is how a client would lose an
// account without knowing; the email is the protection the design names,
// beside the audit row.
//
// # No link, and this is a decision
//
// The messages say where to go in words (Accounts, the account, then People)
// and carry nothing a mail client turns into a link, for the reason the
// new-sign-in notice has none: a message about who controls an account that
// asks its reader to click is exactly what a forged one looks like, and the
// reader of the real one should never have been taught to. That holds for
// what people typed too. A person's name and an account's name are theirs,
// and the cluster sends the message, so anything shaped like an address in
// them is replaced before it reaches either body. Email addresses are left as
// they are: they are how the reader tells one person from another.
//
// Regression tests: account_notice_test.go.

// NoticeLine is a person a notice names: their name, their address, and their
// role in the account ("owner", "developer", "admin", "member", "viewer"), or
// "" where the writer knew none.
type NoticeLine struct{ Name, Email, Role string }

// AccountNoticeMail is one notice to send. To and Name are the recipient's;
// Kind is one of memqlengine's AccountNotice kinds; By, Previous, New and
// Person are the people the kind names (nil where it names none).
type AccountNoticeMail struct {
	To, Name, Kind, AccountName, BrandName string
	By, Previous, New, Person              *NoticeLine
	KeptAsDeveloper                        bool
	PrimaryPeople                          []NoticeLine
	At                                     time.Time
}

// maxTypedRunes bounds each name a notice repeats. A name is somebody's own
// text; one long enough for a mail provider to refuse the message would fail
// that notice on every try.
const maxTypedRunes = 200

// SendAccountNotice mails one account notice. An error means nothing was
// sent; the pass keeps the notice owed and tries again later.
func (s *EngineEmailSender) SendAccountNotice(ctx context.Context, in AccountNoticeMail) error {
	if s == nil {
		return errors.New("emailsender: nil")
	}
	to := strings.TrimSpace(in.To)
	if to == "" {
		return errors.New("emailsender: the account notice needs a recipient")
	}
	words, ok := accountNoticeWords(in)
	if !ok {
		return fmt.Errorf("emailsender: there are no words for an account notice of kind %q", in.Kind)
	}
	sender := s.resolveSender()
	if sender == nil {
		return s.noSender("account notice", to, words.Subject)
	}
	// The zero SendAs: the deployment's configured mailbox (email D5).
	return sender.Send(ctx, email.Message{
		To:       to,
		Subject:  words.Subject,
		TextBody: words.text(),
		HTMLBody: words.html(),
	}, email.SendAs{})
}

// AccountNoticeWords is the subject and the text body a notice is sent with,
// for a preview of it. A kind with no words answers two empty strings.
func AccountNoticeWords(in AccountNoticeMail) (subject, text string) {
	words, ok := accountNoticeWords(in)
	if !ok {
		return "", ""
	}
	return words.Subject, words.text()
}

// buildAccountNoticeHTML is the HTML body a notice is sent with.
func buildAccountNoticeHTML(in AccountNoticeMail) string {
	words, ok := accountNoticeWords(in)
	if !ok {
		return ""
	}
	return words.html()
}

// accountNoticeCopy is a notice's sentences, in the order both bodies show
// them: the opening paragraphs, then a list of people under its introduction,
// then the closing paragraphs.
type accountNoticeCopy struct {
	Subject, Title, Greeting string
	Opening                  []string
	ListIntro                string
	People                   []string
	Closing                  []string
}

func accountNoticeWords(in AccountNoticeMail) (accountNoticeCopy, bool) {
	brand := oneLine(in.BrandName)
	if brand == "" {
		brand = "MemQL"
	}
	account := typed(in.AccountName)
	if account == "" {
		account = "an account"
	}
	on := ""
	if !in.At.IsZero() {
		on = " on " + in.At.UTC().Format("2 Jan 2006, 15:04 UTC")
	}
	var c accountNoticeCopy
	if name := typed(in.Name); name != "" {
		c.Greeting = fmt.Sprintf("Hello %s,", name)
	}
	remove := fmt.Sprintf("open Accounts in %s, choose %s, then People.", brand, account)

	switch in.Kind {
	case memqlengine.AccountNoticeOwnerReplacedPrevious:
		c.Subject = fmt.Sprintf("You are no longer the owner of %s on %s", account, brand)
		c.Title = fmt.Sprintf("You are no longer the owner of %s", account)
		c.Opening = []string{fmt.Sprintf("%s made %s the owner of %s%s.", who(in.By, "Someone"), who(in.New, "somebody else"), account, on)}
		if in.KeptAsDeveloper {
			c.Opening = append(c.Opening, fmt.Sprintf("You are a Developer of %s now. Its owner can change your role or remove you.", account))
		} else {
			c.Opening = append(c.Opening, fmt.Sprintf("You are no longer in %s.", account))
		}

	case memqlengine.AccountNoticeOwnerReplacedNew, memqlengine.AccountNoticeOwnerTransferredNew:
		c.Subject = fmt.Sprintf("You are now the owner of %s on %s", account, brand)
		c.Title = fmt.Sprintf("You are now the owner of %s", account)
		if in.Kind == memqlengine.AccountNoticeOwnerReplacedNew {
			opening := fmt.Sprintf("%s made you the owner of %s%s.", who(in.By, "Someone"), account, on)
			if previous := who(in.Previous, ""); previous != "" {
				opening += fmt.Sprintf(" %s owned it before.", previous)
			}
			c.Opening = []string{opening}
		} else {
			// The person handing it on owned it: no sentence says so twice.
			c.Opening = []string{fmt.Sprintf("%s handed %s to you%s.", who(in.By, "Its previous owner"), account, on)}
		}
		c.staff(in.PrimaryPeople, brand, account, remove,
			fmt.Sprintf("These people from %s's own staff are in %s:", brand, account))

	case memqlengine.AccountNoticeBoundary:
		c.Subject = fmt.Sprintf("People from %s's own staff are in %s", brand, account)
		c.Title = c.Subject
		c.staff(in.PrimaryPeople, brand, account, remove,
			fmt.Sprintf("When client approval was turned on, these people from %s's own staff were placed in %s, or the places they already had there were kept:", brand, account))

	case memqlengine.AccountNoticePersonPlaced:
		person := who(in.Person, "Someone")
		c.Subject = fmt.Sprintf("%s was added to %s on %s", person, account, brand)
		c.Title = fmt.Sprintf("%s was added to %s", person, account)
		added := person
		if address := addressOf(in.Person); address != "" && address != person {
			added = fmt.Sprintf("%s (%s)", person, address)
		}
		as := ""
		if in.Person != nil {
			if role := roleWord(in.Person.Role); role != "" {
				as = " as " + role
			}
		}
		c.Opening = []string{fmt.Sprintf("%s added %s to %s%s%s. You can change their role or remove them: %s",
			who(in.By, "Someone"), added, account, as, on, remove)}

	default:
		return accountNoticeCopy{}, false
	}
	return c, true
}

// staff lists the primary people in the account, and says the owner may
// remove any of them, or says nobody from the primary side is there.
func (c *accountNoticeCopy) staff(people []NoticeLine, brand, account, remove, intro string) {
	if len(people) == 0 {
		c.Closing = append(c.Closing, fmt.Sprintf("Nobody from %s's own staff is in %s.", brand, account))
		return
	}
	c.ListIntro = intro
	for _, person := range people {
		c.People = append(c.People, listed(person))
	}
	c.Closing = append(c.Closing, "As its owner you decide who stays. You can remove any of them: "+remove)
}

func (c accountNoticeCopy) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", c.Title)
	if c.Greeting != "" {
		fmt.Fprintf(&b, "%s\n\n", c.Greeting)
	}
	for _, paragraph := range c.Opening {
		fmt.Fprintf(&b, "%s\n\n", paragraph)
	}
	if c.ListIntro != "" {
		fmt.Fprintf(&b, "%s\n", c.ListIntro)
		for _, line := range c.People {
			fmt.Fprintf(&b, "  %s\n", line)
		}
		b.WriteString("\n")
	}
	for _, paragraph := range c.Closing {
		fmt.Fprintf(&b, "%s\n\n", paragraph)
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func (c accountNoticeCopy) html() string {
	var buf bytes.Buffer
	_ = accountNoticeTemplate.Execute(&buf, c)
	return buf.String()
}

// who is how a sentence names a person: their name, else their address, else
// the fallback.
func who(p *NoticeLine, fallback string) string {
	if p == nil {
		return fallback
	}
	if name := typed(p.Name); name != "" {
		return name
	}
	if address := addressOf(p); address != "" {
		return address
	}
	return fallback
}

// listed is one line of a list of people: "{Name} ({Email}), {Role}", with
// what is missing left out.
func listed(p NoticeLine) string {
	name, address := typed(p.Name), addressOf(&p)
	line := name
	switch {
	case name != "" && address != "":
		line = fmt.Sprintf("%s (%s)", name, address)
	case name == "":
		line = address
	}
	if line == "" {
		line = "Somebody"
	}
	if role := roleWord(p.Role); role != "" {
		line += ", " + role
	}
	return line
}

func addressOf(p *NoticeLine) string {
	if p == nil {
		return ""
	}
	return oneLine(p.Email)
}

// roleWord is a role in an account as a reader says it.
func roleWord(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "":
		return ""
	case "owner":
		return "Owner"
	case "developer":
		return "Developer"
	case "admin":
		return "Admin"
	case "member":
		return "Member"
	case "viewer":
		return "Viewer"
	}
	return typed(role)
}

// typed is somebody's own text made safe to repeat in a notice: on one line,
// bounded, and with anything a mail client would link replaced
// (vendorAddress, the vendor key notice's rule for the same danger).
func typed(s string) string {
	s = vendorAddress.ReplaceAllString(oneLine(s), "(address removed)")
	if r := []rune(s); len(r) > maxTypedRunes {
		s = string(r[:maxTypedRunes])
	}
	return s
}

// oneLine collapses every run of whitespace, line breaks included, to one
// space: a name never starts a new header line in the subject.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// accountNoticeTemplate carries NO ANCHOR and no button. See the file
// comment: these messages tell their reader where to go in words.
var accountNoticeTemplate = template.Must(template.New("accountnotice").Parse(`<!DOCTYPE html>
<html>
<head><meta charset="utf-8"></head>
<body style="font-family:Helvetica,Arial,sans-serif;margin:0;padding:24px;background:#f7f7f8;">
  <table cellpadding="0" cellspacing="0" border="0" align="center" width="520" style="background:#ffffff;border-radius:8px;padding:32px;">
    <tr><td style="font-size:20px;font-weight:600;color:#111827;padding-bottom:8px;">{{.Title}}</td></tr>
    {{if .Greeting}}<tr><td style="font-size:14px;color:#374151;padding-bottom:20px;">{{.Greeting}}</td></tr>{{end}}
    {{range .Opening}}<tr><td style="font-size:14px;color:#374151;padding-bottom:12px;">{{.}}</td></tr>{{end}}
    {{if .ListIntro}}<tr><td style="font-size:14px;color:#374151;padding-bottom:4px;">{{.ListIntro}}</td></tr>
    <tr><td style="font-size:14px;color:#374151;padding-bottom:12px;">{{range .People}}<div style="padding:2px 0 2px 12px;">{{.}}</div>{{end}}</td></tr>{{end}}
    {{range .Closing}}<tr><td style="font-size:14px;color:#374151;padding-bottom:12px;">{{.}}</td></tr>{{end}}
  </table>
</body>
</html>`))
