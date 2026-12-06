package calls

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/email"
)

// An invitation is one bounded effect with a durable receipt, not an email queue.
// The receipt contains no mailbox or guest token. Its keyed identity coalesces all
// hosts, replicas and HTTP retries for (site, room, normalized recipient). Admission
// is serialized under site/room gates; provider I/O holds neither. A crash after
// 'attempting' may have sent mail, so it can only be reconciled or reported unknown.
//
// A transcript email (transcript_delivery.go) is sent through the same receipt path, one
// receipt per part, under its own mail policy (mailPolicy): its own budget row and gate,
// its own intent prefix and retry delay, no per-room cap. A part's receipt fingerprints the
// part and never its words, and a permanent provider refusal of a part is said so (mailPart,
// errMailRefused); an invitation's receipt and answers are unchanged.
const (
	invitationConcept    = "v1:calls:invitationReceipt"
	invitationSendLimit  = 30 * time.Second
	invitationRetryDelay = 30 * time.Second
	// Mandatory abuse ceilings, not a client preference or a process-local bucket.
	invitationSiteMinute = 10
	invitationSiteDay    = 100
	invitationRoomLimit  = 20
)

// transcriptThrottleWait is how long a transcript part's receipt waits after a throttle that
// named no wait (no Retry-After): the minute Azure Communication Services holds such a delivery
// itself (integrations/email acs.go, submitOnce, the throttled branch).
//
// WHY ON THE RECEIPT (N-c of the E8 fix-round re-review). The transcript policy's own receipt wait
// is zero, and ACS's error carries no delay when the throttle named none, so the receipt said the
// part could go at once; the copy's next attempt then reserved budget and ACS refused it locally
// until its own minute was over. With the minute on the receipt the copy waits for it without
// reserving (transcriptProviderWait). A provider that would take the part sooner loses at most that
// minute; an invitation keeps its own 30-second wait, unchanged.
const transcriptThrottleWait = time.Minute

// mailPolicy is what differs between the kinds of mail a call sends through the one receipt
// path (deliverMail): which budget row and site gate a send spends and waits on (Scope), the
// prefix of the provider intent its receipt key is sent under (IntentPrefix), the per-site
// ceilings per minute and per 24 hours, the per-call cap on distinct receipts (RoomLimit, 0
// for none) and how long a receipt the provider did not accept waits before it may be tried
// again (RetryDelay).
//
// WHY TRANSCRIPT MAIL HAS ITS OWN (design record 2026-11-29-transcripts.md section 8):
// "Transcript mail has its own budget, separate from invitations". A call's transcript goes
// to every reader who asked, so a busy afternoon of transcribed calls must not use up the
// invitations a host sends to start the next call, and invitations must not hold back the
// copies people asked for. Sharing the receipt path keeps its guarantees -- a durable
// receipt before the provider is asked, a crash or an ambiguous answer never resent -- for
// both. A transcript has no room cap: its recipients are the call's own readers, at most
// callrules.TranscriptReaderLimit, each once.
type mailPolicy struct {
	Scope, IntentPrefix            string
	SiteMinute, SiteDay, RoomLimit int
	RetryDelay                     time.Duration
}

// invitationMailPolicy is the invitations' and booking confirmations' policy, unchanged by
// the transcript mail beside it: the budget row is still the one whose id is the site's.
var invitationMailPolicy = mailPolicy{Scope: "invitation", IntentPrefix: "calls-invitation-", SiteMinute: invitationSiteMinute, SiteDay: invitationSiteDay, RoomLimit: invitationRoomLimit, RetryDelay: invitationRetryDelay}

// transcriptMailPolicy is the transcript emails' (transcript_delivery.go).
//
// ITS RECEIPT WAIT IS ZERO (E8 fix round; the brief first gave it a minute). The delivery's own
// schedule paces a part the provider did not accept (transcriptRetryDelay: 1, 2, 4 and 8
// minutes, then every 15), and the pass reckons that schedule from the start of each pass
// (M1 of the E8 review); a receipt is written mid-pass, so a minute's wait from that moment
// would still be running when the pass a minute on reached the part, which would then either
// be refused locally after its budget was reserved or wait a step of the schedule more (M4).
// So a refused part's receipt waits only when the provider itself named a wait (a throttle's
// Retry-After, which deliverMail writes as RetryAt), and the pass reserves no budget for a part
// until that wait is over. Invitations keep their 30 seconds: there a person, not a schedule,
// decides when to try again.
var transcriptMailPolicy = mailPolicy{Scope: "transcript", IntentPrefix: "calls-transcript-", SiteMinute: callrules.TranscriptMailSiteMinute, SiteDay: callrules.TranscriptMailSiteDay, RoomLimit: 0, RetryDelay: 0}

// siteGate is the gate a policy's budget row is read and written under: the invitations'
// gate keeps its name; another scope gets its own, so the two kinds of mail never wait on
// each other's budget.
func (p mailPolicy) siteGate(site string) string {
	if p.Scope == invitationMailPolicy.Scope {
		return invitationSiteGate(site)
	}
	return "calls.mail." + p.Scope + ".site." + memql.BareShortId(site)
}

// WithInvitationSender returns a service copy. Transport wiring can provide its
// late-resolved MemQL sender without mutating the shared calls integration.
func (s *Service) WithInvitationSender(sender func() email.Sender) *Service {
	copy := *s
	copy.invitationSender = sender
	return &copy
}

func invitationGate(id string) string       { return "calls.invitation." + id }
func invitationSiteGate(site string) string { return "calls.invites.site." + memql.BareShortId(site) }

func (s *Service) Invite(ctx context.Context, sess callrules.Session, req callrules.InviteRequest) (callrules.InviteResult, error) {
	recipient, valid := callrules.InvitationRecipient(req.Email)
	if !valid || !callrules.TokenWellFormed(req.Token) {
		return callrules.InviteResult{}, fmt.Errorf("%w: one email address and a guest token are required", callrules.ErrInvalid)
	}
	site, target, _, startsAt, transcribed, err := s.invitationAuthority(memql.ContextWithFreshRead(ctx), sess, req)
	if err != nil {
		return callrules.InviteResult{}, err
	}
	pepper, err := s.pepperOr(ctx, callrules.ErrNoSession)
	if err != nil {
		return callrules.InviteResult{}, err
	}
	key := callrules.Digest(pepper, []byte("invitation:"+site.SiteID+":"+target+":"+recipient))
	authorize := func(ctx context.Context) error {
		_, current, _, _, nowTranscribed, err := s.invitationAuthority(ctx, sess, req)
		if err == nil && target != current {
			return callrules.ErrConflict
		}
		// The message is built right after this check, under the same gates, so it says what
		// the call is now: a transcribed call stays transcribed (its configuration is sealed
		// with the quote), and this keeps the line honest if that ever changes.
		transcribed = nowTranscribed
		return err
	}
	build := func(ctx context.Context) (email.Message, error) {
		message, err := s.store.invitationMessage(ctx, site, recipient, req.Token)
		if err == nil && !startsAt.IsZero() {
			when := startsAt.UTC().Format(time.RFC1123)
			message.TextBody += "\n\nScheduled for " + when + "."
			message.HTMLBody = strings.Replace(message.HTMLBody, "</body>", "<p>Scheduled for "+when+".</p></body>", 1)
		}
		if err == nil && transcribed {
			message = withTranscribedCallLine(message)
		}
		return message, err
	}
	return s.deliverInvitation(ctx, invitationMailPolicy, site, target, invitationTargetGate(target, req.BookingID != ""), key, authorize, build)
}

// transcribedCallLine is the one line an invitation and a booking confirmation for a
// transcribed call carry (design record 2026-11-29-transcripts.md section 2, "Invitation
// email": one line saying the call is transcribed and who gets the transcript). Its reader
// sentence is the notice's own (decision 3), so the invitation promises nothing the notice
// at the door does not.
const transcribedCallLine = "This call is transcribed. Everyone in the call, and the people whose agents are in it, get the transcript."

// withTranscribedCallLine adds transcribedCallLine to a message's text and, when it has one,
// to its HTML, as the scheduled time is added.
func withTranscribedCallLine(message email.Message) email.Message {
	message.TextBody += "\n\n" + transcribedCallLine
	if message.HTMLBody != "" {
		message.HTMLBody = strings.Replace(message.HTMLBody, "</body>", "<p>"+transcribedCallLine+"</p></body>", 1)
	}
	return message
}

// deliverInvitation sends one invitation or booking confirmation through the receipt path
// under policy, spending one attempt of its budget. Callers supply the authority check for
// their particular link and revision.
func (s *Service) deliverInvitation(ctx context.Context, policy mailPolicy, site callrules.SiteRef, target, targetGate, key string, authorize func(context.Context) error, build func(context.Context) (email.Message, error)) (callrules.InviteResult, error) {
	return s.deliverMail(ctx, policy, site, target, targetGate, key, nil, authorize, build)
}

// mailPart is what a transcript part's send tells deliverMail (transcript_delivery.go); nil for
// an invitation or a booking confirmation, whose budget each send spends and whose receipt
// fingerprints the message itself.
//
// A part is PREPAID: its policy's budget was reserved for every part of its email together
// (reserveMail) before the first part. And its receipt's fingerprint is Fingerprint, taken over
// the part's identity (transcriptPartFingerprint), never over its subject or body: a receipt
// outlives its send, and nothing derived from a transcript's words may outlive the
// transcript's 30-day deadline (owner decision 2; the deadline purge deletes the receipts too,
// component/retention calls_transcripts.go). A closed transcript's lines are fixed, so a part's
// words cannot change between its attempts; the fingerprint changes only with what decides the
// bytes, the composition (transcriptPartComposition).
type mailPart struct {
	Fingerprint string
}

// errMailRefused is a provider's refusal of a transcript part for good: it did not accept the
// message, says these bytes would be refused again (email.SendError Permanent and NotAccepted, a
// 4xx other than a throttle or a timeout), and the refusal is about the message or its recipient,
// not the installation (mailRefusedForGood). The transcript pass ends that copy not_sent at once
// rather than spend its budget on a day of retries that cannot succeed (M4 of the E8 review). It
// is callrules.ErrInvitationUnavailable to anyone who asks (errors.Is), and deliverMail answers it
// for a transcript part only: an invitation or a booking confirmation refused for good answers
// callrules.ErrInvitationUnavailable itself, exactly as before, and its person decides whether to
// try again (TestInvitationPermanentRefusalIsUnchanged).
var errMailRefused = fmt.Errorf("%w: the provider refused this message for good", callrules.ErrInvitationUnavailable)

// mailRefusedForGood is whether a provider's refusal of a transcript part ends its copy at once:
// the provider says these bytes would be refused again (email.IsPermanent) and the refusal is
// about the message or its recipient.
//
// A REFUSAL ABOUT THE INSTALLATION RETRIES (Minor 3 of the E8 fix-round re-review; controller
// ruling for the final fix wave). A rotated access key (401), a credential without the permission
// (403), a sender or resource the provider does not find (404), a proxy that wants credentials
// (407), or a sender whose verification lapsed refuses every message the same way until an
// operator fixes the installation, and an operator who fixes it within the day must not find every
// copy ended. The email integration's error tells those apart by the provider's status code and by
// email.SenderRefusal, which names the sender configurations a person fixes (unregistered, renamed,
// azureOwnDomain). Such a refusal leaves the copy waiting on its schedule within the retry window,
// as a provider that is not available does; a refused recipient or message is still not retried.
//
// WHAT THE ERROR CANNOT TELL APART (known limitation). A refusal the email integration makes before
// anything is submitted carries no class besides SenderRefusal's, so the few about the installation
// that it names only in a sentence ("Azure email connection belongs to another organization",
// "Azure send receipt storage is unavailable", "could not construct Azure email request") are
// still taken as permanent and end a copy at once. A structured class on email.SendError would
// let the pass tell those apart too: a change to the email integration, outside this stream.
func mailRefusedForGood(err error) bool {
	if !email.IsPermanent(err) {
		return false
	}
	var se *email.SendError
	if errors.As(err, &se) {
		switch se.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusProxyAuthRequired:
			return false
		}
	}
	return email.SenderRefusal(err) == ""
}

// deliverMail is the one receipt path every call email takes (the file note): the receipt
// keyed by key is written "attempting" before the provider is asked, and a receipt that is
// not "retryable" is answered from (invitationReplay) and never sent again.
//
// A TRANSCRIPT PART (part non-nil, transcript_delivery.go) differs in four ways and no other:
//   - it is prepaid: its policy's budget was reserved for every part of the email together
//     (reserveMail) before the first part, so a long transcript is never split across budget
//     windows, and a part's send reads and writes no budget row, takes no site gate and asks no
//     room cap;
//   - its receipt fingerprints the part's identity (mailPart.Fingerprint), never its words;
//   - a receipt that is not retryable is answered by transcriptPartReplay, which tells a record
//     that could not be asked (errMailRecordUnreadable) from one that answers unknown;
//   - a refusal the provider says is permanent and about the message or its recipient answers
//     errMailRefused, which ends the copy (mailRefusedForGood).
//
// Everything else -- the receipt, the authority check before and after "attempting", the
// provider reservation, the finalization -- is the same path.
func (s *Service) deliverMail(ctx context.Context, policy mailPolicy, site callrules.SiteRef, target, targetGate, key string, part *mailPart, authorize func(context.Context) error, build func(context.Context) (email.Message, error)) (callrules.InviteResult, error) {
	prepaid := part != nil
	keys := []string{targetGate, invitationGate(key)}
	if !prepaid {
		keys = append(keys, policy.siteGate(site.SiteID))
	}
	release, err := s.gates(ctx, keys...)
	if err != nil {
		return callrules.InviteResult{}, err
	}
	held := true
	defer func() {
		if held {
			release()
		}
	}()
	fresh := memql.ContextWithFreshRead(ctx)
	if err = authorize(fresh); err != nil {
		return callrules.InviteResult{}, err
	}
	prior, err := s.store.invitationByID(fresh, site.OwnerUserID, site.AccountID, key)
	if err != nil {
		return callrules.InviteResult{}, err
	}
	now := s.now()
	if prior != nil && prior.Status != "retryable" {
		if prepaid {
			return s.transcriptPartReplay(fresh, site.OwnerUserID, site.AccountID, policy, *prior, now)
		}
		return s.invitationReplay(fresh, site.OwnerUserID, site.AccountID, policy, *prior, now)
	}
	if prior != nil && now.Before(prior.RetryAt) {
		return callrules.InviteResult{}, invitationLimited(prior.RetryAt.Sub(now))
	}
	if s.invitationSender == nil {
		return callrules.InviteResult{}, callrules.ErrInvitationUnavailable
	}
	sender, err := email.ResolveDeliverySender(fresh, s.invitationSender(), email.SendAs{})
	if err != nil {
		return callrules.InviteResult{}, callrules.ErrInvitationUnavailable
	}
	if !prepaid && prior == nil && policy.RoomLimit > 0 {
		roomReceipts, err := s.store.invitationsForRoom(fresh, site.OwnerUserID, site.AccountID, target)
		if err != nil {
			return callrules.InviteResult{}, err
		}
		if len(roomReceipts) >= policy.RoomLimit {
			return callrules.InviteResult{}, callrules.Refuse(callrules.ErrConflict, "invitation_full", "this call has used its email invitations")
		}
	}
	var budget *invitationBudget
	if !prepaid {
		if budget, err = s.mailBudget(fresh, policy, site, now); err != nil {
			return callrules.InviteResult{}, err
		}
		if err := budget.admits(policy, 1, now); err != nil {
			return callrules.InviteResult{}, err
		}
	}
	message, err := build(fresh)
	if err != nil {
		return callrules.InviteResult{}, callrules.ErrInvitationUnavailable
	}
	if err := message.Validate(); err != nil {
		return callrules.InviteResult{}, callrules.ErrInvitationUnavailable
	}
	message.IntentID = policy.IntentPrefix + key
	digest := callrules.InvitationFingerprint(message.Subject, message.TextBody, message.HTMLBody)
	if part != nil {
		// A transcript part's receipt keeps no hash of its words (mailPart): its fingerprint
		// names the part and its composition, which is all Revised needs to tell.
		digest = part.Fingerprint
	}
	message.Revised = prior != nil && prior.Fingerprint != digest
	// Reserve the provider before committing attempting: a busy provider gate means
	// no attempt began, and must not strand a receipt that replay cannot safely send.
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), invitationSendLimit)
	defer cancel()
	var releaseProvider func()
	defer func() {
		if releaseProvider != nil {
			releaseProvider()
		}
	}()
	if reserver, ok := sender.(email.Reserver); ok {
		reserved, giveBack, err := reserver.Reserve(work, message, email.SendAs{})
		if err != nil {
			if delay, throttled := email.IsThrottled(err); throttled && delay > 0 {
				return callrules.InviteResult{}, invitationLimited(delay)
			}
			return callrules.InviteResult{}, callrules.ErrInvitationUnavailable
		}
		releaseProvider = giveBack
		work = reserved
	}
	receipt := invitationReceipt{ID: key, SiteID: site.SiteID, RoomID: target, Status: "attempting", AttemptedAt: now, Fingerprint: digest}
	if prior != nil {
		receipt.Version = prior.Version
	}
	if budget != nil {
		budget.MinuteCount++
		budget.DayCount++
		if err = s.store.writeInvitationBudget(fresh, site.OwnerUserID, site.AccountID, *budget, now); err != nil {
			return callrules.InviteResult{}, err
		}
	}
	if err = s.store.writeInvitation(fresh, site.OwnerUserID, site.AccountID, receipt, prior == nil, now); err != nil {
		return callrules.InviteResult{}, err
	}
	if err = authorize(memql.ContextWithFreshRead(ctx)); err != nil {
		// No provider send happened. Persist that fact so a later authorized retry
		// cannot be trapped behind an ambiguous-delivery receipt.
		receipt.Status = "retryable"
		receipt.RetryAt = s.now()
		current, e := s.store.invitationByID(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, key)
		if e == nil && current != nil {
			receipt.Version = current.Version
			_ = s.store.writeInvitation(fresh, site.OwnerUserID, site.AccountID, receipt, false, s.now())
		}
		return callrules.InviteResult{}, err
	}
	release()
	held = false
	sendErr := sender.Send(work, message, email.SendAs{})
	// A provider reservation must never overlap the receipt finalization gate.
	if releaseProvider != nil {
		releaseProvider()
		releaseProvider = nil
	}
	status := "sent"
	if email.CapturesMessages(sender) {
		status = "captured"
	}
	if sendErr != nil {
		status = "unknown"
		if email.IsNotAccepted(sendErr) {
			status = "retryable"
		}
	}
	// Finalization has its own short lifetime, even if the request or send timed out.
	// If it fails, attempting remains durable: retries cannot submit the message again.
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	unlock, err := s.gates(finish, invitationGate(key))
	if err != nil {
		return callrules.InviteResult{Status: "unknown"}, nil
	}
	defer unlock()
	current, err := s.store.invitationByID(memql.ContextWithFreshRead(finish), site.OwnerUserID, site.AccountID, key)
	if err != nil || current == nil {
		return callrules.InviteResult{Status: "unknown"}, nil
	}
	current.Status = status
	current.RetryAt = s.now().Add(policy.RetryDelay)
	if delay, throttled := email.IsThrottled(sendErr); throttled {
		if delay == 0 && part != nil {
			delay = transcriptThrottleWait
		}
		if delay > policy.RetryDelay {
			current.RetryAt = s.now().Add(delay)
		}
	}
	if err = s.store.writeInvitation(finish, site.OwnerUserID, site.AccountID, *current, false, s.now()); err != nil {
		return callrules.InviteResult{Status: "unknown"}, nil
	}
	if status == "retryable" {
		// The receipt says retryable either way: the provider did not take the message. Only a
		// transcript part is told that the refusal is for good (errMailRefused), so its pass
		// ends the copy, and only when the refusal is about the message or its recipient
		// (mailRefusedForGood); an invitation answers as it always has.
		if part != nil && mailRefusedForGood(sendErr) {
			return callrules.InviteResult{}, errMailRefused
		}
		return callrules.InviteResult{}, callrules.ErrInvitationUnavailable
	}
	return callrules.InviteResult{Status: status}, nil
}

func invitationLimited(delay time.Duration) error {
	return &callrules.InvitationLimit{RetryAfter: delay}
}

// mailBudget is policy's budget row for the site, read fresh by the caller under the
// policy's site gate, with its minute and day windows advanced to now: a window starts with
// its first attempt after the previous one expired. A site with no row yet starts empty.
func (s *Service) mailBudget(ctx context.Context, policy mailPolicy, site callrules.SiteRef, now time.Time) (*invitationBudget, error) {
	budget, err := s.store.invitationBudget(ctx, site.OwnerUserID, site.AccountID, policy.Scope, site.SiteID)
	if err != nil {
		return nil, err
	}
	if budget == nil {
		budget = &invitationBudget{Scope: policy.Scope, SiteID: site.SiteID}
	}
	if budget.MinuteStart.IsZero() || !now.Before(budget.MinuteStart.Add(time.Minute)) {
		budget.MinuteStart, budget.MinuteCount = now, 0
	}
	if budget.DayStart.IsZero() || !now.Before(budget.DayStart.Add(24*time.Hour)) {
		budget.DayStart, budget.DayCount = now, 0
	}
	return budget, nil
}

// admits refuses n more attempts that would pass either of policy's ceilings, with how long
// until the windows that are full have reset; nil when all n fit now.
func (b *invitationBudget) admits(policy mailPolicy, n int, now time.Time) error {
	minuteFull, dayFull := b.MinuteCount+n > policy.SiteMinute, b.DayCount+n > policy.SiteDay
	if !minuteFull && !dayFull {
		return nil
	}
	var delay time.Duration
	if minuteFull {
		delay = b.MinuteStart.Add(time.Minute).Sub(now)
	}
	if dayFull {
		delay = max(delay, b.DayStart.Add(24*time.Hour).Sub(now))
	}
	return invitationLimited(delay)
}

// reserveMail spends n attempts of policy's budget for the site at once, under the policy's
// site gate with the row read fresh and written at a version after the one read, or refuses
// them all (invitationLimited) when they do not fit in the current windows. It is what makes
// a transcript's parts one reservation (transcript_delivery.go): its email goes out whole in
// one window or waits, never half sent because the window filled between parts. An attempt
// reserved and then not made (a part the provider refused, a pass stopped part way) stays
// spent: the budget only ever overcounts, the direction that keeps the ceiling.
func (s *Service) reserveMail(ctx context.Context, policy mailPolicy, site callrules.SiteRef, n int) error {
	release, err := s.gates(ctx, policy.siteGate(site.SiteID))
	if err != nil {
		return err
	}
	defer release()
	fresh, now := memql.ContextWithFreshRead(ctx), s.now()
	budget, err := s.mailBudget(fresh, policy, site, now)
	if err != nil {
		return err
	}
	if err := budget.admits(policy, n, now); err != nil {
		return err
	}
	budget.MinuteCount += n
	budget.DayCount += n
	return s.store.writeInvitationBudget(fresh, site.OwnerUserID, site.AccountID, *budget, now)
}

// errMailRecordUnreadable is a transcript part's replay (transcriptPartReplay) that could not
// learn what the provider's own record says: the sender could not be reached (none resolved), its
// record could not be read, or what the record said could not be written down on the receipt.
//
// TRANSIENT, NOT UNKNOWN (Minor 2 of the E8 fix-round re-review; controller ruling for the final
// fix wave, M3's rule applied to the replay). The record was never asked, or its answer was lost,
// so nothing is known yet about a part that may have been accepted: the copy stays pending, the
// pass logs the room, and the next pass asks again. It ends uncertain only when the record itself
// answers unknown, or when the copy's retry window ends (sendTranscriptCopy, step 3).
var errMailRecordUnreadable = errors.New("calls: the mail provider's record of a transcript part could not be asked")

// transcriptPartReplay answers a transcript part's receipt that is not "retryable" without
// sending it again, as invitationReplay does, with the provider's record read more carefully:
//   - sent or captured as recorded; "pending" while the attempt may still be in flight;
//   - otherwise the sender's own record of the part's intent decides: accepted is written down as
//     sent; NOT ACCEPTED -- the provider never took the part, or took it and could not process it,
//     and says it may be submitted again (email.OutcomeNotAccepted) -- is written down as
//     retryable, so the copy sends it again on its schedule rather than ending uncertain about a
//     part nobody received; unknown, or a sender that keeps no record at all, is "unknown";
//   - errMailRecordUnreadable when the record could not be asked or its answer written.
//
// The caller holds the receipt's gate (deliverMail), so the receipt it writes is fenced like any
// other write of it. Invitations keep invitationReplay's answers.
func (s *Service) transcriptPartReplay(ctx context.Context, owner, siteAccount string, policy mailPolicy, prior invitationReceipt, now time.Time) (callrules.InviteResult, error) {
	result := callrules.InviteResult{Status: prior.Status, Duplicate: true}
	switch {
	case prior.Status == "sent" || prior.Status == "captured":
		return result, nil
	case prior.Status == "attempting" && now.Sub(prior.AttemptedAt) < invitationSendLimit:
		result.Status = "pending"
		return result, nil
	}
	if s.invitationSender == nil {
		return callrules.InviteResult{}, errMailRecordUnreadable
	}
	sender, err := email.ResolveDeliverySender(ctx, s.invitationSender(), email.SendAs{})
	if err != nil {
		return callrules.InviteResult{}, fmt.Errorf("%w: %w", errMailRecordUnreadable, err)
	}
	outcomes, ok := sender.(email.DeliveryOutcomes)
	if !ok {
		result.Status = "unknown" // a sender that keeps no record will never say
		return result, nil
	}
	outcome, err := outcomes.DeliveryOutcome(ctx, email.Message{IntentID: policy.IntentPrefix + prior.ID}, email.SendAs{})
	if err != nil {
		return callrules.InviteResult{}, fmt.Errorf("%w: %w", errMailRecordUnreadable, err)
	}
	switch outcome {
	case email.OutcomeAccepted:
		prior.Status = "sent"
	case email.OutcomeNotAccepted:
		prior.Status, prior.RetryAt = "retryable", now
	default:
		result.Status = "unknown"
		return result, nil
	}
	if err := s.store.writeInvitation(ctx, owner, siteAccount, prior, false, now); err != nil {
		return callrules.InviteResult{}, fmt.Errorf("%w: %w", errMailRecordUnreadable, err)
	}
	result.Status = prior.Status
	return result, nil
}

// invitationReplay answers a receipt that is not "retryable" without sending again: sent or
// captured as recorded, "pending" while an attempt may still be in flight, and otherwise
// "unknown" unless the sender's own record of the policy's intent says the provider accepted
// it, which is then written down as sent.
func (s *Service) invitationReplay(ctx context.Context, owner, siteAccount string, policy mailPolicy, prior invitationReceipt, now time.Time) (callrules.InviteResult, error) {
	result := callrules.InviteResult{Status: prior.Status, Duplicate: true}
	if prior.Status == "sent" || prior.Status == "captured" {
		return result, nil
	}
	result.Status = "pending"
	if prior.Status == "attempting" && now.Sub(prior.AttemptedAt) < invitationSendLimit {
		return result, nil
	}
	result.Status = "unknown"
	if s.invitationSender == nil {
		return result, nil
	}
	sender, err := email.ResolveDeliverySender(ctx, s.invitationSender(), email.SendAs{})
	if err != nil {
		return result, nil
	}
	if outcomes, ok := sender.(email.DeliveryOutcomes); ok {
		outcome, err := outcomes.DeliveryOutcome(ctx, email.Message{IntentID: policy.IntentPrefix + prior.ID}, email.SendAs{})
		if err == nil && outcome == email.OutcomeAccepted {
			prior.Status = "sent"
			if err := s.store.writeInvitation(ctx, owner, siteAccount, prior, false, now); err != nil {
				return result, nil
			}
			result.Status = "sent"
		}
	}
	return result, nil
}

// Names are trusted site metadata, but still become text rather than HTML or headers.
func invitationBrand(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(value, ""))
	value = strings.Join(strings.Fields(value), " ")
	if chars := []rune(value); len(chars) > 80 {
		value = string(chars[:80])
	}
	if value == "" {
		return "Call"
	}
	return value
}

func invitationTargetGate(target string, scheduled bool) string {
	if scheduled {
		return bookingGate(target)
	}
	return roomGate(target)
}

// invitationAuthority is the check every invitation is made under: the site, the target
// (the room, or the booking), the target's key, the booking's start for a scheduled call,
// and whether the call is transcribed -- the room's sealed configuration, or the booking's,
// which its room is opened with -- so the message can say so (transcribedCallLine).
func (s *Service) invitationAuthority(ctx context.Context, sess callrules.Session, req callrules.InviteRequest) (callrules.SiteRef, string, string, time.Time, bool, error) {
	var site callrules.SiteRef
	var target, key string
	var start time.Time
	if req.BookingID == "" {
		h, err := s.hostOf(ctx, sess)
		if err != nil {
			return site, target, key, start, false, err
		}
		// NOBODY IS INVITED TO A PRIVATE CALL, by a person or by an agent: it has no guest
		// link for the mail to carry (private_visit.go's file note). Asked before the link
		// is looked up, so the refusal says why rather than that the token is wrong, and
		// again by the send's own authority check under its gates.
		if h.room.private() {
			return site, target, key, start, false, privateRefusal()
		}
		pepper, err := s.pepperOr(ctx, callrules.ErrNoSession)
		if err != nil {
			return site, target, key, start, false, err
		}
		linked, err := s.store.roomByLink(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID, callrules.Digest(pepper, []byte(req.Token)), false)
		if err != nil {
			return site, target, key, start, false, err
		}
		if linked == nil || linked.ID != h.room.ID {
			return site, target, key, start, false, callrules.ErrInvalid
		}
		if err = s.invitationDelegationAllowed(ctx, h.site, h.room.KeyID, h.room.ID, h.room.ScheduledCallID, req.Email); err != nil {
			return site, target, key, start, false, err
		}
		_, transcribed := roomTranscription(h.room)
		return h.site, h.room.ID, h.room.KeyID, start, transcribed, nil
	}
	h, err := s.authenticatedKey(ctx, sess)
	if err != nil {
		return site, target, key, start, false, err
	}
	b, err := s.store.bookingByLink(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID, callrules.Digest(h.pepper, []byte(req.Token)), false)
	if err != nil {
		return site, target, key, start, false, err
	}
	if b == nil || b.ID != req.BookingID || b.KeyID != h.row.KeyID || b.status() != callrules.BookingScheduled || !s.now().Before(b.End) {
		return site, target, key, start, false, callrules.ErrNotFound
	}
	if err = delegatedBookingAllowed(ctx, b); err != nil {
		return site, target, key, start, false, err
	}
	if err = s.delegatedEffectAllowed(ctx, h.site, h.row.KeyID); err != nil {
		return site, target, key, start, false, err
	}
	if err = s.invitationDelegationAllowed(ctx, h.site, h.row.KeyID, b.RoomID, b.ID, req.Email); err != nil {
		return site, target, key, start, false, err
	}
	return h.site, b.ID, h.row.KeyID, b.Start, bookingTranscribed(*b), nil
}

// bookingTranscribed is whether a booked call is transcribed: its sealed configuration says
// so. A booking with none (an unconfigured booking) or one that does not decode is not.
func bookingTranscribed(b bookingRow) bool {
	c, err := decodeUsageConfig(b.UsageConfig)
	return err == nil && c.Transcription
}

func (s *Service) invitationDelegationAllowed(ctx context.Context, site callrules.SiteRef, key, room, booking, recipient string) error {
	grant, agent := ctx.Value(agentCallContext{}).(string)
	if !agent {
		return nil
	}
	if err := s.delegatedEffectAllowed(ctx, site, key); err != nil {
		return err
	}
	d, err := s.store.delegation(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, grant)
	if err != nil {
		return err
	}
	if d == nil || !slices.Contains(d.State.Request.Scopes, "invite") {
		return accountRefusal("delegation_scope")
	}
	if !callrules.DelegationRecipientAllowed(d.State.Request, recipient) {
		return accountRefusal("delegation_recipient_scope")
	}
	if len(d.State.Request.RoomIDs) > 0 {
		if !slices.Contains(d.State.Request.RoomIDs, room) && !slices.Contains(d.State.Request.RoomIDs, booking) {
			return accountRefusal("delegation_room_scope")
		}
	} else if !delegationOwnsSource(d, "room", room) && !delegationOwnsSource(d, "booking", booking) {
		return accountRefusal("delegation_call_scope")
	}
	return nil
}
