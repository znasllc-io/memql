package memql

// account_switch_builtin.go -- THE LIST OF A PERSON'S ACCOUNTS AND THE SWITCH,
// AS THE STREAM CALLS THEM (account switching, Task 1.4; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 3, 4
// and 11). Two builtins over session_account.go:
//
//   - myAccounts answers the caller's accounts and the account (and how it was
//     set) their connection's session acts in, for the shell's sign-in list and
//     Profile.
//   - accountSwitch moves the caller's own sign-in session to another account
//     the person is in.
//
// WHO MAY CALL: a person's own signed-in session, nothing else
// (auth.RequirePersonSession: no operator credential, no machine credential,
// no badge, no borrowed or forwarded-on-behalf context), with a `sid` claim to
// name the session. Every such person may call both, whatever their role: a
// role scoped to one account and a client account's Viewer included, because
// each call is about the caller's own session and nothing else. So neither
// declares a capability, and organization_data_plane.go classifies both as
// "exposes only the verified caller's own" answers, the way it does
// effectiveCapabilitiesForActor.
//
// THE RECORD OF A SWITCH (record section 11). A success writes one
// v1:identity:authActivity row, account_chosen when the session had no
// account chosen by the person (its row was absent or `default`),
// account_switched otherwise, through createAuthActivity, which is
// @serverOnly and takes the owner from the actor: it runs under the session's
// own person with internal origin, as identity's ActivitySink runs it. A
// refused switch (an account the person is not in) writes one
// v1:identity:auditEvent, account_switch_refused, through createAuditEvent,
// stamped with internal origin for that one statement as identity's audit sink
// does. THE RECORD NEVER UNDOES THE SWITCH: the session's row is committed
// before the activity row is attempted, and a failed write is logged. Not
// verified: an activity row written while another replica's switch lands (two
// replicas each record their own from/to, which is correct for each).
//
// Tests: account_switch_builtin_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/id"
)

// The two actions a switch records on v1:identity:authActivity (and so also
// createAuthActivity's `action` enum) and the one a refusal records on
// v1:identity:auditEvent.
const (
	activityAccountChosen     = "account_chosen"
	activityAccountSwitched   = "account_switched"
	auditAccountSwitchRefused = "account_switch_refused"
)

// personSessionWithSid is the person and the sign-in session id of a call that
// is a person's own session, or a refusal in RequirePersonSession's words.
func personSessionWithSid(ctx context.Context) (user, sid string, err error) {
	user, err = auth.RequirePersonSession(ctx)
	if err != nil {
		return "", "", err
	}
	claims, _ := auth.ClaimsFromContext(ctx)
	raw, _ := claims["sid"].(string)
	if sid = BareShortId(strings.TrimSpace(raw)); sid == "" {
		return "", "", fmt.Errorf("%s: Only a person signed in as themselves, in their own session, may do this; this call carries no sign-in session.", auth.PersonSessionRequired)
	}
	return BareShortId(user), sid, nil
}

func accountBuiltinRow(key string, payload map[string]any) ([]memorynodes.MemoryNode, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{{ID: key, Concept: "account:session", Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC(), Payload: encoded}}, nil
}

// myAccountsBuiltin answers {accounts, sessionAccountId, sessionAccountSetBy}.
// The two session fields are empty while the connection binds no account (a
// later task binds it on streams), which is an answer and not a failure.
func (e *MemQLEngine) myAccountsBuiltin(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	user, _, err := personSessionWithSid(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := e.PersonAccounts(ctx, user)
	if err != nil {
		return nil, err
	}
	if accounts == nil {
		accounts = []PersonAccount{}
	}
	session, _ := auth.SessionAccountFromContext(ctx)
	return accountBuiltinRow("my-accounts:"+user, map[string]any{
		"accounts":            accounts,
		"sessionAccountId":    session.Account,
		"sessionAccountSetBy": session.SetBy,
	})
}

// accountSwitchBuiltin moves the caller's session to args.accountId and records
// it. Answers {accountId, setBy: "chosen"}. A refusal is
// ErrAccountSwitchRefused itself, so the caller sees account_switch_refused:.
func (e *MemQLEngine) accountSwitchBuiltin(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	user, sid, err := personSessionWithSid(ctx)
	if err != nil {
		return nil, err
	}
	account := BareShortId(strings.TrimSpace(stringFromAny(args["accountId"])))
	if account == "" {
		return nil, errors.New("account_required")
	}
	from, to, err := e.SwitchSessionAccount(ctx, sid, user, account)
	if err != nil {
		if errors.Is(err, ErrAccountSwitchRefused) {
			e.recordRefusedSwitch(ctx, user, sid, account)
		}
		return nil, err
	}
	// ANNOUNCE FIRST, record after: the row is committed, and the record is
	// best effort. The announcement drops this node's memo and, through the
	// broadcast rule, every other node's, and closes the session's streams
	// (session_account_announce.go).
	e.ForgetSessionAccount(sid)
	e.PublishSessionAccountChanged(sid, user)
	e.recordSwitch(ctx, user, sid, from, to)
	return accountBuiltinRow("account-switch:"+sid, map[string]any{"accountId": to.Account, "setBy": to.SetBy})
}

// recordSwitch writes the switch's authActivity row. Best effort by design: the
// switch is committed and a failed record is logged, never returned.
func (e *MemQLEngine) recordSwitch(ctx context.Context, user, sid string, from, to auth.SessionAccount) {
	action := activityAccountSwitched
	if from.SetBy == "" || from.SetBy == auth.SessionAccountDefault {
		action = activityAccountChosen
	}
	detail, _ := json.Marshal(map[string]any{"fromAccountId": from.Account, "toAccountId": to.Account})
	stmt := fmt.Sprintf(`mutation createAuthActivity(activityId: %s, occurredAt: %s, action: %s, outcome: "success", sessionId: %s, detail: %s)`,
		langparser.QuoteString(id.NewShortId()), langparser.QuoteString(time.Now().UTC().Format(time.RFC3339Nano)),
		langparser.QuoteString(action), langparser.QuoteString(sid), detail)
	// Under the session's own person with internal origin, in that order, as
	// identity.ActivitySink writes the same row.
	writeCtx := auth.ContextWithInternalOrigin(auth.ContextWithUserActor(ctx, user))
	if _, err := e.Execute(writeCtx, stmt); err != nil {
		e.logAccountRecordFailure("recording an account switch", err)
	}
}

// recordRefusedSwitch writes one auditEvent for a switch into an account the
// person is not in (or that is no longer active). Best effort, as recordSwitch.
func (e *MemQLEngine) recordRefusedSwitch(ctx context.Context, user, sid, account string) {
	detail, _ := json.Marshal(map[string]any{"accountId": account, "sessionId": sid})
	var b strings.Builder
	fmt.Fprintf(&b, `mutation createAuditEvent(eventId: %s, occurredAt: %s, category: "authorization", action: %s, actorUserId: %s, targetType: "account", targetId: %s, outcome: "blocked", failureReason: "not_in_account"`,
		langparser.QuoteString(id.NewShortId()), langparser.QuoteString(time.Now().UTC().Format(time.RFC3339Nano)),
		langparser.QuoteString(auditAccountSwitchRefused), langparser.QuoteString(user), langparser.QuoteString(account))
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		if ac.PrimaryEmail != "" {
			fmt.Fprintf(&b, `, actorEmail: %s`, langparser.QuoteString(ac.PrimaryEmail))
		}
		if ac.Role != "" {
			fmt.Fprintf(&b, `, actorRole: %s`, langparser.QuoteString(string(ac.Role)))
		}
	}
	fmt.Fprintf(&b, `, detail: %s)`, detail)
	// Internal origin for this one statement, composed here with every value
	// quoted, as identity's EngineAuditSink does: auditEvent is a
	// cluster-owner-tier concept and the actor it records is the caller, in the args.
	if _, err := e.Execute(auth.ContextWithInternalOrigin(ctx), b.String()); err != nil {
		e.logAccountRecordFailure("auditing a refused account switch", err)
	}
}

func (e *MemQLEngine) logAccountRecordFailure(what string, err error) {
	if e.Component != nil && e.Logger != nil {
		e.Logger.Warn("account switch: "+what+" failed; the switch itself stands", "error", err)
	}
}
