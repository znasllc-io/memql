package auth

import (
	"context"
	"strings"
)

// UNATTENDED WORK (design record
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1, client approval).
//
// Once the client boundary is built, primary staff will reach a client
// account's rows only when that account admitted them. It is not built yet,
// and nothing reads the mark below yet. That boundary will judge a PERSON
// reading or writing. Some work is not a person at all: the server acts for a
// row of one account with nobody watching, and borrows the authority of the
// row's owner to do it. Judged as that owner, a shopper's form posted to a
// client's storefront would be refused because the client never admitted the
// operator who happens to own the site, and the shopper would see a broken
// page for a decision nobody made about them.
//
// The key below marks such work, with the account it is done for, so the
// boundary can tell "the owner is reading" from "the server is acting for this
// account's row in the owner's name".
//
// # Why a context key and not an AccessContext field
//
// For the reason the call's account is one (call_account.go): the
// AccessContext is rebuilt many times beneath one call, and a field on it would
// be dropped at each rebuild. The mark is a fact about the call.
//
// # What it is not
//
// It is not the call's account (ContextWithCallAccount). A person's own call
// states an account too, and must still be judged. The two keys are separate so
// that stating an account never implies that nobody is reading.
//
// It opens nothing by itself: who may read or write a row is still the
// concept's @rowAuthz, decided from the actor. The mark only answers the
// boundary's narrower question.

// unattendedAccountKey is its own key, distinct from callAccountKey, for the
// reason in the file note.
const unattendedAccountKey contextKey = "unattendedAccount"

// ContextWithUnattendedAccount marks work the server does for a row of one
// account with nobody reading. Such work is a public form, an access-code call,
// a package's own fetch and deployment records, a pipeline's own writes. Only
// the first two carry the mark today. A blank account marks nothing.
//
// WHO MARKS TODAY. The callers on the allowed list of
// TestOnlyTheServersOwnEntryPointsMarkUnattendedWork (unattended_callers_test.go
// at the repository root), among them a shopper's form
// (component/server/shopper_handler.go) and an access-code call
// (component/server/access_handler.go), each with the account of the site the
// request arrived on, read from the site row and never from the request; the
// record of a provider bounce
// (component/campaigns/azure_feedback.go), with the account of the delivery the
// authenticated report was matched to, checked against that delivery's own row,
// so that a sender who has since become a Viewer of the account, left it or
// been deactivated still gets the outcome of what they sent recorded; and a
// recipient's notice of a share they may read (integrations/library/share.go),
// with the account the shared file's index row records, read by the engine
// itself. The notice is the server's bookkeeping in the recipient's name, filed
// under that account, for a person the client boundary has just found able to
// read the file: unmarked, a Viewer the account gave no right to file rows there
// would stop the share half written. A new caller is a new way around the client
// boundary and needs the owner's decision.
//
// WHAT IS NOT MARKED YET. Every other place the server acts for a row in its
// owner's name, a package's fetch (component/packages/credentials.go) and a
// pipeline's own reads and writes (component/pipelinerun/store_dsl.go) among
// them. No ownership rule makes those safe to leave unmarked: a row somebody
// built in a client account can name as its owner a primary person who is not
// in that account (somebody the account removed keeps what they built there,
// because nothing changes a row's owner), and judged as that owner the
// server's work for the row would be refused. The second half of this work
// marks every place the server acts for such a row. Until the boundary exists
// nothing reads the mark, so nothing stops today for want of it.
//
// THE MARK BELONGS TO ONE BORROW: mark the context that already carries the
// borrowed person. The mark records who the actor is at this moment and holds
// only while that person is still the actor (UnattendedMarkFromContext), so a
// mark set before the borrow marks nothing, and a second person borrowed
// inside the marked work needs a mark of their own.
//
// The value is stored as the BARE id, whichever spelling it arrives in, as
// ContextWithCallAccount stores it. A BLANK id returns ctx unchanged: a site
// with no account is outside every account's boundary, and stating nothing must
// not erase what an outer frame marked.
func ContextWithUnattendedAccount(ctx context.Context, accountId string) context.Context {
	bare := bareAccountId(accountId)
	if bare == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, unattendedAccountKey, unattendedMark{account: bare, actor: bareActorId(ctx)})
}

// unattendedMark is what the key holds: the account the work is for, and the
// person whose borrow was marked.
//
// The person is kept because the boundary gives a marked actor the marked
// account. Without it a mark set for a site's owner would also widen any other
// person a pack borrows later in the same request, who inherits the context
// and with it the key.
type unattendedMark struct {
	// account is the bare account id.
	account string
	// actor is the bare id of the actor the context carried when it was
	// marked, or "" when it carried none.
	actor string
}

// UnattendedAccountFromContext returns the bare account id the work on ctx was
// marked for, and whether the context carries a mark that holds for its actor.
// False means somebody may be reading, and the boundary judges the actor as it
// is. A mark set for one person answers false once the context's actor is
// anybody else (see UnattendedMarkFromContext).
func UnattendedAccountFromContext(ctx context.Context) (string, bool) {
	account, _, ok := UnattendedMarkFromContext(ctx)
	return account, ok
}

// UnattendedMarkFromContext is UnattendedAccountFromContext with the person the
// mark was set for, as a bare id, for a memo key that must tell two marked
// borrows of one request apart.
//
// THE TEST IS MADE HERE, WHERE THE MARK IS READ, and not where the actor
// changes: ContextWithUserActor, ContextWithSystemActor, ContextWithAccess and
// every helper built on them replace the actor without knowing the mark exists,
// and a rule that each of them had to remember would be broken by the next one
// written. The actor on ctx is compared, bare, with the one recorded at marking.
// A second borrow of the SAME person keeps the mark; anybody else reads none,
// and the first person reads it again when they are the actor again.
func UnattendedMarkFromContext(ctx context.Context) (account, actor string, ok bool) {
	if ctx == nil {
		return "", "", false
	}
	mark, marked := ctx.Value(unattendedAccountKey).(unattendedMark)
	if !marked || mark.account == "" || mark.actor != bareActorId(ctx) {
		return "", "", false
	}
	return mark.account, mark.actor, true
}

// bareActorId is the id of the actor on ctx with the canonical user prefix
// stripped, so a person borrowed under either spelling is one person. Empty
// when the context carries no actor.
func bareActorId(ctx context.Context) string {
	ac, ok := AccessFromContext(ctx)
	if !ok || ac == nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(ac.UserId), canonicalUserIdPrefix)
}
