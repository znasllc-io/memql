package auth

import (
	"context"
	"strings"
)

// UNATTENDED WORK (design record
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1, client approval).
//
// The client boundary (component/memql/client_boundary.go) lets primary staff
// reach a client account's rows only when that account admitted them. It
// judges a PERSON reading or writing. Some work is not a person at all: the
// server acts for a row of one account with nobody watching, and borrows the
// authority of the row's owner to do it. Nothing changes a row's owner, so that
// owner can be a primary person the account removed or never placed. Judged as
// that owner, a shopper's form posted to a client's storefront would be refused
// because the client never admitted the operator who happens to own the site,
// and the shopper would see a broken page for a decision nobody made about
// them.
//
// The key below marks such work, with the account it is done for, so the
// boundary can tell "the owner is reading" from "the server is acting for this
// account's row in the owner's name". For a person it judges, the boundary adds
// the marked account to the accounts they reach, exempts it from the role test
// on a write, and answers a capability decision about it as it did before
// client approval (client_boundary.go, account_access_policy.go). For anybody
// else it decides nothing, marked or not. Who marks, and who does not on
// purpose, is ContextWithUnattendedAccount's doc comment.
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
// account with nobody reading, in the name of the person whose authority it
// borrows, usually the row's owner. A blank account marks nothing.
//
// WHY. Nothing changes a row's owner, so a site, a package, a pipeline, a
// campaign or a rule built in a client account can name a primary person the
// account has removed, or one nobody has placed yet. The client boundary
// refuses that person the account's rows, so unmarked, the server's own work
// for such a row would stop: no shopper's form, no automatic deploy, no run
// concluded, no campaign sent. The mark changes no owner and makes the owner no
// reader: the same person in their own session reads none of it.
//
// WHO MARKS. A component whose own work borrows a row's owner marks in ONE
// unexported function that makes the borrow and the mark in one call, the
// borrow first (the email rules' function only marks: a firing's context
// already carries the rule's author); the access-code handler and the
// Library's share make one direct call each. Such a function's doc comment is
// the component's record: every caller, the row it acts for, where its account
// comes from, and which callers pass "" because their borrow is a person's
// wish. The gate
// TestOnlyTheServersOwnEntryPointsMarkUnattendedWork (unattended_callers_test.go
// at the repository root) lists every file that calls the mark, with its
// function, the wrappers new code would call instead of it to get the same
// marked borrow (integrations/calls' asOwner, readAs and writeAs among them),
// the number of each one's call sites and the reason, so a new caller of any of
// them fails the build until somebody decides it. A new caller is a new way
// around the client boundary: each one is a decision made for the owner and
// reported to him. The account is always the server's own word, read off a row
// in the same call or carried inside a link this server signed, never taken
// from a request. By component:
//
//   - A deployable's public side, where somebody who is nobody to MemQL is on
//     the other end: a shopper's form and an access-code call
//     (component/server/shopper_handler.go, shopperContext, and
//     access_handler.go, one call), for the account of the site the request
//     arrived on; the read of
//     the site itself by the shopper, access and calls surfaces, marked only
//     when the plain read as its stamped owner came back empty
//     (app/transport_site_owner.go, readSiteAsOwner); an access code and the
//     session it opens (integrations/siteaccess/store.go, asOwner) and every
//     calls row (integrations/calls/store.go, ownerContext), for the site's
//     account. A storefront an operator owns for a client must not refuse every
//     shopper, code holder or caller because the client never admitted that
//     operator.
//   - Pipelines (component/pipelinerun/store_dsl.go, ownerContext): opening,
//     concluding, recovering and cancelling a run, the poll's heads, the
//     driver's secrets, notifications and reports, and retention, for the
//     pipeline's or the run's account. Unmarked, such a run would stay open for
//     good.
//   - Packages (component/packages/store.go, ownerContext): the feed's
//     automatic deploy and a deployment's opening record, for the package's
//     account.
//   - Email (component/campaigns/worker.go, ownerActorContext): a campaign's
//     send job, a series, a journey, a storefront's welcome, opens and clicks,
//     the links in mail already sent, a provider's verdict, and the deferred
//     mail of a rule or a pack's row, for the account of the row each acts for;
//     and the record of a provider bounce, so that a sender who has since
//     become a Viewer, left the account or been deactivated still gets the
//     outcome of what they sent recorded. An email rule's own firing, made on
//     a borrow of its owner, and the record of its breaker's pause
//     (component/emailrules/fire.go, ruleContext), for the account the engine
//     reads off the rule; a call of the fire builtin by anybody else, or by
//     its owner in their own session, is not marked.
//   - The storefront packs (packs/wholesalepack/entitlement.go and
//     packs/reviewspack/request.go, merchantContext): an application's
//     entitlement, links, email and acceptance, a store's documents, buyers
//     and sends, a buyer's review link and a reviewer's erasure, for the
//     account of the application, the site or the link. A buyer or the store's
//     own people are on the other end.
//   - The Library (integrations/library/share.go, one call): each recipient's
//     notice of a share, for the account the engine reads off the shared file's
//     index row. It is the server's bookkeeping in the recipient's name, for a
//     person the boundary has just found able to read the file, so that a
//     Viewer the account gave no right to file rows there does not leave the
//     share half written.
//
// WHO DOES NOT MARK, ON PURPOSE. Work that exists because one person asked for
// it for themselves is that person's wish, and is judged as that person: its
// borrow passes "" to its component's function, or borrows without one.
//
//   - A single send made by hand, retried after a rate limit
//     (component/campaigns/deferred_send.go): it is not sent once its sender is
//     outside the account.
//   - Connecting a pipeline, and making or saving a channel
//     (component/pipelinerun): somebody outside a client account must not
//     connect a pipeline or make a channel in it.
//   - A person's own authored automation, other than an email rule
//     (component/automations): it reads nothing of a client account its author
//     is not in, and its writes there are refused.
//   - The site preview's order observation (integrations/sitepreview), and
//     agent, procedure and app-session tool work.
//   - Work a primary person started in a client account, a goal and its
//     journal: edits of its run pass, and every new step, model call,
//     observation and workspace filed in the account is refused once they are
//     not in it.
//   - The wholesale backfill (packs/wholesalepack/backfill.go), a tool one
//     person runs: it reports an application whose merchant is outside its
//     account as not tied.
//
// A package's fetch of its source credential (component/packages/credentials.go)
// is not marked either: the credential is a row of the cluster's that records
// no account, so the boundary has nothing to cut there.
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

// ContextWithoutUnattendedAccount drops inherited row-processing authority when a
// worker starts acting on a person's instruction. Cancellation and deadlines
// remain attached to the outer work.
func ContextWithoutUnattendedAccount(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedAccountKey, unattendedMark{})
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
