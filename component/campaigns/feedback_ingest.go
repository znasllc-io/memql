package campaigns

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// feedback_ingest.go -- the wire from a provider's webhook to the
// suppression list (memql#3461).
//
// # Where the seam is, and why it is here
//
// The issue asks whether the parser should be a Go integration or a DSL
// automation over the existing inbound-webhook surface. It is both, split at
// the point where each is actually better:
//
//	TRANSPORT   the existing POST /inbound/{source} receiver. It already has
//	            the deny-by-default source allowlist and the per-source HMAC
//	            this needs, and it already stages a verified row. Building a
//	            second ingress with the same properties would be building it
//	            worse.
//	TRIGGER     a DSL automation on the staged row. Ordinary graph plumbing;
//	            nothing about it wants Go.
//	PARSING     Go. A DSN is folded RFC 822 field groups inside a MIME
//	            report and an SES payload is JSON nested inside JSON inside a
//	            string. A filter expression is the wrong instrument, and one
//	            that half-worked would drop reports silently.
//
// # What authorizes a suppression, and why it is not a role
//
// campaignSuppress and campaignRecordFeedback are admin-gated because a
// caller is ASSERTING a verdict: they say this address bounced and the
// cluster believes them. This path asserts nothing. It re-reads a payload a
// third party signed with a secret the operator configured, arriving at a
// source the operator listed, in a format the operator named -- three
// deployment-level decisions, all made in env, all made by whoever would
// have held the admin role anyway.
//
// So the gate is the ORIGIN and the CONFIGURATION rather than a role:
//
//  0. the call must arrive with internal origin -- the shipped automation's
//     step context, which the executor stamps on a tree-loaded automation and
//     on nothing a client sends -- or it is refused before the row is read;
//  1. the inbound row's source must appear in MEMQL_CAMPAIGNS_FEEDBACK_SOURCES;
//  2. the row must carry signatureVerified=true, so a source configured
//     scheme='none' can never drive a suppression;
//  3. every address and every verdict comes out of the signed body.
//
// The first is there because a builtin is reachable by name from any
// signed-in client's query, and re-processing a delivery is NOT the no-op it
// looks like. The suppression it writes is idempotent; what surrounds it is
// not. Every pass counts its reports into the sending ramp's per-domain
// reputation window again (reputation.go) and appends another consent event
// for each hard bounce and complaint, so a client looping one real bounce row
// -- and the staged rows are readable, so their ids are not secret -- could
// talk the ramp out of a healthy domain and fill the consent stream with
// verdicts nobody reported twice. Gating on admin instead would have meant
// every deployment minting a service-account credential for an automation to
// present; origin is the same property with no credential at all.
//
// # Nothing is dropped quietly
//
// A payload that cannot be read stamps the inbound row `failed` with the
// reason and returns an error. `inboundRequestsByStatus(status: "failed")`
// is then the list of feedback this deployment could not understand. A
// payload that reads fine and carries no bounce -- a delivery receipt, an
// SNS handshake -- stamps `processed` and says what it was, because
// recording that as a failure would teach an operator to ignore failures.

// errIngestFeedbackClientOrigin is the feedback ingester reached by anything
// but the shipped automation.
var errIngestFeedbackClientOrigin = errors.New("campaigns.ingestFeedback: provider feedback is ingested by the engine's own automation and refuses a call from a client")

func (w *Worker) handleIngestFeedback(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	// Gate 0, BEFORE the row is read: a refusal after a read is a read that
	// happened.
	if !auth.OriginFromContext(ctx).IsInternal() {
		return nil, errIngestFeedbackClientOrigin
	}
	requestID := strings.TrimSpace(argString(args, "inboundRequestId"))
	if requestID == "" {
		return nil, fmt.Errorf("campaigns.ingestFeedback: inboundRequestId is required")
	}

	req, found, err := w.store.InboundRequestByID(w.systemActorContext(ctx), requestID)
	if err != nil {
		return nil, fmt.Errorf("campaigns.ingestFeedback: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("campaigns.ingestFeedback: inbound request %q not found", requestID)
	}

	format := w.cfg.FeedbackFormatFor(req.Source)
	if format == "" {
		// The common case for this automation: an inbound row from some
		// other integration entirely. Not a fault, and it must not read as
		// one -- an error here would put a failure line in the log for every
		// webhook this deployment receives.
		return feedbackResult(map[string]any{
			"ingested": false,
			"source":   req.Source,
			"reason":   "the source is not listed in MEMQL_CAMPAIGNS_FEEDBACK_SOURCES, so it is not a campaign feedback feed on this deployment",
		})
	}
	// ONLY A REPORT NOBODY HAS WORKED. This handler stamps the row it worked,
	// and every write of a row publishes node.created, not only its first: on
	// an unfiltered trigger its own stamp handed it the same report again, and
	// again whenever the next stamp fell in a later second, until the
	// automation loop bound stopped the chain sixteen passes in. The trigger
	// now fires for a `received` row alone; this is the half that holds when a
	// run reaches a row somebody has stamped since: one a redelivery started
	// while the first pass was at work, reading the row after that pass's
	// stamp; a run tried again; an automation a bundle wrote that calls this
	// builtin. It does not stop two passes that both read the row before
	// either stamps it: both ingest. A worked report is answered and left as
	// it is, and that includes a `failed` one: nothing tries a report again,
	// so its row stays the record of what could not be ingested
	// (inboundRequestsByStatus). A row with no status was staged by nothing
	// this engine ships and is read as unworked.
	if status := strings.TrimSpace(req.Status); status != "" && status != inboundStatusReceived {
		return feedbackResult(map[string]any{
			"ingested": false,
			"source":   req.Source,
			"reason":   fmt.Sprintf("the delivery is already %s; a report is ingested once", status),
		})
	}
	if !req.SignatureVerified {
		return nil, w.failFeedback(ctx, req, fmt.Sprintf(
			"source %q is configured as a %s feedback feed but this delivery was not signature-verified; "+
				"an unverified payload may not drive a cluster-wide suppression", req.Source, format))
	}

	parsed, err := ParseFeedback(format, req.Body)
	if err != nil {
		return nil, w.failFeedback(ctx, req, fmt.Sprintf("could not read the %s payload from %q: %v", format, req.Source, err))
	}
	if len(parsed.Reports) == 0 {
		w.markFeedbackProcessed(ctx, req)
		return feedbackResult(map[string]any{
			"ingested": true,
			"source":   req.Source,
			"format":   format,
			"reports":  0,
			"reason":   parsed.Ignored,
		})
	}

	suppressed, recorded := 0, 0
	for _, report := range parsed.Reports {
		applied, err := w.applyFeedbackReport(ctx, report)
		if err != nil {
			return nil, w.failFeedback(ctx, req, fmt.Sprintf("could not record a %s report: %v", report.Kind, err))
		}
		recorded++
		if applied {
			suppressed++
		}
	}
	w.markFeedbackProcessed(ctx, req)

	w.logger.Info("campaigns: provider feedback ingested",
		"source", req.Source, "format", format, "reports", recorded, "suppressed", suppressed)

	return feedbackResult(map[string]any{
		"ingested":   true,
		"source":     req.Source,
		"format":     format,
		"reports":    recorded,
		"suppressed": suppressed,
	})
}

// applyFeedbackReport is the same decision handleRecordFeedback documents,
// reached from a signed payload instead of an admin's argument: a hard
// bounce or a complaint suppresses the address cluster-wide and leaves the
// audience membership alone; a soft bounce does neither.
//
// Returns whether the address was suppressed.
func (w *Worker) applyFeedbackReport(ctx context.Context, report FeedbackReport) (bool, error) {
	digest := EmailDigest(report.Email)
	if digest == "" {
		return false, fmt.Errorf("%q is not a usable email address", redactAddress(report.Email))
	}
	// Counted BEFORE the suppression decision, and counted for every kind
	// including the soft bounce that does not suppress (memql#3462). The
	// ramp needs the denominator's whole story: a domain whose soft bounces
	// are climbing is information even while nothing is being suppressed.
	w.reputation.observe(time.Now().UTC(), report.Email, report.Kind)
	switch report.Kind {
	case "soft_bounce":
		// Transient. Suppressing on one is how a sender loses a real
		// subscriber to a full mailbox; MEMQL_CAMPAIGNS_MAX_ATTEMPTS bounds
		// the cost of not suppressing.
		return false, nil
	case "hard_bounce", "complaint":
	default:
		return false, fmt.Errorf("report kind %q is not hard_bounce / soft_bounce / complaint", report.Kind)
	}
	campaignID := memql.BareShortId(report.CampaignID)
	if err := w.store.RecordSuppression(
		w.systemActorContext(ctx),
		digest,
		report.Kind,
		EmailDomain(report.Email),
		campaignID,
		report.Note,
	); err != nil {
		return false, err
	}
	w.recordFeedbackConsent(ctx, report, digest, campaignID)
	return true, nil
}

// recordFeedbackConsent appends the consent event behind a provider verdict
// (memql#4820).
//
// # Why the suppression row is not enough
//
// The suppression row says the address is on a cluster-wide do-not-mail list.
// It does NOT say which stream of consent this belongs to, when it changed,
// or on whose authority -- and those are the questions a client audit and a
// re-import ask. v1:campaigns:consentEvent is the only place with an answer,
// and until now it had no production writer at all: the concept shipped in
// memql#4141, every deployment's stream was empty, and the export answered
// "no record" for addresses the cluster was actively refusing to mail.
//
// # Source is "provider", and that is the honest label
//
// The verdict came out of a payload a third party signed with a secret the
// operator configured, at a source the operator allowlisted. It is not the
// operator's assertion (that is source "operator", from campaignSuppress) and
// it is not the recipient's action (that is "one_click"). Collapsing the
// three would make the stream unable to answer the one thing it exists for.
//
// # A report with NO campaign records nothing, deliberately
//
// consentEvent is owner-tier and there is no actor in scope on this path: the
// caller is an automation. The only way to establish an owner is the
// campaign's own send job, so a provider that does not echo X-Campaign-Id
// leaves this with nobody to file the event under. Writing it under the
// automation's actor would produce a row the operator cannot read and the
// export cannot find -- worse than the gap, because it looks like data. The
// suppression still happens either way; it is the audit line that is missing,
// and it is missing loudly here rather than silently misfiled.
func (w *Worker) recordFeedbackConsent(ctx context.Context, report FeedbackReport, digest, campaignID string) {
	kind, ok := feedbackConsentKinds[report.Kind]
	if !ok {
		return
	}
	if campaignID == "" {
		w.logger.Debug("campaigns: a provider report named no campaign, so its consent event has no owner to be filed under",
			"kind", report.Kind)
		return
	}
	owner, account, found, err := w.store.CampaignOwnerAndAccountForSend(w.systemActorContext(ctx), campaignID)
	if err != nil || !found || owner == "" {
		w.logger.Debug("campaigns: could not resolve the owner behind a reported campaign, so no consent event was appended",
			"campaign", campaignID, "error", err)
		return
	}
	// Marked for the account the same send-job row answers: the record of what a
	// provider said about the campaign's own mail, whoever the campaign names
	// (ownerActorContext). The event itself still names no account, so for an
	// owner the client boundary judges it is refused as an organization row with
	// no organization (organization_required), as on main, and the mark changes
	// nothing there today; it is marked so that the borrow says whose work it is.
	if err := w.store.RecordConsent(ownerActorContext(ctx, owner, account), kind, ConsentRecord{
		EventID:     id.NewShortId(),
		EmailDigest: digest,
		Source:      "provider",
		CampaignID:  campaignID,
		OccurredAt:  time.Now().UTC(),
	}); err != nil {
		// The address IS suppressed. A missing consent row is a gap in the
		// audit trail, not a reason to fail an ingest that has already done
		// the thing that protects the sending domain.
		w.logger.Warn("campaigns: suppressed a reported address but could not append its consent event",
			"campaign", campaignID, "kind", report.Kind, "error", err)
	}
}

// feedbackConsentKinds maps a provider verdict onto a consent kind.
//
// A SOFT BOUNCE is deliberately absent. It does not suppress, it does not
// change anybody's consent, and appending a `bounce` event for one would make
// the stream say a subscriber's permission changed because their mailbox was
// full for an afternoon.
var feedbackConsentKinds = map[string]string{
	"hard_bounce": ConsentBounce,
	"complaint":   ConsentComplaint,
}

// failFeedback stamps the inbound row and returns the error to the caller,
// so the same fact is both queryable and loud.
func (w *Worker) failFeedback(ctx context.Context, req InboundRequest, reason string) error {
	if err := w.store.SetInboundStatus(ctx, req.ID, "failed", reason); err != nil {
		w.logger.Warn("campaigns: could not stamp an unreadable feedback payload as failed", "request", req.ID, "error", err)
	}
	w.logger.Warn("campaigns: provider feedback could not be ingested", "request", req.ID, "source", req.Source, "reason", reason)
	return fmt.Errorf("campaigns.ingestFeedback: %s", reason)
}

func (w *Worker) markFeedbackProcessed(ctx context.Context, req InboundRequest) {
	if err := w.store.SetInboundStatus(ctx, req.ID, "processed", ""); err != nil {
		w.logger.Warn("campaigns: could not stamp a processed feedback payload", "request", req.ID, "error", err)
	}
}

func feedbackResult(payload map[string]any) ([]memorynodes.MemoryNode, error) {
	return resultNode("campaignFeedbackIngest", payload)
}

// inboundStatusReceived is the status the receiver stages a delivery with: the
// one in which nobody has worked it yet.
const inboundStatusReceived = "received"

// InboundRequest is the slice of v1:platform:inboundRequest this path reads.
type InboundRequest struct {
	ID                string
	Source            string
	Body              string
	SignatureVerified bool
	// Status is the row's handling status as stored: `received` until
	// something works it.
	Status string
}

// InboundRequestByID reads one staged webhook delivery, past the result cache:
// the ingester decides on the row's status whether to work it at all, and a
// cached `received` for a row that has since been stamped would have the
// report ingested a second time.
func (s *Store) InboundRequestByID(ctx context.Context, requestID string) (InboundRequest, bool, error) {
	rows, err := s.rows(memql.ContextWithFreshRead(ctx), call("query", "inboundRequestById", arg{"requestId", requestID}))
	if err != nil || len(rows) == 0 {
		return InboundRequest{}, false, err
	}
	r := rows[0]
	return InboundRequest{
		ID:                bare(str(r, "id")),
		Source:            str(r, "source"),
		Body:              str(r, "body"),
		SignatureVerified: boolean(r, "signatureVerified"),
		Status:            str(r, "status"),
	}, true, nil
}

// SetInboundStatus stamps the product-side handling transition the inbound
// receiver deliberately never writes past `received`.
//
// updateInboundRequestStatus is @serverOnly (memql#5707 follow-up), so the
// write goes through execServerOnly. The automation reaches the ingester on
// an internal-origin step context, and the ingester refuses every other caller
// before it reads the row (handleIngestFeedback), so by the time this runs the
// origin is already internal; the stamp is applied here anyway, inline, so the
// write does not lean on what a caller's context happened to inherit. The
// status written is always the outcome of THIS function's own processing of
// the row, never a value a caller chose, which is what the stamp vouches for.
func (s *Store) SetInboundStatus(ctx context.Context, requestID, status, lastError string) error {
	args := []arg{
		{"requestId", requestID},
		{"status", status},
		{"processedAt", time.Now().UTC().Format(time.RFC3339)},
	}
	// Always sent, including empty: a row moving from `failed` to
	// `processed` on a redelivery must not keep the earlier reason.
	args = append(args, arg{"lastError", truncateError(lastError)})
	return s.execServerOnly(ctx, call("mutation", "updateInboundRequestStatus", args...))
}
