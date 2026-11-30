package accounts

// notices.go -- the pass that sends the account notices (client approval
// design, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2 and D12): the emails that tell a client account's people that its
// owner was replaced or handed on, that somebody was placed in it, and which
// primary staff the client boundary pass placed there.
//
// # A pass, and not the change that wrote the notice
//
// A change writes its notice into the outbox inside its own transaction and
// sends nothing (component/memql/account_notices.go). Mail is slow, can fail
// and has to be tried again, and none of that belongs inside the account
// authority lock the change holds. So the telling is a pass: the engine's
// scheduled automation `accountNotices`, every minute at second 15 on one bff
// replica (dsl/accounts/automations.memql). A minute is the longest a person
// waits to hear about a change, and the bff is the node that already sends
// invitations, so it is known to reach the mail sender.
//
// # Once, on any number of replicas
//
// The lease places the pass on one replica; a lease changes hands, and two
// replicas can each believe they hold it for a moment. What makes a notice go
// once is the claim: the engine takes each owed notice in the statement that
// stamps it, so no two passes take one notice. A claimed notice is owed again
// half an hour after its stamp. A pass sends at most accountNoticeLimit
// notices, each send bounded by accountNoticeSendTimeout and each record of
// it by accountNoticeSettleTimeout, so even a pass whose every step times out
// has finished (50 x 25 s, under twenty-one minutes) before another pass could
// take one of its notices. Raising those bounds until their product passes the
// half hour would let a notice still being sent be sent again.
//
// # When a send fails
//
// The notice is not settled, so it is still owed, and its stamp keeps the
// passes away from it for half an hour; then it is tried again. The one way a
// person is told twice: the mail went, and the record that it went could not
// be written. It is logged, and the notice goes again half an hour on. Told
// twice was chosen over possibly never.
//
// # A node that cannot send claims nothing
//
// app/ installs the sender (app/account_notices.go) on every node. The words,
// the cluster's brand and the one path identity mail is sent through belong to
// component/identity/emailsender, and app/ is where the two meet, as it is for
// the vendor key notices; this pass stays a claim, a send and a record over
// whatever sender the node was given. A node without one, a test engine or a
// stripped build, answers zeros and claims nothing, so a notice another node
// could send now is not held for half an hour by one that cannot.
//
// # Who runs it
//
// The engine's own automation and nobody else, by the mark the engine puts on
// its own automations: not a person, a cluster owner included; not the
// maintenance principal; not an automation of the same name from a mounted
// bundle, which carries no mark. The refusal comes before anything is claimed.
//
// # What is logged
//
// A failed send is logged with the notice's id, its kind and its account,
// never an address and never the mail system's own words, which can quote
// one: the log store keeps what is logged here.
//
// Regression tests: notices_db_test.go; the outbox in
// component/memql/account_notices_db_test.go; the schedule in
// component/automations/account_notices_schedule_test.go.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/logger"
)

const (
	// accountNoticesAutomation is the one automation the pass answers to.
	accountNoticesAutomation = "accountNotices"
	// accountNoticeLimit is how many notices one pass takes at most.
	accountNoticeLimit = 50
	// accountNoticeSendTimeout bounds handing one notice to the sender.
	accountNoticeSendTimeout = 20 * time.Second
	// accountNoticeSettleTimeout bounds recording that one notice went.
	accountNoticeSettleTimeout = 5 * time.Second
	// accountNoticesRefusal is what anybody but the pass is told.
	accountNoticesRefusal = "account_notices_refused: only the engine's own accountNotices automation sends account notices"
)

// NoticeSender delivers one claimed notice. An error leaves it owed, to be
// tried again half an hour after it was claimed.
type NoticeSender func(ctx context.Context, n memql.AccountNotice) error

// NoticeRenderer is the subject and text a notice would be sent with.
type NoticeRenderer func(ctx context.Context, n memql.AccountNotice) (subject, text string)

// noticeWiring is what app/ installed: both halves together, so a pass never
// reads one install's sender beside another's renderer.
type noticeWiring struct {
	send   NoticeSender
	render NoticeRenderer
}

// Notices is the notice half of the accounts plug-in. Its fields are named
// apart from the other halves' because Provider embeds all of them.
type Notices struct {
	noticeEngine *memql.MemQLEngine
	noticeWired  atomic.Pointer[noticeWiring]
	noticeLog    *slog.Logger
}

// NewNotices builds the pass over the engine whose outbox it claims from. A
// nil engine is a node that claims nothing.
func NewNotices(engine *memql.MemQLEngine, log *slog.Logger) *Notices {
	if log == nil {
		log = slog.Default()
	}
	return &Notices{noticeEngine: engine, noticeLog: log}
}

// wireNotices builds the pass over the concrete engine the plug-in was
// handed, as wireExports reads the engine's assignment states.
func wireNotices(pctx memql.PluginContext) *Notices {
	engine, _ := pctx.Engine.(*memql.MemQLEngine)
	return NewNotices(engine, pctx.Logger)
}

// SetSender installs what sends a notice and what words it with. Either may
// be nil; with no sender a pass claims nothing.
func (n *Notices) SetSender(send NoticeSender, render NoticeRenderer) {
	if n == nil {
		return
	}
	n.noticeWired.Store(&noticeWiring{send: send, render: render})
}

func (n *Notices) wiring() noticeWiring {
	if n == nil {
		return noticeWiring{}
	}
	if held := n.noticeWired.Load(); held != nil {
		return *held
	}
	return noticeWiring{}
}

// Render is the subject and text a notice would be sent with, for the
// preview of an owner change. ok is false when no renderer is installed.
func (n *Notices) Render(ctx context.Context, notice memql.AccountNotice) (subject, text string, ok bool) {
	render := n.wiring().render
	if render == nil {
		return "", "", false
	}
	subject, text = render(ctx, notice)
	return subject, text, true
}

// noticeCapabilities is the notice half's one builtin. A half that was never
// built offers nothing, rather than a handler over nothing.
func (n *Notices) noticeCapabilities() []memql.IntegrationCapability {
	if n == nil {
		return nil
	}
	return []memql.IntegrationCapability{
		{Name: "sendNotices", Handler: n.handleSendNotices,
			Description: "Send the account notices that are owed, each once, by the sender app/ installed. " +
				"Answers only to the engine's own accountNotices automation."},
	}
}

// accountNoticeCounts is what one pass did. owed is how many notices it took
// on; each was sent, failed (a send that failed or whom it was for could not
// be read: owed again in half an hour), or had nobody to tell and was settled.
type accountNoticeCounts struct{ owed, sent, failed, nobody int }

func (c accountNoticeCounts) node() ([]memorynodes.MemoryNode, error) {
	row, err := node("notices", map[string]any{"owed": c.owed, "sent": c.sent, "failed": c.failed, "nobody": c.nobody})
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{row}, nil
}

// handleSendNotices runs the pass. See the file comment for who may.
func (n *Notices) handleSendNotices(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, _ := auth.AccessFromContext(ctx)
	if !auth.IsEngineAutomationActor(ac, accountNoticesAutomation) {
		return nil, errors.New(accountNoticesRefusal)
	}
	var counts accountNoticeCounts
	send := n.wiring().send
	if send == nil || n.noticeEngine == nil {
		n.noticeLog.Debug("account notices: this node has no mail sender, so it claims nothing and leaves the notices to a node that can send them")
		return counts.node()
	}
	claim, err := n.noticeEngine.ClaimOwedAccountNotices(ctx, accountNoticeLimit)
	if err != nil {
		return nil, fmt.Errorf("account notices: the notices owed could not be claimed, so none was sent: %w", err)
	}
	counts.nobody = claim.Nobody
	counts.failed = claim.Unread
	counts.owed = len(claim.Notices) + claim.Nobody + claim.Unread
	for _, notice := range claim.Notices {
		sendCtx, cancel := context.WithTimeout(ctx, accountNoticeSendTimeout)
		err := send(sendCtx, notice)
		cancel()
		if err != nil {
			counts.failed++
			n.noticeLog.Warn("account notices: a notice was not sent; it is tried again in half an hour",
				"noticeId", notice.ID, "kind", notice.Kind, logger.Subject(accountConcept, notice.AccountID))
			continue
		}
		counts.sent++
		// The mail went. Recording that is not cut short by the pass's own
		// deadline running out a moment later: an unrecorded send is sent
		// again half an hour on.
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountNoticeSettleTimeout)
		err = n.noticeEngine.SettleAccountNotice(settleCtx, notice)
		cancel()
		if err != nil {
			n.noticeLog.Warn("account notices: a notice was sent and that could not be recorded; it may be sent again in half an hour",
				"noticeId", notice.ID, "kind", notice.Kind, logger.Subject(accountConcept, notice.AccountID), "error", err)
		}
	}
	if counts.owed > 0 {
		n.noticeLog.Info("account notices: the notices owed were sent",
			"owed", counts.owed, "sent", counts.sent, "failed", counts.failed, "nobody", counts.nobody)
	}
	return counts.node()
}
