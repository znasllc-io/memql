package calls

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/email"
)

// transcript_delivery.go -- the transcripts' per-minute close-and-send pass (design record
// 2026-11-29-transcripts.md sections 4, 5, 6, 8, 9 and 10, decision 6; Task E8). The engine's
// deliverCallTranscripts automation (dsl/calls/automations.memql) runs it every minute on one
// bff replica behind the cluster lease calls-transcripts, through callsTranscriptsDeliver
// (DeliverTranscripts), then hands each transcript it answers to retention's native purge
// (callTranscriptPurge, component/retention calls_transcripts.go), which answers a count and the
// state version it read, and marks purged every removal the state held at that version
// (callsTranscriptPurged, markTranscriptPurged). No statement result names a Callkey (M3 of the
// final engine review): the automation's run journal keeps them. Regression tests:
// transcript_delivery_db_test.go (database, with a second Service holding none of the first
// one's state, and the real native purge); the automation's recipe in component/automations/steps
// automation_calls_transcripts_corpus_test.go (TestDeliverCallTranscriptsHandsEachPurgeOver);
// the placement in app/automation_schedule_placement_test.go
// (TestCallTranscriptDeliveryRunsOnlyOnElectedBFF).
//
// # Which transcripts, and as whom
//
// The pass reads the transcripts with work left (callsTranscriptsDue: not closed, a pending
// email request, or a removal of words not yet purged), every deployable's at once, as the
// cluster acting, and acts on each as the site owner its state names: the rows of a call are
// that owner's, read and written with internal origin (rooms.go rowsAs), each borrow marked as
// unattended work for the account the state records (its accountId, which the listing reads
// off the row; store.go ownerContext). A transcript is a record of its site, so a site whose
// owner its client account never placed still has its transcripts closed and sent; a state
// filed before account recording began marks nothing until the assignment job records its
// account (a limit, calls.md). The set is small by
// construction: a transcript leaves it when it is closed with nothing pending. Each one is
// decided on its own, and one that cannot be -- a row that does not decode, a write that loses
// its fence, a gate that stays busy -- is logged by its room and a fixed reason and left due
// for the next pass, which is a minute away: the pass still answers the purges of every other
// transcript, because an error would stop the automation before it purged anything.
//
// # A bounded pass (DeliverTranscripts; M1 and M5 of the E8 review)
//
// The pass works in two halves. The first reads every page of the due set and closes and plans
// each transcript (closeAndPlan), sending nothing; the second sends the planned copies, oldest
// first (transcriptSendOrder: the copy waiting longest, so the copies the window leaves waiting
// are among the first the next pass sends; N-b of the E8 fix-round re-review). No copy starts once
// transcriptSendWindow, half a minute, of the pass has gone: the copies left wait, pending and
// unchanged, for the next pass, a minute later. So a slow or hanging provider delays no close of
// the pass's own, and its purges are answered within it (ruling 45: a removal of words is purged
// within about a minute). A stopped pass (its context) is asked at every transcript in either
// half, and a transcript the first half did not reach still has its purge answered, decided from
// the listing. Held by TestASlowSenderHoldsBackNoCloseOrPurge.
//
// THE BOUND IS ON STARTING A COPY, NOT ON THE PASS (Minor 5 of the E8 fix-round re-review). A copy
// already started finishes its parts, which were reserved together, each send bounded by
// invitationSendLimit (30 s) and each finalization by 10 s, so a copy started just before the
// window closes can carry the pass past its minute. The automation is @mode(single), which skips
// the next minute's trigger while a pass is still running, so a close or purge that comes due then
// waits a minute more, longer for a copy of several parts on a slow provider.
//
// Every time the pass stamps (a request's NextAttemptAt) is reckoned from the pass's START, read
// once, and a stamp is due in a later pass when it lies less than transcriptPassSlack, half a
// pass, after that pass's start (transcriptAttemptDue): a retry "a minute from now" is taken in
// the pass a minute on, however long either pass worked before it reached the request, and
// whichever moment of its minute each started. Held by
// TestTranscriptRetriesKeepTheirScheduleWhenThePassTakesTime, whose clock moves at every read.
//
// # The close (closeTranscript)
//
// A transcript closes ten minutes after its call ended (callrules.TranscriptCloseDelay: time
// for "Remove my words", and no mail while people are still leaving). A call whose room cannot
// be found, or that never ended, closes 25 hours after it opened (transcriptStrandedClose): no
// call runs past 24 hours, so it is taken to have ended at the latest it could have
// (transcriptLongestCall), and the transcript is not held open for ever by a room row that
// will not end. Before taking the room's gate the pass asks the room, fresh, whether the close
// is due, so a call in progress costs one read and never its room's lock, which every publish
// waits for. Under the room gate, with the state, the room, the rate row, the seats and the
// processing journal read fresh, the close writes ONE version of the state that:
//
//   - says closed, with the call's end (EndedAt), when it closed (ClosedAt) and its deletion
//     date 30 days after the end (DeleteAt, canonical UTC through versionStamp). They are in
//     the same version because the native purge reads the newest version only: a closed state
//     without a deletion date would never be a sweep candidate, and the purge refuses a
//     deletion date on a state that is not closed;
//   - copies the room's receive sequence from its processing rate row into LastSequence. Every
//     saved segment took its sequence from that row, under this same gate, so every one is at or
//     below it, which is what the purge and every reader derive the segment ids from; and a
//     closed transcript takes no new segment (transcript_capture.go), so it never grows past
//     it. A rate row that is gone (it keeps two days, so only a pass stopped for about a day
//     loses it, or a room nothing was ever published in) is replaced by reading every derived
//     id up to callrules.TranscriptSegmentLimit, a hundred at a time: the same guarantee at a
//     hundred reads, paid once per such call;
//   - notes the time the media worker stopped covering the call before it ended, as a
//     "paused" gap, by the same rule a worker's answer notes a pause with (uncoveredSpeech):
//     from the journal's CoveredUntil (the room's opening if no worker ever answered) to the
//     end, only while a seat with speech authority was in the call, and only when longer than
//     callrules.TranscriptPauseThreshold. No worker answer comes after the end, so nothing else
//     would note it. A stopped transcript notes no pause (nothing could have been saved).
//
// "Remove my words" and every email request end at the close (transcript_closed): from this
// write on, what an email holds is fixed.
//
// # The email (sendTranscriptCopy, composeTranscriptMail)
//
// Each pending request is decided after the close, in this order:
//
//  1. Its Callkey must still read the transcript: in Readers and not in RemovedReaders. A host
//     removal writes the reader's removal first and then cancels the request (removeGated,
//     transcriptReaderRemoved), and that cancel can fail; so the pass asks the reader rules
//     again, under the room gate, and a request whose reader no longer reads ends cancelled,
//     its address cleared. The same check is asked again, with the request still pending,
//     before every part's provider call (the authorize callback). ARCHIVING THE CALL'S HISTORY
//     ENTRY DOES NOT CANCEL A REQUEST (controller ruling at E8, the E6 ruling restated):
//     archiving ends reading in History (design section 6), and the copy the person explicitly
//     asked for is still sent, so the send reads no history entry at all.
//  2. A copy that would hold no line ends not_sent, its address cleared: nothing was saved, or
//     every saved line is a Callkey's that removed its words (design section 8: "If nothing was
//     transcribed by close, no email is sent and the address is deleted"). Removals end at the
//     close, so this cannot change on a later pass.
//  3. Each part's receipt (below) says what became of it: a part accepted or captured is never
//     sent again; a part whose outcome nobody can know ends the request uncertain, its address
//     cleared, and no later part is sent; a part in flight on another replica, or whose final
//     status was lost after the send, leaves the request for a later pass, which asks the
//     provider's own record (transcriptPartReplay, lostPartOutcome). A record that cannot be
//     asked -- no sender resolves, its record cannot be read, or what it said cannot be written
//     down -- leaves the request pending for the next pass, and ends it uncertain only once the
//     retry window is over (Minor 2 of the E8 fix-round re-review); a record that says the
//     provider never took the part has it sent again on the schedule.
//  4. A request still unsent TranscriptMailRetryWindow after the close ends not_sent, its
//     address cleared.
//  5. Otherwise, when its retry time has come, it waits further for a part the provider asked to
//     wait for (a throttle's Retry-After, the receipt's RetryAt), reserving nothing; and when
//     that wait is over too, the transcript budget is reserved for every part still to send at
//     once (reserveMail), and the parts are sent in order. A part the provider refuses for good,
//     a refusal about the message or its recipient (errMailRefused, mailRefusedForGood), ends the
//     request not_sent at once, its address cleared; a refusal about the installation -- a
//     credential, a permission, a sender's configuration -- waits on the schedule like any part
//     the provider did not take (Minor 3 of the E8 fix-round re-review).
//
// With the site's transcript budget used up, a request nothing of which was tried waits on its
// schedule without the transcript's lines being read and composed for it
// (waitForTranscriptBudget; N4 of the E8 review): every part it has needs the budget.
//
// The message is plain text: the call's title, its date and UTC time range, the speakers of the
// lines it holds, the transcript header, the gaps, how many participants removed their words
// (never who), then "[HH:MM:SS] Name: text" lines in receive order, all times UTC (the server
// does not know the reader's zone; plan ruling). No link, image, HTML or tracking. A Callkey
// that removed its words has no line and is not among the speakers; every reader is sent the
// same lines, the reader who removed their own words included. A transcript longer than
// callrules.TranscriptMailPartBytes is split into numbered parts of whole lines, each carrying
// the same head, subject "Transcript: <title> (part i of n)". The composition depends only on
// what is fixed from the close on -- the lines, the gaps, the removals, the end, the room's
// opening, and the title, which the close records on the state because a host may rename an ended
// call (Minor 4 of the E8 fix-round re-review) -- so every pass composes the same parts.
//
// # One receipt per part, never twice (deliverMail, invitation.go)
//
// Each part goes through the invitation receipt path under transcriptMailPolicy, its receipt
// keyed transcriptPartKey(room, key, part) and its provider intent "calls-transcript-" plus that
// key: the receipt is written "attempting" under its own gate and the room gate before the
// provider is asked, so a repeated pass, a second replica or a lease hand-over that finds it
// answers from it (transcriptPartReplay, invitation.go) instead of sending: "pending" while the
// attempt may still be in flight, then "sent" if the provider's own record says it took the
// message, retryable if the record says it never took it, and unknown if the record cannot say.
// A part's final status is written after the provider answers; when that write is lost -- the
// finalization's gate, read or write failed -- the receipt stays "attempting", and the request
// stays pending whatever the attempt's age, and so it does when the receipt cannot be read again
// after the send: a later pass decides it from the receipt through the replay, which asks the
// provider's own record (email.DeliveryOutcomes) once the attempt can no longer be in flight. So
// an answer lost after the send is never resent, and is "sent" when the provider can say so and
// uncertain when its record answers unknown; a record that cannot be asked at all leaves the
// request pending until the retry window is over (errMailRecordUnreadable). A receipt that itself
// says unknown -- the provider's answer said nothing -- ends the request uncertain once the
// provider's record, asked once more, cannot say either (lostPartOutcome; M3 of the E8 review). A
// part's
// receipt names the call's room, as an invitation's does, and the invitations' per-call cap
// counts receipts by room; the two never meet, because a part is sent only after the call ended,
// when nobody can invite to it any more.
//
// A PART'S RECEIPT HOLDS NOTHING DERIVED FROM THE WORDS (owner decision 2; M6 of the E8 review).
// Its fingerprint is transcriptPartFingerprint, over the part's key, its number, the copy's part
// count and the composition version, never the subject or body, which hold the call's words,
// names and times; and the deadline purge deletes every version of every part's receipt, found by
// the ids callrules.TranscriptPartReceiptID derives (component/retention calls_transcripts.go).
// Held by TestAPartReceiptHoldsNoWords and, there, TestCallTranscriptPurgeDeletesThePartReceiptsAtTheDeadline.
//
// THE BUDGET IS RESERVED FOR ALL OF A COPY'S PARTS TOGETHER (controller ruling at E8), before
// the first is sent, so a long transcript is never split across budget windows. A reservation
// the provider then refuses, or a pass stopped part way, leaves those attempts spent: the
// budget only overcounts. Transcript mail has its own budget row and gate
// (callrules.TranscriptMailSiteMinute and TranscriptMailSiteDay per site), so invitations and
// transcripts never spend each other's (design section 8). A refused reservation, a provider
// that did not accept a part (the receipt says so, "retryable"), a sender that is not
// available and a refused provider reservation all make the request wait: Attempts counts
// those passes and NextAttemptAt is 1, 2, 4 and 8 minutes after the pass's start, then every
// 15 (transcriptRetryDelay), until the retry window ends. Two cases spend nothing more (M4 of
// the E8 review): a part whose provider named a wait (a throttle's Retry-After, the receipt's
// RetryAt) is not due before it, and the copy waits for the later of its schedule and that wait
// without reserving (transcriptProviderWait; the transcript policy's own receipt wait is zero,
// invitation.go, so only the provider's wait holds a part; a throttle that named no wait holds it
// for the minute Azure holds it, transcriptThrottleWait, N-c of the E8 fix-round re-review); and
// a part the provider refused for good (email.SendError Permanent: these bytes would be refused
// again), when the refusal is about the message or its recipient (mailRefusedForGood), ends the
// copy not_sent at once. Held by TestAProvidersWaitOrRefusalSpendsNoBudget and
// TestAnInstallationRefusalRetriesOnTheSchedule; invitations are unchanged
// (TestInvitationPermanentRefusalIsUnchanged).
//
// A MIXED OUTCOME ENDS AS ITS WORST PART. A request is "sent" (or "captured", when every part
// was captured) only when every part was accepted. When some parts were accepted and a later one
// never is -- the provider keeps refusing it until the retry window passes -- the request ends
// not_sent: the copy did not arrive whole, the reader can download the transcript from History
// instead, and Parts records how many parts the provider did take. When a part's outcome is
// unknown the request ends uncertain, whatever came before it. The two kinds of incomplete copy
// are held by TestTranscriptMailHasItsOwnBudget (one part taken, the next refused until the
// window passed) and TestUnknownSendIsNeverRepeated (a later part's outcome unknown).
//
// THE SENDER is the installation's email transport, resolved from the engine's integrations
// when a part is sent (plugin.go mailSenderFor): the builtin runs on the integration's own
// service, which the HTTP surface's copy with its sender (WithInvitationSender) never reaches
// (TestThePassSendsThroughTheInstallationsEmail). With no sender available a request waits on
// its retry schedule like any other unsent one.
//
// # Across nodes
//
// Nothing here lives in process memory: every decision reads its rows fresh under the gate it
// holds -- the room gate for the state and the deliveries (every publish, admission, stop,
// removal, email request and host removal of that room holds it too), the transcript budget's
// site gate for the budget, a part's receipt gate for the receipt -- and every write is fenced on
// the version read (memql#5431). No gate is held across a provider call, and no gate is taken
// while another is held. Two passes at once (a lease hand-over) close a transcript once, and
// each part of each copy is sent at most once; the one cost is a budget reservation made twice
// for parts the other pass sends.
//
// No path here reaches a vendor speech or model service (decision 6; vendor_gate_test.go): the
// words were transcribed by the media worker, and the email is the installation's own transport.
//
// KNOWN LIMITATIONS: a copy composed differently by a newer engine mid-delivery (a change to
// this file deployed between two parts) would mix the two compositions; a transcript closed before
// the close recorded its title is composed from the room's title as it stands; a refusal about the
// installation that the email integration names only in a sentence (not by status or
// SenderRefusal) still ends a copy at once (mailRefusedForGood); a reservation repeated
// by two overlapping passes overcounts the budget; a stranded call's pause is measured from a
// processing journal that keeps one day, so a room left open past it is noted as paused from its
// opening; a pass whose first half alone outlasts the send window starts no copy (the due set is
// small by construction, so that takes thousands of due transcripts); and A STATE ROW THAT CANNOT
// BE DECODED STAYS DUE (M9 of the E8 review): it is skipped and logged by its room on every pass,
// never closed, never given a deletion date and never purged, and a request whose lines or
// receipts can never be read keeps its sealed address until its transcript's purge. Only a corrupt
// row does that, and no writer produces one; there is no backstop.

const (
	// transcriptsAutomation is the automation the transcript builtins act for
	// (dsl/calls/automations.memql), and the one component/retention's callTranscriptPurge
	// admits.
	transcriptsAutomation = "deliverCallTranscripts"
	// transcriptMailHeader is the transcript header every copy carries, word for word as
	// History, the download and the panel show it (plan constraint, decision of 30 November).
	transcriptMailHeader = "Automatic transcript; some words may be missing or wrong; times are approximate."
	// transcriptLongestCall is the longest a call can run; transcriptStrandedClose is when a
	// transcript whose call cannot be found, or never ended, closes (the file note).
	transcriptLongestCall   = 24 * time.Hour
	transcriptStrandedClose = 25 * time.Hour
	// transcriptMailSpeakerBytes bounds the speakers line, so the head of a part always leaves
	// room for its lines: past it the line ends ", and N more".
	transcriptMailSpeakerBytes = 16_384
	// transcriptPassSlack is how far ahead a time the pass stamped may lie and still have come for
	// a pass (transcriptAttemptDue): half of the minute between passes, which the automation's
	// trigger sets (dsl/calls/automations.memql).
	transcriptPassSlack = 30 * time.Second
	// transcriptSendWindow is how much of a pass may have gone before it starts no new copy
	// (the file note, "A bounded pass").
	transcriptSendWindow = 30 * time.Second
	// transcriptPartComposition names the composition of a part (composeTranscriptMail) in its
	// receipt's fingerprint (transcriptPartFingerprint). Change it with any change to that
	// composition that changes the bytes of a part composed from the same lines.
	transcriptPartComposition = "calls.transcript.mail.2026-12-01"
)

// transcriptAttemptDue is whether a request's next attempt (NextAttemptAt; zero for a request
// never tried) has come for the pass that started at start.
//
// WHY THE PASS'S START, AND A SLACK (M1 of the E8 review). The pass runs once a minute, and every
// time it stamps is reckoned from its own start (retryTranscriptDelivery), so a retry "a minute
// from now" names the pass a minute on, however long this pass worked before it got there.
// Passes do not all start at the same moment of their minute -- the scheduler, the lease and the
// automation take a varying time to reach the builtin -- so a retry is due when it lies less than
// transcriptPassSlack, half a pass, after this pass's start: it is then taken in the pass it
// names whichever moment of its minute that pass started, and never one pass early. An exact
// comparison against the moment a request's turn came, as the pass first had it, took every retry
// a pass late in production (2, 3, 5 and 9 minutes, then every 16). Held by
// TestTranscriptRetriesKeepTheirScheduleWhenThePassTakesTime.
func transcriptAttemptDue(next, start time.Time) bool {
	return next.IsZero() || next.Sub(start) < transcriptPassSlack
}

// transcriptSendWindowOpen is whether the pass that started at start may still start a copy
// (the file note, "A bounded pass").
func transcriptSendWindowOpen(now, start time.Time) bool {
	return now.Sub(start) < transcriptSendWindow
}

// transcriptProviderWait is the time before which a copy whose part r the provider did not
// accept may not be tried, for the pass that started at start (M4 of the E8 review): zero when
// the provider named no wait that is still running (the receipt's RetryAt; the transcript
// policy's own receipt wait is zero, invitation.go); otherwise transcriptPassSlack after its
// RetryAt, so that the copy comes due (transcriptAttemptDue) in the first pass that starts after
// the wait is over, whose sends deliverMail does not refuse for it.
func transcriptProviderWait(r *invitationReceipt, start time.Time) time.Time {
	if r == nil || r.Status != "retryable" || !start.Before(r.RetryAt) {
		return time.Time{}
	}
	return r.RetryAt.Add(transcriptPassSlack)
}

// transcriptRetryDelay is how long a request waits after its nth unsuccessful attempt: 1, 2, 4
// and 8 minutes, then every 15 (plan constant: retried for TranscriptMailRetryWindow).
func transcriptRetryDelay(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return time.Minute
	case attempts == 2:
		return 2 * time.Minute
	case attempts == 3:
		return 4 * time.Minute
	case attempts == 4:
		return 8 * time.Minute
	}
	return 15 * time.Minute
}

// transcriptPartKey is the receipt key of one part (from 1) of a reader's emailed copy:
// callrules.TranscriptPartReceiptID, which says why it is joined with "p" and not the plan's
// ":", and which component/retention derives too, to delete every part's receipt at the
// transcript's deadline.
func transcriptPartKey(room, key string, part int) string {
	return callrules.TranscriptPartReceiptID(room, key, part)
}

// transcriptPartFingerprint is the fingerprint a part's receipt keeps (mailPart): a core/id
// content fingerprint (the repository's rule for a plain fingerprint, TestNoSHA256InIntegrations) over
// the part's receipt key, its number, the number of parts in its copy and the composition
// version, never over its subject or body, which hold the call's words, names and times (owner
// decision 2: nothing derived from a transcript's words outlives its 30-day deadline; M6 of the
// E8 review). A closed transcript's lines are fixed, so a part composed again from them has the
// same bytes unless the composition changed, which transcriptPartComposition names; telling
// that apart is all the fingerprint is for (deliverMail sets Revised when it differs). No field
// can hold a NUL -- the key is "tdel", hex and "p" with the part's digits, the numbers are
// decimal, and the composition is a fixed name of letters, digits, dots and hyphens -- so the NUL
// separators cannot be forged.
func transcriptPartFingerprint(key string, part, count int) string {
	return string(id.New().FromString("memql.calls.transcript-part.v1\x00" + transcriptPartComposition + "\x00" + key + "\x00" + strconv.Itoa(part) + "\x00" + strconv.Itoa(count)))
}

// transcriptEnd is the end a transcript's close records and the moment it closes (the file
// note): the room's end and TranscriptCloseDelay after it; for a room that cannot be found or
// never ended, the latest the call can have run and transcriptStrandedClose after it opened. A
// state that recorded no opening is measured from the room's, and with neither from its own
// newest version, the last thing known to have happened in the call.
func transcriptEnd(t *transcriptState, room *roomRow) (end, closeAt time.Time) {
	if room != nil && !room.open() && !room.EndedAt.IsZero() {
		return room.EndedAt, room.EndedAt.Add(callrules.TranscriptCloseDelay)
	}
	opened := t.OpenedAt
	if opened.IsZero() && room != nil {
		opened = room.callStart()
	}
	if opened.IsZero() {
		opened = t.Version
	}
	return opened.Add(transcriptLongestCall), opened.Add(transcriptStrandedClose)
}

// transcriptPurgeDue is whether the native purge has work on a transcript: a removal of words
// not yet marked purged, or a deletion date that has passed (the purge then deletes it whole;
// the hourly sweep does too, and whichever comes first finds the other's work done).
func transcriptPurgeDue(t *transcriptState, now time.Time) bool {
	return slices.ContainsFunc(t.Removals, func(r transcriptRemoval) bool { return !r.Purged }) || transcriptExpired(t, now)
}

// transcriptStillReads is the reader rule a send asks again (ruling 3 at E8): the Callkey is a
// recorded reader the host has not taken off.
func transcriptStillReads(t *transcriptState, key string) bool {
	return slices.Contains(t.Readers, key) && !slices.Contains(t.RemovedReaders, key)
}

// DeliverTranscripts is one pass (the file note): every transcript with work left, closed when
// due, then its requested copies sent while the send window lasts, and the transcripts the
// native purge has work on, as {purges: [{siteId, roomId}]} -- an empty list, never null. It
// answers an error only beside that answer: when the due set cannot be read at all the answer
// is nil; otherwise the error joins what failed for single transcripts, each already logged,
// and the answer still holds every purge, so the automation purges the rest.
//
// TWO HALVES, CLOSES FIRST (M5 of the E8 review, the file note's "A bounded pass"): the first
// half reads every page of the due set and closes and plans each transcript, sending nothing;
// the second sends the planned copies, oldest first (transcriptSendOrder), starting none once
// transcriptSendWindow of the pass has gone. A slow or hanging provider therefore delays no close
// of this pass, and its purges are answered within it; a copy already started finishes its parts,
// which can carry the pass past its minute (the file note says what that costs the next one). A
// stopped pass (ctx) is asked at every transcript, in either half; a transcript the first half did
// not reach still has its purge answered, decided from the listing.
func (s *Service) DeliverTranscripts(ctx context.Context) (map[string]any, error) {
	start := s.now()
	purges := []map[string]any{}
	var failures []error
	var stopped error
	failed := func(room string, err error) {
		s.logger.Warn("calls: a transcript could not be closed or sent; the next pass tries again", "component", pluginName, "room", room, "reason", failureReason(err))
		failures = append(failures, fmt.Errorf("calls: transcript of room %q: %w", room, err))
	}
	var plans []*transcriptPlan
	cursor := ""
	for page := 0; ; page++ {
		if err := ctx.Err(); err != nil {
			stopped = err
			break
		}
		states, skipped, next, err := s.store.transcriptsDue(ctx, cursor)
		if err != nil {
			if page == 0 {
				return nil, err
			}
			failures = append(failures, err)
			break
		}
		for _, room := range skipped {
			s.logger.Warn("calls: a due transcript state could not be read; the next pass tries again", "component", pluginName, "room", room)
			failures = append(failures, fmt.Errorf("calls: the transcript state of room %q could not be read", room))
		}
		for _, listed := range states {
			if err := ctx.Err(); err != nil {
				stopped = err
				if transcriptPurgeDue(listed, start) {
					purges = append(purges, map[string]any{"siteId": listed.SiteID, "roomId": listed.RoomID})
				}
				continue
			}
			plan, purge, err := s.planTranscript(ctx, listed, start)
			if purge {
				purges = append(purges, map[string]any{"siteId": listed.SiteID, "roomId": listed.RoomID})
			}
			if err != nil {
				failed(listed.RoomID, err)
			}
			if plan != nil && len(plan.copies) > 0 {
				plans = append(plans, plan)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	transcriptSendOrder(plans)
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			stopped = err
			break
		}
		if !transcriptSendWindowOpen(s.now(), start) {
			break // the rest wait, pending and unchanged, for the next pass
		}
		owner, siteAccount, room := plan.state.OwnerUserID, plan.state.AccountID, plan.state.RoomID
		sent, err := s.sendTranscriptCopies(ctx, plan, start)
		if sent {
			err = errors.Join(err, s.settleTranscriptDue(ctx, owner, siteAccount, room))
		}
		if err != nil {
			failed(room, err)
		}
	}
	if stopped != nil {
		failures = append(failures, stopped)
	}
	return map[string]any{"purges": purges}, errors.Join(failures...)
}

// transcriptWaitingSince is the moment a pending copy has been waiting since: its next attempt's
// time when it has one, otherwise when it was asked for.
func transcriptWaitingSince(d *transcriptDelivery) time.Time {
	if !d.NextAttemptAt.IsZero() {
		return d.NextAttemptAt
	}
	return d.RequestedAt
}

// transcriptSendOrder orders the second half of a pass oldest first: each plan's copies, and the
// plans by their oldest copy (transcriptWaitingSince), ties in the order listed.
//
// WHY (N-b of the E8 fix-round re-review). The send half starts no copy once the send window has
// gone, so under sustained load -- more copies due across the cluster than half a minute of sends
// -- the copies it never reaches wait, unchanged, for the next pass. In the order the due set is
// listed (room id order) the same transcripts would be reached last on every pass, up to the end of
// their retry window. Oldest first, a copy left waiting is among the first the next pass sends.
func transcriptSendOrder(plans []*transcriptPlan) {
	for _, plan := range plans {
		sort.SliceStable(plan.copies, func(a, b int) bool {
			return transcriptWaitingSince(plan.copies[a]).Before(transcriptWaitingSince(plan.copies[b]))
		})
	}
	sort.SliceStable(plans, func(a, b int) bool {
		return transcriptWaitingSince(plans[a].copies[0]).Before(transcriptWaitingSince(plans[b].copies[0]))
	})
}

// planTranscript is one transcript's turn in the first half of the pass: closed when due, its
// requests' reader rule decided (closeAndPlan), and whether the purge has work on it, decided
// from the newest state read. A transcript whose close is not due yet is decided from the listed
// state and a fresh read of its room, without its gate, and has nothing to send.
func (s *Service) planTranscript(ctx context.Context, listed *transcriptState, start time.Time) (*transcriptPlan, bool, error) {
	purge := transcriptPurgeDue(listed, start)
	if listed.Status != "closed" {
		room, err := s.store.roomByID(memql.ContextWithFreshRead(ctx), listed.OwnerUserID, listed.AccountID, listed.RoomID)
		if err != nil {
			return nil, purge, err
		}
		if _, closeAt := transcriptEnd(listed, room); s.now().Before(closeAt) {
			return nil, purge, nil
		}
	}
	plan, err := s.closeAndPlan(ctx, listed)
	if err != nil || plan == nil {
		return nil, purge, err
	}
	return plan, plan.purge, nil
}

// transcriptPlan is what one transcript's turn decided under its room gate: the state as
// written, the room (nil when it cannot be found), whether the purge has work on it, and the
// requests still to send.
type transcriptPlan struct {
	state  *transcriptState
	room   *roomRow
	purge  bool
	copies []*transcriptDelivery
}

// closeAndPlan closes the transcript when its close is due and decides its pending requests'
// reader rule, under the room gate with every row read fresh (the file note, "The close" and
// step 1 of "The email"). Nil when the state is gone (purged meanwhile).
func (s *Service) closeAndPlan(ctx context.Context, listed *transcriptState) (*transcriptPlan, error) {
	owner, siteAccount, roomID := listed.OwnerUserID, listed.AccountID, listed.RoomID
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return nil, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	t, err := s.store.transcriptState(fresh, owner, siteAccount, roomID)
	if err != nil || t == nil {
		return nil, err
	}
	// The listing named the site and the owner; a state that now says otherwise is not the
	// transcript the pass meant to act on, and neither is a room of another site under its id.
	if t.SiteID != listed.SiteID || (t.OwnerUserID != "" && t.OwnerUserID != owner) {
		return nil, accountRefusal("processing_unavailable")
	}
	// THE TURN KEEPS THE LISTING'S OWNER AND ACCOUNT. The account the borrow is marked for is
	// the one the listed state recorded, read off the row by the cluster's own listing
	// (transcriptsDue), never anything a caller sent; the rest of this transcript's turn, its
	// close and its sends (plan.state) borrow the same pair. A state whose account changed
	// between the listing and this read is read under the listed mark; if that no longer lets
	// the owner read it, the read above came back empty and the next pass lists it again.
	t.OwnerUserID, t.AccountID = owner, siteAccount
	room, err := s.store.roomByID(fresh, owner, siteAccount, roomID)
	if err != nil {
		return nil, err
	}
	if room != nil && (room.SiteID != t.SiteID || room.OwnerUserID != owner) {
		return nil, accountRefusal("processing_unavailable")
	}
	deliveries, err := s.transcriptDeliveries(fresh, owner, siteAccount, t)
	if err != nil {
		return nil, err
	}
	now := s.now()
	plan := &transcriptPlan{state: t, room: room}
	if t.Status != "closed" {
		end, closeAt := transcriptEnd(t, room)
		if now.Before(closeAt) {
			plan.purge = transcriptPurgeDue(t, now)
			return plan, nil
		}
		if err := s.closeTranscript(fresh, t, room, end, now, deliveries); err != nil {
			return nil, err
		}
	}
	plan.purge = transcriptPurgeDue(t, now)
	for _, key := range t.EmailKeys {
		d := deliveries[key]
		if d == nil || d.Status != "pending" {
			continue
		}
		if !transcriptStillReads(t, key) {
			// Ruling 3 at E8: a host removal's cancel may have failed after its reader write.
			d.Status, d.SealedEmail, d.NextAttemptAt, d.FinishedAt = "cancelled", "", time.Time{}, now
			if err := s.store.saveTranscriptDelivery(fresh, owner, siteAccount, d, now); err != nil {
				return nil, err
			}
			continue
		}
		plan.copies = append(plan.copies, d)
	}
	// A closed transcript leaves the due set once nothing is pending and every removal is
	// purged; a state left due by a pass that stopped part way is settled here.
	due := t.Due
	t.recomputeDue(transcriptDeliveryStatuses(deliveries))
	if t.Due != due {
		if err := s.store.saveTranscriptState(fresh, owner, siteAccount, t, now); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// closeTranscript writes the close (the file note, "The close"): one version of the state,
// closed, with its end, its deletion date, its last receive sequence and the final pause. The
// caller holds the room gate and read t, room and deliveries fresh under it.
func (s *Service) closeTranscript(ctx context.Context, t *transcriptState, room *roomRow, end, now time.Time, deliveries map[string]*transcriptDelivery) error {
	owner, siteAccount := t.OwnerUserID, t.AccountID
	last, err := s.transcriptLastSequence(ctx, owner, siteAccount, t)
	if err != nil {
		return err
	}
	if room != nil && t.Status == "open" {
		spans, err := s.finalTranscriptPause(ctx, *room, t, end)
		if err != nil {
			return err
		}
		for _, span := range spans {
			addTranscriptGap(t, callrules.TranscriptGap{Kind: "paused", From: transcriptStamp(span.from), To: transcriptStamp(span.to)})
		}
	}
	t.Status, t.EndedAt, t.ClosedAt, t.DeleteAt, t.LastSequence = "closed", end, now, end.Add(callrules.TranscriptRetention), last
	t.Title, _ = transcriptMailHeading(t, room)
	t.recomputeDue(transcriptDeliveryStatuses(deliveries))
	return s.store.saveTranscriptState(ctx, owner, siteAccount, t, now)
}

// transcriptMailHeading is the title and the opening a copy names: the room's title, or for a
// call with none "Call · <date>" (callTitle), and the room's opening, the state's when the room
// cannot be found. The close records the title on the state (closeTranscript), and every copy is
// composed from what it recorded (sendTranscriptCopies); the opening never changes.
func transcriptMailHeading(t *transcriptState, room *roomRow) (string, time.Time) {
	title, opened := "", t.OpenedAt
	if room != nil {
		title = room.Title
		if !room.OpenedAt.IsZero() {
			opened = room.OpenedAt
		}
	}
	return callTitle(title, opened), opened
}

// transcriptLastSequence is the room's last receive sequence: its processing rate row's, which
// every saved segment took its sequence from under the room gate; or, when that row is gone,
// the highest sequence saved, found by reading every derived id up to the call's bound (the
// file note). Never below what the state already recorded.
func (s *Service) transcriptLastSequence(ctx context.Context, owner, siteAccount string, t *transcriptState) (int64, error) {
	rate, err := s.store.processingRate(ctx, owner, siteAccount, t.SiteID, t.RoomID)
	if err != nil {
		return 0, err
	}
	if rate != nil {
		return max(t.LastSequence, rate.TranscriptSequence), nil
	}
	last := t.LastSequence
	for from := int64(1); from <= callrules.TranscriptSegmentLimit; from += 100 {
		ids := make([]string, 0, 100)
		for n := from; n < from+100 && n <= callrules.TranscriptSegmentLimit; n++ {
			ids = append(ids, callrules.TranscriptSegmentID(t.RoomID, n))
		}
		rows, err := s.store.transcriptSegments(ctx, owner, siteAccount, ids)
		if err != nil {
			return 0, err
		}
		for _, g := range rows {
			if g.RoomID == t.RoomID && g.Sequence > last {
				last = g.Sequence
			}
		}
	}
	return last, nil
}

// finalTranscriptPause is the time the worker stopped covering the call before it ended
// (uncoveredSpeech, from the journal's CoveredUntil to end), read fresh under the room gate the
// caller holds. A seat still in a room that never ended is judged by its speech authority now,
// as a worker's answer judges it.
func (s *Service) finalTranscriptPause(ctx context.Context, room roomRow, t *transcriptState, end time.Time) ([]transcriptSpan, error) {
	owner, siteAccount := t.OwnerUserID, t.AccountID
	seats, err := s.store.seatsForRoom(ctx, owner, siteAccount, room.ID)
	if err != nil {
		return nil, err
	}
	j, err := s.store.processing(ctx, owner, siteAccount, room.ID)
	if err != nil {
		return nil, err
	}
	var coveredUntil time.Time
	if j != nil {
		coveredUntil = j.CoveredUntil
	} else {
		j = newProcessing(room)
	}
	var authority map[string]seatAuthority
	if slices.ContainsFunc(seats, func(seat seatRow) bool { return seat.occupying() }) {
		if authority, err = s.seatAuthorities(ctx, room, seats, j, t); err != nil {
			return nil, err
		}
	}
	return uncoveredSpeech(room, seats, authority, t, coveredUntil, end), nil
}

// transcriptDeliveries reads the delivery of every Callkey on the state's EmailKeys, fresh, by
// its derived id: nil for a key whose request was never written (the request writes the key
// first). A row naming another call or Callkey under the id is refused.
func (s *Service) transcriptDeliveries(ctx context.Context, owner, siteAccount string, t *transcriptState) (map[string]*transcriptDelivery, error) {
	out := make(map[string]*transcriptDelivery, len(t.EmailKeys))
	for _, key := range t.EmailKeys {
		d, err := s.store.transcriptDelivery(ctx, owner, siteAccount, callrules.TranscriptDeliveryID(t.RoomID, key))
		if err != nil {
			return nil, err
		}
		if d != nil && (d.KeyID != key || d.RoomID != t.RoomID || d.SiteID != t.SiteID) {
			return nil, accountRefusal("processing_unavailable")
		}
		out[key] = d
	}
	return out, nil
}

// transcriptDeliveryStatuses is each request's status by Callkey, what recomputeDue reads.
func transcriptDeliveryStatuses(deliveries map[string]*transcriptDelivery) map[string]string {
	out := make(map[string]string, len(deliveries))
	for key, d := range deliveries {
		if d != nil {
			out[key] = d.Status
		}
	}
	return out
}

// settleTranscriptDue works out again, under the room gate, whether a closed transcript still has
// work, once its turn's sends have finished what they could, and writes it when it changed.
func (s *Service) settleTranscriptDue(ctx context.Context, owner, siteAccount, roomID string) error {
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	t, err := s.store.transcriptState(fresh, owner, siteAccount, roomID)
	if err != nil || t == nil || t.Status != "closed" {
		return err
	}
	deliveries, err := s.transcriptDeliveries(fresh, owner, siteAccount, t)
	if err != nil {
		return err
	}
	due := t.Due
	t.recomputeDue(transcriptDeliveryStatuses(deliveries))
	if t.Due == due {
		return nil
	}
	return s.store.saveTranscriptState(fresh, owner, siteAccount, t, s.now())
}

// sendTranscriptCopies sends the plan's requests whose time has come (the file note, "The
// email"), for the pass that started at start, and says whether any was tried, so a pass that
// only found requests waiting for their next attempt does not take the room's gate again: the
// lines are read once, outside every gate (they are fixed from the close on), and composed once;
// each request then gets its own address on the same parts. No copy starts once the pass's send
// window has gone (the file note, "A bounded pass"); one that has started finishes its parts,
// which were reserved together.
func (s *Service) sendTranscriptCopies(ctx context.Context, plan *transcriptPlan, start time.Time) (bool, error) {
	t := plan.state
	// The retry window runs from the close. A closed state always records when it closed; one
	// that does not is measured from its newest write, never from the zero time, which would
	// end every request at once.
	closedAt := t.ClosedAt
	if closedAt.IsZero() {
		closedAt = t.Version
	}
	windowEnd := closedAt.Add(callrules.TranscriptMailRetryWindow)
	var due []*transcriptDelivery
	for _, d := range plan.copies {
		if transcriptAttemptDue(d.NextAttemptAt, start) || !start.Before(windowEnd) {
			due = append(due, d)
		}
	}
	if len(due) == 0 {
		return false, nil
	}
	var failures []error
	if t.LastSequence > 0 {
		// Reading the lines costs a read per hundred sequences; with no sequence there is
		// nothing to read, and the copies end not_sent below.
		rest, err := s.waitForTranscriptBudget(ctx, t, due, start, windowEnd)
		if len(rest) == 0 {
			return true, err
		}
		due, failures = rest, append(failures, err)
	}
	lines, err := s.transcriptMailLines(ctx, t.OwnerUserID, t.AccountID, t)
	if err != nil {
		return true, errors.Join(append(failures, err)...)
	}
	if len(lines) == 0 {
		// Step 2: nothing to send, ever.
		for _, d := range due {
			failures = append(failures, s.finishTranscriptDelivery(ctx, t.OwnerUserID, t.AccountID, t.RoomID, d.ID, "not_sent", 0))
		}
		return true, errors.Join(failures...)
	}
	// THE COMPOSITION IS FIXED AT THE CLOSE (Minor 4 of the E8 fix-round re-review; controller
	// ruling for the final fix wave). A part's length budget depends on its head, which holds the
	// title, and the host may rename a call after it ended (history_actions.go renameHistory). So
	// the close records the title it saw (closeTranscript), and every part of every copy is
	// composed from that: a part retried after a rename is the part composed before, and no line
	// at a boundary is repeated or dropped. A state closed before the title was recorded has none,
	// and is composed from the room's title as it stands.
	title, opened := transcriptMailHeading(t, plan.room)
	if t.Title != "" {
		title = t.Title
	}
	parts := composeTranscriptMail(title, opened, t.EndedAt, t.Gaps, len(t.Removals), lines)
	for _, d := range due {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if !transcriptSendWindowOpen(s.now(), start) {
			break // the rest wait, pending and unchanged, for the next pass
		}
		failures = append(failures, s.sendTranscriptCopy(ctx, t, d, parts, windowEnd, start))
	}
	return true, errors.Join(failures...)
}

// waitForTranscriptBudget is N4 of the E8 review: when the site's transcript budget has no
// attempt left, a copy nothing of which has been tried -- its first part has no receipt, or one
// the provider did not accept -- can only wait, since every one of its parts needs the budget; it
// is scheduled now (retryTranscriptDelivery, honouring a wait the provider named, M4), as the
// refused reservation would schedule it, without the transcript's lines being read and composed
// for it. Parts are sent in order, so a first part not taken means no later part was tried. The
// copies it does not schedule are answered: every one when the budget has room or the retry
// window is over (the window's end needs each part's receipt), and otherwise those a part of
// which was tried, whose receipts may still settle the copy without the budget.
func (s *Service) waitForTranscriptBudget(ctx context.Context, t *transcriptState, due []*transcriptDelivery, start, windowEnd time.Time) ([]*transcriptDelivery, error) {
	if !start.Before(windowEnd) {
		return due, nil
	}
	owner, siteAccount := t.OwnerUserID, t.AccountID
	fresh := memql.ContextWithFreshRead(ctx)
	now := s.now()
	budget, err := s.mailBudget(fresh, transcriptMailPolicy, callrules.SiteRef{SiteID: t.SiteID, OwnerUserID: owner, AccountID: siteAccount}, now)
	if err != nil {
		return due, err
	}
	if budget.admits(transcriptMailPolicy, 1, now) == nil {
		return due, nil
	}
	var rest []*transcriptDelivery
	var failures []error
	for _, d := range due {
		first, err := s.store.invitationByID(fresh, owner, siteAccount, transcriptPartKey(t.RoomID, d.KeyID, 1))
		switch {
		case err != nil:
			failures = append(failures, err)
		case first == nil || first.Status == "retryable":
			failures = append(failures, s.retryTranscriptDelivery(ctx, owner, siteAccount, t.RoomID, d.ID, d.Parts, start, transcriptProviderWait(first, start)))
		default:
			rest = append(rest, d)
		}
	}
	return rest, errors.Join(failures...)
}

// transcriptMailLines is every line a copy holds: the saved segments 1..LastSequence, read by
// their derived ids, in receive order, without the lines of every Callkey that removed its
// words (purged or not), as a reader's page leaves them out. A sequence with no row is a hole.
func (s *Service) transcriptMailLines(ctx context.Context, owner, siteAccount string, t *transcriptState) ([]callrules.TranscriptLine, error) {
	removed := map[string]bool{}
	for _, r := range t.Removals {
		removed[r.KeyID] = true
	}
	var lines []callrules.TranscriptLine
	for from := int64(1); from <= t.LastSequence; from += 100 {
		ids := make([]string, 0, 100)
		for n := from; n < from+100 && n <= t.LastSequence; n++ {
			ids = append(ids, callrules.TranscriptSegmentID(t.RoomID, n))
		}
		rows, err := s.store.transcriptSegments(memql.ContextWithFreshRead(ctx), owner, siteAccount, ids)
		if err != nil {
			return nil, err
		}
		sort.Slice(rows, func(a, b int) bool { return rows[a].Sequence < rows[b].Sequence })
		for _, g := range rows {
			if g.RoomID != t.RoomID || g.ID != callrules.TranscriptSegmentID(t.RoomID, g.Sequence) {
				return nil, accountRefusal("processing_unavailable")
			}
			if removed[g.SpeakerKeyID] {
				continue
			}
			lines = append(lines, callrules.TranscriptLine{Sequence: g.Sequence, At: transcriptStamp(g.ReceivedAt), Speaker: g.SpeakerName, Text: g.Text})
		}
	}
	return lines, nil
}

// sendTranscriptCopy is steps 3 to 5 of the file note for one request, in the pass that started
// at start: what its parts' receipts say, the retry window, the request's retry time, a wait the
// provider named, one reservation for the parts still to send, and the sends, in order, each
// through the receipt path.
func (s *Service) sendTranscriptCopy(ctx context.Context, t *transcriptState, d *transcriptDelivery, parts []email.Message, windowEnd, start time.Time) error {
	owner, siteAccount, roomID, key := t.OwnerUserID, t.AccountID, t.RoomID, d.KeyID
	// The site the parts are sent for carries the account the state records beside its owner
	// (closeAndPlan), so every borrow deliverMail and reserveMail make for it is marked for the
	// transcript's own account.
	site := callrules.SiteRef{SiteID: t.SiteID, OwnerUserID: owner, AccountID: siteAccount}
	finish := func(status string, accepted int) error {
		return s.finishTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, status, accepted)
	}
	address, err := secret.Decrypt(d.SealedEmail)
	if err != nil || address == "" {
		// An address that no longer opens (the master key changed) can never be sent to.
		s.logger.Warn("calls: a transcript email address no longer opens; the request ends not sent", "component", pluginName, "room", roomID)
		return finish("not_sent", 0)
	}
	if len(parts) > callrules.TranscriptMailPartLimit || len(parts) > transcriptMailPolicy.SiteMinute || len(parts) > transcriptMailPolicy.SiteDay {
		// The parts are reserved together, so more than one window holds can never be sent; and
		// the deadline purge derives a copy's part receipts up to TranscriptMailPartLimit, so a
		// receipt past it would outlive the transcript. Refused before any receipt is written.
		// The bounds (segments, text, name lengths) keep a copy far below this, so this guards a
		// change to them rather than any transcript a call can save.
		return finish("not_sent", 0)
	}
	// authorize is asked before and after each part's receipt is written, under the room gate
	// (ruling 3 at E8): the transcript is closed, the Callkey still reads it, and the request is
	// still pending with the address the parts were addressed to.
	authorize := func(fresh context.Context) error {
		st, err := s.store.transcriptState(fresh, owner, siteAccount, roomID)
		if err != nil {
			return err
		}
		if st == nil || st.Status != "closed" || st.SiteID != t.SiteID {
			return callrules.ErrConflict
		}
		if !transcriptStillReads(st, key) {
			return transcriptNotReader()
		}
		current, err := s.store.transcriptDelivery(fresh, owner, siteAccount, d.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Status != "pending" || current.SealedEmail != d.SealedEmail {
			return callrules.ErrConflict
		}
		return nil
	}
	send := func(i int) (callrules.InviteResult, error) {
		message := parts[i]
		message.To = address
		partKey := transcriptPartKey(roomID, key, i+1)
		return s.deliverMail(ctx, transcriptMailPolicy, site, roomID, roomGate(roomID), partKey, &mailPart{Fingerprint: transcriptPartFingerprint(partKey, i+1, len(parts))}, authorize, func(context.Context) (email.Message, error) { return message, nil })
	}
	// Step 3: what each part's receipt says. A receipt that is attempting or unknown is
	// answered from (deliverMail replays it, sending nothing); no receipt, or a retryable one,
	// is a part still to send, and a retryable one whose provider named a wait still running
	// holds the copy until then (notBefore).
	fresh := memql.ContextWithFreshRead(ctx)
	accepted, captured := 0, 0
	var todo []int
	var notBefore time.Time
	for i := range parts {
		r, err := s.store.invitationByID(fresh, owner, siteAccount, transcriptPartKey(roomID, key, i+1))
		if err != nil {
			return err
		}
		switch {
		case r == nil || r.Status == "retryable":
			todo = append(todo, i)
			if wait := transcriptProviderWait(r, start); wait.After(notBefore) {
				notBefore = wait
			}
			continue
		case r.Status == "sent" || r.Status == "captured":
		default:
			got, err := send(i)
			if errors.Is(err, errMailRecordUnreadable) && !start.Before(windowEnd) {
				// The provider's record could not be asked and the retry window is over: nobody
				// will learn more about this part in time, so the copy ends uncertain (Minor 2 of
				// the E8 fix-round re-review). Before the window's end the error leaves the copy
				// pending for the next pass to ask again.
				return finish("uncertain", accepted)
			}
			if err != nil {
				return err
			}
			switch {
			case got.Status == "pending":
				return nil
			case got.Status == "retryable":
				// The provider's record says it never took the part (transcriptPartReplay wrote
				// its receipt retryable): a part still to send, never an uncertain outcome.
				todo = append(todo, i)
				continue
			case got.Status != "sent" && got.Status != "captured":
				return finish("uncertain", accepted)
			}
			r.Status = got.Status
		}
		accepted++
		if r.Status == "captured" {
			captured++
		}
	}
	whole := func() error {
		if captured == len(parts) {
			return finish("captured", accepted)
		}
		return finish("sent", accepted)
	}
	if len(todo) == 0 {
		return whole()
	}
	// Step 4: the retry window, and the request's own retry time (the caller passes only due
	// requests and those whose window is over; this keeps the rule beside the send).
	if !start.Before(windowEnd) {
		return finish("not_sent", accepted)
	}
	if !transcriptAttemptDue(d.NextAttemptAt, start) {
		return nil
	}
	// A WAIT THE PROVIDER NAMED IS NOT SPENT (M4 of the E8 review): a part whose receipt holds a
	// RetryAt still running (a throttle's Retry-After) cannot be sent before it -- deliverMail
	// would refuse it locally -- so the copy waits for the later of its schedule and that wait,
	// and nothing is reserved for it now. Invitations ask RetryAt before their budget the same way.
	if !notBefore.IsZero() {
		return s.retryTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, accepted, start, notBefore)
	}
	// Step 5: one reservation for every part still to send, then the parts in order.
	if s.invitationSender == nil {
		return s.retryTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, accepted, start, time.Time{})
	}
	if _, err := email.ResolveDeliverySender(fresh, s.invitationSender(), email.SendAs{}); err != nil {
		return s.retryTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, accepted, start, time.Time{})
	}
	if err := s.reserveMail(ctx, transcriptMailPolicy, site, len(todo)); err != nil {
		var limited *callrules.InvitationLimit
		if !errors.As(err, &limited) {
			return err
		}
		return s.retryTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, accepted, start, time.Time{})
	}
	for _, i := range todo {
		got, err := send(i)
		if err != nil {
			if errors.Is(err, errMailRefused) {
				// REFUSED FOR GOOD (M4 of the E8 review): the provider did not take the part and
				// says these bytes would be refused again, so a day of retries would only spend
				// the site's budget and the provider's patience. The copy ends not_sent now, its
				// address cleared; parts already taken stay counted. The reader can download the
				// transcript from History.
				s.logger.Warn("calls: the mail provider refused a transcript email for good; the request ends not sent", "component", pluginName, "room", roomID)
				return finish("not_sent", accepted)
			}
			// Not taken this time -- the provider refused the part (its receipt says retryable),
			// the provider was busy, or the request changed under the send -- so the request
			// waits for its next attempt; a request no longer pending is left as it stands. A
			// wait the provider named on the way (a reservation it refused for a throttle,
			// InvitationLimit) is waited for as a receipt's RetryAt is (transcriptProviderWait;
			// N-c of the E8 fix-round re-review), so the next attempt reserves no budget the
			// provider would refuse again.
			var notBefore time.Time
			if limited := (*callrules.InvitationLimit)(nil); errors.As(err, &limited) && limited.RetryAfter > 0 {
				notBefore = s.now().Add(limited.RetryAfter).Add(transcriptPassSlack)
			}
			return errors.Join(s.retryTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, accepted, start, notBefore), transcriptSendError(err))
		}
		switch got.Status {
		case "sent":
		case "captured":
			captured++
		case "pending":
			return nil
		default:
			outcome, err := s.lostPartOutcome(ctx, owner, siteAccount, transcriptPartKey(roomID, key, i+1), func() (callrules.InviteResult, error) { return send(i) })
			switch {
			case err != nil:
				return err
			case outcome == "pending":
				return nil
			case outcome == "retry":
				return s.retryTranscriptDelivery(ctx, owner, siteAccount, roomID, d.ID, accepted, start, time.Time{})
			case outcome == "captured":
				captured++
			case outcome != "sent":
				return finish("uncertain", accepted)
			}
		}
		accepted++
	}
	return whole()
}

// lostPartOutcome decides a part whose send answered "unknown", from its receipt read again
// (M3 of the E8 review): "sent" or "captured" when the part is to be counted as taken, "pending"
// when the request is to stay as it is for a later pass, "retry" when it is to wait for its next
// attempt, "uncertain" when the copy ends so. deliverMail answers "unknown" when the provider's
// answer said nothing, and also when the provider answered but the finalization's gate, its read
// or its write failed, which leaves the receipt "attempting"; the receipt tells the two apart.
//
//   - Still attempting, whatever the attempt's age: only the final status was lost. The
//     request stays pending, and the next pass answers the part from its receipt
//     (transcriptPartReplay), which asks the provider's own record (email.DeliveryOutcomes) once
//     the attempt can no longer be in flight.
//   - A re-read that fails: the same, the error going to the pass's log.
//   - Sent or captured: the final status landed after all.
//   - Unknown: the provider's answer itself said nothing. Its record is asked once more (replay:
//     the receipt is not retryable, so deliverMail sends nothing and answers from the record): a
//     part the record says the provider took counts as sent; one it says the provider never took
//     waits for the copy's next attempt, its receipt now retryable; a record that could not be
//     asked leaves the request pending, the error going to the pass's log (Minor 2 of the E8
//     fix-round re-review); and a record that answers unknown ends the copy uncertain.
//   - No receipt, or another status, which no writer leaves after an attempt: uncertain, never a
//     resend.
//
// No path sends a part the provider may have taken again: the copy is never sent twice.
func (s *Service) lostPartOutcome(ctx context.Context, owner, siteAccount, partKey string, replay func() (callrules.InviteResult, error)) (string, error) {
	r, err := s.store.invitationByID(memql.ContextWithFreshRead(ctx), owner, siteAccount, partKey)
	switch {
	case err != nil:
		return "pending", err
	case r == nil:
		return "uncertain", nil
	case r.Status == "attempting":
		return "pending", nil
	case r.Status == "sent" || r.Status == "captured":
		return r.Status, nil
	case r.Status == "unknown":
		got, err := replay()
		switch {
		case err != nil:
			return "pending", err
		case got.Status == "sent" || got.Status == "captured":
			return got.Status, nil
		case got.Status == "retryable":
			return "retry", nil
		}
	}
	return "uncertain", nil
}

// transcriptSendError is what a part's refused send reports to the pass's log: a provider
// that did not take the part, or was busy, is the retry schedule's business and no failure of
// the pass; anything else is.
func transcriptSendError(err error) error {
	var limited *callrules.InvitationLimit
	if errors.Is(err, callrules.ErrInvitationUnavailable) || errors.As(err, &limited) {
		return nil
	}
	return err
}

// finishTranscriptDelivery ends a pending request with status, its address cleared and the
// parts the provider took recorded, under the room gate with the request read fresh: a request
// another pass already finished is left as it stands.
func (s *Service) finishTranscriptDelivery(ctx context.Context, owner, siteAccount, roomID, id, status string, accepted int) error {
	return s.updatePendingDelivery(ctx, owner, siteAccount, roomID, id, func(d *transcriptDelivery, now time.Time) {
		d.Status, d.SealedEmail, d.NextAttemptAt, d.FinishedAt, d.Parts = status, "", time.Time{}, now, accepted
	})
}

// retryTranscriptDelivery makes a pending request wait for its next attempt, recording the parts
// the provider has taken so far: transcriptRetryDelay after the start of the pass that tried it
// (every stamp of a pass is reckoned from its start, so the retry names the pass it is due in,
// transcriptAttemptDue; M1 of the E8 review), or notBefore when that is later (a wait the
// provider named, transcriptProviderWait; M4).
func (s *Service) retryTranscriptDelivery(ctx context.Context, owner, siteAccount, roomID, id string, accepted int, start, notBefore time.Time) error {
	return s.updatePendingDelivery(ctx, owner, siteAccount, roomID, id, func(d *transcriptDelivery, _ time.Time) {
		d.Attempts++
		d.NextAttemptAt, d.Parts = start.Add(transcriptRetryDelay(d.Attempts)), accepted
		if notBefore.After(d.NextAttemptAt) {
			d.NextAttemptAt = notBefore
		}
	})
}

// updatePendingDelivery changes a request that is still pending, under the room gate every
// writer of a request holds, read fresh and written at a version after the one read.
func (s *Service) updatePendingDelivery(ctx context.Context, owner, siteAccount, roomID, id string, change func(*transcriptDelivery, time.Time)) error {
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	d, err := s.store.transcriptDelivery(fresh, owner, siteAccount, id)
	if err != nil || d == nil || d.Status != "pending" {
		return err
	}
	now := s.now()
	change(d, now)
	return s.store.saveTranscriptDelivery(fresh, owner, siteAccount, d, now)
}

// markTranscriptPurged marks purged the removals of words the native purge purged for one
// transcript (callsTranscriptPurged): every unpurged removal recorded at or before stateVersion,
// the version of the state the purge read them from under the room gate. It then works out
// again whether the transcript has work left. The state is found as the cluster acting, since
// the builtin is handed only the site and the room, and is then read and written as its owner.
//
// A VERSION, NEVER A CALLKEY (M3 of the final engine review; design sections 4 and 5: removals
// are counted, never named). The automation binds the purge's answer and this one as statement
// results, which its run journal keeps, archived, in rows a cluster owner reads, so neither
// names a Callkey.
//
// WHICH REMOVALS THE PURGE READ. A removal is only ever added to the state, under the room gate,
// and a Callkey records one; so the purge purged every removal the state held at stateVersion,
// deleting each one's lines up to its Through (no segment of a Callkey is saved after its removal
// is recorded, seatSpeechStands). When the state still stands at that version, those are every
// unpurged removal it holds, and they are marked. When a later write moved it on, the newest
// version alone cannot say which removals came after the purge's read: a removal's At is its
// recorder's clock, which can lie before a version written earlier (a replica whose clock runs
// behind, or two writes within one microsecond, VersionTimeAfter). So the removals that may have
// been read -- every unpurged one whose At is at or before stateVersion, which includes all that
// were -- are marked only once their words are checked gone (transcriptWordsGone), outside the
// gate, since a removed Callkey's words never come back: a removal recorded after the purge, with
// words left, stays unmarked, the transcript stays due, and the next pass purges it. A removal
// recorded after the purge with no words at all may be marked with the others, which is true of
// it. A state older than stateVersion, or none (deleted at its deadline), marks nothing.
func (s *Service) markTranscriptPurged(ctx context.Context, site, roomID string, stateVersion time.Time) (int, error) {
	site, roomID = memql.BareShortId(site), memql.BareShortId(roomID)
	listed, err := s.store.transcriptStateAsCluster(ctx, roomID)
	if err != nil || listed == nil {
		return 0, err
	}
	if listed.SiteID != site {
		return 0, accountRefusal("processing_unavailable")
	}
	// The owner and the account the cluster's read of the state found on it (never the
	// builtin's arguments, which name only the site, the room and a state version): every
	// borrow below is marked for the transcript's own account.
	owner, siteAccount := listed.OwnerUserID, listed.AccountID
	// mark marks, under the room gate with the state read fresh, the unpurged removals at or
	// before stateVersion: all of them while the state stands at it, otherwise those whose words
	// were checked gone. It answers how many it marked and which it could not decide.
	mark := func(gone map[string]bool) (int, []transcriptRemoval, error) {
		release, err := s.gates(ctx, roomGate(roomID))
		if err != nil {
			return 0, nil, err
		}
		defer release()
		fresh := memql.ContextWithFreshRead(ctx)
		t, err := s.store.transcriptState(fresh, owner, siteAccount, roomID)
		if err != nil || t == nil || t.Version.Before(stateVersion) {
			return 0, nil, err
		}
		if t.SiteID != site {
			return 0, nil, accountRefusal("processing_unavailable")
		}
		unchanged := t.Version.Equal(stateVersion)
		marked := 0
		var undecided []transcriptRemoval
		for i, r := range t.Removals {
			switch {
			case r.Purged || !transcriptRemovalAtOrBefore(r, stateVersion):
			case unchanged || gone[r.KeyID]:
				t.Removals[i].Purged = true
				marked++
			default:
				undecided = append(undecided, r)
			}
		}
		if marked == 0 {
			return 0, undecided, nil
		}
		var statuses map[string]string
		if t.Status == "closed" {
			deliveries, err := s.transcriptDeliveries(fresh, owner, siteAccount, t)
			if err != nil {
				return 0, nil, err
			}
			statuses = transcriptDeliveryStatuses(deliveries)
		}
		t.recomputeDue(statuses)
		if err := s.store.saveTranscriptState(fresh, owner, siteAccount, t, s.now()); err != nil {
			return 0, nil, err
		}
		return marked, undecided, nil
	}
	marked, undecided, err := mark(nil)
	if err != nil || len(undecided) == 0 {
		return marked, err
	}
	gone := map[string]bool{}
	for _, r := range undecided {
		if gone[r.KeyID], err = s.transcriptWordsGone(ctx, owner, siteAccount, roomID, r.KeyID, r.Through); err != nil {
			return marked, err
		}
	}
	more, _, err := mark(gone)
	return marked + more, err
}

// transcriptRemovalAtOrBefore is whether a removal's recorded time is at or before a state version,
// compared to the microsecond. A version is a microsecond (memql.VersionTimeAfter truncates, and
// the database keeps microseconds), while At keeps the recorder's nanoseconds: a removal recorded
// in version V itself can read a few hundred nanoseconds after V, and compared exactly it would
// never be marked, keeping its transcript due for good. Truncated, every removal a version holds
// is at or before it, since its own version is at or after its time truncated.
func transcriptRemovalAtOrBefore(r transcriptRemoval, version time.Time) bool {
	return !r.At.UTC().Truncate(time.Microsecond).After(version)
}

// transcriptWordsGone is whether no saved segment of the Callkey key with a sequence up to
// through is left in the room's transcript: the segments are read fresh by their derived ids, a
// hundred at a time (at most callrules.TranscriptSegmentLimit, so a hundred reads). Outside the
// room gate, which every publish holds: a removed Callkey's segments are never saved again, so
// what it finds gone stays gone.
func (s *Service) transcriptWordsGone(ctx context.Context, owner, siteAccount, roomID, key string, through int64) (bool, error) {
	key, through = memql.BareShortId(key), min(through, callrules.TranscriptSegmentLimit)
	for from := int64(1); from <= through; from += 100 {
		ids := make([]string, 0, 100)
		for n := from; n < from+100 && n <= through; n++ {
			ids = append(ids, callrules.TranscriptSegmentID(roomID, n))
		}
		rows, err := s.store.transcriptSegments(memql.ContextWithFreshRead(ctx), owner, siteAccount, ids)
		if err != nil {
			return false, err
		}
		for _, g := range rows {
			if g.SpeakerKeyID == key {
				return false, nil
			}
		}
	}
	return true, nil
}

// composeTranscriptMail renders a transcript as plain-text email parts, To left for the caller
// (the file note, "The email"): one part when it fits callrules.TranscriptMailPartBytes, else
// numbered parts of whole lines, each with the same head and "Part i of n.". Every text is made
// one line (control characters become spaces), so a word, a name or a title can never start a
// line of its own or reach a header; a title and a name also lose their Unicode format
// characters (transcriptMailLabel); times are UTC. A single line longer than a part, which the
// bounds on a segment's text and a name's length make impossible, would be sent in a part of
// its own.
func composeTranscriptMail(title string, start, end time.Time, gaps []callrules.TranscriptGap, removed int, lines []callrules.TranscriptLine) []email.Message {
	if title = transcriptMailLabel(title); title == "" {
		title = "Call"
	}
	subject := "Transcript: " + title
	rendered := make([]string, 0, len(lines))
	var speakers []string
	seen := map[string]bool{}
	for _, line := range lines {
		speaker := transcriptMailLabel(line.Speaker)
		if speaker == "" {
			speaker = "Participant"
		}
		if !seen[speaker] {
			seen[speaker] = true
			speakers = append(speakers, speaker)
		}
		rendered = append(rendered, "["+transcriptMailClock(line.At)+"] "+speaker+": "+transcriptMailText(line.Text)+"\n")
	}
	head := func(part, of int) string {
		var b strings.Builder
		b.WriteString(title + "\n")
		b.WriteString(transcriptMailRange(start, end) + "\n")
		b.WriteString(transcriptMailSpeakers(speakers) + "\n")
		if of > 1 {
			fmt.Fprintf(&b, "Part %d of %d.\n", part, of)
		}
		b.WriteString("\n" + transcriptMailHeader + "\n")
		for _, g := range gaps {
			if line := transcriptGapLine(g); line != "" {
				b.WriteString(line + "\n")
			}
		}
		if line := transcriptRemovedLine(removed); line != "" {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
		return b.String()
	}
	if whole := head(1, 1) + strings.Join(rendered, ""); len(whole) <= callrules.TranscriptMailPartBytes {
		return []email.Message{{Subject: subject, TextBody: whole}}
	}
	// Each part holds as many whole lines as fit beside the longest head a part can have: one
	// numbered with as many digits as there are lines, since no copy has more parts than lines.
	budget := callrules.TranscriptMailPartBytes - len(head(len(rendered), len(rendered)))
	var chunks [][]string
	var current []string
	size := 0
	for _, line := range rendered {
		if len(current) > 0 && size+len(line) > budget {
			chunks, current, size = append(chunks, current), nil, 0
		}
		current, size = append(current, line), size+len(line)
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	out := make([]email.Message, len(chunks))
	for i, chunk := range chunks {
		out[i] = email.Message{Subject: fmt.Sprintf("%s (part %d of %d)", subject, i+1, len(chunks)), TextBody: head(i+1, len(chunks)) + strings.Join(chunk, "")}
	}
	return out
}

// transcriptMailText is a text made one line of plain text: valid UTF-8, every control
// character a space, runs of white space one space.
func transcriptMailText(v string) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(v, ""))
	return strings.Join(strings.Fields(v), " ")
}

// transcriptMailLabel is a title or a speaker's name made one line of plain text
// (transcriptMailText) with every Unicode format character dropped as well (unicode.Cf; N2 of
// the E8 review): a bidi override or isolate (U+202A to U+202E, U+2066 to U+2069) or a
// zero-width character in a name would reorder or hide the text of its line in a mail client,
// the words after the name included. The words keep theirs: a zero-width non-joiner is part of
// how some languages are written, and a line's words come last on it, after the time and the
// name.
func transcriptMailLabel(v string) string {
	return transcriptMailText(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(v, "")))
}

// transcriptMailClock is an RFC 3339 time as a UTC time of day, HH:MM:SS.
func transcriptMailClock(v string) string {
	at, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return "--:--:--"
	}
	return at.UTC().Format("15:04:05")
}

// transcriptMailRange is the call's date and UTC time range: "30 November 2026, 14:00 to 14:45
// UTC", the end's date written too when the call ran past midnight.
func transcriptMailRange(start, end time.Time) string {
	from, to := start.UTC(), end.UTC()
	out := from.Format("2 January 2006, 15:04")
	switch {
	case end.IsZero() || to.Before(from):
	case to.Year() == from.Year() && to.YearDay() == from.YearDay():
		out += " to " + to.Format("15:04")
	default:
		out += " to " + to.Format("2 January 2006, 15:04")
	}
	return out + " UTC"
}

// transcriptMailSpeakers is the speakers line, in order of first word, within
// transcriptMailSpeakerBytes.
func transcriptMailSpeakers(speakers []string) string {
	out := "Speakers: "
	for i, name := range speakers {
		next := name
		if i > 0 {
			next = ", " + name
		}
		if len(out)+len(next) > transcriptMailSpeakerBytes {
			return fmt.Sprintf("%s, and %d more", out, len(speakers)-i)
		}
		out += next
	}
	return out
}

// transcriptGapLine is one gap as a sentence, in the wording History uses, times UTC.
func transcriptGapLine(g callrules.TranscriptGap) string {
	from := transcriptMailClock(g.From)
	switch g.Kind {
	case "paused":
		if g.To != "" {
			return "Transcription paused from " + from + " to " + transcriptMailClock(g.To) + " UTC."
		}
		return "Transcription paused at " + from + " UTC."
	case "stopped":
		return "Transcription was stopped by the host at " + from + " UTC."
	case "limit":
		return "Transcription reached its limit at " + from + " UTC."
	}
	return ""
}

// transcriptRemovedLine says how many participants removed their words, never who (design
// section 4), in the wording History uses.
func transcriptRemovedLine(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "One participant removed their words."
	}
	return fmt.Sprintf("%d participants removed their words.", n)
}

// transcriptsAutomationCalling is the one caller the transcript builtins admit: the engine's own
// deliverCallTranscripts automation, at internal origin (handleReconcile's rule).
func transcriptsAutomationCalling(ctx context.Context) bool {
	ac, ok := auth.AccessFromContext(ctx)
	return ok && ac != nil && auth.IsEngineAutomationActor(ac, transcriptsAutomation) && auth.OriginFromContext(ctx).IsInternal()
}

// transcriptBuiltinResult is a transcript builtin's answer, one synthetic node whose payload
// the automation's statement binds.
func transcriptBuiltinResult(id string, payload any) ([]memorynodes.MemoryNode, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{{ID: id, Concept: "integration:calls:" + id, Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC(), Payload: raw}}, nil
}

// handleTranscriptsDeliver is the callsTranscriptsDeliver builtin: one pass, for the engine's own
// deliverCallTranscripts automation and nobody else.
//
// THE AUTOMATION, AT INTERNAL ORIGIN, AND ONLY IT (handleReconcile's rule). A pass reads every
// deployable's transcripts and sends their copies as each one's owner, so no person may start
// one, whatever part they hold, and neither may the cluster's operator, the cluster acting
// outside that automation, the retention maintenance principal, another automation, or an
// automation of the same name from a pack or a runtime domain: auth.IsEngineAutomationActor
// admits the actor the executor mints for an automation of the engine's own tree, and no other.
// The automation is deliberately NOT on the maintenance list: its own reader actor is what this
// check, and component/retention's callTranscriptPurge, admit. The check comes before anything
// is read; the builtin declares no capability for that reason (dsl/calls/builtins.memql).
//
// What failed for single transcripts is logged by the pass and left due for the next one; the
// answer still carries every purge, so the automation is never stopped by one call.
func (i *Integration) handleTranscriptsDeliver(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !transcriptsAutomationCalling(ctx) {
		return nil, refuse("Call transcripts are closed and sent by the cluster's own deliverCallTranscripts automation, every minute. Nothing else runs that pass.")
	}
	out, err := i.service.DeliverTranscripts(ctx)
	if out == nil {
		return nil, err
	}
	return transcriptBuiltinResult("transcriptsDeliver", out)
}

// handleTranscriptPurged is the callsTranscriptPurged builtin, for the same one caller as
// handleTranscriptsDeliver and for its reason: it marks purged the removals the native purge
// purged, given the state version the purge answered (markTranscriptPurged). Returns {marked}.
func (i *Integration) handleTranscriptPurged(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !transcriptsAutomationCalling(ctx) {
		return nil, refuse("A transcript's removals are marked purged by the cluster's own deliverCallTranscripts automation, after the purge. Nothing else marks them.")
	}
	site, _ := args["siteId"].(string)
	room, _ := args["roomId"].(string)
	raw, _ := args["stateVersion"].(string)
	version, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil || strings.TrimSpace(site) == "" || strings.TrimSpace(room) == "" {
		return nil, refuse("Name the call's deployable, its room and the state version the purge answered.")
	}
	marked, err := i.service.markTranscriptPurged(ctx, site, room, version.UTC())
	if err != nil {
		return nil, err
	}
	return transcriptBuiltinResult("transcriptPurged", map[string]any{"marked": marked})
}
