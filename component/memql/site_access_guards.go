package memql

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// site_access_guards.go -- the two engine-side rules deployable access codes
// need that no construct in the DSL can state (design record
// docs/superpowers/specs/2026-10-29-deployable-access-codes-design.md, D14 and
// D15; the review of Task 3 that found each).
//
// Both are narrow on purpose and both are named lists with their reasons
// beside them, like the row-version fence's, so the next reader finds the why
// where the what is.

const (
	siteAccessCodeConcept    = "v1:platform:siteAccessCode"
	siteAccessSessionConcept = "v1:platform:siteAccessSession"
	// The two rows of a person's API key (vendor_account.go).
	vendorKeyConcept      = "v1:router:vendorKey"
	vendorKeyStateConcept = "v1:router:vendorKeyState"
)

// callsClientUnreadableReason is why every v1:calls concept is client-unreadable:
// the rows hold digests of bearer secrets (keys, passes, links) and the
// admission queue, and the browser reaches calls only through the calls
// integration, which reads them under the site owner's borrowed authority.
const callsClientUnreadableReason = "its rows are the calls integration's bookkeeping (digests of bearer keys, passes and links, seats, the admission queue, media server credentials' names); the browser reaches calls only through the integration, which reads them as the site's owner, and a raw read would be an oracle for guessed secrets"

// callsQuestionUnreadableReason is why the moderated Questions queue's rows are
// client-unreadable. Unlike the rest of the calls concepts they hold a
// participant's own words: a pending question is readable natively only by its
// author's current admission and an authorized host, and the calls integration
// decides that per row (integrations/calls/questions.go). The rows are written as
// the site's owner, so the tier alone would admit that owner and a cluster owner
// to a raw read, and the bus would carry the text to any automation. Every calls
// concept is on the list (TestCallsConceptsAreServerWrittenAndUnreadable).
const callsQuestionUnreadableReason = "its rows hold participants' private question text, which the calls integration shows only to the author's current admission and an authorized host (and a selected question to the room); a raw read would hand every pending question to the site's owner and a cluster owner, and a graph event would carry the text to any automation"

// callsTranscriptUnreadableReason names who may read the transcript rows: the calls
// service, for a reader the native rules authorize (a current or past participant who
// has not removed their words, an agent granted the transcripts scope). A segment holds
// what people said and a delivery holds a sealed mail address, so a raw read would hand
// every call's words to the site's owner and a cluster owner, and a graph event would
// carry them to any automation.
const callsTranscriptUnreadableReason = "its rows hold what participants said and the sealed address a copy is mailed to, which the calls service shows only to a reader the native rules authorize; a raw read would hand every call's words to the site's owner and a cluster owner, and a graph event would carry them to any automation"

// clientUnreadableConcepts are the concepts whose rows NO CLIENT READS, by any
// path, whatever the row tier would say. The value is the reason, and a concept
// does not go on this list without one.
//
// WHY A TIER IS NOT ENOUGH HERE. A concept's @rowAuthz decides who may see a
// row; it does not decide THROUGH WHICH DOOR. Every client path to an access
// code is a builtin (siteAccessCodesForSite and the rest) that passes two gates
// before it reads a row: the app:deployables/access part, and the organization
// gate that judges the part against the organization the call selected. A raw
// read -- `concept==v1:platform:siteAccessCode && siteId==...`, and its
// spellings parentOf, sort(paginate(...)), asOf and a subscription -- never
// reaches a builtin, so it passes neither. In review, a person who held the part
// in one organization read the labels, hints and digests of a site in another
// whose row tier admitted them, with the builtin refusing them for the same site.
// No working code was exposed (only a digest is stored), and the owner asked for
// the one clause that closes it rather than the argument that it is harmless.
//
// THE EVENT BUS IS A DOOR TOO, and the same list closes it. A write publishes
// graph.node.created (and graph.node.updated) with the whole stored row flattened into
// the envelope and retained again under "payload", and events.Bus.Publish fans a clone
// out to every subscriber with no AccessContext and no authorization hook of any kind.
// An authored automation can trigger on any concept (an email rule generates one), and an
// automation's run journal writes the event it ran for into a run row that its author, and
// a cluster owner, can read: in review that put a code's digest and label, and a session's
// token digest, in a row nobody had gated. So a concept on this list publishes NO graph
// event (withholdGraphWriteEvent, staged_write.go) -- the staged-data tier's ruling, for
// its reason. Cache invalidation is a separate channel that carries the concept's name and
// nothing of its rows, and it is still published.
//
// WHO STILL READS. The server does, and says so twice over: internal origin, which
// every handler under the builtins and the bff's store stamp on their own reads (and
// which the organization gate has already judged by then), and the cluster acting on
// its own -- a SYNTHETIC actor, which is how the retention sweep, the seed
// materializer and an automation's system actor are built. No request can be either,
// so neither widens what a client sees.
//
// BORROWED AUTHORITY IS NOT AN EXIT. auth.ContextWithUserActor lets server code act
// for a named person, and it is also what a visitor's gated call runs under: the site
// owner's authority, lent to a request a stranger made, at client origin. It is
// unranked but not synthetic, so a clause that let every unranked actor through would
// admit it and leave the row tier -- whose owner arm admits the owner -- to decide,
// and a gated construct that read these concepts would hand a visitor the digests of
// the site's codes and of live cookies. A read under borrowed authority is therefore a
// client read until internal origin is stamped on it, which is what the store behind
// the handlers does.
//
// WHAT THIS IS NOT. It is not a tier: it grants nothing, and a caller that passes
// it is still decided by the concept's @rowAuthz row by row. It is the read-side
// counterpart of @serverWritten, which bars the same two concepts from a raw write.
var clientUnreadableConcepts = map[string]string{
	"v1:calls:messageReceipt":       callsClientUnreadableReason,
	"v1:calls:messageRate":          callsClientUnreadableReason,
	"v1:calls:workflowState":        callsClientUnreadableReason,
	"v1:calls:workflowQuestion":     callsQuestionUnreadableReason,
	"v1:calls:transcriptState":      callsTranscriptUnreadableReason,
	"v1:calls:transcriptSegment":    callsTranscriptUnreadableReason,
	"v1:calls:transcriptDelivery":   callsTranscriptUnreadableReason,
	"v1:calls:resourceState":        callsClientUnreadableReason,
	"v1:calls:delegationBootstrap":  callsClientUnreadableReason,
	"v1:calls:delegationState":      callsClientUnreadableReason,
	"v1:calls:agentAdmissionState":  callsClientUnreadableReason,
	"v1:calls:processingRate":       callsClientUnreadableReason,
	"v1:calls:processingReceipt":    callsClientUnreadableReason,
	"v1:calls:mediaSignalState":     callsClientUnreadableReason,
	"v1:calls:observationState":     callsClientUnreadableReason,
	"v1:calls:processingState":      callsClientUnreadableReason,
	"v1:calls:reportCase":           callsClientUnreadableReason,
	"v1:calls:reportAccessAudit":    callsClientUnreadableReason,
	"v1:calls:agentPortrait":        callsClientUnreadableReason,
	"v1:calls:familyState":          callsClientUnreadableReason,
	"v1:calls:bookingPage":          callsClientUnreadableReason,
	"v1:calls:privateRoom":          callsClientUnreadableReason,
	"v1:calls:cameraViewing":        callsClientUnreadableReason,
	"v1:calls:cameraReportAddress":  callsClientUnreadableReason,
	"v1:calls:commerceState":        callsClientUnreadableReason,
	"v1:calls:simulatedWalletEntry": callsClientUnreadableReason,
	"v1:calls:phoneRecord":          "its rows hold private phone numbers, message content, call state, porting state and consent; only the native calls service projects an authorized response",
	"v1:calls:credential":           callsClientUnreadableReason,
	"v1:calls:history":              callsClientUnreadableReason,
	"v1:calls:historyReceipt":       callsClientUnreadableReason,
	"v1:calls:historySync":          callsClientUnreadableReason,
	"v1:calls:invitationLink":       callsClientUnreadableReason,
	"v1:calls:invitationReceipt":    callsClientUnreadableReason,
	"v1:calls:invitationBudget":     callsClientUnreadableReason,
	siteAccessCodeConcept:           "its row holds the digest of a bearer credential and the operator's notes on who may use it, and the only client path to it is a builtin that passes the access part and the organization gate; a raw read passes neither",
	siteAccessSessionConcept:        "its row is what the bff honours in place of a code, with the digest of a live cookie, and nothing a person calls needs it except through the code's builtins; a raw read would hand the owner of a site the very rows the visitor protocol trusts",
	"v1:calls:key":                  callsClientUnreadableReason,
	"v1:calls:session":              callsClientUnreadableReason,
	"v1:calls:room":                 callsClientUnreadableReason,
	"v1:calls:seat":                 callsClientUnreadableReason,
	"v1:calls:queueEntry":           callsClientUnreadableReason,
	"v1:calls:scheduledCall":        callsClientUnreadableReason,
	"v1:calls:mediaServer":          callsClientUnreadableReason,
	"v1:calls:policy":               callsClientUnreadableReason,
	// A person's API key and what the engine observed about it (design record
	// 2026-11-21-vendor-accounts-and-api-keys, K2, K5 and S3).
	vendorKeyConcept:      "its row holds a person's sealed API key, and what a caller may see of it depends on who they are (its owner everything but the value, a person it is lent to a short card, a cluster owner its facts); only the key builtins decide that, and a raw read or a graph event would hand the row tier's answer to the owner and a cluster owner instead",
	vendorKeyStateConcept: "its row is the engine's account of whether a vendor accepts a person's API key, with the vendor's words about that person's account; it is read beside the key through the key builtins and by nothing a client calls",
}

// conceptIsClientUnreadable reports whether a concept is on clientUnreadableConcepts.
// The read clause and the event bus's withholding both ask it, so the two cannot drift.
func conceptIsClientUnreadable(conceptName string) bool {
	_, listed := clientUnreadableConcepts[strings.TrimSpace(conceptName)]
	return listed
}

// clientReadRefused reports whether this caller is a CLIENT asking for a row of a
// concept no client reads. Internal origin and the cluster acting are not clients;
// see clientUnreadableConcepts for what each is, why neither can be forged, and why
// borrowed authority is neither.
func clientReadRefused(ctx context.Context, conceptName string) bool {
	if !conceptIsClientUnreadable(conceptName) {
		return false
	}
	return !auth.OriginFromContext(ctx).IsInternal() && !actorIsTheClusterActing(ctx)
}

// actorIsTheClusterActing reports whether the caller is the cluster acting on its own
// rather than a person or a person's borrowed authority: a Synthetic actor, which only
// the maintenance, seed and automation-system constructors set and nothing a request
// carries can reach. It is NOT rowAuthzActorIsUnranked, which also admits borrowed
// authority (auth.ContextWithUserActor); the two are different properties, as
// auth.AccessContext.Synthetic says at length.
func actorIsTheClusterActing(ctx context.Context) bool {
	ac, _ := auth.AccessFromContext(ctx)
	return ac != nil && ac.Synthetic
}

// errSiteHasLiveAccessCodes is the refusal of a change to a site's organization
// while codes minted against it are still live. The text says what to do, because
// the person who meets it is moving a deployable and has no reason to know codes
// are in the way.
var errSiteHasLiveAccessCodes = errors.New("organization_transfer_refused: this deployable still has access codes; remove its access codes before changing its organization")

// errSiteHasStaleAccessCode is the same refusal when what is in the way is a code
// whose copied organization already differs from its site's: the one a move racing a
// mint can leave (D15). The next step differs, so the sentence does. It opens nothing,
// but "remove it" is not something the person moving the site can do: the shared gate
// judges the copy, so it refuses the people of the site's own organization, and only a
// cluster operator gets through it.
var errSiteHasStaleAccessCode = errors.New("organization_transfer_refused: this deployable still has an access code minted under an earlier organization, which opens nothing and only a cluster operator can remove; ask a cluster operator to remove it before changing its organization")

// refuseSiteMoveWithLiveAccessCodes refuses ANY change of a site's accountId
// while a code minted against the site has not been removed (D15).
//
// A code COPIES its site's accountId at mint time: the row tier's account arm and
// the organization gate both decide an act on the code from that copy, without
// reading the site again. A site that moved would leave the copy naming the
// organization it left, and the two answers go wrong in opposite directions --
// people of the old organization could still regenerate, re-time and remove a code
// on a site they can no longer read, and the new organization would see an empty
// panel for codes it cannot act on. Refusing the move is the smallest rule that
// keeps the copy true; the alternative, rewriting every code on every move, would
// need a writer for a @serverWritten row that nothing else has.
//
// WHICH CODES BLOCK. Every code that has not been removed, EXPIRED ONES
// INCLUDED, because setting a new expiry revives an expired code and the revived
// code must still be judged by the organization that owns the site. A removed code
// (revokedAt set) does not block: removal is final, nothing writes it back, and a
// site that once had a code would otherwise be pinned to its organization forever.
//
// ANY CHANGE COUNTS, tying a site that had no organization included: the codes of
// an untied site carry an empty accountId, and a tie would leave the copy empty
// where the site now has an organization.
//
// THE WHOLE LIST IS READ BEFORE ANSWERING, because one stale code among live ones
// still needs a cluster operator, and the plainer sentence would send the person off
// to remove something the gate will not let them touch. `currentAccount` is the
// site's organization now, which is what a copy is stale against.
//
// staged-data: MUST-NOT-GATE -- an unpublished code of the site is still a code
// naming the old organization; hiding it would let the move through.
func (e *MemQLEngine) refuseSiteMoveWithLiveAccessCodes(ctx context.Context, siteID, currentAccount string) error {
	if e.database() == nil {
		return fmt.Errorf("organization_unavailable: dependent records cannot be checked")
	}
	var rows []memorynodes.MemoryNode
	if err := e.database().NewSelect().Model(&rows).DistinctOn("id").Where("concept = ?", siteAccessCodeConcept).OrderExpr(`id ASC, "createdAt" DESC`).Scan(ctx); err != nil {
		return fmt.Errorf("organization_unavailable: %w", err)
	}
	blocked := false
	for _, row := range rows {
		payload := accountRowPayload(row)
		if BareShortId(stringFromAny(payload["siteId"])) != BareShortId(siteID) {
			continue
		}
		if strings.TrimSpace(stringFromAny(payload["revokedAt"])) != "" {
			continue
		}
		if BareShortId(stringFromAny(payload["accountId"])) != BareShortId(currentAccount) {
			return errSiteHasStaleAccessCode
		}
		blocked = true
	}
	if blocked {
		return errSiteHasLiveAccessCodes
	}
	return nil
}
