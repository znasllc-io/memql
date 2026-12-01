package calls

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// capacity.go -- what the installation can carry at once, read from configuration.
//
// # Why configuration and not a measurement
//
// The capacity ledger (capacity_store.go) refuses a booking whose near-term window
// would hold more than the installation carries, so the limit must be a number an
// operator stands behind, not a reading that moves under a booking already promised.
// Three values make it, each from the place that already owns it:
//
//   - seats: the sum of the ACTIVE media servers' seats (MEMQL_CALLS_MEDIA_SEATS names
//     the bootstrap server's). A drained or retired server carries nothing new.
//   - calls and a lower seat ceiling: only when commerce is on, the admission envelope's
//     MaxOpenCalls and MaxParticipants (commerce_admission.go enforces the same two
//     numbers on a paid call), so a booking is never accepted that admission would
//     refuse. Commerce off means no envelope: seats stand alone and calls are 0, which
//     the rules read as no limit on calls (callrules.Capacity).
//   - talk load: MEMQL_CALLS_TRANSCRIPTION_TALKERS, how many talkers the speech worker
//     can transcribe at once, in hundredths (EnvTranscriptionTalkers).
//
// Invariant: capacityOn reads the media servers fresh from the graph on every call and
// holds no copy, so a server added, drained or retired changes the answer at once on
// every replica. The talkers value is the one process-start value: it is read once by
// the plug-in factory (plugin.go), which runs on every node type, and a bad value refuses that node's boot rather than
// meaning "unlimited".
//
// Tests: capacity_test.go (parsing, the lower-of rule). capacityOn itself is the thin
// join of the store read to capacityFrom and is exercised with the ledger tests (E7).

// EnvTranscriptionTalkers is the speech worker's capacity: decimal talkers it can
// transcribe at once. Unset means none, so no transcribed call fits a ledger booking.
const EnvTranscriptionTalkers = "MEMQL_CALLS_TRANSCRIPTION_TALKERS"

// maxTranscriptionTalkers bounds the value well inside an int; no installation runs a
// million simultaneous talkers, and a typo past it should refuse rather than saturate.
const maxTranscriptionTalkers = 1000000

// TranscriptionTalkersFromEnv reads EnvTranscriptionTalkers as hundredths of a talker:
// "16.5" is 1650, "" is 0. It refuses a negative, a value with more than two decimals,
// and anything that is not a plain decimal number, naming the variable and never
// repeating a more than short value. A nil getenv reads the process environment.
func TranscriptionTalkersFromEnv(getenv func(string) string) (int, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(EnvTranscriptionTalkers))
	if raw == "" {
		return 0, nil
	}
	bad := fmt.Errorf("calls: %s must be a non-negative number of talkers with at most two decimals, such as 16.5", EnvTranscriptionTalkers)
	whole, frac, _ := strings.Cut(raw, ".")
	if whole == "" || len(frac) > 2 || strings.Contains(raw, ".") && frac == "" {
		return 0, bad
	}
	for _, part := range []string{whole, frac} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return 0, bad
			}
		}
	}
	w, err := strconv.Atoi(whole)
	if err != nil || w > maxTranscriptionTalkers {
		return 0, bad
	}
	hundredths := w * 100
	if frac != "" {
		f, _ := strconv.Atoi((frac + "0")[:2])
		hundredths += f
	}
	return hundredths, nil
}

// capacityFrom is the rule capacityOn applies, over values: seats and the talkers
// already summed and parsed, and the commerce envelope as configured.
func capacityFrom(seats, talkLoad int, commerce CommerceConfig) callrules.Capacity {
	c := callrules.Capacity{Seats: seats, TalkLoad: talkLoad}
	if commerce.enabled() {
		if commerce.MaxParticipants > 0 && commerce.MaxParticipants < c.Seats {
			c.Seats = commerce.MaxParticipants
		}
		c.Calls = commerce.MaxOpenCalls
	}
	return c
}

// capacityOn is what this installation carries now. A store failure is returned, never
// answered as zero capacity: a ledger decision that cannot read its limit must refuse
// to decide, not refuse everything.
func (s *Service) capacityOn(ctx context.Context) (callrules.Capacity, error) {
	servers, err := s.store.ActiveMediaServers(ctx)
	if err != nil {
		return callrules.Capacity{}, err
	}
	seats := 0
	for _, server := range servers {
		seats += server.Seats
	}
	return capacityFrom(seats, s.talkLoad, s.commerceConfig()), nil
}
