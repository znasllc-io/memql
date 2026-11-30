package accounts

// owner_change_preview.go -- what changing a client account's owner would send,
// shown before it is confirmed (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2: "In MemQL OS the action lives on the account's People tab and shows
// the announcement it will send before it is confirmed").
//
// # Whose rule
//
// The engine's. PreviewAccountOwnerChange (component/memql/account_owner_change.go)
// asks the change's own rule of the same rows, in a read-only transaction, and
// answers the notices the change would write; this file only words them. So
// the builtin declares no capability: who may change an account's owner (its
// owner and the primary owner) is decided by the rows, not by a part a role
// holds, and a preview open to somebody the change refuses would hand them the
// names and addresses of the account's people.
//
// # The words
//
// Each notice is worded by the renderer app/ installed, the very words the
// sending pass mails (Notices.Render), so the screen shows what the person will
// read. A node with no renderer answers rendered false and empty words rather
// than words of its own, which the screen would show as if they were the mail.
//
// # What it answers
//
// One row: {allowed, refusal, rendered, notices}. refusal is the sentence the
// change would be refused with, "" when allowed. notices is each email the
// change would send, {to: {name, email}, kind, subject, text}, present and
// empty when there is none; nothing about a notice is stored by a preview.
//
// Tests: owner_change_preview_db_test.go.

import (
	"context"
	"errors"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// ownerChangeCapabilities is the preview's builtin, on the notice half because
// it words notices. A half that was never built offers nothing.
func (n *Notices) ownerChangeCapabilities() []memql.IntegrationCapability {
	if n == nil {
		return nil
	}
	return []memql.IntegrationCapability{
		{Name: "ownerChangePreview", Handler: n.handleOwnerChangePreview,
			Description: "What changing a client account's owner to one of its people would do, and the emails it would send, in their words. Writes nothing.",
			ArgsSchema: map[string]string{
				"accountId": "string (required) -- the client account.",
				"userId":    "string -- the person who would become its owner.",
			}},
	}
}

func (n *Notices) handleOwnerChangePreview(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if n == nil || n.noticeEngine == nil {
		return nil, errors.New("account_owner_change_unavailable: this node has no engine to preview an owner change on")
	}
	accountID, _ := args["accountId"].(string)
	userID, _ := args["userId"].(string)
	preview, err := n.noticeEngine.PreviewAccountOwnerChange(ctx, accountID, userID)
	if err != nil {
		return nil, err
	}
	rendered := n.wiring().render != nil
	notices := make([]map[string]any, 0, len(preview.Notices))
	for _, notice := range preview.Notices {
		subject, text, ok := n.Render(ctx, notice)
		rendered = rendered && ok
		notices = append(notices, map[string]any{
			"to":      map[string]any{"name": notice.Recipient.Name, "email": notice.Recipient.Email},
			"kind":    notice.Kind,
			"subject": subject,
			"text":    text,
		})
	}
	// All worded or none: a renderer removed part way through must not leave
	// some notices with words the screen would take for the mail.
	if !rendered {
		for _, notice := range notices {
			notice["subject"], notice["text"] = "", ""
		}
	}
	row, err := node("ownerChangePreview", map[string]any{
		"allowed":  preview.Allowed,
		"refusal":  preview.Refusal,
		"rendered": rendered,
		"notices":  notices,
	})
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{row}, nil
}
