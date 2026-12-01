package accounts

// boundary.go -- whose account a bulk tool may open (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1, "The other ways in are closed in this step too").
//
// The inventory, the export calls and the move calls read an account whole:
// every kind of row, straight from storage, with no per-row admission. The part
// (`execute app:accounts/...`) opens the tool; it says nothing about WHICH
// account. So every handler here that is handed an account asks the engine
// whether the caller may handle that account's rows in bulk
// (memql.MemQLEngine.AccountBulkAccess) right after it has parsed the id and
// before it reads anything, and every handler handed an export resolves it
// through visibleExport. The engine's rule is the account's own word: its Owner
// and its Developers, the primary account as before, the cluster acting for
// itself, and an organization operator the boundary does not judge (the
// operator credential among them, which the design keeps outside the
// boundary). A primary person's own session is judged and takes the account's
// word like anybody else.
//
// A REFUSAL AND A MISSING THING READ THE SAME. An account the caller may not
// open answers errAccountAccess whether or not it exists, and an export of such
// an account answers exactly what an unknown export id answers. Telling them
// apart would tell a person outside a client account which of its exports and
// accounts exist.
//
// Not changed: rows in no account (accountRows with an empty account,
// accountUnplaced, accountConflictLeaveOut), which no account can decide; what
// an export contains; and who is told when one starts. One thing about those
// rows is narrowed: a conflict's candidates and detail name accounts, and a
// person the boundary judges is told only the ones in their allowed set
// (conflictView; final fix wave FW-B item 3).
//
// Tests: boundary_db_test.go, conflict_view_db_test.go, and
// component/memql/account_move_boundary_db_test.go for the rule and the move's
// own second ask.

import (
	"context"
	"errors"
	"strings"

	"github.com/znasllc-io/memql/component/memql"
)

// errAccountAccess is the one refusal a bulk tool gives for an account the
// caller may not open, and for one that does not exist.
var errAccountAccess = errors.New("account_access_refused: this needs you in that account as its owner or a developer")

// allowed reports whether the caller may handle account's rows in bulk, by the
// engine's rule (memql.MemQLEngine.AccountBulkAccess) through the hook the
// plug-in wires (plugin.go). An integration built without the engine has no
// hook and refuses every account, the primary one included: a tool that cannot
// ask the rule must not answer as if it had been told yes.
func (i *Integration) allowed(ctx context.Context, account string) bool {
	return i != nil && i.accountAccess != nil && i.accountAccess(ctx, account)
}

// visibleExport reads one export the caller may see: found only when the
// export exists AND the caller may handle its account in bulk. An export of an
// account they may not open answers "not there" with no error, exactly as an
// unknown id does, so a handler that answers its unknown-id refusal for both
// says nothing about which exports exist.
//
// It is asked on every request, the download's retries included, because the
// caller's place in the account is read from rows each time: a person the
// account removed stops being served at their next request, whichever replica
// answers it. getHook stands in for the read in a test of a failed lookup.
func (s *Exports) visibleExport(ctx context.Context, id string) (Export, bool, error) {
	get := s.get
	if s.getHook != nil {
		get = s.getHook
	}
	x, found, err := get(ctx, id)
	if err != nil || !found {
		return Export{}, false, err
	}
	if !s.inv.allowed(ctx, x.AccountID) {
		return Export{}, false, nil
	}
	return x, true, nil
}

// conflictView is what the conflict rows one request reads may say about
// accounts (final fix wave FW-B item 3; review R2 minor 6). A conflict carries
// candidates, the accounts its row could belong to, and a detail the job words
// from them for a store bound twice ("bound by sites of accounts X, Y"). Read
// whole, a conflict told a primary person outside a client account its id and
// that its sites bind a store, which AccountBulkAccess refuses them every other
// way.
type conflictView struct {
	// narrowed: the caller is told only the accounts in shown. False for a
	// caller the client boundary does not judge, who reads every conflict as
	// it is stored, as before.
	narrowed bool
	// shown is a judged person's allowed set, by bare id.
	shown map[string]bool
}

// conflictViewFor asks the engine once for the request
// (memql.MemQLEngine.ConflictAccountsShown). An integration built without the
// engine has no hook and names no account, for allowed's reason: a tool that
// cannot ask the rule must not answer as if it had been told every account is
// the caller's to hear about.
func (i *Integration) conflictViewFor(ctx context.Context) conflictView {
	if i == nil || i.conflictAccounts == nil {
		return conflictView{narrowed: true}
	}
	shown, narrowed := i.conflictAccounts(ctx)
	return conflictView{narrowed: narrowed, shown: shown}
}

// show is one conflict as the caller may read it: the candidates in their
// allowed set, and the detail only while every candidate is one of them. A
// detail beside a candidate they may not be told of is left empty, and so is
// one with no candidate to check it against (a conflict recorded before
// candidates were, whose detail may still name accounts): the screen then
// words the conflict from its code (clients/os UnplacedSection's
// conflictSentence). The rule does not read the code, so a kind added later
// is held to it too; the cost is the Library fence's account-free sentence,
// which is dropped like any other once its candidate is hidden.
func (v conflictView) show(detail string, candidates []string) (string, []string) {
	if !v.narrowed {
		return detail, candidates
	}
	kept := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if v.shown[memql.BareShortId(strings.TrimSpace(candidate))] {
			kept = append(kept, candidate)
		}
	}
	if len(candidates) == 0 || len(kept) < len(candidates) {
		detail = ""
	}
	return detail, kept
}

// movableAccounts is every account the caller may handle in bulk among the
// cluster's accounts (listAccounts: every account row, and the primary account
// before its row exists), for accountMoves, which lists a move only when both
// of its accounts are among them or the move placed a row that had none.
func (i *Integration) movableAccounts(ctx context.Context, q memql.AccountQuerier) ([]string, error) {
	accounts, err := listAccounts(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(accounts))
	for _, a := range accounts {
		if i.allowed(ctx, a) {
			out = append(out, a)
		}
	}
	return out, nil
}
