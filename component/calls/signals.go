package calls

import (
	"fmt"
	"slices"
	"strings"
)

// A signal is a standing statement a participant makes without speaking: a
// raised hand, an answer, a request. The vocabulary is closed, so every screen
// and every agent reads one meaning for each, and a skill names the ones the
// people in its call are offered. A signal carries no authority: it opens no
// microphone, moves no step and admits nobody.
//
// What each one means to a room:
//
//	hand         wants to speak; hands are taken in the order they were raised
//	yes, no      an answer to a question the facilitator asked aloud
//	done         has finished the task in hand
//	more_time    needs more time for it
//	help         is stuck and asks for help
//	slower       asks the speaker to slow down or repeat
//	cannot_hear  cannot hear or see what is being shared
//	away         has stepped away and will be back
//	flag         marks this moment: something here needs a look
const SignalHand = "hand"

// WorkflowSignalIDs is the whole vocabulary, in the order a room lists it.
var WorkflowSignalIDs = []string{SignalHand, "yes", "no", "done", "more_time", "help", "slower", "cannot_hear", "away", "flag"}

// ValidWorkflowSignal reports whether a skill may offer id.
func ValidWorkflowSignal(id string) bool { return slices.Contains(WorkflowSignalIDs, id) }

// ValidHeldSignal reports whether the relay's signal kind may carry id. The
// hand keeps its own kind, which every earlier client and agent already speaks,
// so a person may hold a raised hand and one other signal at once.
func ValidHeldSignal(id string) bool { return id != SignalHand && ValidWorkflowSignal(id) }

// WorkflowSignals is what a skill offers the people in its call: the list it
// declares, or the raised hand alone when it declares none, which is what every
// version published before signals existed means. A declared empty list offers
// nothing, the raised hand included.
//
// The list is what a room shows, not what the relay accepts: a signal is as
// harmless as a chat line, so the relay admits any signal in the vocabulary and
// a room draws the ones its skill offers.
func WorkflowSignals(d WorkflowDefinition) []string {
	if d.Signals == nil {
		return []string{SignalHand}
	}
	return append([]string{}, d.Signals...)
}

func workflowSignalIssues(d WorkflowDefinition) []WorkflowIssue {
	issues := []WorkflowIssue{}
	seen := map[string]bool{}
	for i, id := range d.Signals {
		if !ValidWorkflowSignal(id) || seen[id] {
			issues = append(issues, WorkflowIssue{Path: fmt.Sprintf("signals.%d", i), Code: "invalid_signal", Message: "A skill offers each signal once, from: " + strings.Join(WorkflowSignalIDs, ", ") + "."})
		}
		seen[id] = true
	}
	return issues
}
