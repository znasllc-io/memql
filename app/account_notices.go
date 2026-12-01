package app

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/emailsender"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/accounts"
)

// account_notices.go -- hands the accounts plug-in what mails an account
// notice and what words it with (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2): the emails that tell a client account's people that its owner
// changed, that somebody was placed in it, and which primary staff the client
// boundary pass placed there.
//
// # Why it is wired here
//
// integrations/accounts claims the notices that are owed and records that
// they went; component/identity/emailsender holds the words and the one path
// this repository sends identity mail through. The integration takes two
// functions instead of reaching for the words itself, so the pass stays a
// claim, a send and a record that a test drives with a stub, and this file is
// where the engine, the cluster's settings row and the mail shim meet. It is
// the meeting point wireVendorKeyNotices is.
//
// # On every node type, though one bff sends
//
// The pass that calls the sender is placed on one bff replica by its
// automation (dsl/accounts/automations.memql). Installing the sender
// everywhere costs two function pointers and means a placement changed in the
// DSL does not silently land the pass on a node that can tell nobody. The
// renderer is installed with it because the preview of an owner change shows
// the same words, on whichever node serves the person asking.
//
// Regression tests: account_notices_wiring_test.go.

// wireAccountNotices installs the sender and the renderer on the REGISTERED
// accounts provider, never on a second one: capability dispatch goes through
// the instance the registry built.
func (a *App) wireAccountNotices() {
	provider, ok := a.engine.IntegrationByName(accounts.IntegrationName).(*accounts.Provider)
	if !ok || provider == nil || provider.Notices == nil {
		// A test engine or a stripped build. Debug, not a warning.
		if a.Logger != nil {
			a.Logger.Debug("account notices not wired: the accounts plug-in did not materialize")
		}
		return
	}
	provider.SetSender(a.sendAccountNotice, a.renderAccountNotice)
}

// sendAccountNotice mails one claimed notice through the shim the identity
// service sends every message through (see sendInvitationEmail for why there
// is no second path). An error means nothing was sent: the pass keeps the
// notice owed and tries again later.
func (a *App) sendAccountNotice(ctx context.Context, notice memql.AccountNotice) error {
	if a == nil || a.engine == nil {
		return fmt.Errorf("accounts: no engine on this node, so no account notice could be sent")
	}
	brand := a.accountNoticeBrand(ctx)
	return emailsender.New(a.engine, a.Logger, identity.Config{BrandName: brand}).SendAccountNotice(ctx, accountNoticeMail(notice, brand))
}

// renderAccountNotice is the subject and text a notice is sent with, for the
// preview of an owner change. It needs no mail sender.
func (a *App) renderAccountNotice(ctx context.Context, notice memql.AccountNotice) (string, string) {
	return emailsender.AccountNoticeWords(accountNoticeMail(notice, a.accountNoticeBrand(ctx)))
}

// accountNoticeBrand is the cluster's name from its settings row, read per
// call so a notice carries the name in that row now, not the one at boot.
// Absent is not an error: emailsender defaults the name to "MemQL".
func (a *App) accountNoticeBrand(ctx context.Context) string {
	if a == nil || a.engine == nil {
		return ""
	}
	store := &identity.Store{Engine: a.engine, Logger: a.Logger}
	if row, err := store.ReadClusterSettings(ctx); err == nil && row != nil {
		return row.BrandName
	}
	return ""
}

// accountNoticeMail is the mail for one notice. The ids of the notice, the
// account and the people are left behind: the message has no use for them.
func accountNoticeMail(notice memql.AccountNotice, brand string) emailsender.AccountNoticeMail {
	facts := notice.Facts
	mail := emailsender.AccountNoticeMail{
		To:              notice.Recipient.Email,
		Name:            notice.Recipient.Name,
		Kind:            notice.Kind,
		AccountName:     facts.AccountName,
		BrandName:       brand,
		By:              noticeLine(facts.By),
		Previous:        noticeLine(facts.Previous),
		New:             noticeLine(facts.New),
		Person:          noticeLine(facts.Person),
		KeptAsDeveloper: facts.KeptAsDeveloper,
		At:              facts.At,
	}
	for _, person := range facts.PrimaryPeople {
		mail.PrimaryPeople = append(mail.PrimaryPeople, emailsender.NoticeLine{Name: person.Name, Email: person.Email, Role: person.Role})
	}
	return mail
}

func noticeLine(person *memql.NoticePerson) *emailsender.NoticeLine {
	if person == nil {
		return nil
	}
	return &emailsender.NoticeLine{Name: person.Name, Email: person.Email, Role: person.Role}
}
