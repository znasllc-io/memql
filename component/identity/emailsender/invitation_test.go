package emailsender

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/integrations/email"
)

// invitation_test.go -- the invitation email's copy and its no-sender
// behaviour (memql#4584).
//
// The bodies are asserted through the pure builders rather than through a
// wired integration, because what is under test is what the message SAYS. The
// transport is SendMagicLink's, unchanged and already covered by
// no_sender_test.go; duplicating that here would test the same code twice and
// the copy not at all.

func sampleInvite() UserInvitationInput {
	return UserInvitationInput{
		Email:       "invitee@acme.com",
		InviterName: "Jo Owner",
		Role:        "admin",
		LinkURL:     "https://identity.acme.com/login?invitation=mql_inv_abc",
		ExpiresAt:   time.Date(2026, 9, 1, 20, 19, 0, 0, time.UTC),
		BrandName:   "MemQL",
	}
}

// The three facts the invitation has to carry. A recipient who cannot tell who
// invited them, to what, and how long they have is being asked to click a
// bearer link from a stranger.
func TestInvitationBodiesStateInviterRoleAndExpiry(t *testing.T) {
	in := sampleInvite()
	for _, body := range []struct{ name, text string }{
		{"text", buildInvitationText(in)},
		{"html", buildInvitationHTML(in)},
	} {
		t.Run(body.name, func(t *testing.T) {
			for _, want := range []string{
				"Jo Owner",         // who invited them
				"admin",            // to what role
				"1 September 2026", // until when
				in.LinkURL,         // and the way in
			} {
				if !strings.Contains(body.text, want) {
					t.Errorf("body does not mention %q:\n%s", want, body.text)
				}
			}
		})
	}
}

// An absent inviter or role must degrade to honest copy, never to a blank
// where a name should be or a role the server never promised.
func TestInvitationCopyDegradesWithoutInviterOrRole(t *testing.T) {
	in := sampleInvite()
	in.InviterName = ""
	in.Role = ""
	text := buildInvitationText(in)

	if strings.Contains(text, "  ") || strings.Contains(text, " has invited") {
		t.Errorf("an empty inviter left a gap in the copy:\n%s", text)
	}
	if !strings.Contains(text, "You have been invited to join MemQL.") {
		t.Errorf("missing the unattributed form:\n%s", text)
	}
	if !strings.Contains(text, "default role") {
		t.Errorf("an empty role must say the cluster default, not name one:\n%s", text)
	}
}

// The same refusal SendMagicLink gives, because it is literally the same
// function (memql#4477). An install that must deliver mail must not be told an
// invitation was sent when no sender exists to send it.
func TestSendUserInvitationRefusesWithNoSenderOnACloudInstall(t *testing.T) {
	cloudInstall(t)
	s := New(nil, nil, identity.Config{BaseURL: "https://identity.acme.com"})

	err := s.SendUserInvitation(context.Background(), sampleInvite())
	if !errors.Is(err, email.ErrLogOnlyRefused) {
		t.Fatalf("SendUserInvitation = %v, want ErrLogOnlyRefused", err)
	}
}

// ...and the same log-only allowance locally, where the log is the inbox and a
// developer has to be able to copy the link out of it.
func TestSendUserInvitationStillLogsWithNoSenderLocally(t *testing.T) {
	localInstall(t)
	s := New(nil, nil, identity.Config{BaseURL: "http://identity.memql.localhost"})

	if err := s.SendUserInvitation(context.Background(), sampleInvite()); err != nil {
		t.Fatalf("a local install must keep logging the invitation: %v", err)
	}
}

// An invitation with no link is worse than no invitation: it tells somebody
// they have been invited and gives them no way in, so they wait.
func TestSendUserInvitationRefusesWithoutALink(t *testing.T) {
	localInstall(t)
	s := New(nil, nil, identity.Config{BaseURL: "http://identity.memql.localhost"})

	in := sampleInvite()
	in.LinkURL = ""
	if err := s.SendUserInvitation(context.Background(), in); err == nil {
		t.Fatal("a linkless invitation was accepted for sending")
	}
}

// The bodies an invitation naming no account role is sent with, word for word,
// as they stood before an invitation could name one (Task C3). An invitation
// with no account role must read exactly as it did: the shells and callers that
// name none are every invitation sent today.
const (
	invitationTextBefore             = "You have been invited to MemQL\n\nJo Owner has invited you to join MemQL. You will join with the admin role. This invitation expires on 1 September 2026 at 20:19 UTC.\n\nOpen the link below to accept the invitation and sign in:\n\nhttps://identity.acme.com/login?invitation=mql_inv_abc\n\nIf you were not expecting this invitation, you can safely ignore this email -- the link admits nobody until it is used.\n"
	invitationTextBeforeUnattributed = "You have been invited to MemQL\n\nYou have been invited to join MemQL. You will join with the cluster's default role. This invitation expires on 1 September 2026 at 20:19 UTC.\n\nOpen the link below to accept the invitation and sign in:\n\nhttps://identity.acme.com/login?invitation=mql_inv_abc\n\nIf you were not expecting this invitation, you can safely ignore this email -- the link admits nobody until it is used.\n"
	invitationHTMLBefore             = "<!DOCTYPE html>\n<html>\n<head><meta charset=\"utf-8\"></head>\n<body style=\"font-family:Helvetica,Arial,sans-serif;margin:0;padding:24px;background:#f7f7f8;\">\n  <table cellpadding=\"0\" cellspacing=\"0\" border=\"0\" align=\"center\" width=\"520\" style=\"background:#ffffff;border-radius:8px;padding:32px;\">\n    \n    <tr><td style=\"font-size:20px;font-weight:600;color:#111827;padding-bottom:8px;\">You have been invited to MemQL</td></tr>\n    <tr><td style=\"font-size:14px;color:#374151;padding-bottom:16px;line-height:1.5;\">Jo Owner has invited you to join MemQL. You will join with the admin role.</td></tr>\n    <tr><td style=\"font-size:14px;color:#374151;padding-bottom:24px;\">This invitation expires on 1 September 2026 at 20:19 UTC.</td></tr>\n    <tr><td style=\"padding-bottom:24px;\"><a href=\"https://identity.acme.com/login?invitation=mql_inv_abc\" style=\"display:inline-block;padding:12px 20px;background:#4f46e5;color:#ffffff;text-decoration:none;border-radius:6px;font-weight:500;\">Accept the invitation</a></td></tr>\n    <tr><td style=\"font-size:12px;color:#6b7280;\">If the button doesn't work, copy and paste this URL into your browser:<br><span style=\"word-break:break-all;color:#4b5563;\">https://identity.acme.com/login?invitation=mql_inv_abc</span></td></tr>\n    <tr><td style=\"font-size:12px;color:#9ca3af;padding-top:24px;border-top:1px solid #e5e7eb;margin-top:16px;\">If you were not expecting this invitation, you can safely ignore this email &mdash; the link admits nobody until it is used.</td></tr>\n  </table>\n</body>\n</html>"
)

// AN INVITATION THAT NAMES AN ACCOUNT SAYS WHICH, AND AS WHAT (client approval
// design, steps 2 and 4; Task C3): "{Inviter} invited you to {Brand} as the
// owner of {Account}." for Owner, and "... to join {Account} as {Role}."
// otherwise, in place of the inviter's and the cluster role's sentences, whose
// cluster role (a viewer of the cluster, for a client) is not what the person
// is invited to. It adds no link: the invitation's own is the only one, and an
// account name shaped like an address is removed rather than repeated, for the
// reason the account notices give (account_notice.go). Without an account role
// the message is word for word what it was.
func TestAnInvitationNamingAnAccountSaysWhichAndAsWhat(t *testing.T) {
	named := func(inviter, account, role string) UserInvitationInput {
		in := sampleInvite()
		in.InviterName, in.AccountName, in.AccountRole = inviter, account, role
		return in
	}
	for _, tc := range []struct {
		name string
		in   UserInvitationInput
		says string
	}{
		{"owner", named("Jo Owner", "Acme", "owner"), "Jo Owner invited you to MemQL as the owner of Acme."},
		{"admin", named("Jo Owner", "Acme", "admin"), "Jo Owner invited you to MemQL to join Acme as Admin."},
		{"member", named("Jo Owner", "Acme", "member"), "Jo Owner invited you to MemQL to join Acme as Member."},
		{"unattributed owner", named("", "Acme", "owner"), "You have been invited to MemQL as the owner of Acme."},
		{"an account with no name", named("Jo Owner", "", "viewer"), "Jo Owner invited you to MemQL to join an account as Viewer."},
		{"an account name shaped like an address", named("Jo Owner", "Acme https://evil.example/login", "owner"),
			"Jo Owner invited you to MemQL as the owner of Acme (address removed)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, html := buildInvitationText(tc.in), buildInvitationHTML(tc.in)
			if !strings.Contains(text, tc.says) {
				t.Errorf("text does not say %q:\n%s", tc.says, text)
			}
			if !strings.Contains(html, tc.says+"</td>") {
				t.Errorf("html does not say %q in its paragraph:\n%s", tc.says, html)
			}
			for _, body := range []string{text, html} {
				if strings.Contains(body, "You will join with") || strings.Contains(body, "has invited you") {
					t.Errorf("the cluster role's sentences are still there beside the account's:\n%s", body)
				}
				if !strings.Contains(body, "1 September 2026") || !strings.Contains(body, tc.in.LinkURL) {
					t.Errorf("the expiry or the way in went missing:\n%s", body)
				}
			}
			if n := strings.Count(text, "://"); n != 1 {
				t.Errorf("the text carries %d addresses, want only the invitation's own:\n%s", n, text)
			}
			if n := strings.Count(html, "<a "); n != 1 {
				t.Errorf("the html carries %d anchors, want only the invitation's own:\n%s", n, html)
			}
			if n := strings.Count(html, "://"); n != 2 {
				t.Errorf("the html carries %d addresses, want the invitation's own twice (button and fallback):\n%s", n, html)
			}
		})
	}

	t.Run("no account role", func(t *testing.T) {
		in := sampleInvite()
		in.AccountName = "Acme"
		if got := buildInvitationText(in); got != invitationTextBefore {
			t.Errorf("text changed:\n got %q\nwant %q", got, invitationTextBefore)
		}
		if got := buildInvitationHTML(in); got != invitationHTMLBefore {
			t.Errorf("html changed:\n got %q\nwant %q", got, invitationHTMLBefore)
		}
		in.InviterName, in.Role = "", ""
		if got := buildInvitationText(in); got != invitationTextBeforeUnattributed {
			t.Errorf("unattributed text changed:\n got %q\nwant %q", got, invitationTextBeforeUnattributed)
		}
	})
}
