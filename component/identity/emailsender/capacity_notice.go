package emailsender

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"

	"github.com/znasllc-io/memql/integrations/email"
)

// capacity_notice.go -- the one path the calls capacity notices are mailed through
// (docs/public/operate/calls.md, "Capacity notices"). The words are composed by the
// notices' DSL logic (dsl/calls/logic.memql), so this carries a subject and a text and adds
// only the plain-text and HTML framing. No link: a capacity notice names where to look in
// words, for the reason the account notices have none.

// SendCapacityNotice mails one capacity notice to one address. An error means nothing was
// sent; the notice pass keeps it owed.
func (s *EngineEmailSender) SendCapacityNotice(ctx context.Context, to, subject, body string) error {
	if s == nil {
		return errors.New("emailsender: nil")
	}
	to = strings.TrimSpace(to)
	if to == "" {
		return errors.New("emailsender: the capacity notice needs a recipient")
	}
	sender := s.resolveSender()
	if sender == nil {
		return s.noSender("capacity notice", to, subject)
	}
	var h strings.Builder
	for _, line := range strings.Split(body, "\n") {
		fmt.Fprintf(&h, "<p>%s</p>", html.EscapeString(line))
	}
	return sender.Send(ctx, email.Message{To: to, Subject: subject, TextBody: body, HTMLBody: h.String()}, email.SendAs{})
}
