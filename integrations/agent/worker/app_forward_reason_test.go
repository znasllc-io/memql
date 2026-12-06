package worker

import (
	"context"
	"strings"
	"testing"
)

// A REASON NAMES THE HOLDER AS ANSWERING ONLY WHEN THE HOLDER ANSWERED. The
// walk keeps one line per machine it passed over, and a failed call's error
// carries the line of the machine it stopped at. ForwardAppCall makes these
// outcomes on the sending node, and none of them is the holder's answer:
//
//   - refused before anything is sent: the caller had already given up
//     (caller_cancelled, with the caller's error), no forwarded authority is
//     bound (no_forwarded_authority), or the authority names another Work
//     destination (work_destination_mismatch);
//   - not sent: the holder is not reachable from this node
//     (app_holder_unreachable, with the transport's words when it gave any,
//     or no code at all when this node has no sender);
//   - sent, and no answer came back: the stream ended (app_holder_gone), the
//     wait ran out (app_forward_timeout), or the caller gave up while it
//     waited (no code, the caller's error).
//
// A line that says "answered by" for one of them sends whoever reads it to
// the wrong node. A refusal the holder did make keeps the holder's name, and
// that includes the holder's own caller_cancelled: the holder answers under
// the same code when the caller's deadline passed before its session opened,
// and that answer arrives with no error beside it.
func TestAForwardReasonNamesTheHolderOnlyWhenTheHolderAnswered(t *testing.T) {
	const holder = "agent-2"
	const unreachable = "app_holder_unreachable: the agent holding its stream (agent-2) is not reachable from this node"
	for _, made := range []struct {
		out  AppForwardOutcome
		err  error
		want string
	}{
		{AppForwardOutcome{ErrorCode: ForwardCallerCancelled, ErrorMessage: "the caller gave up before the call was sent: context canceled", RefusedBeforeStart: true},
			context.Canceled, "caller_cancelled: the caller gave up before the call was sent: context canceled"},
		{AppForwardOutcome{ErrorCode: "no_forwarded_authority", ErrorMessage: "none is bound to the call context", RefusedBeforeStart: true},
			nil, "no_forwarded_authority: none is bound to the call context"},
		{AppForwardOutcome{ErrorCode: AppForwardWorkDestinationMismatch, ErrorMessage: "the authority does not name that destination", RefusedBeforeStart: true},
			nil, "work_destination_mismatch: the authority does not name that destination"},
		{AppForwardOutcome{ErrorCode: AppForwardHolderUnreachable, ErrorMessage: "node: this node holds no connection to agent-2", RefusedBeforeStart: true},
			ErrNoPeerForNode, unreachable + ": node: this node holds no connection to agent-2"},
		{AppForwardOutcome{ErrorCode: AppForwardHolderUnreachable, RefusedBeforeStart: true},
			ErrNoPeerForNode, unreachable},
		{AppForwardOutcome{RefusedBeforeStart: true},
			ErrNoPeerForNode, unreachable},
		{AppForwardOutcome{ErrorCode: AppForwardHolderGone, ErrorMessage: "the connection to " + holder + " ended before it answered"},
			nil, "app_holder_gone: the connection to agent-2 ended before it answered"},
		{AppForwardOutcome{ErrorCode: AppForwardTimeout, ErrorMessage: "no answer from " + holder + " within 1m0s"},
			nil, "app_forward_timeout: no answer from agent-2 within 1m0s"},
		{AppForwardOutcome{},
			context.Canceled, "context canceled"},
	} {
		if got := appForwardReason(made.out, made.err, holder); got != made.want {
			t.Errorf("an outcome this node made (code %q, error %v) reads %q; want %q, with no holder named as having answered",
				made.out.ErrorCode, made.err, got, made.want)
		}
	}
	for _, answered := range []AppForwardOutcome{
		{ErrorCode: "app_not_allowed", ErrorMessage: "the machine does not allow this app", RefusedBeforeStart: true},
		{ErrorCode: ForwardCallerCancelled, ErrorMessage: "the caller gave up before the session opened: context deadline exceeded", RefusedBeforeStart: true},
	} {
		if got := appForwardReason(answered, nil, holder); !strings.HasSuffix(got, "(answered by "+holder+")") {
			t.Errorf("a refusal the holder made (%s) reads %q; want it to name the holder that answered", answered.ErrorCode, got)
		}
	}
}
