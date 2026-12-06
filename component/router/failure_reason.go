package router

// failure_reason.go -- what a decision row says about a source that was
// SELECTED and then failed when it was called.
//
// THE REASON GOES IN `considered`, BECAUSE THAT IS WHAT THE DECISIONS LIST
// READS. routerDecision (dsl/router/shapes.memql) projects the walk and
// deliberately not the error message, which is the field most likely to carry
// something a reader of that list should not see. So a failed attempt's
// errorMessage was readable nowhere a person looks, and its `considered` line
// still said "selected": Settings > Decisions showed a call that failed
// through a signed-in app -- or went on to a paid vendor -- with no reason.
//
// THE LINE IS A STABLE CODE AND THE ROUTER'S OWN WORDS, NEVER THE ERROR'S
// TEXT. A refusal's message can name a person (the app gate's pin refusal
// names both the pinner and the owner) and a vendor's error can quote
// whatever the vendor sent back. The code is the contract every typed refusal
// already exposes (Code()); an untyped error is named by the category the
// ledger already derives (CategorizeError). The full text stays on the row's
// errorMessage, where it always was.
//
// A SECOND READER IS A PUBLIC ONE. The independent review's model call is
// reported on a pipeline's check run, public on GitHub for a public repository,
// and its error is raw runtime text there (a door that served from the owner's
// machine can begin with the name that machine reported, its hostname). The
// pipeline words that error with this function (app/pipeline_independent_review.go),
// which is why the line can carry nothing but a code and the router's words.

import (
	"errors"
	"strings"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/airoute"
)

// failedWhenCalledPrefix starts every failed-attempt line, so a reader of the
// walk -- and a test -- can tell a failure from a door passed over.
const failedWhenCalledPrefix = "failed when called: "

// accountFailureCodePrefix starts the code of a failure about the account that
// paid: account_refused, account_credit, account_permission,
// account_unavailable.
const accountFailureCodePrefix = "account_"

// modelDeclinedCode is the code of a request the model declined to answer.
const modelDeclinedCode = "model_declined"

// failureWords is what each stable code means, in the decision record's
// words. A code with no entry is printed alone: a code is still an answer.
//
// The app gate's codes are the agent's (integrations/agent/worker/app_gate.go,
// which pins that every one of them has words here); the rest are the
// engine's typed refusals and the ledger's error categories.
var failureWords = map[string]string{
	"app_no_owner":                    memql.AppNoOwnerReason,
	"app_deployable_work":             memql.AppDeployableWorkReason,
	"kill_switch_engaged":             "computer use is switched off for the person the call acts for",
	"kill_switch_unreadable":          "the computer-use switch of the person the call acts for could not be read",
	"app_not_named_by_owner":          "the app was pinned by someone other than the person the call acts for",
	memql.AppRefusalCode:              "the app could not answer",
	memql.AppQuotaRefusalCode:         "the app's plan is out of usage",
	memql.AppAuthRefusalCode:          "the app's login on that machine is missing or expired",
	memql.AppStoppedMidWorkCode:       "the app stopped partway on its usage or login, and nothing could take over",
	memql.AppVisionStagingRefusalCode: "the images could not be placed in the session workspace",
	memql.RefusalCodeNoLocalModel:     "no machine could serve the model",
	// A machine's own codes for a call it started and then failed (the
	// Cockpit's modelcall codes, carried by component/worker's
	// ModelCallFailed). Before they were carried, a runtime refusing a
	// schema read `other` here.
	"runtime_error":     "the machine's model runtime failed the call",
	"model_call_failed": "the machine's model call failed",
	"worker_stopped":    "the machine's worker stopped before the call finished",
	"rate_limit":        "rate limited",
	"timeout":           "timed out",
	"auth":              "the credentials were refused",
	"upstream":          "the provider failed",

	// A failure about the ACCOUNT that paid for a vendor call (accounts.go,
	// design record 2026-11-21-vendor-accounts, K10): the same model is tried
	// on the next account. The kinds are component/memql's
	// (VendorAccountFailureKinds), and a test holds every one of them to words
	// here. The words never say which key: the line's account does.
	accountFailureCodePrefix + "refused":     "the vendor does not accept the account that paid",
	accountFailureCodePrefix + "credit":      "the account that paid is out of credit or at its spend limit",
	accountFailureCodePrefix + "permission":  "the account that paid may not make this call",
	accountFailureCodePrefix + "unavailable": "the account that paid could not be used",

	// A request the model, or a classifier in front of it, declined
	// (memql.ErrModelDeclined). The source worked and the account was fine;
	// the next source is tried.
	modelDeclinedCode: "the model declined the request",

	// The router's own refusals, in the words its error leads with
	// (InferenceUnavailable.Error). Without them a refusal read as "other".
	work.RefusalEveryDoorShut:  "no door to a model is open for this call",
	work.RefusalCeilingReached: "a paid provider could have served this call and the cost ceiling is reached",
}

// FailureReason is the `considered` line for a source that failed when it was
// called: "failed when called: <code>: <words>".
func FailureReason(err error) string {
	code := failureCode(err)
	if words := failureWords[code]; words != "" {
		return failedWhenCalledPrefix + code + ": " + words
	}
	return failedWhenCalledPrefix + code
}

// recordedError is the error text a call's row keeps in errorMessage.
//
// THE VENDOR'S SENTENCE NEVER GOES ON THE ROW OF A CALL A PERSON'S API KEY PAID
// FOR (owner decision 2026-11-22). That sentence is about the key owner's
// account at the vendor: it can name their organization, their plan, the
// limit they set, a part of their key. The row is read by other people -- the
// caller a key was lent to, and whoever reads the cluster's calls -- so it
// keeps who paid (the account fields) and why in the router's own words: the
// stable code and its sentence, the same pair the walk carries. Every failure
// of such a call is worded this way, not only one about the account: a rate
// limit's sentence names the organization as readily as a refusal's.
//
// The key's owner still reads the vendor's words, on the key's own page: a
// failure about the account is kept on the key's state by the engine's
// observer (integrations/vendorkeys/observe.go), which only they and a cluster
// owner read.
//
// The cluster's own account and every source that takes no account keep the
// error's text, as they always did.
func recordedError(d airoute.Decision, err error) string {
	if err == nil {
		return ""
	}
	if paidByAKey(d) {
		return strings.TrimPrefix(FailureReason(err), failedWhenCalledPrefix)
	}
	return TruncateError(err.Error(), 500)
}

// failureCode is the most specific stable code the error carries.
//
// A no-owner refusal is asked first: AppUnavailable's own Code() is the
// generic no_app_available, and "nobody to act for" is the fact a reader
// needs. A refusal for a deployable's work is asked beside it, for the same
// reason: no machine is at fault, where the work is kept is.
// Then any typed refusal's Code(), found under whatever a door wrapped
// in front of it. Then the app door's sentinel, which every app failure
// without a code of its own carries (a session that started and failed).
// Last, the ledger's category of an untyped error.
//
// The router's own refusal is asked after the Code() holders: it keeps its code
// in a field of that name, so it cannot also have the method, and answers
// through the door report (work.DoorReporter) that DoorsFrom reads.
func failureCode(err error) string {
	var unavailable *memql.AppUnavailable
	if errors.As(err, &unavailable) && unavailable.NoOwner {
		return "app_no_owner"
	}
	if unavailable != nil && unavailable.DeployableWork {
		return "app_deployable_work"
	}
	var coded interface{ Code() string }
	if errors.As(err, &coded) {
		if code := strings.TrimSpace(coded.Code()); code != "" {
			return code
		}
	}
	var refusal work.DoorReporter
	if errors.As(err, &refusal) {
		if code := strings.TrimSpace(refusal.RefusalCode()); code != "" {
			return code
		}
	}
	if errors.Is(err, memql.ErrAppUnavailable) {
		return memql.AppRefusalCode
	}
	// A vendor's answer about the account that paid, or the engine's own
	// finding about it. Asked before the ledger's categories, which would call
	// most of these `auth` and lose the one fact a reader needs: the model was
	// not at fault, the account was.
	if kind, aboutAccount := memql.VendorAccountFailure(err); aboutAccount {
		return accountFailureCodePrefix + kind
	}
	// A declined request is an ordinary error with no code of its own. Named
	// here, before the ledger's categories, which would call it `other`.
	if errors.Is(err, memql.ErrModelDeclined) {
		return modelDeclinedCode
	}
	return CategorizeError(err)
}

// withFailureNoted returns considered with the line for entry replaced by the
// failure, or the failure appended when the walk never named the entry. It
// COPIES: a decision's considered slice is shared by every attempt a wrapper
// makes, and by concurrent calls on the same wrapper.
//
// The LAST line naming the entry is the attempt's own ("selected", or
// "selected from fallback chain"), which is always appended after the lines
// for the entries the walk passed over.
//
// account is the account the attempt was paid by ("" for a source that takes
// none). One vendor model can be tried on several accounts, and each attempt
// has a line of its own, so the failure goes on the line for THIS account.
func withFailureNoted(considered []airoute.ConsideredEntry, entry, account, door string, err error) []airoute.ConsideredEntry {
	out := append([]airoute.ConsideredEntry(nil), considered...)
	line := FailureReason(err)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Entry == entry && out[i].Account == account {
			out[i].Reason = line
			if out[i].Door == "" {
				out[i].Door = door
			}
			return out
		}
	}
	return append(out, airoute.ConsideredEntry{Entry: entry, Door: door, Reason: line, Account: account})
}

// withAttemptFailed is the selection a wrapper carries to its NEXT attempt
// once `failed` has failed: the same decision, with the failure on the failed
// source's line. Every later row of the walk -- the served one included --
// then says the source in front of it failed, and why.
func (selection Resolved) withAttemptFailed(failed Resolved, err error) Resolved {
	selection.Decision.Considered = withFailureNoted(selection.Decision.Considered, failed.ProviderName, accountRef(failed.Decision), failed.Decision.Door, err)
	return selection
}
