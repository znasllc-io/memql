package worker

import (
	"strings"
	"testing"
)

// A REASON NAMES THE HOLDER AS ANSWERING ONLY WHEN THE HOLDER ANSWERED. The
// walk keeps one line per machine it passed over, and a failed call's error
// carries the line of the machine it stopped at. Four outcomes are made on the
// sending node: two refuse before anything is sent, and two say that no answer
// came back. None of them is the holder's answer, and a line that says
// "answered by" for one sends whoever reads it to the wrong node. A refusal
// the holder did make keeps the holder's name.
func TestAForwardReasonNamesTheHolderOnlyWhenTheHolderAnswered(t *testing.T) {
	const holder = "agent-2"
	for _, made := range []AppForwardOutcome{
		{ErrorCode: "no_forwarded_authority", ErrorMessage: "none is bound to the call context", RefusedBeforeStart: true},
		{ErrorCode: AppForwardWorkDestinationMismatch, ErrorMessage: "the authority does not name that destination", RefusedBeforeStart: true},
		{ErrorCode: AppForwardHolderGone, ErrorMessage: "the connection to " + holder + " ended before it answered"},
		{ErrorCode: AppForwardTimeout, ErrorMessage: "no answer from " + holder + " within 1m0s"},
	} {
		got := appForwardReason(made, nil, holder)
		if got != made.ErrorCode+": "+made.ErrorMessage {
			t.Errorf("%s is this node's own outcome and reads %q; want its code and its message, with no holder named as having answered", made.ErrorCode, got)
		}
	}
	refused := AppForwardOutcome{ErrorCode: "app_not_allowed", ErrorMessage: "the machine does not allow this app", RefusedBeforeStart: true}
	if got := appForwardReason(refused, nil, holder); !strings.HasSuffix(got, "(answered by "+holder+")") {
		t.Errorf("a refusal the holder made reads %q; want it to name the holder that answered", got)
	}
}
